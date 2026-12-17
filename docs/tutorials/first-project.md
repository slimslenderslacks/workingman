# Tutorial: your first project, end to end

This walkthrough takes one project from an empty `project.yaml` to
`status: done`. You start the daemon, watch the project, planning, task and
commit agents run, and then stop it. It assumes you have finished the
[Quick start](../../README.md#quick-start) prerequisites and installation.

What the daemon does at each step is in
[explanation/state-machine.md](../explanation/state-machine.md). Every field of
`project.yaml` is listed in [reference/project-yaml.md](../reference/project-yaml.md).

## 1. Start the daemon

Pick a directory tree for your project files. `orch` watches this tree
recursively, and any subdirectory with a `project.yaml` becomes a project.

For day-to-day use, run the Homebrew formula's service, once `orch setup`
has recorded your signing-key references in `~/.workingman/daemon.yaml`
([how-to/setup.md § daemon.yaml](../how-to/setup.md#daemonyaml)):

```sh
brew services start workingman
```

It runs `workingman-service` under launchd (now and at every login), which
does the following and then runs `orch daemon`
([how-to/run-as-service.md](../how-to/run-as-service.md)):

1. Starts post-office.
2. Starts the private ssh-agent and loads the signing keys
   ([how-to/ssh-signing.md](../how-to/ssh-signing.md)).
3. Restarts sandboxd bound to that agent.
4. Waits for the MCP gateway.

ACP sandboxes are created from `ACP_IMAGE` (default
`slimslenderslacks/claude-code-acp:0.90.0`, acp-kit's prebuilt image), which
must be loaded into sbx first (`sbx template load`, see
[explanation/mcp-gateway.md](../explanation/mcp-gateway.md#loading-the-image)).
It watches `~/orch`.

The daemon has no TUI of its own. Attach one from any terminal, as many times
as you like, or open the web GUI:

```sh
orch tui
orch gui
```

Quitting the TUI leaves the daemon running.

To run the bare daemon instead (no private agent, no gateway defaults):

```sh
mkdir -p ~/orch
orch daemon --root ~/orch --audit-log ~/orch/audit.log
```

and attach with `orch tui` from another terminal. Repeat `--root` for multiple
trees ([how-to/background-daemon.md](../how-to/background-daemon.md) has the
details). Watch the audit log in another shell:

```sh
tail -f ~/orch/audit.log
```

orch provisions each project's workspace with `wsp` at
`~/dev/workspaces/<branch>/`. The project's repos must be in wsp's registry
before the planning step finishes. orch adds missing `org`/`name` repos
itself, or you can add them by hand:

```sh
wsp registry add git@github.com:<org>/<repo>.git
```

### No wsp yet? Use stub mode

To try the orchestration without wsp or repos to clone:

```sh
orch daemon --root ~/orch --workspace-manager=stub
```

Task and commit agents then run in `$TMPDIR/orch-workspaces/<branch>/`, empty
directories the daemon creates on demand. The project and planning agents are
unaffected, because they don't need a wsp workspace.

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
post-office and the private ssh-agent (for `./service.sh` in a terminal,
press `Ctrl-C`). A bare `orch daemon` stops on `Ctrl-C` in its terminal (or
`kill <pid>`). Quitting `orch tui` does not stop the daemon. ACP sessions keep
running for the next daemon to reconnect to.
Sessions in terminal tabs (the `--wolf-host` wolf) are closed, which closes
their tabs.

## Next steps

- Clean up and archive the finished project:
  [how-to/cleanup-and-archive.md](../how-to/cleanup-and-archive.md).
- Make it a recurring work stream:
  [how-to/recurring-projects.md](../how-to/recurring-projects.md).
- Find your way around the TUI: [reference/tui.md](../reference/tui.md).
- Find out where the logs are: [reference/observability.md](../reference/observability.md).
