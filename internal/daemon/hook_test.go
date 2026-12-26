package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

const hookTemplate = "Review the plan in {{.TasksDir}}; write {{.HookResultPath}}.\n"

const integrateTemplate = "Write notes for {{.HookTask}} at {{.HookPoint}}; write {{.HookResultPath}}.\n"

// hookFixture is a daemon whose runner launches every kind over ACP into a
// gateLauncher, with declared project-hook kinds critic, second and notes
// (whose template reads .HookTask), a task-gate kind scan and a hook kind
// broken (its template is missing), and a project whose planner has just
// written task api and left it at working.
type hookFixture struct {
	*gateFixture
}

func newHookFixture(t *testing.T, hooks []string) *hookFixture {
	t.Helper()
	return newPipelineFixture(t, &project.Pipeline{AfterPlan: hooks}, task.Task{Status: task.StatusReady})
}

// newPipelineFixture is newHookFixture with the project's pipeline and its
// task api as given.
func newPipelineFixture(t *testing.T, pipeline *project.Pipeline, api task.Task) *hookFixture {
	t.Helper()
	promptsDir, agentsDir := t.TempDir(), t.TempDir()
	prompts.WriteTestFiles(t, promptsDir, map[string]string{"hook.tmpl": hookTemplate, "gate.tmpl": gateTemplate, "integrate.tmpl": integrateTemplate})
	prompts.WriteTestFiles(t, agentsDir, map[string]string{
		"critic.yaml": "name: critic\nshape: project-hook\nprompt: hook\n",
		"second.yaml": "name: second\nshape: project-hook\nprompt: hook\nmcp:\n  servers: [post-office, docs]\n",
		"notes.yaml":  "name: notes\nshape: project-hook\nprompt: integrate\n",
		"scan.yaml":   "name: scan\nshape: task-gate\nprompt: gate\n",
		"broken.yaml": "name: broken\nshape: project-hook\nprompt: no-such-template\n",
	})
	buf := &safeBuf{}
	a := audit.New(buf)
	l := &gateLauncher{}
	ended := make(chan string, 64)
	d, err := newDaemon(t, []string{t.TempDir()}, a, WithRunner(&runner.Runner{
		Workspaces:        workspace.NewStub(t.TempDir()),
		Launcher:          l,
		AcpLauncher:       l,
		Audit:             a,
		Kit:               "kit-ref",
		SessionsRoot:      t.TempDir(),
		MCPGatewayURL:     "http://gateway.test",
		MCPGatewayServers: []string{"github"},
	}),
		WithPrompts(PromptsConfig{Dirs: []string{promptsDir}}),
		WithDeclaredKinds(DeclaredKindsConfig{Dir: agentsDir}),
		withSessionEndDone(func(key string) { ended <- key }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.ctx = ctx
	t.Cleanup(func() {
		cancel()
		l.closeAll()
		d.endHandlers()
		_ = d.watcher.Close()
		agent.UseRegistry(nil)
	})

	dir := filepath.Join(t.TempDir(), "stream")
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(dir, project.FileName)
	p := &project.Project{
		Description: "planned",
		Branch:      "feat/planned",
		Status:      project.StatusWorking,
		Repos:       []project.Repo{{Org: "docker", Name: "gateway"}},
		Pipeline:    pipeline,
	}
	if err := project.SaveAs(projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	taskPath := filepath.Join(dir, "tasks", "api.yaml")
	api.Name = "api"
	mustSaveTask(t, taskPath, &api)
	return &hookFixture{&gateFixture{d: d, l: l, buf: buf, ended: ended, projectPath: projectPath, taskPath: taskPath, p: p}}
}

// planningEnds runs the planning session's end, as a planner that left the
// project as it is on disk.
func (f *hookFixture) planningEnds() {
	f.d.afterPlanningSession(f.projectPath, nil)
}

// hookEnds writes the after_plan hook's result file (none when result is
// empty) and ends its latest session with err, waiting for its end callback
// to return.
func (f *hookFixture) hookEnds(t *testing.T, kind, result string, err error) {
	t.Helper()
	f.pointHookEnds(t, hookAfterPlan, kind, result, err)
}

// pointHookEnds is hookEnds at hook point.
func (f *hookFixture) pointHookEnds(t *testing.T, point, kind, result string, err error) {
	t.Helper()
	if result != "" {
		writeGateResult(t, runner.HookResultPath(f.projectPath, point, kind), result)
	}
	f.l.last(t, kind).finish(err)
	f.awaitEnded(t, hookSessionKey(f.projectPath, point, kind))
}

func (f *hookFixture) state(t *testing.T) *hookState {
	t.Helper()
	return f.pointStateOf(t, hookAfterPlan)
}

func (f *hookFixture) pointStateOf(t *testing.T, point string) *hookState {
	t.Helper()
	s, err := loadHookState(f.projectPath, point)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *hookFixture) writeState(t *testing.T, s hookState) {
	t.Helper()
	f.writePointState(t, hookAfterPlan, s)
}

func (f *hookFixture) writePointState(t *testing.T, point string, s hookState) {
	t.Helper()
	if err := f.d.updateHookState(f.projectPath, point, func(cur *hookState) bool { *cur = s; return true }); err != nil {
		t.Fatal(err)
	}
}

func (f *hookFixture) taskLaunches() int { return len(f.l.launches(agent.TaskAgent.String())) }

// Hooks run in order, one at a time, in the control dir with the source
// worktree mounted read-only, and hold the plan's tasks until they all pass;
// then the plan is dispatched.
func TestAfterPlanHooksPass(t *testing.T) {
	f := newHookFixture(t, []string{"critic", "second"})
	f.planningEnds()

	specs := f.l.launches("critic")
	if len(specs) != 1 || len(f.l.launches("second")) != 0 {
		t.Fatalf("launches after planning: critic %d, second %d\n%s", len(specs), len(f.l.launches("second")), f.buf.String())
	}
	cmd := specs[0].Command
	ws := workspaces(cmd)
	controlDir := filepath.Dir(f.projectPath)
	if len(ws) != 2 || ws[0] != controlDir || !strings.HasSuffix(ws[1], runner.ReadOnlySuffix) {
		t.Errorf("hook workspaces = %v, want [%s <source worktree>:ro]", ws, controlDir)
	}
	if got := flagValues(cmd, "--sandbox"); len(got) != 1 || got[0] != "stream-hook-critic" {
		t.Errorf("hook sandbox = %v", got)
	}
	if got := flagValues(cmd, "--mcp-server"); !slices.Equal(got, []string{"post-office"}) {
		t.Errorf("hook mcp servers = %v, want only post-office (never the default set)", got)
	}
	if got := flagValues(cmd, "--policy"); len(got) != 0 {
		t.Errorf("hook policies = %v, want none", got)
	}
	if slices.Contains(cmd, "--mcp-dynamic") || slices.Contains(cmd, "--persistent") {
		t.Errorf("hook argv asks for a dynamic gateway or persistence: %v", cmd)
	}
	instr, err := os.ReadFile(filepath.Join(controlDir, ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := runner.HookResultPath(f.projectPath, hookAfterPlan, "critic"); !strings.Contains(string(instr), want) {
		t.Errorf("hook instructions do not name the result file %s:\n%s", want, instr)
	}
	s := f.state(t)
	if len(s.Hooks) != 2 || s.Hooks[0].Result != hookRunning || s.Hooks[0].Prompt == "" || s.Hooks[1].Result != hookPending {
		t.Fatalf("state after launch = %+v", s.Hooks)
	}

	// The plan is held: a scheduling pass admits nothing, and does not
	// block the project as stuck either.
	f.d.schedule(f.projectPath, f.project(t))
	if n := f.taskLaunches(); n != 0 {
		t.Fatalf("task launched while its plan's hooks run")
	}
	if p := f.project(t); p.Status != project.StatusWorking {
		t.Fatalf("project = %s %q while hooks run", p.Status, p.BlockedReason)
	}

	f.hookEnds(t, "critic", "result: pass\nsummary: fine\n", nil)
	if n := len(f.l.launches("second")); n != 1 {
		t.Fatalf("second launches after critic passed = %d\n%s", n, f.buf.String())
	}
	if got := flagValues(f.l.launches("second")[0].Command, "--mcp-server"); !slices.Equal(got, []string{"post-office", "docs"}) {
		t.Errorf("second mcp servers = %v", got)
	}
	if n := f.taskLaunches(); n != 0 {
		t.Fatalf("task launched with a hook still pending")
	}
	if e := f.state(t).entry("critic"); e == nil || e.Result != runner.HookPass || e.At == nil {
		t.Errorf("critic entry after pass = %+v", e)
	}

	f.hookEnds(t, "second", "result: pass\n", nil)
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("task launches after every hook passed = %d, want 1\n%s", f.taskLaunches(), f.buf.String())
	}
	if f.d.planHooksInFlight(f.projectPath) {
		t.Error("the hook run's reservation is still held")
	}
	if len(auditLines(f.buf, "plan_hooks_passed")) != 1 {
		t.Errorf("no plan_hooks_passed event:\n%s", f.buf.String())
	}
}

// revise relaunches the planner with the critique; the revised plan is judged
// again from the first hook, and its pass dispatches it.
func TestAfterPlanHookReviseRelaunchesPlanner(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.planningEnds()
	f.hookEnds(t, "critic", "result: revise\nsummary: api is too large\ncritique: |\n  Split api into api-handlers and api-tests.\n", nil)

	planning := agent.PlanningAgent.String()
	if !gateEventually(func() bool { return len(f.l.launches(planning)) == 1 }) {
		t.Fatalf("planner relaunches after revise = %d, want 1\n%s", len(f.l.launches(planning)), f.buf.String())
	}
	instr, err := os.ReadFile(filepath.Join(filepath.Dir(f.projectPath), ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"this run is a revision", "`critic` plan hook", "api is too large", "Split api into api-handlers"} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("planner instructions miss %q:\n%s", want, instr)
		}
	}
	s := f.state(t)
	if s.Revisions != 1 || s.Revise == nil || s.Revise.Kind != "critic" || s.entry("critic").Result != runner.HookRevise {
		t.Errorf("state after revise = %+v", s)
	}
	if n := f.taskLaunches(); n != 0 {
		t.Fatalf("task launched from a plan sent back for revision")
	}

	// The revised plan's planning run ends: the hooks run again from the
	// first, the revision no longer owed.
	f.l.last(t, planning).finish(nil)
	if !gateEventually(func() bool { return len(f.l.launches("critic")) == 2 }) {
		t.Fatalf("critic launches after the revision = %d, want 2\n%s", len(f.l.launches("critic")), f.buf.String())
	}
	if s := f.state(t); s.Revise != nil || s.Revisions != 1 || s.entry("critic").Result != hookRunning {
		t.Errorf("state on the revised plan = %+v", s)
	}
	f.hookEnds(t, "critic", "result: pass\n", nil)
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("task launches after the revised plan passed = %d\n%s", f.taskLaunches(), f.buf.String())
	}
	if s := f.state(t); s.Revisions != 0 {
		t.Errorf("revisions after pass = %d, want 0", s.Revisions)
	}
}

// Revisions are bounded by planning's retry count: past it a revise blocks.
func TestAfterPlanHookReviseExhausted(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.writeState(t, hookState{Revisions: maxPlanningRetries - 1})
	f.planningEnds()
	f.hookEnds(t, "critic", "result: revise\nsummary: still too large\n", nil)

	p := f.project(t)
	if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "after_plan hook critic still asks for a revision") ||
		!strings.Contains(p.BlockedReason, "still too large") {
		t.Errorf("project = %s %q", p.Status, p.BlockedReason)
	}
	if n := len(f.l.launches(agent.PlanningAgent.String())); n != 0 {
		t.Errorf("planner relaunched past the revision budget")
	}
	if s := f.state(t); s.Revise != nil || s.Revisions != 0 {
		t.Errorf("state after exhaustion = %+v, want nothing owed and the budget reset", s)
	}
}

// block blocks the project with the hook's reason.
func TestAfterPlanHookBlock(t *testing.T) {
	f := newHookFixture(t, []string{"critic", "second"})
	f.planningEnds()
	f.hookEnds(t, "critic", "result: block\nsummary: the plan drops the migration\n", nil)

	p := f.project(t)
	if want := "after_plan hook critic blocked the plan: the plan drops the migration"; p.Status != project.StatusBlocked || p.BlockedReason != want {
		t.Errorf("project = %s %q, want blocked %q", p.Status, p.BlockedReason, want)
	}
	if n := len(f.l.launches("second")); n != 0 {
		t.Errorf("second ran after critic blocked")
	}
	if e := f.state(t).entry("critic"); e == nil || e.Result != runner.HookBlock || e.Summary == "" {
		t.Errorf("critic entry = %+v", e)
	}
	if f.d.planHooksInFlight(f.projectPath) {
		t.Error("the hook run's reservation is still held")
	}
	// The block was a verdict: once a human unblocks, the plan runs.
	if f.d.planHooksHold(f.projectPath, f.project(t)) {
		t.Error("a blocked verdict still holds the plan")
	}
	p.Status, p.BlockedReason = project.StatusWorking, ""
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.d.dispatchProject(f.projectPath, p)
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("task launches after unblock = %d, want 1\n%s", f.taskLaunches(), f.buf.String())
	}
	if n := len(f.l.launches("critic")) + len(f.l.launches("second")); n != 1 {
		t.Errorf("hook launches after unblock = %d, want 1 (no re-run)", n)
	}
}

// A hook that ends without a result file, with an unreadable one, or with a
// broken sandbox blocks the project; its entry stays unjudged, so it runs
// again on unblock.
func TestAfterPlanHookNoVerdictBlocks(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		err          error
		want         string
	}{
		{"missing", "", nil, "without writing its result file"},
		{"unreadable", "result: maybe\n", nil, "unreadable result file"},
		{"infra", "", errors.New("sandbox create failed"), "sandbox create failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t, []string{"critic"})
			f.planningEnds()
			f.hookEnds(t, "critic", tc.result, tc.err)
			p := f.project(t)
			if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "after_plan hook critic failed") ||
				!strings.Contains(p.BlockedReason, tc.want) {
				t.Errorf("project = %s %q", p.Status, p.BlockedReason)
			}
			if e := f.state(t).entry("critic"); e == nil || e.Result != hookPending {
				t.Errorf("critic entry = %+v, want pending", e)
			}
			if n := f.taskLaunches(); n != 0 {
				t.Errorf("task launched past a hook with no verdict")
			}

			// Unblocked: the hook runs again before anything is dispatched.
			p.Status, p.BlockedReason = project.StatusWorking, ""
			if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
				t.Fatal(err)
			}
			f.d.dispatchProject(f.projectPath, p)
			if !gateEventually(func() bool { return len(f.l.launches("critic")) == 2 }) {
				t.Fatalf("critic launches after unblock = %d, want 2\n%s", len(f.l.launches("critic")), f.buf.String())
			}
			if n := f.taskLaunches(); n != 0 {
				t.Errorf("task launched on unblock ahead of the hook")
			}
		})
	}
}

// A hook the pipeline names but that is missing, invalid or of another shape
// blocks the project before any hook runs; it is never skipped.
func TestAfterPlanHookMissingKind(t *testing.T) {
	for _, tc := range []struct{ name, kind, want string }{
		{"missing", "nope", "no declared kind"},
		{"invalid", "broken", "no-such-template"},
		{"wrong shape", "scan", "shape task-gate, not project-hook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHookFixture(t, []string{"critic", tc.kind})
			f.planningEnds()
			p := f.project(t)
			if p.Status != project.StatusBlocked || !strings.Contains(p.BlockedReason, "after_plan hook "+tc.kind+" cannot run") ||
				!strings.Contains(p.BlockedReason, tc.want) {
				t.Errorf("project = %s %q", p.Status, p.BlockedReason)
			}
			if n := len(f.l.launches("critic")); n != 0 {
				t.Errorf("critic ran beside an unusable hook")
			}
			if n := f.taskLaunches(); n != 0 {
				t.Errorf("the plan was dispatched past an unusable hook")
			}
			if f.d.planHooksInFlight(f.projectPath) {
				t.Error("the hook run's reservation is still held")
			}
		})
	}
}

// A project without after_plan hooks dispatches its plan exactly as before.
func TestNoAfterPlanHooksDispatchesDirectly(t *testing.T) {
	f := newHookFixture(t, nil)
	f.planningEnds()
	if !gateEventually(func() bool { return f.taskLaunches() == 1 }) {
		t.Errorf("task launches = %d, want 1\n%s", f.taskLaunches(), f.buf.String())
	}
	if _, err := os.Stat(hookStatePath(f.projectPath, hookAfterPlan)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("hook state written for a project without hooks: %v", err)
	}
}

// A planner that leaves the project off working (it escalated) has no plan
// for the hooks to judge: nothing runs and nothing stays owed.
func TestAfterPlanHooksSkippedWhenPlannerBlocks(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.writeState(t, hookState{Revisions: 1, Revise: &hookRevise{Kind: "critic", Summary: "x"}})
	p := f.project(t)
	p.Status, p.BlockedReason = project.StatusBlocked, "which database?"
	if err := project.SaveAs(f.projectPath, p, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	f.planningEnds()
	if n := len(f.l.launches("critic")); n != 0 {
		t.Errorf("hook ran on a plan the planner blocked")
	}
	if s := f.state(t); s.Revise != nil || len(s.Hooks) != 0 || s.Revisions != 0 {
		t.Errorf("state = %+v, want cleared", s)
	}
}

// While a planner is in flight on a project with after_plan hooks, no task is
// admitted: the planner writes working before it ends.
func TestAfterPlanHoldsWhilePlanning(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	if !f.d.beginPlanning(f.projectPath, nil) {
		t.Fatal("beginPlanning")
	}
	f.d.schedule(f.projectPath, f.project(t))
	if n := f.taskLaunches(); n != 0 {
		t.Errorf("task admitted while the planner of a hooked project runs")
	}
	f.planningEnds()
	if n := len(f.l.launches("critic")); n != 1 {
		t.Errorf("critic launches = %d, want 1", n)
	}
	if n := f.taskLaunches(); n != 0 {
		t.Errorf("task admitted before the hooks passed")
	}
}

// A planner does not start while a hook is judging the plan.
func TestPlanningWaitsForPlanHooks(t *testing.T) {
	f := newHookFixture(t, []string{"critic"})
	f.planningEnds()
	f.d.launchPlanningAgent(f.projectPath, f.project(t))
	if n := len(f.l.launches(agent.PlanningAgent.String())); n != 0 {
		t.Errorf("planner launched under a running hook")
	}
	if len(auditLines(f.buf, "planning_wait_plan_hooks")) != 1 {
		t.Errorf("no planning_wait_plan_hooks event:\n%s", f.buf.String())
	}
}

// The hook session key splits back into its project path, point and kind,
// and is no task's work.
func TestHookSessionKey(t *testing.T) {
	key := hookSessionKey("/o/s/project.yaml", hookAfterPlan, "plan-critic")
	path, point, kind, ok := splitHookKey(key)
	if !ok || path != "/o/s/project.yaml" || point != hookAfterPlan || kind != "plan-critic" {
		t.Errorf("splitHookKey(%q) = %q %q %q %v", key, path, point, kind, ok)
	}
	if p, _ := splitSessionKey(key); p != "/o/s/project.yaml" {
		t.Errorf("splitSessionKey(%q) path = %q", key, p)
	}
	if _, marker := splitSessionKey(key); runsAlongsidePlanning(marker) {
		t.Errorf("a hook slot counts as task work")
	}
	for _, other := range []string{"/o/s/project.yaml", "/o/s/project.yaml#planning", taskSessionKey("/o/s/project.yaml", "api"),
		"/o/s/project.yaml#hook:after_plan"} {
		if _, _, _, ok := splitHookKey(other); ok {
			t.Errorf("splitHookKey(%q) ok", other)
		}
	}
}
