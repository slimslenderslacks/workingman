package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/slimslenderslacks/work/internal/project"
)

// A project is driven by the fsnotify events for its project.yaml, and two
// things can stop them reaching dispatch while the events for its tasks/ and
// intake/ files (other directories, other watches and event chains) still
// do:
//
//   - fsnotify loses the file. On macOS kqueue watches each file through a
//     descriptor on its inode; when project.yaml is replaced by a rename
//     (every writer's tmp + mv) at the wrong moment, fsnotify keeps watching
//     the old, deleted inode and never reports the file again (fsnotify #783,
//     #717).
//   - The event is queued behind a handler of the project directory's chain
//     (dispatchEvent) that never returns.
//
// Either way every later write to the file is ignored until the daemon
// restarts. So the daemon keeps, per project.yaml, a stamp of the version it
// last read to dispatch (or wrote itself) and of the one it last queued an
// event for, and polls: a version no event was queued for gets the event
// fsnotify did not deliver (project_event_missed), after the directory's
// watch is re-armed (rearmWatch), and one whose event has waited
// projectStallAfter without being read is read around the chain
// (project_event_stalled). A stamp is the file's os.FileInfo, compared by
// inode, size and mtime (sameStamp).
//
// The daemon's own writes of project.yaml go through updateProject, which
// re-reads the file under its write lock and applies the change to what is on
// disk, so a write the daemon has not seen yet is neither overwritten nor, by
// the updated_by: daemon marker, hidden from dispatch.

const (
	// defaultProjectPollInterval is how often the poll stats every
	// project.yaml (Daemon.projectPollEvery).
	defaultProjectPollInterval = 2 * time.Second
	// projectPollGrace is how old a change must be before the poll treats
	// its event as lost rather than still on its way.
	projectPollGrace = time.Second
	// defaultProjectStallAfter is how long a queued event may wait to be
	// handled before the poll reads the file around it
	// (Daemon.projectStallAfter). Generous: a handler that launches agents
	// can legitimately spend tens of seconds provisioning a workspace.
	defaultProjectStallAfter = time.Minute
)

// queuedVersion is the version a project.yaml was at when an event for it
// was queued, and when.
type queuedVersion struct {
	fi os.FileInfo
	at time.Time
}

// projectPollLoop runs pollProjectFiles until ctx is done.
func (d *Daemon) projectPollLoop(ctx context.Context) {
	every := orDefaultDuration(d.projectPollEvery, defaultProjectPollInterval)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.pollProjectFiles()
		}
	}
}

// pollProjectFiles checks every project.yaml under the roots (pollProjectFile).
func (d *Daemon) pollProjectFiles() {
	for _, root := range d.roots {
		_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() {
				if p != root && skipWatchDir(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Base(p) {
			case project.FileName:
				d.pollProjectFile(p)
			case projectSeedName:
				d.pollProjectSeed(p)
			}
			return nil
		})
	}
}

// pollProjectSeed seeds a project.md whose project.yaml was never written:
// its directory's Create event was lost, so the directory is not watched
// either. The watch is re-armed first so the seed's own Create event is seen;
// if that one is lost too, the next poll finds the project.yaml unread.
func (d *Daemon) pollProjectSeed(path string) {
	dir := filepath.Dir(path)
	if _, err := os.Stat(filepath.Join(dir, project.FileName)); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if fi, err := os.Stat(path); err != nil || time.Since(fi.ModTime()) < projectPollGrace {
		return
	}
	d.audit.Log("project_seed_event_missed", "path", path)
	d.rearmWatch(dir)
	d.handleProjectSeed(path)
}

// pollProjectFile queues the event for path that fsnotify did not deliver, or
// reads the file around a stalled one.
func (d *Daemon) pollProjectFile(path string) {
	fi, err := os.Stat(path)
	if err != nil || time.Since(fi.ModTime()) < projectPollGrace {
		return
	}
	stallAfter := orDefaultDuration(d.projectStallAfter, defaultProjectStallAfter)
	d.projectFilesMu.Lock()
	read := sameStamp(d.projectRead[path], fi)
	q := d.projectQueued[path]
	queued := sameStamp(q.fi, fi)
	stalled := queued && !read && time.Since(q.at) >= stallAfter && !sameStamp(d.projectStalled[path], fi)
	if stalled {
		d.projectStalled[path] = fi
	}
	d.projectFilesMu.Unlock()
	switch {
	case read:
	case !queued:
		d.audit.Log("project_event_missed", "path", path)
		d.rearmWatch(filepath.Dir(path))
		d.dispatchEvent(fsnotify.Event{Name: path, Op: fsnotify.Write})
	case stalled:
		// Same reading of the file as the event's, self-filter included, but
		// on a goroutine of its own. The session-end callbacks already
		// dispatch a project beside its event chain, so this is no new
		// concurrency.
		d.audit.Log("project_event_stalled", "path", path, "queued", q.at.UTC().Format(time.RFC3339))
		if !d.beginHandler() {
			return
		}
		go func() {
			defer d.handlers.Done()
			d.handleProject(path)
		}()
	}
}

// rearmWatch drops and re-adds the watch on dir, after an event for a file in
// it was lost. On kqueue that is what replaces a watch stuck on a deleted
// inode with one on the file now at the path: Remove drops the watches of the
// files in dir along with dir's own, and Add opens the current ones. On
// inotify, which watches the directory itself, it is harmless.
func (d *Daemon) rearmWatch(dir string) {
	_ = d.watcher.Remove(dir)
	if err := d.watcher.Add(dir); err != nil {
		d.audit.Log("watch_add_error", "path", dir, "err", err.Error())
		return
	}
	d.audit.Log("watch_rearmed", "path", dir)
}

// noteProjectQueued records the version of the project.yaml at path as one
// an event has been queued for.
func (d *Daemon) noteProjectQueued(path string) {
	fi, err := os.Stat(path)
	d.projectFilesMu.Lock()
	defer d.projectFilesMu.Unlock()
	if err != nil {
		delete(d.projectQueued, path)
		return
	}
	d.projectQueued[path] = queuedVersion{fi: fi, at: time.Now()}
}

// noteProjectRead records fi as the version of the project.yaml at path the
// daemon has read to dispatch, or written itself. A nil fi is ignored.
func (d *Daemon) noteProjectRead(path string, fi os.FileInfo) {
	if fi == nil {
		return
	}
	d.projectFilesMu.Lock()
	d.projectRead[path] = fi
	d.projectFilesMu.Unlock()
}

// loadProject is project.Load for a read that dispatches the project: it
// records the version read (noteProjectRead), parse errors included, so the
// poll does not re-deliver it.
func (d *Daemon) loadProject(path string) (*project.Project, error) {
	p, fi, err := project.LoadStamped(path)
	d.noteProjectRead(path, fi)
	return p, err
}

// unreadAgentVersion reports whether fi, a version of the project.yaml at
// path written by an agent, is one the daemon has not read, when it has read
// some version of the file: a change it has not dispatched yet.
func (d *Daemon) unreadAgentVersion(path string, fi os.FileInfo) bool {
	d.projectFilesMu.Lock()
	defer d.projectFilesMu.Unlock()
	last, known := d.projectRead[path]
	return known && !sameStamp(last, fi)
}

// revisitIfUnread runs at the end of a commit session: a project.yaml write
// that landed while the integration ran (a `:wolf`, an agent's edit) and has
// not been read since is dispatched now, whether its event was lost or is
// queued behind a handler, rather than waiting for the poll. It runs on the
// project's event chain, after any event already queued for the file, so a
// write whose event did arrive is read there and not dispatched twice.
func (d *Daemon) revisitIfUnread(path string) {
	if d.ctx != nil && d.ctx.Err() != nil {
		return
	}
	d.chain(filepath.Dir(path), func() {
		p, fi, err := project.LoadStamped(path)
		if err != nil || p.UpdatedBy != project.WriterAgent {
			return
		}
		d.projectFilesMu.Lock()
		read := sameStamp(d.projectRead[path], fi)
		d.projectFilesMu.Unlock()
		if read {
			return
		}
		d.audit.Log("project_event_recovered", "path", path, "status", string(p.Status))
		d.revisitProject(path)
	})
}

// sameStamp reports whether a and b describe the same version of a file: the
// same inode (an atomic write replaces it), size and mtime. A nil stamp
// matches nothing.
func sameStamp(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// updateProject is the daemon's read-modify-write of project.yaml. fn applies
// the daemon's change to the file as it is on disk now, not to the caller's
// copy, which may predate a write the daemon has not seen (an agent's, the
// TUI's), and reports whether to save; fallback, the caller's copy, stands in
// for a file that can't be read. It returns the project as saved, nil when fn
// declined.
//
// The save is the daemon's (updated_by: daemon, its event ignored) unless it
// replaces an agent's write the daemon has not read yet: that change is still
// owed a dispatch, which a daemon-marked file would never get, so the save
// keeps updated_by: agent and its event dispatches both (project_write_kept_agent).
func (d *Daemon) updateProject(path string, fallback *project.Project, fn func(cur *project.Project) bool) (*project.Project, error) {
	var saved *project.Project
	fi, err := project.Rewrite(path, fallback, func(cur *project.Project, read fs.FileInfo) project.Writer {
		if !fn(cur) {
			return ""
		}
		by := project.WriterDaemon
		if read != nil && cur.UpdatedBy == project.WriterAgent && d.unreadAgentVersion(path, read) {
			by = project.WriterAgent
		}
		cp := *cur
		cp.UpdatedBy = by
		saved = &cp
		return by
	})
	if err != nil || saved == nil {
		return nil, err
	}
	if saved.UpdatedBy == project.WriterDaemon {
		d.noteProjectRead(path, fi)
	} else {
		d.audit.Log("project_write_kept_agent", "path", path)
	}
	return saved, nil
}

// setStatus moves the project at path from p.Status, the status the caller
// decided on, to status, applying also (with) any other change of the same
// transition, through updateProject. When the status on disk is no longer
// p.Status someone else has moved the project since the caller read it: their
// write is the one to act on (its event, or the poll, dispatches it), so
// nothing is written (project_transition_skipped) and setStatus returns nil.
func (d *Daemon) setStatus(path string, p *project.Project, status project.Status, with func(cur *project.Project)) (*project.Project, error) {
	var found project.Status
	saved, err := d.updateProject(path, p, func(cur *project.Project) bool {
		found = cur.Status
		if cur.Status != p.Status {
			return false
		}
		cur.Status = status
		if with != nil {
			with(cur)
		}
		return true
	})
	if err == nil && saved == nil {
		d.audit.Log("project_transition_skipped", "path", path,
			"from", string(p.Status), "to", string(status), "found", string(found))
	}
	return saved, err
}
