package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// gateRecord writes the session.json a previous daemon's gate launch of kind
// on task api left behind, its sandbox reported alive by the fixture's sbx
// list, and returns the store holding it.
func (f *gateFixture) gateRecord(t *testing.T, id, kind, version string) session.Store {
	t.Helper()
	root, err := f.d.runner.ResolveSessionsRoot()
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.Write(session.Session{
		ID:            id,
		SandboxName:   "sb-" + id,
		Status:        session.StatusRunning,
		CreatedAt:     now,
		UpdatedAt:     now,
		ProjectPath:   f.projectPath,
		TaskPath:      f.taskPath,
		Kind:          kind,
		PromptVersion: version,
	}); err != nil {
		t.Fatal(err)
	}
	f.d.sbxList = &sbx.ListCache{Client: sbx.Client{Attempts: 1, Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(`[{"name":"sb-` + id + `"}]`), nil, nil
	}}}
	return store
}

// writeGateResult writes a gate's result file, as the gate in its sandbox
// would, into the dir its launch created.
func writeGateResult(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// awaitEnded waits for the end callback of the session tracked under key.
func (f *gateFixture) awaitEnded(t *testing.T, key string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case k := <-f.ended:
			if k == key {
				return
			}
		case <-deadline:
			t.Fatalf("session %s never ended:\n%s", key, f.buf.String())
		}
	}
}

// A live gate session found on disk after a restart is adopted in its gate
// slot, holding the task's token, and ends through the gate's end callback:
// its result file is read and the gates carry on.
func TestGateRestartAdoptsLiveGate(t *testing.T) {
	now := time.Now()
	f := newGateFixture(t, []string{"scan"}, task.Task{
		SucceededAt: &now,
		Gates:       []task.Gate{{Kind: "scan", Result: task.GateRunning, Prompt: "v1"}},
	})
	store := f.gateRecord(t, "orch-gate-scan", "scan", "v1")
	f.d.reconcileSessions()

	key := gateSessionKey(f.projectPath, "api", "scan")
	if !f.d.hasSession(key) {
		t.Fatalf("live gate session not adopted under %s:\n%s", key, f.buf.String())
	}
	if f.d.hasSession(taskSessionKey(f.projectPath, "api")) {
		t.Error("gate session adopted into the task agent's slot")
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use after adoption = %d, want 1 (the gate run holds the task's)", n)
	}
	// The adopted gate is judging the task: its entry is not orphaned, and
	// nothing launches a second gate beside it.
	f.d.releaseOrphanedGates(f.projectPath)
	f.d.resumeHeldGates(f.projectPath, f.project(t))
	if g := f.task(t).Gate("scan"); g.Result != task.GateRunning {
		t.Errorf("adopted gate's entry = %+v, want running", g)
	}
	if n := len(f.l.launches("scan")); n != 0 {
		t.Errorf("scan launched %d times beside the adopted session", n)
	}

	writeGateResult(t, runner.GateResultPath(f.projectPath, "api", "scan"), "result: pass\n")
	if err := store.Remove("orch-gate-scan"); err != nil {
		t.Fatal(err)
	}
	f.awaitEnded(t, key)

	if g := f.task(t).Gate("scan"); g.Result != task.GatePass || g.Prompt != "v1" {
		t.Errorf("scan entry after the adopted session ended = %+v, want pass at v1", g)
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use after the last gate = %d, want 0", n)
	}
	if !gateEventually(func() bool { return len(f.l.launches(agent.CommitAgent.String())) == 1 }) {
		t.Errorf("commit agent not started after the adopted gate passed\n%s", f.buf.String())
	}
}

// A gate session whose kind is no longer registered is adopted as unknown,
// allowed to finish, and is then a failed gate run, whatever it wrote: the
// task's normal retry, one attempt spent.
func TestGateRestartUnknownKindFails(t *testing.T) {
	now := time.Now()
	f := newGateFixture(t, []string{"gone"}, task.Task{
		SucceededAt: &now,
		Gates:       []task.Gate{{Kind: "gone", Result: task.GateRunning}},
	})
	store := f.gateRecord(t, "orch-gate-gone", "gone", "v0")
	f.d.reconcileSessions()

	key := gateSessionKey(f.projectPath, "api", "gone")
	var kind string
	f.d.sessionsMu.Lock()
	if e, ok := f.d.sessions[key]; ok {
		kind = e.kind.String()
	}
	f.d.sessionsMu.Unlock()
	if kind != "unknown" {
		t.Fatalf("unregistered gate adopted with kind %q, want unknown:\n%s", kind, f.buf.String())
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use = %d, want 1", n)
	}
	if len(auditLines(f.buf, "gate_kind_unregistered")) != 1 {
		t.Errorf("no gate_kind_unregistered event:\n%s", f.buf.String())
	}

	// Its verdict does not count: the kind is gone.
	writeGateResult(t, runner.GateResultPath(f.projectPath, "api", "gone"), "result: pass\n")
	if err := store.Remove("orch-gate-gone"); err != nil {
		t.Fatal(err)
	}
	f.awaitEnded(t, key)

	tk := f.task(t)
	g := tk.Gate("gone")
	if g == nil || g.Result != task.GateFail || !strings.Contains(g.Summary, "no longer registered") {
		t.Errorf("gone entry = %+v, want a fail naming the unregistered kind", g)
	}
	if tk.Attempts != 1 || tk.SucceededAt != nil {
		t.Errorf("task after the unknown gate ended = %s attempts %d succeeded_at %v, want a retry", tk.Status, tk.Attempts, tk.SucceededAt)
	}
	if tk.Status != task.StatusReady && tk.Status != task.StatusRunning {
		t.Errorf("task status = %s, want ready or relaunched", tk.Status)
	}
}

// A live session of an unregistered kind whose task has no gates: entry for
// it is not a gate of ours, and is not adopted.
func TestGateRestartUnknownKindNotAGate(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{
		Gates: []task.Gate{{Kind: "scan", Result: task.GatePending}},
	})
	f.gateRecord(t, "orch-stray", "stray", "")
	f.d.reconcileSessions()
	if f.d.hasSession(gateSessionKey(f.projectPath, "api", "stray")) || f.d.tokensInUse() != 0 {
		t.Errorf("an unregistered kind with no gates: entry was adopted:\n%s", f.buf.String())
	}
}

// A gates: entry at running with no adopted session is reset to pending at
// startup and re-run by the project's next dispatch.
func TestGateRestartReleasesOrphanedRunning(t *testing.T) {
	now := time.Now()
	f := newGateFixture(t, []string{"scan", "lint"}, task.Task{
		SucceededAt: &now,
		Gates: []task.Gate{
			{Kind: "scan", Result: task.GatePass, Prompt: "v1", At: &now},
			{Kind: "lint", Result: task.GateRunning, Prompt: "v1", At: &now},
		},
	})
	f.d.reconcileSessions()
	f.d.releaseOrphanedGates(f.projectPath)

	tk := f.task(t)
	if g := tk.Gate("lint"); g.Result != task.GatePending || g.At != nil {
		t.Errorf("orphaned lint entry = %+v, want pending", g)
	}
	if g := tk.Gate("scan"); g.Result != task.GatePass {
		t.Errorf("passed scan entry = %+v, want it kept", g)
	}
	if len(auditLines(f.buf, "gate_released")) != 1 {
		t.Errorf("no gate_released event:\n%s", f.buf.String())
	}

	f.d.dispatchProject(f.projectPath, f.project(t))
	if n, m := len(f.l.launches("lint")), len(f.l.launches("scan")); n != 1 || m != 0 {
		t.Fatalf("launches after the dispatch: lint %d scan %d, want lint 1 scan 0\n%s", n, m, f.buf.String())
	}
	if g := f.task(t).Gate("lint"); g.Result != task.GateRunning {
		t.Errorf("lint entry after resume = %+v, want running", g)
	}
	if n := f.d.tokensInUse(); n != 1 {
		t.Errorf("tokens in use = %d, want 1", n)
	}
	// A second observation finds the gate running and starts nothing.
	f.d.dispatchProject(f.projectPath, f.project(t))
	if n := len(f.l.launches("lint")); n != 1 {
		t.Errorf("lint launches after a second dispatch = %d, want 1", n)
	}

	f.gateEnds(t, "lint", "result: pass\n", nil)
	if !gateEventually(func() bool { return len(f.l.launches(agent.CommitAgent.String())) == 1 }) {
		t.Errorf("commit agent not started after the resumed gate passed\n%s", f.buf.String())
	}
}

// A resumed gate run takes a token like any other: with none free under the
// cap, the project is deferred and revisited when one is released.
func TestGateRestartResumeRespectsCap(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{
		Gates: []task.Gate{{Kind: "scan", Result: task.GatePending}},
	})
	f.d.maxParallelTasks = 1
	f.d.takeToken("/elsewhere/tasks/other.yaml")
	f.d.resumeHeldGates(f.projectPath, f.project(t))
	if n := len(f.l.launches("scan")); n != 0 {
		t.Fatalf("scan launched over the cap")
	}
	f.d.tokenMu.Lock()
	deferred := slices.Contains(f.d.capDeferred, f.projectPath)
	f.d.tokenMu.Unlock()
	if !deferred {
		t.Error("project not deferred for the cap")
	}
	f.d.releaseToken("/elsewhere/tasks/other.yaml")
	if !gateEventually(func() bool { return len(f.l.launches("scan")) == 1 }) {
		t.Errorf("scan not resumed once a token was released\n%s", f.buf.String())
	}
}

// `stopped` kills a gate session; its entry goes back to pending, its token
// is released, and nothing more runs until `:start`, when the gate re-runs.
func TestGateStoppedResetsAndResumes(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{})
	f.taskEnds()
	if n := len(f.l.launches("scan")); n != 1 {
		t.Fatalf("scan launches = %d", n)
	}
	p := f.project(t)
	p.Status = project.StatusStopped
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.d.dispatchProject(f.projectPath, p)
	f.awaitEnded(t, gateSessionKey(f.projectPath, "api", "scan"))

	tk := f.task(t)
	if g := tk.Gate("scan"); g.Result != task.GatePending || tk.Status != task.StatusSuccess || tk.Attempts != 0 {
		t.Errorf("task after stop = %s attempts %d gates %+v, want success with scan pending", tk.Status, tk.Attempts, tk.Gates)
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use after stop = %d, want 0", n)
	}
	if n := len(f.l.launches("scan")); n != 1 {
		t.Errorf("scan relaunched on a stopped project")
	}

	p.Status = project.StatusWorking
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.d.dispatchProject(f.projectPath, p)
	// The stopped gate's end revisits the project too, on a goroutine of its
	// own: whichever dispatch resumes the gate, it is resumed once.
	if !gateEventually(func() bool { return len(f.l.launches("scan")) == 2 }) {
		t.Fatalf("scan launches after :start = %d, want 2\n%s", len(f.l.launches("scan")), f.buf.String())
	}
	if g := f.task(t).Gate("scan"); g.Result != task.GateRunning {
		t.Errorf("scan entry after :start = %+v", g)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(auditLines(f.buf, "task_gates_resumed")); n != 1 || len(f.l.launches("scan")) != 2 {
		t.Errorf("gate resumed %d times, %d launches; want once", n, len(f.l.launches("scan")))
	}
}

// A restart onto a stopped project with a gate entry at running and no
// session left puts the entry back to pending (enforceStopped).
func TestGateStoppedOrphanReleased(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{
		Gates: []task.Gate{{Kind: "scan", Result: task.GateRunning}},
	})
	p := f.project(t)
	p.Status = project.StatusStopped
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.d.dispatchProject(f.projectPath, p)
	if g := f.task(t).Gate("scan"); g.Result != task.GatePending {
		t.Errorf("scan entry on a stopped project = %+v, want pending", g)
	}
}

// `cleanup` pre-empts a gate rather than draining it: the session is killed,
// its entry goes back to pending and its token is released, so the drain is
// not held by a task the gate keeps out of the commit queue.
func TestGateCleanupPreempts(t *testing.T) {
	f := newGateFixture(t, []string{"scan", "lint"}, task.Task{})
	f.taskEnds()
	key := gateSessionKey(f.projectPath, "api", "scan")
	p := f.project(t)
	p.Cleanup = true
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.d.dispatchProject(f.projectPath, p)
	f.awaitEnded(t, key)

	tk := f.task(t)
	if g := tk.Gate("scan"); g.Result != task.GatePending || tk.Status != task.StatusSuccess {
		t.Errorf("task after cleanup = %s gates %+v, want success with scan pending", tk.Status, tk.Gates)
	}
	if n := f.d.tokensInUse(); n != 0 {
		t.Errorf("tokens in use after cleanup = %d, want 0", n)
	}
	if n, m := len(f.l.launches("scan")), len(f.l.launches("lint")); n != 1 || m != 0 {
		t.Errorf("gate launches during cleanup: scan %d lint %d", n, m)
	}
	if len(auditLines(f.buf, "gate_preempted")) != 1 {
		t.Errorf("no gate_preempted event:\n%s", f.buf.String())
	}
	if f.d.projectBusy(f.projectPath) && f.d.hasSession(key) {
		t.Error("the killed gate still holds the drain")
	}
}

// The reaper's Done condition for a gate is its result file: until it exists
// the gate is working, after it a session that lingers past sessionDoneGrace
// is force-closed, and the gate is judged on what it wrote even when its
// session ends with the error a forced close gives.
func TestGateReaperDoneOnResultFile(t *testing.T) {
	f := newGateFixture(t, []string{"scan"}, task.Task{})
	f.taskEnds()
	key := gateSessionKey(f.projectPath, "api", "scan")

	f.d.sessionsMu.Lock()
	e := f.d.sessions[key]
	e.startedAt = time.Now().Add(-2 * sessionDoneGrace)
	f.d.sessions[key] = e
	f.d.sessionsMu.Unlock()

	if f.d.stageComplete(key, e) {
		t.Fatal("gate stage complete before its result file exists")
	}
	if v := f.d.strandedVerdict(key, e); v.reap {
		t.Fatalf("gate reaped with no result file: %+v", v)
	}
	if err := os.WriteFile(runner.GateResultPath(f.projectPath, "api", "scan"), []byte("result: pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !f.d.stageComplete(key, e) {
		t.Fatal("gate stage not complete once its result file exists")
	}
	v := f.d.strandedVerdict(key, e)
	if !v.reap || v.cause != reapCauseStageComplete {
		t.Fatalf("verdict past sessionDoneGrace = %+v, want stage_complete reap", v)
	}
	// A task agent's slot is not a gate's.
	if _, _, _, ok := splitGateKey(taskSessionKey(f.projectPath, "api")); ok {
		t.Error("splitGateKey took a task agent key for a gate's")
	}

	// The forced close ends the session with an error; the verdict stands.
	f.gateEnds(t, "scan", "", errors.New("signal: terminated"))
	if g := f.task(t).Gate("scan"); g.Result != task.GatePass {
		t.Errorf("scan entry after a forced close = %+v, want pass", g)
	}
	if n := len(f.l.launches("scan")); n != 1 {
		t.Errorf("scan launches = %d, want 1 (a forced close after a verdict is no infra failure)", n)
	}
}

func TestSplitGateKey(t *testing.T) {
	pp := "/orch/stream/project.yaml"
	p, name, kind, ok := splitGateKey(gateSessionKey(pp, "api", "security-review"))
	if !ok || p != pp || name != "api" || kind != "security-review" {
		t.Errorf("splitGateKey = %q %q %q %v", p, name, kind, ok)
	}
	for _, key := range []string{pp, taskSessionKey(pp, "api"), commitSessionKey(pp), pp + "#task::x", pp + "#task:api:"} {
		if _, _, _, ok := splitGateKey(key); ok {
			t.Errorf("splitGateKey(%q) ok", key)
		}
	}
}
