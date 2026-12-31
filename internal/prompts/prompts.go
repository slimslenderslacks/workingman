package prompts

import (
	"path/filepath"
	"text/template"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/task"
)

// Data is the shared template input. Per-Kind templates use only the fields
// that apply to their role and ignore the rest.
type Data struct {
	Kind          agent.Kind
	Workspace     string   // absolute path to the workspace root
	ProjectPath   string   // absolute path to project.yaml
	ProjectName   string   // work-stream name: basename of the dir holding project.yaml
	TasksDir      string   // absolute path to the tasks/ directory
	BaseBranch    string   // for MergeAgent: the base branch whose origin/<BaseBranch> the project branch merges from
	Branch        string   // target branch (also the workspace name)
	UpstreamMoves []string // for MergeAgent: one line per repo whose origin/<BaseBranch> moved past the project branch, naming the repo and the new origin commit
	TaskPath      string   // for TaskAgent: path to this task's yaml
	TaskName      string   // for TaskAgent: name field of the task
	FailedTasks   []string // for WolfAgent: paths to failed/blocked task yamls
	BlockedReason string   // for WolfAgent: why the project was blocked
	// GatedTasks, for the WolfAgent, lists the gate results of the tasks a
	// gate stopped or that ended failed or blocked with gates on record: each
	// task with its `gates:` block (docs/proposals/agent-extensibility.md
	// M.3), so the wolf can tell a gate's verdict from the task's own failure.
	GatedTasks []GatedTask
	// InFlightTasks, for the WolfAgent, lists the tasks still in flight when
	// it launched: running tasks, then the commit queue head first, with the
	// one whose integration is running marked (docs/explanation/parallel-task-worktrees.md
	// X3). They finish on their own; the wolf must not edit them.
	InFlightTasks []InFlightTask
	// UnintegratedTasks, for the ArchiveAgent, lists the task worktrees and
	// branches still holding work that is not on Branch when it launched
	// (docs/explanation/parallel-task-worktrees.md X6): failed, blocked or stuck-success
	// tasks, and worktrees whose task file is gone. the archive that follows a
	// successful cleanup deletes them, so the agent reports them as work not carried into the branch.
	UnintegratedTasks []UnintegratedTask

	// BlockedSessionPath is the absolute path to the project's durable
	// blocked-session record (project.BlockedSessionPath) — for WolfAgent,
	// the file it should write/update with its diagnosis.
	BlockedSessionPath string
	// BlockedSessionSummary is the step-by-step summary a prior wolf
	// invocation left in that record, if any — for WolfAgent.
	BlockedSessionSummary string
	// BlockedSessionAttempted is what a prior wolf invocation already tried
	// or ruled out, if any — for WolfAgent.
	BlockedSessionAttempted []string

	Replan         bool     // for PlanningAgent: re-plan the existing tasks (a cron cycle) instead of preserving them
	IntakeFiles    []string // for PlanningAgent: absolute paths to pending intake/*.md files awaiting tasks
	ProjectChanges []string // for PlanningAgent: human-readable project.yaml changes since the last successful plan
	Worktree       string   // for PlanningAgent: absolute host path to the wsp worktree mounted as a second workspace (so source can be read without cloning); empty when no wsp is wired up
	// Critique, for the PlanningAgent, is set when this run is a revision an
	// after_plan project hook asked for (project.yaml pipeline.after_plan,
	// docs/proposals/agent-extensibility.md M.2): the hook reviewed the plan
	// the last run wrote and sent it back with its critique. The prompt tells
	// the planner to revise the plan to address it. Nil otherwise.
	Critique *PlanCritique
	// MaxParallelTasks, for the PlanningAgent, is the project's effective task
	// concurrency limit (project.MaxParallel). Above 1 the prompt asks for the
	// touches/areas parallelism hints (docs/explanation/parallel-task-worktrees.md H4); at
	// 1 hints have no effect and the prompt leaves them out.
	MaxParallelTasks int
	// Repos are the project's repos, for the PlanningAgent: a touches glob
	// starts with a repo's DirName (H1).
	Repos []Repo
	// Harnesses, for the PlanningAgent, are the harnesses a task's `harness:`
	// may name: every entry of the daemon's harness registry that can launch,
	// the default (claude-acp) first, then codex-acp, then the harnesses
	// file's entries (docs/proposals/agent-extensibility.md I.2). Empty when
	// the daemon has no registry (not in ACP mode).
	Harnesses []HarnessInfo
	// TaskGates, for the PlanningAgent, are the project's configured task
	// gates (project.yaml pipeline.task_gates), in run order: the declared
	// kinds that review every task after it reports success and before it
	// joins the commit queue (docs/proposals/agent-extensibility.md M.2), so
	// the planner can size tasks to pass them. Empty when none are configured.
	TaskGates []string
	// ProjectHarness, for the PlanningAgent, is the project.yaml `harness:`:
	// the harness a task without its own `harness:` runs under (and the one
	// planning itself runs in). Empty means the daemon default, claude-acp.
	ProjectHarness string

	// Touches and Areas, for the TaskAgent, are the task's declared
	// parallelism hints (H1). HasTouches tells an explicit `touches: []`
	// ("touches nothing") from no touches: at all.
	HasTouches bool
	Touches    []string
	Areas      []string

	// DynamicToolchain, for the TaskAgent, is true when the sandbox runs a
	// toolchain image (orch daemon --dynamic-toolchains, a built-in harness):
	// the agent may install what it needs with nix and records each package in
	// the toolchain file of the repo it concerns, so the next launch's image
	// has it. For the CommitAgent it is true when the daemon runs with
	// --dynamic-toolchains: the commit prompt then tells it to commit the
	// toolchain file; off, the prompt says nothing about it.
	DynamicToolchain bool

	// TaskWorktree, for the TaskAgent and CommitAgent, is the task's own
	// worktree root (<shared>/.worktrees/<task>, docs/explanation/parallel-task-worktrees.md
	// W2), holding one git worktree per repo on TaskBranch. Empty selects the
	// legacy wording: the task works, and the commit agent commits, in the
	// shared workspace on Branch.
	TaskWorktree string
	// TaskBranch is the task's branch, wm/<Branch>/<task> (W3).
	TaskBranch string
	// TaskBase is the per-repo commit TaskBranch started from (the task file's
	// base:), which the task agent diffs against to see what earlier attempts
	// left and the commit agent compares with to find repos with work.
	TaskBase []RepoCommit
	// Attempt, for the TaskAgent, is the task's attempts count: 0 on the first
	// run, n on the nth automatic retry. A retry with a TaskWorktree runs in the
	// worktree the previous attempt left, so the prompt says so.
	Attempt int
	// Resumed, for the TaskAgent, is true when the daemon reused an existing
	// worktree for this run (a stop/start, a restart, a wolf reset), so it may
	// hold an earlier run's changes even when Attempt is 0.
	Resumed bool
	// FetchBase, for the TaskAgent, is true when the daemon has just fetched
	// origin's base branch into the task's repos on the host (the task's
	// fetch_base marker), so origin/<base> is current and the agent must not
	// fetch (it has no network access to do so).
	FetchBase bool
	// Integration, for the TaskAgent, is set when this run is a re-run after
	// the commit agent could not integrate the task's branch: a rebase
	// conflict or a failed build check (docs/explanation/parallel-task-worktrees.md I4).
	// The prompt tells the agent to rebase onto Branch and resolve it.
	Integration *IntegrationReport
	// GateFindings, for the TaskAgent, are the task gates that failed (or
	// blocked) its last attempt, in run order, set when this run is the retry
	// they caused (docs/proposals/agent-extensibility.md M.3): the task file's
	// `gates:` entries at fail or block, with their summary and findings. The
	// prompt tells the agent to address them and report success again.
	GateFindings []GateReport
	// GateResultPath, for a task gate (a declared kind of shape task-gate),
	// is the file under the orch dir the gate writes its result to: pass,
	// fail or block, with a summary and findings. The daemon reads it when
	// the gate's session ends (docs/proposals/agent-extensibility.md M.3).
	// A gate's template must reference it.
	GateResultPath string
	// HookResultPath, for a project hook (a declared kind of shape
	// project-hook), is the file under the orch dir the hook writes its
	// result to: for an after_plan hook pass, revise or block, with a summary
	// and, for a revise, a critique; for an after_integrate hook pass or fail
	// with a summary; for a before_idle hook pass or fail, with a summary
	// and, for a fail, the tasks to add. The daemon reads it when the hook's
	// session ends (docs/proposals/agent-extensibility.md M.2). A hook's
	// template must reference it.
	HookResultPath string
	// HookPoint, for a project hook, is the hook point it runs at:
	// after_plan, after_integrate or before_idle (project.yaml pipeline,
	// docs/proposals/agent-extensibility.md M.2). One kind may be listed at
	// several points; its template can tell them apart by this.
	HookPoint string
	// HookTask, for an after_integrate project hook, is the name of the task
	// whose integration it runs after; its task file is in TasksDir. Empty at
	// the other hook points.
	HookTask string
	// Extra, for a declared kind, is its kind file's extra: block, the
	// free-form data its template reads as .Extra.<key>
	// (docs/proposals/agent-extensibility.md K.2). Templates execute with
	// missingkey=error, so a key the file does not set fails the render.
	Extra map[string]any
	// Verify, for the CommitAgent, is the project's pre-integration build
	// check command (R1); empty means none. DocsOnly is the daemon's verdict
	// that the task changed documentation only, which skips the check.
	Verify   string
	DocsOnly bool

	// Sandboxed, for the WolfAgent, is true when the wolf runs inside an sbx
	// sandbox (the ACP path) rather than directly on the host (a host terminal
	// tab: the --wolf-host escape hatch). A sandboxed wolf can only see the
	// control dir (and the project's wsp worktree, if any) and cannot reach host
	// tooling — sbx, the other agents' sandboxes, osascript — so its template
	// drops the host-only advice and tells it so. For the SleepyHeadAgent it
	// means the same (an ACP sandbox rather than a host terminal tab): the
	// conversation may reach it from a messaging channel as well as the TUI. The
	// ConciergeAgent is always sandboxed.
	Sandboxed bool

	// The fields below are for the WorkingmanAgent: the orch state it observes.
	// All of these are mounted into its sandbox at these same absolute paths:
	// Roots read-write (it edits project/task files and creates project.md and
	// intake files there, on the human's request), the rest read-only — the
	// directories of SnapshotFile and AuditLog, so their sibling files (the
	// daemon, acp-wrapper and channel logs) are visible too. Workspace is its
	// writable scratch directory. The WolfAgent gets SnapshotFile too, with
	// its directory mounted read-only, for the live integration state it
	// checks before committing on the shared branch.
	Roots        []string // orch roots (--root)
	SnapshotFile string   // the daemon's state snapshot (JSON); empty when publishing is off
	AuditLog     string   // the audit log file; empty when unknown
	SessionsRoot string   // ACP sessions root (<id>/session.json, <id>/stream.log)

	// StepUpDir is for the StepUpAgent: its request directory
	// (~/.workingman/step-up), whose requests/ it may write and results/ it
	// may read. It also reads SnapshotFile, AuditLog and SessionsRoot, like the
	// workingman agent, but has no Roots.
	StepUpDir string

	// IssueRepos is for the GithubIssueAgent: the tracked repositories
	// (owner/name) whose new issues it turns into projects. It also gets Roots
	// (the orch roots, read-write: it creates each project's directory and
	// project.md in the first one) and Workspace (its scratch dir, which holds
	// its seen-issues state file).
	IssueRepos []string

	// The fields below are for the ConciergeAgent. ConciergeDir is the daemon's
	// concierge directory (docs/research/concierge.md §4.3): requests/ is mounted
	// read-write, results/ and info/ (choices.json) read-only. ConciergeRoots
	// are the host directories mounted read-only so it can look at candidate
	// repos; the daemon only accepts workspaces under them.
	ConciergeDir   string
	ConciergeRoots []string

	// The fields below are for the SleepyHeadAgent.
	BehindProjects []BehindProject // cron projects that missed ticks, in the order to report them
	// ReplanInstruction says how to trigger a ONE-TIME re-plan of a single
	// behind project (e.g. a command to run or a file edit to make). The
	// launcher decides the mechanism and supplies the text; the template
	// embeds it verbatim.
	ReplanInstruction string
}

// InFlightTask is one task in flight for the wolf's prompt.
type InFlightTask struct {
	Name   string
	Status string // running | success
	// QueuePosition is the task's 1-based place in the commit queue, 0 when
	// it is not queued (a running task).
	QueuePosition int
	// Integrating is true for the task whose commit agent is running.
	Integrating bool
}

// UnintegratedTask is one task worktree or branch the archive agent reports
// as work that is not on the shared branch.
type UnintegratedTask struct {
	Name     string
	Status   string // the task's status; "orphaned" when its task file is gone
	Branch   string // the task branch, wm/<Branch>/<task>
	Worktree string // the task worktree root; "" when only the branch is left
	Why      string // what is unintegrated, e.g. "wm/b/t in gateway is not on b"
}

// Repo is one of the project's repos as the planning prompt needs it.
type Repo struct {
	DirName string // workspace dir name (workspace.Repo.DirName)
}

// HarnessInfo is one harness registry entry as the planning prompt needs it.
type HarnessInfo struct {
	Name        string   // the name a task's `harness:` gives
	Description string   // what the harness is for; may be empty
	Tools       []string // the tools its image adds, e.g. java, mvn; may be empty
}

// RepoCommit is one repo's commit, as in a task file's base: or commits:.
type RepoCommit struct {
	Repo string // workspace dir name of the repo
	Hash string
}

// IntegrationReport is a task file's integration: block as the task prompt
// needs it (task.Integration).
type IntegrationReport struct {
	Result string // conflict | verify_failed | error | partial
	Repo   string
	Files  []string
	Onto   []RepoCommit
	Output string
	Landed []string
}

// GateReport is one entry of a task file's gates: block as the task and wolf
// prompts need it (task.Gate).
type GateReport struct {
	Kind     string // the gate's declared agent kind
	Result   string // pending | running | pass | fail | block
	Summary  string // one line; set on a fail or block
	Findings string // the gate's report, capped (task.MaxGateFindings); set on a fail or block
}

// PlanCritique is an after_plan project hook's request that the plan be
// revised, as the planning prompt needs it.
type PlanCritique struct {
	Kind     string // the hook's declared agent kind
	Summary  string // one line
	Critique string // the hook's critique, capped (task.MaxGateFindings)
	// Revision is the revision this run is, from 1, and MaxRevisions how many
	// the daemon allows before it blocks the project instead.
	Revision     int
	MaxRevisions int
}

// GatedTask is one task with gate results, for the wolf's prompt.
type GatedTask struct {
	Name   string
	Path   string // absolute path to the task file
	Status string // the task's status
	Gates  []GateReport
}

// BehindProject is one cron project the SleepyHeadAgent must report on.
type BehindProject struct {
	Name        string // work-stream name
	ProjectPath string // absolute path to the project's project.yaml
	Cron        string // the project's cron spec
	LastFired   string // when the cron last fired (human-readable); empty if never
	MissedCount int    // how many ticks were missed
	MostRecent  string // the most recent missed tick (human-readable)
	Status      string // current project status (idle, working, blocked, ...)
}

// tmplFuncs are the helpers available to every template.
//
// `nameBudget` gives a template the exact per-task-name character budget for a
// work stream: the sandbox name is "<ProjectName>-<task-name>" and must fit
// sbx.MaxNameLen, so a task name may be at most that minus the work stream and
// its hyphen. Templates MUST call this rather than spelling the arithmetic out
// — any prompt that hardcodes the limit is one place for it to drift from what
// taskgraph.Load enforces, and a prompt that quotes a larger number than the
// loader accepts produces names that get silently repaired out from under the
// agent that chose them.
//
// `intakeRef` is the `source.ref` a planner records on the tasks it creates
// for an intake file (task.IntakeRefFor), so the prompt and the API's intake
// listing agree on the name.
//
// `sub` remains for ordinary arithmetic in templates.
var tmplFuncs = template.FuncMap{
	"intakeRef":  task.IntakeRefFor,
	"sub":        func(a, b int) int { return a - b },
	"nameBudget": sbx.NameBudget,
	"dir":        filepath.Dir,
	"add":        func(a, b int) int { return a + b },
	"join":       filepath.Join,
}

// hookKinds are the kinds whose template has a hook block, in the order
// [HookNames] lists them.
var hookKinds = []agent.Kind{
	agent.ProjectAgent,
	agent.PlanningAgent,
	agent.TaskAgent,
	agent.WolfAgent,
	agent.CommitAgent,
	agent.ArchiveAgent,
	agent.ReviewAgent,
	agent.WorkingmanAgent,
	agent.SleepyHeadAgent,
	agent.StepUpAgent,
	agent.ConciergeAgent,
	agent.GithubIssueAgent,
	agent.MergeAgent,
}

// HookName is the name of the empty {{block}} hook in kind's template,
// "<kind>-extra" (docs/proposals/agent-extensibility.md X.2). A partial that
// defines it ({{define "task-extra"}}...{{end}}) adds site guidance to that
// kind's prompt without forking the whole template. The hook sits on a line
// of its own between two paragraphs, so the defined text starts a line and
// should end with a blank line; left undefined it renders nothing.
func HookName(kind agent.Kind) string { return kind.String() + "-extra" }

// HookNames lists every hook block the default templates define, for docs
// and tooling.
func HookNames() []string {
	names := make([]string, len(hookKinds))
	for i, k := range hookKinds {
		names[i] = HookName(k)
	}
	return names
}

// Render returns the instruction text for the given Kind, rendered from the
// default store (the embedded templates). [Store.Render] returns the versions
// and sources as well.
func Render(kind agent.Kind, data Data) (string, error) {
	r, err := defaultStore.Render(kind, data)
	if err != nil {
		return "", err
	}
	return r.Text, nil
}
