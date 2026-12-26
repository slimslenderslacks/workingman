# Setup scripts reference

The environment variables and flags read or passed by `service.sh`
(`workingman-service`, the daemon's launchd service), the `acp-wrapper`
binary and `sbx-create.sh` (`workingman-sbx-create`). For how to use them,
see [how-to/setup.md](../how-to/setup.md) and
[how-to/run-as-service.md](../how-to/run-as-service.md).

## Installed command names

`brew install slimslenderslacks/tap/workingman` installs everything below;
the same scripts also run from a source checkout under their file names in
`scripts/` (`scripts/service.sh` etc.). The formula keeps the scripts under their own names in
`libexec` and links them into `bin` with `workingman-` names. It installs the
binaries into `bin` under their own names:

| Command in `bin` (on PATH) | Installed as |
| --- | --- |
| workingman-service | libexec/service.sh (the formula's `service do` entrypoint: `brew services start workingman`) |
| workingman-check-signing | libexec/check-signing.sh |
| workingman-check-ca | libexec/check-ca.sh |
| workingman-sbx-create | libexec/sbx-create.sh |
| workingman-sbx-rm | libexec/sbx-rm.sh |
| — | libexec/ssh-agent-helper.sh (sourced by service.sh, not run) |
| orch, acp-wrapper, op-read, post-office | bin (the binaries themselves) |
| — | share/workingman/examples (example `project.yaml` and `tasks/`) |

`$(brew --prefix)/share/workingman` is the formula's share directory, so the
example project is at `$(brew --prefix)/share/workingman/examples/project.yaml`.

`workingman-start`, `workingman-start-okta` and `workingman-start-personal`
(start.sh, start-okta.sh, start-personal.sh) are gone: what differed between
the okta and personal scripts (the key references, the extra CA) is now
`~/.workingman/daemon.yaml`, written by `orch setup`
([how-to/setup.md § daemon.yaml](../how-to/setup.md#daemonyaml)), and
`brew services` replaces start.sh's background supervisor.

How the scripts find what they need:

- Each script resolves its own directory (`HERE`) through symlinks (a portable
  loop, since macOS has no `readlink -f`), so a `bin` link still finds its
  siblings in `libexec`. service.sh sources `ssh-agent-helper.sh` and runs
  `check-signing.sh`, and check-ca.sh reads the CA install script from
  `sbx-create.sh`.
- service.sh runs `go build` for orch, acp-wrapper, op-read and post-office
  only in a source checkout (`go.mod` and `cmd/` one level up, i.e. it runs
  as `scripts/service.sh`) with go on PATH, and builds into the checkout's `bin/`.
  A checkout without go warns and uses the prebuilt binaries. An installed
  copy never builds and never warns.
- Binaries: `ORCH_BIN` / `ORCH_ACP_WRAPPER` / `ORCH_POST_OFFICE` /
  `ORCH_OP_READ` if set, else `<dir>/<name>` if executable, where `<dir>` is
  the checkout's `bin/` (the build output) in a checkout and `HERE` otherwise
  (Homebrew's `libexec`), else `<name>` on PATH (Homebrew's `bin`). service.sh exits with an
  error if one is not found.
- The scripts read nothing else from the checkout. `examples/` is only
  referenced by docs, which point at the installed copy in
  `$(brew --prefix)/share/workingman/examples`.
- check-signing.sh takes the private agent's socket from its own
  `SSH_AUTH_SOCK`, else from the environment of the running `orch daemon`
  process, and the identities it should hold from the `default.pub` /
  `atko.pub` files beside its socket (see
  [Agent identities](#agent-identities-and-public-key-files)). It checks that
  each one is in the private agent and in the agent sandboxes see, and warns
  when there is no atko identity.

## service.sh

One foreground process that owns the private ssh-agent, post-office and
`orch daemon` until it gets SIGTERM. `brew services start workingman` runs it
under launchd (job `sh.brew.workingman`, `homebrew.mxcl.workingman` with older Homebrew; KeepAlive); in a checkout, run
`scripts/service.sh` in a terminal and stop it with Ctrl-C. In order it:

1. replaces a workingman that is already running, before sandboxd is touched: stops the brew service (`brew services stop workingman`, unless this run is that job), another service.sh (`~/.workingman/service.pid`; SIGTERM, then SIGKILL after ORCH_STOP_WAIT seconds, default 60), and any leftover `orch daemon` (with its retired start.sh supervisor) or `post-office serve` on 127.0.0.1:7077;
2. in a source checkout, rebuilds the four binaries;
3. starts `post-office serve --listen 127.0.0.1:7077`, first, because the MCP gateway attaches post-office while it starts up;
4. reads the launch config with `eval "$(orch setup --print-env)"`: ORCH_SSH_KEY_REF, ORCH_SSH_ATKO_KEY_REF and WORKINGMAN_EXTRA_CA_CERTS from `~/.workingman/daemon.yaml`. A variable already set in the environment wins over the file;
5. starts the private ssh-agent and loads the keys with op-read ([below](#private-ssh-agent-ssh-agent-helpersh)), exporting SSH_AUTH_SOCK and ORCH_SSH_DEFAULT_PUB / ORCH_SSH_ATKO_PUB;
6. restarts sandboxd bound to that agent (`sbx daemon stop`, `sbx daemon start -d`), runs `check-signing.sh --yes`, and waits for the MCP gateway;
7. runs `orch daemon` with the flags [below](#orch-flags-passed-by-servicesh) and supervises both children.

What happens when something exits:

| Event | What service.sh does |
| --- | --- |
| orch daemon exits (crash, or any exit it did not ask for) | stops post-office and the agent, exits with the daemon's status (1 if that was 0). launchd restarts the whole job after its throttle interval, so the new daemon gets a fresh agent, a sandboxd bound to it and a checked gateway, as on a first start |
| post-office exits | restarts only post-office, after ORCH_SERVICE_PO_DELAY seconds (default 5), doubling up to 300 while it keeps failing and resetting once a run lasts 60s. The daemon, the agent and sandboxd are left alone (restarting sandboxd stops every sandbox) |
| SIGTERM or SIGINT (`brew services stop workingman`, Ctrl-C) | SIGTERMs orch daemon, then post-office, waits for both, kills the agent and removes its socket dir, exits 0. ACP sessions keep running, as on any daemon shutdown |
| a setup step fails | stops what it started (post-office, the agent), exits non-zero; under launchd the job is retried after the throttle interval |

`launchctl kickstart -k` of that job (what `post-office setup --rotate` and
`orch setup` do after a token change) therefore restarts the daemon and the agent along with post-office.

| Argument | Description |
| --- | --- |
| --check-agent | read the launch config, start the private agent and load the keys, print its socket and pid, tear it down and exit (no build, no post-office, no sbx restart, no orch daemon) |
| anything else | passed to `orch daemon` after the defaults below (last value of a flag wins) |

| File | Contents |
| --- | --- |
| ~/.workingman/daemon.yaml | the launch config (`orch setup`); read, never written |
| ~/.workingman/service.pid | service.sh's pid; removed when it exits |
| $(brew --prefix)/var/log/workingman/workingman.log | service.sh, post-office and orch daemon stdout/stderr under brew services (in a checkout: the terminal) |
| ~/orch/daemon.log | the daemon's log (beside --audit-log) |

Environment variables (under launchd there is no login shell, so only the
formula's PATH and launchd's defaults such as HOME are set; the rest take
their defaults):

| Variable | Description / default |
| --- | --- |
| PATH | the plist's (Homebrew's `std_service_path_env`); service.sh appends `/opt/homebrew/bin`, `/usr/local/bin`, `~/.docker/bin`, `~/.local/bin` and the system directories that exist and are missing, for sbx, ocm, ssh-agent and curl |
| ORCH_SSH_KEY_REF / ORCH_SSH_ATKO_KEY_REF | override daemon.yaml's `ssh_key_ref` / `ssh_atko_key_ref` (see [ssh-agent-helper.sh](#private-ssh-agent-ssh-agent-helpersh)). No `ssh_key_ref` anywhere is an error pointing at `orch setup --ssh-key-ref`; no atko ref means `none` |
| WORKINGMAN_EXTRA_CA_CERTS | overrides daemon.yaml's `extra_ca_certs`. PEM bundle of extra CAs every sandbox must trust, for a laptop whose VPN does TLS inspection; read by orch itself (`--extra-ca-certs`), so service.sh passes no flag. See [docs/explanation/sandbox-custom-ca.md](../explanation/sandbox-custom-ca.md) |
| ORCH_BIN / ORCH_ACP_WRAPPER / ORCH_POST_OFFICE | orch, acp-wrapper (passed as `--acp-wrapper`) and post-office binaries; default `<checkout>/bin/<name>` in a checkout or `$HERE/<name>` in an installed copy, if executable, else `<name>` on PATH |
| ORCH_SERVICE_PO_DELAY | first post-office restart delay in seconds; default 5 |
| ORCH_SKIP_AGENT_CHECK | 1 skips the check-signing.sh step |
| ACP_IMAGE | slimslenderslacks/claude-code-acp:0.90.0 (pulled from Docker Hub on first use; `""` with no ACP_KIT turns ACP off) |
| ACP_KIT | unset (none). Optional sbx kit layered onto every sandbox; the image does not need one |
| WORKINGMAN_MCP_GATEWAY_URL | http://localhost:3333 (`""` turns the gateway off) |
| WORKINGMAN_MCP_GATEWAY_SERVERS | github |
| WORKINGMAN_MCP_GATEWAY_WAIT | seconds to wait for the gateway's `/healthz`; default 120, then a warning |
| WORKINGMAN_AGENT_MCP_DYNAMIC | 1 |

### orch flags passed by service.sh

service.sh runs `orch daemon` (the TUI attaches with `orch tui`, the web GUI with `orch gui-login`) with:

| Flag | Value |
| --- | --- |
| --api | loopback (API and web GUI on 127.0.0.1:7078) |
| --concierge-dir-root | ~/Desktop, ~/dev, ~/Documents |
| --root | ~/orch |
| --audit-log | ~/orch/audit.log |
| --acp-image | ACP_IMAGE |
| --acp-kit | ACP_KIT (empty by default) |
| --acp-wrapper | ORCH_ACP_WRAPPER |
| --extra-ca-certs | not passed; defaults to `$WORKINGMAN_EXTRA_CA_CERTS` (empty = off). Validated at startup: orch exits if the file is unreadable or holds no PEM certificate, and warns (subject + notAfter) about expired ones |
| --require-ac | not passed: the daemon runs on battery too. Pass it after `scripts/service.sh` to pause on battery ([run-as-service.md](../how-to/run-as-service.md#pause-on-battery---require-ac)) |

## Private ssh-agent (ssh-agent-helper.sh)

Sourced by service.sh: `start_private_agent` starts a private ssh-agent,
loads its two signing keys from 1Password with `op-read`, and exports
`SSH_AUTH_SOCK` and the public-key paths. The caller owns the agent: its
EXIT trap calls `_agent_cleanup`, which kills it and removes its socket dir,
so the agent lives exactly as long as service.sh. It is the only 1Password
dependency in workingman.

Environment variables:

| Variable | Description / default |
| --- | --- |
| ORCH_SSH_KEY_REF | op:// reference to the openssh-format **default** key, for every repo outside the atko\* orgs (e.g. slimslenderslacks); required, startup aborts if it cannot be loaded. From daemon.yaml's `ssh_key_ref` (must be in a vault the service account can read — never Personal) |
| ORCH_SSH_ATKO_KEY_REF | op:// reference to the openssh-format **atko** key, for repos in the atko\* (Okta) orgs: the private half of `~/.ssh/github-okta.pub`. Optional: if it cannot be loaded startup prints a warning and continues with the default key only. `none` (or unset) skips it without the warning. From daemon.yaml's `ssh_atko_key_ref` |
| ORCH_OP_READ | op-read binary that resolves the two refs; default `<checkout>/bin/op-read` in a checkout or `$HERE/op-read` in an installed copy, if executable, else `op-read` on PATH |
| OP_SERVICE_ACCOUNT_TOKEN | 1Password service account token; when unset (always, under launchd), read from the macOS keychain |
| OP_SA_KEYCHAIN_SERVICE / OP_SA_KEYCHAIN_ACCOUNT / OP_SA_KEYCHAIN | keychain item holding the token; default service `workingman:service_account`, account `jim.clark`, default keychain search list |

The references the start-okta / start-personal scripts used to default to are
now values you give `orch setup`:

| Laptop | `--ssh-key-ref` | `--ssh-atko-key-ref` |
| --- | --- | --- |
| Okta | `op://workingman/SSH github/private key?ssh-format=openssh` | `op://workingman/SSH github okta/private key?ssh-format=openssh` |
| personal | `op://workingman-personal/SSH github/private key?ssh-format=openssh` | `op://workingman-personal/SSH github okta/private key?ssh-format=openssh`, or `none` |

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
