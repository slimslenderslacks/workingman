package tui

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// ProjectView is the read-only snapshot of a single project that the TUI's
// projects gallery renders. Construction goes through ScanProjects; callers
// never build this struct directly from a project.yaml.
type ProjectView struct {
	// Name is the basename of the directory containing the project.yaml.
	// Projects don't carry a name field on disk, so the directory name is
	// the closest stable identifier the user already recognises.
	Name string
	// Path is the absolute path to the project.yaml file. Used as the
	// stable key when diffing snapshots.
	Path        string
	Description string
	Branch      string
	Status      project.Status
	Repos       []project.Repo
	// NewRepos mirrors the project file's `new_repos` — repos that don't yet
	// exist and the daemon creates on first workspace use. Kept separate from
	// Repos so the detail pane can label them distinctly (they aren't
	// "involved" yet in the same sense until they exist).
	NewRepos []project.Repo
	// TaskCounts holds the number of tasks observed in each task.Status. A
	// status with zero tasks is omitted from the map.
	TaskCounts map[task.Status]int
	// Tasks is the full list of tasks for the project, ordered by run order:
	// completed tasks first (earliest completion at the top), then tasks that
	// haven't completed in taskgraph (alphabetical) order. Populated in the
	// same scan pass that computes TaskCounts so the Tasks pane doesn't have
	// to re-walk disk.
	Tasks []TaskView
	// LastUpdate is the mtime of the project.yaml file at scan time. Diff
	// logic uses it to detect changes even if the project's structured
	// fields are unchanged.
	LastUpdate time.Time
	// CreatedAt mirrors the project file's `created_at` field, stamped by
	// the daemon the first time it observed the populated project. Zero
	// for projects created before the field existed; those sort last.
	CreatedAt time.Time
	// Archive mirrors the project file's `archive` flag: the cleanup agent
	// has pushed a final commit, so the project is about to be archived by the
	// daemon (or its archive failed). The gallery renders those cards with a blue border.
	Archive bool
	// CronActive means the project has a `cron:` schedule that is still live —
	// set, and with its stop condition (`cron_until` / `cron_max_runs`) not yet
	// tripped. The gallery renders those cards with a green border so a scan of
	// the pane shows which streams still wake themselves up. Derived from
	// project.CronStopReason, the same predicate the daemon unschedules on, so
	// the border and the schedule can't disagree.
	CronActive bool
	// Cron is the raw schedule spec (e.g. "@every 1h"), shown in the card body
	// alongside the green border when CronActive is set. Empty when there is
	// no schedule.
	Cron string
	// WatchingPR mirrors project.Project.WatchingPR() — true when the project
	// is idle (status:idle) AND still being watched for PR review (Review, or
	// an unresolved PullRequests entry). The gallery renders those cards with
	// a green border too, a different shade from CronActive's, and lists the
	// watched PRs in the card body. Only meaningful (and only ever true) for
	// an idle project — one mid-fix-cycle (status:working) renders as an
	// ordinary working card instead, even though the same PR is still being
	// tracked underneath.
	WatchingPR bool
	// PullRequests mirrors the project file's recorded pull requests, for the
	// card body's short-link line when WatchingPR is set.
	PullRequests []project.PullRequest
	// LoadErr is the parse error when the project's project.yaml exists but
	// couldn't be decoded (e.g. an agent wrote a malformed field). Empty for a
	// healthy project. When set, the other structured fields are zero and the
	// gallery renders the card with an error badge instead of dropping it —
	// so a bad file is visible and debuggable rather than silently missing.
	LoadErr string
	// Hidden mirrors the project file's `hide` flag. The gallery leaves hidden
	// work streams out entirely unless the `tp` toggle is on (see
	// model.showHidden), in which case their cards are drawn with a "hidden"
	// marker so the one to `:show` can be picked out. Purely a display filter —
	// the daemon runs a hidden work stream exactly as it runs any other.
	Hidden bool
	// BlockedReason mirrors the project file's `blocked_reason` field — why a
	// blocked project is stuck, for the detail pane to surface without the
	// user having to open the raw file. Empty whenever the project isn't
	// blocked (see project.Project.BlockedReason's own contract).
	BlockedReason string
	// MaxParallel is the project's effective task limit
	// (project.Project.MaxParallel): 5 unless max_parallel_tasks sets it.
	MaxParallel int
	// Parallelism is taskgraph.ParallelismNote for the project: how many
	// tasks may run at once and why it may be fewer, for the detail pane's
	// hint when ready tasks wait. Empty when project.yaml does not load.
	Parallelism string
	// CommitQueue names the tasks waiting to be integrated onto the shared
	// branch, head first (taskgraph.Queued); each one's TaskView.QueuePos is
	// its place here.
	CommitQueue []string
	// Integrating names the task whose commit agent is running. It is not
	// read from disk: the model fills it in from the live sessions
	// (withLiveState) just before rendering, so ScanProjects leaves it empty
	// and projectViewEqual ignores it.
	Integrating string
	// Live is the daemon's in-memory state of the work stream (deferred,
	// review_poll, integrating, ...), set only by a backend fed by a daemon;
	// nil from ScanProjects, and then the views render nothing for it.
	Live []LiveState
}

// TaskView is the snapshot the Tasks pane renders for one task: name, model,
// per-task sandbox MCPs, policy rules, and current status, plus the path to
// the source YAML so the viewer can render it when the pane is focused. The
// slice fields make TaskView not directly comparable (==), so projectViewEqual
// compares them element-wise.
type TaskView struct {
	Name string
	// Model is the model the task ran under once known (resolved_model,
	// e.g. "claude-opus-5-5"), else the requested one ("default" for a task
	// that hasn't run yet). See task.Task.DisplayModel.
	Model string
	// Harness is the sbx template the task's sandbox was created from once
	// known (resolved_harness), else the requested harness name — "claude-acp"
	// unless the task's `harness:` names another. See task.Task.DisplayHarness.
	Harness    string
	StaticMCPs []string
	Policies   []policy.Rule
	Status     task.Status
	Path       string
	// CompletedAt mirrors the task file's `completed_at` — when the daemon
	// observed the task reach `committed`. Zero for tasks that haven't
	// committed (or committed before the field existed). It is the first choice
	// of Recency(), which the Tasks pane sorts by.
	CompletedAt time.Time
	// DependsOn mirrors the task file's `depends_on` list — the task graph's
	// edges, for the detail pane's task-graph rendering and the Tasks pane's
	// "deps" column.
	DependsOn []string
	// DependsOnReasons mirrors `depends_on_reasons`: why each dependency
	// exists, keyed by the dependency's name, for the Tasks pane's tree to
	// show on the edge. Nil when the task records none.
	DependsOnReasons map[string]string
	// Commits mirrors the task file's `commits` list — one entry per repo
	// the commit agent pushed changes to (Repo is the workspace-relative
	// repo directory name, not "org/name" — see commit.tmpl), for the
	// detail pane to show which repos a task actually touched. Empty on a
	// task that hasn't committed, or that committed nothing.
	Commits []task.Commit
	// CreatedAt is the task file's filesystem birth time (see birthTime),
	// since no task on disk records when it was created — only when it
	// completed. Best-effort: it falls back to ModTime on platforms that
	// don't expose a true birth time, and is zero if the file could not be
	// stat'd. The Tasks pane's "age" column renders time-since-CreatedAt, and
	// Recency() falls back to it for a task that hasn't completed.
	CreatedAt time.Time
	// Attempts mirrors the task file's `attempts`: the runs already spent.
	Attempts int
	// SucceededAt mirrors `succeeded_at`: when the daemon first saw the task
	// at success, which orders the commit queue. Zero when unset.
	SucceededAt time.Time
	// Worktree mirrors `worktree`: the task's own checkout, empty on the
	// legacy path and once it has been cleaned up after committing.
	Worktree string
	// QueuePos is the task's 1-based place in the project's commit queue,
	// 0 when it is not queued.
	QueuePos int
	// WaitingOn names the task's dependencies that are at success: done,
	// but not integrated yet, so this task can't start until they land.
	WaitingOn []string
	// Integration is the task file's report of its latest failed attempt to
	// land on the shared branch; nil when there is none.
	Integration *TaskIntegration
	// Gates mirrors the task file's `gates:` block: where the task stands at
	// each of its project's task gates, in run order
	// (docs/proposals/agent-extensibility.md M.3). Nil when it has none.
	Gates []TaskGate
	// Exclusive is task.Task.Exclusive: the task declares no independence
	// hints, so it never runs beside another task.
	Exclusive bool
	// ExclusiveReason is taskgraph.ExclusiveReason: why scheduling runs the
	// task alone ("no touches or areas hints", or an invalid hint), "" when
	// it need not.
	ExclusiveReason string
	// Live is the daemon's in-memory state of the task (running,
	// integrating, deferred, ...), set only by a backend fed by a daemon;
	// nil from ScanProjects, and then the views render nothing for it.
	Live []LiveState
	// The fields below are only shown by the full-screen task viewer
	// (task_viewer.go), which renders from this snapshot so it refreshes live
	// with the rest of the TUI.
	//
	// RequestedModel / ResolvedModel and RequestedHarness / ResolvedHarness
	// split what Model and Harness collapse into one display value: the
	// task file's `model` / `harness` and `resolved_model` /
	// `resolved_harness`. RequestedHarness is "" when the task names none.
	RequestedModel   string
	ResolvedModel    string
	RequestedHarness string
	ResolvedHarness  string
	// RequestedToolchain is the task file's `toolchain:` ("" = daemon default).
	RequestedToolchain string
	// Description, FailureReason, BlockedReason and Summary mirror the task
	// file's long text fields.
	Description   string
	FailureReason string
	BlockedReason string
	Summary       string
	// TaskBranch mirrors `task_branch`: wm/<project-branch>/<task>, empty on
	// the legacy path.
	TaskBranch string
	// CreatedFiles mirrors `created_files`.
	CreatedFiles []string
	// Touches mirrors `touches`: nil when the task declares no hint, non-nil
	// (possibly empty) when it does.
	Touches []string
	// Areas mirrors `areas`: the shared-hotspot tags, which with Touches let
	// the Tasks pane's tree say what two dependent tasks have in common when
	// no reason is recorded.
	Areas []string
	// DeferredBehind is, for a ready task whose dependencies have all
	// committed, the tasks in flight it overlaps (taskgraph.OverlapReason) —
	// the in-flight part of the daemon's live.deferred overlap_detail,
	// worked out from the task files since the TUI holds no handle on the
	// daemon. Scheduling will not start the task beside any of them. Nil
	// for every other task.
	DeferredBehind []TaskOverlap
}

// TaskOverlap is one task a ready task is held back behind (TaskView.
// DeferredBehind): Behind is that task's name and Reason what the two share,
// in taskgraph.OverlapReason's form ("internal/tui/**", "area:go-deps",
// "exclusive", ...).
type TaskOverlap struct {
	Behind string
	Reason string
}

// TaskIntegration is the part of a task's `integration:` block the Tasks pane
// and detail pane show: what went wrong landing it, where, and how many
// commit agent retries it has had.
type TaskIntegration struct {
	Result   string
	Repo     string
	Files    []string
	Attempts int
}

// TaskGate is one entry of a task's `gates:` block: the gate kind, its
// result (pending, running, pass, fail or block), the prompt version it ran
// with, when the result was recorded, and a failed gate's summary and
// findings.
type TaskGate struct {
	Kind     string
	Result   string
	Prompt   string
	At       time.Time
	Summary  string
	Findings string
}

func (a TaskGate) equal(b TaskGate) bool {
	return a.Kind == b.Kind && a.Result == b.Result && a.Prompt == b.Prompt && a.At.Equal(b.At) &&
		a.Summary == b.Summary && a.Findings == b.Findings
}

// taskGates is TaskView.Gates for a task file's gates.
func taskGates(gs []task.Gate) []TaskGate {
	if len(gs) == 0 {
		return nil
	}
	out := make([]TaskGate, len(gs))
	for i, g := range gs {
		out[i] = TaskGate{Kind: g.Kind, Result: string(g.Result), Prompt: g.Prompt, Summary: g.Summary, Findings: g.Findings}
		if g.At != nil {
			out[i].At = *g.At
		}
	}
	return out
}

func (a *TaskIntegration) equal(b *TaskIntegration) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Result == b.Result && a.Repo == b.Repo && a.Attempts == b.Attempts && slices.Equal(a.Files, b.Files)
}

// Recency is the single timestamp the Tasks pane orders by: the most recent
// thing that happened to this task. That is its completion when it has one and
// otherwise when its file was created — a task is born when the planning or
// review agent writes its file, and nothing else on disk records a later
// moment. Zero when neither is known, which sorts to the bottom.
//
// Collapsing both into one key is what makes the pane a plain most-recent-first
// list: a fix task the review agent just wrote appears at the top next to a task
// that just committed, rather than in a separate group ordered by name.
func (v TaskView) Recency() time.Time {
	if !v.CompletedAt.IsZero() {
		return v.CompletedAt
	}
	return v.CreatedAt
}

// ScanProjects walks each root for project.yaml files and returns a snapshot
// of every project it can load, sorted by CronActive (live cron schedules
// last, so the gallery keeps quiescent projects up front), then by CreatedAt
// descending (zero last), then by Path ascending as the final tie-break.
// Individual project- or task-file load failures are skipped rather than
// aborting the whole scan: a half-written file on disk shouldn't blank the
// gallery. A walk error on a root (e.g. root does not exist) is surfaced.
func ScanProjects(roots []string) ([]ProjectView, error) {
	var views []ProjectView
	seen := map[string]struct{}{}

	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				if entry != nil && entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() || filepath.Base(p) != project.FileName {
				return nil
			}
			abs, absErr := filepath.Abs(p)
			if absErr != nil {
				abs = p
			}
			if _, dup := seen[abs]; dup {
				return nil
			}
			seen[abs] = struct{}{}
			if v, ok := loadProjectView(abs); ok {
				views = append(views, v)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	sortProjectViews(views)
	return views, nil
}

// sortProjectViews orders views as ScanProjects returns them: live cron
// schedules last, then CreatedAt descending (zero last), then Path.
func sortProjectViews(views []ProjectView) {
	sort.Slice(views, func(i, j int) bool {
		if views[i].CronActive != views[j].CronActive {
			return !views[i].CronActive // cron-active projects sink to the end
		}
		ai, aj := views[i].CreatedAt, views[j].CreatedAt
		if !ai.IsZero() && !aj.IsZero() {
			if !ai.Equal(aj) {
				return ai.After(aj) // most recently created first
			}
		} else if !ai.IsZero() {
			return true
		} else if !aj.IsZero() {
			return false
		}
		// Tie-break (and stable fallback for un-stamped projects) on path.
		return views[i].Path < views[j].Path
	})
}

// visibleProjectViews is the gallery's display filter: every view when
// showHidden is on, otherwise only the ones not marked `hide: true`. Order is
// preserved, so the filtered list is still in ScanProjects' sort order.
//
// The filter lives here rather than in ScanProjects on purpose — the scan stays
// the complete picture of what's on disk, and the model keeps that, so flipping
// the `tp` toggle is a pure render change with no rescan and no window where
// hidden streams are simply unknown to the UI.
func visibleProjectViews(views []ProjectView, showHidden bool) []ProjectView {
	if showHidden {
		return views
	}
	out := make([]ProjectView, 0, len(views))
	for _, v := range views {
		if v.Hidden {
			continue
		}
		out = append(out, v)
	}
	return out
}

// hiddenProjectCount counts the work streams the filter above would drop —
// what the gallery reports when hiding has emptied it out, so an apparently
// blank pane never looks like lost work.
func hiddenProjectCount(views []ProjectView) int {
	n := 0
	for _, v := range views {
		if v.Hidden {
			n++
		}
	}
	return n
}

func loadProjectView(path string) (ProjectView, bool) {
	var mtime time.Time
	if info, err := os.Stat(path); err == nil {
		mtime = info.ModTime()
	}
	pr, err := project.Load(path)
	if err != nil {
		// A malformed file used to be dropped, which made the project vanish
		// from the gallery with no clue why. Surface it instead: a card with
		// the parse error, so the user can select it and see the error in the
		// detail pane and spot the bad field by opening the file directly.
		return ProjectView{
			Name:       filepath.Base(filepath.Dir(path)),
			Path:       path,
			LastUpdate: mtime,
			LoadErr:    err.Error(),
		}, true
	}
	counts, tasks, queue := tasksFor(filepath.Join(filepath.Dir(path), "tasks"), pr.TaskGates()...)
	var createdAt time.Time
	if pr.CreatedAt != nil {
		createdAt = *pr.CreatedAt
	}
	return ProjectView{
		Name:          filepath.Base(filepath.Dir(path)),
		Path:          path,
		Description:   pr.Description,
		Branch:        pr.Branch,
		Status:        pr.Status,
		Repos:         append([]project.Repo(nil), pr.Repos...),
		NewRepos:      append([]project.Repo(nil), pr.NewRepos...),
		TaskCounts:    counts,
		Tasks:         tasks,
		LastUpdate:    mtime,
		CreatedAt:     createdAt,
		Archive:       pr.Archive,
		CronActive:    pr.Cron != "" && !pr.CronExpired(),
		Cron:          pr.Cron,
		WatchingPR:    pr.Status == project.StatusIdle && pr.WatchingPR(),
		PullRequests:  append([]project.PullRequest(nil), pr.PullRequests...),
		Hidden:        pr.Hide,
		BlockedReason: pr.BlockedReason,
		MaxParallel:   pr.MaxParallel(),
		Parallelism:   parallelismNote(pr.MaxParallelTasks, tasks),
		CommitQueue:   queue,
	}, true
}

// parallelismNote is taskgraph.ParallelismNote over the task views.
func parallelismNote(configured int, tasks []TaskView) string {
	pending, exclusive := 0, 0
	for _, t := range tasks {
		if t.Status == task.StatusCommitted {
			continue
		}
		pending++
		if t.ExclusiveReason != "" {
			exclusive++
		}
	}
	return taskgraph.ParallelismNoteCounts(configured, pending, exclusive)
}

// tasksFor reads a project's tasks/ directory and returns the per-status
// counts, the ordered list of task views and the commit queue's task names,
// head first. All are derived from the same scan so a project that has 12
// tasks doesn't pay for the YAML decode twice.
//
// This is deliberately NOT taskgraph.Load: that loader is strict (it aborts on
// the first task with an empty name, a duplicate name, or a bad dependency),
// which is right for the daemon but wrong for display. A single offending file
// must not blank the whole pane. In particular the daemon's intake handler
// seeds a task with an empty name — the signal the planning agent keys off —
// and the pane must keep showing the project's existing tasks (plus the new
// seed) while planning runs to fill the name in, not wipe every task until it
// does. So we load each file
// independently, skip any that fail to parse (a half-written file on disk), and
// give an unnamed seed a display name from its filename stem so it shows up
// immediately as a pending row. Mirrors ScanProjects' per-file resilience.
//
// gates are the project's task gates (project.TaskGates): a success task
// joins the commit queue only once it has passed them all, as in
// taskgraph.Queued.
func tasksFor(tasksDir string, gates ...string) (map[task.Status]int, []TaskView, []string) {
	counts := map[task.Status]int{}
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return counts, nil, nil
	}
	tasks := make([]TaskView, 0, len(entries))
	loaded := make([]*task.Task, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		path := filepath.Join(tasksDir, e.Name())
		t, err := task.Load(path)
		if err != nil {
			continue
		}
		counts[t.Status]++
		// An unnamed seed (just written from an intake file, not yet named by
		// planning) still gets a row — under its filename stem — so the user
		// sees their new task land instead of the pane appearing to lose
		// everything.
		name := t.Name
		if name == "" {
			name = strings.TrimSuffix(e.Name(), ".yaml")
			t.Name = name
		}
		loaded = append(loaded, t)
		var completedAt time.Time
		if t.CompletedAt != nil {
			completedAt = *t.CompletedAt
		}
		var createdAt time.Time
		if info, statErr := os.Stat(path); statErr == nil {
			createdAt = birthTime(info)
		}
		tasks = append(tasks, TaskView{
			Name:            name,
			Model:           t.DisplayModel(),
			Harness:         t.DisplayHarness(),
			StaticMCPs:      append([]string(nil), t.StaticMCPs...),
			Policies:        append([]policy.Rule(nil), t.Policies...),
			Status:          t.Status,
			Path:            t.Path,
			CompletedAt:     completedAt,
			DependsOn:       append([]string(nil), t.DependsOn...),
			Commits:         append([]task.Commit(nil), t.Commits...),
			CreatedAt:       createdAt,
			Attempts:        t.Attempts,
			Worktree:        t.Worktree,
			Exclusive:       t.Exclusive(),
			ExclusiveReason: taskgraph.ExclusiveReason(t),

			RequestedModel:     t.Model,
			ResolvedModel:      t.ResolvedModel,
			RequestedHarness:   t.Harness,
			ResolvedHarness:    t.ResolvedHarness,
			RequestedToolchain: string(t.Toolchain),
			Description:        t.Description,
			FailureReason:      t.FailureReason,
			BlockedReason:      t.BlockedReason,
			Summary:            t.Summary,
			TaskBranch:         t.TaskBranch,
			CreatedFiles:       append([]string(nil), t.CreatedFiles...),
		})
		v := &tasks[len(tasks)-1]
		if t.SucceededAt != nil {
			v.SucceededAt = *t.SucceededAt
		}
		if t.Touches != nil {
			v.Touches = append([]string{}, (*t.Touches)...)
		}
		v.Areas = append([]string(nil), t.Areas...)
		if len(t.DependsOnReasons) > 0 {
			v.DependsOnReasons = maps.Clone(t.DependsOnReasons)
		}
		if in := t.Integration; in != nil {
			v.Integration = &TaskIntegration{Result: in.Result, Repo: in.Repo, Files: append([]string(nil), in.Files...), Attempts: in.Attempts}
		}
		v.Gates = taskGates(t.Gates)
	}
	if len(tasks) == 0 {
		return counts, nil, nil
	}
	// The queue and the waiting-on lists need every task loaded first. loaded
	// and tasks are still index-aligned here, before the sort.
	var queue []string
	pos := map[string]int{}
	for i, t := range taskgraph.Queued(loaded, gates...) {
		queue = append(queue, t.Name)
		pos[t.Name] = i + 1
	}
	inflight := taskgraph.InFlight(loaded)
	for i, t := range loaded {
		tasks[i].QueuePos = pos[t.Name]
		tasks[i].WaitingOn = taskgraph.WaitingOnIntegration(t, loaded)
		tasks[i].DeferredBehind = deferredBehind(t, loaded, inflight)
	}
	sortTasksByRecency(tasks)
	return counts, tasks, queue
}

// deferredBehind is TaskView.DeferredBehind for t: when t is a ready,
// non-push task whose dependencies have all committed — one the daemon's next
// scheduling pass would consider — the tasks in inflight it overlaps, each
// with taskgraph.OverlapReason. A task with an invalid hint overlaps
// everything as "exclusive", as taskgraph's effective hints have it. This is
// the in-flight half of taskgraph.Runnable's check; tasks deferred only
// behind others admitted or deferred in the same pass are not shown.
func deferredBehind(t *task.Task, loaded, inflight []*task.Task) []TaskOverlap {
	if t.Status != task.StatusReady || t.IsPushTask() {
		return nil
	}
	status := make(map[string]task.Status, len(loaded))
	for _, o := range loaded {
		status[o.Name] = o.Status
	}
	for _, dep := range t.DependsOn {
		if s, ok := status[dep]; ok && s != task.StatusCommitted {
			return nil
		}
	}
	var out []TaskOverlap
	for _, o := range inflight {
		if o.Name == t.Name {
			continue
		}
		reason := taskgraph.OverlapReason(t, o)
		if taskgraph.ExclusiveReason(t) != "" || taskgraph.ExclusiveReason(o) != "" {
			reason = "exclusive"
		}
		if reason != "" {
			out = append(out, TaskOverlap{Behind: o.Name, Reason: reason})
		}
	}
	return out
}

// sortTasksByRecency orders the Tasks pane most-recent-first: one ordering over
// every task by Recency(), newest at the top. Tasks whose recency is unknown
// (no completion stamp and an un-stat-able file) sink to the bottom.
//
// The sort is stable and callers hand it tasks in alphabetical order (ReadDir
// returns entries sorted by name), so same-instant ties stay alphabetical
// instead of shuffling between polls — the pane re-renders on every snapshot,
// and a list that reorders under the cursor is unusable.
func sortTasksByRecency(tasks []TaskView) {
	sort.SliceStable(tasks, func(i, j int) bool {
		ri, rj := tasks[i].Recency(), tasks[j].Recency()
		if ri.Equal(rj) {
			return false
		}
		if ri.IsZero() || rj.IsZero() {
			return !ri.IsZero() // a known time outranks an unknown one
		}
		return ri.After(rj)
	})
}

// WatchProjects polls roots on interval and emits a snapshot whenever the
// result differs from the previous one. The first snapshot is emitted
// immediately. The channel closes when ctx is cancelled. interval <= 0 falls
// back to one second.
//
// The channel is unbuffered: a slow consumer applies backpressure to the
// poller, which is the behaviour we want — a TUI that can't keep up has
// bigger problems than missed snapshots.
func WatchProjects(ctx context.Context, roots []string, interval time.Duration) <-chan []ProjectView {
	if interval <= 0 {
		interval = time.Second
	}
	out := make(chan []ProjectView)
	go func() {
		defer close(out)
		snap, err := ScanProjects(roots)
		if err != nil {
			snap = nil
		}
		select {
		case out <- snap:
		case <-ctx.Done():
			return
		}
		prev := snap
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				snap, err := ScanProjects(roots)
				if err != nil {
					continue
				}
				if projectViewsEqual(prev, snap) {
					continue
				}
				prev = snap
				select {
				case out <- snap:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

func projectViewsEqual(a, b []ProjectView) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !projectViewEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// reconcileProjectSelection returns the project path the gallery should keep
// highlighted after a snapshot refresh. Mirrors reconcileSelection (sessions)
// so the projects pane stays stable across live updates.
func reconcileProjectSelection(views []ProjectView, prevPath string) string {
	if len(views) == 0 {
		return ""
	}
	if prevPath != "" {
		for _, v := range views {
			if v.Path == prevPath {
				return prevPath
			}
		}
	}
	return views[0].Path
}

// moveProjectSelection shifts the project selection by delta cards, clamped
// to the list bounds.
func moveProjectSelection(views []ProjectView, currentPath string, delta int) string {
	if len(views) == 0 {
		return ""
	}
	idx := -1
	for i, v := range views {
		if v.Path == currentPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		if delta >= 0 {
			return views[0].Path
		}
		return views[len(views)-1].Path
	}
	idx += delta
	if idx < 0 {
		idx = 0
	}
	if idx >= len(views) {
		idx = len(views) - 1
	}
	return views[idx].Path
}

// reconcileTaskSelection mirrors reconcileProjectSelection for the Tasks
// pane: it keeps prevPath highlighted across snapshot refreshes when the
// task still exists, falls back to the first task when it doesn't, and
// returns "" when the list is empty.
func reconcileTaskSelection(tasks []TaskView, prevPath string) string {
	if len(tasks) == 0 {
		return ""
	}
	if prevPath != "" {
		for _, t := range tasks {
			if t.Path == prevPath {
				return prevPath
			}
		}
	}
	return tasks[0].Path
}

// moveTaskSelection shifts the task selection by delta rows, clamped to the
// list bounds. Mirrors moveProjectSelection.
func moveTaskSelection(tasks []TaskView, currentPath string, delta int) string {
	if len(tasks) == 0 {
		return ""
	}
	idx := -1
	for i, t := range tasks {
		if t.Path == currentPath {
			idx = i
			break
		}
	}
	if idx < 0 {
		if delta >= 0 {
			return tasks[0].Path
		}
		return tasks[len(tasks)-1].Path
	}
	idx += delta
	if idx < 0 {
		idx = 0
	}
	if idx >= len(tasks) {
		idx = len(tasks) - 1
	}
	return tasks[idx].Path
}

func projectViewEqual(a, b ProjectView) bool {
	if a.Name != b.Name || a.Path != b.Path ||
		a.Description != b.Description || a.Branch != b.Branch ||
		a.Status != b.Status || a.LoadErr != b.LoadErr ||
		a.Archive != b.Archive || a.CronActive != b.CronActive ||
		a.Cron != b.Cron || a.WatchingPR != b.WatchingPR ||
		a.Hidden != b.Hidden || a.BlockedReason != b.BlockedReason ||
		a.MaxParallel != b.MaxParallel || a.Parallelism != b.Parallelism || !slices.Equal(a.CommitQueue, b.CommitQueue) ||
		!a.LastUpdate.Equal(b.LastUpdate) || !slices.Equal(a.Live, b.Live) {
		return false
	}
	if len(a.Repos) != len(b.Repos) {
		return false
	}
	for i := range a.Repos {
		if a.Repos[i] != b.Repos[i] {
			return false
		}
	}
	if len(a.NewRepos) != len(b.NewRepos) {
		return false
	}
	for i := range a.NewRepos {
		if a.NewRepos[i] != b.NewRepos[i] {
			return false
		}
	}
	if len(a.PullRequests) != len(b.PullRequests) {
		return false
	}
	for i := range a.PullRequests {
		if !a.PullRequests[i].Equal(b.PullRequests[i]) {
			return false
		}
	}
	if len(a.TaskCounts) != len(b.TaskCounts) {
		return false
	}
	for k, v := range a.TaskCounts {
		if b.TaskCounts[k] != v {
			return false
		}
	}
	if len(a.Tasks) != len(b.Tasks) {
		return false
	}
	for i := range a.Tasks {
		if !taskViewEqual(a.Tasks[i], b.Tasks[i]) {
			return false
		}
	}
	return true
}

// taskViewEqual compares two TaskViews including their slice fields. Used by
// projectViewEqual now that TaskView holds StaticMCPs/Policies and is no
// longer directly comparable with ==. Order matters for both slices since
// rule order is meaningful and MCP order is what the planner wrote.
func taskViewEqual(a, b TaskView) bool {
	if a.Name != b.Name || a.Model != b.Model || a.Harness != b.Harness || a.Status != b.Status || a.Path != b.Path ||
		!a.CompletedAt.Equal(b.CompletedAt) || a.Attempts != b.Attempts || !a.SucceededAt.Equal(b.SucceededAt) ||
		a.Worktree != b.Worktree || a.QueuePos != b.QueuePos || a.Exclusive != b.Exclusive ||
		a.ExclusiveReason != b.ExclusiveReason ||
		!slices.Equal(a.WaitingOn, b.WaitingOn) || !a.Integration.equal(b.Integration) ||
		!slices.Equal(a.Live, b.Live) {
		return false
	}
	if a.RequestedModel != b.RequestedModel || a.ResolvedModel != b.ResolvedModel ||
		a.RequestedHarness != b.RequestedHarness || a.RequestedToolchain != b.RequestedToolchain || a.ResolvedHarness != b.ResolvedHarness ||
		a.Description != b.Description || a.FailureReason != b.FailureReason ||
		a.BlockedReason != b.BlockedReason || a.Summary != b.Summary || a.TaskBranch != b.TaskBranch ||
		!slices.Equal(a.CreatedFiles, b.CreatedFiles) ||
		(a.Touches == nil) != (b.Touches == nil) || !slices.Equal(a.Touches, b.Touches) ||
		!slices.Equal(a.Areas, b.Areas) || !maps.Equal(a.DependsOnReasons, b.DependsOnReasons) ||
		!slices.Equal(a.DeferredBehind, b.DeferredBehind) || !slices.EqualFunc(a.Gates, b.Gates, TaskGate.equal) {
		return false
	}
	if len(a.StaticMCPs) != len(b.StaticMCPs) {
		return false
	}
	for i := range a.StaticMCPs {
		if a.StaticMCPs[i] != b.StaticMCPs[i] {
			return false
		}
	}
	if len(a.Policies) != len(b.Policies) {
		return false
	}
	for i := range a.Policies {
		if a.Policies[i] != b.Policies[i] {
			return false
		}
	}
	if len(a.DependsOn) != len(b.DependsOn) {
		return false
	}
	for i := range a.DependsOn {
		if a.DependsOn[i] != b.DependsOn[i] {
			return false
		}
	}
	if len(a.Commits) != len(b.Commits) {
		return false
	}
	for i := range a.Commits {
		if a.Commits[i] != b.Commits[i] {
			return false
		}
	}
	return true
}
