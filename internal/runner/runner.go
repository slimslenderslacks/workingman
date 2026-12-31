package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/setup"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/terminal"
	"github.com/slimslenderslacks/work/internal/workspace"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// Plan is the request shape. Fields that don't apply to a Kind are ignored.
type Plan struct {
	Kind agent.Kind

	// WorkingDir, when set, is used directly — no wsp workspace is created.
	// Set this for agents that run in the project's control directory
	// (project, planning, wolf).
	//
	// Leave WorkingDir empty for agents that need a wsp workspace (task,
	// commit, archive); in that case Branch + Repos are required so
	// workspace.Manager can provision one. The archive agent is in that group
	// because its whole job — inspecting `git status` and committing —
	// happens in the repos, not in the control dir.
	WorkingDir string
	Branch     string
	Repos      []workspace.Repo

	// TaskWorktree is the task's worktree root
	// (<shared>/.worktrees/<task>, docs/explanation/parallel-task-worktrees.md W2), set by
	// the daemon for a task that has one. For a TaskAgent it is the working
	// directory: the shared workspace is still provisioned (the daemon cut the
	// worktree from it), but the agent runs in, and mounts, only its own
	// worktree. For a CommitAgent it selects the worktree branch of the commit
	// prompt; the commit agent itself still runs in the shared workspace,
	// where the shared branch is checked out. Empty means the legacy path:
	// both agents work in the shared tree.
	TaskWorktree string
	// TaskBranch is the task's branch (wm/<project-branch>/<task>) when
	// TaskWorktree is set. Only the prompts read it.
	TaskBranch string
	// TaskBase is the per-repo commit the task branch started from (the task
	// file's base:). Only the prompts read it.
	TaskBase []task.Commit
	// Attempt is the task's attempts count: 0 on the first run, n on the nth
	// automatic retry. Only the task prompt reads it.
	Attempt int
	// Resumed is true when the daemon reused an existing task worktree for
	// this launch rather than cutting a new one, so it may hold an earlier
	// run's changes. Only the task prompt reads it.
	Resumed bool
	// FetchBase is true when the daemon fetched origin's base branch into the
	// task's repos just before this launch (the task's fetch_base marker).
	// Only the task prompt reads it.
	FetchBase bool
	// Integration is the task's latest integration report (the task file's
	// integration:), set for a TaskAgent re-run after an integration conflict
	// or a failed build check (docs/explanation/parallel-task-worktrees.md I4). Only the
	// task prompt reads it.
	Integration *task.Integration
	// GateFindings are the task file's gates: entries at fail or block, set
	// for a TaskAgent re-run that a task gate sent back
	// (docs/proposals/agent-extensibility.md M.3). Only the task prompt reads
	// them.
	GateFindings []task.Gate
	// TaskGates are the project's configured task gates, in run order. Only
	// the planning prompt reads them.
	TaskGates []string
	// GateResultPath, for a task gate (a declared kind of shape task-gate),
	// is the file under the orch dir it writes its verdict to
	// (GateResultPath, docs/proposals/agent-extensibility.md M.3). Only the
	// gate's prompt reads it; the daemon reads the file when the gate ends.
	GateResultPath string
	// HookResultPath, for a project hook (a declared kind of shape
	// project-hook), is the file under the orch dir it writes its verdict to
	// (HookResultPath, docs/proposals/agent-extensibility.md M.2). Only the
	// hook's prompt reads it; the daemon reads the file when the hook ends.
	HookResultPath string
	// HookPoint, for a project hook, is the hook point it runs at
	// (after_plan, after_integrate, before_idle), and HookTask, at
	// after_integrate, the name of the task just integrated. Only the hook's
	// prompt reads them.
	HookPoint string
	HookTask  string
	// Critique, for a PlanningAgent relaunched because an after_plan hook
	// asked for a revision (M.2), is that hook's critique. Only the planning
	// prompt reads it.
	Critique *prompts.PlanCritique
	// Verify is the project's pre-integration build check command (R1) and
	// DocsOnly the daemon's verdict that the task changed documentation only,
	// so the check is skipped. Only the commit prompt reads them.
	Verify   string
	DocsOnly bool
	// WorktreeMounts are the extra host paths a TaskAgent with a TaskWorktree
	// mounts read-write next to it (W5): each repo's git common dir — where
	// the worktree's objects, refs and admin dir live — and the shared
	// workspace's .gomodcache when one is staged. Computed by the daemon,
	// which owns the git calls. Ignored for every other Kind.
	WorktreeMounts []string
	// Touches and Areas are the task's declared parallelism hints (the task
	// file's touches:/areas:, docs/explanation/parallel-task-worktrees.md H1). Only the
	// task prompt and its .orch/context.yaml read them.
	Touches *[]string
	Areas   []string
	// Toolchain is the task's `toolchain:` mode (static, dynamic or empty
	// for the daemon default); see Runner.useToolchain.
	Toolchain task.ToolchainMode
	// MaxParallelTasks is the project's effective task concurrency limit.
	// Only the planning prompt reads it: above 1 it asks for the hints (H4).
	MaxParallelTasks int

	// BaseBranch and UpstreamMoves are the MergeAgent's: the base branch whose
	// origin/<BaseBranch> moved past the project branch, and a line per repo
	// naming the new origin commit. Only the merge prompt reads them.
	BaseBranch    string
	UpstreamMoves []string

	ProjectPath string
	TasksDir    string
	TaskPath    string
	TaskName    string
	FailedTasks []string
	// InFlightTasks is the wolf's list of tasks still in flight (X3); see
	// prompts.Data.InFlightTasks.
	InFlightTasks []prompts.InFlightTask
	// UnintegratedTasks is the archive agent's list of task work not on the
	// shared branch (X6); see prompts.Data.UnintegratedTasks.
	UnintegratedTasks []prompts.UnintegratedTask
	// GatedTasks is the wolf's list of tasks with gate results (M.3); see
	// prompts.Data.GatedTasks.
	GatedTasks []prompts.GatedTask

	// StaticMCPs are the MCP server names this agent's sandbox should be able
	// to reach. Forwarded by the daemon from the task's static_mcps field for
	// task and commit agents (commit copies the task's settings into its own
	// sandbox), and
	// set by the daemon for the review agent. They are no longer attached as
	// sbx static MCPs (`--static-mcp`): when Runner.MCPGatewayURL is set they
	// are the catalog server names requested for the sandbox's per-sandbox
	// codemode gateway (see Runner.MCPServersFor). Empty means
	// Runner.MCPGatewayServers.
	StaticMCPs []string

	// Policies are sbx policy rules applied to the sandbox right after
	// `sbx create` and before any `sbx exec`. Forwarded by the daemon from
	// the task's policies field for task and commit agents (the commit
	// agent's sandbox gets the task's rules too). No session pushes from its
	// sandbox — the daemon pushes from the host — so none needs a rule to
	// reach the git host.
	Policies []policy.Rule

	// SaveSandbox forwards the task's save_sandbox field to the acp-wrapper so
	// it preserves the sandbox on exit instead of removing it. Only meaningful
	// for the task and commit agents (the ones with a per-task sandbox);
	// planning/project/wolf leave it false. See task.Task.SaveSandbox.
	SaveSandbox bool

	// Model forwards the task's model field to the acp-wrapper as --model, which
	// sets ANTHROPIC_MODEL for the agent. The task and commit agents set it; empty or
	// task.ModelDefault leaves claude on its own default. See task.Task.Model.
	Model string

	// Harness forwards the task's harness field: which agent harness (kit +
	// sbx template) the session's sandbox is built from. Empty or
	// task.HarnessDefault selects the Runner's configured Kit/Image (claude);
	// task.HarnessCodex selects CodexImage (Codex); another name selects that
	// entry of the harnesses file, and an unknown one fails the launch (see
	// Runner.Registry). See task.Task.Harness.
	Harness string

	// Replan asks the planning agent to re-plan the project's existing tasks
	// rather than treat them as settled — set by the daemon on a cron firing.
	// Only the planning agent's prompt reads it. See project.Project.Replan.
	Replan bool

	// IntakeFiles are absolute paths to pending intake/*.md files — markdown
	// dropped into the project's intake/ directory that hasn't yet been
	// turned into tasks. Only the planning agent's prompt reads it: it's told
	// to read each one, create the task(s) it describes, and rename it to
	// *.processed so it isn't offered again next time. Forwarded from a fresh
	// directory scan at launch time (see daemon.pendingIntakeFiles), not
	// stored anywhere on disk.
	IntakeFiles []string

	// ProjectChanges is a human-readable line per intent field (description,
	// repos/new_repos, branch, cron) that changed in project.yaml since the
	// planning agent last successfully ran — see
	// project.PlannedSnapshot.Describe. Only the planning template reads it.
	// Any newly-added repos it describes have already been cloned into the
	// workspace by the daemon before this launch (see daemon.syncPlannedRepos),
	// so the agent doesn't need to run anything itself to pick them up.
	ProjectChanges []string

	// BlockedReason, when set, is the message surfaced to the wolf agent
	// describing why the project entered status:blocked. Ignored for any
	// other Kind. Mirrors the project file's blocked_reason field but is
	// passed in directly so the daemon doesn't depend on the agent
	// re-parsing the YAML.
	BlockedReason string

	// BlockedSessionPath is the absolute path to the project's durable
	// blocked-session record (see project.BlockedSessionPath), surfaced so
	// the wolf's prompt names the exact file it should write/update. Ignored
	// for any Kind but wolf.
	BlockedSessionPath string
	// BlockedSessionSummary, when non-empty, is the step-by-step summary the
	// wolf left behind in that record on a prior investigation of this
	// project — read back so the wolf starts from what it already learned
	// instead of re-deriving it from scratch. Ignored for any Kind but wolf.
	BlockedSessionSummary string
	// BlockedSessionAttempted mirrors the prior record's list of what the
	// wolf already tried or ruled out. Ignored for any Kind but wolf.
	BlockedSessionAttempted []string

	Skills []setup.Skill

	// Persistent asks for a conversational ACP session instead of a one-shot
	// one: the acp-wrapper is launched with --persistent (not --exit-when-empty)
	// so the agent keeps running across client disconnects and ends only when it
	// exits, its project leaves `blocked` (wolf), or it goes idle. Set by the
	// daemon for the wolf. Ignored on the host (terminal tab) path, where the
	// claude process is already long-lived.
	Persistent bool

	// WritableMounts, for the workingman and sleepy-head agents, are host paths
	// bind-mounted into the sandbox READ-WRITE next to its scratch directory
	// (WorkingDir). For the workingman agent: the orch roots, where it edits
	// project.yaml / tasks/*.yaml and creates project.md / intake/*.md on a
	// human's request. For sleepy-head: the orch dirs of the behind projects,
	// where it drops catch-up markers. For the archive agent: the backup root
	// (<root>.backup/), mounted after its workspace and orch dir. Ignored for
	// every other Kind. See workingmanWorkspaces.
	WritableMounts []string

	// ReadOnlyMounts, for the workingman agent, are host paths bind-mounted into
	// its sandbox READ-ONLY (sbx's `<path>:ro`) next to its writable mounts: the
	// snapshot dir, the audit-log dir and the ACP sessions root. See
	// workingmanWorkspaces. For the wolf, they follow its control dir and
	// source worktree: the daemon's state dir, so it can read the live
	// snapshot (docs/explanation/parallel-task-worktrees.md X3). Ignored for every other
	// Kind.
	ReadOnlyMounts []string

	// Observe describes what the workingman agent observes, for its prompt and
	// .orch/context.yaml. Ignored for every other Kind.
	Observe Observe

	// BehindProjects and ReplanInstruction, for the sleepy-head agent, are the
	// cron projects that missed ticks and the text telling it how to trigger a
	// one-time catch-up of one. Ignored for every other Kind.
	BehindProjects    []prompts.BehindProject
	ReplanInstruction string

	// SessionName is the session name (the key a terminal tab is tracked by).
	// If empty, Runner derives one from Kind and Branch (or Kind and a short
	// hash of WorkingDir).
	SessionName string
}

// Observe is the description of the orch state a workingman agent may read:
// everything in it is also mounted (the roots read-write, see
// Plan.WritableMounts; the rest read-only, see Plan.ReadOnlyMounts), at the same
// absolute host path the daemon uses.
type Observe struct {
	Roots        []string // orch roots (--root): <root>/<work-stream>/{project.yaml,tasks/}
	SnapshotFile string   // the daemon's state snapshot (JSON); empty when publishing is off
	AuditLog     string   // the audit log file; empty when unknown
	SessionsRoot string   // ACP sessions root: <root>/<id>/{session.json,stream.log}
	// StepUpDir is the Step-Up agent's request directory
	// (~/.workingman/step-up): requests/ is mounted read-write and results/
	// read-only. Empty for every other agent.
	StepUpDir string
	// IssueRepos are the repositories (owner/name) the GitHub-issue agent
	// watches. Empty for every other agent.
	IssueRepos []string
	// ConciergeDir is the concierge agent's directory (<dir>/requests mounted
	// read-write, <dir>/results and <dir>/info read-only), and ConciergeRoots
	// the candidate roots mounted read-only. Empty for every other agent.
	ConciergeDir   string
	ConciergeRoots []string
}

// WorkingmanAgentSandbox is the sbx sandbox name — and WorkingmanAgentSession the
// ACP session id — of the workingman agent. There is exactly one, independent of
// any project path.
const (
	WorkingmanAgentSandbox = "workingman-agent"
	WorkingmanAgentSession = "workingman-agent"
)

// SleepyHeadSandbox is the sbx sandbox name — and SleepyHeadSession the ACP
// session id — of the sleepy-head agent. There is at most one, independent of
// any project path.
const (
	SleepyHeadSandbox = "sleepy-head"
	SleepyHeadSession = "sleepy-head"
)

// StepUpSandbox is the sbx sandbox name — and StepUpSession the ACP session
// id — of the Step-Up agent. There is exactly one, independent of any project
// path. post-office identifies it by the sandbox name, so the two must stay in
// step with mcpserver.DefaultRecipients (as must WorkingmanAgentSandbox).
const (
	StepUpSandbox = "step-up"
	StepUpSession = "step-up-agent"
)

// StepUpMCPs are the Step-Up agent's gateway servers: post-office only, on a
// static gateway (MCPGatewayDynamic is false for it), so it cannot mcp-add
// anything else.
var StepUpMCPs = []string{"post-office"}

// GithubIssueSandbox is the sbx sandbox name — and GithubIssueSession the ACP
// session id — of the GitHub-issue agent. There is exactly one, independent of
// any project path.
const (
	GithubIssueSandbox = "github-issue"
	GithubIssueSession = "github-issue-agent"
)

// GithubIssueMCPs are the GitHub-issue agent's gateway servers: github, to
// read the tracked repos' issues, and post-office, to ask the operator. The
// gateway is static (MCPGatewayDynamic is false for it).
var GithubIssueMCPs = []string{"github", "post-office"}

// CommandBuilder produces the argv that the launcher runs inside the
// workspace. Production builds a claude invocation; tests can return
// `sleep 1` or similar.
type CommandBuilder func(kind agent.Kind, workingDir string) []string

const OpeningPrompt = "Read .orch/instructions.md and .orch/context.yaml, then follow the instructions."

// DefaultCommandBuilder returns the production command: claude-code, told to
// read the instructions and context the orchestrator just wrote.
//
// Autonomous kinds (project, planning, task, commit, archive) use --print so
// claude executes one turn — including any tool use needed to complete the task
// — and exits. That exit ends the session and lets the daemon chain to the
// next phase.
//
// The wolf, the one interactive kind, omits --print: on the host path a human
// drives the conversation in the wolf's terminal tab, so claude must remain at the prompt waiting for
// guidance on the blocked project.
//
// Sandbox wrapping (running claude inside an `sbx exec`) is layered on by
// Runner.Start *after* this builder returns — keeping the builder pure of
// sandbox concerns lets tests substitute their own commands without
// reasoning about wrapping.
func DefaultCommandBuilder(kind agent.Kind, _ string) []string {
	cmd := []string{"claude", "--dangerously-skip-permissions"}
	if !kind.Interactive() {
		cmd = append(cmd, "--print")
	}
	cmd = append(cmd, OpeningPrompt)
	return cmd
}

// SandboxSpec describes the sandbox a SandboxCreator should ensure exists.
// Name is the sbx sandbox name; Workspaces are host paths to bind-mount (the
// first is the primary cwd, the rest are extra mounts); Policies are sbx
// policy rules applied immediately after `sbx create` and before any
// `sbx exec` (one `sbx policy ...` invocation per rule, in order).
// MCPGateway is the sandbox's per-sandbox MCP gateway manager: its allow
// rules are applied after Policies, and its recorded gateway is released
// when the creator removes the sandbox. A creator that creates the sandbox
// mints its gateway first (mcpgateway.Manager.Prepare) and records it; the
// caller then gets it — or a replacement for a reused sandbox whose gateway is
// gone — from mcpgateway.Manager.Ensure and passes MCP_URL per `sbx exec`.
// The zero value means no gateway.
//
// ExtraCACerts is the absolute path of the per-laptop extra-CA PEM bundle
// (Runner.ExtraCACerts) the sandbox must trust; empty means none.
type SandboxSpec struct {
	Name         string
	Workspaces   []string
	Policies     []policy.Rule
	MCPGateway   mcpgateway.Manager
	ExtraCACerts string
}

// SandboxCreator ensures a sandbox described by spec exists.
//
// Task/commit agents need two mounts: the worktree (for code) and the
// project's orch dir (for `project.yaml` and `tasks/*.yaml`, which live
// outside the worktree).
//
// Must be idempotent: the daemon re-dispatches across restarts. The default
// implementation treats "already exists" errors from sbx as success.
type SandboxCreator func(ctx context.Context, spec SandboxSpec) error

// DefaultSandboxCreator ensures a sandbox named spec.Name exists with exactly
// the given workspaces mounted. The flow is:
//
//  1. `sbx ls --json` to find the existing sandbox (if any).
//  2. If it exists with the same set of workspaces → reuse it. We do NOT
//     inspect policies on an existing sandbox because sbx ls doesn't surface
//     those details. (A retry of the same task reuses the same sandbox.)
//     spec.Policies and then the MCP gateway's allow rules are re-applied,
//     best effort, as acp-wrapper does, so rules added to the task since the
//     sandbox was created hold.
//     Its MCP gateway, if any, is kept: the caller reuses it when still live,
//     or mints a new one — MCP_URL is per-exec, so a gone gateway never
//     forces a recreate.
//  3. If it exists with a different workspace set → `sbx rm --force`,
//     release its recorded MCP gateway (best effort), then recreate. This
//     self-heals when the daemon's idea of the desired mounts has grown
//     (e.g. task agents added the orch dir as a second mount).
//  4. Otherwise mint the MCP gateway (spec.MCPGateway.Prepare — before the
//     sandbox exists), `sbx create claude --name <name> <ws...>`, then one
//     `sbx policy <action> <kind> --sandbox <name> <resource>` per rule in
//     spec.Policies (in declaration order, so deny-all + allow-host
//     compositions evaluate left-to-right as written), then the MCP
//     gateway's allow rules (spec.MCPGateway.PolicyRules), then record the
//     gateway (DELETEd instead if any step failed). No `--static-mcp`
//     flags: MCP servers are reached through the gateway.
//
// When spec.ExtraCACerts is set, the bundle is re-read on every call and
// installed (sbx.EnsureExtraCA) after the policies on create, and on reuse
// too, so a sandbox that predates the setting converges; a failed install
// fails the call (and discards a just-minted gateway).
//
// Recreation is safe here because we never use --clone — the sandbox is a
// thin bind-mount wrapper, so rm just stops the container and leaves the
// host paths (worktrees, orch dir) untouched.
func DefaultSandboxCreator(ctx context.Context, spec SandboxSpec) error {
	if len(spec.Workspaces) == 0 {
		return fmt.Errorf("sandbox: at least one workspace is required")
	}
	// Re-read the extra CA per launch, as acp-wrapper does: the file may have
	// been refreshed (or broken) since orch validated it at startup.
	ca, err := loadSpecExtraCA(spec.ExtraCACerts)
	if err != nil {
		return err
	}
	existing, err := readSandboxWorkspaces(ctx, spec.Name)
	if err != nil {
		return err
	}
	if existing != nil {
		if sameWorkspaceSet(existing, spec.Workspaces) {
			// Best-effort, like acp-wrapper's reuse path: rules the task
			// gained since the sandbox was created (Step-Up persists its
			// changes to policies:) hold, and a sandbox created before the
			// gateway was configured can still reach it.
			rules := append([]policy.Rule(nil), spec.Policies...)
			if gw, err := spec.MCPGateway.PolicyRules(); err == nil {
				rules = append(rules, gw...)
			}
			for _, r := range rules {
				if r.Validate() == nil {
					_ = exec.CommandContext(ctx, "sbx", r.CLIArgs(spec.Name)...).Run()
				}
			}
			// The sandbox may predate the extra CA setting: ensure it on
			// every launch (a no-op when already installed).
			if _, err := sbx.EnsureExtraCA(ctx, sandboxRun, "sbx", spec.Name, ca); err != nil {
				return err
			}
			return nil
		}
		rm := exec.CommandContext(ctx, "sbx", "rm", "--force", spec.Name)
		if out, err := rm.CombinedOutput(); err != nil {
			return fmt.Errorf("sbx rm %s: %w: %s", spec.Name, err, strings.TrimSpace(string(out)))
		}
		spec.MCPGateway.Release(ctx, spec.Name)
	}
	gwRules, err := spec.MCPGateway.PolicyRules()
	if err != nil {
		return fmt.Errorf("sbx policy %s: %w", spec.Name, err)
	}
	// Mint the gateway before the sandbox exists; record it once the sandbox
	// and its policies are in place (the caller's Ensure then reuses it), and
	// DELETE it again if any step fails.
	gw := spec.MCPGateway.Prepare(ctx, spec.Name)
	fail := func(err error) error {
		spec.MCPGateway.Discard(ctx, gw)
		return err
	}
	args := []string{"create", "claude", "--name", spec.Name}
	args = append(args, mcpgateway.CreateEnvArgs(gw)...)
	args = append(args, spec.Workspaces...)
	cmd := exec.CommandContext(ctx, "sbx", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fail(fmt.Errorf("sbx create %s %v: %w: %s", spec.Name, spec.Workspaces, err, strings.TrimSpace(string(out))))
	}
	for _, r := range append(append([]policy.Rule(nil), spec.Policies...), gwRules...) {
		if err := r.Validate(); err != nil {
			return fail(fmt.Errorf("sbx policy %s: %w", spec.Name, err))
		}
		pcmd := exec.CommandContext(ctx, "sbx", r.CLIArgs(spec.Name)...)
		if out, err := pcmd.CombinedOutput(); err != nil {
			return fail(fmt.Errorf("sbx policy %s %s %s %s: %w: %s",
				r.Action, r.Kind, spec.Name, r.Resource, err, strings.TrimSpace(string(out))))
		}
	}
	if _, err := sbx.EnsureExtraCA(ctx, sandboxRun, "sbx", spec.Name, ca); err != nil {
		return fail(err)
	}
	if err := spec.MCPGateway.Save(gw); err != nil {
		spec.MCPGateway.Discard(ctx, gw)
	}
	return nil
}

// sandboxRun runs DefaultSandboxCreator's extra-CA install (`sbx exec`); a
// package var so tests can assert its argv.
var sandboxRun sbx.RunFunc = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// loadSpecExtraCA loads and validates the extra CA bundle at path
// (sbx.LoadExtraCA); the zero ExtraCA, which installs nothing, when path is
// empty.
func loadSpecExtraCA(path string) (sbx.ExtraCA, error) {
	if strings.TrimSpace(path) == "" {
		return sbx.ExtraCA{}, nil
	}
	return sbx.LoadExtraCA(path)
}

// readSandboxWorkspaces returns the workspace list for the named sandbox,
// or nil if no sandbox by that name exists. `sbx ls --json` is the only
// stable read interface sbx exposes; it runs through sbx.Client (stdout only,
// WARN lines skipped, retried) under sbx.DefaultLockPath, since a
// SandboxCreator has no sessions root of its own. That is the same lock the
// acp-wrappers and `:session` use with the default sessions root.
func readSandboxWorkspaces(ctx context.Context, name string) ([]string, error) {
	q := sbx.Client{
		LockPath: sbx.DefaultLockPath(),
		Logf:     func(format string, args ...any) { log.Printf("sandbox %s: "+format, append([]any{name}, args...)...) },
	}
	list, err := q.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range list {
		if s.Name == name {
			return s.Workspaces, nil
		}
	}
	return nil, nil
}

// sameWorkspaceSet reports whether a and b contain the same workspace paths.
// Order is intentionally ignored — sbx doesn't expose an "order" semantics
// for mounts, and we want the comparison to be insensitive to how either
// side happened to enumerate them.
func sameWorkspaceSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, x := range a {
		seen[x] = true
	}
	for _, x := range b {
		if !seen[x] {
			return false
		}
	}
	return true
}

const (
	// DefaultUnblockGrace is how long an ACP wolf lingers after its project
	// leaves `blocked` (see Runner.PersistentUnblockGrace).
	DefaultUnblockGrace = 2 * time.Minute
	// DefaultPersistentIdleTimeout is how long a persistent ACP session may sit
	// with no traffic before its wrapper ends it (see Runner.PersistentIdleTimeout).
	// Long on purpose: a wolf waiting on a human who stepped away overnight is
	// working as designed, and its durable diagnosis lives in the blocked-session
	// record, so even a timed-out wolf loses little.
	DefaultPersistentIdleTimeout = 24 * time.Hour
)

// Runner launches agents for the daemon. Its fields are configuration, set
// once by cmd/orch before the daemon starts: the workspace manager, the two
// launchers (Launcher for terminal tabs, AcpLauncher for acp-wrapper
// processes), and the acp-wrapper settings. Nil seams fall back to defaults
// or disable that step; see each field.
type Runner struct {
	Workspaces workspace.Manager
	Launcher   agent.Launcher
	Audit      *audit.Logger
	Command    CommandBuilder // defaults to DefaultCommandBuilder when nil

	// Prompts is the template store each launch renders its instructions.md
	// from; nil means prompts.DefaultStore, the embedded defaults
	// (docs/proposals/agent-extensibility.md X.3).
	Prompts *prompts.Store
	// PromptDirs are the host prompt directories Prompts reads. A launch
	// whose sandbox would mount one of them, or a directory holding one, is
	// refused (docs/proposals/agent-extensibility.md X.8).
	PromptDirs []string

	// Sandbox, when non-nil, is called before each non-project agent launch
	// to ensure a sandbox exists; the launch command is then wrapped with
	// `sbx exec -it <name>` so claude runs inside it. Leave nil to skip
	// sandboxing entirely — tests that fake the launch command set this to
	// nil so they don't shell out to sbx.
	//
	// This is the legacy terminal-tab + `sbx exec` path. In production it has been
	// superseded for non-interactive agents by the ACP path (see AcpLauncher):
	// when AcpLauncher is set, planning/task/commit agents launch as
	// acp-wrapper-backed ACP sessions instead and never reach this seam. It is
	// retained for interactive-agent dev/tests that exercise the generic
	// launcher without ACP.
	Sandbox SandboxCreator

	// AcpLauncher, when non-nil, switches non-interactive agents
	// (planning/task/commit/archive) from the terminal-tab + `sbx exec claude -p` path
	// to a per-session acp-wrapper host process that backs an ACP claude session.
	// The wrapper creates the sandbox (from Image, plus Kit if set), execs the ACP
	// client, and serves <SessionsRoot>/<id>/agent.sock; the TUI watches the
	// stream over that socket. The wolf is routed here too, as a persistent
	// (conversational) session, unless WolfOnHost is set. Leave nil to fall back
	// to the legacy launcher for every kind (dev/tests).
	AcpLauncher agent.Launcher

	// WolfOnHost is the escape hatch for the ACP-backed wolf. By default, with an
	// AcpLauncher configured, the wolf runs as a persistent ACP session in its own
	// sandbox (so the daemon, the TUI and messaging channels can all tune in to
	// its conversation). Setting this keeps the pre-ACP behavior instead: the wolf
	// runs in a new terminal tab directly on the host, outside any sandbox, with
	// full host access (sbx, the failed agents' sandboxes, osascript, host
	// credentials) but no way for anything but a human at that tab to talk to it. Use it
	// when diagnosing a block needs the host — typically a sandbox/sbx/wsp
	// problem the sandboxed wolf cannot see. Ignored when AcpLauncher is nil (the
	// wolf is then always a host terminal tab).
	WolfOnHost bool

	// PersistentUnblockGrace is how long the project must stay out of
	// status:blocked before an ACP wolf's wrapper ends the conversation (passed
	// as `acp-wrapper --unblock-grace`). It exists so the wolf can finish its
	// closing message after it flips the project. Zero uses DefaultUnblockGrace;
	// negative disables the unblock end condition.
	PersistentUnblockGrace time.Duration

	// PersistentIdleTimeout ends a persistent ACP session after this long with no
	// ACP traffic (passed as `acp-wrapper --idle-timeout`) — the backstop for a
	// wolf nobody ever answered. Zero uses DefaultPersistentIdleTimeout; negative
	// disables it.
	PersistentIdleTimeout time.Duration

	// Kit, when set, is an sbx kit reference passed to `acp-wrapper --kit`
	// (a local kit dir or a published ref) and layered on at `sbx create`.
	// Optional: the prebuilt Image already carries the ACP entrypoint, so an
	// ACP launch needs Kit or Image, not both.
	Kit string

	// Image, when set, is the prebuilt container image every ACP sandbox is
	// created from, passed through as `acp-wrapper --template` (and on to
	// `sbx create -t`). It is the default (claude-acp) harness's image and
	// applies to every ACP kind alike — task, commit, planning, wolf,
	// workingman — unless a plan names another harness. The image bakes the
	// ACP bridge and its claude-acp-client entrypoint, so it is all an ACP
	// sandbox needs; see acpwrapper.Config.TemplateImage. Empty leaves every
	// sandbox on the stock claude template, which then needs Kit to install
	// the entrypoint.
	Image string

	// CodexImage is the image of the codex-acp harness (task.HarnessCodex):
	// acp-kit's Codex image, whose codex-acp-client entrypoint acp-wrapper
	// runs with `--agent codex`, and whose `codex` shim an interactive
	// `sbx run` starts. Empty means DefaultCodexImage. Kit is never layered
	// onto it (the kit installs claude-acp-client).
	CodexImage string

	// HarnessFile is the harnesses file (orch daemon --harnesses-file): the
	// Registry's entries beyond the claude-acp and codex-acp built-ins. Nil
	// means none, and the Registry is the two built-ins alone.
	HarnessFile *HarnessFile

	// DynamicToolchains turns on per-launch toolchain images for the built-in
	// harnesses (orch daemon --dynamic-toolchains): before creating a sandbox
	// the toolchain files of the task's repos are merged and resolved to an
	// image by Toolchains, which replaces the harness's Image (the value `sbx
	// create -t` gets). Off by default; any failure falls back to the static
	// image. Needs Toolchains.
	DynamicToolchains bool
	// Toolchains builds or finds the toolchain image. Nil disables the feature.
	Toolchains ToolchainBuilder
	// ProfileLister lists a sandbox's nix profile for the capture of what a
	// successful task installed (CaptureToolchain). Nil: `sbx exec`.
	ProfileLister ProfileLister
	// ToolchainTimeout bounds one launch-time resolution. Zero means
	// toolchain.DefaultBuildTimeout.
	ToolchainTimeout time.Duration

	// ExtraCACerts, when set, is the absolute path of a PEM bundle of extra
	// CAs (a TLS-inspecting VPN's root) that every sandbox must trust — see
	// docs/explanation/sandbox-custom-ca.md. orch validates it at startup (sbx.LoadExtraCA).
	// It is passed as `acp-wrapper --extra-ca-certs`, in SandboxSpec to the
	// terminal-tab creator, and read by the `:session` path. Empty (the
	// default) leaves every argv byte-identical to before.
	ExtraCACerts string

	// SigningOrgs is the comma-separated org globs (orch's --ssh-ocm-orgs)
	// whose repos sandboxes sign with the agent's atko identity; the rest
	// sign with its default identity (gitsign.Keys). Passed as `acp-wrapper
	// --signing-orgs`; empty leaves the wrapper's default,
	// hostgit.DefaultOCMOrgs.
	SigningOrgs string

	// SessionsRoot is where per-session directories live; passed to
	// `acp-wrapper --sessions-root` and used to write the initial session.json.
	// Defaults to ~/.workingman/sessions when empty.
	SessionsRoot string

	// AcpWrapperPath is the acp-wrapper binary the AcpLauncher runs. Defaults
	// to "acp-wrapper" resolved on PATH.
	AcpWrapperPath string

	// SbxPath, when set, is forwarded to `acp-wrapper --sbx` so the wrapper
	// uses a specific sbx binary. Empty lets the wrapper resolve sbx on PATH.
	SbxPath string

	// MCPGatewayURL is the base URL of the host's codemode gateway
	// (e.g. http://localhost:3333; cmd/orch's --mcp-gateway-url, defaulting to
	// $WORKINGMAN_MCP_GATEWAY_URL). When set, every sandbox workingman creates
	// gets its own sub-gateway (POST /gateways) over MCPServersFor(plan), is
	// given MCP_URL pointing at it (host loopback rewritten to
	// host.docker.internal), and is allowed to reach the gateway's port in its
	// network policy; the gateway is DELETEd when the sandbox is removed.
	// Empty disables all of that: no MCP_URL and no extra policy rules.
	MCPGatewayURL string

	// MCPGatewayServers is the default set of catalog server names requested
	// for a sandbox's gateway when its plan names none (Plan.StaticMCPs).
	// A sandbox whose server list ends up empty gets no gateway.
	MCPGatewayServers []string

	// MCPGatewayState is the directory recording each sandbox's gateway
	// (mcpgateway.Store), forwarded as `acp-wrapper --mcp-gateway-state`.
	// Empty means mcpgateway.StateDir(<sessions root>).
	MCPGatewayState string

	// MCPGatewayStatic turns off dynamic gateways (see MCPGatewayDynamic):
	// every sandbox then gets only the servers it asked for.
	MCPGatewayStatic bool

	// WorkingmanAgentMCPStatic turns off just the workingman agent's dynamic
	// gateway (orch --workingman-agent-mcp-dynamic=false): it then gets only
	// MCPGatewayServers, with no mcp-find / mcp-add. The zero value keeps it
	// dynamic, so the agent can add servers such as Slack mid-session.
	WorkingmanAgentMCPStatic bool

	// MCPGatewayReadyTimeout is how long a `:session` launch waits for a
	// configured MCP gateway that is not answering yet; zero means
	// mcpgateway.DefaultReadyTimeout.
	MCPGatewayReadyTimeout time.Duration

	// SessionMCPServers are the catalog servers a `:session` sandbox's gateway
	// starts with. Empty by default: the gateway is dynamic, so the agent finds
	// and attaches servers itself with mcp-find / mcp-add. (With
	// MCPGatewayStatic and no servers, a `:session` gets no gateway.)
	SessionMCPServers []string

	// sbxRun runs the sbx commands that set up a `:session` sandbox. Nil means
	// a real exec; tests set it to avoid shelling out to sbx.
	sbxRun sbx.RunFunc

	// Prewarm makes PrewarmImages pull Image into sbx's store in the
	// background at daemon start when it is not there yet, so the first
	// launch after a new image tag does not wait for the pull (see
	// PrewarmImage).
	Prewarm bool

	// BootstrapDir holds the handoff directories through which a sandboxed
	// interactive tab, opened before its sandbox is set up, learns the setup's
	// progress and outcome (see tabBootstrap). Empty means the OS temp dir.
	BootstrapDir string

	// LifecycleLog is the daemon.log the acp-wrapper appends its `sandbox
	// lifecycle:` lines to (`acp-wrapper --lifecycle-log`), so a task
	// sandbox's phases sit next to the daemon's under one correlation id
	// (internal/lifecycle). Empty leaves them in the wrapper's own stderr log.
	LifecycleLog string

	// lifecycleNow and lifecycleLogf are the clock and line writer of a
	// lifecycle trace the runner starts itself (nil: time.Now, log.Printf);
	// test seams.
	lifecycleNow  func() time.Time
	lifecycleLogf func(format string, args ...any)
}

// ConciergeSandbox is the sbx sandbox name — and ConciergeSession the ACP
// session id — of the sandbox-concierge agent. There is at most one,
// independent of any project path. See docs/research/concierge.md.
const (
	ConciergeSandbox = "sandbox-concierge"
	ConciergeSession = "sandbox-concierge"
)

// UsesACP reports whether a Start for kind would take the ACP path (i.e. the
// agent runs inside an acp-wrapper-managed sandbox). The daemon uses this to
// decide whether to surface a session's sandbox name to the TUI: only ACP
// sessions own a stable, user-visible sandbox; the legacy terminal-tab path's sandbox
// is an implementation detail.
//
// The interactive kinds are conversational, so they run under ACP too, as
// persistent sessions other processes can tune in to: the wolf (unless
// WolfOnHost selects the host terminal-tab escape hatch) and sleepy-head. Every
// other kind, the archive agent included, is autonomous and takes the ACP path
// whenever an AcpLauncher is configured.
func (r *Runner) UsesACP(kind agent.Kind) bool {
	if r.AcpLauncher == nil {
		return false
	}
	if kind == agent.WolfAgent {
		return !r.WolfOnHost
	}
	return true
}

// projectNameFromPath returns the work-stream name for a project.yaml path:
// the basename of the directory that holds it (which is also the sandbox
// prefix and the TUI display name). Empty when projectPath is empty.
func projectNameFromPath(projectPath string) string {
	if projectPath == "" {
		return ""
	}
	return filepath.Base(filepath.Dir(projectPath))
}

// Start prepares the working directory for p (workspace, .orch handoff,
// skills) and launches the agent, over ACP when UsesACP(p.Kind) and otherwise
// through Launcher. It is non-blocking: it returns the Session once the
// launcher accepts it. The caller owns Wait/Close on the returned Session.
func (r *Runner) Start(ctx context.Context, p Plan) (agent.Session, error) {
	sess, _, err := r.StartConfigured(ctx, p)
	return sess, err
}

// StartConfigured is Start that also reports the launched session's
// SessionConfig — the harness, model, mounts and MCP gateway it was actually
// set up with, and the prompt it was sent — so the daemon can surface them
// alongside the session. A session that runs on the host has only the prompt.
//
// The launch is timed as a lifecycle trace (internal/lifecycle): ctx's, or a
// new one. A failed launch, or one that runs no acp-wrapper, ends it here; an
// acp-wrapper resumes it and ends it once its agent is ready.
func (r *Runner) StartConfigured(ctx context.Context, p Plan) (agent.Session, SessionConfig, error) {
	ctx, tr := r.lifecycleTrace(ctx, p.Kind.String(), "")
	sess, cfg, err := r.startConfigured(ctx, p)
	if err != nil || !r.UsesACP(p.Kind) {
		tr.End(err)
	}
	return sess, cfg, err
}

func (r *Runner) startConfigured(ctx context.Context, p Plan) (agent.Session, SessionConfig, error) {
	var cfg SessionConfig
	tr := lifecycle.From(ctx)
	prof := p.Kind.Profile()
	if prof.RequiresACP && !r.UsesACP(p.Kind) {
		// The workingman, Step-Up and concierge agents only make sense as
		// persistent ACP sessions in sandboxes of their own: their read-only
		// mounts, request dirs and gateways only exist on the ACP path, so
		// refusing is the safe answer rather than silently launching one with
		// write access, or unable to do its job.
		return nil, cfg, fmt.Errorf("runner: the %s agent needs an ACP launcher (--acp-image)", p.Kind)
	}
	if prof.Session != "" && r.UsesACP(p.Kind) {
		// A daemon-owned singleton: one persistent session under a fixed name.
		// Sleepy-head is conversational like the wolf: the wrapper must outlive
		// the TUI watcher that drives the opening prompt, since the agent then
		// waits for the user's answer. Each one's .orch/ handoff lives in a
		// scratch dir of its own.
		if p.SessionName == "" {
			p.SessionName = prof.Session
		}
		if len(p.StaticMCPs) == 0 {
			p.StaticMCPs = slices.Clone(prof.MCP.Servers)
		}
		p.Persistent = prof.Persistent
		if prof.Workdir == agent.WorkdirScratch && p.WorkingDir != "" {
			if err := os.MkdirAll(p.WorkingDir, 0o755); err != nil {
				return nil, cfg, fmt.Errorf("runner: %s scratch dir: %w", p.Kind, err)
			}
		}
	}
	span := tr.Begin("workspace_resolve")
	workingDir, err := r.resolveWorkingDir(ctx, p)
	span.End(err)
	if err != nil {
		return nil, cfg, err
	}

	// Planning runs in the project's orch dir, but it needs to read source
	// from the project's repos to write meaningful task breakdowns. Provision
	// the same wsp worktree the task/commit agents will later use, so the
	// planner can inspect source via a second sandbox mount instead of
	// hitting GitHub from inside a credential-less sandbox. wsp Create is
	// idempotent, so the task agent's later call returns the same dir.
	span = tr.Begin("planning_worktree")
	planningWorktree, err := r.resolvePlanningWorktree(ctx, p)
	if err != nil {
		span.End(err)
		return nil, cfg, err
	}
	// A sandboxed (ACP) wolf gets the same worktree mount so it can read the
	// source behind a block it can no longer reach via the host. Best-effort:
	// the wolf exists to diagnose broken projects, and a broken wsp setup is one
	// of the things that breaks them — failing the wolf launch because its
	// optional source mount couldn't be provisioned would defeat the point.
	if wolfWorktree := r.resolveWolfWorktree(ctx, p); wolfWorktree != "" {
		planningWorktree = wolfWorktree
	}
	span.End(nil)
	span = tr.Begin("instructions_write")
	useACP := r.UsesACP(p.Kind)

	data := r.PromptData(p, workingDir, planningWorktree)
	rendered, err := r.prompts().Render(p.Kind, data)
	if err != nil {
		span.End(err)
		return nil, cfg, err
	}
	prompt := sessionPrompt(rendered)
	prompt.Data = &data

	ctxFile := setup.Context{
		Kind:                    p.Kind.String(),
		Workspace:               workingDir,
		Branch:                  p.Branch,
		ProjectPath:             p.ProjectPath,
		TasksDir:                p.TasksDir,
		TaskPath:                p.TaskPath,
		TaskName:                p.TaskName,
		FailedTasks:             p.FailedTasks,
		BlockedReason:           p.BlockedReason,
		InFlightTasks:           setupInFlight(p.InFlightTasks),
		UnintegratedTasks:       setupUnintegrated(p.UnintegratedTasks),
		BlockedSessionPath:      p.BlockedSessionPath,
		BlockedSessionSummary:   p.BlockedSessionSummary,
		BlockedSessionAttempted: p.BlockedSessionAttempted,
		Replan:                  p.Replan,
		IntakeFiles:             p.IntakeFiles,
		ProjectChanges:          p.ProjectChanges,
		Worktree:                planningWorktree,
		MaxParallelTasks:        p.MaxParallelTasks,
		Repos:                   setupRepos(p.Kind, p.Repos),
		Harnesses:               setupHarnesses(data.Harnesses),
		ProjectHarness:          data.ProjectHarness,
		Touches:                 p.Touches,
		Areas:                   p.Areas,
		TaskWorktree:            p.TaskWorktree,
		TaskBranch:              p.TaskBranch,
		TaskBase:                setupCommits(p.TaskBase),
		Attempt:                 p.Attempt,
		Resumed:                 p.Resumed,
		Verify:                  p.Verify,
		DocsOnly:                p.DocsOnly,
		Sandboxed:               useACP && p.Kind.Profile().Interactive,
		Roots:                   p.Observe.Roots,
		SnapshotFile:            p.Observe.SnapshotFile,
		AuditLog:                p.Observe.AuditLog,
		SessionsRoot:            p.Observe.SessionsRoot,
		StepUpDir:               p.Observe.StepUpDir,
		IssueRepos:              p.Observe.IssueRepos,
		ConciergeDir:            p.Observe.ConciergeDir,
		ConciergeRoots:          p.Observe.ConciergeRoots,
		Prompt:                  setupPrompt(rendered),
	}
	if err := setup.Apply(workingDir, ctxFile, rendered.Text, p.Skills); err != nil {
		span.End(err)
		return nil, cfg, err
	}
	span.End(nil)

	// Non-interactive agents back ACP claude sessions via acp-wrapper when the
	// Runner is configured for it (production). The .orch instructions/context
	// written above are read by the sandboxed ACP client from the mounted
	// workspace exactly as before; only the launch mechanism changes — an
	// acp-wrapper host process instead of a terminal tab running
	// `sbx exec claude -p`. Without an AcpLauncher every kind takes the legacy
	// terminal-tab path below; so does the wolf when WolfOnHost is set (see
	// UsesACP).
	if useACP {
		sess, cfg, err := r.startACP(ctx, p, workingDir, planningWorktree, prompt.Version)
		if err != nil {
			return nil, cfg, err
		}
		cfg.Prompt = prompt
		return sess, cfg, nil
	}

	build := r.Command
	if build == nil {
		build = DefaultCommandBuilder
	}
	command := build(p.Kind, workingDir)

	sandboxName := SandboxNameFor(p.Kind, p.ProjectPath, p.TaskName)
	if r.Sandbox != nil && sandboxName != "" {
		workspaces := sandboxWorkspaces(p, workingDir, planningWorktree)
		if err := r.checkPromptMounts(workspaces); err != nil {
			return nil, cfg, err
		}
		gw, err := r.mcpGateway(r.MCPServersFor(p), r.MCPGatewayDynamic(p.Kind))
		if err != nil {
			return nil, cfg, err
		}
		span := tr.Begin("sandbox_ensure")
		if err := r.Sandbox(ctx, SandboxSpec{
			Name:         sandboxName,
			Workspaces:   workspaces,
			Policies:     r.planPolicies(p),
			MCPGateway:   gw,
			ExtraCACerts: r.ExtraCACerts,
		}); err != nil {
			span.End(err)
			return nil, cfg, fmt.Errorf("runner: sandbox: %w", err)
		}
		span.End(nil)
		span = tr.Begin("gateway_ensure")
		mcpEnv := r.ensureMCPGateway(ctx, gw, sandboxName)
		span.End(nil)
		cfg = SessionConfig{
			// DefaultSandboxCreator builds every terminal-tab sandbox from the
			// stock claude template.
			Harness: Harness{}.Template(),
			Model:   displayModel(p.Model),
			Mounts:  append([]string(nil), workspaces...),
		}
		if gw.Enabled() {
			cfg.MCPs = append([]string(nil), gw.Servers...)
			cfg.MCPDynamic = gw.Dynamic
		}
		if r.Audit != nil {
			r.Audit.Log("sandbox_ensured",
				"name", sandboxName,
				"workspaces", strings.Join(workspaces, ","),
				"kind", p.Kind.String(),
				"mcp_servers", strings.Join(gw.Servers, ","),
				"policies", strconv.Itoa(len(r.planPolicies(p))),
			)
		}
		// -w pins claude's working directory to the project workspace. The
		// sandbox bind-mounts the host workspace at the same absolute path,
		// but `sbx exec` lands in /home/agent/workspace by default (empty),
		// so the agent's relative `Read .orch/instructions.md` prompt would
		// resolve to nothing without this — claude would start up, find no
		// instructions, and exit, sending the daemon into a relaunch loop.
		wrap := append([]string{"sbx", "exec", "-it", "-w", workingDir}, mcpEnv...)
		command = append(append(wrap, sandboxName), command...)
	}

	spec := agent.Spec{
		Kind:      p.Kind,
		Name:      sessionName(p),
		Title:     tabTitle(p),
		Workspace: workingDir,
		Command:   command,
	}

	sess, err := r.Launcher.Launch(ctx, spec)
	if err != nil {
		return nil, cfg, fmt.Errorf("runner: launch: %w", err)
	}
	r.auditTabFocus(spec.Name, sess)
	if r.Audit != nil {
		r.Audit.Log("session_started",
			"kind", p.Kind.String(),
			"name", spec.Name,
			"workspace", workingDir,
		)
	}
	cfg.Prompt = prompt
	return sess, cfg, nil
}

// PromptData is the template data a launch of p renders its instructions.md
// from, given the working dir and the planning or wolf worktree the launch
// resolved. The daemon uses it to rebuild an adopted session's data as a
// relaunch would (docs/proposals/agent-extensibility.md X.3).
func (r *Runner) PromptData(p Plan, workingDir, worktree string) prompts.Data {
	useACP := r.UsesACP(p.Kind)
	harnesses, projectHarness := r.planningHarnesses(p, useACP)
	return prompts.Data{
		Kind:                    p.Kind,
		Workspace:               workingDir,
		Branch:                  p.Branch,
		ProjectPath:             p.ProjectPath,
		ProjectName:             projectNameFromPath(p.ProjectPath),
		TasksDir:                p.TasksDir,
		TaskPath:                p.TaskPath,
		TaskName:                p.TaskName,
		FailedTasks:             p.FailedTasks,
		BlockedReason:           p.BlockedReason,
		GatedTasks:              p.GatedTasks,
		InFlightTasks:           p.InFlightTasks,
		UnintegratedTasks:       p.UnintegratedTasks,
		BlockedSessionPath:      p.BlockedSessionPath,
		BlockedSessionSummary:   p.BlockedSessionSummary,
		BlockedSessionAttempted: p.BlockedSessionAttempted,
		Replan:                  p.Replan,
		IntakeFiles:             p.IntakeFiles,
		ProjectChanges:          p.ProjectChanges,
		Worktree:                worktree,
		MaxParallelTasks:        p.MaxParallelTasks,
		Repos:                   promptRepos(p.Repos),
		Harnesses:               harnesses,
		TaskGates:               p.TaskGates,
		ProjectHarness:          projectHarness,
		HasTouches:              p.Touches != nil,
		Touches:                 derefTouches(p.Touches),
		Areas:                   p.Areas,
		DynamicToolchain:        r.dynamicToolchain(p) || r.commitToolchain(p),
		TaskWorktree:            p.TaskWorktree,
		TaskBranch:              p.TaskBranch,
		TaskBase:                promptCommits(p.TaskBase),
		Attempt:                 p.Attempt,
		Resumed:                 p.Resumed,
		FetchBase:               p.FetchBase,
		BaseBranch:              p.BaseBranch,
		UpstreamMoves:           p.UpstreamMoves,
		Integration:             promptIntegration(p.Integration),
		GateFindings:            PromptGates(p.GateFindings),
		GateResultPath:          p.GateResultPath,
		HookResultPath:          p.HookResultPath,
		HookPoint:               p.HookPoint,
		HookTask:                p.HookTask,
		Critique:                p.Critique,
		Extra:                   declaredExtra(p.Kind),
		Verify:                  p.Verify,
		DocsOnly:                p.DocsOnly,
		Sandboxed:               useACP && p.Kind.Profile().Interactive,
		Roots:                   p.Observe.Roots,
		SnapshotFile:            p.Observe.SnapshotFile,
		AuditLog:                p.Observe.AuditLog,
		SessionsRoot:            p.Observe.SessionsRoot,
		StepUpDir:               p.Observe.StepUpDir,
		IssueRepos:              p.Observe.IssueRepos,
		ConciergeDir:            p.Observe.ConciergeDir,
		ConciergeRoots:          p.Observe.ConciergeRoots,
		BehindProjects:          p.BehindProjects,
		ReplanInstruction:       p.ReplanInstruction,
	}
}

// prompts is the store launches render from: r.Prompts, else the package
// default.
func (r *Runner) prompts() *prompts.Store {
	if r.Prompts != nil {
		return r.Prompts
	}
	return prompts.DefaultStore()
}

// PromptVersion is the short template version a launch of kind would render
// under now — what the daemon records as a task's resolved_prompt before the
// launch itself renders. Empty when the store has no template for kind.
func (r *Runner) PromptVersion(kind agent.Kind) string {
	v, err := r.prompts().Version(kind)
	if err != nil {
		return ""
	}
	return prompts.ShortVersion(v)
}

// sessionPrompt is the SessionPrompt of one render.
func sessionPrompt(r prompts.Rendered) SessionPrompt {
	sp := SessionPrompt{
		Version:         r.ShortVersion(),
		TemplateVersion: r.TemplateVersion,
		RenderedSHA:     r.RenderedSHA,
	}
	for _, src := range r.Sources {
		sp.Sources = append(sp.Sources, src.Template+":"+src.Source)
	}
	return sp
}

// NewSessionPrompt is the SessionPrompt of one render, without its Data.
func NewSessionPrompt(r prompts.Rendered) SessionPrompt { return sessionPrompt(r) }

// setupPrompt is the prompt: block of .orch/context.yaml for one render.
func setupPrompt(r prompts.Rendered) *setup.Prompt {
	out := &setup.Prompt{Version: r.ShortVersion()}
	for _, src := range r.Sources {
		out.Sources = append(out.Sources, setup.PromptSource{Template: src.Template, Source: src.Source})
	}
	return out
}

// InteractiveSpec describes an ad-hoc interactive sandbox session opened on the
// user's request from the TUI — the `:orch`/`:workspace` shells and the
// `:session` claude session — in a terminal tab of its own. Unlike Start's agent launches these
// have no task/lifecycle and no daemon session tracking: the runner just ensures
// the sandbox exists, wraps Inner in `sbx exec -it`, and hands the tab to the
// launcher.
type InteractiveSpec struct {
	// SandboxName is the sbx sandbox to create/reuse, deterministic per work
	// stream so re-opening the tab lands in the same sandbox. Empty means
	// run the command directly on the host (no sandbox, no `sbx exec`) — that's
	// how `:orch`/`:workspace` open a plain host shell in a directory.
	SandboxName string
	// Workspaces are the host paths to bind-mount (first is primary). Required
	// when SandboxName is set; ignored for a host command (empty SandboxName).
	Workspaces []string
	// Cwd is the working directory inside the sandbox (`sbx exec -w`). Usually
	// the first workspace.
	Cwd string
	// Inner is the host command to run when SandboxName is empty, e.g.
	// ["bash"]. Ignored for a sandbox, which is attached with `sbx run` and so
	// runs the sandbox's own interactive agent.
	Inner []string
	// ClaudeSessionID, for a sandbox, is the stable claude conversation id the
	// tab opens (or resumes) — deterministic per work stream so re-opening the
	// tab continues the same conversation. Empty starts claude without one.
	// A codex harness ignores it (Codex picks its own ids; see
	// codexSessionArgs).
	ClaudeSessionID string
	// Name is the session name the tab is tracked by: re-opening a Name whose
	// tab is still open focuses that tab instead of opening a second one.
	Name string
	// Title is the tab title — the work stream's name. Empty means Name.
	Title string
	// Placement opens the session as a new tab or as a panel beside orch's
	// pane; empty is the terminal's default (a panel in Rex, a tab
	// elsewhere). It applies only to a tab that is not already open, and
	// only with a launcher that can place tabs (terminal.TabLauncher).
	Placement terminal.Placement
	// GitName/GitEmail are the host user's git identity. When both are set and
	// SandboxName is set, LaunchInteractive injects them as GIT_AUTHOR_*/
	// GIT_COMMITTER_* into `sbx exec` so commits made in the tab are
	// attributed to the user rather than the sandbox image's baked identity.
	// Ignored for a host command (empty SandboxName).
	GitName  string
	GitEmail string
	// Signing is how commits in the tab SSH-sign: the key each of the
	// session's repos signs with, chosen on the host by org (gitsign.Keys,
	// SigningRepos). When enabled (and SandboxName is set), LaunchInteractive
	// preflights the sandbox's forwarded SSH agent for those keys, drops the
	// ones it lacks, writes a mixed-org session's per-repo includes and
	// injects the git config that makes commits SSH-sign — mirroring the ACP
	// commit agent so a `:session` user's commits are signed too. Ignored for
	// a host command.
	Signing gitsign.Signing
	// SigningRepos are the repos Signing was chosen for (gitsign.Keys.For).
	// The runner does not read them; the daemon records them so a restart
	// of the tab chooses its keys the same way.
	SigningRepos []gitsign.Repo
	// ExitNotice, when set, is printed in the tab after the command ends, and
	// the tab waits for Enter so the terminal doesn't close over it. It is for
	// sandboxes that outlive their tab (the concierge's), telling the user
	// what is left behind. Plain information, not an error.
	ExitNotice string
	// Banner, when set, is printed in the tab before the command starts:
	// the warnings a human working in the session needs
	// (docs/explanation/parallel-task-worktrees.md X3). Empty runs the command as is.
	Banner string
	// Harness names the harness (kit and image) the sandbox is created from.
	// Empty is the default harness, i.e. today's `:session` kit and image;
	// task.HarnessCodex creates a codex sandbox (`sbx create codex`) whose
	// tab runs Codex. Unknown names fail the launch. Only applies when
	// SandboxName is set.
	Harness string
	// Model is the agent's model passed as `--model` on attach: a claude alias
	// or id, or for Codex a model id its provider serves. Empty or "default"
	// leaves the agent's own default.
	Model string
	// StaticMCPs are the catalog servers the sandbox's gateway is created
	// with. nil means Runner.SessionMCPServers (today's `:session`); a
	// non-nil empty slice means none.
	StaticMCPs []string
	// DynamicMCPs says whether the gateway offers mcp-find/mcp-add. nil means
	// on unless Runner.MCPGatewayStatic; MCPGatewayStatic always wins.
	DynamicMCPs *bool
	// NoRecreate makes an existing sandbox with different mounts a
	// *SandboxConflictError instead of removing and recreating it.
	NoRecreate bool
	// RoleInstructions are harness-neutral standing instructions for the
	// sandbox's agent, passed on every attach (a reopen or restart included)
	// through the harness's role hook: claude's `--append-system-prompt`,
	// Codex's `-c developer_instructions=…` (see sessionAgentArgs and
	// codexSessionArgs). Either way the text is one argv element. A harness
	// without a hook (Harness.RoleHook false) drops it. Empty keeps the
	// attach argv unchanged.
	RoleInstructions string
	// Schedulable marks a concierge sandbox launched schedulable
	// (docs/explanation/schedulable-sandboxes.md). The runner does not read
	// it; the daemon records it, as with SigningRepos.
	Schedulable bool
}

// LaunchInteractive opens an interactive session in a new terminal tab and
// returns its session name. It is the shared machinery behind the TUI's
// `:session`, `:orch` and `:workspace` commands. When the launcher reports the session's tab is
// already open (a *terminal.AlreadyOpenError: it focused that tab instead of
// opening a second), that error is returned alongside the name so the caller
// can warn the user.
//
// When spec.SandboxName is set (`:session`), it sets the sandbox up the way
// sbx-create.sh does (see ensureSessionSandbox: a dynamic per-sandbox MCP
// gateway, `sbx create` from the ACP image (and kit, if set) with MCP_URL and the
// claude env) and attaches the tab with `sbx run --name <sandbox>`, so the
// pty runs the sandbox's own interactive claude — not the ACP bridge. `sbx run`
// starts the sandbox if it was stopped. Nothing removes these sandboxes, so a
// `:session` sandbox persists and claude resumes the same conversation on the
// next open.
//
// The tab opens first, showing the setup's progress (see tabBootstrap), and
// the setup runs after it — so an already-open tab is focused without setting
// anything up — but LaunchInteractive still returns only once the setup is
// done: nil once the tab has been handed its `sbx run` command, the setup
// error (also shown in the tab, which then does not attach) otherwise. With
// NoRecreate a mount conflict is found before any tab opens.
//
// When spec.SandboxName is empty (`:orch`/`:workspace`), the
// command runs directly on the
// host — no sandbox, no `sbx exec` — in spec.Cwd. That's a plain host shell.
func (r *Runner) LaunchInteractive(ctx context.Context, spec InteractiveSpec) (_ string, err error) {
	if r.Launcher == nil {
		return "", fmt.Errorf("runner: no terminal launcher configured for interactive sessions")
	}
	if spec.SandboxName == "" && len(spec.Inner) == 0 {
		return "", fmt.Errorf("runner: interactive session needs a command to run")
	}
	if spec.SandboxName == "" {
		command := spec.Inner
		if spec.ExitNotice != "" {
			command = withCleanExit(spec.Banner, spec.ExitNotice, command)
		} else if spec.Banner != "" {
			command = withBanner(spec.Banner, command)
		}
		sess, err := r.openInteractiveTab(ctx, spec, command)
		if err != nil {
			if errors.As(err, new(*terminal.AlreadyOpenError)) {
				return spec.Name, err
			}
			return "", fmt.Errorf("runner: launch interactive session %q: %w", spec.Name, err)
		}
		r.audit("interactive_session_started", "name", spec.Name, "sandbox", "(host)", "cwd", spec.Cwd)
		return sess.Name(), nil
	}

	if len(spec.Workspaces) == 0 {
		return "", fmt.Errorf("runner: sandboxed interactive session needs at least one workspace")
	}
	ctx, tr := r.lifecycleTrace(ctx, "interactive", spec.SandboxName)
	defer func() { tr.End(err) }()
	h, err := r.InteractiveHarness(spec.Harness)
	if err != nil {
		return "", err
	}
	gw, err := r.sessionGatewayFor(spec)
	if err != nil {
		return "", err
	}
	// The conflict check's `sbx ls` is reused by the setup, which then does
	// not list again.
	var listed []sbx.Sandbox
	if spec.NoRecreate {
		if err := tr.Phase("conflict_check", func() (err error) {
			listed, err = r.checkSandboxConflict(ctx, spec.SandboxName, spec.Workspaces)
			return err
		}); err != nil {
			return "", err
		}
	}
	// A tab still showing an earlier attempt's setup error is not a live
	// session: close it rather than focus it.
	_ = tr.Phase("close_failed_tab", func() error { r.closeFailedTab(spec.Name); return nil })

	boot, err := r.newTabBootstrap()
	if err != nil {
		return "", err
	}
	opened := time.Now()
	span := tr.Begin("tab_open")
	sess, err := r.openInteractiveTab(ctx, spec, boot.command(spec.Banner, spec.ExitNotice))
	span.End(err)
	if err == nil {
		tr.Mark("tab_visible")
	}
	if err != nil {
		boot.discard()
		if errors.As(err, new(*terminal.AlreadyOpenError)) {
			return spec.Name, err
		}
		// Set the sandbox up anyway, so the user can attach by hand.
		if _, serr := r.setupInteractive(ctx, spec, h, gw, listed, func(string) {}); serr != nil {
			return "", serr
		}
		return "", fmt.Errorf("runner: launch interactive session %q: %w\nThe sandbox %q is set up; to attach by hand, run in a terminal: %s", spec.Name, err, spec.SandboxName, shellJoinArgs([]string{r.sbxBin(), "run", "--name", spec.SandboxName}))
	}
	argv, err := r.setupInteractive(ctx, spec, h, gw, listed, boot.step)
	if err == nil {
		boot.step("Attaching to " + spec.SandboxName + "…")
		span := tr.Begin("handoff")
		err = boot.ready(argv)
		span.End(err)
		if err == nil {
			tr.Mark("attach_handed")
			boot.watchPickup(tr)
		}
	}
	if err != nil {
		boot.fail(err)
		r.rememberFailedTab(spec.Name, sess)
		r.audit("interactive_setup_failed", "name", spec.Name, "sandbox", spec.SandboxName, "error", err.Error())
		return "", err
	}
	r.audit("interactive_session_started",
		"name", spec.Name,
		"sandbox", spec.SandboxName,
		"cwd", spec.Cwd,
		"setup", time.Since(opened).Round(time.Millisecond).String(),
	)
	return sess.Name(), nil
}

// openInteractiveTab opens command in the spec's tab. An already-open tab is
// focused and reported with a *terminal.AlreadyOpenError (audited).
func (r *Runner) openInteractiveTab(ctx context.Context, spec InteractiveSpec, command []string) (agent.Session, error) {
	launch := agent.Spec{
		Name:      spec.Name,
		Title:     spec.Title,
		Workspace: spec.Cwd,
		Command:   command,
	}
	var open func() (*terminal.TabSession, error)
	switch l := r.Launcher.(type) {
	case placedTabOpener:
		open = func() (*terminal.TabSession, error) { return l.OpenPlaced(ctx, launch, spec.Placement) }
	case tabOpener:
		open = func() (*terminal.TabSession, error) { return l.Open(ctx, launch) }
	default:
		return r.Launcher.Launch(ctx, launch)
	}
	// Open (rather than Launch) surfaces the already-open case.
	ts, err := open()
	var already *terminal.AlreadyOpenError
	if errors.As(err, &already) {
		r.audit("interactive_session_focused", "name", spec.Name, "title", already.Title)
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if ts == nil {
		return namedSession(spec.Name), nil
	}
	r.auditTabFocus(spec.Name, ts)
	return ts, nil
}

// auditTabFocus records that a newly opened tab could not take focus
// (terminal.TabSession.FocusErr). The tab is open; only the switch failed.
func (r *Runner) auditTabFocus(name string, sess agent.Session) {
	f, ok := sess.(interface{ FocusErr() error })
	if !ok || f.FocusErr() == nil {
		return
	}
	r.audit("tab_focus_failed", "name", name, "error", f.FocusErr().Error())
}

// namedSession is the agent.Session of a tab opener that returned none.
type namedSession string

func (s namedSession) Name() string                   { return string(s) }
func (s namedSession) Wait(ctx context.Context) error { return nil }
func (s namedSession) Close() error                   { return nil }

// setupInteractive sets a sandboxed interactive session's sandbox up
// (ensureSessionSandbox), does the in-sandbox work in one exec
// (prepareSandbox: extra CA, MCP_URL env file, signing preflight, transcript
// probe), reporting each step to step, and returns the tab's attach command:
// `sbx run --name <sandbox> -e …` wrapped in nothing. listed is the conflict
// check's `sbx ls`, nil when there was none.
func (r *Runner) setupInteractive(ctx context.Context, spec InteractiveSpec, h Harness, gw mcpgateway.Manager, listed []sbx.Sandbox, step func(string)) ([]string, error) {
	tr := lifecycle.From(ctx)
	span := tr.Begin("sandbox_ensure")
	sb, err := r.ensureSessionSandbox(ctx, spec.SandboxName, spec.Workspaces, gw, h, spec.NoRecreate, listed, step)
	span.End(err)
	if err != nil {
		var conflict *SandboxConflictError
		if errors.As(err, &conflict) {
			return nil, err
		}
		return nil, fmt.Errorf("runner: ensure interactive sandbox %q: %w", spec.SandboxName, err)
	}
	sbxBin := r.sbxBin()
	// Teach the tab to commit as the host user and, when the host signs,
	// to SSH-sign — the same env the ACP commit agent injects. Signing is
	// preflighted first: with commit.gpgsign forced on, a forwarded agent
	// that holds no key (private ssh-agent empty, sandboxd restarted without it)
	// would make every `git commit` in this interactive tab hard-fail, so
	// a failed preflight degrades to unsigned (signingKey cleared) exactly
	// like acpwrapper.Run does for the commit agent.
	signing := spec.Signing
	if signing.Enabled() {
		step("Checking commit signing…")
	}
	prep, err := r.prepareSandbox(ctx, spec.SandboxName, sb, signing, spec.ClaudeSessionID)
	if err != nil {
		return nil, fmt.Errorf("runner: ensure interactive sandbox %q: %w", spec.SandboxName, err)
	}
	// A reused sandbox built for the other agent (a codex request for a
	// claude sandbox of the same name, or the reverse) cannot run this
	// harness: the agent is baked in at `sbx create`. It conflicts like
	// different mounts do — recreated unless NoRecreate.
	if prep.agent != "" && prep.agent != h.sbxAgent() {
		if spec.NoRecreate {
			return nil, &SandboxConflictError{Name: spec.SandboxName, ExistingAgent: prep.agent, WantedAgent: h.sbxAgent()}
		}
		step("Removing sandbox " + spec.SandboxName + ": it runs " + prep.agent + ", not " + h.sbxAgent() + "…")
		if err := r.RemoveSandbox(ctx, spec.SandboxName); err != nil {
			return nil, fmt.Errorf("runner: recreate interactive sandbox %q for %s: %w", spec.SandboxName, h.sbxAgent(), err)
		}
		if sb, err = r.ensureSessionSandbox(ctx, spec.SandboxName, spec.Workspaces, gw, h, spec.NoRecreate, nil, step); err != nil {
			return nil, fmt.Errorf("runner: ensure interactive sandbox %q: %w", spec.SandboxName, err)
		}
		if prep, err = r.prepareSandbox(ctx, spec.SandboxName, sb, signing, spec.ClaudeSessionID); err != nil {
			return nil, fmt.Errorf("runner: ensure interactive sandbox %q: %w", spec.SandboxName, err)
		}
	}
	if signing.Enabled() && len(prep.signingMissing) > 0 {
		signing = signing.Without(prep.signingMissing)
		fps := make([]string, len(prep.signingMissing))
		for i, k := range prep.signingMissing {
			fps[i] = gitsign.Fingerprint(k)
		}
		step("Commit signing is off for repos whose key the forwarded SSH agent lacks: " + strings.Join(fps, ", "))
		r.audit("interactive_signing_disabled",
			"sandbox", spec.SandboxName,
			"reason", "forwarded SSH agent lacks the signing key",
			"keys", strings.Join(fps, ","),
		)
	}
	// A mixed-org session's per-repo keys live in include files inside the
	// sandbox (gitsign.Signing); write them before the tab starts.
	if err := gitsign.Install(ctx, gitsign.RunFunc(r.tracedSbxRun(ctx)), sbxBin, spec.SandboxName, signing); err != nil {
		signing = gitsign.Signing{}
		step("Commit signing is off: " + err.Error())
		r.audit("interactive_signing_disabled", "sandbox", spec.SandboxName, "reason", err.Error())
	}
	// `sbx run --name` re-attaches to (and starts) the persisted sandbox,
	// running its own agent on the tab's pty; -e applies to that session.
	runArgs := []string{"run", "--name", spec.SandboxName}
	runArgs = append(runArgs, sb.env...)
	runArgs = append(runArgs, gitsign.IdentityEnvArgs(spec.GitName, spec.GitEmail)...)
	runArgs = append(runArgs, signing.EnvArgs()...)
	if agentArgs := h.attachArgs(spec, prep.resume); len(agentArgs) > 0 {
		runArgs = append(append(runArgs, "--"), agentArgs...)
	}
	return append([]string{sbxBin}, runArgs...), nil
}

// startACP launches a non-interactive agent as an acp-wrapper-backed ACP
// session. It allocates a session id, writes the initial session.json (so the
// daemon and a restarting TUI can discover the session before the wrapper has
// brought the sandbox up), and starts the acp-wrapper host process. The wrapper
// itself creates the sandbox from the ACP image, execs the ACP client, and re-writes
// session.json with the live status once the socket is accepting connections.
//
// Unlike the terminal-tab path, this does NOT call r.Sandbox or wrap the command in
// `sbx exec` — the wrapper owns sandbox creation end-to-end.
func (r *Runner) startACP(ctx context.Context, p Plan, workingDir, planningWorktree, promptVersion string) (agent.Session, SessionConfig, error) {
	tr := lifecycle.From(ctx)
	sandboxName := ACPSandboxNameFor(p.Kind, p.ProjectPath, p.TaskName)
	tr.SetSandbox(sandboxName)
	if sandboxName == "" {
		return nil, SessionConfig{}, fmt.Errorf("runner: acp launch for kind %s needs a ProjectPath to derive a sandbox name", p.Kind)
	}
	h, err := r.resolveHarness(p.Harness)
	if err != nil {
		return nil, SessionConfig{}, err
	}
	h = r.withToolchain(ctx, h, p.Toolchain, planRepoDirs(p, workingDir, planningWorktree))

	sessionsRoot, err := r.sessionsRoot()
	if err != nil {
		return nil, SessionConfig{}, err
	}
	sessionID := acpSessionID(p)
	workspaces := sandboxWorkspaces(p, workingDir, planningWorktree)
	if p.Kind.Profile().Mounts.Has(agent.MountObserve) {
		workspaces = workingmanWorkspaces(workingDir, p.WritableMounts, p.ReadOnlyMounts)
	}
	if err := r.checkPromptMounts(workspaces); err != nil {
		return nil, SessionConfig{}, err
	}

	// Allocate the session id and write the initial session.json. acp-wrapper
	// will overwrite this record with StatusRunning once its socket is live;
	// writing it here means the session is discoverable in the brief window
	// before the wrapper's own write lands.
	store := session.Store{Root: sessionsRoot}
	now := time.Now()
	rec := session.Session{
		ID:            sessionID,
		SandboxName:   sandboxName,
		Status:        session.StatusStarting,
		CreatedAt:     now,
		UpdatedAt:     now,
		SocketPath:    store.SocketPath(sessionID),
		Workspaces:    workspaces,
		Kit:           h.Kit,
		Harness:       h.Name,
		Template:      h.Template(),
		ProjectPath:   p.ProjectPath,
		TaskPath:      p.TaskPath,
		Kind:          p.Kind.String(),
		Persistent:    p.Persistent,
		PromptVersion: promptVersion,
	}
	span := tr.Begin("session_record")
	err = store.Write(rec)
	span.End(err)
	if err != nil {
		return nil, SessionConfig{}, fmt.Errorf("runner: write initial session.json: %w", err)
	}

	mcpServers, mcpDynamic := r.MCPServersFor(p), r.MCPGatewayDynamic(p.Kind)
	command := r.acpWrapperCommand(h, sessionID, sandboxName, sessionsRoot, p.ProjectPath, p.Kind.String(), workspaces, mcpServers, mcpDynamic, r.planPolicies(p), p.TaskPath, p.Model, p.SaveSandbox, p.Persistent)
	command = append(command, r.signingArgs(signingRepos(p, workingDir, planningWorktree))...)
	command = append(command, r.lifecycleArgs(tr)...)
	spec := agent.Spec{
		Kind:      p.Kind,
		Name:      sessionID,
		Workspace: workingDir,
		Command:   command,
	}
	span = tr.Begin("wrapper_spawn")
	sess, err := r.AcpLauncher.Launch(ctx, spec)
	span.End(err)
	if err != nil {
		// The wrapper never started, so no one will clean up the record we just
		// wrote — remove it so a restarting TUI doesn't discover a dead session.
		_ = store.Remove(sessionID)
		return nil, SessionConfig{}, fmt.Errorf("runner: acp launch: %w", err)
	}
	if r.Audit != nil {
		r.Audit.Log("acp_session_started",
			"kind", p.Kind.String(),
			"session_id", sessionID,
			"sandbox", sandboxName,
			"workspaces", strings.Join(workspaces, ","),
		)
	}
	return sess, r.ACPSessionConfig(h, p.Kind, workspaces, mcpServers, mcpDynamic, p.Model), nil
}

// SessionConfig is how a launched agent session was set up, as the TUI's
// sessions pane shows it. A session that runs on the host (no sandbox) has no
// harness, mounts or MCP gateway: only its Prompt is set.
type SessionConfig struct {
	// Harness is the sbx template the session's sandbox was created from —
	// what acp-wrapper records as a task's resolved_harness (see
	// task.Task.DisplayHarness).
	Harness string
	// Model is the model the agent was asked to run under; task.ModelDefault
	// when the plan named none.
	Model string
	// Mounts are the host paths mounted into the sandbox, the first being the
	// agent's working directory; a read-only mount carries ReadOnlySuffix.
	Mounts []string
	// MCPs are the catalog servers the sandbox's MCP gateway was minted with,
	// and MCPDynamic whether that gateway also serves mcp-find/mcp-add. Both
	// are empty/false when the session has no gateway.
	MCPs       []string
	MCPDynamic bool
	// Prompt is the instructions the session was launched with. Unlike the
	// fields above it is set for a host session too.
	Prompt SessionPrompt
}

// SessionPrompt is the version and audit trail of a session's rendered
// instructions.md (docs/proposals/agent-extensibility.md X.4).
type SessionPrompt struct {
	// Version is the short template version (prompts.ShortVersion), the form
	// session.json, the task file, the snapshot and the API show.
	Version string
	// TemplateVersion is the full template version and RenderedSHA the
	// sha256 of the rendered text.
	TemplateVersion string
	RenderedSHA     string
	// Sources are the reachable templates, each "<template>:<source>".
	Sources []string
	// Data is the template data the session was rendered with, which a
	// mid-session reload re-renders with; nil when it is not known (an
	// adopted session whose launch cannot be rebuilt).
	Data *prompts.Data
}

// ACPSessionConfig is the SessionConfig of an ACP session launched (or, for a
// reconciling daemon, previously launched) under harness h with these
// workspaces and requested gateway servers — the same values startACP hands
// acp-wrapper, after the gateway rules of acpGateway.
func (r *Runner) ACPSessionConfig(h Harness, kind agent.Kind, workspaces, mcpServers []string, mcpDynamic bool, model string) SessionConfig {
	cfg := SessionConfig{
		Harness: h.Template(),
		Model:   displayModel(model),
		Mounts:  append([]string(nil), workspaces...),
	}
	if ok, servers, dynamic := r.acpGateway(kind.String(), mcpServers, mcpDynamic); ok {
		cfg.MCPs = append([]string(nil), servers...)
		cfg.MCPDynamic = dynamic
	}
	return cfg
}

// DefaultHarness is the harness an ACP session launches under when its plan
// names none. ok is false when the Runner has no Kit configured.
func (r *Runner) DefaultHarness() (Harness, bool) {
	h, err := r.resolveHarness("")
	return h, err == nil
}

// displayModel is the model to report for a plan's Model: task.ModelDefault
// when it names none.
func displayModel(m string) string {
	if m = strings.TrimSpace(m); m != "" {
		return m
	}
	return task.ModelDefault
}

// DefaultCodexImage is the codex-acp harness's image when Runner.CodexImage
// is unset (orch --codex-image).
const DefaultCodexImage = "docker.io/slimslenderslacks/codex-acp:0.1.0"

// Agent kinds of a Harness: the `acp-wrapper --agent` value, and the sbx
// agent its sandboxes are created as (`sbx create <agent>`).
const (
	AgentClaude = "claude"
	AgentCodex  = "codex"
)

// Harness is a resolved agent harness: the sbx template (and optional kit) an
// ACP session's sandbox is built from. Name is the harness's identity
// (task.HarnessDefault for the claude ACP image, task.HarnessCodex for the
// Codex one); Image and Kit are what reach `acp-wrapper --template` / `--kit`.
// Agent is the agent kind the sandbox runs (AgentClaude or AgentCodex); empty
// is AgentClaude. RoleHook says whether the harness's attach arguments can
// carry InteractiveSpec.RoleInstructions; without one the daemon has the
// concierge deliver the text (docs/explanation/schedulable-sandboxes.md §5.2).
//
// Description and Tools describe a harnesses-file entry for the concierge
// and planner (empty for the built-ins); Prewarm says whether its image is
// pulled ahead of the first launch.
type Harness struct {
	Name     string
	Agent    string
	Kit      string
	Image    string
	RoleHook bool

	Description string
	Tools       []string
	Prewarm     bool
}

// IsCodex reports whether the harness runs Codex rather than claude.
func (h Harness) IsCodex() bool { return h.Agent == AgentCodex }

// attachArgs are the agent arguments after `sbx run --name <sandbox> --`
// for spec: the codex or claude builder, given spec.RoleInstructions only
// when the harness has a role hook.
func (h Harness) attachArgs(spec InteractiveSpec, resume bool) []string {
	role := spec.RoleInstructions
	if !h.RoleHook {
		role = ""
	}
	if h.IsCodex() {
		return codexSessionArgs(resume, spec.Model, role)
	}
	return sessionAgentArgs(spec.ClaudeSessionID, resume, spec.Model, role)
}

// sbxAgent is the agent argument of `sbx create` for the harness's sandboxes.
func (h Harness) sbxAgent() string {
	if h.IsCodex() {
		return AgentCodex
	}
	return AgentClaude
}

// Template is the sbx template the harness creates sandboxes from: Image, or
// the stock template of its agent ("claude") when no prebuilt image is
// configured. It matches what acp-wrapper records as the task's
// resolved_harness.
func (h Harness) Template() string {
	if img := strings.TrimSpace(h.Image); img != "" {
		return img
	}
	return h.sbxAgent()
}

// resolveHarness maps a requested harness name (a task's `harness:`, empty for
// the default) to the template and kit to launch with, from the Registry: the
// claude ACP harness (the Runner's configured Image, plus Kit if set) by
// default, the Codex one (CodexImage, else DefaultCodexImage, never a kit),
// or an entry of the harnesses file. The launch paths follow Harness.Agent.
func (r *Runner) resolveHarness(name string) (Harness, error) {
	return r.Registry().Lookup(name)
}

// InteractiveHarness resolves a harness name as LaunchInteractive does: no
// harness is today's `:session` kit and image, even when unset.
func (r *Runner) InteractiveHarness(name string) (Harness, error) {
	if strings.TrimSpace(name) == "" {
		return Harness{Name: task.HarnessDefault, Agent: AgentClaude, Kit: r.Kit, Image: r.Image, RoleHook: true, Prewarm: true}, nil
	}
	return r.resolveHarness(name)
}

// Harness resolves a harness name (empty for the default) as a launch would.
func (r *Runner) Harness(name string) (Harness, error) { return r.resolveHarness(name) }

// CheckHarness reports whether name (empty for the default) is a harness the
// runner can launch, so callers can reject a bad request before any sandbox
// work.
func (r *Runner) CheckHarness(name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := r.resolveHarness(name)
	return err
}

// signingArgs are acp-wrapper's --signing-orgs / --signing-repo flags: the
// org rule and the repos (from project.yaml, never from repo config) whose
// orgs pick the session's signing keys.
func (r *Runner) signingArgs(repos []gitsign.Repo) []string {
	var args []string
	if o := strings.TrimSpace(r.SigningOrgs); o != "" {
		args = append(args, "--signing-orgs", o)
	}
	for _, repo := range repos {
		args = append(args, "--signing-repo", repo.String())
	}
	return args
}

// signingRepos are the repos a session of p commits in, for picking signing
// keys: the project's repos in its shared workspace, whose clones' git dirs
// are also the common dirs of every task worktree. Task, commit and archive
// agents commit; planning and the wolf see the same workspace. Every other
// kind has none and signs with the default identity.
func signingRepos(p Plan, workingDir, planningWorktree string) []gitsign.Repo {
	var shared string
	switch p.Kind.Profile().Signing {
	case agent.SigningTaskWorkspace:
		shared = workingDir
		if p.TaskWorktree != "" {
			// <shared>/.worktrees/<task> (worktree.DirName).
			parent := filepath.Dir(p.TaskWorktree)
			if filepath.Base(parent) != worktree.DirName {
				return nil
			}
			shared = filepath.Dir(parent)
		}
	case agent.SigningWorkspace:
		shared = workingDir
	case agent.SigningSourceWorktree:
		shared = planningWorktree
	}
	if shared == "" {
		return nil
	}
	return SigningRepos(shared, p.Repos)
}

// SigningRepos are repos, as cloned into the wsp workspace shared, for
// gitsign: org and name from the repo's identity (github.com/<org>/<name>,
// i.e. project.yaml), git dir <shared>/<dir>/.git. A repo with no github.com
// identity is left out.
func SigningRepos(shared string, repos []workspace.Repo) []gitsign.Repo {
	var out []gitsign.Repo
	for _, wr := range repos {
		org, ok := hostgit.GitHubOrg(wr.Identity)
		if !ok {
			continue
		}
		out = append(out, gitsign.Repo{
			Org:    org,
			Name:   path.Base(wr.Identity),
			GitDir: filepath.Join(shared, wr.DirName(), ".git"),
		})
	}
	return out
}

// acpWrapperCommand builds the argv that launches one acp-wrapper host process
// for an ACP session. The wrapper resolves --workspace paths to absolute itself,
// but they already are (workspace.Manager and the orch dir both yield abs paths).
func (r *Runner) acpWrapperCommand(h Harness, sessionID, sandboxName, sessionsRoot, projectPath, kind string, workspaces, mcpServers []string, mcpDynamic bool, policies []policy.Rule, taskPath, model string, saveSandbox, persistent bool) []string {
	bin := r.AcpWrapperPath
	if bin == "" {
		bin = "acp-wrapper"
	}
	args := []string{
		bin,
		"--session-id", sessionID,
		"--sandbox", sandboxName,
		"--sessions-root", sessionsRoot,
	}
	// The kit is optional: the prebuilt image already has the ACP entrypoint.
	if kit := strings.TrimSpace(h.Kit); kit != "" {
		args = append(args, "--kit", kit)
	}
	// The prebuilt image comes from the session's harness, not its kind: by
	// default every ACP session runs the claude-acp harness, so they share one
	// Kit and one sandbox shape (see Runner.Image). Omitted entirely when unset
	// so the argv — and the stock `sbx create` behaviour — are byte-identical to
	// before.
	if img := strings.TrimSpace(h.Image); img != "" {
		args = append(args, "--template", img)
	}
	// Only the codex harness names its agent; claude is acp-wrapper's default,
	// so a claude argv is unchanged.
	if h.IsCodex() {
		args = append(args, "--agent", AgentCodex)
	}
	// The per-laptop extra CA bundle (Runner.ExtraCACerts). Like --template,
	// omitted entirely when unset so the argv is byte-identical to before.
	if ca := strings.TrimSpace(r.ExtraCACerts); ca != "" {
		args = append(args, "--extra-ca-certs", ca)
	}
	prof := kindProfile(kind)
	if persistent {
		// Conversational session (the wolf): survive client disconnects — the TUI
		// and channels come and go — and end on the conditions below instead.
		args = append(args, "--persistent")
		// The unblock end condition is blocked-project specific, so only the wolf
		// gets it (and only with a project file to watch).
		if prof.EndOn.UnblockGrace && projectPath != "" {
			if g := durationOrDefault(r.PersistentUnblockGrace, DefaultUnblockGrace); g > 0 {
				args = append(args, "--unblock-grace", g.String())
			}
		}
		// The workingman and Step-Up agents are always-on by design — they sit
		// idle for as long as nobody asks them anything — so they never get an
		// idle end condition.
		if !prof.EndOn.AlwaysOn {
			if t := durationOrDefault(r.PersistentIdleTimeout, DefaultPersistentIdleTimeout); t > 0 {
				args = append(args, "--idle-timeout", t.String())
			}
		}
	} else {
		// Orch's planning/task/commit are single-turn: when the TUI's watcher
		// drives its one prompt and disconnects, the wrapper should exit so
		// the daemon's session_ended callback fires and the next stage
		// dispatches. Without this the wrapper would survive the disconnect
		// (designed for long-lived interactive sessions) and the project
		// would stall in `working`.
		args = append(args, "--exit-when-empty")
	}
	if r.SbxPath != "" {
		args = append(args, "--sbx", r.SbxPath)
	}
	// --project-path and --kind carry no launch behavior of their own; the
	// wrapper only forwards them into session.json (see sessionRecord) so a
	// restarting daemon can reconcile session tracking against this session.
	if projectPath != "" {
		args = append(args, "--project-path", projectPath)
	}
	if kind != "" {
		args = append(args, "--kind", kind)
	}
	// The wrapper tears the sandbox down when its agent exits so per-task
	// sandboxes don't pile up. --task-path lets it re-read the task's final
	// status and keep the sandbox on a failed/blocked/crashed run (for the wolf
	// to inspect); --save-sandbox is the task's explicit "keep it" override.
	// Empty taskPath (planning) simply means no status-based retention.
	if taskPath != "" {
		args = append(args, "--task-path", taskPath)
	}
	if saveSandbox {
		args = append(args, "--save-sandbox")
	}
	if m := strings.TrimSpace(model); m != "" && m != task.ModelDefault {
		args = append(args, "--model", m)
	}
	// The per-sandbox MCP gateway: the wrapper mints it after `sbx create`,
	// sets MCP_URL, allows its port and DELETEs it with the sandbox. Task
	// static_mcps are NOT sent as `--static-mcp` any more; they name the
	// gateway's servers (see MCPServersFor).
	// The workingman and Step-Up agents' sandboxes are persistent and reused
	// across daemon restarts, so they are the most likely to carry a stale
	// kit; they must never silently run with the stock mcp-gateway server
	// instead of okta-gateway (for Step-Up, its only way to post-office). Its gateway is dynamic by default (MCPGatewayDynamic), so
	// it can mcp-find / mcp-add servers beyond the default set; with no
	// default servers it still gets a dynamic gateway rather than none,
	// unless --mcp-gateway-static forbids that.
	withGateway, mcpServers, mcpDynamic := r.acpGateway(kind, mcpServers, mcpDynamic)
	if withGateway && prof.MCP.RequireOktaGateway {
		args = append(args, "--require-okta-gateway")
	}
	if withGateway {
		args = append(args, "--mcp-gateway-url", strings.TrimSpace(r.MCPGatewayURL))
		for _, m := range mcpServers {
			args = append(args, "--mcp-server", m)
		}
		if st := strings.TrimSpace(r.MCPGatewayState); st != "" {
			args = append(args, "--mcp-gateway-state", st)
		}
		if mcpDynamic {
			args = append(args, "--mcp-dynamic")
		}
	}
	for _, p := range policies {
		args = append(args, "--policy", p.Encode())
	}
	for _, w := range workspaces {
		args = append(args, "--workspace", w)
	}
	return args
}

// acpGateway resolves whether an ACP session of kind gets a per-sandbox MCP
// gateway and, if so, with which servers and whether it is dynamic: a gateway
// needs MCPGatewayURL and at least one server, except that the workingman agent
// and the concierge fall back to a dynamic gateway with none unless MCPGatewayStatic forbids it.
func (r *Runner) acpGateway(kind string, mcpServers []string, mcpDynamic bool) (bool, []string, bool) {
	if strings.TrimSpace(r.MCPGatewayURL) == "" {
		return false, nil, false
	}
	if len(mcpServers) == 0 {
		if !kindProfile(kind).MCP.DynamicFallback || r.MCPGatewayStatic {
			return false, nil, false
		}
		mcpDynamic = true
	}
	return true, mcpServers, mcpDynamic
}

// MCPServersFor is the catalog server names requested for p's per-sandbox
// MCP gateway: the plan's StaticMCPs (a task's static_mcps) when it names
// any, otherwise the configured default set, MCPGatewayServers.
// MCPGatewayDynamic reports whether kind's sandbox gateway is dynamic: it
// also serves mcp-find and mcp-add over the whole catalog, so the agent can
// find and attach servers beyond MCPServersFor. On by default for the wolf,
// task, workingman and concierge agents; MCPGatewayStatic turns it off for all of them,
// WorkingmanAgentMCPStatic for the workingman agent only. Never for the
// Step-Up agent, whose only server is post-office.
func (r *Runner) MCPGatewayDynamic(kind agent.Kind) bool {
	if r.MCPGatewayStatic {
		return false
	}
	if kind == agent.WorkingmanAgent && r.WorkingmanAgentMCPStatic {
		return false
	}
	// The concierge needs mcp-find to browse the live catalog for the user.
	return kind.Profile().MCP.Dynamic
}

// The ephemeral agent kinds in EscalationKinds additionally always get
// PostOfficeMCP (appended unless already listed) when an MCP gateway is
// configured, so they can escalate trouble to the human: static_mcps replaces
// the default set, and post-office cannot be attached later with mcp-add. The
// workingman agent gets it too: it is a post-office recipient (receives with
// next_message, answers with reply) and its gateway stays dynamic on top.
func (r *Runner) MCPServersFor(p Plan) []string {
	if names, ok := declaredMCPServers(p); ok {
		return names
	}
	names := nonBlank(p.StaticMCPs)
	if len(names) == 0 {
		names = nonBlank(r.MCPGatewayServers)
	}
	if strings.TrimSpace(r.MCPGatewayURL) != "" && p.Kind.Profile().MCP.PostOffice && !slices.Contains(names, PostOfficeMCP) {
		names = append(slices.Clone(names), PostOfficeMCP)
	}
	return names
}

// PostOfficeMCP is the catalog name of the post-office messaging server.
const PostOfficeMCP = "post-office"

// EscalationKinds are the ephemeral agent kinds whose prompts tell them to
// message the human through post-office, and so whose gateway must include it.
// The concierge is interactive but keeps its dynamic gateway (mcp-find) on top.
// They are the kinds whose profile MCP.Escalates is set, in iota order.
var EscalationKinds = escalationKinds()

func escalationKinds() []agent.Kind {
	var out []agent.Kind
	for _, k := range agent.Kinds() {
		if k.Profile().MCP.Escalates {
			out = append(out, k)
		}
	}
	return out
}

// kindProfile is the profile of the kind named kind; the zero profile for a
// name that is not a kind.
func kindProfile(kind string) agent.Profile {
	k, ok := agent.ParseKind(kind)
	if !ok {
		return agent.Profile{}
	}
	return k.Profile()
}

func nonBlank(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// mcpGateway is the gateway manager for a sandbox launched by the runner
// itself (the terminal-tab and `:session` paths; ACP sessions get theirs in
// the acp-wrapper). Its store is the same one the wrapper defaults to, so
// either process can release a gateway the other recorded.
func (r *Runner) mcpGateway(servers []string, dynamic bool) (mcpgateway.Manager, error) {
	dir := strings.TrimSpace(r.MCPGatewayState)
	if dir == "" {
		root, err := r.sessionsRoot()
		if err != nil {
			return mcpgateway.Manager{}, err
		}
		dir = mcpgateway.StateDir(root)
	}
	return mcpgateway.Manager{
		Client:  mcpgateway.Client{BaseURL: strings.TrimSpace(r.MCPGatewayURL)},
		Store:   mcpgateway.Store{Dir: dir},
		Servers: servers,
		Dynamic: dynamic,
	}, nil
}

// ensureMCPGateway reuses or mints the sandbox's gateway and returns the
// `sbx exec` flags that hand it to the sandbox (`-e MCP_URL=<url>`). A
// failure is audited and yields no flags: the agent runs without the gateway
// rather than not at all.
func (r *Runner) ensureMCPGateway(ctx context.Context, gw mcpgateway.Manager, sandbox string) []string {
	if !gw.Enabled() {
		return nil
	}
	rec, err := gw.Ensure(ctx, sandbox)
	if err != nil {
		if r.Audit != nil {
			r.Audit.Log("mcp_gateway_failed", "sandbox", sandbox, "error", err.Error())
		}
		return nil
	}
	return []string{"-e", mcpgateway.EnvVar + "=" + rec.SandboxURL}
}

// sessionsRoot resolves the absolute sessions root: the configured value when
// set, otherwise the session package default (~/.workingman/sessions).
func (r *Runner) sessionsRoot() (string, error) {
	if strings.TrimSpace(r.SessionsRoot) != "" {
		abs, err := filepath.Abs(r.SessionsRoot)
		if err != nil {
			return "", fmt.Errorf("runner: sessions root %q: %w", r.SessionsRoot, err)
		}
		return abs, nil
	}
	return session.DefaultRoot()
}

// ResolveSessionsRoot is the exported form of sessionsRoot, used by the
// daemon to open the same session.Store the ACP launch path writes to when
// reconciling in-memory session tracking with on-disk state at startup.
func (r *Runner) ResolveSessionsRoot() (string, error) {
	return r.sessionsRoot()
}

// SessionLogPath returns the absolute path to the ACP stream log for the session
// named name: <sessions-root>/<name>/stream.log (acpwrapper.LogName). The
// daemon's stranded-session reaper stats this file's mtime to measure how long a
// session has gone without ACP stream activity.
func (r *Runner) SessionLogPath(name string) (string, error) {
	root, err := r.sessionsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name, "stream.log"), nil
}

// StartFailure returns why the ACP session p launched failed before its agent
// ever ran — the error acp-wrapper recorded in session.json alongside
// StatusFailed (sandbox create failed, TLS preflight failed, ...). Empty when
// the session isn't ACP-backed, has no record, or didn't fail that way.
func (r *Runner) StartFailure(p Plan) string {
	if !r.UsesACP(p.Kind) {
		return ""
	}
	root, err := r.ResolveSessionsRoot()
	if err != nil {
		return ""
	}
	store, err := session.NewStore(root)
	if err != nil {
		return ""
	}
	rec, err := store.Read(acpSessionID(p))
	if err != nil || rec.Status != session.StatusFailed {
		return ""
	}
	return rec.Error
}

// acpSessionID derives the ACP session id from the Plan. It reuses the
// session-name logic (kind-tail) so the id is stable across daemon restarts —
// the same task relaunch maps to the same session dir and sandbox, making the
// launch idempotent — then sanitizes path separators (a branch tail like
// "feat/x" would otherwise be an illegal multi-segment session id).
func acpSessionID(p Plan) string {
	id := sessionName(p)
	id = strings.ReplaceAll(id, "/", "-")
	id = strings.ReplaceAll(id, `\`, "-")
	return id
}

func (r *Runner) resolveWorkingDir(ctx context.Context, p Plan) (string, error) {
	if p.WorkingDir != "" {
		return p.WorkingDir, nil
	}
	if p.Kind.Profile().Workdir == agent.WorkdirTaskWorktree && p.TaskWorktree != "" {
		// The daemon provisioned the shared workspace and cut this worktree
		// from it before the launch (W4); the agent works only in the worktree.
		return p.TaskWorktree, nil
	}
	if r.Workspaces == nil {
		return "", fmt.Errorf("runner: kind %s needs either WorkingDir or a workspace manager", p.Kind)
	}
	if p.Branch == "" {
		return "", fmt.Errorf("runner: kind %s requires Branch (or WorkingDir)", p.Kind)
	}
	return r.Workspaces.Create(ctx, p.Branch, p.Repos)
}

// resolvePlanningWorktree provisions the wsp worktree that backs a planning
// agent's (or a project hook's) second sandbox mount. It returns "" for any
// other kind or any planning launch missing the workspace manager / Branch / Repos
// (legitimate in dev/tests with no wsp wired up). A planning launch that DOES
// have the wiring but fails to provision is surfaced as an error so the
// daemon's transitionProjectBlocked path can mark the project blocked rather
// than silently launching without the mount.
func (r *Runner) resolvePlanningWorktree(ctx context.Context, p Plan) (string, error) {
	// A project hook reads the source like planning does, through the same
	// worktree, mounted read-only (agent.MountReadOnlySource).
	if p.Kind != agent.PlanningAgent && p.Kind.Profile().Shape != agent.ShapeProjectHook {
		return "", nil
	}
	if r.Workspaces == nil || p.Branch == "" || len(p.Repos) == 0 {
		return "", nil
	}
	dir, err := r.Workspaces.Create(ctx, p.Branch, p.Repos)
	if err != nil {
		return "", fmt.Errorf("runner: provision planning worktree: %w", err)
	}
	return dir, nil
}

// sessionName builds the session name in the form "<kind>-<tail>". The
// tail picks the most specific identifier the Plan carries: a task name
// when the agent is working a specific task (task / commit agents), the
// branch otherwise (project / planning / wolf), and as a last resort a
// hash of WorkingDir so we still produce something unique.
//
// Preferring TaskName for task-bound kinds is the whole point of this
// function — without it, every task on the same branch would land in a
// session called "task-<branch>" and a glance at the sessions pane wouldn't
// tell you which task is actually running.
func sessionName(p Plan) string {
	if p.SessionName != "" {
		return p.SessionName
	}
	tail := p.TaskName
	if tail == "" {
		tail = p.Branch
	}
	if tail == "" {
		tail = shortID(p.WorkingDir)
	}
	return fmt.Sprintf("%s-%s", p.Kind, tail)
}

// tabTitle is the terminal tab title for a Plan's session: the work stream's
// (project's) name, falling back to the session name for a plan with no
// project.
func tabTitle(p Plan) string {
	if name := projectNameFromPath(p.ProjectPath); name != "" {
		return name
	}
	return sessionName(p)
}

// tabOpener is implemented by terminal.TabLauncher: Open reports, via a
// *terminal.AlreadyOpenError, that it focused an already-open tab instead of
// opening a new one.
type tabOpener interface {
	Open(ctx context.Context, spec agent.Spec) (*terminal.TabSession, error)
}

// placedTabOpener is implemented by terminal.TabLauncher: OpenPlaced is Open
// with an InteractiveSpec.Placement.
type placedTabOpener interface {
	OpenPlaced(ctx context.Context, spec agent.Spec, placement terminal.Placement) (*terminal.TabSession, error)
}

// tabLiveness is implemented by terminal.TabLauncher: IsOpen reports whether a
// session's terminal tab is still open.
type tabLiveness interface {
	IsOpen(name string) bool
}

// InteractiveTabOpen reports whether the terminal tab an interactive session
// was opened under (InteractiveSpec.Name) is still open. known is false when
// the runner's launcher cannot tell, in which case open says nothing.
func (r *Runner) InteractiveTabOpen(name string) (open, known bool) {
	if r == nil {
		return false, false
	}
	l, ok := r.Launcher.(tabLiveness)
	if !ok {
		return false, false
	}
	return l.IsOpen(name), true
}

// SandboxNameFor derives the sbx sandbox name for a given launch from the
// kind's profile Sandbox pattern:
//
//   - Project agent → "<work-stream>-project" where work-stream is the
//     basename of the project's control dir. The project agent is autonomous
//     (runs under ACP like planning) and reads the seed / writes project.yaml
//     in the control dir. It gets its OWN sandbox — distinct from planning's —
//     so the two agents, which run back-to-back on the same control dir, don't
//     collide on one sandbox with different mounts.
//   - Wolf agent → "" (the host terminal-tab path: runs outside any sandbox so it can
//     advise on the project from the host, including for sandbox-related
//     blocks). The ACP-backed wolf does get a sandbox — see ACPSandboxNameFor.
//   - Planning → basename of the project's control dir (the dir holding
//     project.yaml). Workspace = control dir.
//   - Task → "<work-stream>-<task-name>" where work-stream is the basename of
//     the project's control dir. Each task gets its OWN sandbox so its MCP
//     gateway (static_mcps) and policies can differ from siblings.
//   - Commit → "<work-stream>-<task-name>-commit", a sandbox of its own per
//     task (docs/explanation/parallel-task-worktrees.md W5, R7). It used to reuse the task's
//     sandbox, but a task agent now mounts only its worktree while the commit
//     agent mounts the shared workspace, and a changed mount set would make
//     acp-wrapper recreate the sandbox on every hand-off.
//   - Archive → "<work-stream>-archive". It runs against the project's wsp
//     workspace (not a per-task sandbox: it is a whole-project wrap-up), so it
//     gets a name of its own rather than reusing any task's. Like the other
//     autonomous kinds it takes the ACP path in production, where this is the
//     sandbox acp-wrapper creates for it.
//
// The derived name is passed through sbx.SanitizeName before it is returned,
// which (a) rewrites "_" to "-" (sbx rejects underscores) and (b) shortens
// anything over sbx.MaxNameLen to a deterministic "<prefix>-<hash>" form. Both
// match the normalization acp-wrapper does before calling sbx, so the returned
// name is the one the sandbox actually registers under.
//
// (b) is what makes an over-long task name a cosmetic problem instead of a
// fatal one. The work stream contributes len(base)+1 characters that the task
// name's own validation cannot see, so a task name that is individually legal
// (<= task.MaxNameLen) can still push "<work-stream>-<task-name>" past 63 and
// make `sbx create` fail every single relaunch — the task never runs. Shortening
// here means the composite can never exceed the limit no matter what a planning
// or review agent wrote, and no matter what suffix a future agent kind adds.
//
// Returns "" when there's no ProjectPath to derive a name from, or when a
// Task/Commit launch is missing TaskName (the daemon always supplies it).
//
// Exported so the daemon can surface the name to the TUI's sessions pane
// without duplicating the derivation logic.
func SandboxNameFor(kind agent.Kind, projectPath, taskName string) string {
	if projectPath == "" {
		return ""
	}
	prof := kind.Profile()
	if prof.SandboxACPOnly {
		return ""
	}
	return expandSandboxName(prof.Sandbox, projectPath, taskName)
}

// expandSandboxName fills a profile's sandbox name pattern in: "{stream}"
// with the work stream of projectPath and "{task}" with taskName. A pattern
// with neither is returned as is. "" when the pattern is empty or needs a
// value that is missing.
func expandSandboxName(pattern, projectPath, taskName string) string {
	stream, task := strings.Contains(pattern, "{stream}"), strings.Contains(pattern, "{task}")
	if !stream && !task {
		return pattern
	}
	if (stream && projectPath == "") || (task && taskName == "") {
		return ""
	}
	name := strings.ReplaceAll(pattern, "{stream}", filepath.Base(filepath.Dir(projectPath)))
	name = strings.ReplaceAll(name, "{task}", taskName)
	return sbx.SanitizeName(name)
}

// durationOrDefault resolves a Runner duration knob: zero means "use def",
// negative means "disabled" (returned as 0 for the caller to skip), anything
// positive is used as given.
func durationOrDefault(v, def time.Duration) time.Duration {
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	}
	return v
}

// ACPSandboxNameFor is SandboxNameFor for sessions that run under ACP. It
// differs in four kinds: the workingman, sleepy-head and Step-Up agents get the fixed,
// project-independent names WorkingmanAgentSandbox, SleepyHeadSandbox and StepUpSandbox, and the ACP wolf gets "<work-stream>-wolf", a sandbox
// of its own (distinct from planning's, which may be live alongside it — the wolf
// runs in tandem with the project's other agents). SandboxNameFor itself keeps
// returning "" for the wolf because that is the host terminal-tab path's contract: no
// sandbox. Use this one wherever the session is known to be ACP-backed (see
// Runner.UsesACP).
func ACPSandboxNameFor(kind agent.Kind, projectPath, taskName string) string {
	return expandSandboxName(kind.Profile().Sandbox, projectPath, taskName)
}

// resolveWolfWorktree provisions (idempotently) the wsp worktree an ACP wolf
// mounts as its second workspace, mirroring resolvePlanningWorktree but
// best-effort: any problem returns "" and is audited rather than failing the
// launch. Returns "" for any other kind, for a host wolf (it can see the
// worktree anyway), or when there is no workspace manager / Branch / Repos.
func (r *Runner) resolveWolfWorktree(ctx context.Context, p Plan) string {
	if p.Kind != agent.WolfAgent || !r.UsesACP(p.Kind) {
		return ""
	}
	if r.Workspaces == nil || p.Branch == "" || len(p.Repos) == 0 {
		return ""
	}
	dir, err := r.Workspaces.Create(ctx, p.Branch, p.Repos)
	if err != nil {
		if r.Audit != nil {
			r.Audit.Log("wolf_worktree_unavailable", "branch", p.Branch, "err", err.Error())
		}
		return ""
	}
	return dir
}

// sandboxWorkspaces returns the host paths to mount into the sandbox. The
// first element is the primary workspace claude `cd`s into; the rest are
// extra mounts, as the kind's profile Mounts list them.
//
// Task/commit agents need TWO mounts: the worktree (where the code lives
// and where the agent does `git` work) and the project's orch dir (which
// holds `project.yaml` and `tasks/*.yaml`). Without the second mount, the
// task agent's status writeback to `tasks/<name>.yaml` fails because the
// directory simply doesn't exist inside the sandbox.
//
// A task agent with a task worktree (Plan.TaskWorktree) mounts
// [task worktree, Plan.WorktreeMounts..., orch dir]: its worktree first (cwd),
// then each repo's git common dir, without which the worktree's `.git`
// pointer dangles and its commits have nowhere to go, and the staged
// .gomodcache (docs/explanation/parallel-task-worktrees.md W5). It never mounts the shared
// working trees. The commit agent keeps [shared workspace, orch dir]: the
// task worktrees sit under the shared workspace at .worktrees/<task>/.
//
// The archive agent needs the same two mounts and for the same reason: it does
// its git work in the wsp workspace but writes `archive: true` back to
// `project.yaml` in the orch dir. Its Plan.WritableMounts (the backup root)
// follow them read-write.
//
// Planning's primary mount is the project's orch dir (where .orch/ lives).
// When planningWorktree is non-empty, it is mounted as a second workspace so
// the planner can read source code from the wsp-provisioned worktree without
// trying to clone from GitHub (the sandbox has no auth and prior runs got
// stuck thrashing on auth failures). Empty falls back to one mount.
func sandboxWorkspaces(p Plan, workingDir, planningWorktree string) []string {
	mounts := p.Kind.Profile().Mounts
	out := []string{workingDir}
	if mounts.Has(agent.MountWorktreeDeps) && p.TaskWorktree != "" {
		for _, m := range p.WorktreeMounts {
			if m != "" && m != workingDir {
				out = append(out, m)
			}
		}
	}
	if mounts.Has(agent.MountReadOnlyWorkdir) {
		out = readOnlyWorkdir(out, len(out))
	}
	if mounts.Has(agent.MountOrchDir) {
		orchDir := filepath.Dir(p.ProjectPath)
		if orchDir != "" && orchDir != workingDir {
			out = append(out, orchDir)
		}
	}
	if mounts.Has(agent.MountWritable) {
		// The archive agent also writes the backup root (<root>.backup/).
		for _, m := range p.WritableMounts {
			if m != "" && !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	if mounts.Has(agent.MountSourceWorktree) {
		// The wolf, like planning, runs in the control dir and optionally
		// mounts the project's source worktree as a second workspace (see
		// resolveWolfWorktree). The control dir already holds project.yaml,
		// tasks/ and the blocked-session record, so it needs no extra orch
		// mount.
		if planningWorktree != "" && planningWorktree != workingDir {
			if mounts.Has(agent.MountReadOnlySource) {
				planningWorktree = readOnlySource(planningWorktree)
			}
			out = append(out, planningWorktree)
		}
	}
	if mounts.Has(agent.MountReadOnly) {
		out = appendReadOnlyMounts(out, p.ReadOnlyMounts)
	}
	return out
}

// promptCommits converts task commits into the prompts package's shape.
func promptCommits(in []task.Commit) []prompts.RepoCommit {
	if len(in) == 0 {
		return nil
	}
	out := make([]prompts.RepoCommit, len(in))
	for i, c := range in {
		out[i] = prompts.RepoCommit{Repo: c.Repo, Hash: c.Hash}
	}
	return out
}

// promptRepos gives the planning prompt each repo's workspace dir name.
func promptRepos(in []workspace.Repo) []prompts.Repo {
	if len(in) == 0 {
		return nil
	}
	out := make([]prompts.Repo, len(in))
	for i, r := range in {
		out[i] = prompts.Repo{DirName: r.DirName()}
	}
	return out
}

// Descriptions of the built-in harnesses in the planning prompt's list; a
// harnesses-file entry carries its own.
const (
	claudeHarnessDescription = "Claude Code in the ACP sandbox image"
	codexHarnessDescription  = "OpenAI Codex in the codex-acp sandbox image"
)

// planningHarnesses is the planning prompt's harness list and project
// harness (docs/proposals/agent-extensibility.md I.2): every registry entry
// that can launch, and the project's `harness:`, which the daemon passes as
// a planning launch's Harness. Other kinds, and a launch outside ACP mode
// (no sandbox image to choose), get neither.
func (r *Runner) planningHarnesses(p Plan, useACP bool) ([]prompts.HarnessInfo, string) {
	if p.Kind != agent.PlanningAgent || !useACP {
		return nil, ""
	}
	var out []prompts.HarnessInfo
	for _, h := range r.Registry().Harnesses() {
		info := prompts.HarnessInfo{Name: h.Name, Description: strings.TrimSpace(h.Description), Tools: h.Tools}
		switch h.Name {
		case task.HarnessDefault:
			info.Description = claudeHarnessDescription
		case task.HarnessCodex:
			info.Description = codexHarnessDescription
		}
		out = append(out, info)
	}
	return out, strings.TrimSpace(p.Harness)
}

// setupHarnesses lists the harness names in the planner's .orch/context.yaml.
func setupHarnesses(in []prompts.HarnessInfo) []string {
	var out []string
	for _, h := range in {
		out = append(out, h.Name)
	}
	return out
}

// setupRepos lists the repo dir names in the planner's .orch/context.yaml.
// Other kinds have the repos on disk in front of them.
func setupRepos(kind agent.Kind, in []workspace.Repo) []string {
	if kind != agent.PlanningAgent || len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i, r := range in {
		out[i] = r.DirName()
	}
	return out
}

// derefTouches is a task's touches globs, nil when it declares none.
func derefTouches(in *[]string) []string {
	if in == nil {
		return nil
	}
	return *in
}

func promptIntegration(in *task.Integration) *prompts.IntegrationReport {
	if in == nil {
		return nil
	}
	return &prompts.IntegrationReport{
		Result: in.Result,
		Repo:   in.Repo,
		Files:  in.Files,
		Onto:   promptCommits(in.Onto),
		Output: in.Output,
		Landed: in.Landed,
	}
}

// PromptGates converts task-file gates: entries to the prompts' GateReport.
func PromptGates(in []task.Gate) []prompts.GateReport {
	if len(in) == 0 {
		return nil
	}
	out := make([]prompts.GateReport, len(in))
	for i, g := range in {
		out[i] = prompts.GateReport{Kind: g.Kind, Result: string(g.Result), Summary: g.Summary, Findings: g.Findings}
	}
	return out
}

func setupInFlight(in []prompts.InFlightTask) []setup.InFlightTask {
	if len(in) == 0 {
		return nil
	}
	out := make([]setup.InFlightTask, len(in))
	for i, t := range in {
		out[i] = setup.InFlightTask{Name: t.Name, Status: t.Status, QueuePosition: t.QueuePosition, Integrating: t.Integrating}
	}
	return out
}

// withBanner wraps command so the tab prints banner first, then exec's the
// command in its place.
func withBanner(banner string, command []string) []string {
	return append([]string{"sh", "-c", `printf '%s\n\n' "$0"; exec "$@"`, banner}, command...)
}

// cleanExitScript runs the command ($@ after banner and notice) as a child, not
// exec'd, so the tab can exit 0 whatever the command returned: leaving a
// sandbox shell or agent is normal, and a non-zero status makes Ghostty and
// the TUI report a failure. $0 is the banner, $1 the exit notice.
const cleanExitScript = `if [ -n "$0" ]; then printf '%s\n\n' "$0"; fi; n=$1; shift; "$@"; ` +
	`if [ -n "$n" ]; then printf '\n%s\n\nPress Enter to close this tab.\n' "$n"; read _; fi; exit 0`

// withCleanExit wraps command so the tab prints banner (if any), runs the
// command, prints notice (if any), and always exits 0.
func withCleanExit(banner, notice string, command []string) []string {
	return append([]string{"sh", "-c", cleanExitScript, banner, notice}, command...)
}

// setupUnintegrated converts the archive agent's unintegrated-work list into
// the .orch/context.yaml shape.
func setupUnintegrated(in []prompts.UnintegratedTask) []setup.UnintegratedTask {
	if len(in) == 0 {
		return nil
	}
	out := make([]setup.UnintegratedTask, len(in))
	for i, t := range in {
		out[i] = setup.UnintegratedTask{Name: t.Name, Status: t.Status, Branch: t.Branch, Worktree: t.Worktree, Why: t.Why}
	}
	return out
}

// setupCommits converts task commits into the .orch/context.yaml shape.
func setupCommits(in []task.Commit) []setup.Commit {
	if len(in) == 0 {
		return nil
	}
	out := make([]setup.Commit, len(in))
	for i, c := range in {
		out[i] = setup.Commit{Repo: c.Repo, Hash: c.Hash}
	}
	return out
}

// ReadOnlySuffix is appended to a workspace path to ask sbx for a read-only
// bind mount (`sbx create ... <path>:ro`). The same spelling is understood by
// acp-wrapper's --workspace flag.
const ReadOnlySuffix = ":ro"

// workingmanWorkspaces returns the mounts of the workingman agent's sandbox: its
// writable scratch directory first (the agent's cwd, holding .orch/), then the
// other writable mounts (the orch roots), then every observed path read-only.
// Read-only is enforced by the mount itself, which is what actually stops the
// agent writing to the snapshot, the audit log or the sessions — no prompt
// instruction or policy is needed for that guarantee.
//
// Paths are made absolute and de-duplicated. A writable mount that overlaps the
// scratch dir is dropped (the scratch dir wins), as is one under another writable
// mount. A read-only mount that lies under any other mount, or that CONTAINS the
// scratch dir or a writable mount, is dropped: nesting mounts of different modes
// is exactly the ambiguity this function exists to avoid, and a read-only
// ancestor must not shadow a writable path.
func workingmanWorkspaces(scratch string, writable, readOnly []string) []string {
	scratch = absClean(scratch)
	var rw []string
	for _, p := range writable {
		p = absClean(p)
		if p == "" || pathWithin(scratch, p) || pathWithin(p, scratch) {
			continue
		}
		rw = append(rw, p)
	}
	rw = dropCovered(rw)
	var ro []string
	for _, p := range readOnly {
		p = absClean(p)
		if p == "" || pathWithin(scratch, p) || pathWithin(p, scratch) {
			continue
		}
		shadowed := false
		for _, w := range rw {
			if pathWithin(p, w) || pathWithin(w, p) {
				shadowed = true
				break
			}
		}
		if !shadowed {
			ro = append(ro, p)
		}
	}
	out := []string{scratch}
	out = append(out, rw...)
	for _, p := range dropCovered(ro) {
		out = append(out, p+ReadOnlySuffix)
	}
	return out
}

// appendReadOnlyMounts adds each of readOnly to mounts as a read-only mount
// (ReadOnlySuffix), skipping one that is empty, already present, or nested
// with a mount already in the list: mixing modes on nested mounts is ambiguous,
// and the writable one must win.
func appendReadOnlyMounts(mounts, readOnly []string) []string {
	for _, p := range readOnly {
		p = absClean(p)
		if p == "" {
			continue
		}
		nested := false
		for _, m := range mounts {
			m = strings.TrimSuffix(m, ReadOnlySuffix)
			if pathWithin(p, m) || pathWithin(m, p) {
				nested = true
				break
			}
		}
		if !nested {
			mounts = append(mounts, p+ReadOnlySuffix)
		}
	}
	return mounts
}

// dropCovered removes every path that lies under another path of the list; of
// two equal paths the earlier one is kept.
func dropCovered(paths []string) []string {
	var keep []string
	for i, p := range paths {
		covered := false
		for j, q := range paths {
			if i != j && pathWithin(p, q) && (p != q || j < i) {
				covered = true
				break
			}
		}
		if !covered {
			keep = append(keep, p)
		}
	}
	return keep
}

func absClean(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// pathWithin reports whether p is root or lies beneath it.
func pathWithin(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// shortID hashes a path to a short stable suffix. Used for session names when
// the project agent is launched (no Branch available yet).
func shortID(s string) string {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return fmt.Sprintf("%08x", h)
}

// shellJoinArgs renders argv as a copy-pasteable shell command line.
func shellJoinArgs(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = a
		if a == "" || strings.ContainsAny(a, " \t'\"$`\\&;|<>()*?[]{}!#~") {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}
