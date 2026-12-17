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
- Runs in the background (`orch daemon`, attach with `orch tui`) or as a
  **launchd service** that pauses on battery.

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
orch setup                      # ~/.workingman/extra-ca.pem (from the keychain, if your VPN inspects TLS) + api and post-office tokens; copies the post-office token into the workingman vault
brew services start workingman  # post-office, the agent messaging server, on 127.0.0.1:7077
```

`standalone-codemode-setup`, run with `op` signed in as you, creates a
1Password service account with access to the `workingman` vault, stores
its token in your login keychain (service `workingman:service_account`,
account your user), and starts the gateway with `brew services`; see
[docs/how-to/mcp-gateway.md](docs/how-to/mcp-gateway.md). `orch setup` then
uses that service account to copy the post-office token into the vault as
`mcp/post-office/post_office_token`, where the gateway reads it; re-run it
any time to bring the two back in sync.

The `workingman` formula installs the `orch`, `acp-wrapper`, `op-read` and `post-office`
binaries and the start scripts as `workingman-start`,
`workingman-start-okta`, `workingman-start-personal`,
`workingman-check-signing`, `workingman-check-ca`, `workingman-sbx-create`
and `workingman-sbx-rm`
([docs/reference/setup-scripts.md](docs/reference/setup-scripts.md#installed-command-names)).
Example project and task files are in `$(brew --prefix)/share/workingman/examples`.
`brew info workingman` repeats these steps.

You also need:

- **Commit signing**: agents sign their commits with an SSH key, so the host
  must provide an `ssh-agent` that already holds that key, in openssh format,
  with no prompts: 1Password's own agent asks a human to approve every
  signing operation, and unattended agents would hang. Workingman never reads
  a key from disk; it only needs a running agent's socket.

  The easiest way is `workingman-start-okta` or `workingman-start-personal`.
  Each starts a private ssh-agent, loads the signing keys into it from
  1Password (the default key and, optionally, the key for the atko\* orgs,
  via `op-read` and the service account that
  `standalone-codemode-setup` set up), exports `SSH_AUTH_SOCK`, and runs
  `workingman-start`. They differ only in which vault holds the key
  (`workingman` or `workingman-personal`); see
  [docs/how-to/ssh-signing.md](docs/how-to/ssh-signing.md) for the keychain
  and token details.

  To do it by hand, start an agent, load the key, and run `workingman-start`
  with the socket exported:

  ```sh
  eval "$(ssh-agent -s)"                # sets SSH_AUTH_SOCK
  ssh-add /path/to/signing-key          # openssh-format private key
  ssh-add -l                            # confirm the key is loaded
  export ORCH_SSH_DEFAULT_PUB=/path/to/signing-key.pub   # its public half
  workingman-start
  ```

  The daemon pushes and clones with that agent, pinned to
  `ORCH_SSH_DEFAULT_PUB` (without it, those fail with `no daemon ssh-agent`),
  except for repos in the atko\* orgs, which it pushes and clones with
  `/usr/local/bin/ocm handler ssh`. See
  [docs/explanation/ssh-agent.md](docs/explanation/ssh-agent.md#which-credential-a-host-push--clone-uses).

  `workingman-start` takes the agent from `SSH_AUTH_SOCK` and refuses to
  start if it is unset or holds no key. It then restarts the `sbx` daemon so that it is
  bound to that agent; sbx exposes the agent inside each sandbox at
  `/run/ssh-agent.sock`, and the sandboxes that commit (the commit agent
  and the like) use it to sign. The private key never enters a sandbox. An
  agent started by `workingman-start-okta`/`-personal` is stopped when
  the daemon stops (`workingman-start --stop`);
  one you started yourself is left running.
  See [docs/how-to/ssh-signing.md](docs/how-to/ssh-signing.md).
- **Docker Sandboxes (`sbx`)**: its daemon running (`sbx daemon start -d`;
  `workingman-start` restarts it bound to your signing ssh-agent, see Commit signing above). Agents run in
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
`brew services restart workingman` afterwards to restart post-office.

### Basic usage

```sh
workingman-start-personal                   # daemon in the background, watching ~/orch
                                            # (or workingman-start-okta, or workingman-start with your own SSH_AUTH_SOCK)
orch tui                                    # attach a TUI (any terminal, any number of times)

mkdir -p ~/orch/my-feature
# EITHER
$EDITOR ~/orch/my-feature/project.md        # describe your project
# OR
touch ~/orch/my-feature/project.yaml
```

The project agent will try to help you fill in a blank `project.yaml`, the planning agent
writes `tasks/*.yaml`, and task and commit agents work through them until the
project is `done`. Press `a` in the TUI to watch the sessions and `I` for the
Inbox. Quitting the TUI leaves the daemon running; `workingman-start --stop`
stops it (and the private ssh-agent). ACP sessions keep running for the next
orch to reconnect to.

`workingman-start` returns once the daemon is up. It runs `orch daemon` under
a small detached supervisor that owns the private ssh-agent for the daemon's
lifetime, serving the API and web GUI on loopback (`orch gui`). Startup output
goes to `~/orch/start.log`, the daemon's log to `~/orch/daemon.log`, and a
second `workingman-start` is refused while one is running.

The full walkthrough is in
[docs/tutorials/first-project.md](docs/tutorials/first-project.md).

### Running the daemon in the background

`orch daemon` is the daemon; the TUI and the web GUI are separate clients
that attach to it over its API (there is no mode that runs the daemon and a
TUI in one process). It serves the API on the unix socket
`~/.workingman/api.sock`. It ignores SIGHUP and never reads stdin, so it can
be left in the background:

```sh
orch daemon --root ~/orch --acp-image <image> --audit-log ~/.workingman/logs/audit.log &
nohup orch daemon --root ~/orch --acp-image <image> \
  --audit-log ~/.workingman/logs/audit.log > /dev/null 2>&1 &
```

It prints its pid, the socket and its log file on startup. Log output goes to
`daemon.log` beside `--audit-log`. That flag defaults to the relative path
`logs/audit.log`, so give an absolute path. Stop the daemon with `kill <pid>`
(SIGTERM or SIGINT both shut it down cleanly). A second daemon on the same
socket is refused. Started by hand, `orch daemon` does not go through
`workingman-start`. Give it an `SSH_AUTH_SOCK` that holds
the signing key and `ORCH_SSH_DEFAULT_PUB` naming its public half, and pass the flags you need yourself. `workingman-start` does
all of that for you and is the usual way to get a background daemon.

Attach a TUI to it from any terminal:

```sh
orch tui                               # attach to the running daemon if exactly one is found
orch tui --api ~/.workingman/api.sock  # choose a daemon (a socket, or a loopback host:port)
orch tui --no-api --root ~/orch        # the file-based TUI, without a daemon
```

With no daemon running, `orch tui` falls back to the file-based TUI. With
several, it lists them and asks for `--api`. An attached TUI shows the same
projects, tasks, live state and ACP tabs as the web GUI, and its writes go
through the API. It reads the bearer token from `~/.workingman/api/token`,
which the daemon creates (or `orch api token` does). `--api-token`,
`--api-token-file` and `$WORKINGMAN_API_TOKEN` override it.

The launchd service (`orch service install`) is unchanged. See
[docs/how-to/background-daemon.md](docs/how-to/background-daemon.md) for
details and
[docs/how-to/run-as-service.md](docs/how-to/run-as-service.md) for the
service.

### Building from source

For contributors working on workingman itself: building needs Go and
[Task](https://taskfile.dev). `task build` builds the four binaries into the
checkout, and `./start.sh` (and the other scripts, under their `.sh` names)
rebuilds `orch`, `acp-wrapper` and `op-read` on every start when run from the
checkout. `task post-office:install` installs post-office as a launchd agent
in place of `brew services`. Don't run both. See [agents.md](agents.md) and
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
