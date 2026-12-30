package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/notify"
	"github.com/slimslenderslacks/work/internal/power"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/scheduler"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// Daemon watches a list of root directories for changes to project.yaml,
// project.md, intake/*.md and tasks/*.yaml files, advances each project and
// task through its state machine, and dispatches the work to agent sessions.
// Build one with New and drive it with Run; the exported methods (ListSessions,
// WolfSessions, Snapshot, ...) are read-only views that are safe
// to call from other goroutines while Run is going.
//
// When constructed without WithRunner the daemon is observation-only: it
// records what it *would* dispatch in the audit log but does not launch any
// agents. WithRunner wires it to runner.Runner so dispatch actually starts
// agent sessions.
type Daemon struct {
	roots    []string
	audit    *audit.Logger
	watcher  *fsnotify.Watcher
	runner   *runner.Runner
	notifier notify.Sender
	channels *channelNotify // nil unless WithChannels; see channels_notify.go
	// problemSink and problems back notifyProblem; see problem_notify.go.
	problemSink problemSink
	problems    problemNotes
	// prompts is the daemon's prompt store (WithPrompts); see prompts.go.
	prompts promptsState
	// declared is the declared-kinds registry (WithDeclaredKinds) and
	// declaredCfg its config; see declared_kinds.go.
	declared    *agent.Registry
	declaredCfg *DeclaredKindsConfig
	scheduler   *scheduler.Scheduler
	ctx         context.Context // assigned at Run() entry; used by session goroutines

	// mergePollLocks holds one *sync.Mutex per project path, serializing its
	// merge polls: the immediate check on arming and a scheduler tick must not
	// fetch the same repo's base ref concurrently (git rejects the second ref
	// update, and the poll would skip its launch).
	mergePollLocks sync.Map
	// mergePollStates is the last outcome of each project's merge poll, under
	// mergePollMu (see mergePollStatus).
	mergePollMu     sync.Mutex
	mergePollStates map[string]mergePollState

	sessionsMu sync.Mutex
	// sessions is keyed by the project file path for the project and review
	// agents, and by that path plus a marker for the rest: #task:<name> for
	// each task agent, #commit for the commit agent, #planning, #wolf and
	// #archive (see the *SessionKey helpers).
	sessions map[string]sessionEntry

	// planningMu guards planningFailures and projectFailures, the per-project
	// counts of consecutive agent cycles that ended without advancing the
	// project — planning that didn't move off status:ready, or a project agent
	// that left the file unpopulated. They drive the planning/project circuit
	// breakers (afterPlanningSession / afterProjectSession) so an agent that
	// can't make progress — e.g. its sandbox won't build — blocks the project
	// instead of being relaunched in a tight loop.
	planningMu       sync.Mutex
	planningFailures map[string]int // keyed by project file path
	projectFailures  map[string]int // keyed by project file path
	// planningBusy (also guarded by planningMu) marks a project whose planning
	// agent has been dispatched and whose session-end callback has not run yet.
	// It is set before runner.Start — which can take real seconds provisioning
	// the worktree — so a second dispatch in that window cannot start a second
	// planner; the session map alone only covers the tracked lifetime. See
	// beginPlanning / planningInFlight.
	planningBusy map[string]bool // keyed by project file path
	// planningOffered (also guarded by planningMu) is the intake file list the
	// most recent planning run for a project was handed at launch. It is what
	// separates a request that arrived mid-run, which is owed a follow-up run
	// (see unofferedIntake), from one a run was given and left unprocessed,
	// which must not relaunch planning in a loop. Kept after the run ends; the
	// next launch overwrites it.
	planningOffered map[string][]string // keyed by project file path
	// planningBefore (also guarded by planningMu) is the task names a project
	// had when its in-flight planning run began, and planningPlanned what the
	// runs that processed each intake request left behind: request name (as
	// task.IntakeRefFor gives it) -> the task names that appeared during that
	// run. It is the API's inferred intake -> tasks mapping, the fallback for
	// tasks the planner did not tag with an intake source (R.4 Q12). In
	// memory only: a restart forgets it, and a reused request name overwrites
	// it. See endPlanning and inferredIntake.
	planningBefore  map[string][]string            // keyed by project file path
	planningPlanned map[string]map[string][]string // keyed by project file path
	// hookMu guards hookBusy, the runs of project hooks in flight, one per
	// project and hook point (docs/proposals/agent-extensibility.md M.2):
	// set before a run's first hook launches and cleared when the run ends,
	// so two dispatches cannot run a project's hooks twice and a planner
	// does not start under a hook judging the plan. See beginHooks. It also
	// serializes writes of the hook state files (hook.go).
	hookMu   sync.Mutex
	hookBusy map[string]bool // keyed by hookRunKey

	// cleanupMu guards cleanupInFlight, the set of projects whose archive
	// (cleanup) agent has been dispatched and whose `cleanup: true` request
	// flag has not been cleared yet. See beginCleanup for why the session map
	// can't serve as this guard on its own.
	cleanupMu       sync.Mutex
	cleanupInFlight map[string]bool // keyed by project file path

	// reviewMu guards reviewFixCycles, the count of *consecutive* PR-review
	// cycles in which the review agent produced fix work (flipped the project
	// reviewing→working) without the PR ever coming back clean. It is the
	// runaway guard for the PR-resolution loop: incremented each time a review
	// cycle creates fix tasks, reset the moment a poll finds the PR clean (or the
	// loop ends), and once it exceeds maxReviewFixCycles the project is blocked
	// for the wolf. In-memory on purpose — a daemon restart charitably resets it,
	// and it must not penalise a long-lived PR that is merely being polled while
	// idle (idle polls never touch this counter).
	reviewMu        sync.Mutex
	reviewFixCycles map[string]int            // keyed by project file path
	reviewErrors    map[string]int            // consecutive review-agent crashes, keyed by project file path
	reviewFinger    map[string]reviewBaseline // last PR fingerprint reconciled (and its source), keyed by project file path
	reviewBackoff   map[string]int            // adaptive poll-interval index (into reviewPollSpecs), keyed by project file path
	reviewPublish   map[string][]PublishInfo  // what the last pre-review publish did per repo, keyed by project file path
	// reviewFingerprintFn, when set, overrides the GitHub MCP PR fingerprint
	// used by the change-detection gate. Nil in production (uses the real MCP
	// probe, review_mcp.go); tests set it to exercise the gate without a
	// network/gateway dependency.
	reviewFingerprintFn func(projectPath string, p *project.Project) (string, bool)
	// publishFn, when set, overrides the publish publishThenReview runs
	// before every review-agent launch of a watched project (publishAhead
	// against the shared workspace). Nil in production; tests set it so the
	// review loop runs without git or a remote.
	publishFn func(projectPath string, p *project.Project) ([]repoPush, error)
	// reposWithCommitsFn, when set, overrides the git probe that lists repos
	// whose branch has commits ahead of base (see reposWithCommits). Nil in
	// production; tests set it to avoid needing a real workspace.
	reposWithCommitsFn func(projectPath string, p *project.Project) ([]string, bool)

	// dispatchMu guards dispatchChains, which chains fsnotify events keyed by
	// their containing directory (see dispatchEvent) so that events for the
	// same project still run in the order they arrived even though each is
	// now handled on its own goroutine. Events in different directories carry
	// no dependency and so run fully concurrently.
	dispatchMu     sync.Mutex
	dispatchChains map[string]chan struct{}

	// projectFilesMu guards what the daemon knows of each project.yaml, keyed
	// by path, as the version stamps of project_watch.go: projectRead is the
	// version it last read to dispatch or wrote as itself, projectQueued the
	// one the file was at when its last event was queued, and projectStalled
	// the version whose queued event the poll last dispatched around. The
	// poll runs every projectPollEvery and gives a queued event
	// projectStallAfter to be handled (<= 0: defaultProjectPollInterval,
	// defaultProjectStallAfter). dropEvent, when set, discards the fsnotify
	// events it returns true for, as if fsnotify had lost them, and
	// projectPolled, when set, is called after each poll pass (test hooks).
	projectFilesMu    sync.Mutex
	projectRead       map[string]os.FileInfo
	projectQueued     map[string]queuedVersion
	projectStalled    map[string]os.FileInfo
	projectPollEvery  time.Duration
	projectStallAfter time.Duration
	dropEvent         func(fsnotify.Event) bool
	projectPolled     func()

	// sessionEndDone, when set, is called with a tracked session's key once
	// its onEnd callback has returned (test hook).
	sessionEndDone func(key string)

	// handlers counts the asynchronous handlers still running (event
	// dispatches, session-end callbacks), so shutdown can wait them out: one
	// that outlived Run would keep writing to disk (a project save, an
	// agent's .orch files) after Run returned. See beginHandler.
	handlersMu      sync.Mutex
	handlersClosing bool
	handlers        sync.WaitGroup

	// sessionIdleTimeout bounds how long a tracked session may go without any
	// ACP stream activity before the stranded-session reaper terminates it.
	// See reaper.go.
	sessionIdleTimeout time.Duration

	// cronHistory is the persisted per-project cron history (last fire, missed
	// ticks); see cron_missed.go. cronStatePath is its file ("" = memory only),
	// clock is the time source (tests replace it), sleepCheckEvery the
	// wall-clock sampling period of the sleep watcher.
	cronHistory     *cronState
	cronStatePath   string
	clock           func() time.Time
	sleepCheckEvery time.Duration

	// lifecycleLogf writes the `sandbox lifecycle:` lines (nil: log.Printf,
	// daemon.log); see newLifecycleTrace. A test seam.
	lifecycleLogf func(format string, args ...any)

	// power gates dispatching on AC power (nil = no gate); see power_gate.go.
	power           power.Source
	powerCheckEvery time.Duration
	powerMu         sync.Mutex
	powerPaused     bool
	powerDeferred   map[string]bool
	powerRevisit    func(string) // test hook; nil = revisitProject

	// worktrees runs the git operations on per-task worktrees (see
	// worktree.go). The zero value runs the real git binary.
	worktrees worktree.Manager
	// worktreeSweepEvery is how often the reaper runs the worktree sweep
	// (reaper.go, W7); <= 0 means defaultWorktreeSweepInterval. sweepMu
	// guards sweepKept, the last keep decision logged per project and task,
	// so a kept worktree is reported once rather than on every sweep.
	worktreeSweepEvery time.Duration
	sweepMu            sync.Mutex
	sweepKept          map[string]string

	// commitMu guards commitBusy, commitTask and verifyChecks. commitBusy
	// counts, per project, the commit agents between launchCommitAgent and
	// the end of their afterCommitSession (beginCommit / endCommit): wider
	// than the session itself, so it also covers the routing and the
	// relaunch of a transient retry. The snapshot reports it as
	// live.commit_reserved, which the wolf checks before committing on the
	// shared branch (docs/explanation/parallel-task-worktrees.md X3). commitTask names
	// the task the reservation is for (landingTask). verifyChecks counts the
	// pre-integration build check outcomes since the daemon started (R1),
	// reported as the snapshot's verify_checks. None is persisted.
	commitMu     sync.Mutex
	commitBusy   map[string]int
	commitTask   map[string]string
	verifyChecks map[string]*VerifyChecks

	// schedLocks holds one mutex per project (schedMu), held by schedule for
	// its decide-and-reserve step so two passes running on different
	// session-end goroutines cannot both admit a task into the same free slot
	// (docs/explanation/parallel-task-worktrees.md S4). schedLocksMu guards the map.
	schedLocksMu sync.Mutex
	schedLocks   map[string]*sync.Mutex
	// worktreeLocks serializes the git work of one project's launches
	// (provisioning, `git worktree add`, prepareIntegration), which now run
	// concurrently once several tasks are admitted in one pass.
	worktreeLocks map[string]*sync.Mutex // also guarded by schedLocksMu

	// tokenMu guards the global task cap (S3): taskTokens holds one entry per
	// task agent holding a token, keyed by task file path (so a release is
	// idempotent), maxParallelTasks is the cap (0 = none), and capDeferred
	// lists the projects that wanted a slot while none was free, oldest
	// first; each token release revisits them in that order. admitting holds
	// the tasks schedule marked running whose launch has not yet stamped a
	// worktree on them, keyed project path → task name, so they are not
	// mistaken for legacy shared-tree work in that window (D7). schedNotes
	// is what the last pass of each project deferred, and which audit lines
	// it has already written, so they are logged once rather than per pass.
	tokenMu          sync.Mutex
	maxParallelTasks int
	taskTokens       map[string]bool
	capDeferred      []string
	admitting        map[string]map[string]bool
	schedNotes       map[string]*schedNote

	// snapshot is the state-snapshot publisher (see snapshot_live.go); inert
	// unless WithStateFile configured a path.
	snapshot snapshotState
	// api is the optional HTTP API (WithAPI); nil when it is off. apiFiles
	// caches the files it reads beside the snapshot model, and sbxList is its
	// cached `sbx ls`, made on first use (sbxOnce) unless a test set it.
	api      *api.Server
	apiFiles *apiFiles
	// events is the API's event-stream publisher; nil when the API is off.
	events  *eventPublisher
	sbxOnce sync.Once
	sbxList *sbx.ListCache
	// tuiClients are the TUIs attached over the API that reported their
	// terminal (tui_registry.go).
	tuiClients *tuiRegistry
	// tabTerminal resolves the terminal the daemon's tabs open in and
	// remembers the last choice (tab_terminal.go).
	tabTerminal tabTerminal
	// interactive tracks the sandboxed agents opened in terminal tabs
	// (interactive_tracking.go), loaded on first use (interactiveOnce).
	interactiveOnce sync.Once
	interactive     *interactiveRegistry
	// relayAttach joins a session for the API's session relay
	// (api_relay.go); nil means acpchat.Attach. Tests replace it.
	relayAttach relayAttachFunc

	// workingman is the workingman-agent supervision state; nil unless
	// WithWorkingmanAgent. See workingman_agent.go.
	workingman *workingmanAgent

	// stepUp is the Step-Up agent supervision state; nil unless
	// WithStepUpAgent. See step_up.go.
	stepUp *stepUpAgent

	// githubIssue is the GitHub-issue agent supervision state; nil unless
	// WithGithubIssueAgent. See github_issue.go.
	githubIssue *githubIssueAgent
	// concierge is the concierge launch surface; nil unless WithConcierge.
	concierge *conciergeAgent

	// primeAttach joins a session to give it its opening prompt (nil means
	// acpchat.Attach), primePoll is how often the primer re-reads a starting
	// session and primeDiscover how long it waits for a TUI to create the ACP
	// session (<= 0 means the defaults). Test seams; see priming.go.
	primeAttach   primeAttachFunc
	primePoll     time.Duration
	primeDiscover time.Duration
	// stallGrace is how long the primer holds a stalled session open for a
	// resume turn (WithStallGrace; <= 0 means the default), and stalls the
	// sessions it is holding. See stall.go.
	stallGrace time.Duration
	stalls     stallTracker
	// sessionPrompts delivers post-office prompts addressed to a session
	// (session_prompt.go).
	sessionPrompts sessionPromptState
	// promptReload applies a changed prompt to the live persistent sessions
	// (prompt_reload.go).
	promptReload promptReloadState

	// reviewGW is the daemon's own github-only MCP gateway for the PR
	// fingerprint check; nil unless WithReviewGateway. See review_gateway.go.
	// reviewGatewaySrc, when set, replaces it as what reviewGateway() returns
	// (test seam).
	reviewGW         *mcpgateway.DaemonGateway
	reviewGatewaySrc mcpgateway.GatewaySource
	// reviewAgentMCP is the catalog server the review agent's sandbox gateway
	// is minted over; empty means defaultReviewAgentMCP. Set by
	// WithReviewGateway (ReviewGatewayConfig.AgentServer).
	reviewAgentMCP string
	// reviewMCPc is the daemon's one MCP session (over reviewGateway()) used
	// by the PR fingerprint probe, created on first use; guarded by
	// reviewMCPMu. See review_mcp.go.
	reviewMCPMu sync.Mutex
	reviewMCPc  *reviewMCP
}

const (
	// maxPlanningRetries is how many consecutive non-productive planning
	// cycles (agent ran, project still status:ready) the daemon tolerates
	// before blocking the project. A hard launch failure (non-nil wait
	// error) blocks immediately and does not consume a retry.
	maxPlanningRetries = 3
	// maxProjectRetries is the same tolerance for the project agent: how many
	// consecutive cycles that left project.yaml unpopulated the daemon
	// tolerates before blocking (which summons the wolf). A hard launch
	// failure blocks immediately and does not consume a retry.
	maxProjectRetries = 3
	// planningBackoffStep / planningBackoffMax bound the delay inserted
	// before relaunching a planning agent after a non-productive cycle, so
	// even within the retry budget the daemon cannot spin.
	planningBackoffStep = 2 * time.Second
	planningBackoffMax  = 30 * time.Second

	// maxReviewFixCycles bounds consecutive PR-review fix cycles that never
	// converge (each flips reviewing→working without the PR coming back clean),
	// after which the project is blocked for the wolf. It counts fix churn, not
	// wall-clock or idle polls, so a long-lived PR being watched while quiet is
	// never penalised — see Daemon.reviewFixCycles.
	maxReviewFixCycles = 10
	// maxReviewErrors bounds consecutive review-agent crashes (its process
	// failed, usually a sandbox that couldn't be created) before the project is
	// blocked so the user is told the loop is stuck rather than retrying forever.
	maxReviewErrors = 5
)

// sessionEntry bundles a live agent.Session with the metadata its API
// session resource needs. Stored under Daemon.sessions and exposed via
// ListSessions.
//
// taskName is only set for task and commit agents — the other kinds
// (project, planning, wolf) don't operate on a single task. The TUI uses
// it to surface "what is this agent working on" in the sessions row.
type sessionEntry struct {
	sess      agent.Session
	kind      agent.Kind
	startedAt time.Time
	taskName  string
	// config is how the runner set the session up (harness, model, mounts,
	// MCP gateway), surfaced through SessionInfo. Zero for a session that runs
	// on the host.
	config runner.SessionConfig
}

// Option configures a Daemon at construction; pass any number to New.
type Option func(*Daemon)

// WithRunner makes the daemon dispatch real agent sessions via r.
func WithRunner(r *runner.Runner) Option {
	return func(d *Daemon) { d.runner = r }
}

// WithNotifier replaces the default Noop notifier. The wolf agent path uses
// this to alert the user that a project has been blocked.
func WithNotifier(n notify.Sender) Option {
	return func(d *Daemon) { d.notifier = n }
}

// WithScheduler enables cron-driven re-evaluation of projects. The daemon
// registers each project.yaml's cron field on observation; on firing it
// re-runs handleProject as if a fresh fsnotify event had arrived.
func WithScheduler(s *scheduler.Scheduler) Option {
	return func(d *Daemon) { d.scheduler = s }
}

// WithSessionIdleTimeout overrides how long a tracked session may go without
// ACP stream activity before the stranded-session reaper terminates it. A
// non-positive value leaves the default (defaultSessionIdleTimeout).
func WithSessionIdleTimeout(timeout time.Duration) Option {
	return func(d *Daemon) {
		if timeout > 0 {
			d.sessionIdleTimeout = timeout
		}
	}
}

// WithWorktreeSweepInterval overrides how often the reaper runs the worktree
// sweep (docs/explanation/parallel-task-worktrees.md W7). A non-positive value leaves the
// default (defaultWorktreeSweepInterval).
func WithWorktreeSweepInterval(every time.Duration) Option {
	return func(d *Daemon) {
		if every > 0 {
			d.worktreeSweepEvery = every
		}
	}
}

// WithMaxParallelTasks caps the task agents running at once across every
// project (`orch --max-parallel-tasks`, docs/explanation/parallel-task-worktrees.md S3).
// Commit, planning, review and wolf agents do not count. n <= 0 means no cap,
// the default.
func WithMaxParallelTasks(n int) Option {
	return func(d *Daemon) {
		if n > 0 {
			d.maxParallelTasks = n
		}
	}
}

// New returns a Daemon watching roots that logs to a (both required). It
// applies opts, then validates the workingman-agent scratch dir and the state
// file (both must lie outside every root). Nothing is watched or dispatched
// until Run.
func New(roots []string, a *audit.Logger, opts ...Option) (*Daemon, error) {
	if len(roots) == 0 {
		return nil, fmt.Errorf("daemon: at least one root is required")
	}
	if a == nil {
		return nil, fmt.Errorf("daemon: audit logger is required")
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("daemon: %w", err)
	}
	d := &Daemon{
		roots:              roots,
		audit:              a,
		watcher:            w,
		notifier:           notify.Noop{},
		sessions:           map[string]sessionEntry{},
		planningFailures:   map[string]int{},
		projectFailures:    map[string]int{},
		planningBusy:       map[string]bool{},
		planningOffered:    map[string][]string{},
		planningBefore:     map[string][]string{},
		planningPlanned:    map[string]map[string][]string{},
		cleanupInFlight:    map[string]bool{},
		reviewFixCycles:    map[string]int{},
		reviewErrors:       map[string]int{},
		reviewFinger:       map[string]reviewBaseline{},
		reviewBackoff:      map[string]int{},
		reviewPublish:      map[string][]PublishInfo{},
		dispatchChains:     map[string]chan struct{}{},
		projectRead:        map[string]os.FileInfo{},
		projectQueued:      map[string]queuedVersion{},
		projectStalled:     map[string]os.FileInfo{},
		commitBusy:         map[string]int{},
		commitTask:         map[string]string{},
		schedLocks:         map[string]*sync.Mutex{},
		worktreeLocks:      map[string]*sync.Mutex{},
		admitting:          map[string]map[string]bool{},
		taskTokens:         map[string]bool{},
		schedNotes:         map[string]*schedNote{},
		verifyChecks:       map[string]*VerifyChecks{},
		sweepKept:          map[string]string{},
		sessionIdleTimeout: defaultSessionIdleTimeout,
		clock:              time.Now,
		sleepCheckEvery:    cronSleepCheckEvery,
		powerCheckEvery:    defaultPowerCheckEvery,
	}
	d.snapshot.startedAt = time.Now()
	d.snapshot.pid = os.Getpid()
	d.snapshot.collector = newSnapshotCollector()
	d.apiFiles = newAPIFiles()
	d.tuiClients = newTUIRegistry(func() time.Time { return d.clock() }, d.audit.Log)
	d.snapshot.kick = make(chan struct{}, 1)
	for _, opt := range opts {
		opt(d)
	}
	if err := d.resolveWorkingman(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if err := d.resolveGithubIssue(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if err := d.resolveStepUp(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if err := d.resolveConcierge(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if err := d.resolvePrompts(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if err := d.resolveDeclaredKinds(); err != nil {
		w.Close()
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if d.cronStatePath != "" {
		if err := validateStateFile(d.cronStatePath, roots); err != nil {
			w.Close()
			return nil, fmt.Errorf("daemon: %w", err)
		}
	}
	hist, herr := loadCronState(d.cronStatePath)
	d.cronHistory = hist // usable (empty) even when the file was unreadable
	if herr != nil {
		a.Log("cron_state_load_error", "path", d.cronStatePath, "err", herr.Error())
	}
	if d.snapshot.path != "" {
		if err := validateStateFile(d.snapshot.path, roots); err != nil {
			w.Close()
			return nil, fmt.Errorf("daemon: %w", err)
		}
	}
	if d.snapshot.path != "" || d.events != nil {
		// Any audit line is a hint that state moved (session start/stop,
		// project/task transitions, failures); the snapshot loop and the
		// event publisher debounce the burst.
		a.OnLog(d.markSnapshotDirty)
	}
	return d, nil
}

// Run blocks until ctx is done. The watcher is closed before returning.
// Any sessions still running at shutdown are closed.
func (d *Daemon) Run(ctx context.Context) error {
	d.ctx = ctx
	defer d.shutdown()
	// Forget tracked interactive sessions whose sandbox was removed while the
	// daemon was down; in the background, as `sbx ls` can be slow.
	go d.pruneInteractive(ctx)
	// Pull the sandbox image now if sbx does not have it, rather than in the
	// first launch that needs it.
	if d.runner != nil {
		d.runner.PrewarmImages(ctx)
	}
	if err := d.gitPreflight(); err != nil {
		return err
	}
	if d.power != nil {
		// Synchronously first, so a daemon started on battery never dispatches.
		d.checkPower(ctx)
		go d.powerWatchLoop(ctx)
	}
	if d.scheduler != nil {
		// Before Start: count the ticks missed while the daemon was down. They
		// are recorded, never fired.
		d.detectMissedAtStartup()
		d.scheduler.Start()
		go d.sleepWatchLoop(ctx)
	}
	for _, r := range d.roots {
		// Before the watch is installed, so the renames aren't seen as events.
		migrated, err := project.MigrateLegacy(r)
		for _, p := range migrated {
			d.audit.Log("project_file_migrated", "path", p)
		}
		if err != nil {
			d.audit.Log("project_file_migrate_error", "root", r, "err", err.Error())
		}
		// Also before the watch: archives from before the daemon cleaned up
		// after itself left an empty <root>/<name>.backup behind.
		d.sweepDispatchBackupDirs(r)
		if err := d.addTree(r); err != nil {
			return fmt.Errorf("daemon: watch %s: %w", r, err)
		}
		d.audit.Log("watch_root", "path", r)
	}
	// Reconcile against on-disk sessions before startupScan: adopting any
	// still-running ACP session into d.sessions first means startupScan's
	// revisitProject calls see hasSession(key) == true and skip re-dispatching
	// a duplicate agent for a project a prior orch process already has a
	// live session for.
	d.reconcileSessions()
	// The workingman agent is supervised on its own goroutine, after the
	// reconcile above so a still-live one a prior orch left behind is adopted
	// rather than duplicated, and before the scan so a slow project dispatch
	// can't delay it (nor it them).
	d.beginWorkingmanAgent(ctx)
	d.beginStepUpAgent(ctx)
	d.beginGithubIssueAgent(ctx)
	d.beginConcierge(ctx)
	d.beginInboxNotify(ctx)
	d.beginSessionPrompts(ctx)
	d.beginPrompts(ctx)
	d.beginDeclaredKinds(ctx)
	d.beginPromptReload(ctx)
	// Off the startup path: minting can take a while (or fail and back off),
	// and nothing but the PR fingerprint check needs it.
	d.startReviewGateway(ctx)
	d.startupScan()
	d.launchSleepyHead()
	go d.reapLoop(ctx)
	go d.projectPollLoop(ctx)
	// After the scan, so the first request sees the projects; the API never
	// holds up the daemon. The event stream's first state is taken before
	// the listener opens, so the first client gets a full replay.
	d.startEvents(ctx)
	d.startAPI()
	if d.snapshot.path != "" {
		// Publish immediately so a reader never sees a stale file from a
		// previous run once we're up, then keep it fresh.
		if err := d.writeSnapshot(true); err != nil {
			d.logSnapshotError(err)
		}
		go d.snapshotLoop(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-d.watcher.Events:
			if !ok {
				return nil
			}
			if d.dropEvent != nil && d.dropEvent(ev) {
				continue
			}
			// Ordering guarantee: events are dispatched concurrently across
			// directories, but two events for the same directory (e.g. two
			// rapid-fire writes to one project's project.yaml) still run in
			// the order they were received here. See dispatchEvent.
			d.dispatchEvent(ev)
		case err, ok := <-d.watcher.Errors:
			if !ok {
				return nil
			}
			d.audit.Log("watcher_error", "err", err.Error())
		}
	}
}

// dispatchEvent runs d.handle(ev) on its own goroutine so that a slow
// dispatch for one project (typically workspace provisioning blocking inside
// runner.Runner.Start) cannot delay the Run() loop from picking up the next
// fsnotify event for an unrelated project.
//
// Ordering within a single project is preserved by chaining: events are
// keyed by their containing directory, and each event waits for the
// previously-chained event for that same key to finish before it runs. Events
// under different directories share no chain and so proceed in parallel.
func (d *Daemon) dispatchEvent(ev fsnotify.Event) {
	if (filepath.Base(ev.Name) == project.FileName || isIntakeFile(ev.Name)) && (ev.Op.Has(fsnotify.Write) || ev.Op.Has(fsnotify.Create)) {
		d.noteProjectQueued(ev.Name)
	}
	d.chain(filepath.Dir(ev.Name), func() { d.handle(ev) })
}

// chain runs fn on a goroutine of its own, as a handler (beginHandler), once
// everything chained before it under key has finished (see dispatchEvent).
func (d *Daemon) chain(key string, fn func()) {
	d.dispatchMu.Lock()
	prev := d.dispatchChains[key]
	done := make(chan struct{})
	d.dispatchChains[key] = done
	d.dispatchMu.Unlock()

	go func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		if d.beginHandler() {
			fn()
			d.handlers.Done()
		}
		// Drop the chain entry if nothing newer has queued behind us, so a
		// project that goes quiet doesn't leave its key pinned in the map
		// forever.
		d.dispatchMu.Lock()
		if d.dispatchChains[key] == done {
			delete(d.dispatchChains, key)
		}
		d.dispatchMu.Unlock()
	}()
}

// shutdown runs when ctx is cancelled — a normal orch exit/restart as well as
// a crash-adjacent path. It must NOT tear down ACP-backed sessions: an
// acp-wrapper process is meant to keep running (and its sandbox with it) so a
// future orch process can reconnect over the session's socket. Only sessions
// that aren't ACP-backed (the legacy terminal-tab + `sbx exec` path, and interactive
// project/wolf agents) are actually closed here — detachable ones are simply
// dropped from local tracking, exactly like a deliberate detach.
func (d *Daemon) shutdown() {
	defer d.writeFinalSnapshot()
	d.stopAPI()
	d.watcher.Close()
	// d.ctx is done, so a launch a handler still attempts fails fast.
	d.endHandlers()
	// The MCP session lives on the review gateway: end it first.
	d.closeReviewMCP()
	if d.reviewGW != nil {
		d.reviewGW.Close()
	}
	if d.scheduler != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.scheduler.Stop(stopCtx)
	}
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for key, entry := range d.sessions {
		if d.detachable(entry.kind) {
			d.audit.Log("session_detached", "key", key, "kind", entry.kind.String())
			delete(d.sessions, key)
			continue
		}
		if err := entry.sess.Close(); err != nil {
			d.audit.Log("session_close_error", "key", key, "err", err.Error())
		}
		delete(d.sessions, key)
	}
}

// detachable reports whether a session of this kind should survive an orch
// shutdown/restart rather than being closed: exactly the ACP-backed kinds
// (project, planning, task, commit, review, archive, and the wolf unless it
// runs on the host via WolfOnHost), which run as a standalone acp-wrapper host
// process the daemon does not need to keep alive to keep running. A
// --wolf-host wolf and the legacy terminal-tab path (no AcpLauncher configured) are
// unaffected — those sessions are still closed on shutdown as before.
//
// The workingman, Step-Up, GitHub-issue and sleepy-head agents are the exceptions among the
// ACP kinds: they are owned by the daemon (mounts derived from this run's
// state) rather than by any project, so they stop with the daemon and the next
// boot starts a fresh one — for sleepy-head, only if something is still behind.
// (reconcileSessions still adopts a live one a daemon that died without
// closing it left behind, so no second wrapper starts beside it.)
func (d *Daemon) detachable(kind agent.Kind) bool {
	if kind == agent.WorkingmanAgent || kind == agent.SleepyHeadAgent || kind == agent.StepUpAgent || kind == agent.GithubIssueAgent {
		return false
	}
	return d.runner != nil && d.runner.UsesACP(kind)
}

// trackSession registers sess under key and spawns a goroutine that waits for
// it to exit, removes it from the map, and (if non-nil) invokes onEnd. The
// onEnd callback runs *after* the map entry is cleared, so it is free to
// launch the next agent for the same key — task→commit and commit→next-task
// transitions are chained this way.
//
// kind is stored alongside the session so ListSessions can surface it to
// API clients without consulting the runner Plan.
//
// Returns false if a session is already running for key (caller should treat
// the new launch as a duplicate).
//
// onEnd receives the session's wait error: nil on a clean exit, or the
// underlying process's exit error when the agent (or the acp-wrapper hosting
// it) terminated abnormally. Callers that can recover from a failed launch —
// notably the planning agent — inspect it; the others ignore it.
func (d *Daemon) trackSession(key string, sess agent.Session, kind agent.Kind, taskName string, onEnd func(error)) bool {
	return d.trackConfiguredSession(key, sess, kind, taskName, runner.SessionConfig{}, onEnd)
}

// trackConfiguredSession is trackSession for a session whose launch config is
// known; cfg is stored with the entry so ListSessions can surface it.
func (d *Daemon) trackConfiguredSession(key string, sess agent.Session, kind agent.Kind, taskName string, cfg runner.SessionConfig, onEnd func(error)) bool {
	d.sessionsMu.Lock()
	if _, ok := d.sessions[key]; ok {
		d.sessionsMu.Unlock()
		return false
	}
	d.sessions[key] = sessionEntry{
		sess:      sess,
		kind:      kind,
		startedAt: time.Now(),
		taskName:  taskName,
		config:    cfg,
	}
	d.sessionsMu.Unlock()
	d.markSnapshotDirty()
	// Clients attached over the API may never open it: give it its opening prompt.
	d.primeSession(key, sess, kind)

	// Detachable (ACP-backed) sessions must not be waited on under d.ctx:
	// processSession.Wait itself closes the session (SIGTERM) the moment its
	// ctx is cancelled, so feeding it the daemon's shutdown ctx would tear
	// down the very acp-wrapper a restart is supposed to leave running —
	// regardless of what shutdown()'s own loop does. Waiting under
	// context.Background() instead means this goroutine only ends when the
	// process actually exits; it is abandoned harmlessly when the daemon's
	// own process later exits.
	waitCtx := d.ctx
	if d.detachable(kind) {
		waitCtx = context.Background()
	}

	go func() {
		waitErr := sess.Wait(waitCtx)
		d.sessionsMu.Lock()
		delete(d.sessions, key)
		d.sessionsMu.Unlock()
		fields := []string{"key", key, "name", sess.Name()}
		if waitErr != nil {
			fields = append(fields, "err", waitErr.Error())
		}
		d.audit.Log("session_ended", fields...)
		d.markSnapshotDirty()
		if onEnd == nil {
			return
		}
		// Skip onEnd when the daemon is shutting down. handleProject (used
		// as onEnd by project-root agents) would otherwise re-dispatch
		// against the still-on-disk state and cascade — every shutdown
		// session-close spawns another launch, which is then immediately
		// closed too, and so on until the test framework times out.
		select {
		case <-d.ctx.Done():
			return
		default:
		}
		if !d.beginHandler() {
			return
		}
		defer d.handlers.Done()
		onEnd(waitErr)
		if d.sessionEndDone != nil {
			d.sessionEndDone(key)
		}
	}()
	return true
}

// beginHandler registers an asynchronous handler about to run; it reports
// false, and the handler must not run, once shutdown has begun. A handler
// that gets true calls d.handlers.Done when it finishes.
func (d *Daemon) beginHandler() bool {
	d.handlersMu.Lock()
	defer d.handlersMu.Unlock()
	if d.handlersClosing {
		return false
	}
	d.handlers.Add(1)
	return true
}

// endHandlers stops new handlers from starting and waits for the running
// ones to finish.
func (d *Daemon) endHandlers() {
	d.handlersMu.Lock()
	d.handlersClosing = true
	d.handlersMu.Unlock()
	d.handlers.Wait()
}

func (d *Daemon) hasSession(key string) bool {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	_, ok := d.sessions[key]
	return ok
}

// sessionKind returns the kind of the session tracked under key, and whether
// there is one.
func (d *Daemon) sessionKind(key string) (agent.Kind, bool) {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	e, ok := d.sessions[key]
	return e.kind, ok
}
