package agent

import "context"

// Kind identifies which orchestrator role a session is playing. The Launcher
// itself doesn't dispatch on Kind — it just runs whatever Command the Spec
// carries — but the daemon uses Kind to pick a Spec and tests use it to log.
type Kind int

const (
	ProjectAgent Kind = iota
	PlanningAgent
	TaskAgent
	WolfAgent
	CommitAgent
	// ArchiveAgent cleans a project up before it can be archived: it checks
	// the workspace for uncommitted work, makes a final commit and pushes —
	// but only where there is actually something to commit or push — and sets
	// `archive: true` on the project file. It is autonomous (runs under ACP in
	// a sandbox of its own, like the commit agent): leftovers it cannot
	// classify, including build artifacts that want a `.gitignore` rule, are
	// reported in its final message for a human to deal with rather than
	// waited on. New kinds are appended so the iota values of the existing
	// ones don't shift.
	ArchiveAgent
	// ReviewAgent drives the PR-resolution loop for a project in
	// status:reviewing: it polls the project's pull request via the github MCP,
	// turns each unresolved review thread and failed check into a ready task,
	// resolves threads whose fix has landed, escalates contested comments by
	// blocking the project (→ wolf), and flips the project to done once the PR is
	// merged or closed. It is autonomous (runs under `claude --print` via ACP,
	// like planning) and reaches the github MCP server through its sandbox's
	// MCP gateway (static_mcps [github]). Appended so the iota
	// values of the existing kinds don't shift.
	ReviewAgent
	// WorkingmanAgent is the long-lived, always-on observer the daemon starts at
	// boot and keeps running in a sandbox of its own: it answers a human's
	// questions (relayed over messaging channels) about the orch state — which
	// projects are open, which tasks are running/blocked/failed and why, what the
	// wolf is doing, recent audit events. It is autonomous-ACP (no human drives
	// its prompt) but PERSISTENT (its wrapper outlives client disconnects), has no
	// project and no task, and is not part of any project's state machine; it
	// mounts the orch state read-only and cannot change it. Appended so the iota
	// values of the existing kinds don't shift.
	WorkingmanAgent
	// SleepyHeadAgent is the interactive catch-up agent: when the daemon wakes
	// to find cron-driven projects that missed ticks (the machine slept or the
	// daemon was down), it reports which are behind and, on the user's
	// confirmation, triggers exactly one re-plan per approved project. Appended
	// so the iota values of the existing kinds don't shift.
	SleepyHeadAgent
	// StepUpAgent is the always-on receiver of step-up requests: other agents
	// ask it, through the post-office MCP, for more capability in their
	// sandbox (a network route, say), and it decides, asks the human operator
	// for approval and replies. Like the workingman agent it is daemon-owned,
	// persistent and autonomous (no human drives its prompt), has no project
	// and no task, and runs in a sandbox of its own. Its only MCP server is
	// post-office, on a static gateway. Appended so the iota values of the
	// existing kinds don't shift.
	StepUpAgent
	// ConciergeAgent is the on-demand sandbox concierge: a human summons it
	// (`:concierge`, `orch concierge`) and it interviews them — harness, model,
	// static and dynamic MCPs, working directories, a name — then asks the
	// daemon, through a request file, to open the result as an interactive
	// sandbox in a new terminal tab (built like `:session`, not an ACP tab).
	// Like sleepy-head it is a persistent, human-driven ACP session in a
	// sandbox of its own, with no project and no task. Appended so the iota
	// values of the existing kinds don't shift. See docs/research/concierge.md.
	ConciergeAgent
	// GithubIssueAgent is the always-on watcher of GitHub issues: it polls the
	// tracked repos (named in its prompt) for issues it has not seen before and
	// turns each new one into a project — a new work stream under an orch
	// root, seeded with the issue's link, title and body — that works on it.
	// Like the workingman and step-up agents it is daemon-owned, persistent and
	// autonomous (no human drives its prompt), has no project and no task, and
	// runs in a sandbox of its own; its gateway serves github and post-office.
	// Appended so the iota values of the existing kinds don't shift.
	GithubIssueAgent
	// MergeAgent decides whether a project should absorb the latest upstream
	// base branch. The daemon gives it one turn when origin/<base> has moved
	// past the project branch's merge-base: it asks the operator (post-office
	// send_request) for approval and, once approved, writes a ready task with
	// the fetch_base marker whose work is the merge itself; it also tells the
	// operator when what landed upstream conflicts with the project's goals.
	// It is autonomous (one turn per poll, run under ACP like review), scoped
	// to one project's control dir, and never touches source or git. Appended
	// so the iota values of the existing kinds don't shift.
	MergeAgent
)

func (k Kind) String() string { return k.Profile().Name }

// ParseKind is the inverse of Kind.String(). It is used by the daemon to
// recover a session's Kind from the on-disk record it wrote (session.Session
// carries the string, not the iota) when reconciling session tracking after a
// restart. A name that is not a built-in falls back to the declared kinds
// (UseRegistry): it yields a dynamic kind carrying the registry's profile for
// it (docs/proposals/agent-extensibility.md K.3). Returns false for an empty
// or unrecognized string, including a declared kind no longer registered.
func ParseKind(s string) (Kind, bool) {
	if s == "" {
		return 0, false
	}
	for _, k := range Kinds() {
		if k.String() == s {
			return k, true
		}
	}
	return DeclaredKinds().Kind(s)
}

// Interactive reports whether this Kind expects a human in the loop. Exactly
// three do: the wolf agent, which asks for guidance when a project is blocked,
// the sleepy-head agent, which asks which behind projects to catch up, and the
// concierge, which interviews the user about the sandbox they want.
// Every other kind is autonomous — it runs one turn and exits without
// prompting. The project agent generates `project.yaml` from the user's seed
// description and, when the description is insufficient, escalates by blocking
// the project (which summons the wolf) rather than interviewing the user
// itself. The archive agent used to wait for a human to approve a `.gitignore`
// change; it now reports such leftovers instead of blocking on an answer, so it
// is autonomous like the rest and runs in an ACP sandbox.
//
// The runner uses this to pick the right claude flags; the TUI uses it to
// highlight sessions that won't make progress until someone attaches. It does
// NOT decide the launch path on its own: the wolf, sleepy-head and concierge are
// interactive but still run as persistent ACP sessions when an ACP launcher is
// configured (the wolf unless --wolf-host selects the host escape hatch, a
// terminal tab on the host) (see runner.Runner.UsesACP).
func (k Kind) Interactive() bool { return k.Profile().Interactive }

// Spec is the minimum a Launcher needs to start a session. Command is
// deliberately generic so step-3 tests can use `sleep` and later steps can
// pass the real `claude --dangerously-skip-permissions ...` invocation
// without changing the Launcher.
type Spec struct {
	Kind Kind
	Name string // session name — must be unique per live session
	// Title is the human-facing label of the session — the terminal tab title
	// for launchers that open one (the work stream's name). Empty means Name.
	Title     string
	Workspace string   // working directory for the command
	Command   []string // command + args
}

// Session is the running-agent handle. Wait blocks until the underlying
// process exits (or ctx is done). Close terminates the session and is
// idempotent.
type Session interface {
	Name() string
	Wait(ctx context.Context) error
	Close() error
}

// Launcher starts a session from a Spec. The ctx scopes only the launch call,
// not the running agent: the returned Session owns the agent's lifetime.
// Implemented by ProcessLauncher (host child processes, for ACP agents) and
// terminal.TabLauncher (terminal tabs); internal/runner holds one of each.
type Launcher interface {
	Launch(ctx context.Context, spec Spec) (Session, error)
}
