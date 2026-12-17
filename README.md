# orch — autonomous agent project daemon

`orch` watches a directory for a new `project.yaml` file and then works on achieving the goals
of that project by spawning sandboxed
agents. Agent harnesses are selected sandbox by sandbox - orch doesn't care what harness you're using. 
The orch daemon itself is a simple state machine that starts and watches sandboxed agents. 
If a project gets blocked, you get a notification
on one of your configured channels, e.g. Whatsapp, Signal, Slack, etc). The goal is to let the agents
work out the solution and reach out to you only if they need help. To that end, capabilities granted to a sandbox are kept minimal. 
An agent named "the wolf" is summoned anytime the overall system appears to be stuck. It is the agent that should have your attention. 

## Features

- **Agents for every task**: a project agent keeps track of your overall goals in a  
  `project.yaml`, a planning agent writes `tasks/*.yaml` as the work progresses, task and commit
  agents do and land actual work, and review agents watches PRs. The wolf agent
  helps unblock your project, and the archive agent cleans up and archives
  it, making sure you keep track of anything you've learned along the way.
- Get started by writing your project.md description into your `~/orch/<project-name>` directory. Agents will pick it up and let you know if they need anything.
- A **Project** is a unit of isolation. You can run any number of projects concurrently. Because every agent runs in a sandbox, the only limit is model access.
- **A file-driven state machine**: `ready → working → done`, with `blocked`
  handled by the wolf, plus cleanup/archive and recurring `cron:` cycles
  (with missed-schedule catch-up by the sleepy-head agent).
- **Sandboxed agents**: every agent is an ACP agent harness running in its own
  Docker sbx sandbox, with commits signed through a private ssh-agent. Agents
  never push: the daemon pushes project branches from the host.
- **Parallel task worktrees**: independent tasks run at the same time in
  per-task git worktrees of a multi-repo `wsp` workspace, and the commit
  agent serializes integration. Within a project, any number of tasks can work on the same set of repos. The daemon has it's own merge queue when re-integrating parallel commits into the base feature branch.
- **TUI and web GUI**: work-stream gallery, task table, live ACP session tabs
  you can type to, and a local web GUI (`orch gui`).
- **Post-office Inbox**: agents send you notifications and ask questions; you
  answer in the TUI, or on **WhatsApp, Signal or Slack** channels. The Step-Up
  agent handles requests for more sandbox access, with your approval.
- **Workingman agent**: an always-on assistant that answers questions about
  the orch state, and changes it when asked, from the TUI or your phone. The wolf is summoned when something goes wrong.  The **Workingman** agent can answer your questions about how your project is progressing.
- **MCP gateway**: each sandbox reaches MCP servers (github, gmail, …) through
  its own sub-gateway of standalone-codemode, which keeps the credentials out
  of the sandbox, and keeps us from even allowing an agent within a sandbox to configure itself to use MCPs.  MCP workloads are manasged _outside_ agent sandboxes.
- **Concierge**: a helper agent that builds interactive sandboxes in
  new terminal tabs (`orch concierge` / `:concierge`). Since we never run an agent on the _host_ machine, the concierge can help you get access to a sandboxed agent with access to project resources.
- Runs as a **launchd service** (`brew services start workingman`); attach
  with `orch tui` or `orch gui`.

## Quick start

### Prerequisites

Install the command-line dependencies with Homebrew: `wsp` (multi-repo
workspaces), standalone-codemode (the MCP gateway, run in the background with
`brew services`), Docker Sandboxes `sbx`, the GitHub CLI `gh`, and `curl` and
`jq` for the setup scripts:

```sh
brew install gh curl jq                        # you probably already have these installed
brew install 1password-cli                     # if you don't have op yet

brew tap docker/tap
brew tap slimslenderslacks/tap
brew tap jganoff/tap
brew install docker/tap/sbx slimslenderslacks/tap/standalone-codemode jganoff/tap/wsp 

# this requires that you're signed to the op cli
eval "$(op signin)"                            # or just "op signin" if you're using 1password desktop cli integration
standalone-codemode-setup --vault workingman   # setup local MCP gateway for sandboxes
standalone-codemode-gateway authorize github   # most MCPs will use a host-based ocm but github needs explicit authorization
standalone-codemode-gateway status             # this is the available catalog (sandbox can select from this catalog at runtime)

# setup sandbox runtime
sbx login                       # will require a free docker login
brew install slimslenderslacks/tap/workingman
# ~/.workingman/extra-ca.pem (from the keychain, if your VPN inspects TLS) + api and post-office tokens;
# copies the post-office token into the workingman vault, and records where 1Password keeps the
# signing keys in ~/.workingman/daemon.yaml (--ssh-atko-key-ref none if you have no atko* key)
orch setup --ssh-key-ref 'op://workingman/SSH github/private key?ssh-format=openssh' \
           --ssh-atko-key-ref 'op://workingman/SSH github okta/private key?ssh-format=openssh'
brew services start workingman  # the orch daemon, watching ~/orch, and post-office (agent messaging, 127.0.0.1:7077)
```

`standalone-codemode-setup`, run with `op` signed in as you, creates a
1Password service account with access to the `workingman` vault, stores
its token in your login keychain (service `workingman:service_account`,
account your user), and starts the gateway with `brew services`; see
[docs/how-to/mcp-gateway.md](docs/how-to/mcp-gateway.md). `orch setup` then
uses that service account to copy the post-office token into the vault as
`mcp/post-office/post_office_token`, where the gateway reads it; re-run it
any time to bring the two back in sync. The `--ssh-key-ref` and
`--ssh-atko-key-ref` references are recorded in `~/.workingman/daemon.yaml`
and kept on later runs without the flags; on a personal laptop the key is
usually in `workingman-personal`
([docs/how-to/setup.md § daemon.yaml](docs/how-to/setup.md#daemonyaml)).

`brew services start workingman` runs `workingman-service` under launchd, at
login and again whenever it exits. It loads the signing keys from 1Password
into a private ssh-agent (commits are signed with it inside the sandboxes,
and the daemon pushes with it from the host; the key never enters a sandbox
or touches disk), restarts the `sbx` daemon bound to that agent, starts
post-office and runs `orch daemon`. See
[docs/how-to/run-as-service.md](docs/how-to/run-as-service.md) and, for the
keys, [docs/how-to/ssh-signing.md](docs/how-to/ssh-signing.md).

The `workingman` formula installs the `orch`, `acp-wrapper`, `op-read` and `post-office`
binaries and the scripts as `workingman-service` (the brew service),
`workingman-check-signing`, `workingman-check-ca`, `workingman-sbx-create`
and `workingman-sbx-rm`
([docs/reference/setup-scripts.md](docs/reference/setup-scripts.md#installed-command-names)).
Example project and task files are in `$(brew --prefix)/share/workingman/examples`.
`brew info workingman` repeats these steps.

You also need:

- **Docker Sandboxes (`sbx`)**: its daemon running (`sbx daemon start -d`;
  the workingman service restarts it bound to its signing ssh-agent). Agents run in
  sandboxes created from the prebuilt images published to your docker registry.
  Default sandbox images are pulled from Docker Hub on first use, so there is nothing to install on
  the host for the agent itself 
  ([details](docs/explanation/mcp-gateway.md#loading-the-image)).
  Then give the sandboxes model access. Workingman works with different
  inference gateways: pick one of the two setups below. acp-wrapper decides at
  launch: if `sbx secret ls --json` lists a custom secret targeting
  `llm.es.atko.services`, agents go through that gateway; otherwise they go to
  `api.anthropic.com` directly with whatever Anthropic credential sbx holds.

  1. **Claude Code personal account (the default).** Create no gateway
     secret. Store your Anthropic credential with sbx so that it is injected
     into every sandbox and never written inside one. Keep it global, for the
     same reason as below:

     ```sh
     sbx secret set -g anthropic    # prompts for your key
     ```

     Without a stored key, Claude Code in a sandbox can instead sign in with
     `/login` (OAuth to your Claude subscription), but that is interactive and
     tied to that sandbox, so it suits the concierge better than unattended
     agents. See Docker's
     [Claude Code sandbox docs](https://docs.docker.com/ai/sandboxes/agents/claude-code/).
  2. **Inference gateway (`llm.es.atko.services`).** Put the initial **ocm**
     secret in place. This is the global custom secret for the LLM gateway,
     and agents won't reach the model through ocm until it exists:

     ```sh
     sbx policy allow network llm.es.atko.services
     sbx secret set-custom \
       --host llm.es.atko.services \
       --env ANTHROPIC_AUTH_TOKEN \
       --command '/usr/local/bin/ocm auth litellm --site llm.es.atko.services --key-type all' \
       --refresh 10m
     sbx secret ls --json | jq '.custom_secrets[] | select(.targets | index("llm.es.atko.services")) | .scope'   # → "global"
     ```

     Keep it global: sbx deletes a sandbox-scoped secret with its sandbox. See
     [docs/how-to/llm-gateway.md](docs/how-to/llm-gateway.md).
- A terminal orch can open tabs in: [Ghostty](https://ghostty.org), WezTerm,
  kitty or [Rex](https://www.superlogical.com/rex/docs/what-is-rex). Otherwise
  set `terminal:` in `~/.config/workingman/settings.yaml`
  ([details](docs/explanation/terminal-tabs.md)).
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
orch tui                                    # attach a TUI (any terminal, any number of times)
orch gui                                    # open the web GUI in your browser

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
flags; see [docs/how-to/background-daemon.md](docs/how-to/background-daemon.md)
for `--api`, the file-based TUI and running `orch daemon` by hand.

The full walkthrough is in
[docs/tutorials/first-project.md](docs/tutorials/first-project.md).

### Building from source

For contributors working on workingman itself: building needs Go and
[Task](https://taskfile.dev). `task build` builds the four binaries into the
checkout. To try a change against the real service, `task daemon-restart`
(a developer task) rebuilds them, copies them into the installed workingman's
`libexec` and runs `brew services restart workingman`;
`task daemon-restart:brew` goes back to the Homebrew build (so does
`brew upgrade` or `brew reinstall workingman`). Alternatively, stop the brew
service and run `./service.sh` (the other scripts also run under their `.sh`
names), which rebuilds the binaries and runs the service in the foreground
of a terminal. See [agents.md](agents.md) and
`task --list` for the rest; releases are covered in
[docs/how-to/release.md](docs/how-to/release.md).

## Documentation

All docs are indexed in [docs/README.md](docs/README.md), organised with
[Diataxis](https://diataxis.fr):

- [Tutorials](docs/README.md#tutorials): learning by doing, starting with
  [your first project](docs/tutorials/first-project.md).
- [How-to guides](docs/README.md#how-to-guides): setup, running the daemon in
  the background, the MCP and LLM gateways, signing, channels, messaging,
  recurring projects, cleanup.
- [Reference](docs/README.md#reference): `project.yaml`, TUI keys, setup
  scripts, channels config, the state snapshot, the
  [package index](docs/reference/packages.md).
- [Explanation](docs/README.md#explanation): the state machine, parallel
  worktrees, the MCP gateway, channels and messaging design.

The guide for agents working on this repo is [agents.md](agents.md).
