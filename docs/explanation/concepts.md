# Concepts: projects, worktrees, tasks and sandboxes

workingman (`orch`) turns a free-form request ("add a `/healthz` endpoint and
a probe for it") into reviewed commits on a branch. It does this with four
kinds of object and a few kinds of agent that move work between them:

- a **project** says *what* is wanted and *where* (which repos, which branch);
- **tasks** split the project into small units of work with explicit
  dependencies;
- **worktrees** give each task its own git checkout, on its own branch;
- **sandboxes** give each agent run its own isolated machine, with only the
  tools, MCP servers and network routes it was granted.

The daemon (`internal/daemon`) watches the files and decides which agent runs
next. The agents do the thinking and the code work. Each one writes the result
back to a YAML file, which the daemon reads to decide the next step.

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
        P["project.yaml<br/>repos, branch, status"]
        T["tasks/*.yaml<br/>depends_on, touches/areas,<br/>status, attempts"]
    end

    subgraph ws["wsp workspace ~/dev/workspaces/&lt;branch&gt;/"]
        S["shared checkout<br/>on the project branch"]
        W1[".worktrees/task-a/<br/>branch wm/&lt;branch&gt;/task-a"]
        W2[".worktrees/task-b/<br/>branch wm/&lt;branch&gt;/task-b"]
    end

    P -- project agent --> P
    P -- planning agent --> T
    T -- "task agent<br/>(sandbox &lt;stream&gt;-task-a)" --> W1
    T -- "task agent<br/>(sandbox &lt;stream&gt;-task-b)" --> W2
    W1 -- "commit agent:<br/>rebase + ff-only" --> S
    W2 -- "commit agent:<br/>rebase + ff-only" --> S
    S -- "daemon pushes<br/>(review / archive)" --> remote[(GitHub)]
    P -. "blocked" .-> wolf([wolf agent + human])
```

## Projects

A project is a directory under a watched `--root` that holds a
`project.yaml`. That directory is the project's **control dir**. It holds the
project file, the `tasks/` directory, an `intake/` directory for new requests,
and the `.orch/` handoff for the agents that run there (project, planning,
wolf).

- **`project.md`** is how a project starts. A human drops a free-form
  description into `<root>/<name>/project.md`. The daemon turns it into a
  `project.yaml` seed that has only `description:` set and no `status:`. This
  is the "unpopulated" state (`Project.Unpopulated()`).
- **`project.yaml`** is the populated form: `description`, `repos` (and
  `new_repos`), `branch`, an optional `cron` schedule, `review`, and limits
  such as `max_parallel_tasks` and `verify` (`internal/project/project.go`).
  The **project agent** writes it from the seed, or sets `status: blocked`
  with a reason if the description is not enough to act on.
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

## Tasks

The planning agent breaks a project into `tasks/*.yaml` files
(`internal/task/task.go`). Each task is a unit of work small enough for one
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
- **`static_mcps`** and **`policies`**: what the task's sandbox may reach (see
  [Sandboxes](#sandboxes)).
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

## Worktrees

All of a project's code work happens in one **wsp workspace**, by default
`~/dev/workspaces/<project-branch>/` (`workspace.Manager.Create`). It holds
one directory per repo, and each repo's main working tree is checked out on
the **shared branch**, the project's `branch`. The planner and the wolf get
this workspace mounted so they can read the real source.

Task agents do not work in it directly. When a task is first dispatched, the
daemon cuts a **task worktree** at `<workspace>/.worktrees/<task>/`. This is
one `git worktree` per repo, on the task branch `wm/<project-branch>/<task>`,
started from the shared tip at that moment, and recorded on the task file as
`worktree`, `task_branch` and `base` (`internal/daemon/worktree.go`,
`internal/worktree`). The task agent may commit there, but it must not touch
any other ref. Retries reuse the same worktree, so a later attempt can see,
keep or undo what the previous one did.

Integration is serialized. Finished tasks wait in a per-project **commit
queue** (in the order they succeeded), and one **commit agent** at a time
takes the head of the queue. It rebases the task branch onto the shared tip,
runs the optional `verify:` build check, and fast-forwards the shared branch
with `git merge --ff-only`. A conflict or a failed check does not publish
anything. It writes an `integration:` report, and the task is re-run on the
new tip with the conflicting files named in its prompt. Once the work is
committed, the daemon checks that the commits are ancestors of the shared
branch and only then removes the worktree and its branch.

Nothing in a sandbox pushes. Task branches are never pushed at all. The shared
branch is pushed only by the daemon, on the host, as a fast-forward that is
never forced. That happens before a review agent looks at a watched PR, or
when a project is archived ([push tasks](state-machine.md#push-tasks-the-daemon-publishes),
[ssh-agent.md](ssh-agent.md)). The full design, with its options and risks,
is in [parallel-task-worktrees.md](parallel-task-worktrees.md).

## Sandboxes

Every one-turn agent runs in an **sbx sandbox**. An `acp-wrapper` process on
the host creates it from the `--acp-image` image (by default the prebuilt
`slimslenderslacks/claude-code-acp`), runs `claude` inside it over ACP, and
removes the sandbox when the turn ends (`internal/runner`,
`internal/acpwrapper`). The sandbox name follows from the role:
`<work-stream>-<task>` for a task agent, `<work-stream>-<task>-commit` for its
commit agent, and `<work-stream>-project` or the bare work-stream name for
project and planning. Each task gets a sandbox of its own, so siblings can
have different grants.

What a sandbox can reach is decided per task:

- **Mounts.** A task sandbox mounts only its own worktree, the repos' git
  common dirs (so its commits land in the shared repos), the Go module cache,
  and the control dir (so it can write its task file back). It never mounts
  the shared checkout.
- **MCP sub-gateways.** The sandbox gets no credentials. It gets one URL,
  `MCP_URL`, for a sub-gateway that the host's standalone-codemode mints just
  for that sandbox. The sub-gateway exposes only the catalog servers in the
  task's `static_mcps` (or the daemon's default set), plus `post-office` so
  the agent can escalate. Tokens stay on the host
  ([mcp-gateway.md](mcp-gateway.md)).
- **Policies.** A task's `policies:` are `sbx policy` allow/deny rules over
  network or filesystem resources (`internal/policy`), applied right after
  the sandbox is created. The commit agent's sandbox has no route to the git
  host at all. A route a task did not get up front can be requested at run
  time through the Step-Up agent, which asks the operator before the daemon applies it.
- **Images.** The image fixes the toolchain and the in-sandbox ACP client.
  Every task currently runs the one implemented harness, claude over ACP
  ([sandbox-image.md](../how-to/sandbox-image.md)). The task file records
  what actually ran in `resolved_harness` and `resolved_model`.

When a task fails for good, or reports itself blocked, the daemon sets
`save_sandbox: true` so the sandbox is kept for a post-mortem instead of being
removed.

## The agents that move work

Each agent kind has one template in `internal/prompts/templates/`. Before
launch, `internal/setup` writes the rendered template as
`.orch/instructions.md` and the structured data as `.orch/context.yaml` into
the agent's working directory. Each agent reads those, does one job, writes
its result to a file the daemon reads, and exits. The
[agents reference](../reference/agents.md) documents all eleven kinds. These
four carry a project from request to commits:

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
down as named tasks, each with a description that a fresh agent, with no
other context, can act on. Each task ends as one integrated change with a
`summary` and a `commits:` list. The plan is a directory of small YAML files
that a human can read, edit or delete before or during the run, and the
history is the same set of files with their outcomes filled in.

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
standalone-codemode and the daemon's ssh agent), and pushing happens only on
the host. A plan therefore says not just *what* each step does but *what it
is allowed to touch*, and a task that needs more must ask for it.

**Recoverable at every step.** All state is in files: `project.yaml`,
`tasks/*.yaml`, the worktrees and the commit queue, which is rebuilt from the
task files. A daemon restart picks up where it left off ([state
machines](state-machine.md#ready--running-dispatch)). A plan can be paused
with `stopped`, edited, and resumed.

The result is a different way of working on a coding problem. Instead of one
long agent session that holds the whole problem in its context, the problem
is cut into small, isolated, checkable steps, and a deterministic scheduler
works through them. The judgment goes where it is needed: planning,
individual tasks, conflict resolution, and the human at a block.
