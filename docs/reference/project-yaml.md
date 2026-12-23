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
updated_by: agent
```

## `harness:`

| Field | Meaning |
|---|---|
| `harness:` | Optional. The agent harness (a name in the daemon's harness registry: `claude-acp`, `codex-acp` or a `harnesses.yaml` entry, see `orch harness ls`) the project's agents launch under when nothing more specific picks one. Empty means the daemon default, `claude-acp`. |

Precedence, first match wins
([agent-extensibility I.2](../proposals/agent-extensibility.md#i2-how-a-project-task-or-kind-picks-a-harness)):
the task's `harness:`, then the project's `harness:`, then the kind's (none
yet), then the daemon default `claude-acp`.

To add a harness with a tool chain (a JDK, Node, Python image), see
[how-to/toolchain-image.md](../how-to/toolchain-image.md).

- **Task and commit agents** use the task's harness, else the project's. The
  commit agent always runs in the same harness as its task, so `verify:`
  builds on the task's tool chain.
- **Planning and the wolf** use the project's harness (they ignore task
  harnesses). A wolf on the host path (`--wolf-host`) has no image and is
  unaffected; a wolf summoned while the project harness is unknown starts on
  the default so it can fix the name (`wolf_harness_default`).
- **Review, archive, the project agent** and the daemon's persistent agents
  (workingman, Step-Up, concierge, sleepy-head) keep the daemon default.

Names are checked against the registry before anything launches. An unknown
project `harness:` blocks the project at planning (`planning_harness_error`).
An unknown task `harness:` (or an unknown project harness that a
not-yet-committed task without one would inherit) blocks the project when the
task graph is loaded, before any worktree is cut (`taskgraph_harness_error`).
The task edit (`PATCH /projects/{id}/tasks/{name}` with `harness`) refuses an
unknown name with a 400.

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

## `updated_by`

Writes the daemon makes itself carry `updated_by: daemon` in `project.yaml`,
so the daemon ignores its own fsnotify events. Agents and the TUI's request
commands write `updated_by: agent`, so the daemon acts on them.

## Task fields shown in the TUI

| Field | Meaning |
|---|---|
| `depends_on_reasons:` | Optional map from each `depends_on` name to a few-word reason for the edge (`add-healthz-handler: wires the new handler`), written by the planning agent. The TUI's Tasks pane tree shows it on the edge. Informational only: scheduling reads `depends_on`, which stays a plain list of names. |
| `model:` | Requested model: `default` (claude picks), an alias like `opus`, or a full id. |
| `resolved_model:` | The concrete model the session reported, recorded by acp-wrapper, e.g. `claude-opus-5-5`. |
| `harness:` | Requested agent harness, a name in the daemon's harness registry. Empty means the project's `harness:`, else `claude-acp` (claude over ACP on the `--acp-image` template); see [`harness:`](#harness). |
| `resolved_harness:` | The sbx template the sandbox was created from (the `-t` image, or `claude` for the stock template). |
| `resolved_prompt:` | The short template version of the instructions the task's agent was launched with, written by the daemon with `status: running` ([agent-extensibility X.4](../proposals/agent-extensibility.md#x4-versioning-and-audit)). |
| `static_mcps:` | Catalog server names for the sandbox's MCP gateway ([how-to/mcp-gateway.md](../how-to/mcp-gateway.md#3-choose-which-servers-a-sandbox-gets)). List `bacon` for a task that triggers or inspects Bacon CI; it needs `ocm` logged in on the gateway host ([how-to/mcp-gateway.md § 4](../how-to/mcp-gateway.md#4-give-a-task-bacon-ci)). |
| `policies:` | sbx policy rules applied in order right after `sbx create`. |
