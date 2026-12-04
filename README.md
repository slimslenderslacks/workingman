# orch — autonomous claude-code project daemon

`orch` watches one or more directories for `project.yaml` files and runs
claude-code agents (project, planning, task, commit, wolf, archive) through a
state machine until the project is done — or blocked, in which case you get a
macOS notification and a wolf-agent session to drop into.

> **Package map:** [docs/packages.md](docs/packages.md) is the generated index of
> every `internal/` package — its role (daemon / tui / shared / wrapper),
> synopsis, exported types and the import graph. Read it first to find your way
> around the code; [docs/package-docs.md](docs/package-docs.md) explains the
> `doc.go` convention that feeds it.

> **Concierge:** [docs/concierge.md](docs/concierge.md) is the design and a short
> demo walkthrough of the sandbox-concierge helper agent (`orch concierge` /
> TUI `:concierge`), which builds interactive sandboxes in new terminal tabs.

> **Proposals:** [docs/proposals/workingman-gui.md](docs/proposals/workingman-gui.md)
> is a draft design for a local web GUI next to the TUI, driven by a daemon
> API, with files remaining the source of truth. It is not implemented. Its
> grounding survey of how orch works today is
> [docs/proposals/research/workingman-gui-survey.md](docs/proposals/research/workingman-gui-survey.md).

```
status: ready    → planning agent (writes tasks/*.yaml, sets status: working)
status: working  → task agent → commit agent → next task → ... → status: done
status: blocked  → wolf agent + osascript notification
status: done     → terminal

cleanup: true    → archive agent (checked ahead of the status routing;
                   commits + pushes whatever needs it, then sets archive: true)
```

The daemon also reads each project's `cron:` field. A firing on an **idle**
project (`done`, or `ready`) starts a new cycle: the daemon sets `status: ready`
and `replan: true`, and the planning agent runs again — reading the previous
cycle's tasks for context, then deleting, reusing, or replacing them and leaving
what survives in `ready` for the task agents. A firing on a project with work in
flight (`working`) or one that needs attention (`blocked`) just re-evaluates it,
as before. Every schedule needs an explicit stop condition (`cron_until:` or
`cron_max_runs:`) — see [Example `project.yaml`](#example-projectyaml).
`cron_max_runs` counts cycles, not wake-ups: a firing that starts no cycle isn't
charged against it.

## Running in the background (macOS)

`orch service install --root <dir> [-- <daemon flags>]` writes a launchd
LaunchAgent (`~/Library/LaunchAgents/com.workingman.orch.plist`) that runs
`orch --headless --require-ac` at login and restarts it if it dies; logs go to
`~/.workingman/logs` (`--log-dir`). `orch service status` / `uninstall` check
and remove it.

`--require-ac` (on for the service, off for a plain `orch`; a no-op off macOS)
polls `pmset -g batt` every 30s. **On battery the daemon pauses rather than
exiting**: no new agents are dispatched (running sessions are left alone), and
each cron firing is recorded as a missed tick instead of firing, so sleepy-head
reports it like a tick lost to sleep. Back on AC, deferred projects are
re-dispatched. Pausing was chosen over exit-and-restart because it needs no
power-aware launchd keepalive and keeps state, sessions and channels alive. An
unreadable `pmset` result keeps the previous state.

### Missed schedules and sleepy-head

robfig/cron keeps no history, so a tick that passes while the daemon is down or
the laptop is asleep is simply gone. The daemon therefore records when each cron
project last fired (`cron_state.json` in the orch state directory, outside the watched roots) and
collapses the ticks that went by unobserved into one **missed-schedule** record
per project (tick count, last fire, most recent missed tick). It looks at
startup, and while running it notices a wall-clock jump (lid closed) and counts
the ticks that sleep swallowed. Nothing is fired for missed ticks automatically.

When the daemon starts and any project is behind, it opens one interactive
**sleepy-head** agent. Like the wolf, it is a persistent ACP session in its own
`sleepy-head` sandbox (a host terminal tab only without `--acp-kit`), so you can
talk to it from its TUI tab or from a messaging channel: the announcement
message can be replied to, and `/sleepy` binds a chat to it. It reports which
projects are behind and offers to catch them up. For each project you approve
it creates a `catchup-request` file beside the project file (the sandbox
mounts only the behind projects' orch dirs writable); on the host it runs

```
orch catchup <path/to/project.yaml>
```

which drops a `catchup-request` marker beside the project file. The running
daemon consumes the marker and fires that project's cron callback **once**,
however many ticks were missed, so the planner re-plans a single time. The
request is ignored if the project is no longer behind (so repeating it can't
double-fire), and on battery it is deferred. `cron_max_runs` is only charged if
the firing really started a cycle.

### The sandbox concierge

`:concierge` in the TUI (from any pane) or `orch concierge` summons the
sandbox-concierge: an ACP tab with a helper agent that interviews you about the
sandbox you want (harness, model, static MCPs, dynamic MCPs on/off, working
directories) and then opens it as a new terminal tab with an interactive
session, built like `:session`. There is at most one concierge; summoning it
again focuses its tab. It needs `--acp-kit` and is on by default with it
(`--concierge=off` disables; `--concierge-dir`, `--concierge-dir-root`
(repeatable) and `--concierge-max-per-hour` tune it). `orch concierge` drops a
`summon` marker in the concierge directory (`--concierge-dir`, default
`~/.workingman/concierge`) and fails if the daemon is not running. See
[docs/concierge.md](docs/concierge.md).

## Prerequisites

- Go 1.22+
- A terminal orch can open tabs in — [Ghostty](https://ghostty.org) (macOS via
  AppleScript, Linux via `ghostty +new-tab`), WezTerm, kitty or
  [Rex](https://www.superlogical.com/rex/docs/what-is-rex) (via `rex window`). Sessions that
  need a human at a TTY (the `--wolf-host` wolf, the TUI's `:session`; `:orch`/`:workspace` open plain tabs in the orch dir / wsp workspace)
  open in a new tab titled after the project; in Rex that is a new window of the
  Rex session orch runs in. orch detects the terminal it runs in (Rex before
  Ghostty, since Rex terminals can carry Ghostty's variables); otherwise set
  `terminal: ghostty` (or `wezterm`, `kitty`, `rex`) in `~/.config/workingman/settings.yaml`.
  See [docs/terminal-tabs.md](docs/terminal-tabs.md).
- `claude` (claude-code CLI) — the actual agent worker
- `wsp` — multi-repo workspace manager. Repos must be registered (`wsp registry add ...`) before the planning step finishes. If you don't have wsp set up, run with `--workspace-manager=stub` instead.
- macOS for `osascript` notifications (optional; wolf still launches without them)

## SSH agent: commit signing and push (private ssh-agent)

`./start.sh` starts a **private `ssh-agent`** for the daemon, loads the
signing key into it straight from 1Password (never written to disk), and
exports its `SSH_AUTH_SOCK` so sbx forwards it into every sandbox. The same
agent serves both commit signing and `git push` over ssh remotes (wsp repos use
`git@host:org/repo.git`), so the commit agent's push depends on it too. sandboxd
must be (re)started with that `SSH_AUTH_SOCK` in its environment — a sandboxd
restarted without it creates sandboxes whose agent is empty and pushes fail.
See [docs/ssh-agent.md](docs/ssh-agent.md). 1Password's
own agent is not used: it needs a human to approve each signing operation, so
unattended runs would hang.

- The key is read by `op-read` (`cmd/op-read`, built by start.sh and
  `task build`), which resolves the `op://` reference `ORCH_SSH_KEY_REF` with
  the **1Password Go SDK** authenticated as a **1Password service account** —
  no `op` CLI, no `op signin`, no biometric prompt — and pipes the
  openssh-format key straight into `ssh-add -`. The default reference is
  `op://workingman-okta/SSH github/private key?ssh-format=openssh`: the item
  **"SSH github"** in vault **"workingman"**.
- **The key must live in a vault the service account can read.** A service
  account can never see a *Personal* (Private) vault, so move or copy the SSH
  key item into a shared vault, grant the service account read access to that
  vault, and set `ORCH_SSH_KEY_REF` if you pick a vault or item name other than
  the default.
- The service account token comes from `OP_SERVICE_ACCOUNT_TOKEN` when set,
  otherwise from the macOS keychain item with service
  `workingman:service_account` and account `jim.clark` (the same item
  standalone-codemode's gateway uses). Seed it once — `security` prompts for
  the token, keeping it out of argv and shell history:

  ```sh
  security add-generic-password -U -a jim.clark -s workingman:service_account -w
  ```

  `OP_SA_KEYCHAIN_SERVICE`, `OP_SA_KEYCHAIN_ACCOUNT` and `OP_SA_KEYCHAIN` (a
  keychain name or path, e.g. `jim.clark.keychain-db`, instead of the default
  search list) override where it is looked up. With no token start.sh fails at
  startup with a message saying how to provide one.
- The agent's lifetime is tied to `start.sh`: it is killed (and its
  socket dir removed) when the script exits.
- If orch is started without it (`SSH_AUTH_SOCK` unset or the macOS launchd
  agent) the daemon logs an `ssh_auth_sock_unusable` audit event: commit
  signing and ssh push will fail. orch never falls back to 1Password's agent.
- `./check-signing.sh` diagnoses sandboxd forwarding an empty agent and can
  restart sandboxd with the private agent's socket.
- **One 1Password read per daemon lifetime.** start.sh's `op-read` is the only
  1Password call in workingman. Afterwards the key lives only in the private
  agent's memory: per-session preflights, commits, pushes, and
  check-signing.sh's sandboxd restart all reuse that agent and never reach
  1Password. Fixing an empty *private* agent means restarting start.sh (one new
  `op-read`).
- orch pins its own host-side git/ssh (wsp clones and fetches, `git fetch`)
  to the private agent: it sets `GIT_SSH_COMMAND="ssh -o IdentityAgent=SSH_AUTH_SOCK"`
  (overriding a 1Password `IdentityAgent` in `~/.ssh/config`) and appends
  `gpg.ssh.program=ssh-keygen` via `GIT_CONFIG_*` (so 1Password's `op-ssh-sign`
  is never run), logged as `host_git_env` audit events. Without this every
  host-side ssh fetch could trigger a 1Password fingerprint prompt.

## Build

```sh
task build    # orch, acp-wrapper, op-read and post-office
# or by hand:
go build -o orch ./cmd/orch
go build -o acp-wrapper ./cmd/acp-wrapper
go build -o op-read ./cmd/op-read
go build -o post-office ./cmd/post-office
```

start.sh rebuilds the first three on every start.

`post-office` is the agent messaging MCP server (see
[Agent messaging](#agent-messaging-post-office-inbox-step-up)). It runs on its
own, not inside orch, so it keeps serving while orch restarts:

```sh
post-office setup              # once: writes ~/.workingman/post-office/token
task post-office:install       # macOS: ~/.local/bin + launchd agent com.workingman.post-office
# or in the foreground:
post-office serve              # http://127.0.0.1:7077/mcp, bearer token required
```

Store the token (`post-office setup --print`) as the standalone-codemode
secret `mcp/post-office/post_office_token`, which the catalog entry sends as
`Authorization: Bearer ${post_office_token}`. Agents reach post-office only
through their sandbox's sub-gateway, and only when the gateway was minted with
it (`static_mcps: [post-office]`).

## Start the daemon

Pick a directory tree where you'll keep your project files. `orch` watches
this tree recursively; any subdirectory with a `project.yaml` becomes a
project.

Older versions of `orch` named this file `.project.yaml`. At startup the
daemon renames any legacy `.project.yaml` it finds under a root to
`project.yaml` (logged as `project_file_migrated`); a directory that already
has a `project.yaml` is left untouched.

```sh
mkdir -p ~/orch
./orch --root ~/orch --audit-log ~/orch/audit.log
```

Repeat `--root` for multiple trees.

For day-to-day use, run `./start.sh` instead. It rebuilds `orch` and
`acp-wrapper` from source, starts the private ssh-agent (see above), restarts
sandboxd bound to it, and then runs the daemon and TUI in the foreground of
the terminal you launched it from. ACP sandboxes are created from
`ACP_IMAGE` (default `slimslenderslacks/claude-code-acp:0.90.0`, acp-kit's
prebuilt image), which must be loaded into sbx first (`sbx template load`, see
[docs/mcp-gateway.md](docs/mcp-gateway.md#loading-the-image)).
`Ctrl-C` stops orch and tears the private agent down. Watch the audit log in another shell:

```sh
tail -f ~/orch/audit.log
```

## LLM gateway and "Self-signed certificate detected"

Every ACP agent talks to Claude through the LLM gateway
(`ANTHROPIC_BASE_URL=https://llm.es.atko.services`) **only when** `sbx secret
ls --json` lists a custom secret targeting `llm.es.atko.services` that is
`global` or scoped to that sandbox; otherwise acp-wrapper leaves
`ANTHROPIC_BASE_URL` unset and the agent goes to `api.anthropic.com` directly.
On a network with a TLS-inspecting proxy (Okta's "Forward Trust" CA) that
direct path presents a chain the sandbox does not trust, and every agent reply
reads `Unable to connect to API: Self-signed certificate detected`. The sbx
proxy re-signs the gateway host with its own CA (which sandboxes do trust), so
the gateway path works.

Keep the gateway secret **global**: sbx deletes a sandbox-scoped secret when
that sandbox is removed, so a sandbox acp-wrapper recreates (the persistent
`workingman-agent` sandbox is recreated whenever its kit, image or gateway
settings drift) silently loses it. acp-wrapper warns about this before
recreating, and every launch now runs an **LLM TLS preflight** — `curl` from
inside the sandbox to the endpoint the agent will use — failing the launch
with that diagnosis (`LLM TLS preflight FAILED` in `acp-wrapper.log`, and the
session's error) instead of starting an agent that cannot reach the API.
A **git TLS preflight** follows it (`git ls-remote` of github.com from inside
the sandbox): a rejected certificate fails the launch (`git TLS preflight
FAILED`) with a hint to set `--extra-ca-certs` / `WORKINGMAN_EXTRA_CA_CERTS`,
or that the configured CA is wrong or expired; `./check-ca.sh` proves a CA
end to end (setup.md, "Custom CA").
Every sbx call whose output is parsed as JSON (`sbx ls --json`, which finds
the sandbox to reuse, and `sbx secret ls --json`) is retried: with many
sessions starting at once (`max_parallel_tasks`), concurrent sbx calls contend
for sbx's docker hub refresh lock and can fail, or print `WARN: docker hub
refresh lock held by another process` (plain or as a JSON log line) before or
after the document. Workingman reads stdout only, skips those lines on either
side, decodes just the first value of the expected shape, retries up to 5
times with jittered backoff, and serializes the call (only the call) across
wrappers and the daemon with a lock file at `~/.workingman/locks/sbx.lock`
(beside the sessions root). If every attempt fails the launch fails with
`sbx ls --json failed after 5 attempts` (or `sbx secret ls --json ...`)
rather than dying on `invalid character 'W' after top-level value` or quietly
falling back to `api.anthropic.com`.
Check with:

```bash
sbx secret ls --json | jq '.custom_secrets[] | select(.targets | index("llm.es.atko.services")) | .scope'
grep -E 'LLM gateway|LLM TLS' ~/orch/acp-wrapper.log | tail
```

### Custom CA for a TLS-inspecting VPN (`--extra-ca-certs`)

On a laptop whose VPN re-signs HTTPS (git to `github.com`, the direct
`api.anthropic.com` path), sandboxes need the corporate root. It is an
optional, per-laptop setting:

| orch flag | Environment variable | Meaning |
|---|---|---|
| `--extra-ca-certs <pem>` | `WORKINGMAN_EXTRA_CA_CERTS` | PEM bundle of extra CAs every sandbox must trust. Validated at startup: orch exits if the file is unreadable or holds no PEM `CERTIFICATE` block (a DER file gets an `openssl x509 -inform DER` hint), and warns with subject and `notAfter` about an expired cert. Handed to every sandbox-creating path (`acp-wrapper --extra-ca-certs`, which re-validates it per launch; the terminal-tab and `:session` paths). On every launch, after `sbx create` and its policies or on a reused sandbox, it is installed into the sandbox's system trust store by an idempotent `sbx exec` (`/usr/local/share/ca-certificates/workingman-extra-ca.crt` + `update-ca-certificates`; [docs/sandbox-custom-ca.md](docs/sandbox-custom-ca.md) §4.3). A failed install fails the launch. Empty (the default) changes nothing. |

The flag wins over the environment variable; orch writes the effective value
to the audit log as `extra_ca_config` and to the state snapshot as
`extra_ca_certs`. `start.sh` passes no flag (orch reads the variable itself);
under launchd use `orch service install --root ~/orch -- --extra-ca-certs
~/.workingman/extra-ca.pem`. Which cert to export, and why the sample
`corporate-ca.cer` does not work, is in
[docs/sandbox-custom-ca.md](docs/sandbox-custom-ca.md).

## MCP gateway (per-sandbox MCP servers)

Sandboxes reach MCP servers through the host's
[standalone-codemode](https://github.com/slimslenderslacks/standalone-codemode)
gateway, not through sbx static MCPs. [docs/mcp-gateway.md](docs/mcp-gateway.md)
covers the whole flow end to end, with an example task and troubleshooting.
Point orch at it:

```sh
./orch --root ~/orch --acp-kit <kit> \
  --mcp-gateway-url http://localhost:3333 \
  --mcp-gateway-servers gmail,github     # default set for tasks without static_mcps
# or: WORKINGMAN_MCP_GATEWAY_URL / WORKINGMAN_MCP_GATEWAY_SERVERS
```

`./start.sh` does this for you: it defaults `WORKINGMAN_MCP_GATEWAY_URL` to
`http://localhost:3333` and `WORKINGMAN_MCP_GATEWAY_SERVERS` to `github`, and
warns if nothing answers at `<url>/healthz`. Set `WORKINGMAN_MCP_GATEWAY_URL=""`
to run without the gateway. Without a URL, sandboxes get no `MCP_URL` and keep
the stock `mcp-gateway` MCP server instead of `okta-gateway`. These defaults
live only in `start.sh`: running `./orch` directly gets no gateway unless you
pass the flags or export the variables.

Which acp-kit a sandbox gets also matters: an older kit installs a
`claude-acp-client` that never removes `mcp-gateway`. `start.sh` picks the kit
relative to its own checkout (a sibling `../acp-kit`, else
`~/dev/repos/slimslenderslacks/acp-kit`, unless `ACP_KIT` is set), so starting
from a different checkout can pick a different kit. orch warns at startup
(`acp_kit_warning`) about a stale kit or one whose `IMAGE_VERSION` doesn't match
`--acp-image`, and the persistent workingman agent's sandbox is recreated
whenever it was built from a different kit or image, then checked for
`okta-gateway` before the agent starts. See
[docs/mcp-gateway.md](docs/mcp-gateway.md#the-workingman-agents-sandbox).

Each time a sandbox is created (or reused):

1. **A sub-gateway is minted**: `POST <url>/gateways {"servers": [...],
   "dynamic": ...}`,
   before `sbx create` for a new sandbox. The
   servers are the task's `static_mcps` when it lists any (each entry is a
   catalog server name), otherwise `--mcp-gateway-servers`. The review agent
   asks for `github`. Names the catalog doesn't have are dropped, with a
   warning. If no servers are left, the sandbox gets no gateway. The wolf,
   task and workingman agents get `"dynamic": true`, which adds `mcp-find`
   and `mcp-add` over the whole catalog so the agent can attach servers
   beyond that list (the workingman agent can, for example, `mcp-add` Slack
   mid-session); other agents get just their servers. `--mcp-gateway-static`
   (or `WORKINGMAN_MCP_GATEWAY_STATIC=1`) turns dynamic gateways off for
   everyone; `--workingman-agent-mcp-dynamic=false` (or
   `WORKINGMAN_AGENT_MCP_DYNAMIC=0`) only for the workingman agent. A
   recorded gateway is reused only if it was minted with the same setting.
2. **The sandbox gets `MCP_URL`**: the returned URL, with a loopback host
   (`localhost`, `127.0.0.1`, `::1`) rewritten to `host.docker.internal`, same
   port and path, e.g. `http://host.docker.internal:3333/gateways/<id>`
   (inside a sandbox, `localhost` is the sandbox's own loopback). It is set
   at `sbx create` as `-e MCP_URL=…`, and again on every `sbx exec`, since a
   reused sandbox may have been given a new gateway since it was created.
   A recorded gateway's URL is re-derived on reuse, so an old record that
   still says `localhost` is rewritten too. The ACP wrapper also writes it into the
   sandbox's `/etc/sandbox-persistent.sh` (the env file every shell in the
   sandbox sources), so a shell you open there sees it too. acp-kit's
   `claude-acp-client` registers it as the `okta-gateway` MCP server and
   removes the stock sbx `mcp-gateway` server, so `okta-gateway` is the
   only one. In the image, a `claude` shim does the same when you start an
   interactive `claude` with `sbx run`, so that also sees only
   `okta-gateway`. This needs acp-kit's image
   `slimslenderslacks/claude-code-acp:0.90.0` (`start.sh`'s `ACP_IMAGE`
   default). A current acp-kit checkout as `--acp-kit` covers ACP sessions
   only. See
   [docs/mcp-gateway.md](docs/mcp-gateway.md#loading-the-image) for how to
   load the image.
3. **The network policy allows the gateway's port**: right after `sbx create`,
   after the task's own `policies:`, and before any `sbx exec`:
   `allow network host.docker.internal:<port>` and `localhost:<port>`. A
   non-loopback gateway gets `<host>:<port>`. The rules are re-applied, best
   effort, when an existing sandbox is reused.
4. **No `--static-mcp`**: `static_mcps` is still parsed from task files but
   is never passed to `sbx create`.
5. **Cleanup**: the gateway is DELETEd (best effort) when its sandbox is
   removed: on exit cleanup, or on a recreate when the mounts changed. A
   kept sandbox (failed task, `save_sandbox`) keeps its gateway. Each gateway
   is recorded as `<sessions-root>/../gateways/<sandbox>.json`
   (`acp-wrapper --mcp-gateway-state` overrides the directory), so after a
   restart it is either reused (it is still live and has the same servers) or
   replaced. Gateways whose sandboxes have since disappeared are swept on the
   next launch. standalone-codemode keeps gateways in memory, so a reused
   sandbox whose gateway is gone gets a new one, and the sandbox itself is
   not recreated.

Without `--mcp-gateway-url` none of this happens: no `MCP_URL`, no extra
policy rules, and still no static MCPs. If the gateway can't be reached when
a sandbox starts, the agent runs without `MCP_URL`; this is logged in the
acp-wrapper log, or as `mcp_gateway_failed` in the audit log for terminal-tab
sandboxes.

### The daemon's own github gateway (PR fingerprint check)

With `--mcp-gateway-url` set, the daemon also mints **one github-only gateway
of its own** at startup. It uses it for the cheap check that decides whether a
watched PR changed and the review agent needs to run. The check calls the
github MCP's `pull_request_read` over a single MCP session. It reads the head
SHA, the latest comment and review ids, review-thread counts, and check
states. **orch doesn't need the `gh` CLI or any local GitHub auth**:
standalone-codemode holds the github credentials.

- **Startup.** If a gateway from a crashed run is still recorded (in
  `~/.workingman/gateways/daemon/orch-daemon.json`), it is deleted first, and
  then a new gateway is minted. A failure is logged and retried with backoff
  (5s to 5m). It never stops the daemon.
- **Session.** The daemon opens one MCP session lazily and reuses it for every
  tool call. If the session is lost, it is recreated, with backoff while the
  attempts keep failing. If the gateway itself is gone (standalone-codemode
  restarted), a new gateway is minted.
- **Shutdown.** The session is closed and the gateway DELETEd. Both
  `daemon.log` and the audit log record whether that worked.
- **Fallback and backoff.** While the check is unavailable, review polls are
  *unverified*. They still run the review agent, and the fingerprint the agent
  records under `pull_requests[].fingerprint` in `project.yaml` serves as the
  baseline. Polls that see no change back off from 2m through 4m, 8m, 16m and
  32m up to 1h. A detected change or `:review` resets the poll to 2m.

Audit events: `review_gateway_*` (gateway created, create error, stale
deleted, deleted, delete error), `review_mcp_*` (session opened, error, lost,
recreate, recreated, closed, tool error), and `review_fingerprint_error`
(why a poll went unverified). See
[docs/mcp-gateway.md](docs/mcp-gateway.md#the-daemons-own-gateway-pr-fingerprint-check)
for the full table.

### By hand: `sbx-create.sh` / `sbx-rm.sh`

To get the same wiring for a sandbox you start yourself, outside the daemon:

```
./sbx-create.sh --name t1 [--servers github,gmail] [--no-run] [workspace...]
./sbx-rm.sh --name t1
```

`sbx-create.sh` POSTs a dynamic sub-gateway (default servers: `github`;
`--static` for one without `mcp-find`/`mcp-add`), creates the
sandbox with `-e MCP_URL=http://host.docker.internal:<port>/gateways/<id>`
from the `slimslenderslacks/claude-code-acp:0.90.0` template (`--image`,
default `$ACP_IMAGE`), allows the gateway port in its network policy,
installs the extra CA when `--extra-ca-certs` (default
`$WORKINGMAN_EXTRA_CA_CERTS`) is set, records the gateway in
`~/.workingman/gateways/<name>.json` (the record the daemon uses), and attaches with `sbx run` unless `--no-run`. Workspaces
default to the current directory. If any step fails, the gateway is DELETEd.
The gateway is `$WORKINGMAN_MCP_GATEWAY_URL`, else `http://localhost:3333`
(`--gateway-url`).

`sbx-rm.sh` removes the sandbox and DELETEs its gateway, from that record or,
without one, from the sandbox's `MCP_URL`. A gateway that is already gone is
not an error.

A sandbox only sees the servers its own sub-gateway was created over. If it
shows `<server>-authorize` for a server that `gateway authorize` reports as
authorized, check that the sandbox's gateway includes that server (and, since
standalone-codemode keeps gateways in memory only, that it was created after
the gateway's last restart); otherwise recreate it with `sbx-rm.sh` +
`sbx-create.sh`.

## Walk through a project

### 1. Create an empty project file

```sh
mkdir -p ~/orch/my-feature
touch ~/orch/my-feature/project.yaml
```

The daemon logs `project_empty` and launches the **project agent**. It is
autonomous (an ACP session — press `a` in the TUI to watch it): it reads the
seed `description:`, fills in the rest of `project.yaml` and sets
`status: ready`, or blocks the project (summoning the wolf) when the
description isn't enough to go on.

### 2. Planning

The moment the project file is saved with `status: ready`, the daemon
launches the **planning agent** in the same directory. It writes
`tasks/*.yaml` (one file per task, with `depends_on` edges), then flips
`project.yaml` to `status: working` and exits.

### 3. Tasks

`status: working` triggers the daemon to:

1. Build the task DAG from `tasks/*.yaml`.
2. Pick the first ready task (no uncommitted deps).
3. Provision a wsp workspace at `~/dev/workspaces/<branch>/` with the repos
   from `project.yaml`.
4. Launch a **task agent** in that workspace.
5. When the task agent exits with `status: success`, launch a **commit agent**
   in the same workspace.
6. When the commit agent exits with `status: committed`, pick the next ready
   task. Repeat until everything is committed, then mark the project
   `status: done`.

Task agents retry up to 3 times on `status: failed`. After the 3rd failure
the project goes `status: blocked`, you get an osascript notification, and
a wolf agent launches.

#### Model and harness

The TUI's Tasks table shows, per task, the **model** and **harness** it
actually ran under rather than what it asked for:

- `model:` in the task file is the *requested* model (`default` lets claude
  pick; an alias like `opus` or a full id also works). Once the agent starts,
  `acp-wrapper` records the concrete model claude-agent-acp reports for the
  session (the `_claude/model` it attaches to each `usage_update`) as
  `resolved_model:` — e.g. `claude-opus-5-5`.
- `harness:` (optional) names the agent harness the task's sandbox is built
  from. Empty means the daemon's default, `claude-acp`: the `--acp-kit` kit
  layered onto the `--acp-image` template. It is the only harness today; any
  other name fails the launch. When the sandbox is created the wrapper records
  the sbx template it used as `resolved_harness:` (the `-t` image, or `claude`
  for the stock template). The column drops the image's registry/org path.

A task that hasn't run yet shows its requested values (`default` /
`claude-acp`).

### 4. Stop

`Ctrl-C` the daemon. ACP sessions keep running for the next orch to reconnect
to; sessions in terminal tabs (the `--wolf-host` wolf) are closed, which closes
their tabs.

## Stub mode (no wsp / no repos)

If you want to exercise the orchestration without wsp registered or repos
to clone:

```sh
./orch --root ~/orch --workspace-manager=stub
```

Task and commit agents run in `$TMPDIR/orch-workspaces/<branch>/` — empty
dirs the daemon creates on demand. The project and planning agents are
unaffected (they don't need a wsp workspace).

## Files the daemon writes

Inside each agent's working directory:

```
.orch/
  context.yaml       # paths + branch + task name (whatever applies to this Kind)
  instructions.md    # rendered prompt the agent reads at startup
```

In the project root:

```
tasks/*.yaml         # written by the planning agent; observed in audit
intake/              # created empty by the daemon when the project is first seen
```

Daemon-owned writes carry `updated_by: daemon` in `project.yaml` so the
daemon ignores its own fsnotify events.

## Observability

- **Audit log** (`--audit-log`, default `logs/audit.log` relative to where
  `orch` runs; `~/orch/audit.log` with `./start.sh`): one line per event.
  The TUI doesn't display it — `tail -f` it in a separate terminal.
  `daemon.log`, `channels.log` and `acp-wrapper.log` are written beside it.
- **Terminal tabs**: agents that run on the host rather than under ACP (the wolf
  with `--wolf-host`, every agent without `--acp-kit`) each get a terminal tab
  titled after their project. Enter on the session row in the TUI switches to
  it. See [docs/terminal-tabs.md](docs/terminal-tabs.md).
- **ACP sessions** (`--acp-kit`): planning/task/commit/review/archive agents
  and, by default, the wolf run as ACP sessions. Press `a` in the TUI for the tab view
  (or enter on a session row); the wolf's tab is interactive — press enter to
  type to it. `--wolf-host` runs the wolf on the host in a terminal tab instead
  (full host access, but only reachable from that tab). Each tab keeps a
  scrollback of its session's output (the most recent ~5000 lines; older output
  is dropped, with a marker saying how much). See [ACP view keys](#acp-view-keys).
- **Workingman agent** (`--workingman-agent`, needs `--acp-kit`): an always-on
  assistant in its own sandbox that answers questions about the orch state
  (projects, tasks, the wolf, the logs) for a human on a messaging channel, and,
  when asked (after confirming), changes it by editing the orch roots: stop/start
  a work stream, summon the wolf, retry a task, unblock a project, queue intake
  work, start a new project. On automatically whenever `--acp-kit` is set
  (with or without channels; talk to it from the TUI too); the snapshot, logs and every session's stream are
  mounted read-only. See [agents.md §8](agents.md#8-workingman-agent).
- **State snapshot** (`--state-file`, `orch status`): the daemon's in-memory
  state (live sessions, wolf in flight, failure counters, review polls)
  published as JSON for external readers. See
  [docs/state-snapshot.md](docs/state-snapshot.md).
- **Inbox** (`I` in the TUI, from any mode where you are not typing):
  requests and notifications from agents with the `post-office` MCP, with the
  `✉` badge in every mode. See
  [Agent messaging](#agent-messaging-post-office-inbox-step-up).

## Agent messaging (post-office, inbox, Step-Up)

Agents can send you **notifications** and **requests** (questions they need
answered) through the `post-office` MCP server. Full guide, with an
end-to-end smoke test: [docs/messaging.md](docs/messaging.md). Design:
[docs/messaging-design.md](docs/messaging-design.md).

- **Enable it per task** with `static_mcps: [post-office]`. The planning
  agent adds it when a task may need to ask you something. No agent has it by
  default, and `mcp-add` cannot add it.
- **Answer in the TUI.** The `✉ 2 ?` badge shows in every mode, and the bell
  rings on a new request. `I` opens the inbox: `j`/`k` select, `enter` types
  an answer, `1`–`9` picks an option, `d` dismisses a notification.
- **Or on a channel.** With channels configured, the daemon also sends each
  message to Slack, Signal or WhatsApp (topic `post-office`). Reply to it, or
  send `#<short id> <answer>`. The first answer wins, and every other place
  shows "✅ Answered via …". `orch slack setup` configures Slack, in your
  DM-to-self by default ([docs/channels.md § Slack](docs/channels.md#slack)).
- **Step-Up** (`--step-up-agent`, on by default when `--acp-kit` is set and
  post-office is running) handles other agents' requests for more sandbox
  access, such as a network route. Each allow asks you to **approve** one
  exact `CHANGE:` line. The daemon then applies the change and records it in
  the task's `policies:`. Limits, the deny list and the kill switch are in
  [docs/messaging.md § Step-Up](docs/messaging.md#step-up), and the agent is
  described in [agents.md §9](agents.md#9-step-up-agent).

## Channels / WhatsApp

The daemon can reach you on WhatsApp, modelled on hermes-agent's WhatsApp
gateway. It messages you the moment a wolf agent starts (`🐺 wolf is running for
<project> … Reply to this message to talk to the wolf.`), relays your reply into
that wolf's conversation, and routes any other message to the always-on
**workingman agent**, an assistant that answers questions about open projects,
running tasks and the daemon state, and makes changes to projects and tasks on
request. Details, configuration reference,
security model, troubleshooting and a manual smoke-test checklist:
[docs/channels.md](docs/channels.md).

```sh
orch whatsapp setup     # Cloud API: credentials, owner allowlist, webhook (prints what to paste into Meta)
orch whatsapp status    # masked config, Graph reachability, webhook listener
orch whatsapp test      # send a test message to the owner
orch whatsapp pair      # bridge mode: link a personal number by QR code
orch --root ~/orch --acp-kit <kit>   # channels.yaml present ⇒ channels on, workingman agent on
```

Two backends, chosen per channel with `options.mode`:

| | `cloud` (default, supported) | `bridge` (unofficial) |
|---|---|---|
| Transport | Meta WhatsApp Cloud API: signed webhook in, Graph API out | Baileys linked device, run as a supervised local Node process |
| Needs | Meta app + phone-number id, public https URL (tunnel) | Node ≥ 18, a phone to scan a QR code; no public URL |
| Number | a Meta (test or business) number | your personal number (`self-chat`) or a spare one (`bot`) |
| Ban risk | none — official API | **real**: Baileys speaks the unofficial WhatsApp Web protocol; WhatsApp can disconnect or ban numbers that use it. Use a number you can afford to lose and keep traffic low |
| Setup | `orch whatsapp setup` | `orch whatsapp pair` |

Parity with hermes-agent's WhatsApp channel (✅ supported · ➖ partly · ❌ not supported):

| Feature | hermes-agent | workingman cloud | workingman bridge |
|---|---|---|---|
| Cloud API backend (webhook + Graph) | ✅ | ✅ | n/a |
| Baileys bridge backend | ✅ | n/a | ✅ (bridge vendored from hermes) |
| Setup wizard / pairing | ✅ | ✅ `orch whatsapp setup` | ✅ `orch whatsapp pair` |
| Bot mode (dedicated number) | ✅ | ✅ | ✅ |
| Self-chat mode (personal number) | ✅ | ❌ (the API never delivers it) | ✅ |
| Allowlist, default deny | ✅ | ✅ (no wildcard; `allow_all` is an explicit opt-in) | ✅ |
| Reply to unauthorised senders | pairing code, or ignore | silent by default; optional `deny_reply` | same |
| Webhook signature + verify handshake | ✅ | ✅ | n/a |
| Group chats | ✅ | ❌ (direct chats only) | ✅ (`groups`, `group_allow_from`, mention gating) |
| Text in / out | ✅ | ✅ | ✅ |
| Markdown → WhatsApp formatting, 4096-char chunking | ✅ | ✅ | ✅ |
| Quoted replies (reply-to) | ✅ | ✅ — also how a wolf message is answered | ✅ |
| Typing indicator | ✅ | ✅ | ✅ |
| Read receipts | ✅ | ❌ not sent | ➖ opt-in (`send_read_receipts`) |
| Images, voice, documents | ✅ | ➖ captions kept, media not downloaded or sent | ➖ same |
| Voice transcription | ✅ | ❌ | ❌ |
| Polls, locations, interactive buttons | ✅ | ❌ (permission prompts are plain text: reply `yes`/`no`) | ❌ |
| Message batching (debounce) | ✅ | ❌ one turn at a time per chat, bounded queue | ❌ |
| Tool-progress messages | ✅ | ❌ only the agent's final text segment is sent | ❌ |
| Template messages outside the 24 h window | n/a | ❌ typed error (`ErrOutsideServiceWindow`), audit-logged | n/a |
| Session survives restarts | ✅ | n/a (stateless) | ✅ (`~/.workingman/whatsapp/session`) |

What is specific to workingman: the **wolf channel** (topic `wolf`: start/end
messages, reply-to routing, `/wolf`, relayed tool-permission requests), the
**workingman agent** (an ACP session in its own sandbox; the orch roots, daemon
snapshot, audit log and agent sessions are mounted read-only, except the roots, which are writable only for creating new `project.md` / intake files), the commands
`/help /status /wolf /agent /who`, and the redaction of every outgoing reply.
The WhatsApp numbers allowed to talk to the daemon are an allowlist — nothing
else reaches an agent.

## Channels / Signal

Signal is the second channel type, with the same wolf messages, reply-to routing,
router commands, allowlist and workingman agent as WhatsApp. It is modelled on
hermes-agent's Signal adapter (`gateway/platforms/signal.py`) and needs one thing
WhatsApp does not: a running [signal-cli](https://github.com/AsamK/signal-cli)
daemon (`signal-cli -a +15551234567 daemon --http 127.0.0.1:8080`) that is
registered or linked to a Signal account. Step-by-step binding of the workingman
agent and the wolf, the configuration reference, security notes,
troubleshooting and a smoke-test checklist: [docs/signal.md](docs/signal.md)
(shared concepts: [docs/channels.md](docs/channels.md)).

```sh
orch signal setup       # signal-cli URL, account, owner allowlist; writes the channel and the wolf/workingman routes
orch signal status      # masked config; signal-cli reachable, account registered (--offline skips the check)
orch signal test        # send a test message to the owner
orch --root ~/orch --acp-kit <kit>   # channels.yaml present ⇒ channels on, workingman agent on
```

Differences from WhatsApp (cloud):

| | WhatsApp (cloud) | Signal |
|---|---|---|
| Needs | Meta app, phone-number id, public https URL (tunnel) | a signal-cli daemon on the host; nothing public |
| Meta console / webhook / tunnel | yes | **none** |
| 24-hour service window | yes (typed error outside it) | **none** |
| Secrets | access token, app secret, verify token | none (the account number may be an env credential) |
| Message to yourself | not delivered | **Note to Self** (`note_to_self: true`) |
| Groups | no | opt-in per group |
| Message length / formatting | 4096 chars, WhatsApp markup | 8000 chars, Markdown → native Signal styles |

Parity with hermes-agent's Signal adapter (✅ supported · ➖ partly · ❌ not supported):

| Feature | hermes-agent | workingman |
|---|---|---|
| signal-cli HTTP daemon: SSE in, JSON-RPC out | ✅ | ✅ |
| Setup wizard | ✅ `hermes gateway setup` | ✅ `orch signal setup` (validates signal-cli and the account) |
| Allowlist, default deny | ✅ | ✅ (no wildcard; `allow_all` is an explicit opt-in) |
| Unknown sender → pairing code | ✅ | ❌ silent denial |
| Group chats | ✅ (`*` allowed) | ➖ only listed groups, and the sender must be allowlisted |
| Note to Self, echo protection | ✅ | ✅ (opt-in) |
| Quoted replies | ✅ | ✅ in direct chats — also how a wolf message is answered |
| Native formatting, 8000-char chunking | ✅ | ✅ |
| Typing indicator | ✅ | ✅ |
| Reconnect with backoff | ✅ | ✅ (2s → 60s) |
| Phone-number redaction in logs | ✅ | ✅ (`***4321`) |
| Attachments, voice, reactions | ✅ | ❌ text only |
| Tool-progress messages | suppressed | ❌ only the agent's final text segment is sent |

The security model matches WhatsApp: only allowlisted numbers reach an agent, and
the signal-cli data directory (account keys, `~/.local/share/signal-cli/` by
default) must be kept private. Both channels can be enabled at once.

## Example `project.yaml`

```yaml
description: |
  Add a /healthz endpoint to the gateway and a matching probe in the
  deploy manifests.

repos:
  - org: docker
    name: gateway
  - org: docker
    name: deploy-manifests

branch: feat/healthz-probe
status: ready
cron: "*/15 * * * *"   # optional; wake the project every 15 minutes
cron_max_runs: 96      # required with cron (or cron_until): stop after 96 cycles
cron_runs: 12          # daemon-owned cycle counter
replan: true           # optional; daemon-owned "re-plan the existing tasks" request
cleanup: true          # optional; "please run the archive agent" (set by :cleanup)
archive: true          # optional; "the cleanup finished" (set by the archive agent)
hide: true             # optional; display only — keep this project out of the TUI gallery
updated_by: agent
```

A `cron:` schedule must come with a stop condition — either
`cron_until: <RFC3339 timestamp>` (an absolute deadline) or
`cron_max_runs: <int>` (a cycle limit). They are two expressions of the same
idea, either one is enough, and if both are set whichever trips first wins. That
stop condition is the *only* thing that ends a schedule: `status: done` does
**not**, because done is the resting state between cycles rather than the end of
a recurring work stream. A project with `cron:` and *no* stop condition is not
scheduled at all: the daemon blocks it and summons the wolf agent, since a
schedule that can never end would wake the project up forever.

`cron_max_runs` counts **work, not wake-ups**. `cron_max_runs: 30` means 30
firings that actually started a cycle, and the 30th does its work before the
schedule is retired — the daemon increments `cron_runs` after the cycle starts
and unregisters (logging `cron_unscheduled`) once the count meets the limit. A
firing that starts no cycle — one landing on a project still `working` through
the previous cycle, or `blocked`, or being archived — is *not* charged; it logs
`cron_run_not_counted` alongside `cron_replan_skipped` and still pokes the
project as a recovery poll.

The tradeoff is deliberate: since skipped firings don't spend the budget, a
project wedged in a non-idle status can keep waking up past `cron_max_runs`.
`cron_until` is the absolute wall-clock bound for that case, and there is no
second, hidden cap on firings — a schedule that has produced no cycles has, by
this definition, not used any of its runs.

### Recurring projects

`cron:` plus a project description written as a standing instruction ("triage new
issues", "refresh the dependency report") gives a work stream that re-plans
itself on every firing:

```
done ──(cron fires)──> ready + replan: true ──> planning agent ──> working ──> done
```

The planning agent gets a different prompt when `replan` is set. Instead of the
default "preserve everything already here" rule — which exists for the
incremental case, where a human adds one task through the UI and expects the rest
untouched — it is told to read the previous cycle's tasks for context and then
decide per task: delete it, reset it to `ready` to run again (dropping the last
run's `summary:`, `commits:`, and `completed_at:`), or leave it `committed` so it
stays settled and still satisfies anything that depends on it.

`replan` is daemon-owned: the daemon sets it on the firing, forwards it to the
agent through `.orch/context.yaml`, and clears it once a planning session has
moved the project off `ready`. Agents should not write it.

See `examples/project.yaml` and `examples/tasks/*.yaml` for the full
schemas.

## Moving between panes: ⌘h/⌘j/⌘k/⌘l

On the main screen, Command moves focus between panes:

| Key | Effect |
|-----|--------|
| `⌘j` / `⌘k` | next / previous pane in the center column (Work streams ↔ Tasks) |
| `⌘h` / `⌘l` | one column left / right (sessions ← center → detail) |

In the [ACP view](#acp-view-keys), `⌘j`/`⌘k` switch tabs. The old Option
keys (`⌥h`/`⌥j`/`⌥k`/`⌥l`) still work as a fallback, both as Meta (`alt+j`)
and as the glyphs macOS types for them (`∆ ˚ ˙ ¬`).

### Terminal setup for ⌘ keys

A terminal normally sends nothing to the program for ⌘+letter: Ghostty and
Rex (which is built on libghostty) drop the text of Command keys on macOS and
use some of them themselves (⌘h hides the app, ⌘k clears the screen in
Ghostty and opens Change Session in Rex). So each terminal needs four
bindings that send the key to the TUI instead. The TUI reads the [kitty
keyboard protocol](https://sw.kovidgoyal.net/kitty/keyboard-protocol/)
encoding of super+letter, `ESC [ <codepoint> ; 9 u` (it also accepts xterm's
`ESC [ 27 ; 9 ; <codepoint> ~`). Without this config the ⌘ keys do nothing
and only the Option keys move focus.

**Ghostty** — add to `~/.config/ghostty/config` and reload the config
(⌘⇧, or restart):

```
keybind = cmd+h=csi:104;9u
keybind = cmd+j=csi:106;9u
keybind = cmd+k=csi:107;9u
keybind = cmd+l=csi:108;9u
```

These replace Ghostty's own ⌘k (clear screen) and ⌘j (scroll to selection)
and take ⌘h from the macOS "Hide Ghostty" menu item while a terminal is
focused.

**Rex** — add to `~/.config/rex/init.lua` and run `rex config reload`:

```lua
-- workingman TUI: send ⌘h/⌘j/⌘k/⌘l to the program as kitty CSI u.
for key, code in pairs({ h = 104, j = 106, k = 107, l = 108 }) do
  rex.bind("cmd+" .. key, "com.superlogical.terminal.write", {
    data = "\27[" .. code .. ";9u",
  })
end
```

This binds each key straight to the terminal block's `write` method, which
writes the sequence to the focused terminal as if it had been typed. It is an
ordinary action binding, which the Rex docs recommend for writing from a key
because it runs in order with the keys typed before it. An earlier version of
this README bound a Lua function that called `rex.block.call` instead, and
that did not work in practice (⌘h still hid the window, ⌘l did nothing), so
replace it if you have it. The binding replaces Rex's default ⌘k (Change
Session…). If you use that, bind `session.switch` to another key, e.g.
`rex.bind("shift+cmd+k", "session.switch")`.

Check that it took effect:

1. `rex config check` must report no errors, and `rex keymap` must list
   `cmd+h` … `cmd+l` with the action `com.superlogical.terminal.write` and
   the source `init.lua`. A shortcut recorded in the app (**Change
   Shortcut…**) overrides the file, so remove any such shortcut for these
   keys.
2. Run `cat -v` in a Rex pane and press ⌘h ⌘j ⌘k ⌘l. You should see
   `^[[104;9u^[[106;9u^[[107;9u^[[108;9u`. Press ctrl+c to quit. If nothing
   appears, Rex isn't sending the keys, and the TUI can't see them either.

Without this config ⌘h reaches macOS's **Hide** menu item, ⌘l and ⌘j
type nothing, and ⌘k opens Change Session. If ⌘h still hides the window
after `cat -v` shows the other three keys, the app menu is taking ⌘h before
the keymap sees it. In System Settings → Keyboard → Keyboard Shortcuts… →
App Shortcuts, add a shortcut for the application Rex with the menu title
`Hide Rex` (exactly as the Rex menu spells it), set it to another key such as
⌃⌥⌘H, and restart Rex. The same trick works for Ghostty (`Hide Ghostty`).
⌥h still moves one column left in the meantime.

In both terminals the bindings apply to every program, not just the TUI.
Programs that understand the kitty protocol read them as ⌘h/⌘j/⌘k/⌘l. Others
ignore them or, like a shell prompt, may type a few stray characters
(`;9u`).

## ACP view keys

The ACP view (`a` in the TUI) has two scroll modes per tab, shown at the end of
the tab's status line:

- **live** (the default) — the view stays pinned to the newest output as it
  streams in.
- **inspection** — entered as soon as you scroll up off the bottom. The view
  stays on the history you're reading while new output keeps buffering below
  it; the status line reads `inspection — press G to follow`. Scrolling back to
  the bottom with `j`/`ctrl-f`, or pressing `G`, returns to live.

| Key | Effect |
|-----|--------|
| `j` / `k` | scroll down / up one line |
| `ctrl-f` / `ctrl-b` | scroll down / up a page |
| `G` | jump to the newest output and return to live |
| `⌘j` / `⌘k` (or `l` / `h`; `⌥j` / `⌥k` as a fallback) | next / previous tab |
| `z` | expand / collapse tool-call output |
| `x` | dismiss a dead session's tab |
| `y` | copy the selected tab's whole transcript (plain text) to the clipboard |
| `m` | toggle mouse capture (see [Selecting and copying text](#selecting-and-copying-text)) |
| `enter` (or `i`) | type a message to a conversational tab (the wolf) |
| `esc` (or `a`) | back to the main view |
| `I` | open the [inbox](docs/messaging.md#the-tui-inbox) (not while typing a message) |
| `q` | quit |

`j`/`k` here are scroll keys, not tab switches — tabs move with `⌘j`/`⌘k`
(as on the main screen) or `h`/`l`. While typing a message, letters are text,
so only `ctrl-f`/`ctrl-b` scroll; sending a message (`enter`) or `esc` stops typing and gives `j`/`k`/`G` back; press `enter` again to type another.
Each tab keeps its own scroll position.

## Selecting and copying text

The TUI starts in **select mode**: it does not capture the mouse, so the
terminal's own click-drag selection works everywhere — highlight any text
(a path on a card, a task row, a transcript line) and copy it the way your
terminal normally does (`⌘C`, `ctrl-shift-c`, or copy-on-select). Every click
action has a key equivalent, so nothing is lost without the mouse.

| Key | Effect |
|-----|--------|
| `m` | toggle **mouse mode**: clicks focus panes, select cards/task rows and attach sessions. Press `m` again for select mode |
| `y` | copy the focused pane's selection to the clipboard: a session's tab name, a work stream's directory, a task's file path, or the detail pane's text. In the ACP view, the selected tab's transcript |

The footer shows the current mode. In mouse mode most terminals still let you
select text by holding a modifier while dragging — Shift in most terminals
(GNOME Terminal, kitty, Alacritty, WezTerm, Windows Terminal), Option (⌥) in
iTerm2 and Terminal.app. `y` copies via the OSC 52 escape sequence, so it
works over ssh and inside tmux (with `set -g set-clipboard on`), but needs a
terminal that supports it (iTerm2 asks you to allow clipboard access;
Terminal.app does not support it — select with the mouse there instead).

## Hiding work streams

The gallery is only so many cards wide, and a project that is parked — but not
finished enough to clean up and archive — crowds out the ones you're actually
watching. `hide: true` takes a work stream out of the gallery and nothing else:

```yaml
hide: true   # defaults to false
```

It is **display only**. The daemon still dispatches a hidden work stream, its
agents still run, its `cron:` still fires, and it still shows up in the state
snapshot (flagged `hidden`). Nothing about the project's lifecycle changes.

| Command / key | Effect |
|---------------|--------|
| `:hide` | sets `hide: true` on the selected work stream — its card disappears on the gallery's next refresh |
| `:show` | clears `hide:` — the work stream is back in the gallery for good |
| `tp` | toggles hidden work streams on and off **in this TUI session** |

`tp` is how you get at a hidden work stream again: with the toggle on, hidden
cards come back into the gallery marked with a `⊘`, so you can select one and
run `:show` on it. The toggle isn't persisted — it's "let me see everything for
a moment", not a saved preference — and the footer hint tracks which way it's
currently set. A gallery that is empty only because everything in it is hidden
says so (`(none visible — 3 hidden; tp to show)`) rather than looking like the
work streams vanished.

Unlike `:cleanup` and `:review`, `:hide`/`:show` write `project.yaml` as
`updated_by: daemon`. The request flags are written as the agent *so that* the
daemon's fsnotify handler acts on them; hiding must do the opposite — written
as the agent it would be routed like any other project change, which on a
`blocked` work stream would re-summon the wolf just for hiding a card.

Like every command in the `:` menu, `:show` has no letter shortcut — highlight
it with `j`/`k` (or the arrow keys) and press `enter`.

## Cleanup and archiving

A finished project is retired in one step, driven from the TUI's `:` command
menu on the work streams pane: **`:cleanup`**. The cleanup leaves every repo
clean, committing and pushing only what needs it, and **on success the daemon
archives the project itself** — there is no separate `:archive` command. The
request and the result are recorded on `project.yaml` by two independent
boolean flags (neither one is a `status:`, so a project keeps whatever status
it already had):

| Field      | Meaning                                             | Written by |
|------------|-----------------------------------------------------|------------|
| `cleanup:` | *request*: "run the archive agent on this project"  | the TUI's `:cleanup` (as `updated_by: agent`, so the daemon sees the event); cleared by the daemon when the agent's session ends |
| `archive:` | *result*: the cleanup succeeded, the daemon may archive | the cleanup agent, on success only |

### `:cleanup` — the cleanup agent

`:cleanup` sets `cleanup: true` and returns immediately; the daemon notices the
flag ahead of its normal status routing and launches the **cleanup agent** (internally the "archive agent") in
the project's wsp workspace. It runs autonomously, as a one-shot ACP session in
its own `<work-stream>-archive` sandbox — nothing to attach to; watch it in the
TUI's tab view like any other ACP agent. In every repo of the workspace it:

1. Checks for uncommitted work (`git status --porcelain`).
2. Classifies what's there. Anything that plainly doesn't belong in the repo
   (build artifacts, editor scratch, local caches) is **not** committed and
   **not** deleted, and it never edits `.gitignore` itself. Since nobody is
   there to answer, it doesn't ask: it leaves that repo alone and reports the
   exact `.gitignore` edit it would have made as outstanding work for you.
3. Makes one final commit — only if there is something to commit.
4. Pushes to the branch **actually checked out in that workspace**
   (`git rev-parse --abbrev-ref HEAD`) — not a hardcoded branch name, and never
   a force-push — and only if there is something to push. It first asks whether
   an upstream exists at all (`git rev-parse --abbrev-ref
   --symbolic-full-name @{upstream}`), then counts the distance
   (`git rev-list --count @{upstream}..HEAD`). It pushes when that count is
   above zero, or when there genuinely is no upstream configured. A repo
   already level with its upstream is reported as *"already clean, nothing to
   push"* — no no-op push, and no empty commit or force/`--set-upstream`
   workaround to invent one.

There are no other pre-commit steps: no tests, no lint, no formatting, no
scratch-file cleanup. A repo that needed neither a commit nor a push is a
success. On success the agent sets `archive: true` on
`project.yaml` and leaves `status:` untouched. If it can't finish, it leaves
`archive` unset and says what's outstanding — its final message is the whole
report, so read the session tab when a cleanup doesn't flip the flag.

Because it pushes, the daemon grants its sandbox egress to `github.com` on
dispatch (sbx denies network by default, and the archive agent has no task file
to declare the rule itself), and the acp-wrapper runs the same push preflight it
runs for the commit agent — a forwarded SSH agent holding no usable key fails
the launch loudly rather than mid-push. See `./check-signing.sh`.

The daemon clears `cleanup:` when the session ends either way, so a cleanup is
never retried behind your back — re-run `:cleanup` yourself. Exactly one
cleanup agent runs per request, and a second `:cleanup` while one is in flight
is a no-op. A project that is already cleaned up (`archive: true`) is refused
outright.

### Automatic archive

Archiving happens only after a **successful** cleanup: the agent set
`archive: true` *and* its session ended without error. Then, with the request
flag already cleared, the daemon archives the project:

1. removes the project's task worktrees, `.orch` directory and **wsp workspace**
   (`wsp rm <branch>`), then
2. moves the project directory to the sibling backup root, appending a UTC
   timestamp to its name (`~/orch/my-feature` →
   `~/orch.backup/my-feature-20261202-190330`); re-archiving a name never
   overwrites an earlier archive.

The workspace goes first on purpose: if `wsp rm` fails, the archive aborts with
the project still in place. The daemon drops the project on its next scan — the
move is the only cleanup needed. If the cleanup fails or is incomplete
(`archive_incomplete`), nothing is archived and the project stays where it is.

The cleanup agent's sandbox mounts the backup root (`<root>.backup/`)
read-write, next to the workspace and the orch dir; the daemon creates it
first if it doesn't exist.

### Failure notifications

Problems are reported to the human operator as post-office notifications, each
at most once per project and reason per daemon run: a cleanup agent that
failed to launch (`cleanup_launch_failed`), one that ended incomplete
(`cleanup_incomplete`), an archive that failed after a good cleanup
(`archive_failed` — the project is left in place), and a project becoming
`blocked`. Check the inbox (or the audit log) rather than the session tab to
learn that a cleanup needs you.

In the TUI's work-stream gallery, a project with `archive: true` is drawn with a
**blue border** while it sits between a successful cleanup and the daemon's
archive, or if the archive failed and it was left in place. Selection still
wins over the blue, so the cursor never disappears onto a blue card. See
[Gallery border colours](#gallery-border-colours) for the full precedence.

To archive by hand instead (say, after a failed archive):

```sh
rm ~/orch/my-feature/project.yaml
rm -rf ~/orch/my-feature/{tasks,.orch}
wsp rm feat/healthz-probe
```

## Gallery border colours

Each card in the TUI's work-streams gallery carries a border colour, so a scan
of the pane tells you what state its project is in:

| Border | Meaning |
|--------|---------|
| **blue** | `archive: true` — cleaned up; normally archived at once, so a lingering blue card means the archive failed |
| **green** | a live `cron:` schedule — the stop condition hasn't tripped, so the project still wakes itself up |
| grey | nothing special |

A project's own border shows one of those at a time, and they win in that order:
**blue archive > green cron > grey**. Blue beats green because a cleaned-up project is
effectively finished even if a schedule is still registered against it — so a
project that is both loses its green border until it's archived.

The **selected** card — where the cursor is — gets a second pink border drawn
*around* its own, rather than recolouring it:

```
╭────────────────────────────╮   ← pink: this is the selected card
│╭──────────────────────────╮│   ← blue/green/grey: what the project is
││ weather-tui              ││
│╰──────────────────────────╯│
╰────────────────────────────╯
```

That way the durable state colour stays readable while the cursor sits on the
card. Every card reserves the ring's two rows and columns whether or not it is
selected, so moving the cursor never reflows the gallery.

The green border tracks the same stop condition the daemon unschedules on
(`cron_until` / `cron_max_runs` vs. `cron_runs`, see
[Example `project.yaml`](#example-projectyaml)), so it clears itself on the
gallery's next refresh once a schedule expires — no file edit needed.
