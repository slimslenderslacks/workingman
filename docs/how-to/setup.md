# Setup

Three scripts drive the local setup. `brew install slimslenderslacks/tap/workingman`
puts them on PATH (see the [Quick start](../../README.md#quick-start)):

* [workingman-service](#servicesh) (service.sh) — the Homebrew service (`brew services start workingman`): start post-office and the private ssh-agent, check prerequisites (binaries, sbx daemon, signing) and run the orch daemon in the foreground.
* [workingman-sbx-create](#sbx-createsh) (sbx-create.sh) — create an MCP gateway, configure secrets and network policy, then create and run a sandbox.
* [workingman-sbx-rm](#sbx-rmsh) (sbx-rm.sh) — delete the sandbox's gateway and remove the sandbox.
The variables and flags each script reads or passes, and how the installed
names map to the scripts, are listed in
[reference/setup-scripts.md](../reference/setup-scripts.md).
In a source checkout the same scripts run as `scripts/service.sh` etc.

Run `orch setup` once first. It prepares `~/.workingman`: `extra-ca.pem` from the
macOS keychain when the VPN's root CA is there ([custom-ca.md](custom-ca.md)), the
orch API token (as `orch api token`) and the post-office token (as `post-office setup`).
It then copies the post-office token into the 1Password vault the MCP gateway uses
(`--vault`, default `$OP_VAULT`, else `workingman`) as `mcp/post-office/post_office_token`,
authenticating as the service account `codemode-setup` created
([mcp-gateway.md](mcp-gateway.md)). Its `vault` line says what happened: `copied` (the
vault had no token), `in sync` (nothing written), or `updated, restarted post-office`
(the vault held a different token, e.g. after `post-office setup --rotate`, so it is
replaced and the `brew services` workingman job, which runs post-office, is restarted
to match, the daemon with it). A vault error fails the step and the
command exits non-zero; `--no-vault` skips it.
It is idempotent and keeps whatever already exists, so re-running it is how the
vault copy is refreshed; everything else in `~/.workingman` is runtime state the
daemon recreates.

### daemon.yaml

The daemon runs under launchd (`brew services start workingman`), which has no
login shell and no inline environment, so the per-laptop settings that used to
differ between `workingman-start-okta` and `workingman-start-personal` live in
`~/.workingman/daemon.yaml` (beside `extra-ca.pem`; the directory is the parent of
`--sessions-root`). `orch setup` writes it, mode 0600:

```yaml
ssh_key_ref: op://workingman/SSH github/private key?ssh-format=openssh
ssh_atko_key_ref: op://workingman/SSH github okta/private key?ssh-format=openssh   # or: none
extra_ca_certs: /Users/me/.workingman/extra-ca.pem
github_repos: [owner/name, owner/other]   # optional, see below
```

* `--ssh-key-ref op://vault/item/[section/]field` sets `ssh_key_ref`, the default signing key
  (`ORCH_SSH_KEY_REF`). On a personal laptop that is
  `op://workingman-personal/SSH github/private key?ssh-format=openssh`.
* `--ssh-atko-key-ref op://...|none` sets `ssh_atko_key_ref`, the key for the atko\* orgs
  (`ORCH_SSH_ATKO_KEY_REF`); `none` skips it.
* `extra_ca_certs` is not a flag: it is the `extra-ca.pem` path when that step wrote or
  kept a usable bundle, and is cleared by `--no-ca` or when there is no bundle. A failed
  CA step leaves it as it was.

* `--github-repos owner/name,owner/name` sets `github_repos`, the repositories the
  github-issue agent tracks (see below); an empty value clears the list.

The references are only copied: setup checks their `op://` shape, not that 1Password
has the item. They are references, never key material, so nothing in the file is
secret. Re-running setup without the flags keeps the recorded references; with them,
replaces them. The `daemon.yaml` line in the summary prints the resulting values. A file
setup cannot read (bad YAML, unknown key, malformed value) fails that step and is left
for you to fix or remove.

Scripts must not parse the YAML. `orch setup --print-env` prints the file as shell
exports and does nothing else; service.sh runs

```sh
eval "$(orch setup --print-env)"
```

Output is one `export NAME='value'` line per set field, single-quoted for POSIX sh:
`ORCH_SSH_KEY_REF`, `ORCH_SSH_ATKO_KEY_REF`, `WORKINGMAN_EXTRA_CA_CERTS`,
`WORKINGMAN_GITHUB_REPOS`. Unset fields
print nothing, so the script's own defaults or errors apply. With no `daemon.yaml` it
prints nothing (a note on stderr) and exits 0; an invalid file exits 1 with nothing on
stdout. `--print-env` accepts only `--sessions-root` beside it.

### Tracked GitHub repositories (github-issue agent)

`github_repos` lists the repositories whose new issues become projects. When it
is non-empty, agents run over ACP and an MCP gateway is configured
(`--mcp-gateway-url`), the daemon supervises the always-on
[github-issue agent](../reference/agents.md#12-github-issue-agent): every 10
minutes it looks for new issues in those repos and, for each, creates
`<first --root>/<repo>-issue-<n>/project.md` quoting the issue, which the
project and planning agents then turn into tasks. Entries must be `owner/name`
with no duplicates. `orch daemon --github-repos` defaults to
`WORKINGMAN_GITHUB_REPOS`; `--github-issue-agent=auto|on|off` overrides the
automatic choice (`on` without repos or ACP is a startup error). The issues
already open when it first runs are recorded, not turned into projects.

On a laptop whose VPN inspects TLS, also see [Use a custom CA (VPN / TLS inspection)](custom-ca.md) and `workingman-check-ca`.

## service.sh

`brew services start workingman` runs `workingman-service` under launchd
(KeepAlive) at login and whenever it exits; `brew services stop workingman`
stops it and `brew services restart workingman` restarts it
([run-as-service.md](run-as-service.md)). It runs in the foreground and owns
post-office, the private ssh-agent and `orch daemon`, which it runs with
`--api=loopback`: attach with `orch tui`, and the web GUI is served on
`127.0.0.1:7078` (open it with `orch gui-login`). In a checkout, run `scripts/service.sh`
in a terminal instead; it rebuilds the binaries first and Ctrl-C stops it.
Its arguments are passed to
`orch daemon` after the defaults, and the last value of a flag wins: `scripts/service.sh
--api=unix` serves the API on `~/.workingman/api.sock` instead (no web GUI; `--api=off`
would leave nothing able to attach), and `scripts/service.sh --api-listen 127.0.0.1:0` picks a free port
(recorded in `~/.workingman/api.json`, where `orch gui-login` finds it). Repeatable
flags such as `--root` add to the defaults rather than replace them.
`workingman-service --check-agent` reads daemon.yaml, loads the keys into a
private agent, prints its status, tears it down and does not start orch.
Output goes to `$(brew --prefix)/var/log/workingman/workingman.log`, the
daemon's log to `~/orch/daemon.log`.

Its environment variables and the orch flags it passes are in
[reference/setup-scripts.md § service.sh](../reference/setup-scripts.md#servicesh).

### checks

* orch, acp-wrapper, op-read and post-office are found (on PATH when installed with Homebrew; rebuilt first when run from a source checkout with go)
* start a private ssh agent.sock on the host, loaded with the keys daemon.yaml names, for commit signing and the daemon's non-atko pushes and clones
* make sure we have an sbx binary on the path, and restart the sbx daemon bound to that agent
* `workingman-check-signing` (check-signing.sh) probes that we can sign something from within a sandbox (and that github will accept it), and also that we can reach and auth github.com

### setup deps

The full signing-key setup is in [ssh-signing.md](ssh-signing.md).

* what keys should be added to an ssh agent?
    * we use /tmp/orch-ssh.XXXXXX/agent.sock
    * two identities: the default key (`ORCH_SSH_KEY_REF`, required) and the atko key for the atko\* orgs (`ORCH_SSH_ATKO_KEY_REF`, optional; without it atko\* repos cannot be signed). Each is loaded by `op-read "<ref>" | ssh-add -`: op-read resolves the op:// reference with the 1Password Go SDK as a service account (no `op` CLI, no signin). Their public halves go to `default.pub` / `atko.pub` beside the socket ([setup-scripts.md](../reference/setup-scripts.md#agent-identities-and-public-key-files))
    * sandboxes sign with the identity for the repo's org. The daemon pushes and clones non-atko repos through this agent, pinned to `default.pub`, so the default key must be authorised on GitHub for those repos
    * atko\* repos are pushed and cloned with `/usr/local/bin/ocm handler ssh` (`--ssh-ocm-bin`), never the agent, so ocm must be installed and logged in on the host. There is no fallback either way; see [ssh-agent.md](../explanation/ssh-agent.md#which-credential-a-host-push--clone-uses)
    * the service account token is `OP_SERVICE_ACCOUNT_TOKEN`, else the macOS keychain; `codemode-setup` stores it, or seed it with `printf 'add-generic-password -U -a jim.clark -s workingman:service_account -w %s\n' "$(pbpaste)" | security -i` (token on the clipboard)
    * the key item must be in a shared vault granted to the service account (service accounts cannot read Personal)

## sbx-create.sh

This is an interactive version of what acp-wrapper does per session: same gateway, policy and env setup, but `sbx run` attaches the sandbox to your pty instead of serving it over an ACP socket.

```
workingman-sbx-create --name t1 [--servers github,gmail] [--no-run] [workspace...]
workingman-sbx-rm --name t1
```

`workingman-sbx-create` POSTs a dynamic sub-gateway (default servers: `github`;
`--static` for one without `mcp-find`/`mcp-add`), creates the
sandbox with `-e MCP_URL=http://host.docker.internal:<port>/gateways/<id>`
from the `slimslenderslacks/claude-code-acp:0.90.0` template (`--image`,
default `$ACP_IMAGE`; see [sandbox-image.md](sandbox-image.md)), allows the gateway port in its network policy,
installs the extra CA when `--extra-ca-certs` (default
`$WORKINGMAN_EXTRA_CA_CERTS`) is set, records the gateway in
`~/.workingman/gateways/<name>.json` (the record the daemon uses), and attaches
with `sbx run` unless `--no-run`. Workspaces default to the current directory.
If any step fails, the gateway is DELETEd. The gateway is
`$WORKINGMAN_MCP_GATEWAY_URL`, else `http://localhost:3333` (`--gateway-url`).

A sandbox only sees the servers its own sub-gateway was created over. If it
shows `<server>-authorize` for a server that `gateway authorize` reports as
authorized, check that the sandbox's gateway includes that server (and, since
codemode keeps gateways in memory only, that it was created after
the gateway's last restart); otherwise recreate it with `workingman-sbx-rm` +
`workingman-sbx-create`.

The TUI's `:session` command follows the same protocol (`runner.ensureSessionSandbox`) for the `session-<work-stream>` sandbox rooted at the work stream's workspace, except that its gateway is dynamic with no servers preselected (`{"servers": [], "dynamic": true}`).

Orchestrate three things:

* curl the $GATEWAY_URL to create a gateway
   * trap all failures with a gateway delete
* `sbx secret ls ...` and `sbx policy allow network ...`
* `sbx create ...`
* with `--extra-ca-certs PEM` (default `$WORKINGMAN_EXTRA_CA_CERTS`): `sbx exec <name> -- sh -c <script> sh <base64 PEM>`, the daemon's idempotent CA install (the heredoc is byte-identical to `sbx.ExtraCAScript`, checked by a Go test)
* `sbx run ...`

The environment `sbx create` and `run` start with is in
[reference/setup-scripts.md § sbx-create.sh](../reference/setup-scripts.md#sbx-createsh).

### checks

* does the sandbox already exist with these mounts? (`sbx ls --json`)
* do we have a custom_secret set for the llm gateway? (`sbx secret ls --json`; acp-wrapper fails the launch if it never answers, `:session` carries on without the gateway)
* both JSON calls go through `sbx.Client`: stdout only, `WARN:`/JSON log lines before or after the document skipped, retried up to 5 times with jittered backoff under the host-wide `~/.workingman/locks/sbx.lock` (held only while sbx runs); exhaustion names the command (`sbx ls --json failed after 5 attempts: ...`)
* explicitly allow host.docker.interal:3333 and localhost:3333 for this sandbox

## sbx-rm.sh

delete the gateway created for this sandbox and then `sbx rm`

`workingman-sbx-rm` removes the sandbox and DELETEs its gateway, from that record or,
without one, from the sandbox's `MCP_URL`. A gateway that is already gone is
not an error.
