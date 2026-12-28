# orch — autonomous agent project daemon

`orch` is a daemon that watches `~/orch` for project descriptions and drives
each project to completion with agents, each running in its own sandbox.
The daemon is a small, file-driven state machine: it launches ACP agents and
watches what they write back. It doesn't care which harness an agent uses,
since that is picked per sandbox. Agents work out the solution themselves and
only come to you when they need help. When a project is blocked, you get a
notification on a configured channel (WhatsApp, Signal or Slack). If the whole
system looks stuck, orch summons **the wolf**, the one agent that needs your
attention. Each sandbox gets only the capabilities its work requires, and
agents ask when they need more.

## Features

- **Start from a description**: write `project.md` (or a blank
  `project.yaml`) into `~/orch/<project-name>/`; the agents pick it up and let
  you know if they need anything.
- **An agent for every step**: the project agent keeps track of your goals in
  `project.yaml`, the planning agent writes `tasks/*.yaml`, task and commit
  agents do and land the work, review agents watch PRs, and the archive agent
  cleans up a finished project and keeps what you learned along the way.
- **Projects are isolated**: run any number at once. Every agent runs in a
  sandbox, so the only limit is model access.
- **A file-driven state machine**: `ready → working → idle → merged`, with
  `blocked` handled by the wolf, a cleanup/archive side-flow, and recurring
  `cron:` cycles (the sleepy-head agent catches up missed schedules).
- **Sandboxed agents**: every agent is an ACP agent harness in its own Docker
  `sbx` sandbox, run through `acp-wrapper`. Commits are signed through a
  private ssh-agent (`op-read` loads its key from 1Password), and agents
  never push: the daemon pushes project branches from the host.
- **Parallel task worktrees**: independent tasks run at the same time, in
  per-task git worktrees of a multi-repo `wsp` workspace, even when they touch
  the same repos. The daemon's per-project commit queue serializes the commit
  agents that integrate them into the project branch.
- **TUI and web GUI**: `orch tui` shows a work-stream gallery, a task table
  and live ACP session tabs you can type into; `orch gui-login` opens the
  local web GUI.
- **Post-office inbox**: agents send you notifications and questions through
  the `post-office` service. You answer in the TUI or over **WhatsApp, Signal
  or Slack** (the `orch` channel commands). The **Step-Up** agent handles
  requests for more sandbox access, with your approval.
- **Workingman agent**: an always-on assistant, reachable from the TUI or
  your phone, that answers questions about how your projects are going and
  changes orch state when you ask.
- **MCP gateway**: each sandbox reaches MCP servers (github, gmail, …)
  through its own sub-gateway of
  [codemode](https://github.com/slimslenderslacks/standalone-codemode). MCP
  workloads run _outside_ the sandboxes, so credentials stay out and agents
  can't configure MCP servers for themselves.
- **Concierge**: orch never runs an agent on the host, so the concierge
  (`orch concierge` / `:concierge`) builds interactive sandboxes with access
  to project resources and opens them in new terminal tabs.
- **Runs as a launchd service** (`brew services start workingman`); attach
  with `orch tui` or `orch gui-login`.

## Quick start

### Prerequisites

Install the command-line dependencies with Homebrew: `wsp` (multi-repo
workspaces), [codemode](https://github.com/slimslenderslacks/standalone-codemode)
(the MCP gateway, run in the background with `brew services`), Docker Sandboxes `sbx`, the GitHub CLI `gh`, and `curl` and
`jq` for the setup scripts:

```sh
brew install gh curl jq                        # you probably already have these installed
brew install 1password-cli                     # if you don't have op yet

brew tap docker/tap
brew tap slimslenderslacks/tap
brew tap jganoff/tap
brew install \
  docker/tap/sbx \
  slimslenderslacks/tap/codemode \
  slimslenderslacks/tap/workingman \
  jganoff/tap/wsp 

# this requires that you're signed to the op cli
eval "$(op signin)"                            # or just "op signin" if you're using 1password desktop cli integration
codemode-setup --vault workingman              # setup local MCP gateway for sandboxes - secrets stored in 1p vault called workingman
brew services start codemode                   # start the MCP gateway (codemode-setup does not start it)

# setup sandbox runtime
sbx login                       # will require a free docker login
# needs the op vault address of the commit signing key (this is a signing key only!! not for auth)
orch setup --ssh-key-ref 'op://workingman/SSH github/private key?ssh-format=openssh'
brew services start workingman  # start the daemon watching ~/orch
```

You also need:

- **Docker Sandboxes (`sbx`)**: its daemon running (`sbx daemon start -d`;
  the workingman service restarts it bound to its signing ssh-agent). Agents run in
  sandboxes created from the prebuilt images published to your docker registry.
  Default sandbox images are pulled from Docker Hub on first use, so there is nothing to install on
  the host for the agent itself 
  ([details](docs/explanation/mcp-gateway.md#loading-the-image)).
  Then give the sandboxes model access with a Claude Code personal
  account. Store your Anthropic credential with sbx so that it is injected
  into every sandbox and never written inside one. Keep it global: sbx
  deletes a sandbox-scoped secret with its sandbox:

  ```sh
  sbx secret set -g anthropic    # prompts for your key
  ```

  Without a stored key, Claude Code in a sandbox can instead sign in with
  `/login` (OAuth to your Claude subscription), but that is interactive and
  tied to that sandbox, so it suits the concierge better than unattended
  agents. See Docker's
  [Claude Code sandbox docs](https://docs.docker.com/ai/sandboxes/agents/claude-code/).
- A terminal orch can open tabs in: [Ghostty](https://ghostty.org), WezTerm,
  kitty or [Rex](https://www.superlogical.com/rex/docs/what-is-rex). Otherwise
  set `terminal:` in `~/.config/workingman/settings.yaml`
  ([details](docs/explanation/terminal-control.md)).
- Optional: a custom CA on a TLS-inspecting VPN
  ([docs/how-to/custom-ca.md](docs/how-to/custom-ca.md)), and messaging
  channels ([docs/how-to/channels.md](docs/how-to/channels.md)).

### Upgrading

`brew upgrade workingman` updates everything; run
`brew services restart workingman` afterwards to restart the daemon and
post-office on the new version.

### Basic usage

The daemon is already running (`brew services start workingman`, above),
watching `~/orch`:

```sh
# authorize the github MCP
codemode-gateway authorize github
codemode-gateway status

orch tui                                    # attach a TUI
orch gui-login                              # open the web GUI, logged in, in your default browser

mkdir -p ~/orch/my-feature
# EITHER
$EDITOR ~/orch/my-feature/project.md        # describe your project
# OR
touch ~/orch/my-feature/project.yaml
```

The project agent will try to help you fill in a blank `project.yaml`, the planning agent
writes `tasks/*.yaml`, and task and commit agents work through them until the
project is `done`. Press `a` in the TUI to watch the sessions and `I` for the
Inbox. Quitting the TUI or closing the GUI leaves the daemon running.
`brew services stop workingman` stops it (with post-office and the private
ssh-agent), and `brew services restart workingman` restarts it; ACP sessions
keep running for the next daemon to reconnect to. `brew services info
workingman` says whether it is running.

The service's output, and what post-office and the daemon print, goes to
`$(brew --prefix)/var/log/workingman/workingman.log`; the daemon's own log is
`~/orch/daemon.log`. `orch tui` attaches to the one running daemon with no
flags; see [docs/how-to/run-as-service.md](docs/how-to/run-as-service.md)
for the service and running `orch daemon` by hand.

The full walkthrough is in
[docs/tutorials/first-project.md](docs/tutorials/first-project.md).

### Building from source

For contributors working on workingman itself: building needs Go and
[Task](https://taskfile.dev). `task build` builds the four binaries into
`bin/` (run `bin/orch`, not `./orch`). To try a change against the real
service, `task daemon-restart` (a developer task) rebuilds them, copies them
into the installed workingman's `libexec` and runs
`brew services restart workingman`;
`task daemon-restart:brew` goes back to the Homebrew build (so does
`brew upgrade` or `brew reinstall workingman`). Alternatively, stop the brew
service and run `scripts/service.sh` (the other host scripts also run from
`scripts/` under their `.sh` names), which rebuilds the binaries and runs the service in the foreground
of a terminal. See [agents.md](docs/reference/agents.md) and
`task --list` for the rest; releases are covered in
[docs/how-to/release.md](docs/how-to/release.md).

## Documentation

New to orch? Start with [the core concepts](docs/explanation/concepts.md):
projects, tasks, worktrees and sandboxes, and why they help plan coding work.

All docs are indexed in [docs/README.md](docs/README.md), organised with
[Diataxis](https://diataxis.fr):

- [Tutorials](docs/README.md#tutorials): learning by doing, starting with
  [your first project](docs/tutorials/first-project.md), then the concierge
  demo and a messaging smoke test.
- [How-to guides](docs/README.md#how-to-guides): setup, running as a
  service, the MCP gateway (with codemode's own setup in
  [its repo](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/workingman.md)),
  ssh signing, the sandbox image, custom CAs,
  [custom prompts](docs/how-to/custom-prompts.md), messaging, and the
  [channels](docs/how-to/channels.md) (Signal, WhatsApp, Slack).
- [Reference](docs/README.md#reference): `project.yaml`, the
  [per-agent reference](docs/reference/agents.md), setup scripts, channels
  config, observability, the state snapshot, wolf notifications, the
  [package index](docs/reference/packages.md).
- [Explanation](docs/README.md#explanation): the core concepts, the state
  machine, parallel worktrees, the MCP gateway, channels and messaging
  design, terminal control, the ssh-agent and custom CA designs.

Design history is kept in [proposals](docs/README.md#proposals) and
[research](docs/README.md#research). The guide for agents working on this
repo is [agents.md](docs/reference/agents.md).
