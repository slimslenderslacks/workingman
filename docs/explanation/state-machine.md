# The state machines

This document describes the two state machines the daemon (`internal/daemon`)
actually drives today: the **project status** machine and the **task status**
machine. `docs/explanation/design.md` is the original spec and `README.md` is the user-facing
guide — both are useful background, but each has drifted from the
implementation in places. Every transition described here is grounded in the
current Go source; where an older doc describes something that isn't
implemented, this doc says so explicitly instead of carrying the discrepancy
forward.

Source of truth for the enums:

- Project status — `internal/project/status.go`
- Task status — `internal/task/task.go`

Source of truth for the transition logic — `internal/daemon/dispatch.go`,
`dispatch_lifecycle.go`, `intake.go`, `repo_sync.go`, `reconcile.go`,
`watcher.go`, `review.go`, `stop.go`, and `reaper.go`; for task gates,
`gate.go` and `gate_restart.go`.

## 1. Project status

### Diagram

```mermaid
stateDiagram-v2
    [*] --> unpopulated: project.md dropped\n(daemon seeds project.yaml)
    unpopulated --> ready: project agent populates the file
    unpopulated --> blocked: project agent fails/escalates

    ready --> working: planning agent writes tasks

    working --> working: task dispatch loop\n(see task status machine);\nnew intake → planner runs\nalongside the tasks
    working --> idle: all tasks committed

    idle --> working: unresolved review comment\nor failed check → new task\n(only when watching a PR)
    idle --> blocked: contested comment escalated\nto wolf, or the pre-review\npublish failed (remote behind/\ndiverged, push rejected)\n(only when watching a PR)
    idle --> ready: cron fires, or a pending\nintake file / task seed re-arms
    idle --> merged: every branch with commits has\na merged PR (none open/unresolved)
    merged --> ready: new intake file / task seed,\nor a human edit
    merged --> working: human edit

    blocked --> ready: wolf/human unblocks (replan)
    blocked --> working: wolf/human unblocks (resume tasks)
    blocked --> idle: wolf resolves a review-loop\nescalation, or decides work\nis no longer needed

    note right of unpopulated
      "unpopulated" is Status == ""
      (Project.Unpopulated), not a
      member of the Status enum.
    end note

    note right of idle
      idle covers what used to be two
      statuses ("done" and "reviewing").
      Whether an idle project is also
      being watched for PR review is a
      property of its DATA (review: true,
      or an unresolved pull_requests entry
      — see Project.WatchingPR), not a
      separate status value.
    end note
```

`status: stopped` is a human-requested pause layered on top of any of the
above — see [§4](#4-stopped-a-pause-not-a-normal-transition). `cleanup: true`
(→ archive agent) is a separate orthogonal side-flow — see
[§3](#3-the-cleanup--archive-side-flow-orthogonal-to-status).

### The enum

`internal/project/status.go` defines: `ready`, `working`, `blocked`, `idle`,
`stopped`, `merged`. There is also the "unpopulated" case: `Status("")`, which is
**not** one of the six valid enum values but is accepted by
`UnmarshalYAML` as a sentinel — `Project.Unpopulated()` reports `Status ==
""`. A project.md-derived seed (description only, no status) and a legacy
empty file both present this way.

`idle` merges what used to be two separate statuses, `done` and `reviewing`.
The daemon no longer needs a distinct status value to know whether an idle
project is still being watched for PR review — that's answered by
`Project.WatchingPR()` (`internal/project/project.go`), which is true when
either `review: true` is set (a human/agent declared the goal PR-shaped, even
before a PR exists) or at least one entry in `pull_requests:` hasn't reached
a terminal (`merged`/`closed`) state. This mirrors how "does this idle
project wake itself up on a timer" was already answered by whether `cron:` is
set, rather than by a status value — `idle` is the one resting state, and
what (if anything) is watching it is read from the project's own data, not
chosen from an enum.

### idle → merged (all PRs landed)

`merged` is the explicit terminal state for a project whose work has fully
landed. The daemon (`maybeTransitionMerged`, `internal/daemon/review.go`) moves
an **idle** project there — writing it as the daemon, so it doesn't retrigger
dispatch — when `Project.AllBranchesMerged` holds. It is checked when a review
agent session ends and on every idle dispatch observation (so `review: true`
can't leave a fully-merged project watching forever).

"All branches with commits" is decided per repo: a repo counts if it has a
recorded `pull_requests` entry (a PR implies commits) or if its branch is ahead
of its base (`git rev-list --count origin/<base>..HEAD`, probed only for repos
with no PR entry). Every counted repo must have a PR in state `merged`; any open
or unknown-state PR, a `closed`-only repo, or a commit-bearing repo with no PR
means unresolved work, and at least one PR must be merged. If the git probe
fails the project stays idle.

In `merged`, `WatchingPR()` is false even with `review: true`, the #review poll
is unregistered, and `dispatchProject` launches no agent. It is not a dead end:
a pending intake/seed file re-arms it to `ready` (same guard as idle), and a
human edit to `ready`/`working` leaves it through the normal routing. `:cleanup`
(§3) and `:stop` (§4) work from it like any other status.

### unpopulated → ready / blocked (project bootstrap)

A new project starts by dropping a `project.md` file (a free-form
description of the work) into `<root>/<project-name>/`. The daemon's
`handleIntakeFile`'s sibling, `handleProjectSeed`
(`internal/daemon/dispatch.go`), notices it and converts its content into a
description-only `project.yaml` seed — a file with `description:` set but no
`status:`, i.e. `Unpopulated()`. From there `dispatchProject` checks
`p.Unpopulated()` first and launches the **project agent**
(`launchProjectRootAgent`). The project agent's job is to turn that seed into
a populated file (setting `status: ready`) or, if the description isn't
actionable, escalate straight to `status: blocked`.

The session-end callback is `afterProjectSession`
(`internal/daemon/dispatch.go`), which is also this handoff's crash-loop
circuit breaker:

- File now populated (status set) → productive; the failure counter for this
  project is cleared and `dispatchProject` runs on the new state.
- Still unpopulated, the agent process itself failed to start/run
  (`waitErr != nil`) → an environment error retrying can't fix, so
  `transitionProjectBlocked` fires immediately, no retry consumed.
- Still unpopulated, clean exit but no progress → retried with backoff
  (`backoffPlanning`, shared with planning's retry step) up to
  `maxProjectRetries` (3), then blocked.

### ready → working (planning)

`dispatchProject`'s `switch p.Status` routes `StatusReady` to
`launchPlanningAgent`. The planning agent
writes `tasks/*.yaml` and is expected to flip the project to `status:
working` when done.

The planning prompt (`prompts/planning.tmpl`) asks for each
task's `depends_on` as a plain list of names and, beside it, a few-word reason
for every entry in `depends_on_reasons`, a map keyed by the dependency's name:

```yaml
depends_on:
  - add-healthz-handler
depends_on_reasons:
  add-healthz-handler: wires the new handler
```

The intake and seed paths repeat the request where they tell the planner to
write `depends_on`, and a re-plan that deletes a task removes its
`depends_on_reasons` entries along with its `depends_on` ones. The reasons are
informational: scheduling reads only `depends_on`, and the TUI shows the
reason on the edge of the Tasks pane tree.
A task file without the map is valid, and one naming a task that is not in
`depends_on` is kept as written.

Before that launch, `syncPlannedRepos` (`internal/daemon/repo_sync.go`) runs
once: it loads `last-planned.yaml` (`project.PlannedSnapshot`, a sidecar file
next to `project.yaml` — see `internal/project/planned_snapshot.go`), the
daemon's record of the project's intent fields (`description`, `repos`,
`new_repos`, `branch`, `cron`) as of the last successful plan, and diffs it
against the live file:

- Any repo present now that wasn't in the snapshot is cloned into the
  **already-provisioned** wsp workspace via `workspace.Manager.AddRepos`
  (`wsp repo add`, run with the workspace directory as its cwd) — the
  counterpart to `Create`, which is a no-op once a workspace exists and so
  can never pick up a repo added after the fact on its own. A project whose
  workspace predates this snapshot mechanism (no `last-planned.yaml` yet, but
  the workspace already exists) is *adopted*: every current repo is sent
  through `AddRepos` once unconditionally (`wsp repo add` is confirmed
  idempotent for a repo already present, so this is safe) so nothing the
  original `Create` call never saw is silently missed forever.
- Every changed intent field (not just repos) is rendered as a human-readable
  line and forwarded into the planning prompt as `runner.Plan.ProjectChanges`,
  so the agent knows what prompted this invocation instead of guessing.
- A failed `AddRepos` call is logged (`repo_sync_error`) and the snapshot's
  repo lists are deliberately **not** advanced, so the same addition is
  retried on the next planning cycle rather than silently dropped.
- On a genuinely first-ever plan (no snapshot, no workspace yet) this is a
  no-op beyond seeding the snapshot — `Create` is about to clone everything
  listed, so there's nothing to diff or add yet.

The daemon also scans `<project>/intake/*.md` (`pendingIntakeFiles`,
`internal/daemon/intake.go`) at launch time and forwards the list as
`runner.Plan.IntakeFiles` — see [`ready → working`, intake requests
below](#intake-requests-and-task-seeds) for the full contract.

The planning agent is launched by `launchPlanningAgent` and tracked under a
session key of its own, `planningSessionKey = projectPath + "#planning"`, not
the project's main slot (the bare project path the project and review agents
share; task agents have `#task:<name>` slots and the commit agent `#commit`). Two in-memory guards on `planningMu` go with it:

- `planningBusy` — the **one-planner-per-project** reservation. `beginPlanning`
  takes it *before* `runner.Start` (worktree provisioning can block for
  seconds) and only `afterPlanningSession` (via `endPlanning`) releases it, so
  any dispatch in that window — another intake file, the planner's own
  `project.yaml` write, a cron poke — logs `session_skip_duplicate` instead of
  starting a second planner. `reconcileSessions` re-takes it for a planning
  session adopted after a daemon restart.
- `planningOffered` — the intake files the current/last run was handed, so the
  daemon can tell intake that arrived mid-run (owed a follow-up run) from intake
  a run was given and left unprocessed (must not loop planning).

The separate slot is what lets planning run while tasks are in flight (see
[intake while working](#intake-while-the-project-is-working)). Planning still
waits for the main slot when it is held by a **project** agent (still
populating the file) or a **review** agent (writes the same control dir), and
a **cron re-plan** (`replan: true`) always waits for every task and commit
slot, and the commit reservation, to be free — a re-plan may delete or rewrite
tasks, which must not happen under a live task agent or an integration.
Those waits log `planning_wait_main_slot`; the holder's own session end
re-dispatches the project.

`afterPlanningSession` (`internal/daemon/dispatch.go`) first releases the
planning reservation, then acts as the mirror-image
circuit breaker of `afterProjectSession`, with the same three-way decision
table and its own counter, `maxPlanningRetries` (3), backed by
`backoffPlanning` (delay = `attempt * planningBackoffStep`, capped at
`planningBackoffMax`; `planningBackoffStep = 2s`, `planningBackoffMax = 30s`).
On success, `afterPlanningSession` also clears any pending `Replan` flag
(`clearReplan`) before dispatching — the run that just finished is what
satisfied the replan request.

#### after_plan hooks: judging the plan before dispatch

A project can name **plan hooks** in `project.yaml`, under
`pipeline.after_plan` (proposal
[M.2](../proposals/agent-extensibility.md#m2-recommended-named-hook-points)).
Each one is a declared agent kind of shape `project-hook`
(`~/.config/workingman/agents/<name>.yaml`), and together they review the
plan before any of its tasks starts. The code is `internal/daemon/hook.go`
and `hook_restart.go`. A project with no `after_plan` list behaves exactly as
described above.

- **When they run.** `afterPlanningSession` saw a productive run that left
  the project at `working`. Instead of `dispatchProject`, `startPlanHooks`
  resets every entry to `pending` and runs the hooks in order, one at a time.
  A planner that left the project anywhere else (it escalated to `blocked`,
  say) has no plan for them to judge, and the hook state is cleared.
- **How a hook runs.** Like planning, a hook runs in the control dir, with the
  project's source worktree mounted read-only (`:ro`). Its sandbox is
  `{stream}-hook-<kind>`, and its slot key is
  `projectPath + "#hook:after_plan:<kind>"`. It gets only its kind file's MCP
  servers and no policies, so it has no route to `github.com`. Its template
  sees planning's `prompts.Data` plus `.Extra` and `.HookResultPath`. It
  writes its verdict to the result file
  `<control dir>/hooks/after_plan/<kind>.yaml`:
  `result: pass | revise | block`, a one-line `summary`, and for a revise a
  `critique`.
- **State.** The daemon reads the result file when the hook's session ends
  and records progress in `<control dir>/hooks/after_plan.yaml`. That file is
  daemon-written only and holds one entry per hook (`pending`, `running`,
  `pass`, `revise` or `block`, with the prompt version it ran under), the
  revision count, and any revision still owed to the planner. The project's
  status stays `working`.
- **The hold.** While a plan is owed its hooks, `decidePass` admits no task.
  That covers a hook that is pending or running, a revision not yet made, and
  a planner in flight: a planner writes `working` before it exits, and the
  watcher would otherwise start tasks right away. A held project is not
  completed, and it is not blocked as stuck either. The commit queue keeps
  integrating. A planner does not start while a hook is judging the plan
  (`planning_wait_plan_hooks`).
- **pass**: the next hook runs. When the last one passes, the revision count
  resets and the project is dispatched as usual.
- **revise**: the planner is relaunched after `backoffPlanning`'s delay. It
  gets the hook's critique as `prompts.Data.Critique`, rendered near the top
  of `planning.tmpl` like `ProjectChanges`. When that run ends, the hooks
  judge the revised plan again from the first. Revisions are bounded by
  `maxPlanningRetries`: the revise that would be the third revision blocks the
  project instead (`hook_revise_exhausted`), and resets the count.
- **block**: the project blocks with
  `after_plan hook <kind> blocked the plan: <summary>`, and the wolf takes it.
  The verdict settles the run: the hooks after it do not run, and a human who
  unblocks the project has decided for the plan, so it is dispatched.
- **No verdict blocks.** A hook can end without a readable result file, with
  a broken sandbox, or past its `timeout:`. Any of these blocks the project
  (`after_plan hook <kind> failed: …`) and leaves the entry at `pending`, so
  the hook runs again once the project is unblocked. A kind the pipeline names
  that is missing, invalid, or of another shape blocks the project before any
  hook runs. It is never skipped.
- **Restart, stop, cleanup.** `reconcileSessions` adopts a live hook session
  in its slot and gives it the hook's end callback. A session whose kind is
  no longer registered is adopted as `unknown`, allowed to finish, and then
  blocks the project. At startup and in `enforceStopped`, an entry at
  `running` with no session is reset to `pending`
  (`releaseOrphanedHooks`, which does the same at every hook point). `stopped` and `cleanup` kill hook sessions,
  and their end callbacks put the entry back to `pending`. `resumePlanHooks`,
  called from the `working` routing, then runs whatever is still owed after a
  restart, a `:start`, an unblock or a finished cleanup. That is an unjudged
  hook, or the planner for a revision a hook asked for before the daemon went
  down. The reaper treats a hook as done once its result file exists, and
  force-closes it past `sessionDoneGrace`. A verdict already written survives
  that forced close.

See [how to write a plan hook](../how-to/project-hooks.md).

#### Intake requests and task seeds

A human queues new work into an existing project by dropping a markdown file
into `<project>/intake/`. `handleIntakeFile` (`internal/daemon/intake.go`)
gets a planner onto it immediately, whatever the project's status:

- **working** — the status is left alone and the project is dispatched
  directly; planning launches beside the running tasks (next subsection).
- **idle / merged / blocked / ready** — flips the project to `status: ready`
  (clearing any `blocked_reason`), which routes to planning.
- **a planner is already running** — nothing is written and no second planner
  starts (`intake_queued … deferred=planning_in_flight`); the follow-up run
  after the current one ends picks the file up.

The planning agent itself reads each pending file directly
(via `.IntakeFiles`, listed in its prompt) and is responsible for creating the
task(s) it describes and renaming the file to `*.processed` once done, so it
is never offered again. This is deliberately simpler than the old
`:task`-command design it replaced: the daemon does no on-disk seed
conversion, and the intake file itself — not yet renamed — is the durable
record of "there is unplanned work here."

A hand-written **task seed** (a task file with a blank `name:` but a filled-in
`description:`) is still honored as a legacy path: `taskgraph.Load`
(`internal/taskgraph/graph.go`) excludes it from the graph entirely (it has no
name and no place in the DAG yet) but counts it via
`HasPendingSeed()`/`hasPendingIntake()`, which `dispatchProject` uses to
re-arm planning for an **idle**/**merged** project whose intake/seed-triggered
`ready` flip was clobbered (e.g. by a review agent's own status write) or whose
planning run left a file unprocessed (the orphan-recovery check, logged
`seed_replan`, right before the main status switch).

#### Intake while the project is working

Previously intake on a `working` project stranded: the `ready` flip routed to a
planning launch that shared the main session slot with the running task/commit
agent, got dedup-skipped, and the planner's eventual `working` write — or the
task loop's own — meant nothing re-checked intake until the project went idle
and the file was touched again. Now:

1. `dispatchProject`'s `working` branch checks `unofferedIntake` (pending
   intake no planning run has been handed) and, if there is any, logs
   `intake_plan_while_working` and calls `launchPlanningAgent` **before**
   `dispatchNextTask`. The planner runs in its own slot; running task/commit
   sessions are not touched, and ready tasks keep being dispatched. The
   project stays `working` throughout (the planner writes `working` again when
   it finishes, as `planning.tmpl` already instructs).
2. Intake landing while a planner is running is not handed to it. When the
   run ends, `afterPlanningSession` sees the project off `ready` (productive)
   and re-dispatches it; the `working` branch finds the new, unoffered file
   and starts the **follow-up run**. On a `ready` project the normal retry
   path covers it, and on an idle one `seed_replan`.
3. A file a run *was* handed but left unprocessed is logged as
   `planning_intake_unprocessed` and is **not** relaunched on a working project
   — that would be the unbounded loop the circuit breaker exists to prevent
   (there is no `status: ready` cycle to count against). It is re-armed once
   the project comes to rest (`seed_replan`), which goes through the normal
   breaker.
4. While a planner is in flight, task dispatch defers the graph-wide decisions
   a half-written plan could get wrong (`dispatch_deferred_planning`):
   completing the project when every task is committed, blocking on a
   task-graph load error (a new task whose `depends_on` names one not written
   yet), and blocking on "no ready tasks remain". `afterPlanningSession`'s
   re-dispatch makes those calls against the finished graph.
5. The review agent stands aside while a planner is in flight
   (`dispatchReviewAgent`/`onReviewPoll`), and `afterReviewSession` re-runs
   dispatch on a clean pass if intake is pending, so intake that landed
   mid-review is not left to the next file touch either.
6. The reaper's stage-complete check for a planner on a project that was
   already `working` also requires that the intake it was handed is
   processed (`plannerOwesIntake`), so a planner mid-run alongside tasks is
   not mistaken for a finished one.

### working → task dispatch loop → idle

`StatusWorking` routes to `dispatchNextTask`
(`internal/daemon/dispatch.go`), which loads the task graph
(`internal/taskgraph`) for the project and:

1. If `g.AllCommitted()` → `transitionProjectComplete` (see below).
2. Else if some task is stuck at `status:success` (task agent finished, no
   commit agent has run yet — the interrupted task→commit recovery case) →
   resume by launching the commit agent for it.
3. Else if `g.Ready()` is non-empty → dispatch the first ready task.
4. Else → log `no_ready_tasks` and wait (nothing dispatchable right now).

The full task-level loop that fills in step 2/3 is the subject of
[§2](#2-task-status). Once every task in the graph reaches `committed`,
`transitionProjectComplete` (`internal/daemon/review.go`) decides whether the
project settles idle-and-watching or idle-and-not-watching:

```go
func (d *Daemon) transitionProjectComplete(projectPath string, p *project.Project) {
    if d.scheduler != nil && p.WatchingPR() {
        d.transitionProjectIdleWatching(projectPath, p)
        return
    }
    d.transitionProjectIdle(projectPath, p)
}
```

Both branches write `status: idle` — the only difference is whether
`ensureReviewPoll` gets called. `p.WatchingPR()` is true when either
`review: true` was set explicitly (a human/agent said "this is PR-shaped") or
`pull_requests:` already has an unresolved entry (a fix-cycle return through
here must keep watching the same PR, not drop it). Absent both, the project
settles plain idle — there is no automatic probing for a PR that might exist;
a human starts the loop later via `:review`. The PR-resolution loop is
poll-driven (`d.scheduler`), so a scheduler-less daemon (tests, or a
deliberately simplified deployment) never arms it and keeps the plain-idle
behavior regardless of `WatchingPR()`.

#### before_idle hooks: judging the project before it goes idle

A project can name hooks under `pipeline.before_idle` in `project.yaml`
(proposal
[M.2](../proposals/agent-extensibility.md#m2-recommended-named-hook-points)):
declared kinds of shape `project-hook` that judge the finished work before
the project completes. The code is `internal/daemon/hook_idle.go`. A project
with no `before_idle` list completes exactly as described above.

- **When they run.** A scheduling pass (`decidePass`) finds `AllCommitted()`
  and would call `transitionProjectComplete`. `idleHooksDecision` holds the
  completion instead, and `startIdleHooks` runs the hooks in order, one at a
  time. They run like `after_plan` hooks: in the control dir, the source
  mounted read-only, slot `projectPath + "#hook:before_idle:<kind>"`, result
  file `<control dir>/hooks/before_idle/<kind>.yaml` with
  `result: pass | fail`, a `summary`, and for a fail a `tasks:` list.
  `.HookPoint` is `before_idle` in the template.
- **State.** `<control dir>/hooks/before_idle.yaml`, daemon-written only: an
  entry per hook (`pending`, `running`, `pass`, `fail`), the fingerprint of
  the committed graph they judge (`graph:`, task names and their
  `completed_at`), and `rounds:`, the fails that added tasks since the hooks
  last passed. A pass on a graph that has since changed (a new task, a
  re-plan) does not count: the hooks judge the new graph from the first.
  While the hooks run, every pass that finds the graph committed logs
  `dispatch_deferred_idle_hooks` and does nothing. The status stays where it
  was.
- **pass**: the next hook runs. After the last, `rounds` resets and a
  completing pass calls `transitionProjectComplete` (idle, watching or not).
- **fail**: the daemon writes the tasks the result lists as `ready` task
  files, the same shape the review agent writes when it turns PR feedback
  into tasks: `status: ready`, `attempts: 0`, `model: default`, and
  `source: {kind: hook, ref: <kind>}`. Names are slugified to the work
  stream's budget and made unique (`api` becomes `api-2` when `api`
  exists). `depends_on` may name existing tasks or the hook's other tasks;
  any other name is dropped (`hook_task_dep_dropped`). The project stays at
  `working`, or goes back to it from `idle`, and is dispatched. When those
  tasks are committed, the hooks judge the project again.
- **What blocks.** A fail that lists no usable task blocks the project
  (`before_idle hook <kind> failed the project and listed no task to fix it:
  …`). So does the fail that would be round `maxIdleRounds + 1` (3 rounds of
  tasks are allowed), which writes none of its tasks and resets the count. A
  hook with no readable verdict, a broken sandbox or a timeout blocks the
  project with its entry back at `pending`. A kind the pipeline names that is
  missing, invalid or of another shape blocks it before any hook runs. Once a
  human unblocks the project, the hooks that have not passed run again.
- **Restart, stop, cleanup** work as for `after_plan` hooks: a live session
  is adopted with its end callback, a `running` entry with no session goes
  back to `pending` (`releaseOrphanedHooks`), and `stopped` and `cleanup`
  kill the session and put its entry back to `pending`. The next completing
  pass runs the hooks again.

See [how to write a project hook](../how-to/project-hooks.md).

#### The upstream-merge poll (while `working`)

A `working` project that has not set `merge_upstream: false` (and runs with
worktrees enabled) also has a merge poll, `@every 15m`: the daemon fetches each
repo's origin base branch and, when the project branch lacks its tip, launches
the merge agent, which asks the operator before writing a `merge-upstream-*`
task. The poll is dropped when the project leaves `working`. It changes no
status itself. `:merge` (the `merge_now` flag) runs the check immediately; it
is accepted in any status but follows the same guards, so on a non-`working` or
opted-out project it only records a skip reason (`merge_poll` in the snapshot).
See [agents.md § 13](../reference/agents.md#13-merge-agent).

### idle-and-watching → working / blocked / idle (the PR-resolution loop)

`transitionProjectIdleWatching` (`internal/daemon/review.go`) writes
`status: idle` and calls `ensureReviewPoll`, which registers the project's
`#review` scheduler entry and kicks an immediate review-agent run.

**The daemon publishes before every review.** Invariant: a watched project's
review agent never runs with committed-but-unpublished work. Every launch —
the completion transition and a restart re-arm (`ensureReviewPoll`), poll
ticks (`onReviewPoll`), `:review` kicks (`forceReviewNow`) — goes through
`dispatchReviewAgent`, which, for a `WatchingPR()` project that is not busy,
takes the commit reservation as `#publish` (so `projectBusy` holds and no
task admission or integration can start) and hands off to
`publishThenReview`. That runs `publishAhead` (`internal/daemon/publish.go`)
off the scheduling goroutine under the project's worktree lock: per repo,
`hostgit.CheckAhead` against the pinned URL, then

- **ahead** (including not on the remote yet — a first publish, which records
  the upstream) → pushed through `pushProjectBranch` and verified;
- **in-sync** → nothing pushed;
- **behind** or **diverged** (someone pushed to the PR branch: a reviewer's
  "Commit suggestion", GitHub's "Update branch") → nothing pushed; the publish
  fails with a precise reason ("remote <b> is ahead of local (<remote> vs
  <local>) … fetch/rebase needed");
- a **rejected push** → fails with git's output.

A dirty shared checkout is audit-warned (`publish_dirty`) and pushed anyway:
what is published is the branch's commits. On success the review agent is
launched — from the project as it is on disk then; one that left
idle-and-watching meanwhile is left for the next dispatch
(`review_publish_skip_launch`) — and what each repo's publish did is kept for
the state snapshot as `review_poll.last_publish` (`repo`, `sha`, `state`:
`created` / `fast-forwarded` / `in-sync`, `at`). On failure
(`review_publish_failed`) the project is blocked with the reason, the
`#review` poll unregistered and the review state cleared: no review agent
runs. So the review agent finds every committed fix already on the PR, opens
the PR itself on a first publish, and never creates push tasks.

The poll (`onReviewPoll`) uses a **change-detection gate** to avoid running
an expensive review agent on every tick: `reviewPRFingerprint` reads each
watched PR's head SHA, state, latest comment/review ids, review-thread counts
and check states over the daemon's github-only MCP gateway (no sandbox, no
`gh`) and hashes them with `project.PRsFingerprint` (the gateway and session
lifecycle and the audit events are in
[docs/explanation/mcp-gateway.md](mcp-gateway.md#the-daemons-own-gateway-pr-fingerprint-check)).
That is compared with the **baseline** taken after the last clean reconcile (`recordReviewBaseline`):

- **quiet** — MCP fingerprint equals the baseline: the cadence steps one rung
  slower and the review agent is *not* launched (`review_poll_quiet`).
- **changed / no baseline** — the agent runs and the cadence snaps back to the
  fastest rung (`review_poll_fired reason=changed|no_baseline`).
- **unverified** — the MCP fingerprint is unavailable (gateway/session down, a
  tool call failed, or no PR recorded yet). The gate fails open — the agent
  runs, so no signal is hidden — but the cadence *still* steps one rung slower
  (`review_poll_fired reason=unverified`) rather than re-running the agent
  every 2m indefinitely. This is safe because each such tick does run the
  agent, which sees the full PR state; the backoff only bounds how quickly new
  activity is noticed (at most one top rung, or immediately on `:review`).

The baseline prefers the MCP probe and falls back to the fingerprint the
review agent records under `pull_requests[].fingerprint` in `project.yaml`
(same canonical shape, directly comparable). After a daemon restart the
in-memory baseline is seeded from that agent-recorded fingerprint, so a quiet
PR is not re-reviewed just because the daemon restarted. A new baseline that
differs from the previous one also snaps the cadence back to fast — that is
how change is detected while the MCP probe is down. The backoff ladder,
`reviewPollSpecs`, is:

```
@every 2m → 4m → 8m → 16m → 32m → @every 1h (capped)
```

A `:review` command on an already-watching project sets `ReviewNow`, which
`forceReviewNow` uses to bypass the gate and dispatch immediately, resetting
the cadence. `:review` on a plain-idle project instead sets `review: true` to
start the loop.

`afterReviewSession` (`internal/daemon/review.go`) is where the loop's
outcome is decided. The review agent always leaves the project at exactly one
of three statuses, but since `idle` no longer distinguishes "still watching"
from "done" by itself, `afterReviewSession` re-derives that from
`WatchingPR()`:

- **`idle`, still watching** (`WatchingPR()` true) → the PR is clean this
  cycle (or there's no PR yet with `review: true` still watching). The
  fix-cycle counter resets, a fresh fingerprint baseline is recorded, and
  polling continues (already armed; nothing more to do).
- **`working`** → the review agent turned an unresolved review comment or a
  failed check into one or more new tasks. (A `working` whose only new ready
  tasks are push tasks — an older prompt, or a hand-written one — is not a fix
  cycle: `pushOnlyCycle`, `review_push_cycle`; the counter is not bumped and
  the project is revisited to run them.) The poll is unregistered while
  those tasks run (`clearReviewPolling`; a fresh baseline is taken only once
  the project returns to idle-and-watching), and a **fix-cycle counter**
  (`reviewFixCycles`) is bumped. If it exceeds `maxReviewFixCycles` (10)
  *consecutive* fix cycles that never converged back to a clean poll, the
  project is blocked instead ("PR review produced N consecutive fix cycles
  without converging; needs a human"). Otherwise `revisitProject` dispatches
  the new tasks per §2.
- **`idle`, not watching, or `blocked`** → the loop is over (every PR merged
  or closed and `review` isn't forcing further probing, or the review agent
  escalated a contested comment it can't resolve on its own). Polling stops,
  review state (`reviewFinger`/`reviewBackoff`/`reviewFixCycles`/
  `reviewErrors`) is cleared, and the project's new status is routed
  normally (idle → nothing further; blocked → wolf).

A non-nil `waitErr` (the review agent's *process* failed — most commonly its
sandbox couldn't be created, e.g. a github MCP auth problem) is **not**
treated as a clean "nothing to do" tick: it would otherwise be
indistinguishable from an unchanged idle-and-watching state. Consecutive
crashes are counted (`reviewErrors`) and once they reach `maxReviewErrors` (5)
the project is blocked with a diagnostic pointing at the likely cause.

While a project sits idle-and-watching, a human (or another agent) can still
queue manual tasks. `dispatchProject`'s `StatusIdle` case calls
`dispatchPendingTasks` first — if there's pending task work it dispatches
that (using the project's single agent slot; the project stays idle) and
returns before touching the poll. Only when there's nothing pending, and only
when `WatchingPR()` is true, does it fall through to (re-)arming the
`#review` poll.

### blocked → wolf → ready / working / idle

`StatusBlocked` routes to `launchWolfAgent`
(`internal/daemon/dispatch_lifecycle.go`). The wolf runs as an **interactive**
agent (`internal/daemon/reaper.go: strandedVerdict` explicitly never reaps it
on an idle timeout — it may sit waiting on a human indefinitely) under its
own session key (`wolfSessionKey`, a `#wolf` suffix) so it can run in tandem
with whatever else the project's main slot is doing, and it dedups against
that key rather than the project's.

With an `AcpLauncher` (the production wiring) the wolf is a **persistent ACP
session** — `acp-wrapper --persistent` in its own `<work-stream>-wolf` sandbox
— rather than a host terminal tab, so the TUI, the daemon and messaging channels
can share its conversation; `orch daemon --wolf-host` keeps the old host wolf, opened
in a new terminal tab titled after the project. See
[agents.md §5](../reference/agents.md#5-wolf-agent) for the trade-offs (what the sandboxed wolf can't see) and the
full lifecycle. The session-end edge in this diagram is therefore defined by the
wrapper, not by a tab closing: the ACP wolf's session ends — firing the
`onEnd` → `revisitProject` callback — once the project has stayed out of
`blocked` for the unblock grace (default 2m), after 24h with no ACP traffic, or
when the agent/wrapper exits. Its first turn finishing (typically by asking the
user a question) is not an end, and a re-block inside the grace keeps the
existing wolf rather than ending it. After a daemon restart `reconcileSessions`
re-adopts a live wolf under the wolf key (not the project's main slot).

**Wolf start/end notifications.** When channels are configured
(`docs/how-to/channels.md`) the wolf's lifecycle is also announced on the `wolf` topic,
outside the state machine — it never changes a status and never blocks dispatch.
Once `launchWolfAgent` has actually started a session (a failed launch and the
session-dedup no-op announce nothing) the daemon sends, asynchronously,
`🐺 wolf is running for <work-stream>` with the blocked reason and failed tasks;
the message id is recorded so a *reply* reaches that wolf's conversation. When
the wolf session ends — the same `onEnd` that triggers `revisitProject` — it
sends `🐺 wolf finished for <work-stream>: project now <status>` (status re-read
from `project.yaml`), but only if the start message went out. At most one start
message goes out per work stream per `notify.wolf_start_interval` (default 10m),
so a block → wolf → re-block loop cannot spam the chat. The plain "Project
blocked" notification (wildcard routes) is unchanged.

`launchWolfAgent` reads back a durable `blocked-session.yaml` record
(`project.BlockedSessionPath`, `internal/project/blocked_session.go`) if a
prior wolf invocation left one, and folds its `Summary`/`Attempted` fields
into the new session's context — so a repeat invocation of the same block (or
a fresh one) starts from what was already learned rather than re-deriving
context from scratch. The wolf itself decides how to resolve the block, and
the session-end callback simply `revisitProject`s — the daemon has no
wolf-specific routing; whatever status the wolf leaves on disk is dispatched
exactly like any other observation. Per its prompt
(`prompts/wolf.tmpl`), the wolf's exit status depends on
what kind of block it was resolving:

- A project blocked before it was ever populated (no tasks, empty
  `repos`/`branch`) → gather the missing details from the user, fill in the
  project fields, and set `status: ready` so planning can run.
- A review-loop escalation (contested comment, a check that won't converge,
  too many fix cycles, or a wedged review-agent sandbox) → almost always
  back to `status: idle` with `review`/`pull_requests` left exactly as they
  were — resuming the PR watch is a side effect of that data being intact
  when the daemon next observes the project idle, not a status the wolf
  chooses, and it lets the review agent re-derive fix tasks itself rather
  than the wolf hand-authoring them. `working` is only correct if the wolf
  deliberately wants to author and dispatch fix tasks itself; clearing
  `review`/leaving every PR merged-or-closed (with `status: idle`) only if
  the PR work is genuinely finished and no more watching is wanted.
- Any other block (e.g. a task's retries exhausted) → typically `ready` (fresh
  plan) or `working` (resume the task graph) after fixing whatever the
  individual task/project files needed.

Any project-root agent (project, planning, task, commit) that fails to
*launch* also routes here via `transitionProjectBlocked`, as does a
`taskgraph.Load` structural error (unknown dependency, cycle, duplicate
name — see §2), a harness the daemon's registry does not know (a project
`harness:` at planning, or a task's effective harness when the task graph is
loaded — see §2) and a task's retry-budget exhaustion. `transitionProjectBlocked`
persists `blocked_reason`, notifies the user, unregisters the `#review` poll
if one was running, clears in-memory review state, and launches the wolf —
uniformly, regardless of which caller triggered the block.

### idle and the cron-driven recurring cycle

`idle` is terminal for the *automatic* cycle in the non-cron case, but two
things keep it from being a dead end:

- **Manual tasks after completion.** `dispatchProject`'s `StatusIdle` case
  still calls `dispatchPendingTasks` — a human can append tasks to a finished
  project and they still run; a fully-committed graph is a no-op so a truly
  finished project stays idle (this path never re-runs the completion
  transition, so it can't spuriously start or drop a PR watch).
- **Cron replan.** A project with a live `cron:` schedule treats idle as its
  *resting* state between cycles, not a final state. See below.

Cron scheduling is registered per-project by `registerCronIfAny`
(`internal/daemon/dispatch.go`), called from `dispatchProject` before status
routing runs. Every cron schedule must declare a stop condition —
`cron_until` (an RFC3339 deadline) or `cron_max_runs` (a cycle count,
`project.CronMaxRuns`/`CronRuns`) — checked by `Project.CronUnbounded()`; a
schedule with neither is refused and the project is immediately blocked so a
human fixes the file (no default deadline is invented). A schedule whose stop
condition has already tripped (`CronStopReason()` non-empty) is not
registered (and any stale registration is dropped), so a daemon restart can't
revive an expired schedule.

The recurring cycle, driven by `onCronFired`
(`internal/daemon/dispatch.go`) on each firing:

1. **Entry check** — if the stop condition is already met on disk, unregister
   and stop; no work is attempted.
2. **`requestCronReplan`** decides whether this firing should start a new
   cycle. It only rewrites the project (`status: ready`, `replan: true`) when
   the project is **idle and not watching a PR** (the recurring case: last
   cycle finished, start the next) or **`status == ready`** (planning hasn't
   run yet, or is being retried; treat this firing as a re-plan request).
   Every other case is left alone on purpose:
   - `working` — tasks are running; rewriting the status mid-flight would
     re-plan the graph out from under live task agents. The firing falls
     through to the ordinary recovery poll instead.
   - `blocked` — needs a human/wolf; re-planning would silently paper over
     the failure and lose `blocked_reason`.
   - `idle` **and** `WatchingPR()` — a PR is still open, or one is expected.
     Re-planning out from under an active review loop would strand it, so
     this is treated the same as "not idle" here even though the status
     value is the same as the truly-resting case.
   - `cleanup: true` or `archive: true` — the project is being wound down;
     nothing to re-plan.
   A firing that starts no cycle logs `cron_run_not_counted` and still calls
   `revisitProject` (the poke is useful even without a full cycle) but is
   **not** charged against `cron_max_runs`.
3. **Count** — only a firing that *did* start a cycle (`requestCronReplan`
   returned `""`) is charged: `countCronRun` re-reads the file (to avoid
   clobbering the replan write just made) and increments/persists
   `cron_runs`.
4. **Exit check** — the stop condition is re-evaluated against the
   post-increment count; if it now trips, the schedule unregisters. This is
   why the Nth run still completes its cycle: the schedule stops *after* the
   Nth run, not instead of it.

`transitionProjectIdle` (`internal/daemon/dispatch_lifecycle.go`) is the
counterpart that must NOT unregister a live recurring schedule: it only
unregisters cron when the project isn't recurring (`Cron == ""`) or the
schedule has expired (`CronExpired()`) — otherwise idle would be a one-shot
dead end for every cron project. The `#review` poll, by contrast, is always
unregistered when a project settles idle-and-not-watching — the PR loop (if
any) is finished regardless of cron.

### Missed schedules, sleepy-head and catch-up

robfig/cron fires at most one late tick after a sleep and none for a daemon that
was down, so the daemon keeps its own history (`cron_missed.go`, persisted via
`WithCronState`): per project, `LastFired` (stamped by `onCronFired` through
`recordCronFire`) and an `Observed` baseline so a brand-new schedule doesn't
"miss" ticks from before it existed.

- **Detection.** `detectMissedAtStartup` runs before `scheduler.Start`;
  `sleepWatchLoop` samples the wall clock and on a gap of more than twice its
  interval calls `detectMissedTracked`. Both use `evaluateMissed`, which counts
  ticks in (baseline, now] with `scheduler.TicksBetween` and folds them into one
  `MissedSchedule` per project. Projects whose stop condition has tripped are
  skipped. A later firing drops the record.
- **Power.** While the daemon is power-paused (battery, `--require-ac`), each
  cron firing is recorded as a missed tick instead of running `onCronFired`.
- **sleepy-head.** After startup `launchSleepyHead` opens the interactive
  sleepy-head agent (session key `sleepy-head`, no project) if anything is
  behind, at most one at a time, never on battery, and log-only without a
  runner. With an ACP launcher it is a persistent acp-wrapper session in the
  `sleepy-head` sandbox (scratch cwd outside the roots, the behind projects'
  orch dirs writable); like the workingman agent it is not detachable, so it
  ends with the daemon.
- **Catch-up.** `orch catchup <project.yaml>` (`RequestCatchup`) writes a
  `catchup-request` marker next to the project file; the watcher hands it to
  `handleCatchup`, which consumes it and calls `catchUpProject`. That fires
  `onCronFired` exactly once, and only while the project is still recorded as
  behind, so duplicate events and stale requests are no-ops. A busy project
  (`working`/`blocked`) clears its record but starts no cycle and is not charged
  against `cron_max_runs`.

## 2. Task status

### Diagram

```mermaid
stateDiagram-v2
    [*] --> ready: planning agent creates task
    ready --> running: daemon dispatches task agent\n(dependencies all committed)
    running --> success: task agent reports success
    running --> failed: task agent reports failure,\ncrashes, or is reaped
    running --> blocked: task agent reports blocked

    failed --> ready: attempts < 3, retried
    failed --> [*]: attempts >= 3,\nproject → blocked (wolf)

    success --> failed: a task gate fails\n(pipeline.task_gates)
    success --> committed: commit agent commits
    running --> committed: daemon pushes the branch\n(push task, no agent)
    committed --> [*]: next ready task dispatched,\nor project completes

    blocked --> [*]: project → blocked (wolf),\nno automatic retry

    running --> ready: launch failed, project stopped,\nor agent lost across a daemon restart

    note right of running
      The daemon writes "running" itself at
      dispatch. A session-end callback that
      finds status still "running" or "ready"
      (agent crashed / never started)
      is handled identically to "failed".
    end note
```

### The enum

`internal/task/task.go` defines: `ready`, `running`, `success`, `failed`,
`blocked`, `committed`. Unlike project status there is no "unpopulated"
sentinel for tasks — a task file with a blank `name` and a non-blank
`description` is instead a **pending seed** (`internal/taskgraph/graph.go:
Load`), excluded from the graph entirely (not even loaded as a `Task`) until
the planning agent gives it a real name. `taskgraph.Graph.HasPendingSeed()`
exposes this so the daemon can re-arm planning for an orphaned seed sitting
on a resting (`idle`) project (`dispatchProject`'s pending-seed re-arm check,
`internal/daemon/dispatch.go`).

### ready → running (dispatch)

The **task graph** (`internal/taskgraph/graph.go`) is a pure snapshot of
`tasks/*.yaml`, computed fresh from disk every time the daemon needs it — it
is never cached across dispatch decisions. `Graph.Ready()` returns tasks
whose `status == ready` **and** every dependency (`depends_on`) is
`committed`; a task already running or finished is never re-included
regardless of its dependency state.

A scheduling pass, `schedule` (`internal/daemon/schedule.go`), decides what
starts. First the **commit queue** (`taskgraph.Queued`: tasks at `success`,
FIFO by `succeeded_at`, and in a project with task gates only those whose
gates have all passed, see [task gates](#task-gates-success--queued-or-back-to-ready))
gets its head integrated, unless an integration is
already in flight for the project. **Push tasks** (`task.IsPushTask()`,
`Source.Kind == "pr-push"`, now manual/legacy — see
[push tasks](#push-tasks-the-daemon-publishes)) carry no code work of their
own — they only publish the project branch — so a ready push task with its dependencies committed joins that
queue directly, skipping the task-agent phase. At the queue head it gets no
agent at all: the daemon runs it itself (`startPushTask`,
`internal/daemon/push.go`) — see
[push tasks](#push-tasks-the-daemon-publishes). Then `Graph.Runnable` admits
ready tasks, in name order, up to the project's `max_parallel_tasks`
(default 5) minus the tasks in flight (`running` or `success`), within the daemon's global `--max-parallel-tasks`,
and never two whose independence hints overlap (a task with no hints overlaps
everything). Each goes to `launchTaskAgent`, which starts a task agent in the
task's own worktree, in a session slot of its own. With the default limit of
1 this is the old one-task-at-a-time pipeline.

**The daemon writes `status: running` itself**, at dispatch
(`markTaskRunning`, `internal/daemon/dispatch_lifecycle.go`), before the agent
session is launched — task agents are not asked to. That is what the TUI and
the state snapshot show for as long as an agent owns the task (they render the
task file verbatim), and what keeps `Ready()` from picking the task a second
time. The write goes through `task.Update` and only moves a task still at
`ready` on disk, so every other field is preserved and a stale in-memory copy
can't clobber a status someone else has since written. A push task is marked
the same way when the daemon starts pushing it. The other direction,
`running → ready` (`releaseRunningTask`), happens only when no agent is
working the task and no session-end callback will judge the run, and never
costs a retry attempt:

- the launch fails after the write (`launchTaskAgent` / `launchCommitAgent`
  undo it; the project blocks as before);
- the project is `stopped` (`afterTaskSession`/`afterCommitSession`'s
  stopped guard), so `:start` re-dispatches the task;
- the daemon restarts: `startupScan` first releases any task still at
  `running` that no adopted session is working (`releaseOrphanedTasks` — its
  agent died while no daemon was watching), and an adopted task/commit
  session's end callback releases its task before re-dispatching, since the
  original `afterTaskSession` callback died with the previous daemon. A push
  task at `running` has no session at all — the daemon itself was pushing it —
  so it is released (`push_interrupted`) and simply re-run; the push is
  idempotent.

A save failure on the running write is logged (`task_save_error`) and the
launch goes ahead; the task then simply shows `ready` for its run, as it did
before the daemon wrote the transition.

Structural graph errors — an unknown dependency, a dependency cycle, or a
genuine duplicate task name — are **not** repairable per-file and abort
`taskgraph.Load` entirely; `loadTaskGraph` (`internal/daemon/dispatch.go`)
responds by blocking the whole project for the wolf rather than silently
stranding it.

A task whose `harness:` the harness registry does not know is not a load
error: `taskgraph.Load` (with `taskgraph.WithHarnesses`) reports it as a
per-task warning (`Graph.HarnessErrors`). `loadTaskGraph` then blocks the
project with that reason (`taskgraph_harness_error`) when such a task can
still launch (it is not `committed`), and likewise when the project's own
`harness:` is unknown and a task without one would inherit it. This happens
before the scheduling pass cuts any worktree, where it used to surface as a
failed launch. Planning makes the same check on the project `harness:`
before it starts (`planning_harness_error`); see
[project-yaml.md § harness](../reference/project-yaml.md#harness). A cosmetically-invalid name (blank, not kebab-case, or too
long), by contrast, *is* repaired in place (slugified, deduped) with a loud
`Warnings()` entry — one bad task file must not abort every other task in the
project.

"Too long" is measured against the **project's** budget,
`task.MaxNameLenFor(<work-stream>)`, not the context-free `task.MaxNameLen`:
the task name is only half of the sandbox name `<work-stream>-<task-name>`,
and it is that composite sbx caps at 63 characters. A name that fits
`MaxNameLen` but not the project's budget used to load clean and then fail
`sbx create` on every relaunch, so the task could never run and the daemon
retried it forever. Shortening appends a short digest of the full name rather
than just chopping the tail, so two long names sharing a prefix can't collapse
onto one task identity — and `runner.SandboxNameFor` re-applies the same cap
to whatever it derives, which makes an over-long sandbox name unreachable no
matter which agent wrote the name or which kind suffix gets added later.

### running → success / failed / blocked

`afterTaskSession` (`internal/daemon/dispatch_lifecycle.go`) is the single
place task-level transitions are decided, and it runs **only** on the task
agent's session-end callback — task files are deliberately not
fsnotify-watched for lifecycle purposes (`handleTask` only logs), to avoid a
race where an agent writes `status:success` and exits before the daemon's
session tracker observes the session ending.

- **`success`** → the task joins the commit queue (see below). In a project
  with `pipeline.task_gates`, the gates run first
  ([task gates](#task-gates-success--queued-or-back-to-ready)).
- **`failed`, `running`, or `ready`** → `handleTaskFailure`. `running` (the
  daemon's dispatch-time mark) or `ready` (that mark failed to save) mean the
  agent's session ended without ever writing a terminal status (it crashed,
  or never started) — treated identically to an explicit `failed`. The retry
  resets the task to `ready` and relaunches it, which marks it `running`
  again.
- **`blocked`** → the agent decided it can't proceed. The task's sandbox is
  retained (`retainSandbox`, sets `save_sandbox: true`) so the wolf can
  inspect it, and the project is blocked immediately — **no retry** regardless
  of `Attempts`.
- **`committed`** → invariant violation (task agents must never commit
  directly) — the project is blocked to surface the bug rather than silently
  accepting it.

`internal/daemon/reaper.go` is the backstop that guarantees a session
actually reaches this callback even if the agent process wedges: a session
whose task has already reached a terminal-for-its-stage status
(`success`/`failed` for a task agent, `committed` for a commit agent) but
whose wrapper hasn't exited within `sessionDoneGrace` (90s) is force-closed
(`reapCauseStageComplete`); one that has produced no ACP stream activity for
longer than `sessionIdleTimeout` (default 20 minutes) is force-closed as a
mid-turn hang (`reapCauseIdleTimeout`). Either way, closing the session
unblocks the same `afterTaskSession`/`afterCommitSession` path a clean exit
would have taken.

### failed → ready (retry) or → blocked (exhausted)

`handleTaskFailure` (`internal/daemon/dispatch_lifecycle.go`) is a strict
attempt-budget check against `maxTaskAttempts` (3):

```go
if t.Attempts >= maxTaskAttempts {
    // retain sandbox, transitionProjectBlocked, return
}
// bump Attempts, status → ready, clear FailureReason, save, relaunch task agent
```

So a task's 1st, 2nd, and 3rd failures (`Attempts` 0→1, 1→2, 2→3) are retried
by resetting it to `ready` and relaunching a task agent; once `Attempts`
reaches 3 *before* this failure is even processed (i.e. this would be the
4th attempt), retries are exhausted, the sandbox is retained for inspection,
and the whole project blocks — a single task's terminal failure blocks
everything else in the graph too, since nothing downstream of it can ever
have its dependency satisfied.

### Task gates: success → queued, or back to ready

A project can put **task gates** between a task agent's `success` and the
commit queue, by listing them in its `project.yaml`:

```yaml
pipeline:
  task_gates: [security-review, test-coverage]
```

Each gate is a declared agent kind of shape `task-gate`
(`internal/agent/declared.go`): a kind file in the daemon's agents dir and a
prompt template in a prompt dir. A gate reviews the task's work and reports
`pass`, `fail` or `block`.
[how-to/task-gates.md](../how-to/task-gates.md) shows how to write one, and
[agent-extensibility M.3](../proposals/agent-extensibility.md#m3-the-task-gate-in-detail)
is the design. Gates are per project only: there is no global pipeline, and a
project without `pipeline.task_gates` (`project.TaskGates()` is empty)
behaves exactly as described in the rest of this section.

**The status stays `success` while the gates run.** There is no gate status.
Progress is recorded in the task file's daemon-written `gates:` block
(`task.Gates`), one entry per configured gate, in run order:

```yaml
status: success
gates:
  - kind: security-review
    result: pass          # pending | running | pass | fail | block
    prompt: d4e5f6a1b2c3  # the template_version it ran with
    at: 2026-12-22T10:04:00Z
  - kind: test-coverage
    result: running
```

An entry at `fail` or `block` also carries the gate's one-line `summary` and
its `findings` (capped at `task.MaxGateFindings`, 16 KiB).

#### Hand-off from the task agent

`afterTaskSession` sees `success`, calls `restampBase` and `stampSucceeded`
as for any task, and then asks `gatesToRun`: does the project have task
gates, is it not `stopped`, and is the task still at `success`? If so, it
calls `startTaskGates` (`internal/daemon/gate.go`) instead of a scheduling
pass. Because the base and `succeeded_at` are stamped first, the task's
branch, its `base:` and its place in the commit queue are fixed before any
gate looks at it.

`startTaskGates` first resolves every listed gate (`gateKind`). A gate that
no kind file declares, whose file fails its checks now (a stale last good
profile is not run), or whose shape is not `task-gate` blocks the project
(`gateUnusable`, audit `gate_kind_unusable`). A gate is never skipped. Then
`ResetGates` sets every entry to `pending` and drops the last run's findings,
and `runNextGate` launches the first gate that is not at `pass`.

`launchGate` removes any old result file, builds the gate's plan and launches
it in its own session slot, `gateSessionKey`:
`<project>#task:<task>:<kind>`. Under the `#task:` prefix, the slot counts as
the task's work everywhere a task slot does. The plan has:

- the task's worktree, its repos' git dirs and the module cache, all mounted
  read-only (`gateWorktree`, `agent.MountReadOnlyWorkdir`);
- the orch dir mounted writable, for the result file at
  `.GateResultPath`: `<orch dir>/gates/<task>/<kind>.yaml`
  (`runner.GateResultPath`);
- exactly the kind's MCP servers, and no policies, so no route to
  `github.com`;
- the task's harness, else the project's, else the kind's `harness:`;
- the sandbox `<stream>-<task>-<kind>`.

The entry goes to `running` with the prompt version the gate launched under
(audit `gate_dispatch`). When the kind sets `timeout:`, a timer closes the
session at the deadline (`gate_timeout`).

#### The commit-queue filter

`taskgraph.Queued` takes the project's gate list and admits a task at
`success` only when every listed gate is at `pass` on it
(`task.GatesPassed`). This is a filter, not a status. A task still held at a
gate is left out of the queue, so it never blocks the head, and the queue
stays FIFO by `succeeded_at` among the tasks that have passed their gates.
With no gates the filter is a no-op. Push tasks are never gated: they have no
task agent.

#### Concurrency

A gate run holds its task's global parallelism token. `afterTaskSession`
does not release the token when it hands the task to its gates. Whichever
path ends the last gate run releases it: all gates passed, a fail, a block,
or a pre-emption. So `--max-parallel-tasks` still bounds the number of
sandboxes. Against the project's `max_parallel_tasks`, a gated task counts
as in flight like any other task at `success`. Gates on one task run one at
a time, in order.

#### Outcomes

`afterGateSession` is the gate's session-end callback. It reads the result
file (`runner.ReadGateResult`) and the daemon writes the `gates:` entry from
it. The gate never writes the task file.

| What the gate did | What the daemon does |
|---|---|
| `result: pass` | The entry goes to `pass` (`gate_passed`), and the next gate runs. After the last one, the token is released, `task_gates_passed` is logged, and a scheduling pass queues the task. |
| `result: fail` | `failGate`: the entry goes to `fail` with its summary and findings, `failure_reason` is set to `gate <kind> failed: <summary>`, `succeeded_at` is cleared (the task leaves the queue, as in `requeueConflict`), the status is set to `failed`, and the token is released. Then `handleTaskFailure` runs: one attempt is spent, and the task goes back to `ready` in the same worktree, or the project blocks once the budget is spent, with that `failure_reason`. |
| `result: block` | The entry goes to `block`, and the project blocks with `gate <kind> blocked task <task>: <summary>` (`gate_blocked`). The wolf takes it. The task stays at `success`, out of the queue. |
| No result file, a file that does not parse, or a result other than `pass`, `fail` or `block` | A `fail` (M.4 invariant 4: an agent that ends without an outcome has failed). |
| The `timeout:` fired with no result file | A `fail`, with the summary `timed out after <timeout> ...`. |
| The session ended with an error and no result file, or the launch failed | `gateInfraFailure`: a broken sandbox is not a verdict. No attempt is spent and no findings are written. The gate runs once more. A second failure puts the entry back to `pending` and blocks the project with `gate <kind> could not run on task ... (retried once)`. |

**Feedback into the retry.** `resetForRetry` clears `failure_reason`, so the
reason never reaches the next attempt. The `gates:` block is what carries
the feedback, the way the `integration:` block carries a conflict to its
re-run. When the retry is dispatched, the plan copies the entries at `fail`
or `block` (`failedGates`) into `prompts.Data.GateFindings`, and the
`{{with .GateFindings}}` block in `prompts/task.tmpl` tells the agent which
gate sent it back and what it found. When that attempt reports `success`,
`startTaskGates` resets every entry to `pending`, because the branch has
changed under all of them, and the gates run again from the first.

**After a block,** the task is held at `success` with an entry at `block`.
`resumeHeldGates` leaves such a task alone (`gatesSettled`), so the gate does
not just run again. The wolf (or a human) sends the task back to `ready`
(with `attempts: 0` if its budget is spent). Its next attempt is told the
findings, and the gates run again after it. The wolf's prompt lists the gate
results of every failed, blocked or gate-blocked task (`GatedTasks`), and
the planner's prompt lists the configured gates (`TaskGates`), so it can
size tasks for them.

**After commit,** `finishWorktreeTask` keeps the final `gates:` record (all
`pass`, with the prompt version each ran) as the audit of what verified the
task. It drops any `summary` and `findings` (`PruneGateFindings`), and
removes the task's `gates/<task>/` result dir.

#### Restart, `stopped`, `cleanup` and the reaper

These are in `internal/daemon/gate_restart.go`:

- **Restart.** `reconcileSessions` adopts a live session of a declared
  `task-gate` kind (`adoptGateSession`) under its gate slot. It re-takes the
  task's token and gives the session the gate's end callback, with the result
  path and prompt version rebuilt from disk. A session whose kind is no
  longer registered is adopted as `unknown`, if its task has a `gates:` entry
  for it. It may finish, and is then a failed gate run
  (`gate_kind_unregistered`). At startup, `releaseOrphanedGates` (the sibling
  of `releaseOrphanedTasks`) puts every entry at `running` with no adopted
  session back to `pending` (`gate_released`).
- **Resuming.** `resumeHeldGates`, called from `dispatchProject` on a
  `working` or `idle` project, re-runs the gates of a task held at `success`
  with a gate still to judge and nothing judging it. That is what a restart,
  a `:start` and a finished cleanup leave behind (`task_gates_resumed`).
  Gates are idempotent reviewers, so a re-run is safe.
- **`stopped` and `cleanup`.** `enforceStopped` kills every session of the
  project, gate slots included, and runs `releaseOrphanedGates`. A cleanup
  pre-empts the gates rather than draining them (`killGateSessions` in
  `dispatchProject`'s cleanup branch), because a gated task is held out of
  the queue that the archive waits on. A gate's end callback on a pre-empted
  project (`gatePreempted`) puts its entry back to `pending`, releases the
  token and launches nothing (`preemptGate`, `gate_preempted`).
- **Reaper.** A gate's stage is complete once its result file exists
  (`gateResultWritten`). Past `sessionDoneGrace` the session is force-closed,
  as for a task agent, and its result is still read. The idle timeout applies
  as for any session.

#### Invariants

Any hook, the task gates included, keeps the invariants of
[agent-extensibility M.4](../proposals/agent-extensibility.md#m4-invariants-a-hook-must-keep).
For task gates they hold as follows:

1. **Only the commit agent integrates, and only the daemon pushes.** A gate
   has no `github.com` route (no policies; the `github` server and a
   dynamic gateway are refused) and the task worktree is mounted read-only,
   so it cannot commit to the task branch.
2. **Lifecycle is decided in session-end callbacks.** Gate outcomes are
   decided in `afterGateSession`, never on an fsnotify event of a task or
   result file.
3. **The daemon writes `running` at dispatch, and every path that frees a
   task without a judging callback releases it.** A gate does not change
   the task's status. Its own entry goes to `running` at launch, and every
   path that leaves it without a verdict puts it back to `pending`
   (`releaseOrphanedGates`, `preemptGate`, `gateInfraFailure`).
4. **Every agent-reported outcome has an "ended without one" case that is a
   failure.** No result file is a `fail`.
5. **`stopped` and `cleanup` pre-empt every hook.** See above.
6. **The retry budget is the task's.** A gate `fail` spends one of the
   task's attempts through `handleTaskFailure`. The one exception is the
   single infrastructure retry, which spends nothing.
7. **A hook changes a task only through daemon-written fields, and its
   feedback reaches the task agent only through the next attempt's prompt.**
   The daemon reads the result file and writes `gates:`. The retry goes
   through `resetForRetry`, and the findings reach the agent as
   `GateFindings`.
8. **A restart either adopts a hook session with its callback, or resets the
   hook's state so that it re-runs.** See above.

### success → committed (commit agent) → next task or project completion

`launchCommitAgent` (`internal/daemon/dispatch_lifecycle.go`) runs the commit
agent in the same workspace shape as the task agent (it needs the repos
checked out to `git commit` / rebase / fast-forward in them). It only
integrates: it never pushes, and its sandbox has no network route to
`github.com` (signing still uses the forwarded ssh agent).
`afterCommitSession` is its session-end callback:

- If the task did **not** end in `status: committed`, that's a hard failure —
  block the project for the wolf (mirrors the task-agent side's "must reach a
  specific terminal status or it's an invariant violation" pattern).
- Otherwise it stamps `CompletedAt` (once, the first time committed is
  observed — the daemon writes this *after* the commit agent's session ends,
  so an agent rewriting the task file mid-run can never clobber it) and
  reloads the task graph:
  - `AllCommitted()` → `transitionProjectComplete` (§1: idle,
    watching or not).
  - Else if another task is stuck at `success` (interrupted commit handoff)
    → resume its commit agent.
  - Else if `Ready()` is non-empty → dispatch the next ready task
    (`dispatchReadyTask`, same push-task special-case as above).
  - Else → nothing ready but not all committed → block ("no ready tasks
    remain but project is not fully committed"); this is a stuck-graph
    invariant violation (e.g. every remaining task is `failed`/`blocked` with
    no path forward).
- Last, a committed task is queued for the project's `after_integrate` hooks
  (below).

#### after_integrate hooks: informational, after each integration

A project can name hooks under `pipeline.after_integrate` in `project.yaml`
(proposal
[M.2](../proposals/agent-extensibility.md#m2-recommended-named-hook-points)):
declared kinds of shape `project-hook`, such as a release-notes or docs
agent, that run after each task is integrated. The work is on the branch
already, so they are **informational only**: they cannot fail the task, block
the project, or hold back the next dispatch or the project's completion. The
code is `internal/daemon/hook_integrate.go`.

- **When they run.** After `afterCommitSession`'s scheduling pass,
  `queueIntegrateHooks` adds the committed task to the queue in
  `<control dir>/hooks/after_integrate.yaml` and runs the hooks unless a run
  is in flight. The hooks run in order, one at a time, for one task at a
  time (`task:`), with the tasks integrated since waiting in `queue:`. They
  run like `after_plan` hooks: in the control dir, the source mounted
  read-only, slot `projectPath + "#hook:after_integrate:<kind>"`, result file
  `<control dir>/hooks/after_integrate/<kind>.yaml` with
  `result: pass | fail` and a `summary`. The template gets the task's name
  as `.HookTask` and `after_integrate` as `.HookPoint`.
- **The control dir.** A hook does not launch while a planner, the bare
  slot's project or review agent, or the `after_plan` or `before_idle` hooks
  are working in the control dir, because each of them is launched through
  the same `.orch/instructions.md` (`integrate_hooks_waiting`). The run
  carries on when the session it waited for ends (`hookSessionEnded`), or at
  the next `dispatchProject` (`resumeIntegrateHooks`).
- **Outcomes.** `pass` and `fail` are recorded on the entry with the summary
  (`hook_passed`, `hook_fail_reported`), and the next hook runs. A hook with
  no readable verdict, a broken sandbox or a timeout is recorded as a `fail`
  (`hook_failed`), and so is a kind that is missing, invalid or of another
  shape (`hook_kind_unusable`). None of these blocks anything, and the hook
  does not run again for that task. Once every hook has had its say,
  `integrate_hooks_done` is logged and the next queued task starts.
- **Restart, stop, cleanup.** A live session is adopted with its end
  callback and the task from the state. A `running` entry with no session
  goes back to `pending` (`releaseOrphanedHooks`). `stopped` and `cleanup`
  kill the session and put its entry back to `pending`. `dispatchProject`
  then resumes the queue (`resumeIntegrateHooks`).

### Push tasks: the daemon publishes

The daemon is the only thing that pushes, and every publish goes through one
rule, `publishAhead` (`internal/daemon/publish.go`): `hostgit.CheckAhead` per
repo, then a push of what is ahead. An ordinary task's commit stays local
until one of:

- the **pre-review publish** of a watched project, before every review-agent
  launch ([§1](#idle-and-watching--working--blocked--idle-the-pr-resolution-loop)),
  which publishes everything committed at once — so review fixes still reach
  the PR as a batch, not one push per commit;
- the **archive** at cleanup time (§3), the only publish a non-review project
  gets;
- a **push task** (`Source.Kind == "pr-push"`). These are manual/legacy: the
  review agent no longer writes them (publishing is automatic), but an
  existing task file or one a human writes for an explicit push still runs.

When a push task reaches the commit-queue head, `startCommitAgent` hands it to
`startPushTask` instead of launching an agent. Under the commit reservation
and the project's worktree lock it calls `publishAhead` for `source.repo`
(every repo of the project if empty). A remote behind or diverged from the
local branch is refused before anything is pushed, with the same precise
reason as the pre-review publish; otherwise `pushProjectBranch` runs
`hostgit.Push` on the host: a plain fast-forward of
`refs/heads/<project-branch>` to a URL pinned from project.yaml's
`org`/`name` (`hostgit.IdentityURL`; `origin`, `pushurl` and `insteadOf` are
never read), never forced, verified by reading the remote ref back. Upstream
is set only on a first publish (no upstream configured and the branch absent
on the remote); a repo already level with the remote is re-verified and
succeeds as up-to-date. The push authenticates with the daemon's own
`SSH_AUTH_SOCK`.

- **Success** → the task is written `committed` with a `commits:` entry
  (repo, tip) per repo and a summary, then goes through `afterCommitSession`
  like any committed task.
- **Refusal or rejection** → the task is written `blocked` and the project
  blocked, with the reason (git's output for a rejected push) in
  `blocked_reason`. It is never forced.

Audit events: `publish_check` (one per repo, with its state), `publish_dirty`
(the shared checkout had uncommitted changes; pushed anyway), `push` (one per
repo pushed or refused), `push_task_started`, `push_task_failed`,
`push_task_committed`.

## 3. The cleanup / archive side-flow (orthogonal to status)

`cleanup: true`, `cleaned: true` and `archive: true`/`false` are independent
boolean flags on `project.yaml`, **not** part of the status enum — a project keeps whatever
status it had (working, blocked, idle) while a cleanup runs
(`internal/project/project.go`, `Project.Cleanup`/`Cleaned`/`Archive` doc
comments).
`dispatchProject` (`internal/daemon/dispatch.go`) checks `p.Cleanup` **ahead
of** status routing (right after the cron registration check, before the
`switch p.Status`), so `:cleanup` works on a project in any status — and
short-circuits: the normal status agent must not run at the same time the
archive agent is trying to leave the very same workspace clean.

`:cleanup` is *intended* for projects in the `merged` state: every PR has
landed, so the project is ready to be cleaned up and archived. The TUI renders `merged` in its
own colour, and when a `merged` project is selected the `:` menu highlights
`cleanup` and labels it "merged — ready to :cleanup". Behaviour is
unchanged for every other status — the command is still accepted anywhere, and
the archive agent itself is unaffected.

The contract, end to end:

1. The TUI's `:cleanup` sets `Cleanup = true` and saves as `WriterAgent` (a
   daemon-authored write is dropped by the daemon's own fsnotify filter and
   would never be observed).
2. `launchArchiveAgent` reserves a cleanup-in-flight guard
   (`beginCleanup`/`endCleanup`, keyed by project path) spanning from launch
   until the request flag is cleared — deliberately wider than the session's
   own lifetime, because a `project.yaml` event from the agent's own
   `cleaned: true` write can arrive in the gap between the session ending and
   the flag being cleared; without the wider guard that late event would
   dispatch a second archive agent. The archive agent runs under its own
   session key (`archiveSessionKey`, an `#archive` suffix) so it doesn't
   contend with the project's shared agent slot.
3. If the agent set `cleaned: true` and its session exited cleanly,
   `afterArchiveSession` publishes (`publishArchive`,
   `internal/daemon/archive_push.go`): under the worktree lock it checks each
   repo against its pinned URL (`hostgit.CheckAhead`). In sync or behind →
   skipped (`archive_push_skipped`); ahead, not on the remote, or diverged →
   `pushProjectBranch` — `publishAhead`'s lenient rule, and the same push the
   pre-review publish and push tasks get (a diverged branch is rejected with
   git's output). For a non-review project this is the only publish it gets. It then clears `cleanup: true` and `cleaned`
   (written as the daemon, so the clear can't retrigger dispatch), setting
   `archive: true` in the same write only if every push succeeded. The clear
   happens regardless of whether the cleanup succeeded — an agent that gave
   up, or a rejected push, should not be relaunched by the next unrelated file
   event; a human re-issues `:cleanup` to retry. Only after
   the clear lands does it call `revisitProject` to resume normal routing;
   if the clear fails to persist, the revisit is skipped so a second archive
   agent isn't dispatched against a request the file still shows as pending.
4. If the cleanup succeeded (`cleaned: true`, a clean session exit and every
   push landed),
   `afterArchiveSession` then archives the project itself (`archiveProject`):
   task worktrees, `.orch` and the wsp workspace are removed and the directory
   moves to `<root>.backup/<name>-<YYYYMMDD-HHMMSS>`. A failed cleanup is never
   archived. Failures notify the operator through post-office
   (`cleanup_launch_failed`, `cleanup_incomplete` — which carries git's output
   for a failed push — `archive_failed`), as does a
   project becoming `blocked`. The archive agent's sandbox also mounts
   `<root>/<name>.backup` read-write (`Plan.WritableMounts`), which a
   successful archive removes again while it is empty (`archive_backup.go`);
   the daemon sweeps empty leftovers of already-archived projects at startup.

The archive agent itself never pushes and its sandbox has no `github.com`
egress; its prompt (`prompts/archive.tmpl`) tells it not to
run `git push` or check whether anything needs pushing. It classifies each
repo's uncommitted files, makes at most one commit per repo, and sets
`cleaned: true` only once every repo is clean; if it can't finish (an
unapproved `.gitignore` change, unclassifiable working-tree state, a failed
commit) it leaves `cleaned` unset and reports what's outstanding rather than
marking the project falsely clean. It never writes `archive` — the daemon
does, after its own push.

Cron's own idle-check (`requestCronReplan`, §1) treats `Cleanup` and
`Archive` as non-idle for the same reason `dispatchProject` gives cleanup
priority over status routing: a project being wound down has nothing left to
re-plan, and a planning run mid-cleanup would dirty the workspace the archive
agent is trying to leave clean.

**"Archived" is not a project status, on purpose.** The daemon
(`archiveProject` → `internal/control/archive.go: Archive`) archives only after
a cleanup that succeeded — the agent set `cleaned: true`, its session
ended without error, and the daemon's push succeeded — and only after the `cleanup` flag has been cleared. If
the archive fails, the project stays in place and the operator is notified
through post-office (`archive_failed`). What the archive does is `os.Rename` the whole project directory out
of the watched `--root` into a sibling `<root>.backup/` tree as `<name>-<YYYYMMDD-HHMMSS>` (UTC). There is no
resting "archived" state to represent in the enum because an archived project
doesn't keep existing in the daemon's view at all — it physically leaves the
tree the daemon watches, the same way a project.md-bootstrapped project
doesn't exist until its directory is created. `archive`/`cleanup` are a
pre-condition and a request flag on a project that's still very much live;
archiving itself is removal, not a state transition.

## 4. `stopped`: a pause, not a normal transition

`status: stopped` (`internal/daemon/stop.go`, `internal/control/stop.go`) is a
human-requested pause layered on top of whatever the project was doing, set
by `:stop` and lifted by `:start`. Unlike every status covered above, it is a
**dead end** for `dispatchProject`'s normal routing — no case in the status
switch launches anything for `stopped`, by design.

- **`:stop` → `control.Stop`** loads the project, stashes the current
  `Status` into `StoppedFrom` (so `:start` knows what to restore), sets
  `Status = stopped`, and saves as `WriterAgent`. The daemon's
  `enforceStopped` (`internal/daemon/stop.go`) is what actually makes the
  pause effective: it kills every tracked agent session for the project
  (including the `#wolf` and `#review` tandem slots) and unregisters its
  cron and `#review` schedules. It is safe to call on every observation of an
  already-stopped project (a second `:stop`, a daemon restart onto one) since
  there may be nothing left to stop.
- **Session-end guards.** A session `enforceStopped` kills still runs its
  normal session-end callback (the process exit is real), so
  `afterTaskSession`/`afterCommitSession`/`afterReviewSession` each check
  `d.isStopped(projectPath)` first and bail out (`session_end_skipped_
  stopped`) rather than reading the kill as a crash to retry or escalate —
  otherwise a deliberate stop would look like a task failure or a review-agent
  crash to the very code paths it's trying to pause. A task gate's end callback (`afterGateSession`) does the same through
  `gatePreempted`: its `gates:` entry goes back to `pending`, and the gate
  re-runs after `:start`
  ([task gates](#task-gates-success--queued-or-back-to-ready)).
- **`:start` → `control.Start`** restores `Status` from `StoppedFrom` (falling
  back to `idle` if that field is somehow empty — a hand-edited file, say —
  since restoring to `""` would misroute to the project agent as an
  unpopulated seed) and clears `StoppedFrom`, then saves as `WriterAgent`.
  The resulting fsnotify event hands the project back to `dispatchProject`'s
  ordinary routing with no extra state left over — including, if it was
  idle-and-watching before the stop, resuming the PR watch, since `review`/
  `pull_requests` were never touched by the stop/start cycle.
