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
  Docker sbx sandbox, with signed commits and ssh pushed through a private
  ssh-agent.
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
- Runs as a **launchd service** that pauses on battery.

## Quick start

### Prerequisites

Install the command-line dependencies with Homebrew: `wsp` (multi-repo
workspaces), standalone-codemode (the MCP gateway, run in the background with
`brew services`), Docker Sandboxes `sbx`, the GitHub CLI `gh`, and `curl` and
`jq` for the setup scripts:

```sh
brew tap docker/tap
brew tap slimslenderslacks/tap
brew tap jganoff/tap
brew install docker/tap/sbx slimslenderslacks/tap/standalone-codemode gh curl jq jganoff/tap/wsp
brew install --cask 1password-cli              # if you don't have op yet
standalone-codemode-setup --vault workingman   # MCP gateway on port 3333
```

`standalone-codemode-setup`, run with `op` signed in as you, creates a
1Password service account with access to the `workingman` vault, stores
its token in your login keychain (service `workingman:service_account`,
account your user), and starts the gateway with `brew services`; see
[docs/how-to/mcp-gateway.md](docs/how-to/mcp-gateway.md).

You also need:

- **Go 1.22+** and [**Task**](https://taskfile.dev) (`task`) to build.
- **Commit signing**: agents sign their commits with an SSH key, so the host
  must provide an `ssh-agent` that already holds that key, in openssh format,
  with no prompts: 1Password's own agent asks a human to approve every
  signing operation, and unattended agents would hang. Workingman never reads
  a key from disk; it only needs a running agent's socket.

  The easiest way is `./start-okta.sh` or `./start-personal.sh`. Each starts a
  private ssh-agent, loads the signing key into it from 1Password (via
  `op-read` and the service account that `standalone-codemode-setup` set up),
  exports `SSH_AUTH_SOCK`, and runs `start.sh`. They differ only in which
  vault holds the key (`workingman` or `workingman-personal`); see the
  comments in each script for the keychain and token details.

  To do it by hand, start an agent, load the key, and run `start.sh` with the
  socket exported:

  ```sh
  eval "$(ssh-agent -s)"                # sets SSH_AUTH_SOCK
  ssh-add /path/to/signing-key          # openssh-format private key
  ssh-add -l                            # confirm the key is loaded
  ./start.sh
  ```

  `start.sh` takes the agent from `SSH_AUTH_SOCK` and refuses to start if it
  is unset or holds no key. It then restarts the `sbx` daemon so that it is
  bound to that agent; sbx exposes the agent inside each sandbox at
  `/run/ssh-agent.sock`, and the sandboxes that commit (the commit agent
  and the like) use it to sign. The private key never enters a sandbox. An
  agent started by the `start-*.sh` scripts is stopped when `start.sh` exits;
  one you started yourself is left running.
  See [docs/how-to/ssh-signing.md](docs/how-to/ssh-signing.md).
- **Docker Sandboxes (`sbx`)**: its daemon running (`sbx daemon start -d`;
  `start.sh` restarts it bound to your signing ssh-agent, see Commit signing above). Agents run in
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

mkdir -p ~/orch/my-feature
# EITHER
$EDITOR ~/orch/my-feature/project.md        # describe your project
# OR
touch ~/orch/my-feature/project.yaml
```

The project agent will try to help you fill in a blank `project.yaml`, the planning agent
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
