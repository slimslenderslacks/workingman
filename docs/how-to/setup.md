# Setup

Three scripts drive the local setup:

* [start.sh](#startsh) — check prerequisites (binaries, ssh agent, sbx daemon, signing) and start the orch daemon.
* [sbx-create.sh](#sbx-createsh) — create an MCP gateway, configure secrets and network policy, then create and run a sandbox.
* [sbx-rm.sh](#sbx-rmsh) — delete the sandbox's gateway and remove the sandbox.
The variables and flags each script reads or passes are listed in
[reference/setup-scripts.md](../reference/setup-scripts.md).

On a laptop whose VPN inspects TLS, also see [Use a custom CA (VPN / TLS inspection)](custom-ca.md) and `check-ca.sh`.

## start.sh

start.sh runs the daemon with its TUI and `--api=loopback`, so the web GUI is
served on `127.0.0.1:7078`; open it with `orch gui`. Its arguments are passed to orch
after the defaults, and the last value of a flag wins: `./start.sh --api=off`
turns the API off, and `./start.sh --api-listen 127.0.0.1:0` picks a free port
(recorded in `~/.workingman/api.json`, where `orch gui` finds it). Repeatable
flags such as `--root` add to the defaults rather than replace them.
`--check-agent` must come first and does not start orch.

Its environment variables and the orch flags it passes are in
[reference/setup-scripts.md § start.sh](../reference/setup-scripts.md#startsh).

### checks

* orch, acp-wrapper and op-read binaries are built and up to date
* make sure we have an ssh agent.sock on the host for commit signing
* make sure we have an sbx binary on the path and a running daemon
* the check-signing.sh script probes that we can sign something from within a sandbox (and that github will accept it), and also that we can reach and auth github.com

### setup deps

* what signing key should be added to an ssh agent?
    * we use /tmp/orch-ssh.XXXXXX/agent.sock
    * the private key is loaded by `op-read "$ORCH_SSH_KEY_REF" | ssh-add -`: op-read resolves the op:// reference with the 1Password Go SDK as a service account (no `op` CLI, no signin)
    * the service account token is `OP_SERVICE_ACCOUNT_TOKEN`, else the macOS keychain; seed it with `security add-generic-password -U -a jim.clark -s workingman:service_account -w`
    * the key item must be in a shared vault granted to the service account (service accounts cannot read Personal)

## sbx-create.sh

This is an interactive version of what acp-wrapper does per session: same gateway, policy and env setup, but `sbx run` attaches the sandbox to your pty instead of serving it over an ACP socket.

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
