package taskgraph

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/slimslenderslacks/work/internal/task"
)

// MaxNameLen is the maximum length of a task name. Re-exported from the task
// package (the canonical source) so existing callers of taskgraph.MaxNameLen
// keep working.
const MaxNameLen = task.MaxNameLen

// Graph is an immutable snapshot of a project's task DAG.
type Graph struct {
	dir      string
	tasks    map[string]*task.Task // keyed by task name
	deps     map[string][]string   // adjacency: name → names it depends on
	warnings []string              // loud, non-fatal repairs made during Load
	seeds    int                   // pending seeds (blank name + description) awaiting planning

	// effective holds, by name, the copies of tasks whose hints for overlap
	// purposes differ from their files' (effectiveHints); dependents counts
	// each task's transitive dependents (countDependents).
	effective  map[string]*task.Task
	dependents map[string]int

	harnessErrs []HarnessError // unknown task harnesses, by task name
}

// Option adjusts Load.
type Option func(*loadOptions)

type loadOptions struct {
	checkHarness func(name string) error
}

// WithHarnesses makes Load check each task's `harness:` with check (the
// daemon's harness registry): a task whose harness check refuses is loaded
// as is, reported in Warnings and listed by HarnessErrors. A blank harness is
// not checked. Without it Load does not look at harnesses.
func WithHarnesses(check func(name string) error) Option {
	return func(o *loadOptions) { o.checkHarness = check }
}

// HarnessError is a task whose `harness:` the registry does not know.
type HarnessError struct {
	Task    *task.Task
	Harness string
	Err     error
}

// HarnessErrors lists the tasks whose harness WithHarnesses refused, sorted
// by task name. Empty when Load had no harness check or every harness is
// known. The task is still in the graph: whether an unknown harness matters
// (a committed task will never launch again) is the caller's call.
func (g *Graph) HarnessErrors() []HarnessError { return g.harnessErrs }

// Dir returns the directory the Graph was loaded from.
func (g *Graph) Dir() string { return g.dir }

// Warnings returns a loud, human-readable record of every non-fatal repair
// Load made — e.g. a blank or malformed task name that was rewritten to a
// derived slug. Callers should surface these (audit log, TUI banner, etc.)
// even though they didn't prevent the graph from loading: a repaired name
// means an upstream writer (usually the planning agent) produced something
// invalid, and that's worth someone's attention. Empty when Load made no
// repairs.
func (g *Graph) Warnings() []string { return g.warnings }

// Load reads every *.yaml file in dir into a Graph and validates the result.
// If dir does not exist, Load returns an empty Graph and no error — the
// daemon treats a missing tasks/ as "planning hasn't produced anything yet."
//
// A task file's name is repaired rather than rejected when it's blank or
// malformed (not a lowercase kebab-case slug, or over MaxNameLen): Load
// derives a slug from the name itself (or, if it was blank, from the
// filename) and records the repair in Warnings(). This is deliberate — a
// single planning-agent mistake in one task file must not abort loading
// every other task in the project and strand it. Structural problems that
// span the whole graph (an unknown dependency, a cycle, or two files
// genuinely claiming the same valid name) remain fatal: there's no safe
// single-file repair for those.
//
// Independence hints are repaired the same way (docs/explanation/parallel-task-worktrees.md
// H1): a task with an invalid touches glob or areas tag is scheduled as
// exclusive, and the repair is recorded in Warnings(). The file is not changed.
//
// A blank name paired with a non-blank description is treated as a pending
// seed (see the tui package's queueTaskForPlanning) rather than a malformed
// task — it's skipped from the graph entirely so it neither errors nor
// occupies a slot until the planning agent gives it a real name.
//
// With WithHarnesses each task's harness is checked as well; an unknown one
// is a per-task warning (HarnessErrors), not a load error.
func Load(dir string, opts ...Option) (*Graph, error) {
	var o loadOptions
	for _, opt := range opts {
		opt(&o)
	}
	g := &Graph{
		dir:   dir,
		tasks: map[string]*task.Task{},
		deps:  map[string][]string{},
	}

	// The work stream is the basename of the project's control dir — dir is
	// "<control-dir>/tasks". It is half of every task's sandbox name
	// ("<work-stream>-<task-name>"), so it sets how long a task name may be
	// here; a name that fits MaxNameLen but not this project's budget is just as
	// unrunnable as a malformed one, and gets the same loud repair.
	workStream := filepath.Base(filepath.Dir(dir))

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return g, nil
		}
		return nil, fmt.Errorf("taskgraph: read %s: %w", dir, err)
	}

	// renamed records original-name → repaired-name for every task whose name we
	// slugged. depends_on entries are written against the ORIGINAL names, so once
	// the loop below has repaired the nodes we rewrite the edges through this map
	// — otherwise a single invalid name (e.g. `select_pull_models`, which slugs to
	// `select-pull-models`) leaves every dependent pointing at a name that no
	// longer exists and validate() fails with "depends on unknown task". Repairing
	// the node but not the edge is exactly the stranding the repair exists to
	// prevent. Only non-blank originals are recorded: a blank name repaired from
	// its filename was never a valid dependency target, so nothing references it.
	renamed := map[string]string{}

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		t, err := task.Load(path)
		if err != nil {
			return nil, fmt.Errorf("taskgraph: load %s: %w", path, err)
		}

		if t.Name == "" && strings.TrimSpace(t.Description) != "" {
			// A pending seed awaiting the planning agent, not yet a task.
			g.seeds++
			continue
		}

		name := t.Name
		if !task.ValidNameFor(name, workStream) {
			var repaired string
			if name == "" {
				repaired = task.SlugifyFor(strings.TrimSuffix(e.Name(), ".yaml"), workStream)
			} else {
				repaired = task.SlugifyFor(name, workStream)
			}
			repaired = dedupeName(repaired, g.tasks, workStream)
			g.warnings = append(g.warnings, fmt.Sprintf(
				"taskgraph: %s had invalid name %q; repaired to %q", path, name, repaired))
			if name != "" {
				renamed[name] = repaired
			}
			name = repaired
			t.Name = repaired
		}

		if _, dup := g.tasks[name]; dup {
			return nil, fmt.Errorf("taskgraph: duplicate task name %q in %s", name, dir)
		}
		g.tasks[name] = t
		g.deps[name] = append([]string(nil), t.DependsOn...)
	}

	// Carry the name repairs into the dependency edges. A dep naming a repaired
	// task is rewritten to that task's repaired name; a dep already naming a valid
	// task is left untouched. Both the graph's edge list and the task's own
	// DependsOn are updated so downstream reads (Ready/depsCommitted and any
	// consumer of Task.DependsOn) agree with the repaired node names.
	if len(renamed) > 0 {
		for name, deps := range g.deps {
			for i, dep := range deps {
				if to, ok := renamed[dep]; ok {
					deps[i] = to
				}
			}
			if t := g.tasks[name]; t != nil {
				t.DependsOn = append([]string(nil), deps...)
			}
		}
	}

	if err := g.validate(); err != nil {
		return nil, err
	}
	if o.checkHarness != nil {
		g.checkHarnesses(o.checkHarness)
	}
	g.effectiveHints()
	g.countDependents()
	return g, nil
}

// checkHarnesses records, in name order, every task whose harness check
// refuses, as a HarnessError and a warning.
func (g *Graph) checkHarnesses(check func(string) error) {
	for _, t := range g.Tasks() {
		h := strings.TrimSpace(t.Harness)
		if h == "" {
			continue
		}
		if err := check(h); err != nil {
			g.harnessErrs = append(g.harnessErrs, HarnessError{Task: t, Harness: h, Err: err})
			g.warnings = append(g.warnings, fmt.Sprintf("taskgraph: task %q has an unknown harness: %v", t.Name, err))
		}
	}
}

// dedupeName returns name, or name-2 / name-3 / ... — the first candidate
// not already present in tasks. Only invoked for a name Load just repaired,
// so a repair that happens to collide with an existing task gets a stable,
// distinct identity instead of silently colliding; two files that both
// carry the same already-valid name are a separate, fatal condition (see
// the duplicate check in Load).
//
// The suffix is made to fit the project's name budget (MaxNameLenFor), not the
// absolute MaxNameLen: the whole point of the repair is to produce a name whose
// sandbox name sbx will accept, and appending "-2" must not undo that.
func dedupeName(name string, tasks map[string]*task.Task, workStream string) string {
	if _, exists := tasks[name]; !exists {
		return name
	}
	budget := task.MaxNameLenFor(workStream)
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("-%d", i)
		base := name
		// Trim base so base+suffix fits, but never past empty: a work stream
		// long enough to leave no room is already handled by SlugifyFor, and
		// slicing to a negative length here would panic.
		if over := len(base) + len(suffix) - budget; over > 0 {
			if over >= len(base) {
				base = ""
			} else {
				base = base[:len(base)-over]
			}
		}
		candidate := base + suffix
		if _, exists := tasks[candidate]; !exists {
			return candidate
		}
	}
}

// Tasks returns every task in the graph, sorted by name. Stable order makes
// audit logs and tests reproducible.
func (g *Graph) Tasks() []*task.Task {
	names := make([]string, 0, len(g.tasks))
	for n := range g.tasks {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*task.Task, len(names))
	for i, n := range names {
		out[i] = g.tasks[n]
	}
	return out
}

// Task returns the task with the given name, or nil.
func (g *Graph) Task(name string) *task.Task { return g.tasks[name] }

// Ready returns tasks whose status is `ready` AND every dependency is
// `committed`. Order is by name for determinism.
//
// A task that has already started running or has finished does not appear in
// Ready, regardless of its dependencies — the daemon's job is to advance it
// through its own state machine, not to relaunch it.
func (g *Graph) Ready() []*task.Task {
	out := []*task.Task{}
	for _, t := range g.Tasks() {
		if t.Status != task.StatusReady {
			continue
		}
		if g.depsCommitted(t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// AllCommitted is true when the graph has at least one task and every task
// is in StatusCommitted. The daemon uses this signal to transition the
// project to done. The "at least one" guard prevents an empty tasks/ dir
// (planning still pending) from spuriously satisfying the predicate.
func (g *Graph) AllCommitted() bool {
	if len(g.tasks) == 0 {
		return false
	}
	for _, t := range g.tasks {
		if t.Status != task.StatusCommitted {
			return false
		}
	}
	return true
}

// Empty reports whether the graph contains no tasks. Useful for the daemon
// to distinguish "planning hasn't run yet" from "tasks exist".
func (g *Graph) Empty() bool { return len(g.tasks) == 0 }

// HasPendingSeed reports whether the tasks dir holds at least one pending seed:
// a task file with a blank name and a non-blank description, written by the
// daemon's intake handler as the signal for the planning agent to flesh it
// into a real task. Seeds are deliberately excluded from the graph itself
// (they have no name and no place in the DAG yet), so this is the only way to
// tell the daemon "there is unplanned work here." The daemon uses it to
// re-arm planning for a project whose seed was orphaned — its status flip to
// `ready` was skipped or clobbered while another agent held the project slot.
func (g *Graph) HasPendingSeed() bool { return g.seeds > 0 }

// Landing returns a copy of g in which the named task, if it is at
// `committed`, is seen at `success` instead: its commit agent has written
// committed, but the daemon has not yet verified and finished the
// integration (docs/explanation/parallel-task-worktrees.md S5, I3). Until it has, the
// task has not landed, so it still holds its slot, its dependents are not
// Ready and the graph is not AllCommitted. Any other name returns g itself.
func (g *Graph) Landing(name string) *Graph {
	t := g.tasks[name]
	if t == nil || t.Status != task.StatusCommitted {
		return g
	}
	c := *g
	c.tasks = make(map[string]*task.Task, len(g.tasks))
	for n, o := range g.tasks {
		c.tasks[n] = o
	}
	landing := *t
	landing.Status = task.StatusSuccess
	c.tasks[name] = &landing
	return &c
}

func (g *Graph) depsCommitted(name string) bool {
	for _, dep := range g.deps[name] {
		if g.tasks[dep].Status != task.StatusCommitted {
			return false
		}
	}
	return true
}

func (g *Graph) validate() error {
	// Every named dependency must exist.
	for name, deps := range g.deps {
		for _, dep := range deps {
			if _, ok := g.tasks[dep]; !ok {
				return fmt.Errorf("taskgraph: task %q depends on unknown task %q", name, dep)
			}
		}
	}

	// Cycle detection via DFS with three colours: white (unvisited), gray
	// (on current path), black (fully explored).
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := make(map[string]int, len(g.tasks))
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch color[name] {
		case gray:
			return fmt.Errorf("taskgraph: dependency cycle: %s", formatCycle(path, name))
		case black:
			return nil
		}
		color[name] = gray
		path = append(path, name)
		for _, dep := range g.deps[name] {
			if err := visit(dep, path); err != nil {
				return err
			}
		}
		color[name] = black
		return nil
	}
	for name := range g.tasks {
		if color[name] == white {
			if err := visit(name, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func formatCycle(path []string, closer string) string {
	for i, n := range path {
		if n == closer {
			cycle := append(path[i:], closer)
			return strings.Join(cycle, " -> ")
		}
	}
	return closer
}

// InFlight returns the tasks that count against max_parallel_tasks
// (docs/explanation/parallel-task-worktrees.md S3): every task at `running` or `success`,
// sorted by name. A `success` task is queued or integrating; its work has not
// landed yet, so it still holds a slot. A push task counts from the moment its
// commit agent marks it `running`.
func InFlight(tasks []*task.Task) []*task.Task {
	var out []*task.Task
	for _, t := range tasks {
		if t.Status == task.StatusRunning || t.Status == task.StatusSuccess {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// InFlight is the package-level InFlight over the graph's tasks.
func (g *Graph) InFlight() []*task.Task { return InFlight(g.Tasks()) }

// Deferred is a Ready task that Runnable held back because it overlaps
// another task (H3). Overlaps names the in-flight tasks, the tasks admitted
// earlier in the same pass and the earlier deferred tasks (the barrier) that
// it overlaps, in that order. Reasons[i] says why Task overlaps Overlaps[i]
// (Graph.OverlapReason).
type Deferred struct {
	Task     *task.Task
	Overlaps []string
	Reasons  []string
}

// Admission is the result of one Runnable pass: the tasks to start, in
// admission order, and the tasks deferred for overlap.
type Admission struct {
	Admit    []*task.Task
	Deferred []Deferred
}

// Runnable picks which Ready tasks a scheduling pass may start alongside
// inflight (H3), admitting at most slots of them. The caller computes slots as
// min(limit − len(inflight), free global tokens); slots <= 0 admits nothing.
//
// Candidates are Ready() minus push tasks, which join the commit queue
// directly (Queued) instead of taking a task slot. They are walked in priority
// order: re-runs (attempts > 0) first, since a waiting re-run's base only gets
// staler; then the tasks with the most transitive dependents, which unblock
// the most work once they land; then name. A candidate is admitted if it
// overlaps (Graph.Overlap, so with a re-run's conflicting files added to its
// touches) no task in inflight, none admitted earlier in this pass and none
// deferred earlier in this pass. Otherwise it is deferred, and joins the
// barrier: a later candidate that overlaps a deferred one is deferred too, so
// a stream of later tasks cannot overtake an earlier one forever. An exclusive
// task (no hints) is therefore a full barrier: once it is deferred nothing
// behind it is admitted until it can start alone. The walk stops as soon as
// slots is used up; candidates after that point are neither admitted nor
// deferred.
//
// With one slot and nothing in flight this is the first candidate in priority
// order, whatever the hints say.
func (g *Graph) Runnable(inflight []*task.Task, slots int) Admission {
	var adm Admission
	var barrier []*task.Task
	cands := g.Ready()
	g.byPriority(cands)
	for _, t := range cands {
		if len(adm.Admit) >= slots {
			break
		}
		if t.IsPushTask() {
			continue
		}
		var over, why []string
		over, why = g.overlapping(t, inflight, over, why)
		over, why = g.overlapping(t, adm.Admit, over, why)
		over, why = g.overlapping(t, barrier, over, why)
		if len(over) > 0 {
			adm.Deferred = append(adm.Deferred, Deferred{Task: t, Overlaps: over, Reasons: why})
			barrier = append(barrier, t)
			continue
		}
		adm.Admit = append(adm.Admit, t)
	}
	return adm
}
