# Run the MCP gateway and point orch at it

Sandboxes reach MCP servers (github, gmail, logseq, post-office, …) through
the host's [codemode](https://github.com/slimslenderslacks/standalone-codemode)
gateway, not through sbx static MCPs. Each sandbox gets its own sub-gateway.
This page covers starting the gateway and connecting orch to it. The whole
flow, with an example task and troubleshooting, is in
[explanation/mcp-gateway.md](../explanation/mcp-gateway.md).

## 1. Run codemode in the background

Installing, configuring and running codemode is documented in its own repo,
in [docs/workingman.md](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/workingman.md):
setup, the catalog, authorizing servers, and the `/gateways` behaviour
workingman relies on. In short:

```sh
brew tap slimslenderslacks/tap
brew install codemode
codemode-setup --vault workingman     # 1Password service account; does not start the service
brew services start codemode          # listens on port 3333, the port workingman-service expects
codemode-gateway status
codemode-gateway authorize github     # once, for each OAuth server
```

The `post-office` catalog entry sends the secret
`mcp/post-office/post_office_token`. You do not copy it by hand: `orch setup`
(and `post-office setup`) write the token from
`~/.workingman/post-office/token` into the gateway's vault with its service
account, and when the vault held a different token they update it and
restart post-office. Run `orch setup` again after rotating the token.

Check that it answers:

```sh
curl -fsS http://localhost:3333/healthz
```

codemode listens only after it has attached its whole catalog, so right
after a restart it refuses connections for a while. `workingman-service`
waits for `/healthz` for up to `WORKINGMAN_MCP_GATEWAY_WAIT` seconds (default
120), and acp-wrapper waits up to `--mcp-gateway-wait` (default 2m) on each
launch.

## 2. Point orch at it

`workingman-service` (the `brew services` job, or `scripts/service.sh`) does this for you. It defaults `WORKINGMAN_MCP_GATEWAY_URL` to
`http://localhost:3333` and `WORKINGMAN_MCP_GATEWAY_SERVERS` to `github`, and
warns if nothing answers at `<url>/healthz`. Set `WORKINGMAN_MCP_GATEWAY_URL=""`
to run without the gateway.

These defaults exist only in `workingman-service`. If you run `orch daemon` directly, you get
no gateway unless you pass the flags or export the variables:

```sh
orch daemon --root ~/orch --acp-image slimslenderslacks/claude-code-acp:0.90.0 \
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
- `bacon` gives a task Bacon CI; see [the next section](#4-give-a-task-bacon-ci).

How the gateway is minted, passed in as `MCP_URL`, allowed through the network
policy, reused and deleted is in
[explanation/mcp-gateway.md § Order of operations](../explanation/mcp-gateway.md#order-of-operations)
and [§ Reuse, recreation, cleanup and restarts](../explanation/mcp-gateway.md#reuse-recreation-cleanup-and-restarts).

## 4. Give a task Bacon CI

codemode's catalog has a `bacon` entry: a stdio server, `bacon-mcp`, that
the gateway runs on the host. A task that has to trigger Bacon, wait for a
verdict, read failures and logs, or rerun suites lists it in `static_mcps`:

```yaml
name: fix-ci-on-feature-branch
description: |
  Push the fix, trigger Bacon for the new sha on artifact `neutrino`, poll
  until it finishes, and if it is red read the failing tests and logs and
  fix them.
static_mcps: [bacon, github]
```

`static_mcps` replaces the default set, so list every server the task needs
(here `github` too). The planning agent is told to add `bacon` to tasks that
trigger or inspect Bacon CI. Inside the sandbox the `bacon_*` and
`calcifer_*` tools appear behind `okta-gateway`. The sandbox holds no Bacon
token and needs no network policy for Aperture or Calcifer: every call
leaves from the host, as the host user, so a task with `bacon` acts with
that user's Bacon access. For tasks that should only read CI, list a
read-only entry (for example `bacon-ro`) instead.

The host prerequisites (`ocm` logged in, `PATH`, VPN) are in codemode's
[docs/workingman.md § The catalog workingman uses](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/workingman.md#the-catalog-workingman-uses);
the agent can check them with the `bacon_auth_status` tool. The tools and
the workflow they follow (trigger, poll the verdict, read failures and
logs, rerun) are in
[docs/bacon-mcp.md](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/bacon-mcp.md).

## The sandbox image

Sandboxes are created from a prebuilt image that registers `okta-gateway`.
Which image to use, the optional acp-kit and how the persistent workingman
agent's sandbox is rebuilt: [sandbox-image.md](sandbox-image.md).

## The daemon's own github gateway

With `--mcp-gateway-url` set, the daemon also mints one github-only gateway of
its own at startup. It uses that gateway to check cheaply whether a watched PR
changed and the review agent needs to run, so **orch doesn't need the `gh`
CLI or any local GitHub auth**. If github isn't authorized, run
`codemode-gateway authorize github` on the host. Reviews still run
in the meantime as unverified polls. Lifecycle, backoff and audit events:
[explanation/mcp-gateway.md § The daemon's own gateway](../explanation/mcp-gateway.md#the-daemons-own-gateway-pr-fingerprint-check).

## Create a sandbox by hand

To get the same wiring for a sandbox you start yourself, outside the daemon,
use `workingman-sbx-create` / `workingman-sbx-rm`: see
[setup.md § sbx-create.sh](setup.md#sbx-createsh).
