package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// The tests in this file reproduce issue #38: a `:wolf` written to
// project.yaml while a commit agent was integrating a task was never acted
// on, and from then on no write to that project.yaml was, while its task
// files still were. On macOS kqueue loses a file's events once the file is
// replaced by a rename at the wrong moment; dropEvent stands in for that.

// withDroppedProjectEvents makes the daemon discard every fsnotify event for
// a project.yaml while *drop is set, as kqueue does once it has lost the file.
func withDroppedProjectEvents(drop *atomic.Bool) Option {
	return func(d *Daemon) {
		d.dropEvent = func(ev fsnotify.Event) bool {
			return drop.Load() && filepath.Base(ev.Name) == project.FileName
		}
	}
}

// withProjectPoll sets the project.yaml poll's interval and stall bound.
func withProjectPoll(every, stallAfter time.Duration) Option {
	return func(d *Daemon) {
		d.projectPollEvery = every
		d.projectStallAfter = stallAfter
	}
}

// withSessionEndDone sets the hook called once a tracked session's end
// callback has returned.
func withSessionEndDone(fn func(key string)) Option {
	return func(d *Daemon) { d.sessionEndDone = fn }
}

// waitSessionEndSettled waits for ended (closed by a withSessionEndDone hook)
// and then for the work that session end queued on pp's directory chain
// (revisitIfUnread) to run.
func waitSessionEndSettled(t *testing.T, d *Daemon, pp string, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(15 * time.Second):
		t.Fatal("the task session's end callback never returned")
	}
	drained := make(chan struct{})
	d.chain(filepath.Dir(pp), func() { close(drained) })
	select {
	case <-drained:
	case <-time.After(15 * time.Second):
		t.Fatal("the project's event chain never drained")
	}
}

// waitForAfter waits until want appears in buf past offset mark, or dur
// elapses.
func waitForAfter(t *testing.T, buf *safeBuf, mark int, want string, dur time.Duration) (bool, string) {
	t.Helper()
	deadline := time.Now().Add(dur)
	for {
		s := buf.String()[mark:]
		if strings.Contains(s, want) {
			return true, s
		}
		if time.Now().After(deadline) {
			return false, s
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeProjectAtomic replaces project.yaml the way the workingman agent and
// editors do: the whole file to a temp file beside it, then mv over it.
func writeProjectAtomic(t *testing.T, path string, edit func(*project.Project)) {
	t.Helper()
	p, err := project.Load(path)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	edit(p)
	tmp := filepath.Join(t.TempDir(), "project.yaml.tmp")
	if err := project.SaveAs(tmp, p, project.WriterAgent); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	data, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	staged := path + ".tmp"
	if err := os.WriteFile(staged, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
}

// linesAfter returns the audit lines logged after the first line containing
// marker ("" when marker never appears).
func linesAfter(snap, marker string) string {
	i := strings.Index(snap, marker)
	if i < 0 {
		return ""
	}
	return snap[i:]
}

// TestWolfSummonedDuringIntegrationIsDispatchedWhenItEnds: `:wolf` lands while
// a commit agent integrates a task and its event is lost. The end of the
// commit session finds the unread agent write and dispatches it: the wolf
// starts once the integration has succeeded, with no poll involved.
func TestWolfSummonedDuringIntegrationIsDispatchedWhenItEnds(t *testing.T) {
	e := newWtEnv(t)
	var drop atomic.Bool
	// The poll is out of the picture: only the session end can recover.
	e.opts = []Option{withDroppedProjectEvents(&drop), withProjectPoll(time.Hour, time.Hour)}
	for _, n := range []string{"w1", "w2"} {
		mustSaveTask(t, e.taskPath(n), &task.Task{Name: n, Status: task.StatusReady})
	}
	gate := filepath.Join(t.TempDir(), "gate")
	e.byTask = func(kind agent.Kind, name string) string {
		if kind == agent.TaskAgent {
			return fmt.Sprintf("echo %s > gateway/%s.txt\n", name, name) + setStatus(e.taskPath(name), "success")
		}
		wait := ""
		if name == "w1" {
			wait = fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done\n", gate)
		}
		return wait + e.commitWorktreeScript(name)
	}
	e.script(agent.WolfAgent, "sleep 60\n")
	taskEnded := make(chan struct{})
	e.opts = append(e.opts, withSessionEndDone(func(key string) {
		if strings.HasSuffix(key, "#task:w1") {
			close(taskEnded)
		}
	}))
	d := e.start()
	pp := e.saveProject()
	e.wait("integration_started")
	// integration_started is logged from inside w1's task-session end, whose
	// revisitIfUnread is still to run: let it, and its chained read, finish
	// first, or it reads the :wolf below before the integration ends.
	waitSessionEndSettled(t, d, pp, taskEnded)

	drop.Store(true)
	if _, err := control.SummonWolf(pp); err != nil {
		t.Fatalf("SummonWolf: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if strings.Contains(e.buf.String(), "wolf_dispatch") {
		t.Fatalf("wolf dispatched although its event was dropped:\n%s", e.buf.String())
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	snap := e.wait("wolf_dispatch")

	after := linesAfter(snap, "integration_succeeded")
	for _, want := range []string{"project_event_recovered", "status=blocked writer=agent", "wolf_dispatch", control.SummonReason} {
		if !strings.Contains(after, want) {
			t.Errorf("after integration_succeeded the audit lacks %q:\n%s", want, snap)
		}
	}
	p, err := project.Load(pp)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != project.StatusBlocked || p.BlockedReason != control.SummonReason {
		t.Errorf("project = %s %q, want the :wolf block kept", p.Status, p.BlockedReason)
	}
	if strings.Contains(snap, "task_running task=w2") {
		t.Errorf("w2 started on a blocked project:\n%s", snap)
	}
}

// TestProjectWritesAfterIntegrationAreSeenWhenEventsAreLost is the rest of
// issue #38: after the integration, every write to project.yaml (tmp + mv,
// updated_by: agent) lost its event. The poll delivers each one: the
// project_updated writer=agent, then a scheduling pass that starts the tasks
// the new max_parallel_tasks allows.
func TestProjectWritesAfterIntegrationAreSeenWhenEventsAreLost(t *testing.T) {
	e := newWtEnv(t)
	var drop atomic.Bool
	e.opts = []Option{withDroppedProjectEvents(&drop), withProjectPoll(100*time.Millisecond, time.Hour)}
	for _, n := range []string{"w1", "w2", "w3"} {
		// Disjoint hints, so the tasks may run side by side.
		touches := []string{"gateway/" + n + ".txt"}
		mustSaveTask(t, e.taskPath(n), &task.Task{Name: n, Status: task.StatusReady, Touches: &touches})
	}
	gate := filepath.Join(t.TempDir(), "gate")
	release := filepath.Join(t.TempDir(), "release")
	e.byTask = func(kind agent.Kind, name string) string {
		if kind == agent.TaskAgent {
			hold := ""
			if name != "w1" {
				// Held until the test has seen both running at once.
				hold = fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done\n", release)
			}
			return hold + fmt.Sprintf("echo %s > gateway/%s.txt\n", name, name) + setStatus(e.taskPath(name), "success")
		}
		wait := ""
		if name == "w1" {
			wait = fmt.Sprintf("while [ ! -f %q ]; do sleep 0.05; done\n", gate)
		}
		// w2 and w3 run side by side, so the second to land must rebase.
		return wait + e.integrateScript(name, integrateOpts{})
	}
	e.script(agent.WolfAgent, "sleep 60\n")
	e.start()
	pp := e.saveProject()
	e.wait("integration_started")

	drop.Store(true)
	if _, err := control.SummonWolf(pp); err != nil {
		t.Fatalf("SummonWolf: %v", err)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.wait("wolf_dispatch")
	e.wait("integration_succeeded")

	// The workingman agent unblocks the project and raises its limit.
	mark := len(e.buf.String())
	writeProjectAtomic(t, pp, func(p *project.Project) {
		p.Status = project.StatusWorking
		p.BlockedReason = ""
		p.MaxParallelTasks = 10
	})
	// Both start, and run side by side (each holds until release): the new
	// limit was read.
	if ok, snap := waitForCount(t, e.buf, "session_started kind=task", 3, 15*time.Second); !ok {
		t.Fatalf("w2 and w3 never both started after the unblock:\n%s", snap)
	}
	snap := e.buf.String()[mark:]
	for _, want := range []string{"project_event_missed", "status=working writer=agent", "task_running task=w2", "task_running task=w3"} {
		if !strings.Contains(snap, want) {
			t.Errorf("after the unblock the audit lacks %q:\n%s", want, snap)
		}
	}

	// A further write, events still lost, is seen too.
	mark = len(e.buf.String())
	writeProjectAtomic(t, pp, func(p *project.Project) { p.Description = "edited again" })
	// The poll logs project_event_missed before the dispatch it queues logs
	// project_updated, so wait for the latter itself.
	if ok, _ := waitForAfter(t, e.buf, mark, "status=working writer=agent", 5*time.Second); !ok || !strings.Contains(e.buf.String()[mark:], "project_event_missed") {
		t.Errorf("the second write was not dispatched:\n%s", e.buf.String()[mark:])
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.wait("project_idle")
}

// projectWatchDaemon is a daemon that observes only (no runner, no Run) for
// the unit tests of the project.yaml bookkeeping.
func projectWatchDaemon(t *testing.T) (*Daemon, *safeBuf, string) {
	t.Helper()
	root := t.TempDir()
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{root}, audit.New(buf))
	if err != nil {
		t.Fatal(err)
	}
	d.ctx = t.Context()
	// Asynchronous handlers may still be writing under root when the test
	// ends; wait for them before TempDir's cleanup (registered earlier, so
	// it runs after this one) removes the directory.
	t.Cleanup(d.endHandlers)
	return d, buf, filepath.Join(root, project.FileName)
}

// TestDaemonTransitionDoesNotClobberUnreadAgentWrite: the daemon moves a
// project on from the copy it read (working → idle, as the end of an
// integration does), but an agent has blocked it since, unseen. The
// transition must leave the block alone.
func TestDaemonTransitionDoesNotClobberUnreadAgentWrite(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	stale := &project.Project{Description: "d", Branch: "b", Status: project.StatusWorking}
	if err := project.SaveAs(pp, stale, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	d.revisitProject(pp)
	if _, err := control.SummonWolf(pp); err != nil {
		t.Fatal(err)
	}

	d.transitionProjectIdle(pp, stale)

	p, err := project.Load(pp)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != project.StatusBlocked || p.BlockedReason != control.SummonReason || p.UpdatedBy != project.WriterAgent {
		t.Errorf("project = %s %q by %s, want the agent's block untouched", p.Status, p.BlockedReason, p.UpdatedBy)
	}
	if !strings.Contains(buf.String(), "project_transition_skipped") {
		t.Errorf("no project_transition_skipped:\n%s", buf.String())
	}
}

// TestDaemonWriteKeepsUnreadAgentWriteVisible: a daemon bookkeeping write
// (here the cron run count) that lands on an agent's write the daemon has not
// read applies its change on top of it and keeps updated_by: agent, so the
// agent's change still dispatches. Once the daemon has read the file, its
// writes are its own again.
func TestDaemonWriteKeepsUnreadAgentWriteVisible(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	if err := project.SaveAs(pp, &project.Project{Description: "d", Branch: "b", Status: project.StatusWorking}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	d.revisitProject(pp)
	writeProjectAtomic(t, pp, func(p *project.Project) {
		p.Status = project.StatusBlocked
		p.BlockedReason = "human"
	})

	counted := d.countCronRun(pp)
	p, err := project.Load(pp)
	if err != nil {
		t.Fatal(err)
	}
	if p.CronRuns != 1 || counted.CronRuns != 1 {
		t.Errorf("cron_runs = %d (returned %d), want 1", p.CronRuns, counted.CronRuns)
	}
	if p.Status != project.StatusBlocked || p.BlockedReason != "human" || p.UpdatedBy != project.WriterAgent {
		t.Errorf("project = %s %q by %s, want the unread block kept and marked agent", p.Status, p.BlockedReason, p.UpdatedBy)
	}
	if !strings.Contains(buf.String(), "project_write_kept_agent") {
		t.Errorf("no project_write_kept_agent:\n%s", buf.String())
	}

	d.revisitProject(pp)
	d.countCronRun(pp)
	if p, _ := project.Load(pp); p.CronRuns != 2 || p.UpdatedBy != project.WriterDaemon {
		t.Errorf("after a read: cron_runs %d by %s, want 2 by daemon", p.CronRuns, p.UpdatedBy)
	}
}

// TestPollRedeliversLostProjectEvent: a write whose event never came is
// dispatched by the poll, once; the daemon's own writes and versions it has
// read are not.
func TestPollRedeliversLostProjectEvent(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	if err := project.SaveAs(pp, &project.Project{Description: "d", Branch: "b", Status: project.StatusIdle}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	d.revisitProject(pp)
	if _, err := d.updateProject(pp, nil, func(cur *project.Project) bool { cur.CronRuns++; return true }); err != nil {
		t.Fatal(err)
	}
	settle()
	d.pollProjectFiles()
	time.Sleep(100 * time.Millisecond)
	if strings.Contains(buf.String(), "project_event_missed") {
		t.Fatalf("the daemon's own write was redelivered:\n%s", buf.String())
	}

	writeProjectAtomic(t, pp, func(p *project.Project) { p.Description = "edited" })
	settle()
	d.pollProjectFiles()
	if ok, snap := waitFor(t, buf, "status=idle writer=agent"); !ok {
		t.Fatalf("the lost write was not dispatched:\n%s", snap)
	}
	d.pollProjectFiles()
	time.Sleep(100 * time.Millisecond)
	if n := strings.Count(buf.String(), "project_event_missed"); n != 1 {
		t.Errorf("project_event_missed %d times, want once:\n%s", n, buf.String())
	}
}

// TestPollReadsAroundStalledProjectEvent: a project.yaml event stuck behind a
// handler of its directory's chain that never returns is read around it once
// it has waited projectStallAfter.
func TestPollReadsAroundStalledProjectEvent(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	d.projectStallAfter = 50 * time.Millisecond
	if err := project.SaveAs(pp, &project.Project{Description: "d", Branch: "b", Status: project.StatusIdle}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	d.revisitProject(pp)

	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	d.chain(filepath.Dir(pp), func() { <-stuck })
	writeProjectAtomic(t, pp, func(p *project.Project) {
		p.Status = project.StatusBlocked
		p.BlockedReason = "human"
	})
	d.dispatchEvent(fsnotify.Event{Name: pp, Op: fsnotify.Create})
	settle()
	time.Sleep(100 * time.Millisecond)
	d.pollProjectFiles()
	if ok, snap := waitFor(t, buf, "status=blocked writer=agent"); !ok {
		t.Fatalf("the stalled write was not dispatched:\n%s", snap)
	}
	if !strings.Contains(buf.String(), "project_event_stalled") {
		t.Errorf("no project_event_stalled:\n%s", buf.String())
	}
}

// settle waits out projectPollGrace, so the poll treats the latest change as
// old enough to be owed an event. (Backdating the mtime instead would change
// the very stamp under test.)
func settle() { time.Sleep(projectPollGrace + 100*time.Millisecond) }

// TestPollSeedsProjectMDWhoseEventWasLost: a project.md dropped into a new
// directory whose Create event never arrived is seeded by the poll, once.
func TestPollSeedsProjectMDWhoseEventWasLost(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	dir := filepath.Join(filepath.Dir(pp), "new-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, projectSeedName), []byte("do the thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.pollProjectFiles()
	if _, err := os.Stat(filepath.Join(dir, project.FileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("seeded inside the grace period: %v", err)
	}
	settle()
	d.pollProjectFiles()
	p, err := project.Load(filepath.Join(dir, project.FileName))
	if err != nil {
		t.Fatalf("no seed: %v\n%s", err, buf.String())
	}
	if p.Description != "do the thing" || !p.Unpopulated() {
		t.Errorf("seed = %+v, want an unpopulated description-only seed", p)
	}
	d.pollProjectFiles()
	if n := strings.Count(buf.String(), "project_seed_event_missed"); n != 1 {
		t.Errorf("project_seed_event_missed %d times, want once:\n%s", n, buf.String())
	}
}

// TestStartupScanSeedsProjectMD: a project.md dropped while no daemon ran is
// seeded by the startup scan.
func TestStartupScanSeedsProjectMD(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	dir := filepath.Join(filepath.Dir(pp), "new-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, projectSeedName), []byte("do the thing"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.startupScan()
	if _, err := project.Load(filepath.Join(dir, project.FileName)); err != nil {
		t.Fatalf("no seed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "project_seed_created") {
		t.Errorf("no project_seed_created:\n%s", buf.String())
	}
}

// TestPollQueuesIntakeFileWhoseEventWasLost reproduces the missed intake of
// the orch audit log: an intake/*.md written while its directory's events are
// lost (dropEvent) used to sit unseen until a later project.yaml event
// happened to dispatch the project. The poll queues it on its own, re-arming
// the work stream's watches, and only once.
func TestPollQueuesIntakeFileWhoseEventWasLost(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "daemon-push")
	if err := os.MkdirAll(filepath.Join(sub, "intake"), 0o755); err != nil {
		t.Fatal(err)
	}
	pp := filepath.Join(sub, project.FileName)
	if err := project.SaveAs(pp, &project.Project{Description: "d", Branch: "b", Status: project.StatusIdle}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	buf := &safeBuf{}
	var drop atomic.Bool
	polled := make(chan struct{}, 1)
	d, err := newDaemon(t, []string{root}, audit.New(buf), withProjectPoll(100*time.Millisecond, time.Hour), func(d *Daemon) {
		d.dropEvent = func(ev fsnotify.Event) bool { return drop.Load() && isIntakeFile(ev.Name) }
		d.projectPolled = func() {
			select {
			case polled <- struct{}{}:
			default:
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	runDaemon(t, d, buf)
	if ok, snap := waitFor(t, buf, "startup_scan"); !ok {
		t.Fatalf("no startup_scan:\n%s", snap)
	}

	drop.Store(true)
	md := filepath.Join(sub, "intake", "when-do-we-push.md")
	if err := os.WriteFile(md, []byte("when do we push?\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, snap := waitForWithin(t, buf, "intake_queued path="+md, 5*time.Second); !ok {
		t.Fatalf("the intake file whose event was lost was never queued:\n%s", snap)
	}
	snap := buf.String()
	for _, want := range []string{
		"intake_event_missed path=" + md,
		"watch_rearmed path=" + filepath.Join(sub, "intake"),
		"watch_rearmed path=" + sub,
		"intake_rescanned path=" + md,
	} {
		if !strings.Contains(snap, want) {
			t.Errorf("the audit lacks %q:\n%s", want, snap)
		}
	}
	if p, err := project.Load(pp); err != nil || p.Status != project.StatusReady {
		t.Errorf("project = %+v (%v), want status ready", p, err)
	}

	// The file is past projectPollGrace by now: any later pass that still
	// owed it an event would log a second intake_event_missed. The first
	// pass awaited may have started before the queue, so wait out a few.
	for range 3 {
		select {
		case <-polled:
		case <-time.After(5 * time.Second):
			t.Fatal("the poll stopped running")
		}
	}
	if n := strings.Count(buf.String(), "intake_event_missed"); n != 1 {
		t.Errorf("intake_event_missed %d times, want once:\n%s", n, buf.String())
	}
}

// TestRearmWatchRearmsSubdirsAndRescansIntake: re-arming a work stream's
// watch re-adds the watches on its intake/, tasks/ and .orch/ directories,
// and queues an intake file that arrived while intake/'s watch was gone. A
// second re-arm leaves the file, already queued, alone.
func TestRearmWatchRearmsSubdirsAndRescansIntake(t *testing.T) {
	d, buf, pp := projectWatchDaemon(t)
	dir := filepath.Dir(pp)
	if err := project.SaveAs(pp, &project.Project{Description: "d", Branch: "b", Status: project.StatusIdle}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	for _, sub := range workStreamSubdirs {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.addTree(dir); err != nil {
		t.Fatal(err)
	}
	intake := filepath.Join(dir, "intake")
	if err := d.watcher.Remove(intake); err != nil {
		t.Fatal(err)
	}
	md := filepath.Join(intake, "new-work.md")
	if err := os.WriteFile(md, []byte("more work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	d.rearmWatch(dir)
	watched := strings.Join(d.watcher.WatchList(), "\n")
	for _, sub := range append([]string{""}, workStreamSubdirs...) {
		p := filepath.Join(dir, sub)
		if !strings.Contains(buf.String(), "watch_rearmed path="+p+"\n") {
			t.Errorf("no watch_rearmed for %s:\n%s", p, buf.String())
		}
		if !strings.Contains(watched+"\n", p+"\n") {
			t.Errorf("%s is not watched after the re-arm: %v", p, d.watcher.WatchList())
		}
	}
	if ok, snap := waitFor(t, buf, "intake_queued path="+md); !ok {
		t.Fatalf("the intake file was not queued by the re-arm:\n%s", snap)
	}

	d.rearmWatch(dir) // rescanIntake logs before it returns
	if n := strings.Count(buf.String(), "intake_rescanned"); n != 1 {
		t.Errorf("intake_rescanned %d times, want once:\n%s", n, buf.String())
	}
}
