package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// addTree walks root and registers a watch on every directory it finds.
// fsnotify does not recurse on its own, so new directories created later are
// picked up in handle() when we see a Create event for a directory.
func (d *Daemon) addTree(root string) error {
	return filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if p != root && skipWatchDir(entry.Name()) {
				return filepath.SkipDir
			}
			return d.watcher.Add(p)
		}
		return nil
	})
}

// skipWatchDir reports whether a directory, and everything under it, is left
// unwatched. A `.worktrees` directory holds per-task git worktrees
// (docs/explanation/parallel-task-worktrees.md W2): full checkouts of every repo, which
// would exhaust the watch budget and churn the daemon with events from agents
// editing source, and never hold a project, task or intake file.
// projectSeedName is the free-form description a human drops into a new
// project directory; handleProjectSeed turns it into a project.yaml seed.
const projectSeedName = "project.md"

func skipWatchDir(name string) bool {
	return name == worktree.DirName
}

// startupScanConcurrency bounds how many projects' revisitProject calls run
// at once during startupScan. Unbounded fan-out would let a daemon restart
// with a large number of projects shell out to `wsp new` (or equivalent)
// for all of them simultaneously; this caps that burst while still letting
// N projects' first dispatch proceed independently of one another.
const startupScanConcurrency = 8

// startupScan re-evaluates every project.yaml under each watched root.
// fsnotify only fires on changes-from-now, so without this call a daemon
// restart strands any project whose file is already on disk in a
// non-terminal state (e.g. status=ready that the previous daemon hadn't
// gotten around to dispatching). Running handleProject for each file is
// safe — it's the same code path fsnotify events drive, including the
// daemon-writer self-filter and session dedup.
//
// Each project's revisitProject call runs on its own goroutine (bounded by
// startupScanConcurrency), so one project's first dispatch — which can block
// for real wall-clock seconds inside workspace provisioning — does not delay
// another project's from even starting. Run() still waits for the whole scan
// to finish before entering its event loop, so this only parallelizes
// projects against each other, not the scan against live fsnotify events.
func (d *Daemon) startupScan() {
	for _, root := range d.roots {
		var found int
		var wg sync.WaitGroup
		sem := make(chan struct{}, startupScanConcurrency)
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
			if isIntakeFile(p) {
				// Pending intake is the project's own pass to act on
				// (dispatchProject's hasPendingIntake), not an event the poll
				// owes it (pollIntakeFile).
				d.noteProjectQueued(p)
				return nil
			}
			if filepath.Base(p) == projectSeedName {
				// A project.md with no project.yaml beside it was dropped
				// while no daemon was watching (or its event was lost):
				// seed it now. The seed's own Create event dispatches it.
				d.handleProjectSeed(p)
				return nil
			}
			if filepath.Base(p) != project.FileName {
				return nil
			}
			found++
			wg.Add(1)
			sem <- struct{}{}
			go func(path string) {
				defer wg.Done()
				defer func() { <-sem }()
				d.releaseOrphanedTasks(path)
				d.releaseOrphanedGates(path)
				d.releaseOrphanedPlanHooks(path)
				d.resumeOrphanedOutcomes(path)
				// After the release, so a task that lost its session is
				// judged at ready (kept), and before the first pass, so its
				// re-dispatch never trips over a stale worktree (S6, X7).
				d.sweepWorktrees(path)
				d.revisitProject(path)
			}(p)
			return nil
		})
		wg.Wait()
		d.audit.Log("startup_scan", "root", root, "projects", strconv.Itoa(found))
	}
}

func (d *Daemon) maybeWatchNewDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	// Walk the new subtree: install watches on every directory and dispatch
	// any handler-matching files found within. Callers (a human or script
	// dropping a new project.md, an agent scaffolding a project) commonly do
	// mkdir+write back-to-back, so by the time we see the directory's Create
	// event the project.md (or project.yaml) inside has often already
	// landed. Without this scan the file's own Create event is missed (the
	// watch wasn't installed yet) and the project never gets dispatched.
	if skipWatchDir(filepath.Base(path)) {
		return true
	}
	_ = filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if skipWatchDir(entry.Name()) {
				return filepath.SkipDir
			}
			if err := d.watcher.Add(p); err != nil {
				d.audit.Log("watch_add_error", "path", p, "err", err.Error())
				return nil
			}
			d.audit.Log("watch_added", "path", p)
			return nil
		}
		if h := d.handlerFor(p); h != nil {
			if isIntakeFile(p) {
				d.noteProjectQueued(p)
			}
			h(p)
		}
		return nil
	})
	return true
}

func (d *Daemon) handlerFor(path string) eventHandler {
	base := filepath.Base(path)
	if base == project.FileName {
		return d.handleProject
	}
	if base == CatchupMarker {
		return d.handleCatchup
	}
	if base == projectSeedName {
		return d.handleProjectSeed
	}
	// tasks/*.yaml files are observed for audit only — lifecycle reactions
	// happen on session-end. Match the structural pattern "*/tasks/<name>.yaml"
	// so unrelated YAML files in a project root are ignored.
	if strings.HasSuffix(base, ".yaml") && filepath.Base(filepath.Dir(path)) == "tasks" {
		return d.handleTask
	}
	// intake/*.md is how a new task gets queued for planning — see
	// handleIntakeFile. Match the structural pattern "*/intake/<name>.md" the
	// same way tasks/*.yaml is matched above.
	if isIntakeFile(path) {
		return d.handleIntakeFile
	}
	return nil
}

// isIntakeFile reports whether path is an intake file: "*/intake/<name>.md".
func isIntakeFile(path string) bool {
	return strings.HasSuffix(path, ".md") && filepath.Base(filepath.Dir(path)) == "intake"
}

// pendingIntake reports whether the intake file at path is one
// pendingIntakeFiles lists: readable and not blank.
func pendingIntake(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(data)) != ""
}

type eventHandler func(path string)
