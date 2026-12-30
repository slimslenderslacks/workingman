# Daemon state snapshot

An external agent (the future *workingman agent*) running in a sandbox can read
the orch roots (`<root>/<work-stream>/project.yaml`, `tasks/*.yaml`), the audit
log, and the ACP session dirs. It cannot see what only the daemon's **memory**
knows: which sessions are live per project, whether a wolf is in flight, the
planning/project/review failure counters, the PR-poll state. The state snapshot
publishes that, together with the on-disk project/task state and the audit
tail, as one versioned JSON document.

There are two ways to get it:

| | Daemon-published file | `orch status` |
|---|---|---|
| Needs a running daemon | yes | no (with `--root`) |
| Live in-memory state | yes | only when reading the daemon's file |
| Output | JSON file, rewritten atomically | text, or `--json` |

## Publishing: `--state-file`

```
orch --root ~/orch --audit-log ~/orch/audit.log [--state-file PATH|off]
```

- Default path: `<sessions-root>/../state/snapshot.json` — with the default
  sessions root that is `~/.workingman/state/snapshot.json`, next to the ACP
  session dirs. `--state-file off` disables publishing.
- The path **must be outside every `--root`**. The daemon watches the roots with
  fsnotify; a snapshot written inside them would be an event the daemon causes
  itself. `orch` refuses to start (`daemon: state file ... overlaps watched
  root`) rather than risk it. Snapshot reads/writes never touch the roots, so
  they cannot trigger the watcher or project dispatch.
- **Atomic**: written to a temp file in the same directory and `rename`d over
  the target, so a reader sees the previous complete file or the new one, never
  a partial write. Make sure the reader's sandbox can read that directory
  (mount `~/.workingman/state` read-only alongside `sessions`).
- **Refresh**: on a 2 s ticker, and (debounced ~150 ms) after every audit
  event, session start/end, and project/task/intake file event. A write is
  skipped when nothing but `generated_at` would change, except a heartbeat at
  least every 15 s — so `generated_at` doubles as a liveness signal. Per-project
  parsing is cached on file mtime/size, so an idle tick re-parses nothing.
- On clean shutdown the daemon writes one last snapshot with
  `daemon.state = "stopped"` and `live_state_available = false` (ACP sessions
  are detached, not killed, on shutdown, so those are listed from disk).
  A `running` snapshot whose `generated_at` is older than ~1 minute means the
  daemon died without cleaning up.
- **Redaction**: every string in the document is passed through a secret
  scrubber before it is written — GitHub/Slack/AWS/OpenAI-style tokens, JWTs,
  `Bearer`/`Basic` credentials, `user:pass@` URLs, PEM private keys, and any
  `name=value` / `name: value` whose name contains `token`, `secret`,
  `password`, `api_key`, `access_key`, `private_key`, `authorization` or
  `credential`. Matches become `[REDACTED]`. Redaction is best-effort pattern
  matching; do not rely on it as a substitute for keeping secrets out of audit
  lines and task text. Git commit SHAs are deliberately left alone.

## `orch status`

```
orch status [--json] [--root DIR]... [--audit-log FILE] [--sessions-root DIR]
            [--state-file FILE] [--audit-events N]
```

- **With `--root`** it reads the roots, the ACP session dirs and the audit log
  tail directly. This works with no daemon running. The result has
  `source: "offline"`, `live_state_available: false`, and a note saying so:
  `sessions` then lists ACP session dirs found on disk (`source: "disk"`), and
  the per-project `live` blocks (failure counters, wolf/review in-flight, poll
  state) are absent because that data cannot be recovered from disk.
- **Without `--root`** it prints the running daemon's published snapshot
  (`--state-file`, default as above), including live state. It warns when the
  snapshot is stale.
- `--json` prints the same document as the state file; otherwise a readable
  summary. The text adds, per project, a `tasks:` line that names the running
  tasks and splits `success` into `integrating` and `queued`, a `queue:` line,
  `verify checks:` counts, a `task gates:` line for a project that declares
  them, and per task its queue position, `waiting_on`, integration report,
  gates (`gates=security-review:pass@d4e5f6a1b2c3,test-coverage:fail(no
  tests)`: kind, result, `@` the prompt version it ran with, and a failed
  gate's summary) and (until it is committed) worktree.

## Schema (version 1)

`version` is bumped only for breaking changes (renamed/removed/retyped fields).
New fields may be added without a bump, so readers should ignore unknown keys.
Optional fields are omitted when empty.

### Top level

| field | type | notes |
|---|---|---|
| `version` | int | `1` |
| `generated_at` | RFC3339 time (UTC) | when this document was built |
| `source` | string | `"daemon"` or `"offline"` |
| `live_state_available` | bool | true only for a running daemon's snapshot |
| `notes` | string[] | caveats, e.g. why live state is missing |
| `daemon` | object | absent when `source` is `offline` (see below) |
| `roots` | string[] | watched / scanned roots |
| `projects` | object[] | one per `project.yaml`, sorted by path |
| `sessions` | object[] | live sessions (daemon) or ACP dirs on disk (offline), oldest first |
| `interactive_sessions` | object[] | agents opened in terminal tabs (`:session`, concierge `ix-` sandboxes), running or exited; daemon snapshots only, omitted when none (see below) |
| `terminal` | object | the terminal the daemon last resolved for a tab, and from where; daemon snapshots only, omitted until the daemon first opens or focuses a tab (see below) |
| `audit_events` | object[] | last N audit events, oldest first (default 50) |

### `daemon`

| field | notes |
|---|---|
| `state` | `"running"` or `"stopped"` |
| `pid`, `started_at` | the daemon process |
| `workspace_manager` | `--workspace-manager` (`wsp`/`stub`) |
| `acp_kit`, `acp_wrapper`, `sessions_root` | the matching flags (resolved sessions root) |
| `acp_image` | the harness registry entries that have an image, in registry order: `[{"name": "claude-acp", "agent": "claude", "image": "<--acp-image>"}, {"name": "codex-acp", …}, …]`, plus `kit` when set. Display only; a session's `resolved_harness` is what it ran under. A daemon from before the registry wrote a single image string, which readers take as the `claude-acp` entry |
| `audit_log`, `state_file` | absolute paths |
| `roots` | the `--root` list |

### `projects[]`

| field | notes |
|---|---|
| `work_stream` | basename of the project dir |
| `path` | absolute path of `project.yaml` |
| `status` | `ready`, `working`, `blocked`, `idle`, `stopped` (empty for an unpopulated seed) |
| `blocked_reason` | why a blocked project is blocked |
| `branch`, `description` | description truncated to 400 chars |
| `load_error` | set when `project.yaml` can't be parsed; most other fields are then empty |
| `review`, `review_now`, `merge_now`, `cleanup`, `archive`, `replan` | the project-file flags |
| `hidden` | `hide: true` — filtered out of the TUI gallery; display only, dispatch is unaffected |
| `watching_pr` | idle **and** still watched for PR review |
| `cron`, `cron_active` | schedule and whether its stop condition hasn't tripped |
| `pull_requests[]` | `{repo, number, url, state}` — `state` is `open`/`merged`/`closed` |
| `task_counts` | object with a count for **every** task status (`ready`, `running`, `success`, `failed`, `blocked`, `committed`), zeros included. `running` may exceed 1 once a project runs tasks in parallel |
| `task_total` | sum of `task_counts` |
| `max_parallel_tasks` | effective task limit (`max_parallel_tasks`, default 5). Always present |
| `parallelism` | human-readable note on why tasks may not run in parallel (`taskgraph.ParallelismNote`): `"max_parallel_tasks=5 (default)"` (plus the exclusive-task note below when it applies), `"max_parallel_tasks=1: tasks run one at a time"` when set explicitly to 1, or, above 1, how many unfinished tasks are exclusive (`"max_parallel_tasks=3: every pending task is exclusive (no usable touches/areas hints), so they run one at a time"`). Display only; omitted when `project.yaml` doesn't load |
| `commit_queue` | names of the tasks waiting to be integrated onto the shared branch, head first: every non-push task at `success` that has passed all of `task_gates`, plus every push task at `ready` whose deps are all committed, ordered by `succeeded_at` (unstamped first, then name). Derived from the task files, so offline snapshots have it too. Always present (`[]` when empty) |
| `task_gates` | `pipeline.task_gates` from `project.yaml`, blanks and repeats dropped: the gate kinds a `success` task must pass, in run order, before it joins `commit_queue` ([agent-extensibility.md M.3](../proposals/agent-extensibility.md#m3-the-task-gate-in-detail)). Omitted when the project declares none |
| `verify_checks` | `{run, failed, skipped}`: the pre-integration build check (`verify:`) since the daemon started. `run` counts every check that ran, `failed` those of them that failed, `skipped` integrations that skipped it (fast path or docs-only). Daemon snapshots only, and only for a project that sets `verify:` |
| `tasks[]` | one per task, sorted by name, below. A not-yet-named planning seed appears under its filename stem |
| `updated_at` | mtime of `project.yaml` |
| `live` | daemon-only block, below |

### `projects[].tasks[]`

| field | notes |
|---|---|
| `name`, `status`, `attempts` | as in the task file. `success` means queued for integration (or held at a task gate first), not done |
| `failure_reason`, `blocked_reason` | as in the task file |
| `depends_on` | always present (`[]` when none) |
| `touches`, `areas` | the planner's independence hints, as on disk. `touches` is omitted when absent and `[]` when it declares that it touches nothing |
| `exclusive` | the task has no hints at all, so it never runs beside another task |
| `exclusive_reason` | why scheduling runs the task alone (`taskgraph.ExclusiveReason`): `"no touches or areas hints"` (with `exclusive: true`), or `"invalid hint: <why>"` for a touches glob or areas tag the scheduler ignores (`exclusive` stays `false` there, since it mirrors the file). Omitted when the task may run beside others |
| `worktree`, `task_branch` | the task's own worktree root and branch (`wm/<project-branch>/<task>`). Omitted for a legacy task in the shared tree; `worktree` is cleared once the task's worktree is cleaned up after it is committed |
| `base` | `[{repo, hash}]`: the shared tips the worktree was cut from, re-stamped as the merge base at `success` |
| `succeeded_at`, `completed_at` | RFC3339: when the daemon saw the task at `success` (orders the queue) / at `committed` |
| `queue_position` | 1-based position in `commit_queue`; omitted when not queued |
| `waiting_on` | dependencies at `success`: finished, not integrated yet, so this task cannot start. Omitted when empty |
| `integration` | `{result, repo, files, attempts, landed}`: the latest failed attempt to land the task. `result` is `conflict`, `verify_failed`, `error` or `partial`; `files` are the conflicting paths; `attempts` the commit-agent retries; `landed` the tasks integrated since the task's `base`. A `ready` task with `integration` set is a conflict re-run |
| `gates` | `[{kind, result, prompt, at, summary}]`: the task's `gates:` block, in run order. `result` is `pending`, `running`, `pass`, `fail` or `block`; `prompt` the `template_version` the gate ran with; `at` when the result was recorded; `summary` a failed or blocking gate's one-line reason. A `success` task with a gate not at `pass` is held out of the queue; a `ready` task with a `fail` entry is re-running after that gate failed it. The gate's `findings` stay in the task file (the API's task view carries them). Omitted when the task has none |

### `projects[].live` (daemon snapshots only)

| field | notes |
|---|---|
| `sessions` | agent kinds running for this project, e.g. `["task","wolf"]`. A kind repeats when several sessions of it run (`["task","task","commit"]`), so use `running_tasks` to see which tasks run |
| `running_tasks` | names of the tasks a task agent is working on, sorted. Always present |
| `integrating` | name of the task whose commit agent is running; absent when none |
| `commit_reserved` | true from a commit agent's launch until the daemon has routed its outcome (relaunches included), which is longer than the session. The wolf must not commit on the shared branch while this or `integrating` is set |
| `wolf_in_flight` | a wolf agent is running |
| `cleanup_in_flight` | archive agent dispatched and its `cleanup` flag not yet cleared |
| `review_agent_in_flight` | a review agent run is active |
| `merge_agent_in_flight` | a merge agent run is active (it may be waiting on the operator) |
| `planning_failures`, `project_failures` | consecutive cycles that didn't advance the project (circuit breakers at 3) |
| `review_fix_cycles`, `review_errors` | consecutive review fix cycles (cap 10) / review-agent crashes (cap 5) |
| `review_poll` | `{schedule, backoff_index, has_baseline, baseline_source}` when a PR poll is armed. `backoff_index` is the rung on the 2m→4m→8m→16m→32m→1h ladder (0 = fastest): it steps up on every tick that shows no change — quiet ticks, and "unverified" ticks where the MCP fingerprint was unavailable (those still run the review agent) — and resets to 0 on a detected change or a `:review` kick. `has_baseline` is true once a fingerprint baseline exists (recorded after a clean reconcile, or seeded from the agent-recorded fingerprint in `project.yaml` after a restart); `baseline_source` is `mcp` (daemon GitHub MCP probe) or `agent` (agent-recorded fallback), omitted without a baseline |
| `merge_poll` | `{last_run, trigger, result, next_run}` once the upstream-merge poll has run or is armed. `trigger` is `scheduled` or `manual` (a `merge_now` request); `result` is `launched`, `up-to-date`, `skipped:<reason>` or `error:<message>`; `last_run` is absent before the first run since the daemon started (the state is in memory only), `next_run` when the poll is not armed |
| `cron_schedule` | cron spec registered with the scheduler |
| `deferred` | `{overlap, overlap_detail, cap, power}`: why ready tasks were not started on the project's last scheduling pass. `overlap` names ready tasks held back because their hints overlap a task in flight (or one admitted or deferred ahead of them in the same pass), sorted. `overlap_detail` says what each is held back behind: `[{task, behind, reason}]`, one entry per deferred task and blocking task, grouped by task in `overlap`'s order, blocking tasks in flight first, then admitted ahead, then deferred ahead. `reason` is what the two share (`taskgraph.OverlapReason`): a `touches` glob, `"<glob> & <glob>"` when two different globs could match a common path, `"area:<tag>"`, or `"exclusive"` when either task declares no hints. For example `{"task": "b", "behind": "a", "reason": "wm/internal/tui/**"}`. `overlap` and `overlap_detail` are omitted when nothing is overlap-deferred. `cap` is true while the project waits for a global task token (`--max-parallel-tasks`), `power` while it waits for AC power. Absent when nothing is held back |

### `sessions[]`

| field | notes |
|---|---|
| `key` | daemon session-map key (absent for disk sessions). See the markers below |
| `kind` | `project`, `planning`, `task`, `commit`, `wolf`, `archive`, `review` |
| `work_stream`, `project_path`, `task` | what it works on (`task` only for task/commit agents) |
| `worktree` | task agents running in their own task worktree: the agent's working directory, so a reader can open the right checkout |
| `started_at` | when tracking began |
| `interactive` | only the wolf waits for a human; it is an ACP session too unless `--wolf-host`, in which case it has a `tab_name` and no `sandbox_name` |
| `source` | `"daemon"` or `"disk"` |
| `sandbox_name` | the `sbx` sandbox (ACP sessions) |
| `tab_name` | session name of the terminal tab a non-ACP session runs in (see `docs/explanation/terminal-control.md`) |
| `prompt_version` | the short (12-character) template version of the `instructions.md` the session was sent: from the launch for a daemon session, updated by a mid-session reload; from `session.json` for a disk session. Absent when no version was recorded. `orch prompts show <version>` prints its templates (see [Customise agent prompts](../how-to/custom-prompts.md#versioning-and-audit)) |
| `prompt_custom` | true when the session's prompt is not embedded-only: at least one of its templates came from a `--prompts-dir` layer, so the defaults that `docs/reference/agents.md` describes may not apply. Daemon sessions take it from their render's sources; an adopted or disk session from its version's prompt-history manifest. Absent (false) when unknown, as in an offline snapshot. `orch status` prints `prompt=<version> (custom prompt)` |
| `acp` | ACP-backed sessions: `{session_id, session_dir, socket_path, status}`; `socket_path` is `<session_dir>/agent.sock`, `status` is from `session.json` |
| `stalled` | true while the daemon holds the session open after its opening turn ended in an auth/API error (expired token, `Authentication required`, API 5xx, overloaded, rate limit), waiting for another client to send a resume turn. Always false in an offline snapshot. See [Stalled sessions](#stalled-sessions) |
| `stalled_reason` | stalled sessions: the error's category, `auth`, `rate_limit`, `overloaded` or `api_error` |
| `stalled_error` | stalled sessions: the turn error's text |
| `stalled_at`, `stalled_until` | stalled sessions: when the turn failed, and when the daemon stops holding the session (the grace period, 2h by default; a failed resume turn restarts it) |

#### Stalled sessions

A one-shot session normally ends when the daemon's primer disconnects at the
end of its opening turn. When that turn fails with an auth/API error, the
primer stays attached instead, so the agent and its conversation survive for a
resume turn ("please continue") from another client. It lets go, and the
session ends as usual, when a later turn on the session ends normally, when the
grace period runs out, when the session ends, or when the daemon stops. The
reaper does not idle-reap a session while it is stalled. Audit events:

| event | extra fields |
|---|---|
| `session_stalled` | `reason`, `err`, `grace` |
| `session_stall_turn_failed` | `stop`: a resume turn ended with `error` or `cancelled`; the grace period restarts |
| `session_unstalled` | `why`: `resumed` (with `stop`, the resume turn's stopReason) or `session_gone` |
| `session_stall_expired` | `reason`, `stalled_for` |

All carry `key`, `session` and `kind`, like the `session_prime*` events.

### `interactive_sessions[]`

Sandboxed agents the daemon opened in a terminal tab — `:session` (also on a
task's worktree) and the concierge's `ix-` sandboxes — which are not ACP
sessions and so are not in `sessions`. The daemon records each one when it
opens the tab and persists the list to `<sessions-root>/../state/interactive-sessions.json`,
so it survives TUI and daemon restarts. Host shells (`:orch`, `:workspace`) are
not agents and are not tracked. Records whose sandbox `sbx ls` no longer
reports (and whose tab is closed) are dropped at daemon start and when the API
lists them. The same list is `GET /interactive-sessions` on the HTTP API.

| field | notes |
|---|---|
| `name` | the tab's session name (`session-<work-stream>[-<task>]`, `ix-<name>`); focuses the tab |
| `kind` | `session`, `task` or `concierge` |
| `sandbox` | the `sbx` sandbox the agent runs in |
| `work_stream`, `task` | what it belongs to (empty for a concierge sandbox; `task` only for `kind: task`) |
| `harness`, `model` | what it was launched with; `default` when none was requested |
| `cwd`, `mounts`, `mcps` | working directory, mounted host paths, static MCP servers |
| `started_at` | when the tab was last opened |
| `status` | `running` while the tab is open, `exited` once it is closed (derived from the tab each time, never stale) |

The TUI's agents pane (left, `tl`) lists these rows after the ACP ones, as
`interactive` agents marked running (●) or exited (○); Enter focuses a running
row's tab, and says the tab is no longer open for an exited one.

An exited agent can be acted on (the footer shows `r: restart  •  d: delete`
while one is selected):

- **Restart** (`r`, or `POST /interactive-sessions/{name}/restart`) opens a new
  terminal tab attached to the agent's existing sandbox, through the same launch
  path as the original (`LaunchInteractive`) with the sandbox, mounts, harness,
  model and MCP set from the record, resuming the same claude conversation. It
  never creates or recreates a sandbox: if `sbx ls` no longer lists it, or its
  mounts changed, restart fails and says so (delete the agent instead). When the
  tab is somehow still open it is focused (a 200 no-op over the API).
- **Delete** (`d`, after a `y`/`n` confirmation, or `DELETE
  /interactive-sessions/{name}`) runs `sbx rm --force` on the sandbox, releases
  its MCP gateway and drops the agent from the list and the persisted file, so it
  is gone for good. A running agent (tab open) is refused (409 `invalid_state`
  over the API); a failed `sbx rm` keeps the record so the delete can be
  retried; a sandbox that is already gone just drops the record.

Both are 404 for an unknown name and need the `write` scope.

#### Un-summoning a helper agent

The helper agents summoned on demand run in an ACP tab: the sandbox concierge
(`:concierge`, `orch concierge`) and sleepy-head. They stay running until they
are told to stop, so each can be un-summoned from its tab:

- In the ACP tab view (`a`), `u` on a concierge or sleepy-head tab asks for
  confirmation (`y` un-summons, `n`/esc cancels), then calls the
  daemon's `UnsummonAgent`: it closes the agent's ACP session, runs `sbx rm --force`
  on its sandbox (which stops it first) and releases its MCP gateway, deletes
  the session directory and the sandbox's harness record, and the tab closes. The
  next summon starts a fresh sandbox and session.
- `POST /agents/{kind}/unsummon` (`concierge` or `sleepy-head`, or the ACP session id)
  does the same without the confirmation; it needs the `write` scope. The response is
  `{kind, session, sandbox}`. 404 when none is running, 409 `invalid_state` for an
  agent that is not a summoned helper. A failed `sbx rm` is an error and keeps the
  harness record.
- `POST /agents/concierge/summon` is the other direction, what `:concierge` calls
  from an `orch tui` attached with `--api`: it starts the concierge, or finds the
  running one. 202 with `{kind, session, existing: false, placement}`, or a 200
  no-op with `existing: true`; `session` is the ACP session id the relay attaches
  to. The optional body `{"placement": "tab"|"panel"|"default"}` (what `orch
  concierge --placement` sends) sets where the concierge's sandboxes open their
  terminals from then on; the response's `placement` is the default in force (`""`
  for the terminal's own), and a summon of the running concierge that changes it
  is a 202, not a no-op. Any other placement, or another field, is a 400. It needs
  the `write` scope. 404 for any other kind (sleepy-head is summoned by the daemon
  on wake), 409 `invalid_state` when the daemon cannot run the concierge (no
  concierge config, or no `--acp-image`).
- Not applicable: task agents (the orchestrator owns them), and the always-on
  workingman and step-up agents, which the daemon relaunches whenever they end.
  `u` says so on those tabs.

The sandbox concierge's own `ix-` sandboxes are interactive agents, deleted with
`d` above.

#### Session keys

| key | agent |
|---|---|
| `<path>` | the project's main slot: the project and review agents |
| `<path>#task:<name>` | the task agent working task `<name>`; one per task in flight |
| `<path>#commit` | the commit agent (the head of the project's commit queue) |
| `<path>#planning` | the planning agent, which runs outside the main slot so intake can be planned while task or commit agents work |
| `<path>#wolf` | the wolf |
| `<path>#archive` | the archive (cleanup) agent |
| `workingman-agent` | the workingman agent (no project) |
| `sleepy-head` | the sleepy-head agent (no project) |

`<path>` is the absolute `project.yaml` path. Task and commit agents have
slots of their own (`docs/explanation/parallel-task-worktrees.md` S2), so a project can
run several tasks at once. A reader looking for a project's sessions should
match `project_path`, or `<path>` as a prefix of `key`, rather than the exact
`key`. Task names never contain `#`, so the marker is always what follows the
last `#` (`task:<name>` for a task agent).

### `terminal`

The outcome of the last terminal resolution for a daemon tab (the
`--wolf-host` wolf, `:session`/`:orch`/`:workspace`, the concierge's `ix-`
sandboxes). The daemon resolves each time it opens or focuses a tab, in order:
the terminal reported by the most recently attached, still-connected TUI
(`POST /api/v1/tui-clients`), the daemon's own environment, then `terminal:`
in `~/.config/workingman/settings.yaml` (see
[terminal-control.md § Which terminal](../explanation/terminal-control.md#which-terminal)).
Each resolution is also an
audit event: `terminal_resolved` (`terminal`, `source`) or
`terminal_resolve_failed` (`err`). The `daemon_start` line's `terminal_env` is
only the environment detection at startup, not what tabs use.

| field | notes |
|---|---|
| `name` | `ghostty`, `wezterm`, `kitty` or `rex`; absent when the resolution failed |
| `source` | `tui`, `env` or `settings`; absent when the resolution failed |
| `error` | why no terminal could be resolved (no TUI attached, none detected, no setting); absent on success |
| `resolved_at` | RFC3339: when it was resolved |

The text output (`orch status`) shows it as `terminal: kitty (source: tui)`,
or `terminal: none (<error>)`.

### `audit_events[]`

`{time, event, fields}` — the audit line `2026-… session_ended key=/x err="…"`
becomes `{"time": "2026-…", "event": "session_ended", "fields": {"key": "/x",
"err": "…"}}`. Values are redacted.

#### Worktree and integration events

Task events carry `path` (the `project.yaml`) and `task` (the task name).
The full contract, including events of later phases, is D3 in
`docs/explanation/parallel-task-worktrees.md`.

| event | extra fields |
|---|---|
| `worktree_created` | `worktree`, `branch`, `base` (`repo=sha,…`) |
| `worktree_reused` | `worktree`, `attempt`, `dirty` |
| `worktree_stale_moved` | `from`, `to` |
| `worktree_skipped_legacy` | `why`: the task ran in the shared tree |
| `worktree_create_error` | `repo`, `err`; followed by `task_released why=worktree_failed` and `project_blocked` |
| `worktree_removed` | `worktree`, `reason` |
| `task_worktree_remove_error` | `err` |
| `integration_started` | `queue_depth`, `base`, `onto` |
| `integration_succeeded` | `commits`, `fast_forward` |
| `integration_conflicted` | `repo`, `files`, `landed`, `attempts` |
| `integration_verify_check_passed` | `onto` |
| `integration_verify_check_failed` | `repo`, `onto`, `attempts` |
| `integration_verify_check_skipped` | `why` (`fast_path`, `docs_only`, `not_configured`) |
| `integration_retry` | `integration_attempts`, `err` |
| `integration_verify_failed` | `repo`, `hash`, `why`; followed by `project_blocked` |
| `integration_partial` | `published`, `repo`; followed by `project_blocked` |
| `touches_exceeded` | `paths`: changed paths outside the task's `touches`/`areas`, also written to its `touches_actual` |
| `touches_audit_error` | `repo`, `err`: the hint audit could not diff a repo |
| `task_retry`, `task_retry_exhausted` | `attempts`, `cause` (`failure`, `conflict`, `verify`; absent means `failure`) |
| `task_released` | `task_path`, `why` (`launch_failed`, `stopped`, `orphaned`, `adopted_session_ended`, `worktree_failed`) |

## Example

```json
{
  "version": 1,
  "generated_at": "2026-10-02T23:25:23Z",
  "source": "daemon",
  "live_state_available": true,
  "daemon": {"state": "running", "pid": 4242, "started_at": "2026-10-02T21:00:00Z",
             "workspace_manager": "wsp", "acp_kit": "…",
             "sessions_root": "/Users/me/.workingman/sessions",
             "state_file": "/Users/me/.workingman/state/snapshot.json",
             "audit_log": "/Users/me/orch/audit.log", "roots": ["/Users/me/orch"]},
  "roots": ["/Users/me/orch"],
  "projects": [{
    "work_stream": "my-feature", "path": "/Users/me/orch/my-feature/project.yaml",
    "status": "working", "branch": "my-feature",
    "review": false, "review_now": false, "merge_now": false, "cleanup": false, "archive": false,
    "replan": false, "hidden": false, "watching_pr": false, "cron_active": false,
    "pull_requests": [],
    "max_parallel_tasks": 5,
    "parallelism": "max_parallel_tasks=5 (default): every pending task is exclusive (no usable touches/areas hints), so they run one at a time",
    "commit_queue": ["lint"],
    "task_counts": {"ready": 0, "running": 1, "success": 1, "failed": 0, "blocked": 0, "committed": 2},
    "task_total": 4,
    "tasks": [
      {"name": "build", "status": "running", "attempts": 1, "depends_on": [], "exclusive": true,
       "exclusive_reason": "no touches or areas hints",
       "worktree": "/Users/me/ws/my-feature/.worktrees/build", "task_branch": "wm/my-feature/build",
       "base": [{"repo": "widgets", "hash": "3f2a…"}]},
      {"name": "lint", "status": "success", "attempts": 0, "depends_on": [], "touches": ["widgets/.golangci.yml"],
       "exclusive": false, "worktree": "/Users/me/ws/my-feature/.worktrees/lint", "task_branch": "wm/my-feature/lint",
       "base": [{"repo": "widgets", "hash": "3f2a…"}], "succeeded_at": "2026-10-02T23:10:00Z", "queue_position": 1}
    ],
    "live": {"sessions": ["task"], "running_tasks": ["build"], "commit_reserved": false, "wolf_in_flight": false, "cleanup_in_flight": false,
             "review_agent_in_flight": false, "planning_failures": 0, "project_failures": 0,
             "review_fix_cycles": 0, "review_errors": 0}
  }],
  "sessions": [{"key": "/Users/me/orch/my-feature/project.yaml", "kind": "task",
                "work_stream": "my-feature", "task": "build", "source": "daemon",
                "worktree": "/Users/me/ws/my-feature/.worktrees/build",
                "started_at": "2026-10-02T23:20:00Z", "interactive": false,
                "sandbox_name": "my-feature-build", "prompt_version": "3c77f862320b",
                "acp": {"session_id": "task-my-feature-build-1",
                        "session_dir": "/Users/me/.workingman/sessions/task-my-feature-build-1",
                        "socket_path": "/Users/me/.workingman/sessions/task-my-feature-build-1/agent.sock",
                        "status": "running"}}],
  "terminal": {"name": "ghostty", "source": "tui", "resolved_at": "2026-10-02T23:05:00Z"},
  "audit_events": [{"time": "2026-10-02T23:20:00Z", "event": "acp_session_started",
                    "fields": {"kind": "task", "session_id": "task-my-feature-build-1"}}]
}
```

## Implementation map

- `internal/daemon/snapshot.go` — model, project/task collector (stat-signature
  cache), offline builder, redaction walk.
- `internal/daemon/snapshot_live.go` — `--state-file` plumbing, the publish
  loop, in-memory state capture, atomic write.
- `internal/daemon/snapshot_text.go` — text rendering, `ReadSnapshot`.
- `internal/daemon/tab_terminal.go` — `ResolveTerminal`, the daemon tabs'
  terminal resolution behind `terminal`.
- `internal/audit` — in-memory audit tail, line parser, `TailFile`, `Redact`.
- `cmd/orch/status.go` — `orch status`.
