# workingman — sandboxed agents that move projects forward

workingman (`orch`) moves a project toward its goal by launching a series of
agents and giving each one the capabilities it needs for its part of the job,
in a sandbox of its own. You describe the goal. Agents plan the work, do it,
review it and integrate it, and they ask you when they need help. A few simple
principles hold it together.

## Principles

### 1. A project collects context

Goals, repositories, documents, the plan and new requests are all files in the
project: `project.md` / `project.yaml`, `intake/`, `tasks/` and a git
workspace. Nothing else holds a project's state, so a restarted daemon picks
up where it left off.

![A project is a set of files: project.md, project.yaml, intake/, tasks/ and a workspace of repos](docs/explanation/readme-principles/1-project-context.svg)

### 2. The daemon watches the context and launches agents

The daemon watches every project's files and decides what should run next. Its
only way to move a project forward is to launch an agent, each one through
`acp-wrapper` into its own `sbx` sandbox.

![The daemon watches the project files and launches a sandboxed agent](docs/explanation/readme-principles/2-daemon-watches-launches.svg)

### 3. Only agents change the project

The daemon never writes goals, plans or code; it only does bookkeeping such as
marking a task `running` and pushing the branch from the host. Agents (and
you) write the files, and the daemon reacts to what they write.

![The daemon reads the project and launches agents; only agents write to it](docs/explanation/readme-principles/3-only-agents-write.svg)

### 4. Every agent gets its own sandbox, so every agent gets its own capabilities

At launch the daemon decides what each agent can do: its image, harness
(Claude Code or Codex), model, MCP servers (credentials stay on the host),
network policies and mounts. Siblings in the same project can differ. An agent
that needs more asks for it, through the Step-Up agent and your approval.
(Skills are installed by the same launch step, but no task field selects them
yet.)

![Three sandboxes with different harnesses, models, mounts, MCP servers and network rules](docs/explanation/readme-principles/4-capabilities-per-sandbox.svg)

### 5. A simple task model lets planning agents create work

A task is one YAML file: a description, `depends_on`, optional `touches`
hints, its capabilities and a `status`. Because the model is that small,
agents can write tasks for other agents. The planning agent turns goals and
intake into `tasks/*.yaml`, and the review agent turns PR comments into more.
The daemon runs each task once its dependencies are committed, in parallel
when they don't overlap, and a commit agent integrates each one.

![A planning agent writes task files; the daemon launches an agent per ready task](docs/explanation/readme-principles/5-planners-create-tasks.svg)

## How the pieces fit

- **Daemon**: watches project and task files and decides what's next. Its only
  way to move a project is to launch an agent with `acp-wrapper`, and at
  launch it decides what that agent can do (image, MCP servers, network
  policy, mounts).
- **Post-office**: a capability granted at launch, as an MCP server on the
  sandbox's gateway; it can't be added later. The sender's identity comes from
  the sandbox, never from a tool parameter. Delivery is asynchronous and
  durable, and a receiver reads its mail during a turn. It is the only way
  agents talk to each other, and how they send requests and notifications to
  you. Step-Up, the workingman agent, the concierge, interactive sandboxes and
  live task sessions (as session prompts) can receive mail.
- **Channels** (WhatsApp, Signal, Slack): for humans only, running in the
  daemon process. They are an extra delivery surface for your post-office
  mail, alongside the TUI inbox (the first answer wins, and mail addressed to
  agents never goes to channels to be answered). They also let you join a live
  conversation with the persistent agents, the wolf and the workingman agent,
  over the session's `agent.sock`, as the TUI does.

More: [concepts](docs/explanation/concepts.md) ·
[agent-to-agent](docs/explanation/agent-to-agent.md) ·
[channels](docs/explanation/channels.md) ·
[MCP gateway](docs/explanation/mcp-gateway.md)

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
