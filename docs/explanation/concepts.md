# Concepts: sandboxed workloads, projects, worktrees and tasks

workingman (`orch`) is a tool for spinning up agent workloads. It takes a
free-form request ("add a `/healthz` endpoint and a probe for it"), breaks it
into small pieces of work, and runs each piece as its own **workload**: one
agent, with one job, in one sandbox. The results come back as reviewed
commits on a branch.

The concepts build on each other, and this page introduces them in that
order:

1. **sandboxes**: every workload runs in one, on a single local data plane;
2. **ACP sessions**: because of that, every running workload can be watched
   and steered the same way;
3. **worktrees** and **projects**: agent workloads share code through git
   worktrees that a project manages;
4. **planning** and **tasks**: a planning agent turns the project's goals
   into tasks, and the daemon turns each task into a workload with the
   capabilities it needs.

The daemon (`internal/daemon`) watches the files and decides which workload
runs next. The agents do the thinking and the code work. Each one writes its
result back to a YAML file, which the daemon reads to decide the next step.

This page explains the model and why it is built this way. For the exact
fields, flags and transitions, follow the links: the
[`project.yaml` reference](../reference/project-yaml.md), the
[per-agent reference](../reference/agents.md), the
[state machines](state-machine.md) and the
[parallel task worktrees design](parallel-task-worktrees.md). To try it end to
end, start with the [first-project tutorial](../tutorials/first-project.md).

## The picture

```mermaid
flowchart LR
    human([human]) -- "project.md /<br/>intake/*.md" --> P

    subgraph control["control dir (&lt;root&gt;/&lt;project&gt;/)"]
        P["project.yaml<br/>goals, repos, branch, status"]
        T["tasks/*.yaml<br/>depends_on, touches/areas,<br/>static_mcps, policies, status"]
    end

    subgraph plane["local data plane: sbx sandboxes, one acp-wrapper each<br/>(~/.workingman/sessions/&lt;id&gt;/agent.sock)"]
        PA["project agent"]
        PL["planning agent"]
        TA["task agent: task-a"]
        TB["task agent: task-b"]
        CA["commit agent"]
        WO["wolf"]
    end

    subgraph ws["wsp workspace ~/dev/workspaces/&lt;branch&gt;/"]
        S["shared checkout<br/>on the project branch"]
        W1[".worktrees/task-a/<br/>branch wm/&lt;branch&gt;/task-a"]
        W2[".worktrees/task-b/<br/>branch wm/&lt;branch&gt;/task-b"]
    end

    P <--> PA
    P --> PL
    S -. "read the source" .-> PL
    PL --> T
    T -- "daemon dispatch" --> TA
    T -- "daemon dispatch" --> TB
    TA --> W1
    TB --> W2
    W1 -- "rebase + ff-only" --> CA
    W2 -- "rebase + ff-only" --> CA
    CA --> S
    S -- "daemon pushes<br/>(review / archive)" --> remote[(GitHub)]
    P -. "blocked" .-> WO
    obs([TUI / web GUI /<br/>session prompts]) -. "observe and steer over ACP" .-> plane
```

## Workloads run in sandboxes

> **Key idea: all workloads run in sandboxes.**

Every agent orch starts is a workload, and every workload runs in an **sbx
sandbox** on the host. That covers the one-turn agents that move a project
along (project, planning, task, commit, review, archive), the persistent
ones (the wolf, the workingman agent, Step-Up), and the interactive sandboxes
the concierge builds. The only escape hatch is `--wolf-host`, which runs the
wolf directly on the host in a terminal tab
([terminal-control.md](terminal-control.md)).

In ACP mode (`--acp-image`, or `--acp-kit`) these sandboxes make up a single
local **data plane**. For each session the daemon's runner spawns one
`acp-wrapper` process (`cmd/acp-wrapper`, `internal/acpwrapper`). The
wrapper creates the sandbox from the image (by default the prebuilt
`slimslenderslacks/claude-code-acp`), execs the image's ACP client inside it
(`claude-acp-client`, which speaks the Agent Client Protocol over stdio), and
serves that stdio on a unix socket. Every session gets a directory under one
sessions root, by default `~/.workingman/sessions/<id>/` (`internal/session`):

- `session.json`: the sandbox name, the status (`starting`, `running`,
  `exited`, `failed`), and the project, task and kind that own it;
- `agent.sock`: the ACP socket;
- `stream.log`: every frame the agent sent, and every prompt it was given.

When the session ends, the wrapper removes the sandbox, unless the task's
status or `save_sandbox: true` says to keep it for a post-mortem. A task that
fails for good, or reports itself blocked, gets `save_sandbox` set for that
reason.

The sandbox name follows from the role: `<work-stream>-<task>` for a task
agent, `<work-stream>-<task>-commit` for its commit agent, and
`<work-stream>-project` or the bare work-stream name for project and
planning. Each task gets a sandbox of its own, so siblings can have
different grants (see [Planning](#planning-from-goals-to-task-workloads)).
Without ACP mode the same agents still run in sandboxes, through
`sbx exec claude -p` in terminal tabs, but they do not get the socket
described next.

## Observing and steering a running workload

Because every workload sits on the same data plane, every running workload
has the same handle: its ACP socket. Anything that can reach the socket can
watch the agent's output and send it a turn, and the wrapper's bridge lets
any number of clients do so at once. A client that connects late replays
`stream.log` to catch up.

All the ways orch watches or drives an agent go through that one handle:

- **Starting a turn.** An ACP session launches with its `.orch/` handoff
  written but no prompt. The daemon's primer (`internal/daemon/priming.go`)
  attaches and sends the opening turn, after claiming it with a
  compare-and-set on `prompt_count` in `session.json`, so a TUI attached to
  the same session never sends it a second time.
- **Watching.** The TUI lists the sessions root and dials each running
  session's `agent.sock`. A TUI or the web GUI attached to the daemon reaches
  the same stream through the daemon's API (`/sessions/{sid}/acp`). Press `a`
  in the TUI for the tab view ([observability.md](../reference/observability.md)).
- **Joining.** The wolf is a persistent session, so a human can type into it
  from the TUI or from a messaging channel
  ([messaging.md](../how-to/messaging.md)).
- **Steering.** A **session prompt** is a post-office request addressed to
  `session:<session-id>`. The daemon writes it into the session's socket as a
  new `session/prompt` turn, as if the operator had typed it. The operator,
  the wolf and the workingman agent can send one. That is how a task agent
  stopped by an API error is told to continue rather than killed
  ([session-prompts.md](session-prompts.md)).
- **Holding.** When a turn ends in an auth or API error, the primer stays
  attached and marks the session stalled in the state snapshot, so it waits
  for a resume turn instead of exiting
  ([session-prompts.md § Stalled sessions](session-prompts.md#stalled-sessions),
  [state-snapshot.md](../reference/state-snapshot.md)).
- **Recovering.** `session.json` holds everything a reader needs, so a
  restarting TUI reconnects to every running session and a restarting daemon
  matches each session back to the project and task that own it
  ([state machines](state-machine.md#ready--running-dispatch)).

## Worktrees and projects

> **Key idea: agent sandboxes get isolated worktrees managed by a _project_.**

A sandbox isolates an agent from the host, but code work also has to come
together. Agent workloads get git worktrees so that parallel agents can
*integrate* their changes onto one branch, and so that agents working locally
(the planner, the wolf, a human's own session) can see changes that are
still in progress. The project is what owns those worktrees.

### Projects

A project is a shared set of goals plus the resources, such as GitHub
repositories, that agent workloads collaborate on. It is a directory under a
watched `--root` that holds a `project.yaml`. That directory is the project's
**control dir**. It holds the project file, the `tasks/` directory, an
`intake/` directory for new requests, and the `.orch/` handoff for the agents
that run there (project, planning, wolf).

- **`project.md`** is how a project starts. A human drops a free-form
  description into `<root>/<name>/project.md`. The daemon turns it into a
  `project.yaml` seed that has only `description:` set and no `status:`. This
  is the "unpopulated" state (`Project.Unpopulated()`).
- **`project.yaml`** is the populated form: `description` (the goals),
  `repos` (and `new_repos`, the resources), `branch`, an optional `cron`
  schedule, `review`, and limits such as `max_parallel_tasks` and `verify`
  (`internal/project/project.go`). The **project agent** writes it from the
  seed, or sets `status: blocked` with a reason if the description is not
  enough to act on.
- **`intake/`** is how work is added to a project that already exists. Each
  markdown file dropped there is a request. `handleIntakeFile`
  (`internal/daemon/intake.go`) gets a planner onto it whatever the project's
  status. On a `working` project the planner runs beside the tasks already in
  flight. The planner renames each file to `*.processed` once it has made
  tasks for it, so the unrenamed file is itself the durable record that work
  is still unplanned.
- **`status`** is a small enum (`internal/project/status.go`): `ready`
  (planning should run), `working` (tasks are being dispatched), `blocked`
  (a human or the wolf is needed), `idle` (everything committed, possibly
  still watching a PR), `merged` (every branch landed), and `stopped`, a pause
  a human asks for. Whether an idle project is watching a PR or waking on a
  timer is read from its data (`review`, `pull_requests`, `cron`), not from
  extra status values. The [state machines](state-machine.md#1-project-status)
  page has the full diagram.

The project file is the single source of truth for a project. Agents and
humans both edit it, and `updated_by` records who wrote last.

### Worktrees

All of a project's code work happens in one **wsp workspace**, by default
`~/dev/workspaces/<project-branch>/` (`workspace.Manager.Create`). It holds
one directory per repo, and each repo's main working tree is checked out on
the **shared branch**, the project's `branch`. The planner and the wolf get
this workspace mounted so they can read the real source, including whatever
has been integrated so far.

Task agents do not work in it directly. When a task is first dispatched, the
daemon cuts a **task worktree** at `<workspace>/.worktrees/<task>/`. This is
one `git worktree` per repo, on the task branch `wm/<project-branch>/<task>`,
started from the shared tip at that moment, and recorded on the task file as
`worktree`, `task_branch` and `base` (`internal/daemon/worktree.go`,
`internal/worktree`). The task's sandbox mounts only that worktree, the
repos' git common dirs (so its commits land in the shared repos), the Go
module cache, and the control dir (so it can write its task file back). It
never mounts the shared checkout. The task agent may commit on its branch,
but it must not touch any other ref. Retries reuse the same worktree, so a
later attempt can see, keep or undo what the previous one did.

Integration is serialized. Finished tasks wait in a per-project **commit
queue** (in the order they succeeded), and one **commit agent** at a time
takes the head of the queue. It rebases the task branch onto the shared tip,
runs the optional `verify:` build check, and fast-forwards the shared branch
with `git merge --ff-only`. A conflict or a failed check does not publish
anything. It writes an `integration:` report, and the task is re-run on the
new tip with the conflicting files named in its prompt. Once the work is
committed, the daemon checks that the commits are ancestors of the shared
branch and only then removes the worktree and its branch.

Nothing in a sandbox pushes. Task branches are never pushed at all, and the
commit agent's sandbox has no route to the git host. The shared branch is
pushed only by the daemon, on the host, as a fast-forward that is never
forced. That happens before a review agent looks at a watched PR, or when a
project is archived ([push tasks](state-machine.md#push-tasks-the-daemon-publishes),
[ssh-agent.md](ssh-agent.md)). The full design, with its options and risks,
is in [parallel-task-worktrees.md](parallel-task-worktrees.md).

## Planning: from goals to task workloads

A **planning agent** runs when a project is `ready`, or when intake is
pending. It starts in its own sandbox with the control dir and the shared
workspace mounted, so it can see three things at once: the project's goals
(`project.yaml`), the current state of its resources (the source on the
shared branch), and the current set of tasks in `tasks/*.yaml`, whether
in progress or already committed (`internal/prompts/templates/planning.tmpl`).
When `project.yaml` has changed since the last planning run, its prompt lists
what changed.

The planner writes its plan as task files and sets the project to `working`.
It does not run anything itself. The daemon picks up each task when it is
ready, and builds a workload environment with the capabilities that task
declared, and no more:

- **Image and harness.** `harness:` picks the agent harness. Empty, the
  norm, means claude over ACP on `--acp-image`; `codex-acp` runs OpenAI Codex
  on `--codex-image`. The image fixes the toolchain and the in-sandbox ACP
  client ([sandbox-image.md](../how-to/sandbox-image.md)). `model:` picks the
  model. The task file records what actually ran in `resolved_harness` and
  `resolved_model`.
- **MCP servers.** The sandbox gets no credentials. It gets one URL,
  `MCP_URL`, for a sub-gateway that the host's codemode mints just for that
  sandbox. The sub-gateway exposes only the catalog servers in the task's
  `static_mcps` (or the daemon's default set), plus `post-office` so the
  agent can escalate. Tokens stay on the host
  ([mcp-gateway.md](mcp-gateway.md)).
- **Policies.** A task's `policies:` are `sbx policy` allow/deny rules over
  network or filesystem resources (`internal/policy`), applied right after
  the sandbox is created. A route a task did not get up front can be
  requested at run time through the Step-Up agent, which asks the operator
  before the daemon applies it ([messaging.md § Step-Up](../how-to/messaging.md#step-up)).
- **Mounts.** The task's own worktree, as described in
  [Worktrees](#worktrees).

The prompt is part of the environment too. Each agent kind has one template
in `internal/prompts/templates/`. Before launch, `internal/setup` writes the
rendered template as `.orch/instructions.md` and the structured data as
`.orch/context.yaml` into the agent's working directory, and the opening
turn tells the agent to read them.

## Tasks

A task file (`internal/task/task.go`) is a unit of work small enough for one
agent run and one review:

- **`name`** and **`description`**: a stable kebab-case identity and what to
  do. The name is part of the sandbox name, so its length is capped and is
  repaired on load if an agent gets it wrong (`taskgraph.Load`).
- **`depends_on`**: the tasks whose results this one needs. The daemon builds
  a DAG from these (`internal/taskgraph`). A task is ready only when every
  dependency is `committed`. A cycle or an unknown dependency blocks the
  project; it is never silently skipped.
- **`touches`** and **`areas`**: optional *independence hints*. `touches`
  lists globs for the files the task expects to change. `areas` lists coarse
  shared hotspots such as `go-deps` or `generated-docs`. The scheduler runs
  two tasks at the same time only when their hints do not overlap, and a task
  with no hints overlaps everything. Parallelism is therefore opt-in, one task
  at a time ([Planning independence hints](parallel-task-worktrees.md#planning-independence-hints)).
- **`static_mcps`**, **`policies`**, **`harness`** and **`model`**: the
  capabilities of the task's workload (see
  [Planning](#planning-from-goals-to-task-workloads)).
- **`status`**, **`attempts`**, **`failure_reason`**: the task's progress.
  The enum is `ready → running → success → committed`, with `failed` and
  `blocked` on the side. The daemon writes `running` itself at dispatch, the
  task agent writes `success` or `failed` (with a reason), and the commit
  agent writes `committed` with a `summary` and a `commits:` list. A failed
  task is retried up to three times (`task.MaxAttempts`) in the same worktree,
  and each retry's prompt says what the earlier run left behind. After that
  the project blocks
  ([task status](state-machine.md#2-task-status)).

This page was written by one such task. Its file, with `depends_on: []` and
`touches: [workingman/docs/explanation/concepts.md]`, let it run beside the
other documentation tasks of the same project.

## The agents that move work

Each agent reads its `.orch/` handoff, does one job, writes its result to a
file the daemon reads, and exits. The
[agents reference](../reference/agents.md) documents every kind. These four
carry a project from request to commits:

| Agent | Runs when | Works in | Writes |
|---|---|---|---|
| **project** | `project.yaml` is unpopulated | control dir | the populated `project.yaml`, `status: ready` (or `blocked`) |
| **planning** | `status: ready`, or intake is pending | control dir, plus the shared workspace so it can read the source | `tasks/*.yaml`, `status: working` |
| **task** | a task is ready and admitted by the scheduler | its own worktree and sandbox | code (optionally commits on its task branch), `status: success` or `failed` + `failure_reason` |
| **commit** | a task is at the head of the commit queue | the shared workspace, its own sandbox | the integrated shared branch, `status: committed` + `summary` + `commits` (or an `integration:` report) |

Around them: the **wolf** is an interactive session summoned whenever a
project blocks, for a human to diagnose and unblock it. The **review** agent
turns unresolved PR comments and failed checks on a watched PR into new tasks.
The **archive** agent runs on `cleanup: true`. The daemon itself never edits
code. It schedules, retries, verifies and pushes.

## How this helps plan solutions to coding problems

Each of these points follows from how the pieces above are built.

**Decomposition into reviewable units.** The planner has to write the problem
down as named tasks, each with a description that a fresh agent, in a fresh
sandbox, with no other context, can act on. Each task ends as one integrated
change with a `summary` and a `commits:` list. The plan is a directory of
small YAML files that a human can read, edit or delete before or during the
run, and the history is the same set of files with their outcomes filled in.

**Explicit dependencies instead of implied order.** `depends_on` says what
must land before what, and the daemon enforces it: a task cannot start until
its dependencies are `committed`, and a cycle or a missing dependency blocks
the project instead of guessing. Ordering mistakes in a plan surface as a
clear error in the plan, not as a broken build halfway through.

**Isolation that makes parallelism safe.** Every task has its own worktree,
branch and sandbox, so concurrent tasks cannot see or break each other's
half-done work. Overlap is checked conservatively from `touches` and
`areas`, with "no hints" meaning exclusive. Integration goes through one
commit agent per project, rebasing and fast-forwarding only. So the plan can
take as much parallelism as its hints justify (up to `max_parallel_tasks`,
default 5) without trading away a linear, buildable shared branch. Hint
accuracy is audited afterwards (`touches_exceeded`), so a planner that keeps
underestimating its file set shows up in the logs.

**Failure is data, and retries are bounded.** A failing task writes a
`failure_reason`. A failed integration writes an `integration:` report naming
the repo, the files and the tasks that landed in the meantime. The next
attempt starts in the same worktree with that information in its prompt,
instead of starting blind. Retries are capped (three for a task, two for an
integration, three for planning and the project agent) and then the project
blocks with the reason. A plan never loops silently, and a human always gets
a specific question rather than a stalled run.

**Every workload can be watched and steered.** Because every agent runs on
the same data plane, every one of them can be watched live and given another
turn the same way, whatever its role. An agent stopped by an API error is
held, not lost, and can be told to continue with its context intact
([session-prompts.md](session-prompts.md)).

**Humans stay in the loop at the right points.** People state intent
(`project.md`, `intake/` files) and do not have to drive sessions. Agents
that get stuck ask through post-office (the shared escalation block in every
lifecycle template). A blocked project gets a wolf session that a human can
join from the TUI or a messaging channel ([messaging.md](../how-to/messaging.md),
[channels.md](../how-to/channels.md)). New intake on a busy project is
planned beside the running tasks, so requirements can change mid-run without
a restart.

**Least privilege and reproducible environments.** Each agent runs from a
pinned image, in a fresh sandbox, with only the mounts, MCP servers and
network routes its task declared. Credentials stay on the host (in
codemode and the daemon's ssh agent), and pushing happens only on
the host. A plan therefore says not just *what* each step does but *what it
is allowed to touch*, and a task that needs more must ask for it.

**Recoverable at every step.** All state is in files: `project.yaml`,
`tasks/*.yaml`, the worktrees, the session directories and the commit queue,
which is rebuilt from the task files. A daemon restart picks up where it left
off ([state machines](state-machine.md#ready--running-dispatch)). A plan can
be paused with `stopped`, edited, and resumed.

The result is a different way of working on a coding problem. Instead of one
long agent session that holds the whole problem in its context, the problem
is cut into small, isolated, checkable workloads, and a deterministic
scheduler works through them. The judgment goes where it is needed: planning,
individual tasks, conflict resolution, and the human at a block.
