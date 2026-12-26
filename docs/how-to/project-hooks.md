# Project hooks: review a plan, judge the finished project, react to integrations

A **plan hook** is an agent that reviews the task graph the planner just
wrote, before any of its tasks starts. It can let the plan run, send it back
to the planner with a critique, or block the project for a human. Plan hooks
are declared agent kinds of shape `project-hook`, and a project opts in
through `pipeline.after_plan` in its `project.yaml`. The design is
[agent-extensibility M.2](../proposals/agent-extensibility.md#m2-recommended-named-hook-points)
and [K.2](../proposals/agent-extensibility.md#k2-step-two-declared-kinds).
How the daemon runs a hook is in
[state-machine.md](../explanation/state-machine.md#after_plan-hooks-judging-the-plan-before-dispatch).

The same kind of agent can run at two more points. A **before_idle** hook
judges the finished project before it goes idle, and can send it back to
work with new tasks ([section 6](#6-judge-the-finished-project-before_idle-hooks)).
An **after_integrate** hook runs, for information only, after each task is
integrated ([section 7](#7-react-to-each-integration-after_integrate-hooks)).

This page shows how to declare a hook kind, write its prompt, turn it on for a
project, and find out why a plan is held.

## 1. Declare the kind

Put one file per kind in the daemon's agents dir, `--agents-dir` (by default
`~/.config/workingman/agents`, or `$XDG_CONFIG_HOME/workingman/agents`):

```yaml
# ~/.config/workingman/agents/plan-critic.yaml
name: plan-critic
shape: project-hook
description: Check that every task is small enough to review on its own.
prompt: plan-critic          # renders plan-critic.tmpl
harness: claude-acp          # optional; the project's harness: wins
workdir: control-dir         # optional; the only workdir a project-hook allows
mcp:
  servers: [post-office]     # the default; never github
timeout: 10m                 # optional; a hook that runs longer blocks the project
extra:                       # free-form data the template reads as .Extra
  max_tasks: 8
```

The shape fixes everything that matters for safety. A hook runs in the
project's control dir (the dir holding `project.yaml` and `tasks/`), which is
writable so it can write its result file. The project's source worktree is
mounted beside it **read-only**. Its sandbox is `<stream>-hook-<name>`. It has
no route to `github.com`, it is not persistent, and it cannot commit. A file
that asks for anything else fails validation. That includes the `github` MCP
server, `mcp.dynamic: true`, extra mounts, the observe mounts, `persistent:`,
and any other workdir. A failed file is logged as `agent_registry_invalid`,
and the daemon keeps the last good version of the kind.

A name may not shadow a built-in kind (`planning`, `task`, ...) or end in a
reserved sandbox suffix (`-commit`, `-wolf`, `-review`, `-archive`,
`-project`).

## 2. Write the prompt

The template lives in a prompt directory, like any other
([custom-prompts.md](custom-prompts.md)). A declared kind has no embedded
default, so the template must exist in one of your `--prompts-dir` layers.
It gets the same data as the planning prompt: `.ProjectPath`, `.TasksDir`,
`.Worktree` (the read-only source checkout), `.Repos`, `.Branch`,
`.MaxParallelTasks`, `.TaskGates`, plus `.Extra` and `.HookResultPath`.
The full list is in [prompt-data.md](../reference/prompt-data.md).
The template **must** reference `.HookResultPath`. A key under `.Extra` that
the kind file does not set fails the render.

```
{{/* ~/.config/workingman/prompts/plan-critic.tmpl */}}
You review a plan before it runs. Do not edit any file except the result file.

Read the project at {{.ProjectPath}} and every task file in {{.TasksDir}}.
The source is checked out, read-only, at {{.Worktree}}.

Check that the plan has at most {{.Extra.max_tasks}} tasks, that every task
can be reviewed on its own, and that depends_on is right.

Write your verdict to {{.HookResultPath}} as YAML:

  result: pass | revise | block
  summary: one line
  critique: |
    for revise: what the planner must change, task by task
```

`orch prompts check --dir ~/.config/workingman/prompts` tells you whether
the directory parses. It does not check declared kinds. The daemon does that
when it loads the kind and on every change to it: it checks that the template
reaches `.HookResultPath` and that it renders against planning's fixtures with
the kind's `extra:`. If any check fails, the daemon logs
`agent_registry_invalid`, and a project that names the kind blocks.

## 3. Turn it on for a project

Hooks are per project. There is no global default:

```yaml
# project.yaml
pipeline:
  after_plan:
    - plan-critic
```

Several hooks run in the order listed, one at a time. From then on, every
planning run that leaves the project at `working` is reviewed before any of
its tasks starts. That includes a run that plans a new intake request on a
project already working. Tasks that were already running keep running, and
the commit queue keeps integrating.

## 4. What each verdict does

| Result file | What the daemon does |
|---|---|
| `result: pass` | Runs the next hook. After the last one, dispatches the plan. |
| `result: revise` | Relaunches the planner with the `summary` and `critique`. The planner is told it is revising, and the hooks then review the revised plan from the first. The plan may be revised twice. A third revise blocks the project instead, and resets the count. |
| `result: block` | Blocks the project with `after_plan hook <kind> blocked the plan: <summary>`. The wolf takes it. Once a human unblocks the project, the plan is dispatched without re-running the hooks. |
| no file, a bad file, a broken sandbox, or past `timeout:` | Blocks the project with `after_plan hook <kind> failed: …`. The hook runs again once the project is unblocked. |

A hook the pipeline names that is missing, invalid, or a `task-gate` instead
of a `project-hook` blocks the project, with the reason, before any hook runs.
The daemon never skips a hook.

## 5. Debugging a held plan

- **Where the state is.** `<control dir>/hooks/after_plan.yaml` is the
  daemon's record: each hook's result, the prompt version it ran with, when
  it ran, the revision count, and any revision still owed. Each hook's own
  verdict is in `<control dir>/hooks/after_plan/<kind>.yaml`. Do not edit
  either file by hand while the daemon runs.
- **Audit events.** `plan_hooks_started`, `hook_dispatch`, `hook_passed`,
  `hook_revise`, `hook_revise_exhausted`, `hook_blocked`, `hook_failed`,
  `hook_kind_unusable`, `plan_hooks_passed`, and `dispatch_deferred_plan_hooks`
  (a scheduling pass that held the plan). After a restart, look for
  `session_reconciled`, `hook_released` and `plan_hooks_resumed`.
- **The kind's instructions.** The hook's rendered prompt is the control dir's
  `.orch/instructions.md` while it runs. The planner's next run overwrites it.
- **Stop and cleanup.** `:stop` and `cleanup` kill a running hook and put it
  back to pending. `:start`, or the end of the cleanup, runs it again.
- **Restart.** A live hook session is adopted and judged when it ends. A hook
  that was running with no session left is run again.

## 6. Judge the finished project: before_idle hooks

A `before_idle` hook runs when every task is committed, before the project
goes idle. It can let the project complete or send it back to work with new
tasks. It is the same `project-hook` kind, listed at another point:

```yaml
# project.yaml
pipeline:
  before_idle:
    - test-coverage
```

Its template gets the same data as at `after_plan`, with `.HookPoint` set to
`before_idle`, so one kind can serve both points. Its result file is
`<control dir>/hooks/before_idle/<kind>.yaml`:

```yaml
result: fail                 # pass | fail
summary: the api handlers have no tests
tasks:                       # for a fail: the work that would make it pass
  - name: api-tests
    description: |
      Add table tests for every handler in gateway/api.
    depends_on: [api]        # existing tasks, or other tasks in this list
    touches: [gateway/api/**]
  - name: api-docs
    description: Document the handlers' error codes.
    depends_on: [api-tests]
```

| Result file | What the daemon does |
|---|---|
| `result: pass` | Runs the next hook. After the last, the project completes: idle, or idle and watching its PR. |
| `result: fail` with `tasks:` | Writes each task as a `ready` task file (`attempts: 0`, `model: default`, `source: {kind: hook, ref: <kind>}`) and dispatches them; the project stays `working`, or goes back to it from `idle`. When they are committed, the hooks judge the project again. Three rounds of tasks are allowed in a row; the fail after that blocks the project and writes nothing. |
| `result: fail` with no usable task | Blocks the project with `before_idle hook <kind> failed the project and listed no task to fix it: <summary>`. |
| no file, a bad file, a broken sandbox, or past `timeout:` | Blocks the project with `before_idle hook <kind> failed: …`. The hook runs again once the project is unblocked. |

The daemon owns the task files: it slugifies each `name` to fit the work
stream's sandbox-name budget, renames one that is taken (`api-tests-2`),
drops a task with no `description`, and drops a `depends_on` entry that
names neither an existing task nor another task in the list. At most 20
tasks are kept.

## 7. React to each integration: after_integrate hooks

An `after_integrate` hook runs after each task is integrated, for example to
draft release notes. It is **informational only**: the task is already on
the branch, so whatever the hook reports, nothing is failed, blocked or held
back.

```yaml
# project.yaml
pipeline:
  after_integrate:
    - release-notes
```

Its template gets `.HookTask`, the name of the task just integrated (its file
is in `.TasksDir`), and `.HookPoint` set to `after_integrate`. Its result
file is `<control dir>/hooks/after_integrate/<kind>.yaml`, with
`result: pass | fail` and a `summary`. Both are recorded and logged
(`hook_passed`, `hook_fail_reported`); so is a hook that gives no verdict or
cannot run (`hook_failed`, `hook_kind_unusable`). The hooks run for one task
at a time, in the order the tasks were integrated, and wait while a planner
or another hook point's hooks work in the control dir.

A hook has no write access to the source. If it wants to record its notes,
it writes them under the control dir, or reports them to you through the
post-office.

## 8. Debugging before_idle and after_integrate

- **State.** `<control dir>/hooks/before_idle.yaml` holds each hook's
  result, the fingerprint of the committed graph they judged (`graph:`) and
  the round count. `<control dir>/hooks/after_integrate.yaml` holds the task
  the hooks are running for (`task:`), the tasks waiting (`queue:`) and each
  hook's result. Do not edit them by hand while the daemon runs.
- **Audit events.** `idle_hooks_started`, `idle_hooks_passed`,
  `dispatch_deferred_idle_hooks`, `hook_tasks_added`, `hook_task_dropped`,
  `hook_task_dep_dropped`, `hook_fail_exhausted`; `integrate_hooks_queued`,
  `integrate_hooks_waiting`, `integrate_hooks_resumed`,
  `integrate_hooks_done`, `hook_fail_reported`. `hook_dispatch`,
  `hook_passed`, `hook_failed`, `hook_kind_unusable` and `hook_released`
  carry `point=` to tell the hook points apart.
- **Stop, cleanup and restart** work as for `after_plan` hooks.
