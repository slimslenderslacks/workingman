package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/scheduler"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

const mergeBranch = "feat/merge"

// mergeEnv is a scheduler- and runner-backed daemon (not Run) over a real git
// workspace whose repo has an origin: a bare repo whose main starts level with
// the project branch. advance moves origin's main ahead of it, as a push by
// someone else would.
type mergeEnv struct {
	t        *testing.T
	d        *Daemon
	lch      *recordingLauncher
	buf      *safeBuf
	sched    *scheduler.Scheduler
	root     string // control dir
	repo     string // shared workspace's gateway repo
	origin   string // bare origin
	projPath string
	n        int
}

func newMergeEnv(t *testing.T) *mergeEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root, stubRoot := t.TempDir(), t.TempDir()
	buf := &safeBuf{}
	a := audit.New(buf)
	lch := &recordingLauncher{}
	sched := scheduler.New()
	stub := workspace.NewGitStub(stubRoot)
	d, err := newDaemon(t, []string{root}, a,
		WithScheduler(sched),
		WithRunner(&runner.Runner{
			Workspaces: stub,
			Launcher:   lch,
			Audit:      a,
			Command:    func(agent.Kind, string) []string { return []string{"true"} },
		}),
	)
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
	if _, err := stub.Create(ctx, mergeBranch, []workspace.Repo{{Identity: "github.com/docker/gateway"}}); err != nil {
		t.Fatalf("provision: %v", err)
	}
	e := &mergeEnv{
		t: t, d: d, lch: lch, buf: buf, sched: sched, root: root,
		repo:     filepath.Join(stubRoot, mergeBranch, "gateway"),
		origin:   t.TempDir(),
		projPath: filepath.Join(root, "project.yaml"),
	}
	e.git(e.origin, "init", "-q", "--bare", "-b", "main")
	e.git(e.repo, "remote", "add", "origin", e.origin)
	e.git(e.repo, "push", "-q", "origin", mergeBranch+":main")
	if err := os.MkdirAll(filepath.Join(root, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.saveProject(func(*project.Project) {})
	return e
}

func (e *mergeEnv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// saveProject writes a working project (tweaked by edit) as an agent would.
func (e *mergeEnv) saveProject(edit func(*project.Project)) {
	e.t.Helper()
	p := &project.Project{
		Description: "merge test",
		Branch:      mergeBranch,
		Status:      project.StatusWorking,
		Repos:       []project.Repo{{Org: "docker", Name: "gateway"}},
	}
	edit(p)
	if err := project.SaveAs(e.projPath, p, project.WriterAgent); err != nil {
		e.t.Fatalf("SaveAs: %v", err)
	}
}

// advance pushes one new commit to origin's main and returns its SHA.
func (e *mergeEnv) advance() string {
	e.t.Helper()
	e.n++
	clone := filepath.Join(e.t.TempDir(), "clone")
	e.git(e.t.TempDir(), "clone", "-q", e.origin, clone)
	e.git(clone, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"commit", "-q", "--allow-empty", "-m", "upstream "+string(rune('a'+e.n)))
	e.git(clone, "push", "-q", "origin", "HEAD:main")
	return e.git(clone, "rev-parse", "HEAD")
}

func (e *mergeEnv) loadProject() *project.Project {
	e.t.Helper()
	p, err := project.Load(e.projPath)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// endMerge ends the live merge session as the agent exiting would, and waits
// for the daemon to have noticed.
func (e *mergeEnv) endMerge(wantEnded int) {
	e.t.Helper()
	e.lch.closeKind(e.t, agent.MergeAgent)
	if ok, snap := waitForCount(e.t, e.buf, "merge_session_ended", wantEnded, 5*time.Second); !ok {
		e.t.Fatalf("merge session end never seen:\n%s", snap)
	}
}

// TestMergePollLaunchesWhenBehind: a working project whose branch lacks
// origin's base tip gets the merge agent, told which repo moved and to what
// commit, in its own session slot; the move is recorded as asked.
func TestMergePollLaunchesWhenBehind(t *testing.T) {
	e := newMergeEnv(t)
	tip := e.advance()

	e.d.onMergePoll(e.projPath)

	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("merge agent launches = %d, want 1\n%s", n, e.buf.String())
	}
	if !e.d.mergeSessionLive(e.projPath) {
		t.Errorf("merge agent not tracked under %q", mergeSessionKey(e.projPath))
	}
	if e.d.projectBusy(e.projPath) {
		t.Errorf("a merge agent in its own slot must not make the project busy")
	}
	if got := e.loadProject().MergeAsked["gateway"]; got != tip {
		t.Errorf("merge_asked[gateway] = %q, want %q", got, tip)
	}
	raw, err := os.ReadFile(filepath.Join(e.root, ".orch", "instructions.md"))
	if err != nil {
		t.Fatalf("instructions: %v", err)
	}
	for _, want := range []string{"origin/main", tip, "gateway", mergeBranch, "What moved"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("instructions missing %q:\n%s", want, raw)
		}
	}
	for _, want := range []string{"merge_behind", "merge_dispatch"} {
		if !strings.Contains(e.buf.String(), want) {
			t.Errorf("audit missing %s:\n%s", want, e.buf.String())
		}
	}
}

// TestMergePollQuietWhenUpToDate: nothing launches while the project branch
// contains origin's base tip — at the start, and again once the tip was merged
// in.
func TestMergePollQuietWhenUpToDate(t *testing.T) {
	e := newMergeEnv(t)
	e.d.onMergePoll(e.projPath)
	tip := e.advance()
	e.git(e.repo, "fetch", "-q", "origin", "main")
	e.git(e.repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false",
		"merge", "-q", "--ff-only", tip)
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 0 {
		t.Fatalf("merge agent launched %d times for a project that contains origin/main", n)
	}
	if m := e.loadProject().MergeAsked; len(m) != 0 {
		t.Errorf("merge_asked = %v, want none", m)
	}
}

// TestMergePollDedupesPerOriginCommit: once asked about a commit the operator
// is not asked again — not while the agent is in flight, not after it ended
// (answered or denied), not after another poll — until origin moves again.
func TestMergePollDedupesPerOriginCommit(t *testing.T) {
	e := newMergeEnv(t)
	e.advance()

	e.d.onMergePoll(e.projPath)
	e.d.onMergePoll(e.projPath) // in flight
	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("launches while in flight = %d, want 1", n)
	}
	if !strings.Contains(e.buf.String(), "merge_agent_in_flight") {
		t.Errorf("audit missing the in-flight skip:\n%s", e.buf.String())
	}

	e.endMerge(1)
	e.d.onMergePoll(e.projPath) // answered: same commit
	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("launches after the agent ended = %d, want 1 (same origin commit)", n)
	}

	tip2 := e.advance()
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 2 {
		t.Fatalf("launches after origin moved again = %d, want 2", n)
	}
	if got := e.loadProject().MergeAsked["gateway"]; got != tip2 {
		t.Errorf("merge_asked[gateway] = %q, want %q", got, tip2)
	}
}

// TestMergeAskedSurvivesRestart: the dedupe is on disk, so a daemon that comes
// up onto an already-asked move does not ask again.
func TestMergeAskedSurvivesRestart(t *testing.T) {
	e := newMergeEnv(t)
	tip := e.advance()
	e.saveProject(func(p *project.Project) { p.MergeAsked = map[string]string{"gateway": tip} })
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 0 {
		t.Fatalf("launched %d times for a commit already asked about", n)
	}
}

// TestMergePollStandsAsideForMergeTask: a merge task (fetch_base) that is
// ready, running or awaiting integration means a merge is in hand; once it is
// committed a later move is asked about again.
func TestMergePollStandsAsideForMergeTask(t *testing.T) {
	e := newMergeEnv(t)
	e.advance()
	taskPath := filepath.Join(e.root, "tasks", "merge-upstream.yaml")
	for _, st := range []task.Status{task.StatusReady, task.StatusRunning, task.StatusSuccess} {
		mustSaveTask(t, taskPath, &task.Task{Name: "merge-upstream", Status: st, FetchBase: true})
		e.d.onMergePoll(e.projPath)
		if n := e.lch.countKind(agent.MergeAgent); n != 0 {
			t.Fatalf("merge agent launched with a %s merge task outstanding", st)
		}
	}
	if !strings.Contains(e.buf.String(), "merge_task_outstanding:merge-upstream") {
		t.Errorf("audit missing the outstanding-task skip:\n%s", e.buf.String())
	}
	// An ordinary task is no merge in hand, and neither is a finished one.
	mustSaveTask(t, taskPath, &task.Task{Name: "merge-upstream", Status: task.StatusCommitted, FetchBase: true})
	mustSaveTask(t, filepath.Join(e.root, "tasks", "other.yaml"), &task.Task{Name: "other", Status: task.StatusReady})
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("launches = %d, want 1 once the merge task is committed", n)
	}
}

// TestMergePollArming: only a working project that has not opted out is
// polled; the poll disarms when the project settles or opts out.
func TestMergePollArming(t *testing.T) {
	e := newMergeEnv(t)
	armed := func() bool { return e.sched.Spec(mergePollKey(e.projPath)) != "" }

	e.d.syncMergePoll(e.projPath, e.loadProject())
	e.d.handlers.Wait() // the arming poll: finished before the test moves upstream
	if got := e.sched.Spec(mergePollKey(e.projPath)); got != mergePollSpec {
		t.Fatalf("working project's merge poll = %q, want %q", got, mergePollSpec)
	}
	for _, tc := range []struct {
		name string
		edit func(*project.Project)
	}{
		{"idle", func(p *project.Project) { p.Status = project.StatusIdle }},
		{"blocked", func(p *project.Project) { p.Status = project.StatusBlocked }},
	} {
		e.d.syncMergePoll(e.projPath, e.loadProject())
		e.d.handlers.Wait()
		p := e.loadProject()
		tc.edit(p)
		e.d.syncMergePoll(e.projPath, p)
		if armed() {
			t.Errorf("%s project still has a merge poll", tc.name)
		}
	}

	off := false
	p := e.loadProject()
	p.MergeUpstream = &off
	e.d.syncMergePoll(e.projPath, p)
	if armed() {
		t.Errorf("merge poll armed for a project with merge_upstream: false")
	}
	// Opted out: a stray tick launches nothing and unregisters.
	e.advance()
	e.saveProject(func(p *project.Project) { p.MergeUpstream = &off })
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 0 {
		t.Errorf("merge agent launched for an opted-out project")
	}
}

// TestMergePollTickFollowsStatus: a tick that finds the project no longer
// working unregisters itself and launches nothing.
func TestMergePollTickFollowsStatus(t *testing.T) {
	e := newMergeEnv(t)
	e.d.syncMergePoll(e.projPath, e.loadProject())
	e.d.handlers.Wait() // the arming poll: finished before the test moves upstream
	e.advance()
	e.saveProject(func(p *project.Project) { p.Status = project.StatusIdle })
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 0 {
		t.Errorf("merge agent launched for an idle project")
	}
	if e.sched.Spec(mergePollKey(e.projPath)) != "" {
		t.Errorf("poll still armed for an idle project")
	}
}

// TestMergeAgentSnapshotAndStop: the live merge session shows in the project's
// snapshot, and `:stop` kills it and drops the poll.
func TestMergeAgentSnapshotAndStop(t *testing.T) {
	e := newMergeEnv(t)
	e.advance()
	e.d.syncMergePoll(e.projPath, e.loadProject())
	e.d.handlers.Wait() // the arming poll: finished before the test moves upstream
	e.d.onMergePoll(e.projPath)
	if n := e.lch.countKind(agent.MergeAgent); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
	live := e.d.projectLive(e.projPath, e.d.liveSessionSnapshots())
	if !live.MergeAgentInFlight {
		t.Errorf("snapshot does not show the merge agent in flight: %+v", live)
	}

	e.saveProject(func(p *project.Project) { p.Status = project.StatusStopped })
	e.d.enforceStopped(e.projPath)
	if ok, snap := waitFor(t, e.buf, "session_end_skipped_stopped"); !ok {
		t.Errorf("stopped merge session never ended:\n%s", snap)
	}
	if e.sched.Spec(mergePollKey(e.projPath)) != "" {
		t.Errorf("merge poll survived :stop")
	}
}
