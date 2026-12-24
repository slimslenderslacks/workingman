package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// newIdleFixture is a hook fixture whose project has the given before_idle
// hooks and whose only task, api, is committed: the next scheduling pass
// would complete it.
func newIdleFixture(t *testing.T, hooks []string) *hookFixture {
	t.Helper()
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	return newPipelineFixture(t, &project.Pipeline{BeforeIdle: hooks}, task.Task{Status: task.StatusCommitted, CompletedAt: &at})
}

// idleEnds ends the latest before_idle session of kind with result.
func (f *hookFixture) idleEnds(t *testing.T, kind, result string, err error) {
	t.Helper()
	f.pointHookEnds(t, hookBeforeIdle, kind, result, err)
}

func (f *hookFixture) idleState(t *testing.T) *hookState {
	t.Helper()
	return f.pointStateOf(t, hookBeforeIdle)
}

// commitTask moves the task file name to committed, as an integration does.
func (f *hookFixture) commitTask(t *testing.T, name string) {
	t.Helper()
	now := time.Now()
	if err := task.Update(filepath.Join(filepath.Dir(f.projectPath), "tasks", name+".yaml"), func(cur *task.Task) bool {
		cur.Status, cur.CompletedAt = task.StatusCommitted, &now
		return true
	}); err != nil {
		t.Fatal(err)
	}
}

// before_idle hooks run in order before a fully committed project
// completes, holding the completion; once they all pass it goes idle and
// the state is cleared.
func TestBeforeIdleHooksPassCompletes(t *testing.T) {
	f := newIdleFixture(t, []string{"critic", "second"})
	f.writePointState(t, hookBeforeIdle, hookState{Rounds: 2})
	f.d.schedule(f.projectPath, f.project(t))

	specs := f.l.launches("critic")
	if len(specs) != 1 || len(f.l.launches("second")) != 0 {
		t.Fatalf("launches: critic %d, second %d\n%s", len(specs), len(f.l.launches("second")), f.buf.String())
	}
	ws := workspaces(specs[0].Command)
	if len(ws) != 2 || ws[0] != filepath.Dir(f.projectPath) || !strings.HasSuffix(ws[1], runner.ReadOnlySuffix) {
		t.Errorf("hook workspaces = %v", ws)
	}
	instr, err := os.ReadFile(filepath.Join(filepath.Dir(f.projectPath), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := runner.HookResultPath(f.projectPath, hookBeforeIdle, "critic"); !strings.Contains(string(instr), want) {
		t.Errorf("instructions do not name the before_idle result file %s:\n%s", want, instr)
	}
	s := f.idleState(t)
	if s.Graph == "" || s.Rounds != 2 || len(s.Hooks) != 2 || s.Hooks[0].Result != hookRunning || s.Hooks[1].Result != hookPending {
		t.Fatalf("state after launch = %+v", s)
	}

	// Held: another pass neither completes the project nor runs the hook
	// twice.
	f.d.schedule(f.projectPath, f.project(t))
	if p := f.project(t); p.Status != project.StatusWorking {
		t.Fatalf("project = %s while its before_idle hooks run", p.Status)
	}
	if n := len(f.l.launches("critic")); n != 1 {
		t.Fatalf("critic launches = %d, want 1", n)
	}
	if len(auditLines(f.buf, "dispatch_deferred_idle_hooks")) == 0 {
		t.Errorf("no dispatch_deferred_idle_hooks event:\n%s", f.buf.String())
	}

	f.idleEnds(t, "critic", "result: pass\nsummary: fine\n", nil)
	if n := len(f.l.launches("second")); n != 1 {
		t.Fatalf("second launches after critic passed = %d\n%s", n, f.buf.String())
	}
	if p := f.project(t); p.Status != project.StatusWorking {
		t.Fatalf("project = %s with a before_idle hook still to run", p.Status)
	}
	f.idleEnds(t, "second", "result: pass\n", nil)
	if p := f.project(t); p.Status != project.StatusIdle {
		t.Fatalf("project = %s %q after every before_idle hook passed, want idle\n%s", p.Status, p.BlockedReason, f.buf.String())
	}
	if s := f.idleState(t); s.next([]string{"critic", "second"}) != "" || s.Graph == "" || s.Rounds != 0 {
		t.Errorf("state after completion = %+v, want every hook passed on the graph, rounds reset", s)
	}
	if f.d.hooksInFlight(f.projectPath, hookBeforeIdle) {
		t.Error("the run's reservation is still held")
	}
	if len(auditLines(f.buf, "idle_hooks_passed")) != 1 {
		t.Errorf("no idle_hooks_passed event:\n%s", f.buf.String())
	}
}

// A fail writes the tasks it lists as ready tasks, the project stays
// working and dispatches them. (Once they are committed the graph's
// fingerprint has changed, and the hooks judge it afresh:
// TestBeforeIdleStalePassReruns.)
func TestBeforeIdleHookFailAddsTasks(t *testing.T) {
	f := newIdleFixture(t, []string{"critic"})
	f.d.schedule(f.projectPath, f.project(t))
	f.idleEnds(t, "critic", `result: fail
summary: api has no tests
tasks:
  - name: Add API tests
    description: Add tests for the api handlers.
    depends_on: [api, nope]
    touches: [gateway/api/**]
  - name: api
    description: Document the api.
    depends_on: [Add API tests, api]
  - name: empty
`, nil)

	p := f.project(t)
	if p.Status != project.StatusWorking {
		t.Fatalf("project = %s %q after a fail with tasks, want working", p.Status, p.BlockedReason)
	}
	tasksDir := filepath.Join(filepath.Dir(f.projectPath), "tasks")
	tests, err := task.Load(filepath.Join(tasksDir, "add-api-tests.yaml"))
	if err != nil {
		t.Fatalf("first hook task not written: %v\n%s", err, f.buf.String())
	}
	if (tests.Status != task.StatusReady && tests.Status != task.StatusRunning) || tests.Attempts != 0 || tests.Description != "Add tests for the api handlers." ||
		!slices.Equal(tests.DependsOn, []string{"api"}) || tests.Touches == nil || (*tests.Touches)[0] != "gateway/api/**" ||
		tests.Source == nil || tests.Source.Kind != hookSourceKind || tests.Source.Ref != "critic" {
		t.Errorf("first hook task = %+v", tests)
	}
	doc, err := task.Load(filepath.Join(tasksDir, "api-2.yaml"))
	if err != nil {
		t.Fatalf("second hook task (renamed from api) not written: %v", err)
	}
	if !slices.Equal(doc.DependsOn, []string{"add-api-tests", "api"}) {
		// The hook's own name for its first task, and the project's api
		// (it wins over the hook's task of the same name, now api-2).
		t.Errorf("second hook task depends_on = %v, want the first by its new name", doc.DependsOn)
	}
	if _, err := os.Stat(filepath.Join(tasksDir, "empty.yaml")); err == nil {
		t.Error("a task with no description was written")
	}
	if s := f.idleState(t); s.Rounds != 1 || len(s.Hooks) != 0 || s.Graph != "" {
		t.Errorf("state after the fail = %+v, want round 1 and nothing else", s)
	}
	if !gateEventually(func() bool { return len(f.l.launches(agent.TaskAgent.String())) == 1 }) {
		t.Fatalf("task launches after the fail = %d, want 1\n%s", len(f.l.launches(agent.TaskAgent.String())), f.buf.String())
	}
	if len(auditLines(f.buf, "hook_tasks_added")) != 1 || len(auditLines(f.buf, "hook_task_dep_dropped")) != 1 {
		t.Errorf("missing hook_tasks_added or hook_task_dep_dropped:\n%s", f.buf.String())
	}

}

// A fail on a project that is idle (a manual task landed on it) puts it back
// to working for its new tasks.
func TestBeforeIdleHookFailOnIdleProject(t *testing.T) {
	f := newIdleFixture(t, []string{"critic"})
	p := f.setStatus(t, func(p *project.Project) { p.Status = project.StatusIdle })
	f.d.schedulePass(f.projectPath, p, passOpts{complete: true})
	if n := len(f.l.launches("critic")); n != 1 {
		t.Fatalf("critic launches = %d, want 1\n%s", n, f.buf.String())
	}
	f.idleEnds(t, "critic", "result: fail\nsummary: x\ntasks:\n  - name: fix\n    description: Fix it.\n", nil)
	if p := f.project(t); p.Status != project.StatusWorking {
		t.Errorf("project = %s, want working", p.Status)
	}
}

// A fail that lists no usable task blocks the project, and so does one past
// the round budget, which writes none of its tasks.
func TestBeforeIdleHookFailBlocks(t *testing.T) {
	t.Run("no tasks", func(t *testing.T) {
		f := newIdleFixture(t, []string{"critic"})
		f.d.schedule(f.projectPath, f.project(t))
		f.idleEnds(t, "critic", "result: fail\nsummary: the docs are stale\n", nil)
		p := f.project(t)
		if want := "before_idle hook critic failed the project and listed no task to fix it: the docs are stale"; p.Status != project.StatusBlocked || p.BlockedReason != want {
			t.Errorf("project = %s %q, want blocked %q", p.Status, p.BlockedReason, want)
		}
		if e := f.idleState(t).entry("critic"); e == nil || e.Result != runner.HookFail {
			t.Errorf("critic entry = %+v, want fail", e)
		}
	})
	t.Run("rounds exhausted", func(t *testing.T) {
		f := newIdleFixture(t, []string{"critic"})
		f.writePointState(t, hookBeforeIdle, hookState{Rounds: maxIdleRounds})
		f.d.schedule(f.projectPath, f.project(t))
		f.idleEnds(t, "critic", "result: fail\nsummary: still no tests\ntasks:\n  - name: more\n    description: More tests.\n", nil)
		p := f.project(t)
		if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "still fails the project after 3 rounds") {
			t.Errorf("project = %s %q", p.Status, p.BlockedReason)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.projectPath), "tasks", "more.yaml")); err == nil {
			t.Error("a task was written past the round budget")
		}
		if s := f.idleState(t); s.Rounds != 0 {
			t.Errorf("rounds after the block = %d, want 0", s.Rounds)
		}
	})
}

// A hook with no verdict blocks the project; its entry stays unjudged, so it
// runs again once the project is unblocked, and its pass then completes it.
func TestBeforeIdleHookNoVerdictBlocks(t *testing.T) {
	f := newIdleFixture(t, []string{"critic"})
	f.d.schedule(f.projectPath, f.project(t))
	f.idleEnds(t, "critic", "", nil)
	p := f.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "before_idle hook critic failed: it ended without writing its result file") {
		t.Fatalf("project = %s %q", p.Status, p.BlockedReason)
	}
	if e := f.idleState(t).entry("critic"); e == nil || e.Result != hookPending {
		t.Errorf("critic entry = %+v, want pending", e)
	}
	p = f.setStatus(t, func(p *project.Project) { p.Status, p.BlockedReason = project.StatusWorking, "" })
	f.d.dispatchProject(f.projectPath, p)
	if !gateEventually(func() bool { return len(f.l.launches("critic")) == 2 }) {
		t.Fatalf("critic launches after unblock = %d, want 2\n%s", len(f.l.launches("critic")), f.buf.String())
	}
	f.idleEnds(t, "critic", "result: pass\n", nil)
	if p := f.project(t); p.Status != project.StatusIdle {
		t.Errorf("project = %s, want idle", p.Status)
	}
}

// A before_idle hook that is missing or of another shape blocks the project
// before any hook runs.
func TestBeforeIdleHookMissingKind(t *testing.T) {
	f := newIdleFixture(t, []string{"critic", "scan"})
	f.d.schedule(f.projectPath, f.project(t))
	p := f.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "before_idle hook scan cannot run") {
		t.Errorf("project = %s %q", p.Status, p.BlockedReason)
	}
	if n := len(f.l.launches("critic")); n != 0 {
		t.Errorf("critic ran beside an unusable hook")
	}
	if f.d.hooksInFlight(f.projectPath, hookBeforeIdle) {
		t.Error("the run's reservation is still held")
	}
}

// Hooks that passed on another graph run again: the fingerprint changed.
func TestBeforeIdleStalePassReruns(t *testing.T) {
	f := newIdleFixture(t, []string{"critic"})
	f.writePointState(t, hookBeforeIdle, hookState{Graph: "old", Hooks: []hookEntry{{Kind: "critic", Result: runner.HookPass}}})
	f.d.schedule(f.projectPath, f.project(t))
	if n := len(f.l.launches("critic")); n != 1 {
		t.Fatalf("critic launches on a changed graph = %d, want 1", n)
	}
	if s := f.idleState(t); s.Graph == "old" {
		t.Errorf("state kept the old graph: %+v", s)
	}
}

// A project without before_idle hooks completes as before, writing no state.
func TestNoBeforeIdleHooksCompletesDirectly(t *testing.T) {
	f := newIdleFixture(t, nil)
	f.d.schedule(f.projectPath, f.project(t))
	if p := f.project(t); p.Status != project.StatusIdle {
		t.Errorf("project = %s, want idle", p.Status)
	}
	if _, err := os.Stat(hookStatePath(f.projectPath, hookBeforeIdle)); err == nil {
		t.Error("before_idle state written for a project without hooks")
	}
}

// Across a restart a live before_idle hook is adopted and judged when it
// ends; a running entry with no session goes back to pending and re-runs.
func TestBeforeIdleRestart(t *testing.T) {
	t.Run("adopted", func(t *testing.T) {
		f := newIdleFixture(t, []string{"critic"})
		f.writePointState(t, hookBeforeIdle, hookState{Graph: "g", Hooks: []hookEntry{{Kind: "critic", Result: hookRunning, Prompt: "v1"}}})
		store := f.hookRecord(t, "orch-idle-critic", "critic", "v1")
		f.d.reconcileSessions()
		key := hookSessionKey(f.projectPath, hookBeforeIdle, "critic")
		if !f.d.hasSession(key) || !f.d.hooksInFlight(f.projectPath, hookBeforeIdle) {
			t.Fatalf("live before_idle session not adopted under %s:\n%s", key, f.buf.String())
		}
		writeGateResult(t, runner.HookResultPath(f.projectPath, hookBeforeIdle, "critic"), "result: fail\nsummary: x\ntasks:\n  - name: fix\n    description: Fix it.\n")
		if err := store.Remove("orch-idle-critic"); err != nil {
			t.Fatal(err)
		}
		f.awaitEnded(t, key)
		if _, err := os.Stat(filepath.Join(filepath.Dir(f.projectPath), "tasks", "fix.yaml")); err != nil {
			t.Errorf("the adopted hook's fail wrote no task: %v\n%s", err, f.buf.String())
		}
	})
	t.Run("orphaned", func(t *testing.T) {
		f := newIdleFixture(t, []string{"critic"})
		f.writePointState(t, hookBeforeIdle, hookState{Graph: "g", Hooks: []hookEntry{{Kind: "critic", Result: hookRunning}}})
		f.d.releaseOrphanedHooks(f.projectPath)
		if e := f.idleState(t).entry("critic"); e.Result != hookPending {
			t.Fatalf("orphaned entry = %+v, want pending", e)
		}
		f.d.revisitProject(f.projectPath)
		if n := len(f.l.launches("critic")); n != 1 {
			t.Errorf("critic launches after the release = %d, want 1\n%s", n, f.buf.String())
		}
	})
}

// `stopped` kills a before_idle hook and puts its entry back to pending; the
// project does not complete.
func TestBeforeIdleStopped(t *testing.T) {
	f := newIdleFixture(t, []string{"critic"})
	f.d.schedule(f.projectPath, f.project(t))
	p := f.setStatus(t, func(p *project.Project) { p.Status = project.StatusStopped })
	f.d.enforceStopped(f.projectPath)
	f.awaitEnded(t, hookSessionKey(f.projectPath, hookBeforeIdle, "critic"))
	if e := f.idleState(t).entry("critic"); e.Result != hookPending {
		t.Errorf("entry after stop = %+v, want pending", e)
	}
	if f.d.hooksInFlight(f.projectPath, hookBeforeIdle) {
		t.Error("the run's reservation is still held after stop")
	}
	if p2 := f.project(t); p2.Status != p.Status {
		t.Errorf("project = %s, want stopped", p2.Status)
	}
}
