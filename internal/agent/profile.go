package agent

import "time"

// Profile is a kind's data: everything about a kind that is a table entry
// rather than a lifecycle decision (docs/proposals/agent-extensibility.md
// K.1). The runner reads it to name, mount and wire a session; the daemon
// reads it for the reaper's stage check, the reload policy and the harness
// precedence; internal/prompts reads it for the contract lint. When a kind is
// launched and what its end callback decides stay in the daemon.
//
// Adding a built-in kind is one entry in profiles, one template, one launch
// function and one end callback.
type Profile struct {
	// Name is the kind's name: Kind.String, the template name
	// (<Name>.tmpl) and the kind recorded in session.json.
	Name string
	// Interactive is true for the kinds that expect a human in the loop
	// (see Kind.Interactive). Their prompts are also told whether they run in
	// a sandbox (prompts.Data.Sandboxed), since each has a host mode.
	Interactive bool
	// Persistent is true for the kinds whose ACP session outlives client
	// disconnects (acp-wrapper --persistent). The runner forces it on for a
	// kind with a Session; the wolf's launch sets Plan.Persistent itself.
	Persistent bool
	// RequiresACP is true for the kinds that cannot run on the terminal-tab
	// path: their mounts and gateway only exist under ACP.
	RequiresACP bool
	// Session is the fixed session name of a daemon-owned singleton, used
	// under ACP when the plan names none. Empty derives it from the plan.
	Session string
	// Workdir is the shape of the session's working directory.
	Workdir WorkdirShape
	// Mounts are the sandbox mounts beyond the working directory.
	Mounts MountSet
	// Sandbox is the sandbox name pattern: "{stream}" is the work stream
	// (the basename of the project's control dir) and "{task}" the task
	// name. A pattern without either is a fixed, project-independent name.
	// Empty means no sandbox.
	Sandbox string
	// SandboxACPOnly is true when Sandbox applies only under ACP: on the
	// terminal-tab path the kind runs without a sandbox.
	SandboxACPOnly bool
	// MCP is the kind's MCP gateway profile.
	MCP MCPProfile
	// EndOn are the persistent session's end conditions.
	EndOn EndConditions
	// Signing is where the session's commits pick their signing keys.
	Signing SigningScope
	// Harness is how a project-scoped launch picks its harness (I.2).
	Harness HarnessPolicy
	// Reload is the default reload policy of a persistent session when the
	// prompt set changes (X.3): one of the prompts.ReloadPolicy values.
	// Empty is next-launch.
	Reload string
	// Requires are the template data fields the kind's prompt must reference
	// (the contract lint, X.5), e.g. ".TaskPath".
	Requires []string
	// Done are the task statuses terminal for the kind's stage: once the
	// task reaches one, a still-running session is stranded (the reaper).
	Done []string

	// The fields below are set for a declared kind only (K.2), loaded from
	// its agents/<name>.yaml by a Registry.

	// Shape is the declared kind's shape (ShapeTaskGate, ShapeProjectHook);
	// empty for a built-in.
	Shape string
	// Description is the kind file's one-line description.
	Description string
	// Prompt is the template the kind renders (<Prompt>.tmpl), looked up in
	// the prompt store like any other. Empty is Name: a built-in renders
	// <Name>.tmpl.
	Prompt string
	// DefaultHarness is the kind file's harness: (I.2 step 3), used when
	// neither the task nor the project names one. Empty is the daemon
	// default.
	DefaultHarness string
	// Timeout bounds one run of the kind. Zero is no bound of its own.
	Timeout time.Duration
	// Extra is the kind file's extra: block, which its template reads as
	// .Extra (a missing key is an error). Read-only.
	Extra map[string]any
	// Source is the file the declared kind was loaded from.
	Source string
}

// Template is the name of the template the kind renders, without .tmpl.
func (p Profile) Template() string {
	if p.Prompt != "" {
		return p.Prompt
	}
	return p.Name
}

// IsDeclared reports whether p is a declared kind's profile.
func (p Profile) IsDeclared() bool { return p.Shape != "" }

// WorkdirShape is where a kind's session works.
type WorkdirShape int

const (
	// WorkdirSharedWorkspace is the project's wsp workspace (commit,
	// archive), or Plan.WorkingDir when set.
	WorkdirSharedWorkspace WorkdirShape = iota
	// WorkdirTaskWorktree is the task's own worktree when the plan has one,
	// else the shared workspace.
	WorkdirTaskWorktree
	// WorkdirControlDir is the project's control dir, the one holding
	// project.yaml (the daemon passes it as Plan.WorkingDir).
	WorkdirControlDir
	// WorkdirScratch is a scratch dir of the session's own, created on
	// launch.
	WorkdirScratch
)

// MountSet are the sandbox mounts a kind gets after its working directory.
type MountSet uint

const (
	// MountWorktreeDeps mounts Plan.WorktreeMounts (the repos' git common
	// dirs, the staged module cache) when the session runs in a task
	// worktree.
	MountWorktreeDeps MountSet = 1 << iota
	// MountOrchDir mounts the project's orch dir (project.yaml, tasks/).
	MountOrchDir
	// MountWritable mounts Plan.WritableMounts read-write after the others
	// (the archive agent's backup root).
	MountWritable
	// MountSourceWorktree mounts the project's source worktree as a second
	// workspace (planning, the ACP wolf).
	MountSourceWorktree
	// MountReadOnly mounts Plan.ReadOnlyMounts read-only after the others.
	MountReadOnly
	// MountObserve replaces the whole mount set with the working dir plus
	// Plan.WritableMounts and Plan.ReadOnlyMounts: the daemon-owned agents
	// that observe orch state.
	MountObserve
	// MountReadOnlyWorkdir mounts the working dir, and MountWorktreeDeps,
	// read-only (sbx :ro): a task gate reviews the task worktree but cannot
	// change it or commit to its branch (K.2).
	MountReadOnlyWorkdir
	// MountReadOnlySource makes MountSourceWorktree's mount read-only (sbx
	// :ro): a project hook reads the project's source but cannot change it
	// (K.2).
	MountReadOnlySource
)

// Has reports whether s includes every mount in m.
func (s MountSet) Has(m MountSet) bool { return s&m == m }

// MCPProfile is a kind's MCP gateway.
type MCPProfile struct {
	// Servers are the default gateway servers when the plan names no
	// static MCPs. Empty uses the daemon's default set.
	Servers []string
	// Dynamic is true when the gateway also serves mcp-find and mcp-add,
	// unless the gateway is forced static.
	Dynamic bool
	// DynamicFallback is true when a session with no servers still gets a
	// dynamic gateway rather than none.
	DynamicFallback bool
	// Escalates is true for the ephemeral kinds whose prompts tell them to
	// message the human through post-office (runner.EscalationKinds).
	Escalates bool
	// PostOffice is true when the gateway always includes post-office:
	// every kind that escalates, and post-office recipients.
	PostOffice bool
	// RequireOktaGateway is true when the sandbox must run okta-gateway, not
	// the stock MCP gateway server (acp-wrapper --require-okta-gateway).
	RequireOktaGateway bool
}

// EndConditions are when a persistent ACP session ends, besides its agent
// exiting. A non-persistent session always ends when its last client leaves
// (--exit-when-empty).
type EndConditions struct {
	// UnblockGrace ends the session a grace period after its project leaves
	// blocked (--unblock-grace).
	UnblockGrace bool
	// AlwaysOn is true for the kinds that are idle by design: they get no
	// --idle-timeout and the reaper never reaps them as stale.
	AlwaysOn bool
}

// SigningScope is which repos a kind's session commits in, for picking
// signing keys.
type SigningScope int

const (
	// SigningNone signs with the default identity.
	SigningNone SigningScope = iota
	// SigningWorkspace is the project's repos in the working dir, the
	// shared workspace.
	SigningWorkspace
	// SigningTaskWorkspace is SigningWorkspace, except that a session in a
	// task worktree uses the shared workspace the worktree was cut from.
	SigningTaskWorkspace
	// SigningSourceWorktree is the project's repos in the source worktree
	// (MountSourceWorktree).
	SigningSourceWorktree
)

// HarnessPolicy is how a project-scoped launch of a kind picks its harness
// (docs/proposals/agent-extensibility.md I.2).
type HarnessPolicy int

const (
	// HarnessFixed is the daemon default.
	HarnessFixed HarnessPolicy = iota
	// HarnessFromTask is the task's harness, else the project's.
	HarnessFromTask
	// HarnessFromProject is the project's harness.
	HarnessFromProject
)

// Profile is k's entry in the profile table, or for a declared kind the
// profile it carries (see ParseKind); the zero Profile, named "unknown", for
// any other kind.
func (k Kind) Profile() Profile {
	if int(k) >= 0 && int(k) < len(profiles) {
		return profiles[k]
	}
	if p, ok := dynamicProfile(k); ok {
		return p
	}
	return Profile{Name: "unknown"}
}

// Kinds are the built-in kinds, in iota order.
func Kinds() []Kind {
	out := make([]Kind, len(profiles))
	for i := range profiles {
		out[i] = Kind(i)
	}
	return out
}

// profiles is the built-in kinds' table, indexed by Kind.
var profiles = [...]Profile{
	ProjectAgent: {
		Name:    "project",
		Workdir: WorkdirControlDir,
		Sandbox: "{stream}-project",
		MCP:     MCPProfile{Escalates: true, PostOffice: true},
	},
	PlanningAgent: {
		Name:     "planning",
		Workdir:  WorkdirControlDir,
		Mounts:   MountSourceWorktree,
		Sandbox:  "{stream}",
		MCP:      MCPProfile{Escalates: true, PostOffice: true},
		Signing:  SigningSourceWorktree,
		Harness:  HarnessFromProject,
		Requires: []string{".TasksDir"},
	},
	TaskAgent: {
		Name:     "task",
		Workdir:  WorkdirTaskWorktree,
		Mounts:   MountWorktreeDeps | MountOrchDir,
		Sandbox:  "{stream}-{task}",
		MCP:      MCPProfile{Dynamic: true, Escalates: true, PostOffice: true},
		Signing:  SigningTaskWorkspace,
		Harness:  HarnessFromTask,
		Requires: []string{".TaskPath"},
		Done:     []string{"success", "failed"},
	},
	WolfAgent: {
		Name:           "wolf",
		Interactive:    true,
		Persistent:     true,
		Workdir:        WorkdirControlDir,
		Mounts:         MountSourceWorktree | MountReadOnly,
		Sandbox:        "{stream}-wolf",
		SandboxACPOnly: true,
		MCP:            MCPProfile{Dynamic: true, Escalates: true, PostOffice: true},
		EndOn:          EndConditions{UnblockGrace: true},
		Signing:        SigningSourceWorktree,
		Harness:        HarnessFromProject,
		Reload:         "pin",
		Requires:       []string{".BlockedSessionPath"},
	},
	CommitAgent: {
		Name:     "commit",
		Workdir:  WorkdirSharedWorkspace,
		Mounts:   MountOrchDir,
		Sandbox:  "{stream}-{task}-commit",
		MCP:      MCPProfile{Escalates: true, PostOffice: true},
		Signing:  SigningWorkspace,
		Harness:  HarnessFromTask,
		Requires: []string{".TaskPath", ".TaskBranch"},
		Done:     []string{"committed"},
	},
	ArchiveAgent: {
		Name:    "archive",
		Workdir: WorkdirSharedWorkspace,
		Mounts:  MountOrchDir | MountWritable,
		Sandbox: "{stream}-archive",
		MCP:     MCPProfile{Escalates: true, PostOffice: true},
		Signing: SigningWorkspace,
	},
	ReviewAgent: {
		Name:    "review",
		Workdir: WorkdirControlDir,
		Sandbox: "{stream}-review",
		MCP:     MCPProfile{Escalates: true, PostOffice: true},
	},
	WorkingmanAgent: {
		Name:           "workingman",
		Persistent:     true,
		RequiresACP:    true,
		Session:        "workingman-agent",
		Workdir:        WorkdirScratch,
		Mounts:         MountObserve,
		Sandbox:        "workingman-agent",
		SandboxACPOnly: true,
		MCP:            MCPProfile{Dynamic: true, DynamicFallback: true, PostOffice: true, RequireOktaGateway: true},
		EndOn:          EndConditions{AlwaysOn: true},
		Reload:         "notify",
	},
	SleepyHeadAgent: {
		Name:           "sleepy-head",
		Interactive:    true,
		Persistent:     true,
		Session:        "sleepy-head",
		Workdir:        WorkdirScratch,
		Mounts:         MountObserve,
		Sandbox:        "sleepy-head",
		SandboxACPOnly: true,
		Reload:         "notify",
	},
	StepUpAgent: {
		Name:           "step-up",
		Persistent:     true,
		RequiresACP:    true,
		Session:        "step-up-agent",
		Workdir:        WorkdirScratch,
		Mounts:         MountObserve,
		Sandbox:        "step-up",
		SandboxACPOnly: true,
		MCP:            MCPProfile{Servers: []string{"post-office"}, RequireOktaGateway: true},
		EndOn:          EndConditions{AlwaysOn: true},
		Reload:         "notify",
	},
	ConciergeAgent: {
		Name:           "concierge",
		Interactive:    true,
		Persistent:     true,
		RequiresACP:    true,
		Session:        "sandbox-concierge",
		Workdir:        WorkdirScratch,
		Mounts:         MountObserve,
		Sandbox:        "sandbox-concierge",
		SandboxACPOnly: true,
		MCP:            MCPProfile{Dynamic: true, DynamicFallback: true, Escalates: true, PostOffice: true},
		Reload:         "notify",
	},
	GithubIssueAgent: {
		Name:           "github-issue",
		Persistent:     true,
		RequiresACP:    true,
		Session:        "github-issue-agent",
		Workdir:        WorkdirScratch,
		Mounts:         MountObserve,
		Sandbox:        "github-issue",
		SandboxACPOnly: true,
		MCP:            MCPProfile{Servers: []string{"github", "post-office"}, PostOffice: true, RequireOktaGateway: true},
		EndOn:          EndConditions{AlwaysOn: true},
		Reload:         "notify",
		Requires:       []string{".Roots", ".IssueRepos"},
	},
	MergeAgent: {
		Name:     "merge",
		Workdir:  WorkdirControlDir,
		Sandbox:  "{stream}-merge",
		MCP:      MCPProfile{Escalates: true, PostOffice: true},
		Requires: []string{".ProjectPath", ".TasksDir", ".Branch", ".BaseBranch"},
	},
}
