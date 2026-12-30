package project

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/pathlock"
	"gopkg.in/yaml.v3"
)

// FileName is the per-project file the daemon watches: <root>/<work-stream>/project.yaml.
const FileName = "project.yaml"

// LegacyFileName is the hidden name the project file used to have. The daemon
// renames any it finds to FileName at startup (see MigrateLegacy).
const LegacyFileName = ".project.yaml"

// Writer is the updated_by marker on project.yaml: who last wrote the file.
// The daemon ignores fsnotify events for files whose UpdatedBy is
// WriterDaemon, so a write the daemon must react to has to be saved as
// WriterAgent (see SaveAs).
type Writer string

const (
	WriterAgent  Writer = "agent"
	WriterDaemon Writer = "daemon"
)

// Valid reports whether w is a recognised Writer.
func (w Writer) Valid() bool {
	return w == WriterAgent || w == WriterDaemon
}

// Repo is one entry under a project's `repos:` or `new_repos:` list, naming a
// GitHub repository as org/name.
type Repo struct {
	Org  string `yaml:"org"`
	Name string `yaml:"name"`
	// BaseBranch is the branch the workspace's feature branch should start
	// from when the workspace is first created. Defaults to the repo's
	// default branch (typically `main`) when empty. Only applied on first
	// workspace creation — once the workspace exists, the agent's commits
	// own the branch's HEAD.
	BaseBranch string `yaml:"base_branch,omitempty"`
	// Visibility is only meaningful for entries under `new_repos:` — it sets
	// the visibility of the repo the orchestrator creates ("private" or
	// "public"). Empty defaults to private. Ignored for existing `repos:`.
	Visibility string `yaml:"visibility,omitempty"`
}

// UnmarshalYAML accepts a repo written either as the canonical mapping
//
//   - org: docker
//     name: desktop
//     base_branch: integration   # optional
//
// or as the "org/name" string shorthand agents tend to write naturally
// (optionally "org/name@base_branch"). Supporting the shorthand keeps a
// single malformed-looking entry from failing the whole file's parse — which
// otherwise makes the project silently vanish from the TUI.
func (r *Repo) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		spec := value.Value
		base := ""
		if at := strings.IndexByte(spec, '@'); at >= 0 {
			spec, base = spec[:at], spec[at+1:]
		}
		parts := strings.SplitN(spec, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return fmt.Errorf("invalid repo %q: want \"org/name\" or an {org, name} mapping", value.Value)
		}
		r.Org, r.Name, r.BaseBranch = parts[0], parts[1], base
		return nil
	}
	// Mapping form. Decode via an alias type so we don't recurse into this
	// method.
	type rawRepo Repo
	var raw rawRepo
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*r = Repo(raw)
	return nil
}

// Project is the parsed contents of a work stream's project.yaml: the goal and
// repos the project agent fills in, the Status the daemon routes on, cron
// settings, request flags set by the TUI or daemon (Cleanup, Replan,
// ReviewNow), and the pull requests the review agent watches. Every writer
// marshals the whole struct, so fields round-trip even when a writer doesn't
// use them.
type Project struct {
	Description string `yaml:"description"`
	Repos       []Repo `yaml:"repos"`
	// NewRepos are repositories that do NOT yet exist and must be created
	// (empty) on the remote before the workspace is provisioned — for a
	// project whose description asks to start a brand-new repo. They're
	// created at workspace-provisioning time (the planning dispatch) and
	// included in the workspace alongside `Repos`. Same shape as Repos; the
	// per-entry `visibility` applies here (default private).
	NewRepos []Repo `yaml:"new_repos,omitempty"`
	Branch   string `yaml:"branch"`
	// Status omits itself when empty so a project.md-derived seed (description
	// only, no status yet) doesn't write `status: ""` — which the Status unmarshaler
	// would otherwise have to special-case on every read.
	Status Status `yaml:"status,omitempty"`
	Cron   string `yaml:"cron,omitempty"`
	// CronUntil is an absolute deadline for the cron schedule: once the current
	// time is at or past it the schedule is finished and the daemon unregisters
	// it. It and CronMaxRuns are alternative expressions of the same idea — an
	// explicit, machine-checkable stop condition — and setting `cron` requires
	// one of them (a schedule with neither is refused and the project blocked,
	// see the daemon's registerCronIfAny). If both are set, whichever trips
	// first wins. `omitempty` keeps the key out of files that don't use it.
	CronUntil *time.Time `yaml:"cron_until,omitempty"`
	// CronMaxRuns stops the schedule after this many *cycles* — the run-count
	// form of the same stop condition CronUntil expresses as a deadline; either
	// one satisfies the requirement. Zero or absent means no run limit.
	//
	// It counts work, not wake-ups: `cron_max_runs: 30` means 30 firings that
	// actually started a cycle, and the 30th does its work before the schedule
	// is retired. Firings that start no cycle — one landing on a project still
	// `working` through the previous cycle, or `blocked`, or being archived —
	// are not charged (the daemon logs `cron_run_not_counted`). The tradeoff is
	// that a project wedged in a non-idle status keeps waking up past this
	// limit; CronUntil is the absolute wall-clock bound for that case.
	CronMaxRuns int `yaml:"cron_max_runs,omitempty"`
	// CronRuns is the cycle counter the daemon maintains: on a firing that
	// starts a cycle it increments and persists this, then re-checks the stop
	// condition against the new count. This is daemon-owned bookkeeping — never
	// written by an agent or the TUI, though both round-trip it like any other
	// field.
	//
	// Hazard, since it is the one field with a cross-writer read-modify-write:
	// every writer here marshals the WHOLE struct, so an agent write landing
	// between the daemon's Load and Save is lost, and symmetrically an agent
	// saving a copy it read before the increment rolls this counter backwards.
	// The daemon narrows the window by re-reading immediately before the counter
	// save (see the daemon's countCronRun), but does not close it. The
	// in-process write lock taken by Save and Update (internal/pathlock) only
	// orders writers inside the orch process; agents in sandboxes don't take it,
	// so closing the window for them needs field-level merging, a broader change
	// than the counter warrants. A lost increment costs at most
	// one extra cycle; the schedule still ends, via this counter or CronUntil.
	CronRuns int `yaml:"cron_runs,omitempty"`
	// BlockedReason is set by the daemon when transitioning a project to
	// `status: blocked` so the cause survives a daemon restart and is
	// visible to both humans reading the file and the wolf agent. Left
	// empty for any non-blocked state. Cleared by whichever agent moves
	// the project back out of blocked (planning, wolf).
	BlockedReason string `yaml:"blocked_reason,omitempty"`
	// Archive means the project has been cleaned up (final commit pushed) and
	// is now safe to archive. The daemon writes it, after the archive agent
	// reported Cleaned and the daemon's own push of every repo that was ahead
	// succeeded; it archives the project right after, and the TUI renders one
	// that is still in place with a blue border. It is an independent flag,
	// not a Status. `omitempty` keeps existing project files byte-identical
	// until the flag is actually set.
	Archive bool `yaml:"archive,omitempty"`
	// Cleaned is the archive (cleanup) agent's result: every repo's tree is
	// clean and committed, with nothing left that needs a human. The agent
	// never pushes; on session end the daemon publishes what is ahead of the
	// remote and only then sets Archive. The daemon clears Cleaned with the
	// Cleanup request flag, so it never outlives the run that wrote it.
	Cleaned bool `yaml:"cleaned,omitempty"`
	// Cleanup is the *request* flag for the archive (cleanup) agent — "please
	// run a cleanup on this project", as opposed to Archive, which is the
	// agent's "the cleanup succeeded" result. It is deliberately not a Status:
	// the status enum is fixed (ready|working|blocked|done) and the loader
	// rejects anything else, so a cleanup has to be requestable for a project
	// sitting in any status, and the project keeps that status while the agent
	// runs.
	//
	// The contract between the TUI, the daemon, and the agent, in order:
	//
	//  1. The TUI's `:cleanup` command loads the project, sets Cleanup = true,
	//     and writes it with SaveAs(path, p, WriterAgent) — writing as the
	//     agent matters, because the daemon drops fsnotify events for its own
	//     (`updated_by: daemon`) writes and would never see the request.
	//  2. The daemon checks this flag ahead of its status routing and launches
	//     the archive agent under a session key of its own. A second `:cleanup`
	//     while that run is in flight is a no-op.
	//  3. When the agent's session ends the daemon pushes (if the agent set
	//     Cleaned) and clears the flag — as the daemon, so the clear can't
	//     retrigger dispatch — whether or not the cleanup succeeded, setting
	//     Archive in the same write when it did, then archives the project or
	//     resumes normal status routing. The flag
	//     surviving a daemon crash mid-run is intentional: the request is still
	//     on disk, so the restarted daemon retries the cleanup.
	//
	// Nothing but the requester sets this to true; the agent never writes it
	// (its output is Cleaned). `omitempty` keeps the key out of files that have
	// never had a cleanup requested.
	Cleanup bool `yaml:"cleanup,omitempty"`
	// Replan tells the next planning run to re-plan the project's existing tasks
	// instead of treating them as settled. It is the signal behind a cron
	// project's recurring cycle: on each firing the daemon flips an idle project
	// back to `status: ready` with this flag set, so the planning agent runs
	// again — reading the previous cycle's tasks for context, then deleting,
	// reusing, or replacing them and leaving whatever survives in `ready` for the
	// task agents to pick up.
	//
	// Without it the planning agent cannot tell a recurring wake-up from the
	// incremental case it must NOT disturb: a human adding one task via the UI
	// leaves a nameless seed behind and expects every existing task preserved
	// (see the planning template). Same status, same tasks dir, opposite
	// instructions — so the distinction has to be explicit on disk rather than
	// inferred.
	//
	// Like Cleanup this is a *request* flag with a daemon-owned lifecycle: the
	// daemon sets it (cron firing), forwards it to the agent through the rendered
	// prompt and .orch/context.yaml, and clears it — as the daemon, so the clear
	// cannot retrigger dispatch — once a planning session has moved the project
	// off `ready`. A flag surviving a crash mid-run is intentional: the restarted
	// daemon still owes that re-plan. `omitempty` keeps the key out of files that
	// have never had one requested.
	Replan bool `yaml:"replan,omitempty"`
	// CreatedAt is stamped by the daemon the first time it observes a
	// populated project.yaml (i.e. just after the project agent fills in
	// description/branch/status). Used by the TUI to order work streams
	// most-recent-first. Pointer + omitempty so the field stays out of
	// the YAML on disk until the daemon writes it.
	CreatedAt *time.Time `yaml:"created_at,omitempty"`
	// Review is the intent flag for the PR-resolution loop: completion of this
	// project is gated on resolving a GitHub pull request's review comments and
	// Actions runs, not merely on committing every task. When set, an idle
	// project with no open PR yet *keeps watching* (a PR is expected to
	// appear) — see WatchingPR. Without it, completion is plain idle with
	// nothing watched — there is no automatic probing for a PR that might
	// exist; a human puts the project into the loop by running `:review`,
	// which looks up (and records into PullRequests) any open PR. Set by the
	// project/planning agent when the seed goal is PR-shaped, or by a human.
	// `omitempty` keeps the key out of files that don't use it.
	Review bool `yaml:"review,omitempty"`
	// ReviewNow is the one-shot *request* flag behind `:review` on a project
	// that is already idle-and-watching (see WatchingPR): "run the review
	// agent now" instead of waiting for the next scheduled poll. The PR poll
	// backs off to as slow as 1h when a PR is quiet (see reviewPollSpecs), so
	// a human who wants an on-demand reconcile needs a way to jump the queue.
	//
	// It follows the same request-flag contract as Cleanup: the TUI sets it and
	// writes as WriterAgent (a daemon-authored write is dropped by the daemon's
	// own fsnotify filter and would never be seen); the daemon, on observing a
	// watched idle project with the flag set, clears it — as the daemon, so the
	// clear can't retrigger dispatch — snaps the poll cadence back to fast, and
	// dispatches the review agent immediately (a run already in flight makes the
	// kick a no-op). Unlike Cleanup the flag is cleared before the run rather than
	// after: the periodic poll stays armed, so a request lost to a mid-run crash
	// simply falls back to the normal cadence. `omitempty` keeps the key out of
	// files that never used it.
	ReviewNow bool `yaml:"review_now,omitempty"`
	// MergeNow is the one-shot *request* flag behind `:merge`: "run the
	// upstream-merge check now" instead of waiting for the next tick of the
	// periodic merge poll (every 15m, and only for `working` projects that have
	// not opted out with merge_upstream: false). The check fetches each repo's
	// origin base branch and launches the merge agent when the project branch
	// lacks its tip.
	//
	// It follows the request-flag contract of ReviewNow: the TUI sets it and
	// writes as WriterAgent so the daemon sees the write; the daemon clears it
	// (as the daemon, so the clear can't retrigger dispatch) before running the
	// check, and runs it under the same guards as the periodic poll. A request
	// the guards turn away (planning in flight, a merge agent or merge task
	// already in hand, project not working, opted out) is not dropped silently:
	// the reason is recorded as the project's last merge-poll result and
	// audited. `omitempty` keeps the key out of files that never used it.
	MergeNow bool `yaml:"merge_now,omitempty"`
	// PullRequests are the pull requests the review agent is watching for this
	// project — one per repo that has an open PR on the project's branch, so a
	// project spanning several repos can review a PR in each at once. The review
	// agent stamps this list on every poll; the loop settles once every entry is
	// merged or closed (see WatchingPR). The TUI reads it to surface the PRs.
	//
	// The PR-resolution loop's runaway guard is deliberately NOT a field here: a
	// legitimately long-lived PR can sit open for days, so a persisted lifetime
	// cycle cap would wrongly kill it. The daemon instead bounds only
	// *consecutive fix cycles that never converge* with an in-memory counter that
	// resets whenever a poll finds the PRs clean (see reviewFixCycles).
	PullRequests []PullRequest `yaml:"pull_requests,omitempty"`
	// Hide takes the work stream out of the TUI's gallery without changing
	// anything about how it runs: the daemon still dispatches it, its agents
	// still work, its cron still fires. It is purely a display filter, for the
	// long tail of projects that are parked or uninteresting but not worth
	// archiving — the gallery is a fixed number of cards wide, and a dozen such
	// streams crowd out the ones being watched.
	//
	// Set by the TUI's `:hide`, cleared by `:show`. Both write as
	// `updated_by: daemon` — the opposite of the request flags (Cleanup,
	// ReviewNow), and deliberately so: those need the daemon to *see* the write,
	// while this one must not perturb dispatch at all. A `hide` written as the
	// agent would be routed like any other project change, which on a `blocked`
	// project would re-summon the wolf just for hiding a card.
	//
	// Hidden streams are still reachable in the TUI: the `tp` toggle brings them
	// back into the gallery (marked as hidden) so one can be selected and
	// `:show`n again. Defaults to false; `omitempty` keeps the key out of files
	// that have never been hidden.
	Hide bool `yaml:"hide,omitempty"`
	// MergeUpstream is the project's opt-out of the upstream-merge check: the
	// daemon periodically fetches each repo's origin base branch while the
	// project is working and, when the project branch no longer contains its
	// tip, launches the merge agent to ask the operator whether to merge it in
	// (see MergeUpstreamEnabled). Absent means enabled; `merge_upstream: false`
	// turns the check off for a project that must stay on the base it started
	// from. A pointer so an absent key stays absent on the next Save.
	MergeUpstream *bool `yaml:"merge_upstream,omitempty"`
	// MergeAsked records, per repo (its workspace dir name), the origin base
	// commit the merge agent was last launched for, so the operator is asked
	// once per upstream move — not again after answering, nor after a daemon
	// restart — until origin's base moves on. Written only by the daemon;
	// `omitempty` keeps it out of files that never had a merge check.
	MergeAsked map[string]string `yaml:"merge_asked,omitempty"`
	// StoppedFrom records the status the project was in the moment `:stop` set
	// Status to StatusStopped, so `:start` knows what to restore it to — the
	// stop overwrites Status itself, so without this the prior state (working
	// on a task graph? watching a PR? blocked on the wolf?) would be lost.
	// Written by requestStop, cleared by requestStart. `omitempty` keeps it out
	// of files that have never been stopped.
	StoppedFrom Status `yaml:"stopped_from,omitempty"`
	// MaxParallelTasks is the per-project concurrency limit: how many tasks
	// may be in flight (running, or at success waiting to integrate) at once
	// (docs/explanation/parallel-task-worktrees.md S3). Absent or 0 means
	// DefaultMaxParallel; 1 is the one-at-a-time pipeline. Read it through
	// MaxParallel. Written
	// by a human (or the TUI/workingman agent on request), never by the daemon
	// or the planner.
	MaxParallelTasks int `yaml:"max_parallel_tasks,omitempty"`
	// Verify is an optional pre-integration build check command the commit
	// agent runs in the task worktree after a rebase (I3, R1). Empty means no
	// check.
	Verify string `yaml:"verify,omitempty"`
	// ConflictResolution selects how an integration conflict is handled (I4).
	// Empty or "rerun" is the v1 behavior (re-run the task on the new tip);
	// "agent" is reserved for a later opt-in mode. An unknown value falls back
	// to rerun and is reported by Warnings. Read it through
	// EffectiveConflictResolution.
	ConflictResolution string `yaml:"conflict_resolution,omitempty"`
	// Harness names the agent harness (an entry of the daemon's harness
	// registry, e.g. a tool chain image for a Java monorepo) the project's
	// agents launch under when nothing more specific picks one
	// (docs/proposals/agent-extensibility.md I.2): the task and commit agents
	// of a task with no `harness:` of its own, the planning agent, and the
	// wolf when it runs in a sandbox. Review, archive and the daemon's
	// persistent agents keep the daemon default. Empty means the daemon
	// default (claude-acp). An unknown name blocks the project at planning.
	Harness string `yaml:"harness,omitempty"`
	// Pipeline declares the project's hooks: the declared agent kinds that run
	// at fixed points of the task and project lifecycle
	// (docs/proposals/agent-extensibility.md M.2). Hooks are per project only;
	// there is no global default, so nil (or `pipeline: {}`) means no hooks and
	// the project behaves as it always has. A pointer so an absent block stays
	// absent on the next Save. Read the task gates through TaskGates.
	Pipeline  *Pipeline `yaml:"pipeline,omitempty"`
	UpdatedBy Writer    `yaml:"updated_by"`
}

// Pipeline is a project's `pipeline:` block: for each named hook point, the
// declared agent kinds to run there, in order (agent-extensibility.md M.2).
// Every list is acted on.
type Pipeline struct {
	// TaskGates run, in order and one at a time, after a task agent reports
	// success and before the task joins the commit queue (M.3).
	TaskGates []string `yaml:"task_gates,omitempty"`
	// AfterPlan run, in order and one at a time, after a planning run leaves
	// the project at working and before any of the plan's tasks is
	// dispatched (M.2): project-hook kinds that pass, revise or block the
	// plan.
	AfterPlan []string `yaml:"after_plan,omitempty"`
	// AfterIntegrate run, in order and one at a time, after each task is
	// integrated (committed): project-hook kinds whose pass or fail is
	// informational only (M.2).
	AfterIntegrate []string `yaml:"after_integrate,omitempty"`
	// BeforeIdle run, in order and one at a time, when every task is
	// committed and before the project completes (M.2): project-hook kinds
	// whose pass lets it go idle and whose fail adds ready tasks.
	BeforeIdle []string `yaml:"before_idle,omitempty"`
}

// TaskGates returns the gate kinds a task of this project must pass before it
// joins the commit queue, in the order they run: Pipeline.TaskGates with blank
// entries and repeats of an earlier kind dropped (a task's `gates:` block holds
// one entry per kind). Nil when the project declares no task gates.
func (p *Project) TaskGates() []string {
	if p.Pipeline == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(p.Pipeline.TaskGates))
	for _, k := range p.Pipeline.TaskGates {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// Conflict resolution modes for Project.ConflictResolution.
const (
	ConflictResolutionRerun = "rerun"
	ConflictResolutionAgent = "agent"
)

// DefaultMaxParallel is the task concurrency limit of a project that does not
// set max_parallel_tasks.
const DefaultMaxParallel = 5

// MaxParallel returns the effective per-project task concurrency limit: the
// configured MaxParallelTasks, with anything below 1 (absent, 0, negative)
// defaulting to DefaultMaxParallel. Every reader of the limit goes through
// here so the "0 means the default" rule lives in one place.
func (p *Project) MaxParallel() int {
	if p.MaxParallelTasks < 1 {
		return DefaultMaxParallel
	}
	return p.MaxParallelTasks
}

// EffectiveConflictResolution returns the conflict resolution mode to apply:
// ConflictResolution when it names a known mode, otherwise
// ConflictResolutionRerun.
func (p *Project) EffectiveConflictResolution() string {
	switch p.ConflictResolution {
	case ConflictResolutionRerun, ConflictResolutionAgent:
		return p.ConflictResolution
	}
	return ConflictResolutionRerun
}

// Warnings reports settings that loaded but were not understood and so fell
// back to a default. A warning never fails the load: the daemon logs each one
// (project_config_warning) and carries on with the fallback.
func (p *Project) Warnings() []string {
	var out []string
	if c := p.ConflictResolution; c != "" && c != ConflictResolutionRerun && c != ConflictResolutionAgent {
		out = append(out, fmt.Sprintf("unknown conflict_resolution %q, using %q", c, ConflictResolutionRerun))
	}
	if p.Pipeline != nil {
		seen := make(map[string]bool, len(p.Pipeline.TaskGates))
		for _, k := range p.Pipeline.TaskGates {
			k = strings.TrimSpace(k)
			switch {
			case k == "":
				out = append(out, "pipeline.task_gates has a blank entry, ignoring it")
			case seen[k]:
				out = append(out, fmt.Sprintf("pipeline.task_gates lists %q more than once, running it once", k))
			}
			seen[k] = true
		}
	}
	return out
}

// PullRequest is the review agent's record of one GitHub pull request that backs
// a project's branch (a project may have several — one per repo — see
// Project.PullRequests). It is agent-written (stamped on each poll) and read by
// the TUI; State is one of "open", "merged", "closed". Fingerprint is the
// review agent's record of the PR activity it observed on that poll (see
// PRFingerprint); together with HeadSHA it is the agent-side baseline for the
// daemon's change detection.
type PullRequest struct {
	Repo        string         `yaml:"repo"`
	Number      int            `yaml:"number"`
	URL         string         `yaml:"url,omitempty"`
	HeadSHA     string         `yaml:"head_sha,omitempty"`
	State       string         `yaml:"state,omitempty"`
	Fingerprint *PRFingerprint `yaml:"fingerprint,omitempty"`
}

// Equal reports whether pr and o record the same PR state, comparing the
// Fingerprint block by value (PullRequest isn't == comparable through the
// pointer in a useful way).
func (pr PullRequest) Equal(o PullRequest) bool {
	if pr.Repo != o.Repo || pr.Number != o.Number || pr.URL != o.URL ||
		pr.HeadSHA != o.HeadSHA || pr.State != o.State {
		return false
	}
	if pr.Fingerprint == nil || o.Fingerprint == nil {
		return pr.Fingerprint == nil && o.Fingerprint == nil
	}
	return pr.Fingerprint.Equal(*o.Fingerprint)
}

// Empty reports whether the file is the unpopulated placeholder the project
// agent is meant to fill in. An empty file on disk is the canonical signal,
// but we also treat a parsed-but-fieldless document as empty.
func (p *Project) Empty() bool {
	return p.Description == "" && len(p.Repos) == 0 && len(p.NewRepos) == 0 &&
		p.Branch == "" && p.Status == ""
}

// Unpopulated reports whether the project still needs the project agent to
// fill it in. A populated project always carries a status (the project agent
// sets `ready` when it finishes); a truly empty file *and* a description-only
// seed (written by the daemon's handleProjectSeed from a project.md) both
// have an empty status. This is the broader
// signal the daemon routes on — Empty() only catches the fully blank file,
// which would miss a seed that already has a description.
func (p *Project) Unpopulated() bool {
	return p.Status == ""
}

// CronStopReason is the single definition of the cron stop condition: it
// returns a human-readable description of why the schedule is finished, or ""
// while it should keep firing. The daemon consults it before registering a
// schedule (so a restart can't revive an expired one), on entry to each firing
// (against the count already on disk), and once more after a firing that
// started a cycle increments CronRuns — that last check is what retires the
// schedule *after* the CronMaxRuns'th cycle has done its work.
//
// CronUntil and CronMaxRuns are checked in sequence, which gives the
// "whichever trips first wins" behaviour for free when both are set. A project
// with no cron, or with neither field, never expires here — the missing stop
// condition is a separate, blocking condition (see CronUnbounded).
func (p *Project) CronStopReason() string {
	if p.CronUntil != nil && !time.Now().Before(*p.CronUntil) {
		return fmt.Sprintf("cron_until %s has passed", p.CronUntil.UTC().Format(time.RFC3339))
	}
	if p.CronMaxRuns > 0 && p.CronRuns >= p.CronMaxRuns {
		return fmt.Sprintf("cron_max_runs %d reached (cron_runs: %d)", p.CronMaxRuns, p.CronRuns)
	}
	return ""
}

// CronExpired is the boolean form of CronStopReason, for callers that only
// need the predicate.
func (p *Project) CronExpired() bool {
	return p.CronStopReason() != ""
}

// CronUnbounded reports whether the project asks for a cron schedule without
// giving it any way to end — `cron` set, but neither CronUntil nor
// CronMaxRuns. Such a schedule would wake the project up forever, so the
// daemon refuses to register it and blocks the project for the wolf agent
// instead of inventing a default deadline.
func (p *Project) CronUnbounded() bool {
	return p.Cron != "" && p.CronUntil == nil && p.CronMaxRuns <= 0
}

// WatchingPR reports whether an idle project should still be treated as "in
// the PR-resolution loop" — the single predicate that replaces the old
// status:reviewing value. True when either the project's declared intent
// (Review) says a PR is wanted even before one exists, or at least one
// recorded pull request hasn't reached a terminal state yet. False means the
// project is genuinely at rest: nothing further to watch.
//
// This is consulted both to decide whether to arm the #review poll on an
// idle project (see the daemon's dispatchProject and ensureReviewPoll) and,
// after each poll, whether to keep it armed — so the review agent no longer
// needs to choose between two status values to signal "keep watching" vs
// "done"; it just always leaves the project idle, and the daemon derives the
// answer from PullRequests' own recorded state.
//
// A project in StatusMerged is never watched, even with Review set: merged is
// the explicit "all PRs landed" resting state and must not keep the poll armed.
func (p *Project) WatchingPR() bool {
	if p.Status == StatusMerged {
		return false
	}
	return p.Review || hasOpenPR(p.PullRequests)
}

// MergeUpstreamEnabled reports whether the daemon checks this project for an
// upstream base branch that moved ahead of it: true unless `merge_upstream` is
// explicitly false.
func (p *Project) MergeUpstreamEnabled() bool {
	return p.MergeUpstream == nil || *p.MergeUpstream
}

// AllBranchesMerged reports whether the project has reached the `merged`
// condition: every branch that has commits was reviewed through a pull request
// and every one of those pull requests is merged.
//
// "Branches with commits" is decided per repo. A repo counts when it has a
// recorded pull request (a PR can only exist for a branch with commits) or
// when it is named in reposWithCommits — the daemon's list of repos whose
// branch is ahead of its base, which catches a repo whose branch has commits
// but was never put up for review. Repos with neither are ignored (the branch
// carried no work). Every counted repo must then have a pull request in state
// "merged". A "closed" (unmerged) or open/unknown-state PR, or a commit-bearing
// repo with no PR at all, means unresolved work and the answer is false; a
// closed duplicate is tolerated only when the same repo also has a merged PR.
// At least one PR must be merged, so a project with no PRs is never merged.
// Repo names are compared case-insensitively as "org/name".
func (p *Project) AllBranchesMerged(reposWithCommits []string) bool {
	merged := map[string]bool{}
	counted := map[string]bool{}
	for _, pr := range p.PullRequests {
		k := strings.ToLower(pr.Repo)
		counted[k] = true
		if pr.State == "merged" {
			merged[k] = true
		}
	}
	for _, r := range reposWithCommits {
		counted[strings.ToLower(r)] = true
	}
	if len(merged) == 0 {
		return false
	}
	for k := range counted {
		if !merged[k] {
			return false
		}
	}
	// A still-open PR for a repo that also has a merged one (e.g. a
	// follow-up PR) is unresolved work too.
	return !hasOpenPR(p.PullRequests)
}

// hasOpenPR reports whether any entry in prs is not yet merged or closed. An
// entry with an empty/unrecognised State is treated conservatively as still
// open, so an interrupted or malformed poll never causes the loop to drop a
// PR it hasn't actually confirmed is resolved.
func hasOpenPR(prs []PullRequest) bool {
	for _, pr := range prs {
		if pr.State != "merged" && pr.State != "closed" {
			return true
		}
	}
	return false
}

// Load reads and parses the project file at path. An empty file loads as an
// empty (unpopulated) Project rather than an error; a missing file returns an
// error satisfying errors.Is(err, fs.ErrNotExist).
func Load(path string) (*Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(path, data)
}

// LoadStamped is Load that also returns the FileInfo of the version it read,
// taken from the open file, so it describes those bytes even if the file is
// replaced meanwhile. The FileInfo is set whenever the file could be opened,
// a parse error included.
func LoadStamped(path string) (*Project, fs.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fi, err
	}
	p, err := Parse(path, data)
	return p, fi, err
}

// Parse is Load for a file already read: it parses data as the project file
// at path (path only labels a parse error).
func Parse(path string, data []byte) (*Project, error) {
	if len(data) == 0 {
		return &Project{}, nil
	}
	var p Project
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &p, nil
}

// Save writes the project file with UpdatedBy forced to daemon. The daemon
// uses this marker to ignore fsnotify events triggered by its own writes.
// Agents that need to write the file should use SaveAs(WriterAgent).
func Save(path string, p *Project) error {
	return SaveAs(path, p, WriterDaemon)
}

// SaveAs atomically writes p to path with UpdatedBy set to by. Use
// WriterAgent for a write the daemon must notice (for example a TUI request
// flag); Save is SaveAs with WriterDaemon.
//
// The write holds the in-process write lock for path (see
// internal/pathlock), so it never interleaves with another Save, SaveAs or
// Update of the same file in this process. The lock covers only the write; a
// caller that loads, mutates and saves should use Update so the whole
// read-modify-write runs under it.
func SaveAs(path string, p *Project, by Writer) error {
	if !by.Valid() {
		return fmt.Errorf("invalid writer %q", by)
	}
	defer pathlock.Lock(path)()
	return saveLocked(path, p, by)
}

// Update loads the project at path, applies fn and, when fn reports that it
// changed something, saves the result with UpdatedBy set to by. The load, fn
// and the save all run under the in-process write lock for path, so two
// in-process writers (the daemon, the TUI, later the API) updating the same
// file can't lose each other's change. Writers outside the process (agents,
// editors) don't take the lock and can still race it. fn must not save or
// update the same path itself: the lock is not reentrant.
func Update(path string, by Writer, fn func(*Project) bool) error {
	return UpdateIf(path, by, nil, fn)
}

// UpdateIf is Update with a check: under the write lock, check runs on the
// file's bytes before they are parsed, and an error from it is returned
// without fn running or anything being written. The API's If-Match is such a
// check (docs/proposals/workingman-gui.md §A.4.1): it compares the bytes'
// hash with the etag the client last saw, so a write that landed since is a
// refusal, not a lost update. A nil check is Update.
func UpdateIf(path string, by Writer, check func(data []byte) error, fn func(*Project) bool) error {
	if !by.Valid() {
		return fmt.Errorf("invalid writer %q", by)
	}
	defer pathlock.Lock(path)()
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(data); err != nil {
			return err
		}
	}
	p, err := Parse(path, data)
	if err != nil {
		return err
	}
	if !fn(p) {
		return nil
	}
	return saveLocked(path, p, by)
}

// Rewrite is Update for a writer that must know which version of the file it
// replaces, and that picks the Writer from it. Under the write lock it reads
// path and calls fn with the project and the FileInfo of the version read
// (see LoadStamped). With a non-nil fallback, a file that can't be read or
// parsed gives fn a copy of fallback and a nil FileInfo instead of an error.
// fn changes the project and returns the Writer to save it as, or "" to save
// nothing. Rewrite returns the FileInfo of the version it saved, nil when it
// saved nothing.
func Rewrite(path string, fallback *Project, fn func(p *Project, read fs.FileInfo) Writer) (fs.FileInfo, error) {
	defer pathlock.Lock(path)()
	p, read, err := LoadStamped(path)
	if err != nil {
		if fallback == nil {
			return nil, err
		}
		cp := *fallback
		p, read = &cp, nil
	}
	by := fn(p, read)
	if by == "" {
		return nil, nil
	}
	if !by.Valid() {
		return nil, fmt.Errorf("invalid writer %q", by)
	}
	return saveStamped(path, p, by)
}

// saveLocked is SaveAs for a caller that already holds the write lock for
// path and has validated by.
func saveLocked(path string, p *Project, by Writer) error {
	_, err := saveStamped(path, p, by)
	return err
}

// saveStamped is saveLocked that also returns the FileInfo of the file it
// wrote.
func saveStamped(path string, p *Project, by Writer) (fs.FileInfo, error) {
	out := *p
	out.UpdatedBy = by
	data, err := yaml.Marshal(&out)
	if err != nil {
		return nil, err
	}
	return writeFileAtomic(path, data, 0o644)
}

// writeFileAtomic replaces path with data via a temp file in the same
// directory plus a rename. os.WriteFile truncates the target before writing, so
// a daemon watching the file with fsnotify can observe it empty — and an empty
// project file is "unpopulated", which dispatches a project agent. With a
// rename, readers only ever see the old or the complete new content. It
// returns the FileInfo of the file written, taken just before the rename,
// which changes neither its inode, size nor mtime.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (fs.FileInfo, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmpName, perm)
	}
	var fi fs.FileInfo
	if err == nil {
		fi, err = os.Stat(tmpName)
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	return fi, nil
}

// MigrateLegacy renames every LegacyFileName under root to FileName in the
// same directory, returning the new paths. A directory that already has a
// FileName is left alone (the legacy file stays put) so nothing is clobbered.
func MigrateLegacy(root string) ([]string, error) {
	var migrated []string
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != LegacyFileName {
			return nil
		}
		dst := filepath.Join(filepath.Dir(p), FileName)
		if _, err := os.Stat(dst); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err := os.Rename(p, dst); err != nil {
			return err
		}
		migrated = append(migrated, dst)
		return nil
	})
	return migrated, err
}

// CanonicalPath maps a path recorded under LegacyFileName (e.g. in a session
// record written before the rename) to its FileName equivalent.
func CanonicalPath(path string) string {
	if filepath.Base(path) == LegacyFileName {
		return filepath.Join(filepath.Dir(path), FileName)
	}
	return path
}
