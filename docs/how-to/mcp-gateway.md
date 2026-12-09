# Run the MCP gateway and point orch at it

Sandboxes reach MCP servers (github, gmail, logseq, post-office, …) through
the host's
[standalone-codemode](https://github.com/slimslenderslacks/standalone-codemode)
gateway, not through sbx static MCPs. Each sandbox gets its own sub-gateway.
This page covers running the gateway and connecting orch to it. The whole
flow, with an example task and troubleshooting, is in
[explanation/mcp-gateway.md](../explanation/mcp-gateway.md).

## 1. Run standalone-codemode in the background

Install standalone-codemode from the
[slimslenderslacks/homebrew-tap](https://github.com/slimslenderslacks/homebrew-tap)
tap (Apple silicon only) and run it as a `brew services` launchd agent:

```sh
brew tap slimslenderslacks/tap
brew install slimslenderslacks/tap/standalone-codemode
brew install --cask 1password-cli              # if you don't have op yet
standalone-codemode-setup --vault workingman-okta
standalone-codemode-gateway status
```

The gateway keeps its secrets in a 1Password vault, reached as a service
account. `standalone-codemode-setup`, with `op` signed in as you, creates a
service account with read and write access to `workingman-okta`, stores its
token in your login keychain (service `workingman:service_account`, account
your user; op-read uses the same item for commit signing), sets `OP_VAULT` in
`$(brew --prefix)/etc/standalone-codemode/gateway.env`, and starts the service.
It is safe to run again. Without `--vault` it uses a vault named `workingman`,
creating it if needed. The tap's README covers setting this up by hand.
`gateway.env` also sets `PORT`, which defaults to 3333, the port `start.sh`
expects.

The catalog, `$(brew --prefix)/etc/standalone-codemode/catalog.yaml`, decides
which servers exist (`github`, `gmail`, `logseq`, `post-office`, `slack`, …),
and standalone-codemode holds all their credentials. Edits apply without a
restart. Authorize servers that need OAuth on the host with
`standalone-codemode-gateway authorize <server>`. The service starts at login
and restarts if it exits; logs are in
`$(brew --prefix)/var/log/standalone-codemode/gateway.log`, and
`brew services restart standalone-codemode` restarts it.

Check that it answers:

```sh
curl -fsS http://localhost:3333/healthz
```

standalone-codemode listens only after it has attached its whole catalog, so
right after a restart it refuses connections for a while. start.sh waits for
`/healthz` for up to `WORKINGMAN_MCP_GATEWAY_WAIT` seconds (default 120), and
acp-wrapper waits up to `--mcp-gateway-wait` (default 2m) on each launch.

## 2. Point orch at it

`./start.sh` does this for you. It defaults `WORKINGMAN_MCP_GATEWAY_URL` to
`http://localhost:3333` and `WORKINGMAN_MCP_GATEWAY_SERVERS` to `github`, and
warns if nothing answers at `<url>/healthz`. Set `WORKINGMAN_MCP_GATEWAY_URL=""`
to run without the gateway.

These defaults exist only in `start.sh`. If you run `./orch` directly, you get
no gateway unless you pass the flags or export the variables:

```sh
./orch --root ~/orch --acp-image slimslenderslacks/claude-code-acp:0.90.0 \
  --mcp-gateway-url http://localhost:3333 \
  --mcp-gateway-servers gmail,github     # default set for tasks without static_mcps
# or: WORKINGMAN_MCP_GATEWAY_URL / WORKINGMAN_MCP_GATEWAY_SERVERS
```

Without a URL, sandboxes get no `MCP_URL` and keep the stock `mcp-gateway` MCP
server instead of `okta-gateway`. If the gateway can't be reached when a
sandbox starts, the launch waits and then fails (see
[Troubleshooting](../explanation/mcp-gateway.md#troubleshooting)). Failures
are logged in `acp-wrapper.log`, or as `mcp_gateway_failed` in the audit log
for terminal-tab sandboxes.

## 3. Choose which servers a sandbox gets

- A task lists catalog server names in `static_mcps:`. Without it, the
  sandbox gets `--mcp-gateway-servers`. The review agent asks for `github`.
  Names the catalog doesn't have are dropped with a warning. If no servers are
  left, the sandbox gets no gateway.
- The wolf, task and workingman agents get **dynamic** gateways, which add
  `mcp-find` and `mcp-add` over the whole catalog. With them, an agent can
  attach servers beyond its list (the workingman agent can, for example,
  `mcp-add` Slack mid-session). Other agents get only their servers.
- `--mcp-gateway-static` (or `WORKINGMAN_MCP_GATEWAY_STATIC=1`) turns dynamic
  gateways off for every agent. `--workingman-agent-mcp-dynamic=false` (or
  `WORKINGMAN_AGENT_MCP_DYNAMIC=0`) turns them off only for the workingman
  agent. A recorded gateway is reused only if it was minted with the same
  setting.
- `post-office` can only be given at mint time through `static_mcps`;
  `mcp-add` cannot add it ([messaging.md](messaging.md)).

How the gateway is minted, passed in as `MCP_URL`, allowed through the network
policy, reused and deleted is in
[explanation/mcp-gateway.md § Order of operations](../explanation/mcp-gateway.md#order-of-operations)
and [§ Reuse, recreation, cleanup and restarts](../explanation/mcp-gateway.md#reuse-recreation-cleanup-and-restarts).

## 4. Use the right image

Sandboxes are created from the prebuilt image
`slimslenderslacks/claude-code-acp:0.90.0` (start.sh's `ACP_IMAGE` default,
orch `--acp-image`). Its `claude-acp-client` registers `okta-gateway` and
removes `mcp-gateway`, and its `claude` shim does the same for an interactive
`claude` started with `sbx run`. No acp-kit checkout is needed on the host.

An `--acp-kit` (start.sh's `ACP_KIT`) is optional. Its install step rewrites
`claude-acp-client`, so an older kit undoes the image's okta-gateway client.
At startup, orch warns (`acp_kit_warning`) about a stale kit, or one whose
`IMAGE_VERSION` doesn't match `--acp-image`. The persistent workingman agent's
sandbox is recreated whenever it was built from a different image or kit, and
then checked for `okta-gateway` before the agent starts.
See [The image, and an optional kit](../explanation/mcp-gateway.md#the-image-and-an-optional-kit)
and [Loading the image](../explanation/mcp-gateway.md#loading-the-image).

## The daemon's own github gateway

With `--mcp-gateway-url` set, the daemon also mints one github-only gateway of
its own at startup. It uses that gateway to check cheaply whether a watched PR
changed and the review agent needs to run, so **orch doesn't need the `gh`
CLI or any local GitHub auth**. If github isn't authorized, run
`standalone-codemode-gateway authorize github` on the host. Reviews still run
in the meantime as unverified polls. Lifecycle, backoff and audit events:
[explanation/mcp-gateway.md § The daemon's own gateway](../explanation/mcp-gateway.md#the-daemons-own-gateway-pr-fingerprint-check).

## Create a sandbox by hand

To get the same wiring for a sandbox you start yourself, outside the daemon,
use `sbx-create.sh` / `sbx-rm.sh`: see
[setup.md § sbx-create.sh](setup.md#sbx-createsh).
