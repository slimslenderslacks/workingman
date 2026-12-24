package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

// Project hooks at after_plan (docs/proposals/agent-extensibility.md M.2).
// When a planning run ends with the project at working in a project with
// pipeline.after_plan, afterPlanningSession hands the plan to startPlanHooks
// instead of dispatching it. The hooks run in order, one at a time, each a
// declared kind of shape project-hook in a sandbox of its own, in the
// control dir with the source worktree mounted read-only. The status stays
// working throughout; progress is the hook state file
// (<orch dir>/hooks/after_plan.yaml), which only the daemon writes, from
// each hook's result file. While a plan is owed its hooks no task is
// admitted (planHooksHold); the commit queue keeps integrating.
//
// The run of hooks holds the project's hook reservation (beginPlanHooks):
// whichever path ends the run releases it.
//
// Outcomes: pass runs the next hook, then dispatches the plan; revise
// relaunches the planner with the hook's critique (Data.Critique), bounded
// by maxPlanningRetries, after the same backoff planning retries get, and
// the hooks then judge the revised plan from the first; block blocks the
// project. A hook that ends without a readable result, whose sandbox broke,
// or that timed out blocks the project too, its entry left unjudged so the
// hook runs again once the project is unblocked. A hook the pipeline names
// that is not a usable declared project-hook kind blocks the project; it is
// never skipped.

// Hook points: each one's name in the result and state file paths and in
// the session slot key. after_integrate and before_idle are in
// hook_integrate.go and hook_idle.go.
const (
	hookAfterPlan      = "after_plan"
	hookAfterIntegrate = "after_integrate"
	hookBeforeIdle     = "before_idle"
)

// hookKeyMarker starts a project hook's session slot marker:
// <project>#hook:<point>:<kind>. Point names hold no ":" and kind names
// neither, so the key splits back (splitHookKey).
const hookKeyMarker = "#hook:"

// hookSessionKey is the session-map key of hook kind run at point.
func hookSessionKey(projectPath, point, kind string) string {
	return projectPath + hookKeyMarker + point + ":" + kind
}

// splitHookKey splits a hook slot key (hookSessionKey) into its project
// path, hook point and kind; ok is false for any other key.
func splitHookKey(key string) (projectPath, point, kind string, ok bool) {
	projectPath, marker := splitSessionKey(key)
	rest, isHook := strings.CutPrefix(marker, strings.TrimPrefix(hookKeyMarker, "#"))
	if !isHook {
		return "", "", "", false
	}
	point, kind, ok = strings.Cut(rest, ":")
	if !ok || point == "" || kind == "" {
		return "", "", "", false
	}
	return projectPath, point, kind, true
}

// hookResultWritten reports whether the hook slot key's hook has written its
// result file: the reaper's Done condition for a project hook.
func hookResultWritten(key string) bool {
	projectPath, point, kind, ok := splitHookKey(key)
	if !ok {
		return false
	}
	path := runner.HookResultPath(projectPath, point, kind)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// afterPlanHooks are the project's after_plan hooks in run order
// (pipelineHooks).
func afterPlanHooks(p *project.Project) []string {
	if p == nil || p.Pipeline == nil {
		return nil
	}
	return pipelineHooks(p.Pipeline.AfterPlan)
}

// pipelineHooks are a pipeline list's hook kinds in run order, with blank
// entries and repeats dropped. Nil when it declares none.
func pipelineHooks(list []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range list {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// Results of a hook state entry: a hook's result file's (runner.HookPass,
// HookRevise, HookBlock, HookFail) plus the two the daemon sets around a
// run.
const (
	hookPending = "pending"
	hookRunning = "running"
)

// hookState is a hook point's state file, <orch dir>/hooks/<point>.yaml,
// written only by the daemon.
type hookState struct {
	// Hooks has one entry per hook kind of the current run, in run order.
	Hooks []hookEntry `yaml:"hooks,omitempty"`
	// Revisions counts the revisions after_plan hooks have asked for since
	// the plan last passed; maxPlanningRetries bounds it.
	Revisions int `yaml:"revisions,omitempty"`
	// Revise is set while a revision a hook asked for is owed to the
	// planner: what its next run is told (Data.Critique). Cleared once a
	// planning run has ended with it.
	Revise *hookRevise `yaml:"revise,omitempty"`

	// Task, at after_integrate, is the integrated task Hooks are running
	// for, and Queue the tasks integrated since, waiting their turn.
	Task  string   `yaml:"task,omitempty"`
	Queue []string `yaml:"queue,omitempty"`

	// Graph, at before_idle, is the fingerprint of the committed task graph
	// Hooks judge (idleGraphFingerprint): a graph that has changed since is
	// judged afresh. Rounds counts the fails that added tasks since the
	// hooks last passed; maxIdleRounds bounds it.
	Graph  string `yaml:"graph,omitempty"`
	Rounds int    `yaml:"rounds,omitempty"`
}

// hookEntry is one hook's progress on what its point judges: the current
// plan, the integrated task, or the committed graph.
type hookEntry struct {
	Kind    string     `yaml:"kind"`
	Result  string     `yaml:"result"`           // pending | running | pass | revise | block | fail
	Prompt  string     `yaml:"prompt,omitempty"` // template_version it ran with (X.4)
	At      *time.Time `yaml:"at,omitempty"`
	Summary string     `yaml:"summary,omitempty"`
}

// hookRevise is a hook's request that the plan be revised.
type hookRevise struct {
	Kind     string `yaml:"kind"`
	Summary  string `yaml:"summary,omitempty"`
	Critique string `yaml:"critique,omitempty"`
}

// entry is the state's entry for kind, nil when it has none.
func (s *hookState) entry(kind string) *hookEntry {
	for i := range s.Hooks {
		if s.Hooks[i].Kind == kind {
			return &s.Hooks[i]
		}
	}
	return nil
}

// set records kind's result, adding its entry when it has none.
func (s *hookState) set(kind, result, version string, at *time.Time, summary string) {
	e := s.entry(kind)
	if e == nil {
		s.Hooks = append(s.Hooks, hookEntry{Kind: kind})
		e = &s.Hooks[len(s.Hooks)-1]
	}
	e.Result, e.At, e.Summary = result, at, summary
	if version != "" || result == hookPending {
		e.Prompt = version
	}
}

// next is the first of kinds whose entry is not at pass ("" when all are).
func (s *hookState) next(kinds []string) string {
	for _, k := range kinds {
		if e := s.entry(k); e == nil || e.Result != runner.HookPass {
			return k
		}
	}
	return ""
}

// owed reports whether the plan is still owed something before its tasks may
// start: a revision, or a hook of kinds not judged yet (pending or running).
// A hook that judged it revise or block has settled the run, and the hooks
// after it do not run: the revision is owed (Revise), or the project blocked
// over it, and a human who unblocks it has decided for the plan.
func (s *hookState) owed(kinds []string) bool {
	if s.Revise != nil {
		return true
	}
	unjudged := false
	for _, k := range kinds {
		e := s.entry(k)
		if e == nil {
			continue
		}
		switch e.Result {
		case runner.HookRevise, runner.HookBlock:
			return false
		case hookPending, hookRunning:
			unjudged = true
		}
	}
	return unjudged
}

// hookStatePath is the state file of the project's hook point.
func hookStatePath(projectPath, point string) string {
	return filepath.Join(filepath.Dir(projectPath), runner.HookResultsDir, point+".yaml")
}

// loadHookState reads the project's hook point state; a missing file is the
// zero state.
func loadHookState(projectPath, point string) (*hookState, error) {
	data, err := os.ReadFile(hookStatePath(projectPath, point))
	if errors.Is(err, fs.ErrNotExist) {
		return &hookState{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s hookState
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("hook state %s: %w", hookStatePath(projectPath, point), err)
	}
	return &s, nil
}

// updateHookState applies fn to the project's hook point state and writes it
// back when fn reports a change. An unreadable file starts from the zero
// state, so the daemon's next write repairs it.
func (d *Daemon) updateHookState(projectPath, point string, fn func(*hookState) bool) error {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	s, err := loadHookState(projectPath, point)
	if err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", point, "err", err.Error())
		s = &hookState{}
	}
	if !fn(s) {
		return nil
	}
	path := hookStatePath(projectPath, point)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeYAMLAtomic(path, s)
}

// planHookState is the after_plan state as on disk now (pointState).
func (d *Daemon) planHookState(projectPath string) *hookState {
	return d.pointState(projectPath, hookAfterPlan)
}

// pointState is the hook point's state as on disk now, the zero state when
// it is unreadable.
func (d *Daemon) pointState(projectPath, point string) *hookState {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	s, err := loadHookState(projectPath, point)
	if err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", point, "err", err.Error())
		return &hookState{}
	}
	return s
}

// hookRunKey is the hookBusy key of a project's run of hooks at point.
func hookRunKey(projectPath, point string) string {
	return projectPath + hookKeyMarker + point
}

// beginHooks reserves the project's run of hooks at point; false when one is
// in flight already. Each point has a reservation of its own.
func (d *Daemon) beginHooks(projectPath, point string) bool {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	key := hookRunKey(projectPath, point)
	if d.hookBusy[key] {
		return false
	}
	if d.hookBusy == nil {
		d.hookBusy = map[string]bool{}
	}
	d.hookBusy[key] = true
	return true
}

// endHooks releases the reservation beginHooks took.
func (d *Daemon) endHooks(projectPath, point string) {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	delete(d.hookBusy, hookRunKey(projectPath, point))
}

// hooksInFlight reports whether the project's hooks at point are being run.
func (d *Daemon) hooksInFlight(projectPath, point string) bool {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	return d.hookBusy[hookRunKey(projectPath, point)]
}

// beginPlanHooks reserves the project's after_plan run (beginHooks).
func (d *Daemon) beginPlanHooks(projectPath string) bool {
	return d.beginHooks(projectPath, hookAfterPlan)
}

// endPlanHooks releases the reservation beginPlanHooks took.
func (d *Daemon) endPlanHooks(projectPath string) { d.endHooks(projectPath, hookAfterPlan) }

// planHooksInFlight reports whether the project's after_plan hooks are being
// run.
func (d *Daemon) planHooksInFlight(projectPath string) bool {
	return d.hooksInFlight(projectPath, hookAfterPlan)
}

// planHooksHold reports whether the scheduling pass must admit no task
// because the project's plan is still owed its after_plan hooks: a planner
// is writing it (its tasks would otherwise start the moment it writes
// working), the hooks are running, or one of them is still to judge it or
// asked for a revision the planner has not made yet. False for a project
// with no after_plan hooks.
func (d *Daemon) planHooksHold(projectPath string, p *project.Project) bool {
	if d.runner == nil {
		return false
	}
	kinds := afterPlanHooks(p)
	if len(kinds) == 0 {
		return false
	}
	if d.planningInFlight(projectPath) || d.planHooksInFlight(projectPath) {
		return true
	}
	return d.planHookState(projectPath).owed(kinds)
}

// planCritique is what a planning launch is told of a revision an after_plan
// hook asked for: nil when none is owed.
func (d *Daemon) planCritique(projectPath string, p *project.Project) *prompts.PlanCritique {
	if len(afterPlanHooks(p)) == 0 {
		return nil
	}
	s := d.planHookState(projectPath)
	if s.Revise == nil {
		return nil
	}
	return &prompts.PlanCritique{
		Kind:         s.Revise.Kind,
		Summary:      s.Revise.Summary,
		Critique:     s.Revise.Critique,
		Revision:     s.Revisions,
		MaxRevisions: maxPlanningRetries - 1,
	}
}

// holdPlanHooks takes the after_plan run's reservation for a planning
// session's end when the project has after_plan hooks, so the plan is held
// from the moment the planning slot is released; startPlanHooks takes it
// over. False when there is nothing to hold or a run is in flight already.
func (d *Daemon) holdPlanHooks(projectPath string) bool {
	if d.runner == nil {
		return false
	}
	p, err := project.Load(projectPath)
	if err != nil || len(afterPlanHooks(p)) == 0 {
		return false
	}
	return d.beginPlanHooks(projectPath)
}

// startPlanHooks is afterPlanningSession's hand-off for a productive planning
// run on a project with after_plan hooks. held is whether the caller holds
// the run's reservation (holdPlanHooks); startPlanHooks takes it over, and
// releases it before it returns false. It reports whether it took the
// dispatch over; false leaves it to the caller. A plan left at working gets
// its hooks run from the first: every entry goes back to pending and any
// revision just made is no longer owed. A planner that left the project at
// another status (it escalated, or a human moved it) has nothing for the
// hooks to judge, and what the state owed is dropped. Every hook kind is
// checked first, so a missing or invalid one blocks the project before any
// hook runs.
func (d *Daemon) startPlanHooks(projectPath string, p *project.Project, held bool) bool {
	kinds := afterPlanHooks(p)
	if d.runner == nil || len(kinds) == 0 || p.Status != project.StatusWorking {
		if held {
			d.endPlanHooks(projectPath)
		}
	}
	if d.runner == nil || len(kinds) == 0 {
		return false
	}
	if p.Status != project.StatusWorking {
		if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
			if len(s.Hooks) == 0 && s.Revise == nil && s.Revisions == 0 {
				return false
			}
			*s = hookState{}
			return true
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
		}
		return false
	}
	if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
		hooks := make([]hookEntry, len(kinds))
		for i, k := range kinds {
			hooks[i] = hookEntry{Kind: k, Result: hookPending}
		}
		s.Hooks, s.Revise = hooks, nil
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "after_plan hook state save error: "+err.Error())
		if held {
			d.endPlanHooks(projectPath)
		}
		return true
	}
	d.audit.Log("plan_hooks_started", "path", projectPath, "hooks", strings.Join(kinds, ","))
	if !held && !d.beginPlanHooks(projectPath) {
		// A run is in flight already (an adopted hook session); its end
		// runs the hooks on from the state just reset.
		return true
	}
	for _, kind := range kinds {
		if _, err := d.projectHookKind(kind); err != nil {
			d.planHookUnusable(projectPath, p, kind, err)
			return true
		}
	}
	d.runNextPlanHook(projectPath, p)
	return true
}

// resumePlanHooks carries on with a plan still owed its after_plan hooks when
// nothing is working on it: no planner in flight and no run of hooks. That
// is what a restart (after releaseOrphanedHooks), a `:start`, an unblock
// and a finished cleanup leave behind. An owed revision relaunches the
// planner with its critique; an unjudged hook runs. Called from
// dispatchProject on a working project.
func (d *Daemon) resumePlanHooks(projectPath string, p *project.Project) {
	kinds := afterPlanHooks(p)
	if d.runner == nil || len(kinds) == 0 || p.Cleanup || p.Status != project.StatusWorking {
		return
	}
	if d.planningInFlight(projectPath) || d.planHooksInFlight(projectPath) {
		return
	}
	s := d.planHookState(projectPath)
	if !s.owed(kinds) {
		return
	}
	if s.Revise != nil {
		d.audit.Log("plan_hooks_resumed", "path", projectPath, "owed", "revise", "kind", s.Revise.Kind)
		d.launchPlanningAgent(projectPath, p)
		return
	}
	if !d.beginPlanHooks(projectPath) {
		return
	}
	d.audit.Log("plan_hooks_resumed", "path", projectPath, "hook", s.next(kinds))
	d.runNextPlanHook(projectPath, p)
}

// runNextPlanHook launches the first of the project's after_plan hooks not
// at pass, or, when they all are, ends the run and dispatches the plan. The
// caller holds the run's reservation; every path that ends the run releases
// it. A project that is pre-empted (stopped, cleanup) or no longer working
// ends the run with the state left as it is, for resumePlanHooks.
func (d *Daemon) runNextPlanHook(projectPath string, fallback *project.Project) {
	if d.gatePreempted(projectPath) != "" {
		d.endPlanHooks(projectPath)
		return
	}
	p := fallback
	if cur, err := project.Load(projectPath); err == nil {
		p = cur
	}
	if p.Status != project.StatusWorking {
		d.endPlanHooks(projectPath)
		d.audit.Log("plan_hooks_paused", "path", projectPath, "status", string(p.Status))
		d.dispatchProject(projectPath, p)
		return
	}
	kinds := afterPlanHooks(p)
	s := d.planHookState(projectPath)
	kind := s.next(kinds)
	if kind == "" {
		if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
			changed := s.Revisions != 0 || s.Revise != nil
			s.Revisions, s.Revise = 0, nil
			return changed
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
		}
		d.endPlanHooks(projectPath)
		if len(kinds) > 0 {
			d.audit.Log("plan_hooks_passed", "path", projectPath, "hooks", strings.Join(kinds, ","))
		}
		d.dispatchProject(projectPath, p)
		return
	}
	if e := s.entry(kind); e != nil && (e.Result == runner.HookRevise || e.Result == runner.HookBlock) {
		// Already judged: the revision went to the planner, the block to the
		// wolf. Nothing to run until a planning run ends again.
		d.endPlanHooks(projectPath)
		return
	}
	k, err := d.projectHookKind(kind)
	if err != nil {
		d.planHookUnusable(projectPath, p, kind, err)
		return
	}
	d.launchPlanHook(projectPath, p, k)
}

// projectHookKind is the declared kind a hook name resolves to, or why it
// cannot run: no agents dir, no kind file declaring it, a file that
// fails its checks now, or a kind of another shape.
func (d *Daemon) projectHookKind(name string) (agent.Kind, error) {
	if d.declared == nil {
		return 0, fmt.Errorf("%w %q: no declared kinds are loaded (orch daemon --agents-dir)", agent.ErrUnknownKind, name)
	}
	if err := d.declared.Check(name); err != nil {
		return 0, err
	}
	k, ok := d.declared.Kind(name)
	if !ok {
		return 0, fmt.Errorf("%w %q in %s", agent.ErrUnknownKind, name, d.declared.Dir)
	}
	if shape := k.Profile().Shape; shape != agent.ShapeProjectHook {
		return 0, fmt.Errorf("kind %q has shape %s, not %s", name, shape, agent.ShapeProjectHook)
	}
	return k, nil
}

// planHookUnusable blocks the project over an after_plan hook the pipeline
// names but that cannot run (projectHookKind's error): a silently skipped hook
// is worse than a blocked project (K.2). Its entry stays unjudged, so the
// hook is looked up again once the project is unblocked.
func (d *Daemon) planHookUnusable(projectPath string, p *project.Project, kind string, err error) {
	d.audit.Log("hook_kind_unusable", "path", projectPath, "point", hookAfterPlan, "kind", kind, "err", err.Error())
	d.transitionProjectBlocked(projectPath, p,
		fmt.Sprintf("after_plan hook %s cannot run: %v", kind, err))
	// After the block, so resumePlanHooks never takes the run first.
	d.endPlanHooks(projectPath)
}

// launchPlanHook starts after_plan hook kind k (launchHook).
func (d *Daemon) launchPlanHook(projectPath string, p *project.Project, k agent.Kind) {
	kind := k.String()
	d.launchHook(projectPath, p, k, hookAfterPlan, "",
		func(why string) { d.planHookFailed(projectPath, p, kind, why) },
		func(err error) {
			d.transitionProjectBlocked(projectPath, p, "after_plan hook state save error: "+err.Error())
			d.endPlanHooks(projectPath)
		},
		func(plan runner.Plan, version string, timedOut bool, waitErr error) {
			d.afterPlanHookSession(projectPath, plan, version, timedOut, waitErr)
		})
}

// launchHook starts hook kind k at point in its slot: in the control dir,
// like planning, with the source worktree mounted read-only, the result file
// (removed first, so a previous run's verdict is never read) under the orch
// dir, the hook's own MCP servers and no policies, so no route to
// github.com. hookTask is the integrated task an after_integrate hook runs
// after. The point's entry for the kind goes to running with the prompt
// version the hook launches under. A hook that cannot launch goes to failed
// with why; a state save that fails, to saveFailed; the session's end, to
// onEnd. A hook already in its slot is left to its own end callback, which
// owns the run.
func (d *Daemon) launchHook(projectPath string, p *project.Project, k agent.Kind, point, hookTask string,
	failed func(why string), saveFailed func(err error),
	onEnd func(plan runner.Plan, version string, timedOut bool, waitErr error)) {
	kind := k.String()
	prof := k.Profile()
	key := hookSessionKey(projectPath, point, kind)
	if d.hasSession(key) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", kind)
		return
	}
	resultPath := runner.HookResultPath(projectPath, point, kind)
	if err := os.MkdirAll(filepath.Dir(resultPath), 0o755); err != nil {
		failed("result dir: " + err.Error())
		return
	}
	if err := os.Remove(resultPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		failed("stale result file: " + err.Error())
		return
	}
	root := filepath.Dir(projectPath)
	harness := kindHarness(k, p, nil)
	if harness == "" {
		harness = prof.DefaultHarness
	}
	plan := runner.Plan{
		Kind:             k,
		WorkingDir:       root,
		ProjectPath:      projectPath,
		TasksDir:         filepath.Join(root, "tasks"),
		Branch:           p.Branch,
		Repos:            workspaceReposFor(p),
		MaxParallelTasks: d.plannerParallelism(p),
		TaskGates:        p.TaskGates(),
		// Exactly the kind's servers (the runner ignores the default set for
		// a declared kind) and no policies: a hook has no github.com route.
		StaticMCPs:     prof.MCP.Servers,
		Harness:        harness,
		HookResultPath: resultPath,
		HookPoint:      point,
		HookTask:       hookTask,
	}
	version := d.runner.PromptVersion(k)
	now := d.clock()
	if err := d.updateHookState(projectPath, point, func(s *hookState) bool {
		s.set(kind, hookRunning, version, &now, "")
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", point, "err", err.Error())
		saveFailed(err)
		return
	}
	fields := []string{"path", projectPath, "point", point, "kind", kind, "prompt", version}
	if hookTask != "" {
		fields = append(fields, "task", hookTask)
	}
	d.audit.Log("hook_dispatch", fields...)

	var timedOut atomic.Bool
	var timer atomic.Pointer[time.Timer]
	tracked, err := d.startSessionTracked(key, plan, func(waitErr error) {
		if tm := timer.Load(); tm != nil {
			tm.Stop()
		}
		onEnd(plan, version, timedOut.Load(), waitErr)
		d.hookSessionEnded(projectPath, point)
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	})
	if err != nil {
		cause := "launch: " + err.Error()
		if sf := d.runner.StartFailure(plan); sf != "" {
			cause = sf
		}
		failed(cause)
		return
	}
	if tracked && prof.Timeout > 0 {
		timer.Store(d.gateTimeout(key, prof.Timeout, &timedOut))
	}
}

// hookSessionEnded runs after any hook session's end callback: a run of
// after_integrate hooks that waited for the control dir to be free carries
// on (resumeIntegrateHooks).
func (d *Daemon) hookSessionEnded(projectPath, point string) {
	if point != hookAfterIntegrate {
		d.resumeIntegrateHooks(projectPath)
	}
}

// readHookVerdict reads the result file of the hook plan ran, allowing the
// results of its point. why is set, and the result zero, when the hook ended
// without a usable verdict: no or an unreadable result file, a broken
// sandbox, a timeout.
func (d *Daemon) readHookVerdict(plan runner.Plan, allowed []string, timedOut bool, waitErr error) (runner.HookResult, string) {
	res, err := runner.ReadHookResult(plan.HookResultPath, allowed)
	if err == nil {
		if res.Summary == "" {
			res.Summary = "no summary given"
		}
		return res, ""
	}
	switch {
	case timedOut && errors.Is(err, runner.ErrNoHookResult):
		return res, fmt.Sprintf("timed out after %s without writing its result", plan.Kind.Profile().Timeout)
	case waitErr != nil && errors.Is(err, runner.ErrNoHookResult):
		why := "its session ended with an error: " + waitErr.Error()
		if sf := d.runner.StartFailure(plan); sf != "" {
			why = sf
		}
		return res, why
	case errors.Is(err, runner.ErrNoHookResult):
		return res, "it ended without writing its result file"
	default:
		return res, "unreadable result file: " + err.Error()
	}
}

// afterPlanHookSession is an after_plan hook session's end callback: it reads
// the hook's result file and acts on it. A hook that ended without a usable
// verdict (no or an unreadable result file, a broken sandbox, a timeout)
// blocks the project, its entry back to pending.
func (d *Daemon) afterPlanHookSession(projectPath string, plan runner.Plan, version string, timedOut bool, waitErr error) {
	kind := plan.Kind.String()
	if why := d.gatePreempted(projectPath); why != "" {
		// enforceStopped or a cleanup killed it: the entry goes back to
		// pending, and the hooks run once the project may run them again
		// (resumePlanHooks).
		d.preemptHook(projectPath, hookAfterPlan, kind, why)
		return
	}
	p, err := project.Load(projectPath)
	if err != nil {
		d.endPlanHooks(projectPath)
		d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		return
	}
	res, why := d.readHookVerdict(plan, runner.AfterPlanResults, timedOut, waitErr)
	if why != "" {
		d.planHookFailed(projectPath, p, kind, why)
		return
	}
	now := d.clock()
	switch res.Result {
	case runner.HookPass:
		if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
			s.set(kind, runner.HookPass, version, &now, "")
			return true
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
			d.transitionProjectBlocked(projectPath, p, "after_plan hook state save error: "+err.Error())
			d.endPlanHooks(projectPath)
			return
		}
		d.audit.Log("hook_passed", "path", projectPath, "point", hookAfterPlan, "kind", kind, "prompt", version)
		d.runNextPlanHook(projectPath, p)
	case runner.HookRevise:
		d.revisePlan(projectPath, p, kind, version, now, res)
	default:
		if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
			s.set(kind, runner.HookBlock, version, &now, res.Summary)
			return true
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
		}
		d.audit.Log("hook_blocked", "path", projectPath, "point", hookAfterPlan, "kind", kind, "summary", res.Summary)
		d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("after_plan hook %s blocked the plan: %s", kind, res.Summary))
		d.endPlanHooks(projectPath)
	}
}

// revisePlan acts on a hook's revise: the planner is relaunched with the
// critique, after planning's backoff, unless the plan has already been
// revised maxPlanningRetries-1 times since it last passed, which blocks the
// project instead. The revision is recorded as owed before the relaunch, so
// a restart in between still makes it (resumePlanHooks).
func (d *Daemon) revisePlan(projectPath string, p *project.Project, kind, version string, now time.Time, res runner.HookResult) {
	n := 0
	err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
		s.set(kind, runner.HookRevise, version, &now, res.Summary)
		n = s.Revisions + 1
		if n >= maxPlanningRetries {
			// The block resets the budget, as planning's does: a plan a
			// human unblocks starts its revisions afresh.
			s.Revisions, s.Revise = 0, nil
			return true
		}
		s.Revisions = n
		s.Revise = &hookRevise{Kind: kind, Summary: res.Summary, Critique: res.Critique}
		return true
	})
	d.endPlanHooks(projectPath)
	if err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "after_plan hook state save error: "+err.Error())
		return
	}
	if n >= maxPlanningRetries {
		d.audit.Log("hook_revise_exhausted", "path", projectPath, "point", hookAfterPlan, "kind", kind,
			"revisions", strconv.Itoa(n-1), "summary", res.Summary)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("after_plan hook %s still asks for a revision after %d revisions of the plan: %s", kind, n-1, res.Summary))
		return
	}
	d.audit.Log("hook_revise", "path", projectPath, "point", hookAfterPlan, "kind", kind,
		"revision", strconv.Itoa(n), "summary", res.Summary)
	if !d.backoffPlanning(n) {
		// ctx cancelled during backoff (daemon shutting down); the revision
		// stays owed for the next daemon.
		return
	}
	cur, err := project.Load(projectPath)
	if err != nil {
		d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		return
	}
	// The working routing relaunches the planner (resumePlanHooks), or, on a
	// project moved off working meanwhile, does what its status asks.
	d.dispatchProject(projectPath, cur)
}

// planHookFailed blocks the project over an after_plan hook that gave no
// verdict: it could not launch, or ended without a readable result. Like a
// task agent that ends at running, that is a failure; for a hook it blocks,
// since there is no retry budget of the plan's to spend. The entry goes back
// to pending, so the hook runs again once the project is unblocked.
func (d *Daemon) planHookFailed(projectPath string, p *project.Project, kind, why string) {
	if err := d.updateHookState(projectPath, hookAfterPlan, func(s *hookState) bool {
		s.set(kind, hookPending, "", nil, "")
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterPlan, "err", err.Error())
	}
	d.audit.Log("hook_failed", "path", projectPath, "point", hookAfterPlan, "kind", kind, "err", why)
	d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("after_plan hook %s failed: %s", kind, why))
	// After the block, so resumePlanHooks never re-runs the hook first.
	d.endPlanHooks(projectPath)
}
