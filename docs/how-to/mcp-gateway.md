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
standalone-codemode-setup --vault workingman
standalone-codemode-gateway status
```

The gateway keeps its secrets in a 1Password vault, reached as a service
account. `standalone-codemode-setup`, with `op` signed in as you, creates a
service account with read and write access to `workingman`, stores its
token in your login keychain (service `workingman:service_account`, account
your user; op-read uses the same item for commit signing), sets `OP_VAULT` in
`$(brew --prefix)/etc/standalone-codemode/gateway.env`, and starts the service.
It is safe to run again. Without `--vault` it uses a vault named `workingman`,
creating it if needed. The tap's README covers setting this up by hand.
`gateway.env` also sets `PORT`, which defaults to 3333, the port `workingman-service`
expects.

The catalog, `$(brew --prefix)/etc/standalone-codemode/catalog.yaml`, decides
which servers exist (`bacon`, `github`, `gmail`, `logseq`, `post-office`, `slack`, …),
and standalone-codemode holds all their credentials. Edits apply without a
restart. Authorize servers that need OAuth on the host with
`standalone-codemode-gateway authorize <server>`. The service starts at login
and restarts if it exits; logs are in
`$(brew --prefix)/var/log/standalone-codemode/gateway.log`, and
`brew services restart standalone-codemode` restarts it.

The `post-office` entry sends `Authorization: Bearer ${post_office_token}`,
the secret `mcp/post-office/post_office_token`. You do not copy it by hand:
`orch setup` (and `post-office setup`) write the token from
`~/.workingman/post-office/token` into the vault with this service account,
and when the vault held a different token they update it and restart
post-office. Run `orch setup` again after rotating the token.

Check that it answers:

```sh
curl -fsS http://localhost:3333/healthz
```

standalone-codemode listens only after it has attached its whole catalog, so
right after a restart it refuses connections for a while. `workingman-service` waits for
`/healthz` for up to `WORKINGMAN_MCP_GATEWAY_WAIT` seconds (default 120), and
acp-wrapper waits up to `--mcp-gateway-wait` (default 2m) on each launch.

## 2. Point orch at it

`workingman-service` (the `brew services` job, or `./service.sh`) does this for you. It defaults `WORKINGMAN_MCP_GATEWAY_URL` to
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

standalone-codemode's catalog has a `bacon` entry: a stdio server,
`bacon-mcp`, that the gateway runs on the host. A task that has to trigger
Bacon, wait for a verdict, read failures and logs, or rerun suites lists it
in `static_mcps`:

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
leaves from the host.

Prerequisites on the gateway host:

- `ocm` installed and logged in: `ocm auth aurm` in a terminal prints a JWT.
  `bacon-mcp` mints its AuRM token with that command and has no other
  credential source (no 1Password item, nothing in `gateway.env`). If it
  fails, run `ocm login` on the host and retry.
- `bacon-mcp` and `ocm` on the gateway's `PATH`. The Homebrew formula
  installs `bacon-mcp` next to the gateway, and the service adds
  `/usr/local/bin` and `~/.local/bin` to its `PATH`. If `ocm` is elsewhere,
  set `BACON_OCM_PATH` in `gateway.env`.
- The host on the network (VPN) that reaches Aperture and Calcifer.

The agent can check all of this with the `bacon_auth_status` tool.

The tools follow the workflow Okto (atko-eng/theseus-agent-core) runs:
`bacon_trigger_build` for a pushed sha, poll `bacon_get_commit` until the
verdict is `PASSED` or `FAILED` (`NO_RECORD` means a wrong artifact or a
commit Bacon hasn't seen, never green), then `bacon_list_failures`,
`bacon_list_logs` and `bacon_get_log` to find out why, `calcifer_list_commits`
to tell a regression from a red base, and `bacon_rerun_suites` or a new push
to go again. The full tool list, inputs and verdict rules are in
standalone-codemode's
[docs/bacon-mcp.md](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/bacon-mcp.md).

`ocm` runs as the host user, so a task with `bacon` acts with that user's
Bacon access, including starting builds. For tasks that should only read
CI, add a second catalog entry that runs `bacon-mcp` with
`args: [--read-only]` (for example `bacon-ro`) and list that instead.

## The sandbox image

Sandboxes are created from a prebuilt image that registers `okta-gateway`.
Which image to use, the optional acp-kit and how the persistent workingman
agent's sandbox is rebuilt: [sandbox-image.md](sandbox-image.md).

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
use `workingman-sbx-create` / `workingman-sbx-rm`: see
[setup.md § sbx-create.sh](setup.md#sbx-createsh).
