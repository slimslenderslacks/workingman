package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// newIntegrateFixture is a hook fixture whose project has the given
// after_integrate hooks and whose task api is committed.
func newIntegrateFixture(t *testing.T, hooks []string) *hookFixture {
	t.Helper()
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	return newPipelineFixture(t, &project.Pipeline{AfterIntegrate: hooks}, task.Task{Status: task.StatusCommitted, CompletedAt: &at})
}

func (f *hookFixture) integrateEnds(t *testing.T, kind, result string, err error) {
	t.Helper()
	f.pointHookEnds(t, hookAfterIntegrate, kind, result, err)
}

func (f *hookFixture) integrateState(t *testing.T) *hookState {
	t.Helper()
	return f.pointStateOf(t, hookAfterIntegrate)
}

func (f *hookFixture) instructions(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(f.projectPath), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// after_integrate hooks run in order for each integrated task, one task at a
// time, told the task's name; a fail is only recorded, and the next task
// queued meanwhile runs once the first is done.
func TestAfterIntegrateHooksRunPerTask(t *testing.T) {
	f := newIntegrateFixture(t, []string{"notes", "critic"})
	p := f.project(t)
	f.d.queueIntegrateHooks(f.projectPath, p, "api")
	if n := len(f.l.launches("notes")); n != 1 {
		t.Fatalf("notes launches = %d, want 1\n%s", n, f.buf.String())
	}
	if got := f.instructions(t); !strings.Contains(got, "Write notes for api at after_integrate") {
		t.Errorf("instructions = %q, want the task and the hook point", got)
	}
	f.d.queueIntegrateHooks(f.projectPath, p, "web")
	f.d.queueIntegrateHooks(f.projectPath, p, "web")
	if s := f.integrateState(t); s.Task != "api" || !slices.Equal(s.Queue, []string{"web"}) {
		t.Fatalf("state with web queued = %+v", s)
	}
	if n := len(f.l.launches("notes")); n != 1 {
		t.Fatalf("notes launched twice at once")
	}

	f.integrateEnds(t, "notes", "result: fail\nsummary: no changelog entry\n", nil)
	if e := f.integrateState(t).entry("notes"); e == nil || e.Result != runner.HookFail || e.Summary != "no changelog entry" {
		t.Errorf("notes entry = %+v", e)
	}
	if p := f.project(t); p.Status == project.StatusBlocked {
		t.Errorf("project blocked by an after_integrate fail: %q", p.BlockedReason)
	}
	if n := len(f.l.launches("critic")); n != 1 {
		t.Fatalf("critic launches after notes = %d, want 1\n%s", n, f.buf.String())
	}
	f.integrateEnds(t, "critic", "result: pass\n", nil)
	if n := len(f.l.launches("notes")); n != 2 {
		t.Fatalf("notes launches for web = %d, want 2\n%s", n, f.buf.String())
	}
	if got := f.instructions(t); !strings.Contains(got, "Write notes for web") {
		t.Errorf("instructions for the second task = %q", got)
	}
	f.integrateEnds(t, "notes", "result: pass\n", nil)
	f.integrateEnds(t, "critic", "result: pass\n", nil)
	if s := f.integrateState(t); s.Task != "" || len(s.Queue) != 0 || len(s.Hooks) != 0 {
		t.Errorf("state after the queue drained = %+v", s)
	}
	if f.d.hooksInFlight(f.projectPath, hookAfterIntegrate) {
		t.Error("the run's reservation is still held")
	}
	if n := len(auditLines(f.buf, "integrate_hooks_done")); n != 2 {
		t.Errorf("integrate_hooks_done events = %d, want 2", n)
	}
	if len(auditLines(f.buf, "hook_fail_reported")) != 1 {
		t.Errorf("no hook_fail_reported event:\n%s", f.buf.String())
	}
}

// A hook that gives no verdict, or that cannot run, is logged and skipped:
// it never blocks the project.
func TestAfterIntegrateFailuresAreInformational(t *testing.T) {
	f := newIntegrateFixture(t, []string{"nope", "notes", "critic"})
	f.d.queueIntegrateHooks(f.projectPath, f.project(t), "api")
	if n := len(f.l.launches("notes")); n != 1 {
		t.Fatalf("notes launches past an unusable hook = %d, want 1\n%s", n, f.buf.String())
	}
	f.integrateEnds(t, "notes", "", nil)
	f.integrateEnds(t, "critic", "result: maybe\n", nil)
	if p := f.project(t); p.Status == project.StatusBlocked {
		t.Errorf("project blocked by an after_integrate hook: %q", p.BlockedReason)
	}
	if len(auditLines(f.buf, "hook_kind_unusable")) != 1 || len(auditLines(f.buf, "hook_failed")) != 2 {
		t.Errorf("want one hook_kind_unusable and two hook_failed:\n%s", f.buf.String())
	}
	if n := len(auditLines(f.buf, "integrate_hooks_done")); n != 1 {
		t.Errorf("integrate_hooks_done events = %d, want 1", n)
	}
}

// A commit session's end queues the task for the hooks; the project still
// completes, and the hook runs after it has.
func TestAfterIntegrateFromCommitSession(t *testing.T) {
	f := newIntegrateFixture(t, []string{"notes"})
	f.d.afterCommitSession(f.projectPath, f.taskPath, f.project(t), "", nil, nil)
	if p := f.project(t); p.Status != project.StatusIdle {
		t.Errorf("project = %s %q, want idle: an after_integrate hook holds nothing back", p.Status, p.BlockedReason)
	}
	if n := len(f.l.launches("notes")); n != 1 {
		t.Fatalf("notes launches after the commit = %d, want 1\n%s", n, f.buf.String())
	}
	if s := f.integrateState(t); s.Task != "api" {
		t.Errorf("state = %+v, want running for api", s)
	}
}

// The hooks wait while a planner works in the control dir and run once it
// is done.
func TestAfterIntegrateWaitsForPlanning(t *testing.T) {
	f := newIntegrateFixture(t, []string{"notes"})
	if !f.d.beginPlanning(f.projectPath, nil) {
		t.Fatal("beginPlanning")
	}
	f.d.queueIntegrateHooks(f.projectPath, f.project(t), "api")
	if n := len(f.l.launches("notes")); n != 0 {
		t.Fatalf("notes launched beside a planner")
	}
	if s := f.integrateState(t); !slices.Equal(s.Queue, []string{"api"}) {
		t.Errorf("state = %+v, want api queued", s)
	}
	f.d.endPlanning(f.projectPath)
	f.d.resumeIntegrateHooks(f.projectPath)
	if n := len(f.l.launches("notes")); n != 1 {
		t.Errorf("notes launches once planning ended = %d, want 1\n%s", n, f.buf.String())
	}
}

// Across a restart a running entry with no session goes back to pending and
// the dispatch re-runs it; a live one is adopted, told its task from the
// state.
func TestAfterIntegrateRestart(t *testing.T) {
	t.Run("orphaned", func(t *testing.T) {
		f := newIntegrateFixture(t, []string{"notes"})
		f.writePointState(t, hookAfterIntegrate, hookState{Task: "api", Hooks: []hookEntry{{Kind: "notes", Result: hookRunning}}})
		f.d.releaseOrphanedHooks(f.projectPath)
		if e := f.integrateState(t).entry("notes"); e.Result != hookPending {
			t.Fatalf("orphaned entry = %+v, want pending", e)
		}
		f.d.revisitProject(f.projectPath)
		if n := len(f.l.launches("notes")); n != 1 {
			t.Errorf("notes launches after the release = %d, want 1\n%s", n, f.buf.String())
		}
	})
	t.Run("adopted", func(t *testing.T) {
		f := newIntegrateFixture(t, []string{"notes"})
		f.writePointState(t, hookAfterIntegrate, hookState{Task: "api", Hooks: []hookEntry{{Kind: "notes", Result: hookRunning, Prompt: "v1"}}})
		store := f.hookRecord(t, "orch-notes", "notes", "v1")
		f.d.reconcileSessions()
		key := hookSessionKey(f.projectPath, hookAfterIntegrate, "notes")
		if !f.d.hasSession(key) || !f.d.hooksInFlight(f.projectPath, hookAfterIntegrate) {
			t.Fatalf("live after_integrate session not adopted under %s:\n%s", key, f.buf.String())
		}
		writeGateResult(t, runner.HookResultPath(f.projectPath, hookAfterIntegrate, "notes"), "result: pass\nsummary: noted\n")
		if err := store.Remove("orch-notes"); err != nil {
			t.Fatal(err)
		}
		f.awaitEnded(t, key)
		lines := auditLines(f.buf, "hook_passed")
		if len(lines) != 1 || !strings.Contains(lines[0], "task=api") {
			t.Errorf("hook_passed events = %v, want one for task api", lines)
		}
		if s := f.integrateState(t); s.Task != "" {
			t.Errorf("state after the adopted hook ended = %+v", s)
		}
	})
}

// `stopped` kills the hook and puts its entry back to pending; `:start`
// runs it again.
func TestAfterIntegrateStoppedResumes(t *testing.T) {
	f := newIntegrateFixture(t, []string{"notes"})
	f.d.queueIntegrateHooks(f.projectPath, f.project(t), "api")
	f.setStatus(t, func(p *project.Project) { p.Status = project.StatusStopped })
	f.d.enforceStopped(f.projectPath)
	f.awaitEnded(t, hookSessionKey(f.projectPath, hookAfterIntegrate, "notes"))
	if e := f.integrateState(t).entry("notes"); e.Result != hookPending {
		t.Errorf("entry after stop = %+v, want pending", e)
	}
	p := f.setStatus(t, func(p *project.Project) { p.Status = project.StatusWorking })
	f.d.dispatchProject(f.projectPath, p)
	if !gateEventually(func() bool { return len(f.l.launches("notes")) == 2 }) {
		t.Errorf("notes launches after :start = %d, want 2\n%s", len(f.l.launches("notes")), f.buf.String())
	}
}
