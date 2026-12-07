# orch — autonomous claude-code project daemon

`orch` watches one or more directories for `project.yaml` files and runs
claude-code agents through a state machine until each project is done. If a
project gets blocked, you get an Inbox notification (and a message on any
configured channel) and a wolf-agent session to drop into.

## Features

- **Agents for every stage**: the project agent fills in a seed
  `project.yaml`, the planning agent writes `tasks/*.yaml`, task and commit
  agents do and land the work, the review agent watches PRs, the wolf agent
  helps you unblock a project, and the archive agent cleans up and archives
  it.
- **A file-driven state machine**: `ready → working → done`, with `blocked`
  handled by the wolf, plus cleanup/archive and recurring `cron:` cycles
  (with missed-schedule catch-up by the sleepy-head agent).
- **Sandboxed agents**: every agent runs in its own Docker sbx sandbox over
  ACP, with signed commits and ssh push through a private ssh-agent.
- **Parallel task worktrees**: independent tasks run at the same time in
  per-task git worktrees of a multi-repo `wsp` workspace, and the commit
  agent serializes integration.
- **TUI and web GUI**: work-stream gallery, task table, live ACP session tabs
  you can type to, and a local web GUI (`orch gui`).
- **Post-office Inbox**: agents send you notifications and ask questions; you
  answer in the TUI, or on **WhatsApp, Signal or Slack** channels. The Step-Up
  agent handles requests for more sandbox access, with your approval.
- **Workingman agent**: an always-on assistant that answers questions about
  the orch state, and changes it when asked, from the TUI or your phone.
- **MCP gateway**: each sandbox reaches MCP servers (github, gmail, …) through
  its own sub-gateway of standalone-codemode, which keeps the credentials out
  of the sandbox.
- **Concierge**: a helper agent that builds interactive sandboxes for you in
  new terminal tabs (`orch concierge` / `:concierge`).
- Runs as a **launchd service** that pauses on battery.

## Quick start

### Prerequisites

- **Go 1.22+** and [**Task**](https://taskfile.dev) (`task`) to build.
- **`claude`**, the claude-code CLI, which is the agent worker, and an
  [acp-kit](https://github.com/slimslenderslacks/acp-kit) checkout as a
  sibling `../acp-kit` or at `~/dev/repos/slimslenderslacks/acp-kit` (or set
  `ACP_KIT`).
- **`wsp`** for multi-repo workspace management. orch provisions each
  project's workspace with it at `~/dev/workspaces/<branch>/`. Repos must be
  in wsp's registry before the planning step finishes:

  ```sh
  wsp registry add git@github.com:<org>/<repo>.git
  ```

  orch also adds missing `org`/`name` repos itself. If you don't have wsp set
  up yet, run with `--workspace-manager=stub` instead
  ([tutorial](docs/tutorials/first-project.md#no-wsp-yet-use-stub-mode)).
- **[standalone-codemode](https://github.com/slimslenderslacks/standalone-codemode)**,
  the MCP gateway, running in the background on port 3333 (the default
  `--mcp-gateway-url` that `start.sh` uses), for example as a launchd agent
  like the ones in [`launchd/`](launchd/):

  ```sh
  ./bin/gateway --port 3333 --catalog catalog.yaml
  curl -fsS http://localhost:3333/healthz
  ```

  See [docs/how-to/mcp-gateway.md](docs/how-to/mcp-gateway.md).
- **Docker Sandboxes (`sbx`)**: the sbx CLI installed and its daemon running
  (`sbx daemon start -d`; `start.sh` restarts it bound to the private
  ssh-agent). Load acp-kit's image `slimslenderslacks/claude-code-acp:0.90.0`
  with `sbx template load`
  ([how](docs/explanation/mcp-gateway.md#loading-the-image)). Then put the
  initial **ocm** secret in place. This is the global custom secret for the
  LLM gateway `llm.es.atko.services`, and agents won't reach the model through
  ocm until it exists:

  ```sh
  sbx secret set ...    # TODO(operator): exact command for the global ocm secret targeting llm.es.atko.services
  sbx secret ls --json | jq '.custom_secrets[] | select(.targets | index("llm.es.atko.services")) | .scope'   # → "global"
  ```

  Keep it global: sbx deletes a sandbox-scoped secret with its sandbox. See
  [docs/how-to/llm-gateway.md](docs/how-to/llm-gateway.md).
- **Commit signing**: `ssh-agent`, plus a **1Password service account** that
  can read the SSH signing key (`op-read` loads it into a private agent). Seed
  the token once:

  ```sh
  security add-generic-password -U -a jim.clark -s workingman:service_account -w
  ```

  See [docs/how-to/ssh-signing.md](docs/how-to/ssh-signing.md).
- **`gh`**, used to create a project's `new_repos` before wsp clones them, and
  **`curl`** and **`jq`**, used by the setup scripts. PR checks go through the
  MCP gateway, so orch needs no local GitHub auth for those.
- A terminal orch can open tabs in: [Ghostty](https://ghostty.org), WezTerm,
  kitty or [Rex](https://www.superlogical.com/rex/docs/what-is-rex). Otherwise
  set `terminal:` in `~/.config/workingman/settings.yaml`
  ([details](docs/explanation/terminal-tabs.md)).
- Optional: a custom CA on a TLS-inspecting VPN
  ([docs/how-to/custom-ca.md](docs/how-to/custom-ca.md)), and messaging
  channels ([docs/how-to/channels.md](docs/how-to/channels.md)).

### Installation

```sh
task build                  # orch, acp-wrapper, op-read and post-office
post-office setup           # once: writes ~/.workingman/post-office/token
task post-office:install    # macOS: ~/.local/bin + launchd agent com.workingman.post-office
```

Store the post-office token (`post-office setup --print`) as the
standalone-codemode secret `mcp/post-office/post_office_token`
([details](docs/how-to/messaging.md#set-up-post-office)). `start.sh` rebuilds
`orch`, `acp-wrapper` and `op-read` on every start. To run the daemon as a
launchd service instead, use `orch service install --root ~/orch`
([docs/how-to/run-as-service.md](docs/how-to/run-as-service.md)).

### Basic usage

```sh
./start.sh                                  # daemon + TUI, watching ~/orch
tail -f ~/orch/audit.log                    # in another shell

mkdir -p ~/orch/my-feature                  # a new project
$EDITOR ~/orch/my-feature/project.yaml      # a description: (or an empty file)
```

The project agent fills in the rest of `project.yaml`, the planning agent
writes `tasks/*.yaml`, and task and commit agents work through them until the
project is `done`. Press `a` in the TUI to watch the sessions and `I` for the
Inbox. Press `Ctrl-C` to stop. ACP sessions keep running for the next orch to
reconnect to.

The full walkthrough is in
[docs/tutorials/first-project.md](docs/tutorials/first-project.md).

## Documentation

All docs are indexed in [docs/README.md](docs/README.md), organised with
[Diataxis](https://diataxis.fr):

- [Tutorials](docs/README.md#tutorials): learning by doing, starting with
  [your first project](docs/tutorials/first-project.md).
- [How-to guides](docs/README.md#how-to-guides): setup, the MCP and LLM
  gateways, signing, channels, messaging, recurring projects, cleanup.
- [Reference](docs/README.md#reference): `project.yaml`, TUI keys, setup
  scripts, channels config, the state snapshot, the
  [package index](docs/reference/packages.md).
- [Explanation](docs/README.md#explanation): the state machine, parallel
  worktrees, the MCP gateway, channels and messaging design.

The guide for agents working on this repo is [agents.md](agents.md).
