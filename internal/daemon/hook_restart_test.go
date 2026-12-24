package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
)

// hookRecord writes the session.json a previous daemon's launch of hook kind
// left behind (a project session, no task), its sandbox reported alive by the
// fixture's sbx list, and returns the store holding it.
func (f *hookFixture) hookRecord(t *testing.T, id, kind, version string) session.Store {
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

func (f *hookFixture) setStatus(t *testing.T, mut func(p *project.Project)) *project.Project {
	t.Helper()
	p := f.project(t)
	mut(p)
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	return p
}

// A live hook session found on disk after a restart is adopted in its hook
// slot, holding the run's reservation, and ends through the hook's end
// callback: its result file is read and the plan carries on.
func TestHookRestartAdoptsLiveHook(t *testing.T) {
	f := newHookFixture(t, []string{"critic", "second"})
	f.writeState(t, hookState{Hooks: []hookEntry{{Kind: "critic", Result: hookRunning, Prompt: "v1"}, {Kind: "second", Result: hookPending}}})
	store := f.hookRecord(t, "orch-hook-critic", "critic", "v1")
	f.d.reconcileSessions()

	key := hookSessionKey(f.projectPath, hookAfterPlan, "critic")
	if !f.d.hasSession(key) {
		t.Fatalf("live hook session not adopted under %s:\n%s", key, f.buf.String())
	}
	if f.d.hasSession(f.projectPath) {
		t.Error("hook session adopted into the project's bare slot")
	}
	if !f.d.planHooksInFlight(f.projectPath) {
		t.Error("adopted hook does not hold the run's reservation")
	}
	// The adopted hook is judging the plan: its entry is not orphaned,
	// nothing launches beside it, and the plan stays held.
	f.d.releaseOrphanedPlanHooks(f.projectPath)
	f.d.revisitProject(f.projectPath)
	if e := f.state(t).entry("critic"); e.Result != hookRunning {
		t.Errorf("adopted hook's entry = %+v, want running", e)
	}
	if n := len(f.l.launches("critic")) + f.taskLaunches(); n != 0 {
		t.Errorf("%d launches beside the adopted hook", n)
	}

	writeGateResult(t, runner.HookResultPath(f.projectPath, hookAfterPlan, "critic"), "result: pass\n")
	if err := store.Remove("orch-hook-critic"); err != nil {
		t.Fatal(err)
	}
	f.awaitEnded(t, key)
	if e := f.state(t).entry("critic"); e.Result != runner.HookPass || e.Prompt != "v1" {
		t.Errorf("critic entry after the adopted session ended = %+v, want pass at v1", e)
	}
	if n := len(f.l.launches("second")); n != 1 {
		t.Fatalf("second launches after the adopted critic passed = %d\n%s", n, f.buf.String())
	}
	f.hookEnds(t, "second", "result: pass\n", nil)
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("plan not dispatched after the hooks passed\n%s", f.buf.String())
	}
}

// A hook session whose kind is no longer registered is adopted as unknown,
// allowed to finish, and then blocks the project, whatever it wrote.
func TestHookRestartUnknownKindBlocks(t *testing.T) {
	f := newHookFixture(t, []string{"gone"})
	f.writeState(t, hookState{Hooks: []hookEntry{{Kind: "gone", Result: hookRunning}}})
	store := f.hookRecord(t, "orch-hook-gone", "gone", "v0")
	f.d.reconcileSessions()

	key := hookSessionKey(f.projectPath, hookAfterPlan, "gone")
	var kind string
	f.d.sessionsMu.Lock()
	if e, ok := f.d.sessions[key]; ok {
		kind = e.kind.String()
	}
	f.d.sessionsMu.Unlock()
	if kind != "unknown" {
		t.Fatalf("unregistered hook adopted with kind %q, want unknown:\n%s", kind, f.buf.String())
	}
	if len(auditLines(f.buf, "hook_kind_unregistered")) != 1 {
		t.Errorf("no hook_kind_unregistered event:\n%s", f.buf.String())
	}

	writeGateResult(t, runner.HookResultPath(f.projectPath, hookAfterPlan, "gone"), "result: pass\n")
	if err := store.Remove("orch-hook-gone"); err != nil {
		t.Fatal(err)
	}
	f.awaitEnded(t, key)
	p := f.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "after_plan hook gone cannot run") ||
		!strings.Contains(p.BlockedReason, "no longer registered") {
		t.Errorf("project = %s %q", p.Status, p.BlockedReason)
	}
	if n := f.taskLaunches(); n != 0 {
		t.Errorf("plan dispatched past an unregistered hook")
	}
	if f.d.planHooksInFlight(f.projectPath) {
		t.Error("reservation still held")
	}
}

// A live session of an unregistered kind no hook state has running is not a
// hook of ours, and is not adopted.
func TestHookRestartUnknownKindNotAHook(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.hookRecord(t, "orch-stray", "stray", "")
	f.d.reconcileSessions()
	if f.d.hasSession(hookSessionKey(f.projectPath, hookAfterPlan, "stray")) || f.d.planHooksInFlight(f.projectPath) {
		t.Errorf("an unregistered kind no hook runs was adopted:\n%s", f.buf.String())
	}
}

// An entry at running with no adopted session is reset to pending at startup
// and re-run by the project's next dispatch; the plan stays held meanwhile.
func TestHookRestartReleasesOrphanedRunning(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.writeState(t, hookState{Hooks: []hookEntry{{Kind: "critic", Result: hookRunning}}})
	f.d.releaseOrphanedPlanHooks(f.projectPath)
	if e := f.state(t).entry("critic"); e.Result != hookPending {
		t.Fatalf("orphaned entry = %+v, want pending", e)
	}
	if len(auditLines(f.buf, "hook_released")) != 1 {
		t.Errorf("no hook_released event:\n%s", f.buf.String())
	}
	f.d.revisitProject(f.projectPath)
	if n := len(f.l.launches("critic")); n != 1 {
		t.Fatalf("critic launches after restart = %d, want 1\n%s", n, f.buf.String())
	}
	if n := f.taskLaunches(); n != 0 {
		t.Errorf("task dispatched ahead of the resumed hook")
	}
}

// A revision recorded as owed survives a restart: the next dispatch launches
// the planner with the critique.
func TestHookRestartOwedRevisionRelaunchesPlanner(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.writeState(t, hookState{
		Hooks:     []hookEntry{{Kind: "critic", Result: runner.HookRevise, Summary: "too large"}},
		Revisions: 1,
		Revise:    &hookRevise{Kind: "critic", Summary: "too large", Critique: "split api"},
	})
	f.d.revisitProject(f.projectPath)
	if n := len(f.l.launches(agent.PlanningAgent.String())); n != 1 {
		t.Fatalf("planner launches = %d, want 1\n%s", n, f.buf.String())
	}
	if n := f.taskLaunches(); n != 0 {
		t.Errorf("task dispatched from a plan owed a revision")
	}
	instr, err := os.ReadFile(filepath.Join(filepath.Dir(f.projectPath), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(instr), "split api") {
		t.Errorf("planner instructions miss the critique:\n%s", instr)
	}
}

// `stopped` kills a running hook: its entry goes back to pending, nothing
// relaunches, and `:start` runs it again, once.
func TestHookStoppedResetsAndResumes(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.planningEnds()
	p := f.setStatus(t, func(p *project.Project) { p.Status = project.StatusStopped })
	f.d.dispatchProject(f.projectPath, p)
	f.awaitEnded(t, hookSessionKey(f.projectPath, hookAfterPlan, "critic"))

	if e := f.state(t).entry("critic"); e.Result != hookPending {
		t.Errorf("critic entry after stop = %+v, want pending", e)
	}
	if f.d.planHooksInFlight(f.projectPath) {
		t.Error("reservation still held after stop")
	}
	if n := len(f.l.launches("critic")); n != 1 {
		t.Errorf("critic relaunched on a stopped project")
	}

	p = f.setStatus(t, func(p *project.Project) { p.Status = project.StatusWorking })
	f.d.dispatchProject(f.projectPath, p)
	if !gateEventually(func() bool { return len(f.l.launches("critic")) == 2 }) {
		t.Fatalf("critic launches after :start = %d, want 2\n%s", len(f.l.launches("critic")), f.buf.String())
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.l.launches("critic")); n != 2 || f.taskLaunches() != 0 {
		t.Errorf("after :start: %d critic launches, %d task launches; want 2, 0", n, f.taskLaunches())
	}
}

// A restart onto a stopped project with an entry at running and no session
// left puts the entry back to pending (enforceStopped).
func TestHookStoppedOrphanReleased(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.writeState(t, hookState{Hooks: []hookEntry{{Kind: "critic", Result: hookRunning}}})
	p := f.setStatus(t, func(p *project.Project) { p.Status = project.StatusStopped })
	f.d.dispatchProject(f.projectPath, p)
	if e := f.state(t).entry("critic"); e.Result != hookPending {
		t.Errorf("critic entry on a stopped project = %+v, want pending", e)
	}
}

// `cleanup` pre-empts a running hook: the session is killed, its entry goes
// back to pending and the run's reservation is released.
func TestHookCleanupPreempts(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.planningEnds()
	p := f.setStatus(t, func(p *project.Project) { p.Cleanup = true })
	f.d.dispatchProject(f.projectPath, p)
	f.awaitEnded(t, hookSessionKey(f.projectPath, hookAfterPlan, "critic"))
	if e := f.state(t).entry("critic"); e.Result != hookPending {
		t.Errorf("critic entry after cleanup = %+v, want pending", e)
	}
	if f.d.planHooksInFlight(f.projectPath) {
		t.Error("reservation still held after cleanup")
	}
	if len(auditLines(f.buf, "hook_preempted")) != 1 {
		t.Errorf("no hook_preempted event:\n%s", f.buf.String())
	}
	if n := len(f.l.launches("critic")); n != 1 {
		t.Errorf("critic relaunched under cleanup")
	}
}

// The reaper's Done condition for a hook is its result file; past
// sessionDoneGrace a lingering session is force-closed, and the hook is
// judged on what it wrote even though the forced close ends it with an
// error.
func TestHookReaperDoneOnResultFile(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.planningEnds()
	key := hookSessionKey(f.projectPath, hookAfterPlan, "critic")

	f.d.sessionsMu.Lock()
	e := f.d.sessions[key]
	e.startedAt = time.Now().Add(-2 * sessionDoneGrace)
	f.d.sessions[key] = e
	f.d.sessionsMu.Unlock()

	if f.d.stageComplete(key, e) {
		t.Fatal("hook stage complete before its result file exists")
	}
	if v := f.d.strandedVerdict(key, e); v.reap {
		t.Fatalf("hook reaped with no result file: %+v", v)
	}
	writeGateResult(t, runner.HookResultPath(f.projectPath, hookAfterPlan, "critic"), "result: pass\n")
	if !f.d.stageComplete(key, e) {
		t.Fatal("hook stage not complete once its result file exists")
	}
	if v := f.d.strandedVerdict(key, e); !v.reap || v.cause != reapCauseStageComplete {
		t.Fatalf("verdict past sessionDoneGrace = %+v, want stage_complete reap", v)
	}
	f.hookEnds(t, "critic", "", errors.New("signal: terminated"))
	if e := f.state(t).entry("critic"); e.Result != runner.HookPass {
		t.Errorf("critic entry after a forced close = %+v, want pass", e)
	}
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("plan not dispatched after the forced close\n%s", f.buf.String())
	}
}
