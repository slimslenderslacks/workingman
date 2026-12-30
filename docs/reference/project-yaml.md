# `project.yaml` reference

Each directory under a watched `--root` that holds a `project.yaml` is a
project. The fully commented schemas are
[`examples/project.yaml`](../../examples/project.yaml) and
[`examples/tasks/*.yaml`](../../examples/tasks). The status transitions are
in [explanation/state-machine.md](../explanation/state-machine.md).

```
status: ready    → planning agent (writes tasks/*.yaml, sets status: working)
status: working  → task agent → commit agent → next task → ... → status: done
status: blocked  → wolf agent + Inbox/channel notification
status: done     → terminal

cleanup: true    → archive agent (checked ahead of the status routing;
                   commits whatever needs it, sets cleaned: true)
                 → daemon pushes what is ahead, then sets archive: true
```

Older versions of `orch` named this file `.project.yaml`. At startup the
daemon renames any legacy `.project.yaml` it finds under a root to
`project.yaml` (logged as `project_file_migrated`). A directory that already
has a `project.yaml` is left alone.

## Example

```yaml
description: |
  Add a /healthz endpoint to the gateway and a matching probe in the
  deploy manifests.

repos:
  - org: docker
    name: gateway
  - org: docker
    name: deploy-manifests

branch: feat/healthz-probe
status: ready
cron: "*/15 * * * *"   # optional; wake the project every 15 minutes
cron_max_runs: 96      # required with cron (or cron_until): stop after 96 cycles
cron_runs: 12          # daemon-owned cycle counter
replan: true           # optional; daemon-owned "re-plan the existing tasks" request
cleanup: true          # optional; "please run the archive agent" (set by :cleanup)
archive: true          # optional; "the cleanup finished" (set by the daemon)
hide: true             # optional; display only — keep this project out of the TUI gallery
harness: claude-acp-java  # optional; the project's default agent harness
pipeline:              # optional; declared agent kinds run at fixed points
  task_gates:          # review each task after success, before the commit queue
    - security-review
updated_by: agent
```

## `harness:`

| Field | Meaning |
|---|---|
| `harness:` | Optional. The agent harness (a name in the daemon's harness registry: `claude-acp`, `codex-acp` or a `harnesses.yaml` entry, see `orch harness ls`) the project's agents launch under when nothing more specific picks one. Empty means the daemon default, `claude-acp`. |

Precedence, first match wins
([agent-extensibility I.2](../proposals/agent-extensibility.md#i2-how-a-project-task-or-kind-picks-a-harness)):
the task's `harness:`, then the project's `harness:`, then the kind's (a
declared kind's `harness:`, such as a task gate's), then the daemon default
`claude-acp`.

To add a harness with a tool chain (a JDK, Node, Python image), see
[how-to/toolchain-image.md](../how-to/toolchain-image.md).

- **Task and commit agents** use the task's harness, else the project's. The
  commit agent always runs in the same harness as its task, so `verify:`
  builds on the task's tool chain.
- **Planning and the wolf** use the project's harness (they ignore task
  harnesses). A wolf on the host path (`--wolf-host`) has no image and is
  unaffected; a wolf summoned while the project harness is unknown starts on
  the default so it can fix the name (`wolf_harness_default`).
- **Task gates** use the task's harness, else the project's, else the
  `harness:` in the gate's kind file, so a gate sees the task's tool chain.
- **Review, archive, the project agent** and the daemon's persistent agents
  (workingman, Step-Up, concierge, sleepy-head) keep the daemon default.

Names are checked against the registry before anything launches. An unknown
project `harness:` blocks the project at planning (`planning_harness_error`).
An unknown task `harness:` (or an unknown project harness that a
not-yet-committed task without one would inherit) blocks the project when the
task graph is loaded, before any worktree is cut (`taskgraph_harness_error`).
The task edit (`PATCH /projects/{id}/tasks/{name}` with `harness`) refuses an
unknown name with a 400.

## `pipeline:`

Optional. The project's **hooks**: declared agent kinds that the daemon runs
at fixed points of the task and project lifecycle
([agent-extensibility M.2](../proposals/agent-extensibility.md#m2-recommended-named-hook-points)).
Hooks are per project only. There is no global or daemon-wide default, so a
project without a `pipeline:` block (or with `pipeline: {}`) runs no hooks.
To run the same gates everywhere, list them in each project.

```yaml
pipeline:
  task_gates:
    - security-review
    - test-coverage
```

| Field | Meaning |
|---|---|
| `task_gates:` | A list of declared kind names of shape `task-gate`, in the order they run. After a task agent reports `success`, and before the task joins the commit queue, each gate reviews the task's worktree (read-only), one at a time. `pass` runs the next gate, and after the last the task is queued. `fail` sends the task back to `ready`, spending one attempt, with the gate's findings in its next prompt. `block` blocks the project. See [how-to/task-gates.md](../how-to/task-gates.md) and [state-machine.md § task gates](../explanation/state-machine.md#task-gates-success--queued-or-back-to-ready). |
| `after_plan:` | A list of declared kind names of shape `project-hook`. After a planning run leaves the project at `working`, and before any of its tasks starts, each hook reviews the plan: `pass`, `revise` (the planner is relaunched with the critique) or `block`. See [how-to/project-hooks.md](../how-to/project-hooks.md). |
| `after_integrate:` | A list of `project-hook` kinds that run after each task is integrated, told the task's name. Informational only: a `pass` or `fail` is recorded and logged, and nothing is held back or blocked. |
| `before_idle:` | A list of `project-hook` kinds that run when every task is committed, before the project goes idle. `pass` lets it complete. `fail` lists new tasks, which the daemon writes as `ready` tasks, and the project stays `working`. A fail with no tasks blocks the project. |

A name in `task_gates:` must be a kind that a file in the daemon's agents
dir declares (`orch daemon --agents-dir`, default
`~/.config/workingman/agents`), with shape `task-gate`, and that passes its
checks. Otherwise the project blocks when a task first reaches its gates
(`task gate <kind> of task "<task>" cannot run: ...`). A gate is never
skipped. A blank entry is ignored, and a name listed twice runs once. Both
are logged as `project_config_warning`. The list is re-read each time a gate
starts, so an edit applies to the next gate to run.

## Schedule fields

| Field | Meaning |
|---|---|
| `cron:` | Standard 5-field cron schedule. See [state-machine.md § the cron-driven recurring cycle](../explanation/state-machine.md#idle-and-the-cron-driven-recurring-cycle). |
| `cron_until:` | RFC3339 timestamp: an absolute deadline for the schedule. |
| `cron_max_runs:` | Cycle limit: how many firings that actually started a cycle the schedule gets. |
| `cron_runs:` | Daemon-owned count of cycles started so far. |
| `replan:` | Daemon-owned. Set on a cron firing to make the planning agent re-plan the existing tasks; cleared once a planning session moves the project off `ready`. Agents should not write it. |

### Stop conditions

A `cron:` schedule must come with a stop condition: either `cron_until:` or
`cron_max_runs:`. They express the same idea in two ways. Either one is
enough, and if both are set, whichever trips first wins.

That stop condition is the *only* thing that ends a schedule. `status: done`
does **not**, because done is the resting state between cycles, not the end of
a recurring work stream. A project with `cron:` and *no* stop condition is not
scheduled at all. The daemon blocks it and summons the wolf agent, because a
schedule that can never end would keep waking the project up forever.

### `cron_max_runs` counts work, not wake-ups

`cron_max_runs: 30` means 30 firings that actually started a cycle, and the
30th does its work before the schedule is retired. The daemon increments
`cron_runs` after the cycle starts and unregisters the schedule (logging
`cron_unscheduled`) once the count reaches the limit.

A firing that starts no cycle is *not* charged. That is a firing that lands on
a project still `working` through the previous cycle, or `blocked`, or being
archived. It logs `cron_run_not_counted` alongside `cron_replan_skipped`, and
still pokes the project as a recovery poll.

This tradeoff is deliberate. Because skipped firings don't use up the budget,
a project stuck in a non-idle status can keep waking up past `cron_max_runs`.
`cron_until` is the absolute wall-clock bound for that case. There is no
second, hidden cap on firings: a schedule that has produced no cycles has, by
this definition, used none of its runs.

## Lifecycle flags

| Field | Meaning | Written by |
|---|---|---|
| `cleanup:` | *request*: "run the archive agent on this project" | the TUI's `:cleanup` (as `updated_by: agent`, so the daemon sees the event); cleared by the daemon when the agent's session ends |
| `cleaned:` | *agent result*: every repo is clean and committed; the agent never pushes | the cleanup agent, on success only; cleared by the daemon with `cleanup:` |
| `archive:` | *result*: the cleanup succeeded and the daemon's push of every repo that was ahead landed; the daemon archives right after | the daemon, after its push succeeds |
| `hide:` | display only: keep the work stream out of the TUI gallery (default `false`) | `:hide` / `:show` (as `updated_by: daemon`) |

See [state-machine.md § the cleanup / archive side-flow](../explanation/state-machine.md#3-the-cleanup--archive-side-flow-orthogonal-to-status).

## Upstream merge fields

The daemon watches each repo's origin base branch while a project is `working`
and, when the project branch no longer contains it, launches the merge agent
([agents.md § 13](agents.md#13-merge-agent), [how-to](../how-to/merge-upstream.md)).

| Field | Meaning | Written by |
|---|---|---|
| `merge_upstream:` | `false` turns the check off for a project that must stay on the base it started from. Absent means enabled. | you |
| `merge_asked:` | Map of repo (workspace dir name) to the origin base commit the merge agent was last launched for, so the operator is asked once per upstream move, also across daemon restarts. Don't edit it. | the daemon |

## `updated_by`

Writes the daemon makes itself carry `updated_by: daemon` in `project.yaml`,
so the daemon ignores its own fsnotify events. Agents and the TUI's request
commands write `updated_by: agent`, so the daemon acts on them.

## Task fields shown in the TUI

| Field | Meaning |
|---|---|
| `fetch_base:` | `true` makes the daemon fetch `origin/<base>` of every repo into the task's worktree on the host, once per launch of the task (retries and resumes included), just before its task agent starts. `<base>` is the repo's `base_branch`, else origin's default branch, else `main`. The task agent must not fetch (it has no network access) and only merges, resolves conflicts and runs tests; pushes stay with the daemon after the commit agent. A failed fetch blocks the launch. Written by the merge agent, a planner or a wolf; see [merge-upstream](../how-to/merge-upstream.md). |
| `depends_on_reasons:` | Optional map from each `depends_on` name to a few-word reason for the edge (`add-healthz-handler: wires the new handler`), written by the planning agent. The TUI's Tasks pane tree shows it on the edge. Informational only: scheduling reads `depends_on`, which stays a plain list of names. |
| `model:` | Requested model: `default` (claude picks), an alias like `opus`, or a full id. |
| `resolved_model:` | The concrete model the session reported, recorded by acp-wrapper, e.g. `claude-opus-5-5`. |
| `harness:` | Requested agent harness, a name in the daemon's harness registry. Empty means the project's `harness:`, else `claude-acp` (claude over ACP on the `--acp-image` template); see [`harness:`](#harness). |
| `resolved_harness:` | The sbx template the sandbox was created from (the `-t` image, or `claude` for the stock template). |
| `gates:` | Daemon-written: the task's progress through its project's `pipeline.task_gates`, one entry per gate in run order, with `kind`, `result` (`pending`, `running`, `pass`, `fail` or `block`), the `prompt` version the gate ran with, and `at`. An entry at `fail` or `block` also has the gate's `summary` and `findings`. These are what the task's next attempt is told, and they are dropped once the task is committed. Agents must not write it. The TUI's task viewer shows it in a Gates section. See [`pipeline:`](#pipeline). |
| `resolved_prompt:` | The short template version of the instructions the task's agent was launched with, written by the daemon with `status: running` ([agent-extensibility X.4](../proposals/agent-extensibility.md#x4-versioning-and-audit)). |
| `static_mcps:` | Catalog server names for the sandbox's MCP gateway ([how-to/mcp-gateway.md](../how-to/mcp-gateway.md#3-choose-which-servers-a-sandbox-gets)). List `bacon` for a task that triggers or inspects Bacon CI; it needs `ocm` logged in on the gateway host ([how-to/mcp-gateway.md § 4](../how-to/mcp-gateway.md#4-give-a-task-bacon-ci)). |
| `policies:` | sbx policy rules applied in order right after `sbx create`. |
