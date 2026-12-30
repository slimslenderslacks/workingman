package daemon

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// SnapshotVersion is the schema version stamped into every Snapshot. Bump it
// on any breaking change to the JSON shape (renamed/removed/retyped fields);
// additive fields don't require a bump. Documented in docs/reference/state-snapshot.md.
const SnapshotVersion = 1

// Snapshot source values.
const (
	// SnapshotSourceDaemon marks a snapshot built inside a running daemon: it
	// carries the in-memory state (live sessions, failure counters, ...).
	SnapshotSourceDaemon = "daemon"
	// SnapshotSourceOffline marks a snapshot built by reading the roots (and
	// the on-disk ACP session dirs and audit log) directly, with no daemon.
	SnapshotSourceOffline = "offline"
)

// Daemon lifecycle states reported in DaemonInfo.State.
const (
	DaemonStateRunning = "running"
	DaemonStateStopped = "stopped"
)

// defaultAuditEvents is how many trailing audit events a snapshot carries
// unless configured otherwise.
const defaultAuditEvents = 50

// maxDescriptionLen caps the project description copied into a snapshot; the
// full text lives in project.yaml, which the reader can open itself.
const maxDescriptionLen = 400

// Snapshot is the JSON-serializable picture of the daemon's runtime state that
// an external agent — which can read the orch roots, the audit log and the ACP
// session dirs but cannot see the daemon's memory — consumes. The daemon
// rewrites it atomically to the --state-file; `orch status --json` prints the
// same document. See docs/reference/state-snapshot.md for the field-by-field schema.
//
// Every string in a Snapshot has passed through audit.Redact.
type Snapshot struct {
	Version     int       `json:"version"`
	GeneratedAt time.Time `json:"generated_at"`
	// Source is SnapshotSourceDaemon or SnapshotSourceOffline.
	Source string `json:"source"`
	// LiveStateAvailable is true only for daemon-sourced snapshots. When false,
	// Sessions holds ACP sessions discovered on disk (not the daemon's live
	// tracking) and the per-project Live blocks are absent.
	LiveStateAvailable bool `json:"live_state_available"`
	// Notes carries human-readable caveats (e.g. why live state is missing).
	Notes []string `json:"notes,omitempty"`

	Daemon   *DaemonInfo       `json:"daemon,omitempty"`
	Roots    []string          `json:"roots"`
	Projects []ProjectSnapshot `json:"projects"`
	Sessions []SessionSnapshot `json:"sessions"`
	// InteractiveSessions lists the agents opened in terminal tabs
	// (`:session`, concierge sandboxes), running or exited. Daemon-sourced
	// snapshots only; omitted when there are none.
	InteractiveSessions []InteractiveSession `json:"interactive_sessions,omitempty"`
	// Terminal is the terminal the daemon last resolved for a tab, and from
	// which source. Daemon-sourced snapshots only; omitted until the daemon
	// first opens (or focuses) a tab.
	Terminal    *TerminalSnapshot `json:"terminal,omitempty"`
	AuditEvents []AuditEvent      `json:"audit_events"`
}

// TerminalSnapshot is the outcome of the daemon's last terminal resolution
// for a tab (Daemon.ResolveTerminal).
type TerminalSnapshot struct {
	// Name is the terminal's settings name (ghostty, wezterm, kitty, rex);
	// empty when the resolution failed.
	Name string `json:"name,omitempty"`
	// Source is where it came from: "tui" (reported by the attached TUI),
	// "env" (the daemon's own environment) or "settings" (settings.yaml).
	Source string `json:"source,omitempty"`
	// Error is why no terminal could be resolved; empty on success.
	Error      string    `json:"error,omitempty"`
	ResolvedAt time.Time `json:"resolved_at"`
}

// DaemonInfo describes the daemon process that produced (or last produced) a
// snapshot, including the flags that shape its behaviour.
type DaemonInfo struct {
	// State is DaemonStateRunning, or DaemonStateStopped for the final
	// snapshot a cleanly-exiting daemon leaves behind.
	State            string    `json:"state"`
	PID              int       `json:"pid"`
	StartedAt        time.Time `json:"started_at"`
	WorkspaceManager string    `json:"workspace_manager,omitempty"`
	AcpKit           string    `json:"acp_kit,omitempty"`
	// AcpImage lists the harness registry entries that have an image, in
	// registry order (claude-acp, codex-acp, then the harnesses file's),
	// each with its image (agent-extensibility.md I.2). Display only: what a
	// session ran under is its resolved_harness.
	AcpImage     HarnessImages `json:"acp_image,omitempty"`
	AcpWrapper   string        `json:"acp_wrapper,omitempty"`
	ExtraCACerts string        `json:"extra_ca_certs,omitempty"`
	SessionsRoot string        `json:"sessions_root,omitempty"`
	AuditLog     string        `json:"audit_log,omitempty"`
	StateFile    string        `json:"state_file,omitempty"`
	Roots        []string      `json:"roots"`
}

// HarnessImage is one harness registry entry in DaemonInfo.AcpImage.
type HarnessImage struct {
	Name  string `json:"name"`
	Agent string `json:"agent,omitempty"`
	Image string `json:"image"`
	Kit   string `json:"kit,omitempty"`
}

// HarnessImages is DaemonInfo.AcpImage. It also reads the single image
// string a daemon from before the harness registry wrote, as the claude-acp
// entry.
type HarnessImages []HarnessImage

// UnmarshalJSON reads a list of entries, or a legacy image string.
func (l *HarnessImages) UnmarshalJSON(data []byte) error {
	var image string
	if err := json.Unmarshal(data, &image); err == nil {
		*l = nil
		if image != "" {
			*l = HarnessImages{{Name: task.HarnessDefault, Image: image}}
		}
		return nil
	}
	var entries []HarnessImage
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	*l = entries
	return nil
}

// Image is the image of the entry called name, "" when there is none.
func (l HarnessImages) Image(name string) string {
	for _, e := range l {
		if e.Name == name {
			return e.Image
		}
	}
	return ""
}

// String is the list as name=image pairs, for orch status.
func (l HarnessImages) String() string {
	parts := make([]string, len(l))
	for i, e := range l {
		parts[i] = e.Name + "=" + e.Image
	}
	return strings.Join(parts, " ")
}

// ProjectSnapshot is one work stream (one project.yaml under a root).
type ProjectSnapshot struct {
	// WorkStream is the basename of the directory holding project.yaml — the
	// identifier the TUI and sandbox names use.
	WorkStream    string `json:"work_stream"`
	Path          string `json:"path"`
	Status        string `json:"status"`
	BlockedReason string `json:"blocked_reason,omitempty"`
	Branch        string `json:"branch,omitempty"`
	Description   string `json:"description,omitempty"`
	// LoadError is set (and most other fields are empty) when project.yaml
	// exists but could not be parsed.
	LoadError string `json:"load_error,omitempty"`

	Review     bool `json:"review"`
	ReviewNow  bool `json:"review_now"`
	MergeNow   bool `json:"merge_now"`
	Cleanup    bool `json:"cleanup"`
	Archive    bool `json:"archive"`
	Replan     bool `json:"replan"`
	WatchingPR bool `json:"watching_pr"`
	// Hidden mirrors `hide:` — the work stream is filtered out of the TUI's
	// gallery. Display only; it changes nothing about dispatch, and it is
	// reported here so a snapshot reader doesn't conclude a stream is missing
	// when it is merely not on screen.
	Hidden bool `json:"hidden"`

	Cron       string `json:"cron,omitempty"`
	CronActive bool   `json:"cron_active"`

	PullRequests []PullRequestSummary `json:"pull_requests"`

	// MaxParallelTasks is the effective per-project task limit
	// (project.MaxParallel): 5 unless max_parallel_tasks sets it.
	MaxParallelTasks int `json:"max_parallel_tasks"`
	// Parallelism explains, for display, how many tasks may run at once and
	// why it may be fewer (taskgraph.ParallelismNote), e.g.
	// "max_parallel_tasks=1 (default): tasks run one at a time". Omitted when
	// project.yaml does not load. It changes nothing about scheduling.
	Parallelism string `json:"parallelism,omitempty"`
	// CommitQueue lists the tasks waiting to be integrated onto the shared
	// branch, head first (taskgraph.Queued): derived from the task files, so
	// an offline snapshot has it too. The head is the one integrating when
	// live.integrating names it.
	CommitQueue []string `json:"commit_queue"`
	// TaskGates is the project's pipeline.task_gates (project.TaskGates): the
	// gate kinds a success task must pass, in order, before it joins
	// CommitQueue (docs/proposals/agent-extensibility.md M.3). Omitted when
	// the project declares none.
	TaskGates []string `json:"task_gates,omitempty"`
	// VerifyChecks counts the pre-integration build check outcomes since the
	// daemon started (docs/explanation/parallel-task-worktrees.md R1). Daemon snapshots
	// only, and only for a project that sets `verify:`.
	VerifyChecks *VerifyChecks `json:"verify_checks,omitempty"`

	// TaskCounts has an entry for every task status (zero included) so a
	// reader never has to guess whether a missing key means zero.
	TaskCounts map[string]int `json:"task_counts"`
	TaskTotal  int            `json:"task_total"`
	Tasks      []TaskSnapshot `json:"tasks"`

	UpdatedAt time.Time `json:"updated_at,omitempty"`

	// hasVerify records that the project sets `verify:`, so a daemon
	// snapshot reports VerifyChecks for it.
	hasVerify bool

	// Live is the daemon's in-memory view of this project; nil in an offline
	// snapshot.
	Live *ProjectLive `json:"live,omitempty"`
}

// PullRequestSummary is the review agent's recorded state of one PR.
type PullRequestSummary struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
	State  string `json:"state,omitempty"`
}

// VerifyChecks counts a project's pre-integration build checks (R1): Run is
// every check that ran, Failed the ones of those that failed, Skipped the
// integrations that could have needed one but did not run it (the fast path,
// or a docs-only diff).
type VerifyChecks struct {
	Run     int `json:"run"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// TaskSnapshot is one task of a project.
type TaskSnapshot struct {
	Name          string   `json:"name"`
	Status        string   `json:"status"`
	Attempts      int      `json:"attempts"`
	FailureReason string   `json:"failure_reason,omitempty"`
	BlockedReason string   `json:"blocked_reason,omitempty"`
	DependsOn     []string `json:"depends_on"`

	// Touches and Areas are the planner's independence hints, as on disk.
	// Touches keeps the absent/empty distinction: omitted when the task has
	// none, [] when it declares that it touches nothing.
	Touches *[]string `json:"touches,omitempty"`
	Areas   []string  `json:"areas,omitempty"`
	// Exclusive is true for a task with no hints at all, which never runs
	// beside another task (task.Exclusive).
	Exclusive bool `json:"exclusive"`
	// ExclusiveReason says why scheduling runs the task alone
	// (taskgraph.ExclusiveReason): "no touches or areas hints", or
	// "invalid hint: ..." for a hint scheduling ignores (Exclusive is false
	// for that one, as it reports the file). Omitted otherwise.
	ExclusiveReason string `json:"exclusive_reason,omitempty"`
	// Worktree, TaskBranch and Base locate a task's own worktree, branch and
	// the shared tips it was cut from or last rebased onto. Omitted for a
	// task on the legacy path (and after its worktree is cleaned up).
	Worktree   string       `json:"worktree,omitempty"`
	TaskBranch string       `json:"task_branch,omitempty"`
	Base       []RepoCommit `json:"base,omitempty"`
	// SucceededAt is when the daemon first saw the task at success (it orders
	// the commit queue); CompletedAt when it saw it committed.
	SucceededAt *time.Time `json:"succeeded_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// QueuePosition is the task's 1-based place in the project's
	// commit_queue; omitted when it is not queued.
	QueuePosition int `json:"queue_position,omitempty"`
	// WaitingOn names the task's dependencies that are at success: done, but
	// not integrated yet, so this task cannot start until they land.
	WaitingOn []string `json:"waiting_on,omitempty"`
	// Integration is the latest failed attempt to land the task (a conflict,
	// a failed build check, a transient error or a partial publish).
	Integration *IntegrationSnapshot `json:"integration,omitempty"`
	// Gates is the task's `gates:` block: where it stands at each of its
	// project's task gates (docs/proposals/agent-extensibility.md M.3), in run
	// order. A failed gate's findings stay in the task file (the API's task
	// view carries them); the snapshot keeps the one-line summary.
	Gates []GateSnapshot `json:"gates,omitempty"`

	// path is the task file, which the API reads for the fields a snapshot
	// leaves out (task filenames may carry sort prefixes, so it cannot be
	// rebuilt from Name).
	path string
}

// RepoCommit is one repo's commit: a task's base, or a shared tip.
type RepoCommit struct {
	Repo string `json:"repo"`
	Hash string `json:"hash"`
}

// IntegrationSnapshot is the part of a task's integration: block a reader
// needs to see why it has not landed (I4).
type IntegrationSnapshot struct {
	Result   string   `json:"result"`
	Repo     string   `json:"repo,omitempty"`
	Files    []string `json:"files,omitempty"`
	Attempts int      `json:"attempts,omitempty"`
	Landed   []string `json:"landed,omitempty"`
}

// GateSnapshot is one entry of a task's gates: block.
type GateSnapshot struct {
	Kind   string `json:"kind"`
	Result string `json:"result"`
	// Prompt is the template_version the gate ran with.
	Prompt  string     `json:"prompt,omitempty"`
	At      *time.Time `json:"at,omitempty"`
	Summary string     `json:"summary,omitempty"`
}

// gateSnapshots copies a task's gates: block, nil when it has none.
func gateSnapshots(gs []task.Gate) []GateSnapshot {
	if len(gs) == 0 {
		return nil
	}
	out := make([]GateSnapshot, len(gs))
	for i, g := range gs {
		out[i] = GateSnapshot{Kind: g.Kind, Result: string(g.Result), Prompt: g.Prompt, At: utcTime(g.At), Summary: g.Summary}
	}
	return out
}

// ProjectLive is the slice of a project's state that exists only in daemon
// memory.
type ProjectLive struct {
	// Sessions lists the agent kinds currently running for this project
	// (e.g. ["task", "wolf"]).
	Sessions []string `json:"sessions"`
	// RunningTasks names the tasks a task agent is working on, sorted. Use
	// it, not Sessions, to see which tasks run: Sessions repeats a kind.
	RunningTasks []string `json:"running_tasks"`
	// Integrating names the task whose commit agent is running, if any.
	Integrating string `json:"integrating,omitempty"`
	// CommitReserved is true from a commit agent's launch until the daemon
	// has finished routing its outcome, which is longer than the session. A
	// wolf must not commit on the shared branch while it, or Integrating, is
	// set (docs/explanation/parallel-task-worktrees.md X3).
	CommitReserved bool `json:"commit_reserved"`
	// WolfInFlight is true while the project's wolf agent is running.
	WolfInFlight bool `json:"wolf_in_flight"`
	// CleanupInFlight is true from the archive agent's dispatch until its
	// `cleanup: true` request flag has been cleared.
	CleanupInFlight bool `json:"cleanup_in_flight"`
	// ReviewAgentInFlight is true while a review agent run is active.
	ReviewAgentInFlight bool `json:"review_agent_in_flight"`
	// MergeAgentInFlight is true while a merge agent run is active (it may be
	// waiting on the operator's answer).
	MergeAgentInFlight bool `json:"merge_agent_in_flight"`
	// Failure counters (consecutive, reset on progress).
	PlanningFailures int `json:"planning_failures"`
	ProjectFailures  int `json:"project_failures"`
	ReviewFixCycles  int `json:"review_fix_cycles"`
	ReviewErrors     int `json:"review_errors"`
	// ReviewPoll is the PR poll state; nil when no poll is armed.
	ReviewPoll *ReviewPollInfo `json:"review_poll,omitempty"`
	// MergePoll is the upstream-merge poll state; nil when the poll has
	// never run and is not armed.
	MergePoll *MergePollInfo `json:"merge_poll,omitempty"`
	// CronSchedule is the cron spec registered with the scheduler, if any.
	CronSchedule string `json:"cron_schedule,omitempty"`
	// Deferred says why ready tasks were not started on the project's last
	// scheduling pass; absent when nothing was held back.
	Deferred *DeferredInfo `json:"deferred,omitempty"`
}

// MergePollInfo is the state of a project's merge poll (the upstream-merge
// check; see mergePollState).
type MergePollInfo struct {
	// LastRun is when the poll last ran; absent before its first run (since
	// the daemon started).
	LastRun *time.Time `json:"last_run,omitempty"`
	// Trigger is why it last ran: "scheduled" or "manual" (a `merge_now`
	// request).
	Trigger string `json:"trigger,omitempty"`
	// Result is its outcome: "launched", "up-to-date", "skipped:<reason>" or
	// "error:<message>".
	Result string `json:"result,omitempty"`
	// NextRun is the next scheduled run; absent when the poll is not armed.
	NextRun *time.Time `json:"next_run,omitempty"`
}

// ReviewPollInfo is the state of a project's #review poll.
type ReviewPollInfo struct {
	// Schedule is the currently registered poll spec (e.g. "@every 15m").
	Schedule string `json:"schedule"`
	// BackoffIndex is the rung on the adaptive cadence ladder (0 = fastest,
	// 2m doubling to a 1h cap). It steps up on every tick that shows no change —
	// quiet ticks, and unverified ticks (MCP fingerprint unavailable) that still
	// ran the agent — and resets to 0 on a detected change or a `:review` kick.
	BackoffIndex int `json:"backoff_index"`
	// HasBaseline is true once a PR fingerprint baseline exists: recorded after
	// a clean reconcile (from the MCP probe, else the agent-recorded
	// fingerprint), or seeded from project.yaml after a restart. Without one,
	// no tick can be recognised as quiet.
	HasBaseline bool `json:"has_baseline"`
	// BaselineSource is where the baseline came from: "mcp" (the daemon's
	// GitHub MCP probe) or "agent" (the fingerprint the review agent recorded
	// in project.yaml). Empty without a baseline.
	BaselineSource string `json:"baseline_source,omitempty"`
	// LastPublish is what the daemon's publish before the last review-agent
	// launch did, one entry per repo; absent before the first one. A review
	// agent only runs once every committed task is on the remote.
	LastPublish []PublishInfo `json:"last_publish,omitempty"`
}

// PublishInfo is one repo's outcome of the daemon's pre-review publish.
type PublishInfo struct {
	// Repo is the repo's directory in the workspace.
	Repo string `json:"repo"`
	// SHA is the local branch tip, now verified on the remote.
	SHA string `json:"sha"`
	// State is "created" or "fast-forwarded" when it was pushed, "in-sync"
	// when the remote already had it.
	State string `json:"state"`
	// At is when the publish finished.
	At time.Time `json:"at"`
}

// SessionSnapshot is one agent session.
type SessionSnapshot struct {
	// Key is the daemon's session-map key: the project.yaml path, with a
	// "#planning"/"#wolf"/"#archive" suffix for those kinds, or a fixed name
	// for the daemon-owned workingman and sleepy-head agents. The project,
	// task, commit and review agents share the bare path today; match the
	// path as a prefix rather than exactly to stay correct once task and
	// commit agents get "#task:<name>" / "#commit" keys. Empty for
	// disk-sourced sessions in an offline snapshot.
	Key         string `json:"key,omitempty"`
	Kind        string `json:"kind"`
	WorkStream  string `json:"work_stream,omitempty"`
	ProjectPath string `json:"project_path,omitempty"`
	Task        string `json:"task,omitempty"`
	// Worktree is a task agent's working directory when it runs in its own
	// task worktree, so a reader can open the right checkout.
	Worktree string `json:"worktree,omitempty"`
	// StartedAt is when the daemon began tracking the session (or, for a
	// disk-sourced session, the session dir's created_at).
	StartedAt   time.Time `json:"started_at"`
	Interactive bool      `json:"interactive"`
	// Source is "daemon" (live tracking) or "disk" (ACP session.json).
	Source      string `json:"source"`
	SandboxName string `json:"sandbox_name,omitempty"`
	// PromptVersion is the short template version of the instructions the
	// session was sent: from the launch for a live session, from session.json
	// for a disk-sourced one (docs/proposals/agent-extensibility.md X.4).
	PromptVersion string `json:"prompt_version,omitempty"`
	// PromptCustom marks a session whose prompt is not embedded-only: at
	// least one of its templates came from a --prompts-dir layer (proposal
	// R, "custom prompt"). It is false when the sources are unknown: a
	// disk-sourced session in an offline snapshot, or a version missing from
	// the prompt history.
	PromptCustom bool `json:"prompt_custom,omitempty"`
	// TabName is the terminal-tab session name for non-ACP sessions (the
	// --wolf-host wolf, the legacy no-ACP path).
	TabName string `json:"tab_name,omitempty"`
	// ACP is set for sessions backed by an acp-wrapper.
	ACP *ACPInfo `json:"acp,omitempty"`
	// Stalled is true while the daemon holds the session open after a turn
	// that ended in an auth/API error, waiting for a resume turn (stall.go).
	// StalledReason is the error's category ("auth", "rate_limit",
	// "overloaded", "api_error") and StalledError its text; StalledAt is
	// when the turn failed and StalledUntil when the hold expires.
	Stalled       bool       `json:"stalled"`
	StalledReason string     `json:"stalled_reason,omitempty"`
	StalledError  string     `json:"stalled_error,omitempty"`
	StalledAt     *time.Time `json:"stalled_at,omitempty"`
	StalledUntil  *time.Time `json:"stalled_until,omitempty"`
}

// markStalled fills in s's stalled fields from info.
func (s *SessionSnapshot) markStalled(info StallInfo) {
	at, until := info.At.UTC(), info.Until.UTC()
	s.Stalled = true
	s.StalledReason = info.Reason
	s.StalledError = info.Err
	s.StalledAt = &at
	s.StalledUntil = &until
}

// ACPInfo locates an ACP session's on-disk presence.
type ACPInfo struct {
	SessionID  string `json:"session_id"`
	SessionDir string `json:"session_dir"`
	SocketPath string `json:"socket_path"`
	// Status is the session.json status ("starting", "running", ...) when the
	// record could be read.
	Status string `json:"status,omitempty"`
}

// AuditEvent is one parsed audit-log line.
type AuditEvent struct {
	Time   time.Time         `json:"time"`
	Event  string            `json:"event"`
	Fields map[string]string `json:"fields,omitempty"`
}

// ---------------------------------------------------------------------------
// Collection
// ---------------------------------------------------------------------------

// snapshotCollector walks roots and builds ProjectSnapshots, caching each
// project's result keyed by a cheap stat signature of its files so an idle
// tick re-parses nothing.
type snapshotCollector struct {
	mu    sync.Mutex
	cache map[string]cachedProject
}

type cachedProject struct {
	sig  string
	snap ProjectSnapshot
}

func newSnapshotCollector() *snapshotCollector {
	return &snapshotCollector{cache: map[string]cachedProject{}}
}

// projects returns a snapshot of every project.yaml under roots, sorted by
// path. Projects whose files are unchanged since the last call are served from
// the cache (the returned values are deep-copied, so callers may attach Live).
func (c *snapshotCollector) projects(roots []string) []ProjectSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	seen := map[string]struct{}{}
	var out []ProjectSnapshot
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				if entry != nil && entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() || entry.Name() != project.FileName {
				return nil
			}
			if _, dup := seen[p]; dup {
				return nil
			}
			seen[p] = struct{}{}
			out = append(out, c.project(p))
			return nil
		})
	}
	for p := range c.cache {
		if _, ok := seen[p]; !ok {
			delete(c.cache, p) // project dir removed/archived
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (c *snapshotCollector) project(path string) ProjectSnapshot {
	tasksDir := filepath.Join(filepath.Dir(path), "tasks")
	sig := projectSignature(path, tasksDir)
	if cp, ok := c.cache[path]; ok && cp.sig == sig {
		return cloneProjectSnapshot(cp.snap)
	}
	snap := loadProjectSnapshot(path, tasksDir)
	redactStrings(&snap)
	c.cache[path] = cachedProject{sig: sig, snap: snap}
	return cloneProjectSnapshot(snap)
}

// projectSignature fingerprints a project's inputs from stat data alone:
// mtime+size of project.yaml and of every tasks/*.yaml.
func projectSignature(projectPath, tasksDir string) string {
	var b strings.Builder
	statSig(&b, projectPath)
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return b.String()
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		b.WriteByte('|')
		b.WriteString(e.Name())
		statSig(&b, filepath.Join(tasksDir, e.Name()))
	}
	return b.String()
}

func statSig(b *strings.Builder, path string) {
	info, err := os.Stat(path)
	if err != nil {
		b.WriteString(":missing")
		return
	}
	b.WriteString(":")
	b.WriteString(info.ModTime().UTC().Format(time.RFC3339Nano))
	b.WriteString(":")
	b.WriteString(strconv.FormatInt(info.Size(), 10))
}

// allTaskStatuses lists every task status, so TaskCounts always has a key for
// each.
var allTaskStatuses = []task.Status{
	task.StatusReady, task.StatusRunning, task.StatusSuccess,
	task.StatusFailed, task.StatusBlocked, task.StatusCommitted,
}

func loadProjectSnapshot(path, tasksDir string) ProjectSnapshot {
	snap := ProjectSnapshot{
		WorkStream:   filepath.Base(filepath.Dir(path)),
		Path:         path,
		PullRequests: []PullRequestSummary{},
		TaskCounts:   map[string]int{},
		Tasks:        []TaskSnapshot{},
		CommitQueue:  []string{},
	}
	for _, s := range allTaskStatuses {
		snap.TaskCounts[string(s)] = 0
	}
	if info, err := os.Stat(path); err == nil {
		snap.UpdatedAt = info.ModTime().UTC()
	}

	p, err := project.Load(path)
	if err != nil {
		snap.LoadError = err.Error()
		return snap
	}
	snap.Status = string(p.Status)
	snap.BlockedReason = p.BlockedReason
	snap.Branch = p.Branch
	snap.Description = truncate(strings.TrimSpace(p.Description), maxDescriptionLen)
	snap.Review = p.Review
	snap.ReviewNow = p.ReviewNow
	snap.MergeNow = p.MergeNow
	snap.Cleanup = p.Cleanup
	snap.Archive = p.Archive
	snap.Replan = p.Replan
	snap.Hidden = p.Hide
	snap.WatchingPR = p.Status == project.StatusIdle && p.WatchingPR()
	snap.Cron = p.Cron
	snap.CronActive = p.Cron != "" && !p.CronExpired()
	snap.MaxParallelTasks = p.MaxParallel()
	snap.hasVerify = p.Verify != ""
	snap.TaskGates = p.TaskGates()
	for _, pr := range p.PullRequests {
		snap.PullRequests = append(snap.PullRequests, PullRequestSummary{
			Repo: pr.Repo, Number: pr.Number, URL: pr.URL, State: pr.State,
		})
	}

	// Load tasks file-by-file rather than through taskgraph.Load: that loader
	// is strict (one bad file fails the whole graph), which is right for
	// dispatch but wrong for a status report. Mirrors the TUI's tasksFor. A
	// pending seed not yet named by planning appears under its filename stem.
	tasks := loadTasksLenient(tasksDir)
	snap.Parallelism = taskgraph.ParallelismNote(p.MaxParallelTasks, tasks)
	queuePos := map[string]int{}
	for i, t := range taskgraph.Queued(tasks, snap.TaskGates...) {
		snap.CommitQueue = append(snap.CommitQueue, t.Name)
		queuePos[t.Name] = i + 1
	}
	for _, t := range tasks {
		snap.TaskCounts[string(t.Status)]++
		snap.TaskTotal++
		ts := TaskSnapshot{
			Name:            t.Name,
			Status:          string(t.Status),
			Attempts:        t.Attempts,
			FailureReason:   t.FailureReason,
			BlockedReason:   t.BlockedReason,
			DependsOn:       append([]string{}, t.DependsOn...),
			Areas:           append([]string(nil), t.Areas...),
			Exclusive:       t.Exclusive(),
			ExclusiveReason: taskgraph.ExclusiveReason(t),
			Worktree:        t.Worktree,
			TaskBranch:      t.TaskBranch,
			Base:            repoCommits(t.Base),
			SucceededAt:     utcTime(t.SucceededAt),
			CompletedAt:     utcTime(t.CompletedAt),
			QueuePosition:   queuePos[t.Name],
			WaitingOn:       taskgraph.WaitingOnIntegration(t, tasks),
			Gates:           gateSnapshots(t.Gates),
			path:            t.Path,
		}
		if t.Touches != nil {
			touches := append([]string{}, (*t.Touches)...)
			ts.Touches = &touches
		}
		if in := t.Integration; in != nil {
			ts.Integration = &IntegrationSnapshot{
				Result:   in.Result,
				Repo:     in.Repo,
				Files:    append([]string(nil), in.Files...),
				Attempts: in.Attempts,
				Landed:   append([]string(nil), in.Landed...),
			}
		}
		snap.Tasks = append(snap.Tasks, ts)
	}
	sort.SliceStable(snap.Tasks, func(i, j int) bool { return snap.Tasks[i].Name < snap.Tasks[j].Name })
	return snap
}

func repoCommits(cs []task.Commit) []RepoCommit {
	if len(cs) == 0 {
		return nil
	}
	out := make([]RepoCommit, len(cs))
	for i, c := range cs {
		out[i] = RepoCommit{Repo: c.Repo, Hash: c.Hash}
	}
	return out
}

func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func cloneProjectSnapshot(p ProjectSnapshot) ProjectSnapshot {
	out := p
	out.PullRequests = append([]PullRequestSummary{}, p.PullRequests...)
	out.TaskCounts = make(map[string]int, len(p.TaskCounts))
	for k, v := range p.TaskCounts {
		out.TaskCounts[k] = v
	}
	out.CommitQueue = cloneStrings(p.CommitQueue)
	out.TaskGates = cloneStrings(p.TaskGates)
	if p.VerifyChecks != nil {
		vc := *p.VerifyChecks
		out.VerifyChecks = &vc
	}
	out.Tasks = make([]TaskSnapshot, len(p.Tasks))
	for i, t := range p.Tasks {
		t.DependsOn = append([]string{}, t.DependsOn...)
		t.Areas = cloneStrings(t.Areas)
		t.Base = append([]RepoCommit(nil), t.Base...)
		t.WaitingOn = cloneStrings(t.WaitingOn)
		if t.Gates != nil {
			t.Gates = append([]GateSnapshot(nil), t.Gates...)
		}
		if t.Touches != nil {
			touches := append([]string{}, (*t.Touches)...)
			t.Touches = &touches
		}
		if t.Integration != nil {
			in := *t.Integration
			in.Files = cloneStrings(in.Files)
			in.Landed = cloneStrings(in.Landed)
			t.Integration = &in
		}
		out.Tasks[i] = t
	}
	out.Live = nil
	return out
}

// cloneStrings copies s, keeping nil as nil (and so omitempty fields omitted).
func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	return append([]string{}, s...)
}

// auditEventsFromLines parses audit lines (oldest first) into events, redacting
// every value, and keeps the last n. Unparseable lines are skipped.
func auditEventsFromLines(lines []string, n int) []AuditEvent {
	events := []AuditEvent{}
	for _, ln := range lines {
		ev, ok := audit.ParseLine(ln)
		if !ok {
			continue
		}
		out := AuditEvent{Time: ev.Time.UTC(), Event: ev.Name}
		if len(ev.Fields) > 0 {
			out.Fields = ev.Fields
		}
		redactStrings(&out)
		events = append(events, out)
	}
	if n >= 0 && len(events) > n {
		events = events[len(events)-n:]
	}
	return events
}

// ---------------------------------------------------------------------------
// Offline snapshot
// ---------------------------------------------------------------------------

// OfflineOptions configures BuildOfflineSnapshot.
type OfflineOptions struct {
	// Roots are the directories to scan for project.yaml files. Required.
	Roots []string
	// AuditLog is the audit log whose tail is reported; empty skips events.
	AuditLog string
	// SessionsRoot is the ACP sessions root to scan; empty uses the default
	// (~/.workingman/sessions).
	SessionsRoot string
	// AuditEvents is how many trailing audit events to include (default 50).
	AuditEvents int
}

// BuildOfflineSnapshot assembles a Snapshot without a running daemon, from
// what is on disk: the roots' project/task files, the audit log tail and the
// ACP session dirs. It reports LiveStateAvailable=false: the daemon's
// in-memory state (tracked sessions, wolf in flight, review poll state,
// failure counters) simply cannot be recovered this way.
func BuildOfflineSnapshot(opts OfflineOptions) *Snapshot {
	n := opts.AuditEvents
	if n <= 0 {
		n = defaultAuditEvents
	}
	snap := &Snapshot{
		Version:     SnapshotVersion,
		GeneratedAt: time.Now().UTC(),
		Source:      SnapshotSourceOffline,
		Roots:       append([]string{}, opts.Roots...),
		Notes: []string{
			"live daemon state is unavailable (read directly from disk): sessions below are ACP session dirs found on disk, and failure counters, wolf/review in-flight flags and review poll state are not reported",
		},
	}
	snap.Projects = newSnapshotCollector().projects(opts.Roots)
	snap.Sessions = diskSessions(opts.SessionsRoot, nil, nil)
	if opts.AuditLog != "" {
		lines, err := audit.TailFile(opts.AuditLog, n)
		if err != nil {
			snap.Notes = append(snap.Notes, "audit log unreadable: "+err.Error())
		}
		snap.AuditEvents = auditEventsFromLines(lines, n)
	}
	if snap.AuditEvents == nil {
		snap.AuditEvents = []AuditEvent{}
	}
	redactStrings(snap)
	return snap
}

// diskSessions lists the live-looking ACP sessions recorded under the sessions
// root (status starting/running). skip, when non-nil, names session ids to
// leave out (those already reported from live tracking). custom, when
// non-nil, sets PromptCustom from a session's prompt version.
func diskSessions(root string, skip map[string]bool, custom func(version string) bool) []SessionSnapshot {
	out := []SessionSnapshot{}
	store, err := session.NewStore(root)
	if err != nil {
		return out
	}
	recs, err := store.List()
	if err != nil {
		return out
	}
	for _, rec := range recs {
		if rec.Status != session.StatusRunning && rec.Status != session.StatusStarting {
			continue
		}
		if skip[rec.ID] {
			continue
		}
		s := SessionSnapshot{
			Kind:          rec.Kind,
			ProjectPath:   rec.ProjectPath,
			StartedAt:     rec.CreatedAt.UTC(),
			Source:        "disk",
			SandboxName:   rec.SandboxName,
			PromptVersion: rec.PromptVersion,
			ACP: &ACPInfo{
				SessionID:  rec.ID,
				SessionDir: store.Dir(rec.ID),
				SocketPath: socketOf(store, rec),
				Status:     string(rec.Status),
			},
		}
		if custom != nil && rec.PromptVersion != "" {
			s.PromptCustom = custom(rec.PromptVersion)
		}
		if rec.ProjectPath != "" {
			s.WorkStream = filepath.Base(filepath.Dir(rec.ProjectPath))
		}
		s.Task = taskNameFor(rec.TaskPath)
		out = append(out, s)
	}
	return out
}

func socketOf(store session.Store, rec session.Session) string {
	if rec.SocketPath != "" {
		return rec.SocketPath
	}
	return store.SocketPath(rec.ID)
}

// ---------------------------------------------------------------------------
// Redaction
// ---------------------------------------------------------------------------

// redactStrings walks v (a pointer to a struct/slice/map/string tree) and runs
// audit.Redact over every string it holds, in place. It is the single choke
// point guaranteeing no snapshot string leaves the process unredacted,
// whichever field a secret ends up in.
func redactStrings(v any) {
	redactValue(reflect.ValueOf(v))
}

func redactValue(rv reflect.Value) {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !rv.IsNil() {
			redactValue(rv.Elem())
		}
	case reflect.Struct:
		for i := 0; i < rv.NumField(); i++ {
			if rv.Type().Field(i).IsExported() {
				redactValue(rv.Field(i))
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			redactValue(rv.Index(i))
		}
	case reflect.Map:
		if rv.IsNil() {
			return
		}
		for _, k := range rv.MapKeys() {
			val := rv.MapIndex(k)
			if val.Kind() == reflect.String {
				red := audit.Redact(val.String())
				if red != val.String() {
					rv.SetMapIndex(k, reflect.ValueOf(red).Convert(val.Type()))
				}
			}
		}
	case reflect.String:
		if rv.CanSet() {
			rv.SetString(audit.Redact(rv.String()))
		}
	}
}
