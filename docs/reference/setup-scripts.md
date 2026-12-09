# Setup scripts reference

The environment variables and flags read or passed by `start.sh`, the
`start-okta.sh`/`start-personal.sh`, the `acp-wrapper` binary and `sbx-create.sh`. For how to use the scripts, see
[how-to/setup.md](../how-to/setup.md).

## start.sh

Environment variables:

| Variable | Description / default |
| --- | --- |
| CHECK_AGENT | verify the ssh agent, print its socket and exit (`--check-agent`) |
| AGENT_DIR | ssh agent socket dir; set from ORCH_AGENT_DIR, removed on exit only if handed over |
| AGENT_PID | ssh agent pid; set from ORCH_AGENT_PID, killed on exit only if handed over |
| ORCH_AGENT_PID / ORCH_AGENT_DIR | exported by start-okta.sh / start-personal.sh to hand start.sh ownership of the private agent they started; absent for an agent you supply yourself |
| ORCH_PID | orch daemon pid |
| SSH_AUTH_SOCK | required: socket of a running ssh-agent holding the signing key (exported by start-okta.sh / start-personal.sh); sandboxd is bound to it |
| ACP_IMAGE | slimslenderslacks/claude-code-acp:0.90.0 (pulled from Docker Hub on first use; `""` with no ACP_KIT turns ACP off) |
| ACP_KIT | unset (none). Optional sbx kit layered onto every sandbox; the image does not need one |
| WORKINGMAN_MCP_GATEWAY_URL | http://localhost:3333 |
| WORKINGMAN_MCP_GATEWAY_SERVERS | github |
| WORKINGMAN_EXTRA_CA_CERTS | unset (off). PEM bundle of extra CAs every sandbox must trust, for a laptop whose VPN does TLS inspection; read by orch itself (`--extra-ca-certs`), so start.sh passes no flag and only echoes it. See [docs/explanation/sandbox-custom-ca.md](../explanation/sandbox-custom-ca.md) |

### orch flags passed by start.sh

| Flag | Value |
| --- | --- |
| --root | ~/orch |
| --audit-log | ~/orch/audit.log |
| --acp-image | ACP_IMAGE |
| --acp-kit | ACP_KIT (empty by default) |
| --acp-wrapper | $HERE/acp-wrapper |
| --extra-ca-certs | not passed; defaults to `$WORKINGMAN_EXTRA_CA_CERTS` (empty = off). Validated at startup: orch exits if the file is unreadable or holds no PEM certificate, and warns (subject + notAfter) about expired ones. Under launchd, pass it as a daemon flag: `orch service install --root ~/orch -- --extra-ca-certs ~/.workingman/extra-ca.pem` |

## start-okta.sh and start-personal.sh

Wrappers that start the private ssh-agent, load the signing key from 1Password
with `op-read` (shared logic in `ssh-agent-helper.sh`), export `SSH_AUTH_SOCK`
and `exec start.sh` with their arguments. They are the only 1Password
dependency in workingman. start-okta.sh also sets WORKINGMAN_EXTRA_CA_CERTS.

Environment variables:

| Variable | Description / default |
| --- | --- |
| ORCH_SSH_KEY_REF | op:// reference to the openssh-format signing key; default `op://workingman/SSH github/private key?ssh-format=openssh` (must be in a vault the service account can read — never Personal) |
| ORCH_OP_READ | op-read binary that resolves ORCH_SSH_KEY_REF; default `$HERE/op-read` |
| OP_SERVICE_ACCOUNT_TOKEN | 1Password service account token; when unset, read from the macOS keychain |
| OP_SA_KEYCHAIN_SERVICE / OP_SA_KEYCHAIN_ACCOUNT / OP_SA_KEYCHAIN | keychain item holding the token; default service `workingman:service_account`, account `jim.clark`, default keychain search list |

Default ORCH_SSH_KEY_REF: start-okta.sh `op://workingman-okta/SSH github/private key?ssh-format=openssh`; start-personal.sh the same item in the `workingman-personal` vault.

## acp-wrapper

acp-wrapper runs one sandboxed Claude Code agent and exposes it over ACP. It creates the sbx sandbox from the prebuilt ACP image, mints a per-sandbox MCP gateway, runs the image's `claude-acp-client` inside the sandbox, and serves `<sessions-root>/<session-id>/agent.sock`, fanning the agent's ACP stdio out to every connected client. When the agent exits it removes the sandbox and deletes the gateway.

The orch daemon never talks to a sandbox directly: for each agent session (planning, task, commit, the wolf, the workingman agent) it writes a `starting` session.json and execs a fresh acp-wrapper with the args below (`Runner.acpWrapperCommand`). One-shot stages get `--exit-when-empty` so the wrapper exits when the TUI disconnects and the next stage dispatches; conversational sessions get `--persistent`. The TUI and the daemon's channel router then attach to `agent.sock`.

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
| --push | preflight that the forwarded ssh agent can push to the git host |
| --save-sandbox | keep the sandbox when the agent exits |
| --model | model alias or id, set as ANTHROPIC_MODEL in the sandbox |
| --mcp-gateway-url | host MCP gateway base URL; with --mcp-server, mints a per-sandbox gateway and sets MCP_URL |
| --mcp-server | catalog server to request from the gateway (repeatable) |
| --mcp-dynamic | dynamic gateway that also serves mcp-find / mcp-add |
| --mcp-gateway-state | dir recording each sandbox's gateway (default &lt;sessions-root&gt;/../gateways) |
| --policy | sbx policy rule `allow:network:<resource>` style, applied after create (repeatable) |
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
