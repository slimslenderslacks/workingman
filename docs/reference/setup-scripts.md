# Setup scripts reference

The environment variables and flags read or passed by `start.sh`
(`workingman-start`), `start-okta.sh`/`start-personal.sh`
(`workingman-start-okta`/`workingman-start-personal`), the `acp-wrapper`
binary and `sbx-create.sh` (`workingman-sbx-create`). For how to use the
scripts, see [how-to/setup.md](../how-to/setup.md).

## Installed command names

`brew install slimslenderslacks/tap/workingman` installs everything below;
the same scripts also run from a source checkout under their file names
(`./start.sh` etc.). The formula keeps the scripts under their own names in
`libexec` and links them into `bin` with `workingman-` names. It installs the
binaries into `bin` under their own names:

| Command in `bin` (on PATH) | Installed as |
| --- | --- |
| workingman-start | libexec/start.sh |
| workingman-start-okta | libexec/start-okta.sh |
| workingman-start-personal | libexec/start-personal.sh |
| workingman-check-signing | libexec/check-signing.sh |
| workingman-check-ca | libexec/check-ca.sh |
| workingman-sbx-create | libexec/sbx-create.sh |
| workingman-sbx-rm | libexec/sbx-rm.sh |
| — | libexec/ssh-agent-helper.sh (sourced by start-okta.sh / start-personal.sh, not run) |
| orch, acp-wrapper, op-read, post-office | bin (the binaries themselves) |
| — | share/workingman/examples (example `project.yaml` and `tasks/`) |
| — | share/workingman/com.workingman.post-office.plist (the checkout's launchd agent, for reference; `brew services` replaces it) |

`$(brew --prefix)/share/workingman` is the formula's share directory, so the
example project is at `$(brew --prefix)/share/workingman/examples/project.yaml`.

How the scripts find what they need:

- Each script resolves its own directory (`HERE`) through symlinks (a portable
  loop, since macOS has no `readlink -f`), so a `bin` link still finds its
  siblings in `libexec`. start-okta.sh and start-personal.sh source
  `ssh-agent-helper.sh` and exec `start.sh`, start.sh runs `check-signing.sh`,
  and check-ca.sh reads the CA install script from `sbx-create.sh`.
- start.sh runs `go build` for orch, acp-wrapper and op-read only in a source
  checkout (`go.mod` and `cmd/` next to it) with go on PATH. A checkout
  without go warns and uses the prebuilt binaries. An installed copy never
  builds and never warns.
- Binaries: `ORCH_BIN` / `ORCH_ACP_WRAPPER` / `ORCH_OP_READ` if set, else
  `$HERE/<name>` if executable (a checkout's build output), else `<name>` on
  PATH (Homebrew's `bin`). start.sh exits with an error if orch or acp-wrapper
  is not found.
- The scripts read nothing else from the checkout. `launchd/` and
  `~/.local/bin` are used only by `task post-office:install`. `examples/` is
  only referenced by docs, which point at the installed copy in
  `$(brew --prefix)/share/workingman/examples`.
- check-signing.sh finds the running start.sh's ssh-agent by matching
  `start.sh` or `workingman-start` in the process list, and the identities it
  should hold from the `default.pub` / `atko.pub` files beside its socket (see
  [Agent identities](#agent-identities-and-public-key-files)). It checks that
  each one is in the private agent and in the agent sandboxes see, and warns
  when there is no atko identity.

post-office runs as the formula's service: `brew services start workingman`
runs `post-office serve --listen 127.0.0.1:7077` at login, restarts it if it
exits, and logs to `$(brew --prefix)/var/log/workingman/post-office.log`. In
a source checkout, the Taskfile's `post-office:install` (which copies
post-office to `~/.local/bin` and loads `launchd/com.workingman.post-office.plist`)
does the same with a launchd agent; use one or the other. post-office uses only `HOME`
(for `~/.workingman/...`). It does not depend on the working directory, PATH
or `~/.local/bin`. It does need the token from a one-time `post-office setup`:
without one, serve refuses to start.

## start.sh

Starts `orch daemon` in the background and returns once it prints its startup
line. After the setup (build in a checkout, sandboxd restart, gateway wait) it
re-runs itself under `nohup` as a detached supervisor, which runs `orch daemon`
in the foreground, owns the private ssh-agent, and kills it when the daemon
exits. A second start is refused while a supervisor is running, before
sandboxd is touched.

| Argument | Description |
| --- | --- |
| --stop | SIGTERM the supervisor (pid in `~/.workingman/start.pid`), which stops the daemon and then the private agent; waits up to ORCH_STOP_WAIT. Needs no agent. |
| --check-agent | verify the ssh agent, print its socket and exit (no build, no sbx restart, no orch) |
| anything else | passed to `orch daemon` after the defaults below (last value of a flag wins) |

| File | Contents |
| --- | --- |
| ~/.workingman/start.pid | supervisor pid; removed when it exits |
| ~/orch/start.log | supervisor and daemon stderr for the current run (previous run: start.log.prev) |
| ~/orch/daemon.log | the daemon's log (beside --audit-log) |

Environment variables:

| Variable | Description / default |
| --- | --- |
| CHECK_AGENT | verify the ssh agent, print its socket and exit (`--check-agent`) |
| AGENT_DIR | ssh agent socket dir; set from ORCH_AGENT_DIR, removed when the supervisor exits (or the launcher, if it fails before handing over) only if handed over |
| AGENT_PID | ssh agent pid; set from ORCH_AGENT_PID, killed likewise only if handed over |
| ORCH_AGENT_PID / ORCH_AGENT_DIR | exported by start-okta.sh / start-personal.sh to hand start.sh ownership of the private agent they started; absent for an agent you supply yourself |
| ORCH_PID | orch daemon pid (in the supervisor) |
| ORCH_START_WAIT | seconds the launcher waits for the daemon's startup line; default 60 |
| ORCH_STOP_WAIT | seconds `--stop` waits for the supervisor to exit; default 60 |
| _WORKINGMAN_SUPERVISE | internal: set to 1 by the launcher for the supervisor run; never set it yourself |
| ORCH_BIN | orch binary; default `$HERE/orch` if executable, else `orch` on PATH |
| ORCH_ACP_WRAPPER | acp-wrapper binary passed as `--acp-wrapper`; default `$HERE/acp-wrapper` if executable, else `acp-wrapper` on PATH |
| SSH_AUTH_SOCK | required: socket of a running ssh-agent holding the signing keys (exported by start-okta.sh / start-personal.sh); sandboxd is bound to it |
| ORCH_SSH_DEFAULT_PUB / ORCH_SSH_ATKO_PUB | exported by start-okta.sh / start-personal.sh (see [Agent identities](#agent-identities-and-public-key-files)); start.sh passes them on to orch daemon unchanged |
| ACP_IMAGE | slimslenderslacks/claude-code-acp:0.90.0 (pulled from Docker Hub on first use; `""` with no ACP_KIT turns ACP off) |
| ACP_KIT | unset (none). Optional sbx kit layered onto every sandbox; the image does not need one |
| WORKINGMAN_MCP_GATEWAY_URL | http://localhost:3333 |
| WORKINGMAN_MCP_GATEWAY_SERVERS | github |
| WORKINGMAN_EXTRA_CA_CERTS | unset (off). PEM bundle of extra CAs every sandbox must trust, for a laptop whose VPN does TLS inspection; read by orch itself (`--extra-ca-certs`), so start.sh passes no flag and only echoes it. See [docs/explanation/sandbox-custom-ca.md](../explanation/sandbox-custom-ca.md) |

### orch flags passed by start.sh

start.sh runs `orch daemon` (the TUI attaches with `orch tui`, the web GUI with `orch gui`) with:

| Flag | Value |
| --- | --- |
| --api | loopback (API and web GUI on 127.0.0.1:7078) |
| --concierge-dir-root | ~/Desktop, ~/dev, ~/Documents |
| --root | ~/orch |
| --audit-log | ~/orch/audit.log |
| --acp-image | ACP_IMAGE |
| --acp-kit | ACP_KIT (empty by default) |
| --acp-wrapper | ORCH_ACP_WRAPPER |
| --extra-ca-certs | not passed; defaults to `$WORKINGMAN_EXTRA_CA_CERTS` (empty = off). Validated at startup: orch exits if the file is unreadable or holds no PEM certificate, and warns (subject + notAfter) about expired ones. Under launchd, pass it as a daemon flag: `orch service install --root ~/orch -- --extra-ca-certs ~/.workingman/extra-ca.pem` |

## start-okta.sh and start-personal.sh

Wrappers that start the private ssh-agent, load its two signing keys from
1Password with `op-read` (shared logic in `ssh-agent-helper.sh`), export
`SSH_AUTH_SOCK` and the public-key paths, and `exec start.sh` with their
arguments, handing it the agent; the agent
then lives until the background daemon stops. They are the only 1Password
dependency in workingman. start-okta.sh also sets WORKINGMAN_EXTRA_CA_CERTS.

Environment variables:

| Variable | Description / default |
| --- | --- |
| ORCH_SSH_KEY_REF | op:// reference to the openssh-format **default** key, for every repo outside the atko\* orgs (e.g. slimslenderslacks); required, startup aborts if it cannot be loaded. Default below (must be in a vault the service account can read — never Personal) |
| ORCH_SSH_ATKO_KEY_REF | op:// reference to the openssh-format **atko** key, for repos in the atko\* (Okta) orgs: the private half of `~/.ssh/github-okta.pub`. Optional: if it cannot be loaded startup prints a warning and continues with the default key only. `none` skips it without the warning. Default below |
| ORCH_OP_READ | op-read binary that resolves the two refs; default `$HERE/op-read` if executable, else `op-read` on PATH |
| OP_SERVICE_ACCOUNT_TOKEN | 1Password service account token; when unset, read from the macOS keychain |
| OP_SA_KEYCHAIN_SERVICE / OP_SA_KEYCHAIN_ACCOUNT / OP_SA_KEYCHAIN | keychain item holding the token; default service `workingman:service_account`, account `jim.clark`, default keychain search list |

Defaults:

| Script | ORCH_SSH_KEY_REF | ORCH_SSH_ATKO_KEY_REF |
| --- | --- | --- |
| start-okta.sh | `op://workingman/SSH github/private key?ssh-format=openssh` | `op://workingman/SSH github okta/private key?ssh-format=openssh` |
| start-personal.sh | `op://workingman-personal/SSH github/private key?ssh-format=openssh` | `op://workingman-personal/SSH github okta/private key?ssh-format=openssh` |

op-read runs once per identity, and each key flows op-read → pipe → `ssh-add -`:
a private key never touches a file, argv or stdout.

### Agent identities and public-key files

The private agent holds up to two identities. These files and variables are
the contract that orch (push transport, commit signing) relies on:

| Identity | Loaded from | Public key file | Exported as | If missing |
| --- | --- | --- | --- | --- |
| default | ORCH_SSH_KEY_REF | `<agent dir>/default.pub` | ORCH_SSH_DEFAULT_PUB | startup aborts |
| atko | ORCH_SSH_ATKO_KEY_REF | `<agent dir>/atko.pub` | ORCH_SSH_ATKO_PUB | warning; file absent and variable unset, so atko\* repos fail to sign |

- `<agent dir>` is the directory of SSH_AUTH_SOCK (`$TMPDIR/orch-ssh.XXXXXX`,
  mode 0700), so anything that knows the socket finds the files. They are
  removed with the agent when the daemon stops.
- Each file is mode 0600 and holds exactly one `ssh-add -L` line
  (`<type> <base64> <comment>`), usable as `user.signingkey` or as ssh's
  `IdentityFile` with `IdentitiesOnly=yes`.
- Which key is which is fixed by the ref it was loaded from: the helper diffs
  the agent's key list before and after each `ssh-add`. Agent listing order
  plays no part, so never pick "the first key in the agent".
- Inherited ORCH_SSH_DEFAULT_PUB / ORCH_SSH_ATKO_PUB values are cleared
  before loading, so a set variable always names a key that is in this agent.
- A failed atko load (op-read error, or the same key as the default) is a
  warning rather than an error so that personal-only setups, which have no
  atko key, keep working. Set ORCH_SSH_ATKO_KEY_REF=none to say so explicitly.

## acp-wrapper

acp-wrapper runs one sandboxed Claude Code agent and exposes it over ACP. It creates the sbx sandbox from the prebuilt ACP image, mints a per-sandbox MCP gateway, runs the image's `claude-acp-client` inside the sandbox, and serves `<sessions-root>/<session-id>/agent.sock`, fanning the agent's ACP stdio out to every connected client. When the agent exits it removes the sandbox and deletes the gateway.

The orch daemon never talks to a sandbox directly: for each agent session (planning, task, commit, the wolf, the workingman agent) it writes a `starting` session.json and execs a fresh acp-wrapper with the args below (`Runner.acpWrapperCommand`). One-shot stages get `--exit-when-empty` so the wrapper exits when its last client (the daemon's primer, or an attached TUI) disconnects and the next stage dispatches; conversational sessions get `--persistent`. The daemon's primer, its channel router and any attached TUI (through the daemon's session relay) then attach to `agent.sock`.

| Flag | Description |
| --- | --- |
| --session-id | unique session id; names the session dir and (by default) the sandbox (required) |
| --sessions-root | root dir for per-session dirs (default ~/.workingman/sessions) |
| --sandbox | sbx sandbox name (default acp-&lt;session-id&gt;) |
| --template | prebuilt image for `sbx create -t` (orch passes ACP_IMAGE); it carries `claude-acp-client` |
| --kit | optional sbx kit dir or published ref layered onto the sandbox; required only without --template |
| --extra-ca-certs | PEM bundle of extra CAs the sandbox must trust; re-validated on every launch (orch passes it only when `--extra-ca-certs` / `WORKINGMAN_EXTRA_CA_CERTS` is set) |
| --sbx | path to the sbx binary (default: sbx on PATH) |
| --workspace | host path to mount; first is the agent cwd and must be writable; `:ro` suffix for read-only (repeatable) |
| --exit-when-empty | exit once the last client disconnects (one-shot stages) |
| --persistent | keep running across client disconnects (wolf, workingman agent) |
| --unblock-grace | with --persistent: end once the project has been unblocked this long |
| --idle-timeout | with --persistent: end after this long with no ACP traffic |
| --task-path | task YAML; final status decides whether to keep the sandbox |
| --project-path | project.yaml, recorded in session.json for daemon reconciliation |
| --kind | agent kind, recorded in session.json |
| --save-sandbox | keep the sandbox when the agent exits |
| --model | model alias or id, set as ANTHROPIC_MODEL in the sandbox |
| --mcp-gateway-url | host MCP gateway base URL; with --mcp-server, mints a per-sandbox gateway and sets MCP_URL |
| --mcp-server | catalog server to request from the gateway (repeatable) |
| --mcp-dynamic | dynamic gateway that also serves mcp-find / mcp-add |
| --mcp-gateway-state | dir recording each sandbox's gateway (default &lt;sessions-root&gt;/../gateways) |
| --policy | sbx policy rule `allow:network:<resource>` style, applied after create (repeatable) |
| --signing-orgs | comma-separated org globs (case-insensitive) whose repos sign with the agent's atko identity; orch passes its `--ssh-ocm-orgs` (default `atko*`) |
| --signing-repo | `<org>/<name>=<git dir>` of a project repo the agent commits in, from project.yaml (repeatable); its org picks its signing key. None: the default identity. See [how-to/ssh-signing.md § Inside the sandbox](../how-to/ssh-signing.md#inside-the-sandbox) |
| --static-mcp | deprecated, ignored |

## sbx-create.sh

sbx `create` and `run` start with this environment

| Variable | Description |
| --- | --- |
| MCP_URL | URL of this sandbox's MCP gateway (localhost rewritten to host.docker.internal) |
| ANTHROPIC_DEFAULT_OPUS_MODEL | model Claude Code uses for the opus alias (`claude-opus-5-5[1m]`) |
| ANTHROPIC_DEFAULT_SONNET_MODEL | model Claude Code uses for the sonnet alias (`claude-sonnet-5-5[1m]`) |
| ANTHROPIC_DEFAULT_HAIKU_MODEL | model Claude Code uses for the haiku alias (`claude-haiku-5-5`) |
| CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC | turn off non-essential network traffic (telemetry, error reporting, auto-updates) |
| CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS | stop sending experimental beta headers to the API |
