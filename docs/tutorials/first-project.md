# Tutorial: your first project, end to end

This walkthrough takes one project from an empty `project.yaml` to
`status: done`. You start the daemon, watch the project, planning, task and
commit agents run, and then stop it. It assumes you have finished the
[Quick start](../../README.md#quick-start) prerequisites and installation.

What the daemon does at each step is in
[explanation/state-machine.md](../explanation/state-machine.md). Every field of
`project.yaml` is listed in [reference/project-yaml.md](../reference/project-yaml.md).

## 1. Start the daemon

Start the service (after `orch setup` has recorded your signing keys, see
[how-to/setup.md § daemon.yaml](../how-to/setup.md#daemonyaml)), then check
that the daemon is up:

```sh
brew services start workingman
orch status --api
```

`orch status --api` prints the daemon's status. If it instead fails with
`is the daemon running with --api?`, look in
`$(brew --prefix)/var/log/workingman/workingman.log`. Then attach the TUI, which
you use for the rest of this tutorial:

```sh
orch tui
```

The daemon watches `~/orch`: any subdirectory with a `project.yaml` becomes a
project. What the service runs, and how to run the bare daemon or stub mode
instead, is in [how-to/run-as-service.md](../how-to/run-as-service.md).

## 2. Create an empty project file

```sh
mkdir -p ~/orch/my-feature
touch ~/orch/my-feature/project.yaml
```

The daemon logs `project_empty` and launches the **project agent**. It runs on
its own as an ACP session (press `a` in the TUI to watch it). It reads the
seed `description:`, fills in the rest of `project.yaml` and sets
`status: ready`. If the description isn't enough to go on, it blocks the
project and summons the wolf.

You can also write the file yourself. Start from the example the formula
installs (`$(brew --prefix)/share/workingman/examples/project.yaml`, also in
the repo as [`examples/project.yaml`](../../examples/project.yaml)), or the
short example in [reference/project-yaml.md](../reference/project-yaml.md#example):

```sh
cp "$(brew --prefix)/share/workingman/examples/project.yaml" ~/orch/my-feature/
```

## 3. Planning

As soon as the project file is saved with `status: ready`, the daemon
launches the **planning agent** in the same directory. It writes
`tasks/*.yaml` (one file per task, with `depends_on` edges), then sets
`project.yaml` to `status: working` and exits.

## 4. Tasks

`status: working` makes the daemon:

1. Build the task DAG from `tasks/*.yaml`.
2. Pick the first ready task (one with no uncommitted dependencies).
3. Provision a wsp workspace at `~/dev/workspaces/<branch>/` with the repos
   from `project.yaml`.
4. Launch a **task agent** in that workspace.
5. When the task agent exits with `status: success`, launch a **commit agent**
   in the same workspace.
6. When the commit agent exits with `status: committed`, pick the next ready
   task. This repeats until every task is committed. Then the daemon sets the
   project to `status: done`.

With `max_parallel_tasks`, independent tasks run at the same time in their own
git worktrees; see
[explanation/parallel-task-worktrees.md](../explanation/parallel-task-worktrees.md).

A task agent is retried up to 3 times on `status: failed`. After the third
failure the project goes to `status: blocked`. A "Project blocked" notification
goes to the Inbox and to every configured messaging channel, and a wolf agent
starts so you can work out what went wrong with it.

### Model and harness

The TUI's Tasks table shows the **model** and **harness** each task actually
ran under, not the ones it asked for:

- `model:` in the task file is the *requested* model. `default` lets claude
  pick, and an alias like `opus` or a full id also works. Once the agent starts,
  `acp-wrapper` records the concrete model claude-agent-acp reports for the
  session (the `_claude/model` it attaches to each `usage_update`) as
  `resolved_model:`, for example `claude-opus-5-5`.
- `harness:` (optional) names the agent harness the task's sandbox is built
  from. Empty means the daemon's default, `claude-acp`: claude over ACP in
  the `--acp-image` template (plus `--acp-kit`, if set). It is the only harness today, and any
  other name fails the launch. When the sandbox is created, the wrapper records
  the sbx template it used as `resolved_harness:` (the `-t` image, or `claude`
  for the stock template). The column leaves out the image's registry and org
  path.

A task that hasn't run yet shows its requested values (`default` /
`claude-acp`).

## 5. Answer the agents

While tasks run, agents with the `post-office` capability can send you
notifications and questions. Press `I` in the TUI to open the Inbox, or answer
on a configured channel. The
[messaging smoke test](messaging-smoke-test.md) tutorial goes through this
step by step.

## 6. Stop

Run `brew services stop workingman`. It stops the daemon cleanly and then
post-office and the private ssh-agent (for `scripts/service.sh` in a terminal,
press `Ctrl-C`). A [bare `orch daemon`](../how-to/run-as-service.md#run-the-bare-daemon) stops on `Ctrl-C` in its terminal (or
`kill <pid>`). Quitting `orch tui` does not stop the daemon. ACP sessions keep
running for the next daemon to reconnect to.
Sessions in terminal tabs (the `--wolf-host` wolf) are closed, which closes
their tabs.

## Next steps

- How a finished project is cleaned up and archived:
  [explanation/state-machine.md § 3](../explanation/state-machine.md#3-the-cleanup--archive-side-flow-orthogonal-to-status).
- Make it a recurring work stream with `cron:`:
  [reference/project-yaml.md § Schedule fields](../reference/project-yaml.md#schedule-fields).
- Find out where the logs are: [reference/observability.md](../reference/observability.md).
