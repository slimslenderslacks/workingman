package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/setup"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
	"gopkg.in/yaml.v3"
)

// recordingLauncher is spawningLauncher with a memory: it keeps every Spec it
// was handed and every session it created, so a test can assert what was
// launched and then end a specific session on demand. Sessions stay "running"
// until the test closes them.
type recordingLauncher struct {
	mu       sync.Mutex
	specs    []agent.Spec
	sessions []*stubSession
}

func (l *recordingLauncher) Launch(_ context.Context, spec agent.Spec) (agent.Session, error) {
	s := newStubSession(spec.Name)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.specs = append(l.specs, spec)
	l.sessions = append(l.sessions, s)
	return s, nil
}

func (l *recordingLauncher) launched() []agent.Spec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]agent.Spec(nil), l.specs...)
}

// countKind returns how many launches so far were of kind k.
func (l *recordingLauncher) countKind(k agent.Kind) int {
	n := 0
	for _, s := range l.launched() {
		if s.Kind == k {
			n++
		}
	}
	return n
}

// closeKind ends the first still-open session launched for kind k, standing in
// for the agent process exiting. Fails the test if there is no such session.
func (l *recordingLauncher) closeKind(t *testing.T, k agent.Kind) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, spec := range l.specs {
		if spec.Kind == k {
			l.sessions[i].Close()
			return
		}
	}
	t.Fatalf("no %s session was launched", k)
}

func (l *recordingLauncher) closeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.sessions {
		s.Close()
	}
}

// archiveTestDaemon builds a daemon whose runner really goes through
// runner.Start — stub wsp workspaces, recording launcher, no sandbox — so the
// Plan the daemon builds is observable in what lands on disk (the workspace the
// runner provisions and the .orch/context.yaml written into it).
func archiveTestDaemon(t *testing.T) (*Daemon, *recordingLauncher, *safeBuf, string) {
	t.Helper()
	stubRoot := t.TempDir()
	return archiveTestDaemonWith(t, workspace.NewStub(stubRoot), stubRoot)
}

// archiveTestDaemonWith is archiveTestDaemon with a caller-supplied workspace
// manager, for tests that need its Remove to fail. Its stub workspaces are not
// git repos, so the daemon's publish step is stood in (stubArchivePublish);
// archive_push_test.go runs the real one.
func archiveTestDaemonWith(t *testing.T, wm workspace.Manager, stubRoot string) (*Daemon, *recordingLauncher, *safeBuf, string) {
	t.Helper()
	stubArchivePublish(t, nil)
	buf := &safeBuf{}
	a := audit.New(buf)
	lch := &recordingLauncher{}
	d, err := newDaemon(t, []string{t.TempDir()}, a, WithRunner(&runner.Runner{
		Workspaces: wm,
		Launcher:   lch,
		Audit:      a,
		Command:    func(agent.Kind, string) []string { return []string{"true"} },
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		lch.closeAll()
		_ = d.watcher.Close()
	})
	return d, lch, buf, stubRoot
}

// stubArchivePublish replaces the daemon's archive push for the test with one
// that pushes nothing and returns err, counting its calls.
func stubArchivePublish(t *testing.T, err error) *int {
	t.Helper()
	calls := new(int)
	var mu sync.Mutex
	old := archivePublish
	archivePublish = func(*Daemon, string, *project.Project) error {
		mu.Lock()
		defer mu.Unlock()
		*calls++
		return err
	}
	t.Cleanup(func() { archivePublish = old })
	return calls
}

// seedCleanupProject writes a project that has a cleanup requested and is
// otherwise mid-work (status:working with a ready task), plus that task. The
// ready task is the control for "the cleanup request outranks status routing":
// if the daemon fell through to the status switch it would dispatch a task
// agent, which the assertions catch.
func seedCleanupProject(t *testing.T, dir string, p *project.Project) string {
	t.Helper()
	if err := mkdirAll(filepath.Join(dir, "tasks")); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := task.Save(filepath.Join(dir, "tasks", "first.yaml"),
		&task.Task{Name: "first", Status: task.StatusReady}); err != nil {
		t.Fatalf("save task: %v", err)
	}
	projectPath := filepath.Join(dir, "project.yaml")
	if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	return projectPath
}

func cleanupTestProject() *project.Project {
	stamp := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	return &project.Project{
		Description: "cleanup me",
		Branch:      "feat/cleanup",
		Status:      project.StatusWorking,
		Repos:       []project.Repo{{Org: "slimslenderslacks", Name: "workingman"}},
		NewRepos:    []project.Repo{{Org: "slimslenderslacks", Name: "brandnew"}},
		Cleanup:     true,
		CreatedAt:   &stamp,
	}
}

// TestCleanupFlagDispatchesArchiveAgent covers the dispatch side: an observed
// `cleanup: true` launches the archive agent with the right Plan, ahead of the
// status routing, in tandem with the project's main slot — and a second request
// while it runs is a no-op.
func TestCleanupFlagDispatchesArchiveAgent(t *testing.T) {
	d, lch, buf, stubRoot := archiveTestDaemon(t)
	dir := t.TempDir()
	p := cleanupTestProject()
	projectPath := seedCleanupProject(t, dir, p)

	d.dispatchProject(projectPath, p)

	if !d.hasSession(archiveSessionKey(projectPath)) {
		t.Fatalf("archive session not tracked under %q.\naudit:\n%s",
			archiveSessionKey(projectPath), buf.String())
	}
	// The archive key is separate from the project's main slot, so a cleanup
	// can run alongside whatever else the project is doing.
	if d.hasSession(projectPath) {
		t.Errorf("archive agent occupied the project's main session slot")
	}
	// The flag is checked before the status switch: status:working with a ready
	// task must NOT also dispatch a task agent.
	if got := lch.countKind(agent.TaskAgent); got != 0 {
		t.Errorf("task agent launched %d times during a cleanup request, want 0", got)
	}
	specs := lch.launched()
	if len(specs) != 1 || specs[0].Kind != agent.ArchiveAgent {
		t.Fatalf("launched specs = %+v, want exactly one archive launch", specs)
	}
	if !strings.Contains(buf.String(), "archive_dispatch") {
		t.Errorf("no archive_dispatch audit entry:\n%s", buf.String())
	}

	// The Plan carried no WorkingDir, so the runner had to resolve the wsp
	// workspace from Branch + Repos — that is where the session runs.
	wantWorkspace := filepath.Join(stubRoot, p.Branch)
	if specs[0].Workspace != wantWorkspace {
		t.Errorf("archive workspace = %q, want the wsp workspace %q", specs[0].Workspace, wantWorkspace)
	}

	// The rest of the Plan is observable in the context file the runner wrote
	// into that workspace.
	var ctxFile setup.Context
	raw, err := os.ReadFile(filepath.Join(wantWorkspace, ".orch", "context.yaml"))
	if err != nil {
		t.Fatalf("read context.yaml: %v", err)
	}
	if err := yaml.Unmarshal(raw, &ctxFile); err != nil {
		t.Fatalf("parse context.yaml: %v", err)
	}
	if ctxFile.Kind != "archive" {
		t.Errorf("context kind = %q, want archive", ctxFile.Kind)
	}
	if ctxFile.Branch != p.Branch {
		t.Errorf("context branch = %q, want %q", ctxFile.Branch, p.Branch)
	}
	if ctxFile.ProjectPath != projectPath {
		t.Errorf("context project_path = %q, want %q", ctxFile.ProjectPath, projectPath)
	}
	if want := filepath.Join(dir, "tasks"); ctxFile.TasksDir != want {
		t.Errorf("context tasks_dir = %q, want %q", ctxFile.TasksDir, want)
	}

	// Repos: both the existing repo and the project's new_repos, as
	// workspaceReposFor builds them.
	repos, err := os.ReadFile(filepath.Join(wantWorkspace, ".orch", "stub-repos.txt"))
	if err != nil {
		t.Fatalf("read stub-repos.txt: %v", err)
	}
	for _, want := range []string{
		"github.com/slimslenderslacks/workingman",
		"github.com/slimslenderslacks/brandnew",
	} {
		if !strings.Contains(string(repos), want) {
			t.Errorf("workspace repos %q missing %q", string(repos), want)
		}
	}

	// A second `:cleanup` while the first is still running is a dedup no-op.
	d.dispatchProject(projectPath, p)
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Errorf("archive launches after a duplicate request = %d, want 1", got)
	}
	if !strings.Contains(buf.String(), "session_skip_duplicate") {
		t.Errorf("duplicate request should log session_skip_duplicate:\n%s", buf.String())
	}
}

// TestArchiveSessionEndClearsFlagAndResumesRouting covers the session-end side:
// the request flag and the agent's `cleaned: true` are cleared exactly once, as
// the daemon, which sets `archive: true` in the same write after its push, and
// normal status routing picks up again.
func TestArchiveSessionEndClearsFlagAndResumesRouting(t *testing.T) {
	// The archive itself fails here, so the project stays and routing resumes.
	stubRoot := t.TempDir()
	d, lch, buf, _ := archiveTestDaemonWith(t, failingRemove{workspace.NewStub(stubRoot)}, stubRoot)
	dir := projectDirIn(t, d, "proj")
	p := cleanupTestProject()
	projectPath := seedCleanupProject(t, dir, p)

	d.dispatchProject(projectPath, p)
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Fatalf("archive launches = %d, want 1.\naudit:\n%s", got, buf.String())
	}

	// The agent's own writeback: success (cleaned: true), leaving the request
	// flag for the daemon to clear.
	done := *p
	done.Cleaned = true
	if err := project.SaveAs(projectPath, &done, project.WriterAgent); err != nil {
		t.Fatalf("agent SaveAs: %v", err)
	}

	lch.closeKind(t, agent.ArchiveAgent)

	if ok, snap := waitFor(t, buf, "cleanup_flag_cleared"); !ok {
		t.Fatalf("cleanup flag never cleared.\naudit:\n%s", snap)
	}
	reloaded, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Cleanup {
		t.Errorf("cleanup flag still set after the archive session ended")
	}
	if !reloaded.Archive {
		t.Errorf("daemon did not set archive: true after a successful cleanup")
	}
	if reloaded.Cleaned {
		t.Errorf("agent's cleaned: true outlived the run")
	}
	if reloaded.UpdatedBy != project.WriterDaemon {
		t.Errorf("clear written by %q, want daemon (so it can't retrigger dispatch)", reloaded.UpdatedBy)
	}
	if reloaded.Status != project.StatusWorking {
		t.Errorf("status = %q, want working — the cleanup must not change it", reloaded.Status)
	}
	// A successful cleanup is not an "incomplete" one.
	if strings.Contains(buf.String(), "archive_incomplete") {
		t.Errorf("archive_incomplete logged for a successful run:\n%s", buf.String())
	}

	// Routing resumed: with the request cleared, the revisit fell through to
	// status:working and dispatched the ready task.
	if ok, snap := waitForWithin(t, buf, "kind=task", 2*time.Second); !ok {
		t.Fatalf("normal routing did not resume after the cleanup.\naudit:\n%s", snap)
	}
	if got := lch.countKind(agent.TaskAgent); got != 1 {
		t.Errorf("task launches after the cleanup = %d, want 1", got)
	}
	// And the revisit did not loop back into another archive agent.
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Errorf("archive launches = %d, want exactly 1", got)
	}
	if got := strings.Count(buf.String(), "cleanup_flag_cleared"); got != 1 {
		t.Errorf("cleanup_flag_cleared logged %d times, want 1", got)
	}
}

// TestArchiveSessionEndWithoutArchiveFlagDoesNotBlock covers the agent giving
// up: the daemon records why, still clears the request, and leaves the project
// alone.
func TestArchiveSessionEndWithoutArchiveFlagDoesNotBlock(t *testing.T) {
	d, lch, buf, _ := archiveTestDaemon(t)
	publishes := stubArchivePublish(t, nil)
	dir := t.TempDir()
	p := cleanupTestProject()
	// status:blocked also proves the request is honoured from any status.
	p.Status = project.StatusBlocked
	p.BlockedReason = "waiting on a human"
	projectPath := seedCleanupProject(t, dir, p)

	d.dispatchProject(projectPath, p)
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Fatalf("archive launches = %d, want 1 (blocked project).\naudit:\n%s", got, buf.String())
	}
	// The wolf belongs to the blocked status, which the cleanup request
	// outranks; it should only appear after the request is cleared.
	if got := lch.countKind(agent.WolfAgent); got != 0 {
		t.Fatalf("wolf launched %d times while a cleanup was requested, want 0", got)
	}

	// Session ends with cleaned still unset — the agent could not finish.
	lch.closeKind(t, agent.ArchiveAgent)

	if ok, snap := waitFor(t, buf, "archive_incomplete"); !ok {
		t.Fatalf("no archive_incomplete entry for an unfinished run.\naudit:\n%s", snap)
	}
	if ok, snap := waitFor(t, buf, "cleanup_flag_cleared"); !ok {
		t.Fatalf("request flag not cleared after an unfinished run.\naudit:\n%s", snap)
	}
	reloaded, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Cleanup {
		t.Errorf("cleanup flag still set after an unfinished run — the daemon would relaunch in a loop")
	}
	if reloaded.Archive {
		t.Errorf("daemon set archive: true for a run that never reported success")
	}
	if *publishes != 0 {
		t.Errorf("daemon pushed %d times for a run that never reported success", *publishes)
	}
	// Not finishing is not a reason to block: the project keeps the status and
	// reason it already had.
	if reloaded.Status != project.StatusBlocked || reloaded.BlockedReason != "waiting on a human" {
		t.Errorf("project state changed by the unfinished cleanup: %+v", reloaded)
	}
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Errorf("archive launches = %d, want exactly 1 (no relaunch)", got)
	}
}

// TestSingleCleanupProducesOneArchiveSession is the end-to-end loop guard, run
// against a live daemon with fsnotify wired up. Between the request landing and
// the daemon clearing it, several project.yaml writes fly past — the agent's
// own `cleaned: true` writeback and the daemon's clear — and none of them may
// produce a second archive session.
func TestSingleCleanupProducesOneArchiveSession(t *testing.T) {
	stubArchivePublish(t, nil)
	root := t.TempDir()
	stubRoot := t.TempDir()
	buf := &safeBuf{}
	a := audit.New(buf)
	lch := &recordingLauncher{}
	d, err := newDaemon(t, []string{root}, a, WithRunner(&runner.Runner{
		Workspaces: workspace.NewStub(stubRoot),
		Launcher:   lch,
		Audit:      a,
		Command:    func(agent.Kind, string) []string { return []string{"true"} },
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = d.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); lch.closeAll(); <-done })

	if ok, snap := waitFor(t, buf, "watch_root"); !ok {
		t.Fatalf("daemon never ready: %s", snap)
	}

	// `:cleanup` writes the request as the agent so the daemon sees the event.
	p := cleanupTestProject()
	projectPath := seedCleanupProject(t, root, p)

	if ok, snap := waitFor(t, buf, "archive_dispatch"); !ok {
		t.Fatalf("cleanup request never dispatched an archive agent.\naudit:\n%s", snap)
	}

	// The agent reports success by rewriting the file — an agent-written event
	// the daemon does NOT filter, still carrying the request flag.
	succeeded := *p
	succeeded.Cleaned = true
	if err := project.SaveAs(projectPath, &succeeded, project.WriterAgent); err != nil {
		t.Fatalf("agent SaveAs: %v", err)
	}
	// Give that event time to be handled before the session ends.
	time.Sleep(200 * time.Millisecond)
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Fatalf("archive launches after the agent's writeback = %d, want 1.\naudit:\n%s", got, buf.String())
	}

	lch.closeKind(t, agent.ArchiveAgent)

	if ok, snap := waitFor(t, buf, "cleanup_flag_cleared"); !ok {
		t.Fatalf("request flag never cleared.\naudit:\n%s", snap)
	}
	// Settle: the daemon's own clear generates one more fsnotify event, and the
	// revisit that follows it re-dispatches the project. Neither may start a
	// second archive agent.
	time.Sleep(300 * time.Millisecond)

	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Errorf("archive sessions for a single :cleanup = %d, want 1.\naudit:\n%s", got, buf.String())
	}
	if got := strings.Count(buf.String(), "archive_dispatch"); got != 1 {
		t.Errorf("archive_dispatch entries = %d, want 1.\naudit:\n%s", got, buf.String())
	}
	if got := strings.Count(buf.String(), "cleanup_flag_cleared"); got != 1 {
		t.Errorf("cleanup_flag_cleared entries = %d, want 1.\naudit:\n%s", got, buf.String())
	}
	reloaded, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Cleanup {
		t.Errorf("cleanup flag still set on disk")
	}
	if !reloaded.Archive {
		t.Errorf("archive flag lost: %+v", reloaded)
	}
}

// TestCleanupDispatchesArchiveAgentUnderACP pins the sandboxed launch shape.
// With an AcpLauncher wired up the archive agent goes through acp-wrapper like
// the other autonomous kinds. It never pushes — the daemon does, on the host —
// so its sandbox gets no egress to the git host.
func TestCleanupDispatchesArchiveAgentUnderACP(t *testing.T) {
	buf := &safeBuf{}
	a := audit.New(buf)
	stubRoot := t.TempDir()
	lch := &recordingLauncher{}
	acp := &recordingLauncher{}
	d, err := newDaemon(t, []string{t.TempDir()}, a, WithRunner(&runner.Runner{
		Workspaces:   workspace.NewStub(stubRoot),
		Launcher:     lch,
		AcpLauncher:  acp,
		Audit:        a,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() { cancel(); acp.closeAll(); lch.closeAll(); _ = d.watcher.Close() })

	dir := t.TempDir()
	p := cleanupTestProject()
	projectPath := seedCleanupProject(t, dir, p)
	d.dispatchProject(projectPath, p)

	if n := len(lch.launched()); n != 0 {
		t.Errorf("tab launcher used %d times for an ACP archive launch, want 0", n)
	}
	specs := acp.launched()
	if len(specs) != 1 || specs[0].Kind != agent.ArchiveAgent {
		t.Fatalf("acp launches = %+v, want exactly one archive launch.\naudit:\n%s", specs, buf.String())
	}
	cmd := specs[0].Command
	// <root>.backup/ is created and mounted read-write (plain path, no :ro).
	backup := control.BackupRoot(dir)
	if fi, err := os.Stat(backup); err != nil || !fi.IsDir() {
		t.Errorf("backup dir %q not created: %v", backup, err)
	}
	if !slices.Contains(cmd, backup) {
		t.Errorf("archive argv missing the backup mount %q: %v", backup, cmd)
	}
	if slices.Contains(cmd, "--policy") {
		t.Errorf("archive argv grants sandbox policies (git host egress?): %v", cmd)
	}
	if !argvHas(cmd, "--kind", "archive") {
		t.Errorf("archive argv missing --kind archive: %v", cmd)
	}
	// The daemon surfaces the sandbox to the TUI only for ACP sessions, so this
	// doubles as the check that the archive key resolves to the right name.
	key := archiveSessionKey(projectPath)
	for _, info := range d.ListSessions() {
		if info.ID != key {
			continue
		}
		if want := filepath.Base(dir) + "-archive"; info.SandboxName != want {
			t.Errorf("archive SandboxName = %q, want %q", info.SandboxName, want)
		}
	}
}

// argvHas reports whether flag appears in argv immediately followed by value.
func argvHas(argv []string, flag, value string) bool {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) && argv[i+1] == value {
			return true
		}
	}
	return false
}

// TestStrandedArchiveSessionReapedOnceCleanedSet covers the reaper's archive
// case: an archive agent that wrote `cleaned: true` has finished, so a
// wrapper still running past the done-grace is stranded and gets closed. Its
// session key carries the "#archive" marker, which the verdict has to strip to
// find the project file at all.
func TestStrandedArchiveSessionReapedOnceCleanedSet(t *testing.T) {
	d, _ := newTestDaemon(t)
	dir := t.TempDir()
	p := cleanupTestProject()
	projectPath := seedCleanupProject(t, dir, p)
	key := archiveSessionKey(projectPath)

	sess := newStubSession("archive-feat-cleanup")
	defer sess.Close()
	if !d.trackSession(key, sess, agent.ArchiveAgent, "", nil) {
		t.Fatal("trackSession returned false")
	}
	entry := sessionEntry{sess: sess, kind: agent.ArchiveAgent, startedAt: time.Now().Add(-2 * sessionDoneGrace)}

	// Still working: cleaned unset, so no stage-complete signal and (within the
	// idle bound) no reap.
	if v := d.strandedVerdict(key, entry); v.reap {
		t.Errorf("archive agent without cleaned:true was reaped: %+v", v)
	}

	done := *p
	done.Cleaned = true
	if err := project.SaveAs(projectPath, &done, project.WriterAgent); err != nil {
		t.Fatalf("SaveAs: %v", err)
	}
	v := d.strandedVerdict(key, entry)
	if !v.reap || v.cause != reapCauseStageComplete {
		t.Errorf("verdict after cleaned:true = %+v, want a stage_complete reap", v)
	}
}

// TestCleanupDrainsThenArchives is X6: with tasks in flight, `cleanup: true`
// admits no new task, keeps the commit queue integrating, and launches the
// archive agent only when the last task and integration are done — from that
// last session's end.
func TestCleanupDrainsThenArchives(t *testing.T) {
	e := newSchedEnv(t, 2)
	e.addTask("a", []string{"gateway/a/**"})
	e.addTask("b", []string{"gateway/b/**"})
	e.pass()
	e.finishTask("a", task.StatusSuccess)
	e.eventually("a integrating", func() bool { return e.integrating() == "a" })
	e.addTask("c", []string{"gateway/c/**"})

	p, _ := project.Load(e.projectPath)
	cleanup := *p
	cleanup.Cleanup = true
	if err := project.Save(e.projectPath, &cleanup); err != nil {
		t.Fatal(err)
	}
	e.d.dispatchProject(e.projectPath, &cleanup)
	if n := e.lch.count(agent.ArchiveAgent); n != 0 {
		t.Fatalf("archive agent launched with work in flight")
	}
	if !strings.Contains(e.buf.String(), "archive_waiting_in_flight") {
		t.Errorf("no archive_waiting_in_flight:\n%s", e.buf.String())
	}

	e.finishCommit("a")
	e.eventually("a's integration routed", func() bool { return !e.d.commitReserved(e.projectPath) })
	if tk := e.task("c"); tk.Status != task.StatusReady {
		t.Errorf("c = %s, want ready: no task is admitted during cleanup", tk.Status)
	}
	if n := e.lch.count(agent.ArchiveAgent); n != 0 {
		t.Fatalf("archive agent launched while b still runs")
	}
	// b finishes; its work still integrates before the archive agent runs.
	e.finishTask("b", task.StatusSuccess)
	e.eventually("b integrating", func() bool { return e.integrating() == "b" })
	if n := e.lch.count(agent.ArchiveAgent); n != 0 {
		t.Fatalf("archive agent launched beside an integration")
	}
	e.finishCommit("b")
	e.eventually("archive agent launched", func() bool { return e.lch.count(agent.ArchiveAgent) == 1 })
	if tk := e.task("b"); tk.Status != task.StatusCommitted {
		t.Errorf("b = %s, want committed before the archive", tk.Status)
	}
	if n := e.lch.count(agent.TaskAgent); n != 2 {
		t.Errorf("task agents started = %d, want 2", n)
	}
}

// failingRemove is a workspace manager whose Remove always fails, so the
// archive aborts with the project left in place.
type failingRemove struct{ *workspace.StubManager }

func (failingRemove) Remove(context.Context, string, bool) error {
	return errors.New("wsp rm exploded")
}

// projectDirIn makes <root>/<name> under the daemon's watched root and returns
// it, so control.Archive's "direct child of the root" check holds.
func projectDirIn(t *testing.T, d *Daemon, name string) string {
	t.Helper()
	dir := filepath.Join(d.roots[0], name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runCleanup dispatches a cleanup request for a project in the daemon's root,
// has the agent optionally report cleaned: true, and ends its session with
// waitErr-free exit.
func runCleanup(t *testing.T, d *Daemon, lch *recordingLauncher, buf *safeBuf, agentSucceeds bool) (dir, projectPath string) {
	t.Helper()
	dir = projectDirIn(t, d, "proj")
	p := cleanupTestProject()
	projectPath = seedCleanupProject(t, dir, p)
	d.dispatchProject(projectPath, p)
	if got := lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Fatalf("archive launches = %d, want 1.\naudit:\n%s", got, buf.String())
	}
	if agentSucceeds {
		done := *p
		done.Cleaned = true
		if err := project.SaveAs(projectPath, &done, project.WriterAgent); err != nil {
			t.Fatalf("agent SaveAs: %v", err)
		}
	}
	lch.closeKind(t, agent.ArchiveAgent)
	return dir, projectPath
}

func TestSuccessfulCleanupArchivesProject(t *testing.T) {
	stubRoot := t.TempDir()
	wm := workspace.NewStub(stubRoot)
	d, lch, buf, _ := archiveTestDaemonWith(t, wm, stubRoot)
	restore := control.SetClock(func() time.Time { return time.Date(2026, 12, 2, 19, 3, 30, 0, time.UTC) })
	defer restore()

	dir, _ := runCleanup(t, d, lch, buf, true)

	if ok, snap := waitFor(t, buf, "archived"); !ok {
		t.Fatalf("no archived event.\naudit:\n%s", snap)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("project dir still in the root after archive: %v", err)
	}
	dest := filepath.Join(control.BackupRoot(d.roots[0]), "proj-20261202-190330")
	if _, err := os.Stat(filepath.Join(dest, project.FileName)); err != nil {
		t.Errorf("archived project missing at %s: %v", dest, err)
	}
	if _, err := os.Stat(filepath.Join(stubRoot, "feat/cleanup")); !os.IsNotExist(err) {
		t.Errorf("wsp workspace not removed: %v", err)
	}
	if strings.Contains(buf.String(), "archive_failed") || strings.Contains(buf.String(), "archive_incomplete") {
		t.Errorf("unexpected failure events:\n%s", buf.String())
	}
	// Nothing relaunches after the directory is gone.
	time.Sleep(100 * time.Millisecond)
	if got := lch.countKind(agent.ArchiveAgent) + lch.countKind(agent.TaskAgent); got != 1 {
		t.Errorf("launches after archive = %d, want only the original cleanup", got)
	}
	if d.cleanupReserved(filepath.Join(dir, project.FileName)) {
		t.Errorf("cleanup reservation leaked")
	}
	// The dispatch backup dir (<root>/proj.backup) the agent's mount needed
	// goes with the project.
	if !strings.Contains(buf.String(), "archive_backup_dir_removed") {
		t.Errorf("no archive_backup_dir_removed:\n%s", buf.String())
	}
	if _, err := os.Stat(dir + ".backup"); !os.IsNotExist(err) {
		t.Errorf("dispatch backup dir left in the root after archive: %v", err)
	}
}

// TestSuccessfulCleanupKeepsNonEmptyBackupDir: the dispatch backup dir is only
// ever removed empty. Contents are unexpected, so they stay, with a warning
// and an audit event, while the archive itself still succeeds.
func TestSuccessfulCleanupKeepsNonEmptyBackupDir(t *testing.T) {
	stubRoot := t.TempDir()
	d, lch, buf, _ := archiveTestDaemonWith(t, workspace.NewStub(stubRoot), stubRoot)
	stray := filepath.Join(d.roots[0], "proj.backup", "stray.txt")
	if err := os.MkdirAll(filepath.Dir(stray), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	runCleanup(t, d, lch, buf, true)

	if ok, snap := waitFor(t, buf, "archive_backup_dir_kept"); !ok {
		t.Fatalf("no archive_backup_dir_kept.\naudit:\n%s", snap)
	}
	if !strings.Contains(buf.String(), "archived") {
		t.Errorf("archive did not succeed:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "archive_backup_dir_removed") {
		t.Errorf("non-empty backup dir reported removed:\n%s", buf.String())
	}
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("contents of the non-empty backup dir lost: %v", err)
	}
}

// TestStartupSweepsDispatchBackupLeftovers: dispatch backup dirs left by
// earlier archives are removed at startup when empty and their project has an
// archive in <root>.backup/; one with contents, and one with no archive, stay.
func TestStartupSweepsDispatchBackupLeftovers(t *testing.T) {
	d, _, buf, _ := archiveTestDaemon(t)
	root := d.roots[0]
	for _, dir := range []string{"kipz.backup", "rex.backup", "full.backup/sub", "live.backup"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{"kipz-20261202-190330", "rex-20261101-010203", "full-20261202-190330"} {
		if err := os.MkdirAll(filepath.Join(control.BackupRoot(root), a), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	d.sweepDispatchBackupDirs(root)

	for _, gone := range []string{"kipz.backup", "rex.backup"} {
		if _, err := os.Stat(filepath.Join(root, gone)); !os.IsNotExist(err) {
			t.Errorf("%s not swept: %v", gone, err)
		}
	}
	for _, kept := range []string{"full.backup/sub", "live.backup"} {
		if _, err := os.Stat(filepath.Join(root, kept)); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}
	out := buf.String()
	if n := strings.Count(out, "archive_backup_dir_removed"); n != 2 {
		t.Errorf("archive_backup_dir_removed events = %d, want 2:\n%s", n, out)
	}
	if !strings.Contains(out, "archive_backup_dir_kept") || !strings.Contains(out, filepath.Join(root, "full.backup")) {
		t.Errorf("no archive_backup_dir_kept for full.backup:\n%s", out)
	}
	// The archives themselves are untouched.
	if entries, _ := os.ReadDir(control.BackupRoot(root)); len(entries) != 3 {
		t.Errorf("backup root entries = %v, want the 3 archives", entries)
	}
}

func TestFailedCleanupDoesNotArchive(t *testing.T) {
	d, lch, buf, _ := archiveTestDaemon(t)
	dir, projectPath := runCleanup(t, d, lch, buf, false)

	if ok, snap := waitFor(t, buf, "archive_incomplete"); !ok {
		t.Fatalf("no archive_incomplete.\naudit:\n%s", snap)
	}
	if _, err := os.Stat(projectPath); err != nil {
		t.Errorf("project moved despite a failed cleanup: %v", err)
	}
	if _, err := os.Stat(control.BackupRoot(d.roots[0])); err == nil {
		entries, _ := os.ReadDir(control.BackupRoot(d.roots[0]))
		if len(entries) != 0 {
			t.Errorf("backup root not empty: %v", entries)
		}
	}
	if strings.Contains(buf.String(), "archived") {
		t.Errorf("archived logged for a failed cleanup:\n%s", buf.String())
	}
	_ = dir
}

func TestArchiveFailureKeepsProject(t *testing.T) {
	stubRoot := t.TempDir()
	d, lch, buf, _ := archiveTestDaemonWith(t, failingRemove{workspace.NewStub(stubRoot)}, stubRoot)
	_, projectPath := runCleanup(t, d, lch, buf, true)

	if ok, snap := waitFor(t, buf, "archive_failed"); !ok {
		t.Fatalf("no archive_failed.\naudit:\n%s", snap)
	}
	if !strings.Contains(buf.String(), "archive_failure_notify") {
		t.Errorf("failure seam not invoked:\n%s", buf.String())
	}
	p, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("project gone after a failed archive: %v", err)
	}
	if p.Cleanup {
		t.Errorf("cleanup flag left set")
	}
	if strings.Contains(buf.String(), "archived") {
		t.Errorf("archived logged despite failure:\n%s", buf.String())
	}
	// The dispatch backup dir stays for the retry.
	if fi, err := os.Stat(filepath.Dir(projectPath) + ".backup"); err != nil || !fi.IsDir() {
		t.Errorf("dispatch backup dir removed after a failed archive: %v", err)
	}
	if strings.Contains(buf.String(), "archive_backup_dir_removed") {
		t.Errorf("archive_backup_dir_removed logged despite failure:\n%s", buf.String())
	}
}
