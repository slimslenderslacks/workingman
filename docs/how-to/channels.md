# Set up a messaging channel (WhatsApp, Signal and Slack)

With a channel configured, the daemon talks to a human on their phone in both
directions: wolf start/end messages and post-office requests go out, and
replies come back to the wolf, the post-office request or the always-on
**workingman agent** ([agents.md §8](../reference/agents.md#8-workingman-agent)).
This page is the landing page for the channels: it picks a channel, gets it
running, and covers what they share. Each channel's own page has the rest.

| Channel | Guide | Good for |
|---|---|---|
| WhatsApp (Cloud API) | this page: [Quick start](#quick-start), [Tunnel setup](#exposing-the-webhook-tunnel-setup), [Manual smoke test](#manual-smoke-test-real-meta-test-number) | Alerts and answers on a business number through Meta; needs a public webhook. |
| WhatsApp (bridge) | [channels/whatsapp-bridge.md](channels/whatsapp-bridge.md) | A personal number paired through the Baileys bridge; no Meta console, with a ban risk. |
| Signal | [channels/signal.md](channels/signal.md) | Alerts and answers through a signal-cli daemon; no webhook, tunnel or 24-hour window. |
| Slack | [channels/slack-mcp.md](channels/slack-mcp.md) | Answering post-office requests in Slack through the Slack MCP (work setup only); posts are made as you, so not for alerts. |

How the pieces fit together (architecture, post-office delivery, observe mode,
robustness, security model) is in
[explanation/channels.md](../explanation/channels.md). The `channels.yaml` keys,
routes and topics, routing rules, audit events and limits are in
[reference/channels-config.md](../reference/channels-config.md). Wolf
notifications are described in [reference/wolf-notify.md](../reference/wolf-notify.md).

This mirrors hermes-agent's WhatsApp gateway (`gateway/platforms/whatsapp_cloud.py`,
`whatsapp_common.py`, `scripts/whatsapp-bridge/`) and Signal adapter
(`gateway/platforms/signal.py`); see the parity tables in
[reference/channels-config.md](../reference/channels-config.md#backends-and-feature-parity).

Contents: [Quick start](#quick-start) ·
[Using several channels together](#using-several-channels-together) ·
[Tunnel setup](#exposing-the-webhook-tunnel-setup) · [Troubleshooting](#troubleshooting) ·
[Manual smoke test](#manual-smoke-test-real-meta-test-number) ·
[Signal smoke test](channels/signal.md#manual-smoke-test) ·
[Slack smoke test](channels/slack-mcp.md#slack-smoke-test)

## Quick start

Every channel has the same three commands: `setup` writes its section of
`~/.workingman/channels.yaml` and its routes, `status` checks it, and `test`
sends a test message.

```sh
orch whatsapp setup        # credentials, owner allowlist, webhook; prints what to paste into Meta
orch whatsapp status       # masked config, Graph reachability, webhook listener
orch whatsapp test         # send a test message to the owner

# the workingman agent turns itself on whenever --acp-image is set
orch daemon --root ~/orch --acp-image <image>
```

`orch whatsapp setup` writes `~/.workingman/channels.yaml` (no secrets) and a
0600 `~/.workingman/secrets.yaml`. Then expose the webhook
([Tunnel setup](#exposing-the-webhook-tunnel-setup)).

- **WhatsApp bridge:** for a personal number use `orch whatsapp pair` instead
  ([channels/whatsapp-bridge.md](channels/whatsapp-bridge.md)).
- **Signal:** `orch signal setup` / `status` / `test` (no tunnel, no console,
  no secrets file; it needs a running signal-cli daemon): see
  [channels/signal.md](channels/signal.md).
- **Slack:** `orch slack setup` / `status` / `test` (no token at all; it needs
  the host's standalone-codemode gateway with the `slack` server): see
  [channels/slack-mcp.md](channels/slack-mcp.md).

Channels work the same whether or not a TUI (`orch tui`) or the web GUI
(`orch gui-login`) is attached: the daemon sends every new agent session its opening
prompt itself. For the workingman agent the router does it (it creates the ACP
session and sends the standard "read `.orch/instructions.md`…" opening prompt
before the first question); wolves and the other ACP sessions are primed by the
daemon, so they start working with no client attached.

## Using several channels together

Define each channel (with its own instance name) in the same `channels.yaml`.
A topic routed to several channels is sent on all of them; a reply is answered
on the channel the question arrived on; each chat keeps its own `/wolf` /
`/agent` binding. Give the same topic one route per channel:

```yaml
routes:
  - {topic: wolf,        channel: whatsapp, chat: "15551234567"}
  - {topic: wolf,        channel: signal,   chat: "+15557654321"}
  - {topic: post-office, channel: slack,    chat: U0CC1K1MFNX}
```

A common split is Signal or WhatsApp for alerts (they push-notify you) and
Slack as a place to answer requests from your desk.

## Exposing the webhook (tunnel setup)

Meta calls a **public https** URL; the listener is loopback-only. Put a tunnel
in front of it:

```sh
# any one of:
cloudflared tunnel --url http://127.0.0.1:8090
ngrok http 8090
tailscale funnel 8090
```

Then, in the Meta developer console (App Dashboard → WhatsApp → Configuration →
Webhook):

1. Callback URL: `https://<tunnel-host>/whatsapp/webhook` (`orch whatsapp setup
   --public-url https://<tunnel-host>` prints it exactly).
2. Verify token: the value in `secrets.yaml` (`orch whatsapp setup` prints it).
3. Subscribe to the **messages** field.
4. While the app is in development, add the owner's number to the recipient list
   (WhatsApp → API Setup).

Check the loop locally with the daemon running:

```sh
curl -s http://127.0.0.1:8090/health                     # status, counters, which secrets are set
curl -s "https://<tunnel-host>/whatsapp/webhook?hub.mode=subscribe&hub.verify_token=<token>&hub.challenge=42"   # → 42
```

Free tunnels change their URL on restart; re-register the callback when it does.

## Troubleshooting

| Symptom | Likely cause / fix |
|---|---|
| Daemon starts but no channel is mentioned in the audit log | no/`enabled: false` config: look for `channels_disabled`; `--channels-config` path wrong |
| `channels: …` startup error | invalid config (unknown key, inline secret, bad route); the message names the key. `secrets file … must not be accessible by group/others` → `chmod 600` |
| `channel_start_error`: webhook refuses to start | no `app_secret`; set it, or (only for local testing) `insecure_skip_signature: true` |
| Meta's "verify" button fails | tunnel not forwarding to the webhook port; wrong verify token (`403`); path mismatch with `webhook_path`; check `/health` locally |
| Messages sent from the phone get no reply | sender not in `allow_from` (audit/`channels.log`: `sender_not_allowlisted`); webhook not subscribed to `messages`; signature failures (`rejected_signature` in `/health` — wrong app secret); app still in development and the sender isn't a recipient |
| Wolf started but no WhatsApp message | outside the 24-hour window (`channel_send_error`, 131047): message the number once, then retry; no `wolf` (or `*`) route; rate-limited (`wolf_start_suppressed`); the start message is sent only once the session really started |
| Replying to the wolf message says the wolf ended / is from an earlier session | the wolf session ended or was relaunched; reply to the newer message, or `/wolf` |
| "The workingman agent is starting up, try again in a minute." | agent not running yet or being relaunched (it restarts with 5s→5m backoff): check `workingman_agent_*` audit events; it needs `--acp-image` and `--workingman-agent` (auto-on whenever `--acp-image` is set) |
| `/wolf` says the wolf cannot be attached | the wolf runs on the host in a terminal tab (`--wolf-host`); only ACP wolves can be tuned into |
| Wolf launches but never starts working | the daemon primes it once `session.json` says running; look for `session_primed` or `session_prime_error` in the audit log |
| Reply says "I cancelled it" | the turn exceeded `router.turn_timeout` |
| Signal: `orch signal status` / `test` fails, or no messages arrive | signal-cli daemon not running, `http_url` mismatch, account not registered, sender not on `allow_from`: see [Signal troubleshooting](channels/signal.md#troubleshooting) |
| Slack: cannot mint a gateway, or answers are ignored | see [Slack troubleshooting](channels/slack-mcp.md#troubleshooting) |
| A bridge-mode channel stopped after "logged out" | WhatsApp unlinked the device (exit 78); run `orch whatsapp pair --reset` |

Signal has no tunnel, webhook or 24-hour window to go wrong; its failures are
signal-cli being down or unregistered and the allowlist.

Logs: the audit log (`router_*`, `wolf_*`, `channel_*` events), `channels.log`
beside it (webhook and send details, ids masked), `whatsapp-bridge.log` for the
bridge backend. `orch whatsapp status` (or `orch signal status`, `orch slack
status`) is the quickest health check.

## Manual smoke test (real Meta test number)

For Signal see [channels/signal.md](channels/signal.md#manual-smoke-test); for
Slack, [channels/slack-mcp.md](channels/slack-mcp.md#slack-smoke-test).

The automated end-to-end test (`cmd/orch/channels_e2e_test.go`) runs the whole
pipeline against fakes. What it cannot prove — Meta's real delivery, signatures
and the real ACP agents — needs this checklist, once, with a Meta **test number**
(WhatsApp → API Setup gives a free one) and a throwaway project.

Prerequisites: `acp-wrapper`, the sbx CLI and an `--acp-image`; a Meta app with a
test number; a tunnel tool; your own phone added as a recipient.

1. [ ] `orch whatsapp setup --public-url https://<tunnel-host>` with the test
   number's phone-number id, access token, app secret and your phone as owner;
   the Graph check passes.
2. [ ] `chmod`/`ls -l ~/.workingman/secrets.yaml` is `-rw-------`; `channels.yaml`
   contains no token.
3. [ ] Start the tunnel, then the daemon:
   `orch daemon --root <dir> --acp-image <image>`, and attach `orch tui` to
   watch the sessions. `orch whatsapp status` shows Graph
   reachable and the webhook listening; `curl http://127.0.0.1:8090/health`
   answers.
4. [ ] In the Meta console, register the callback URL + verify token: it turns
   green; subscribe to **messages**.
5. [ ] `orch whatsapp test` → the test message arrives on your phone.
6. [ ] Message the number from your phone: *"hi"*. A workingman-agent answer
   arrives (first one may take a minute while the sandbox boots; before then you
   get *"starting up, try again"*).
7. [ ] Ask *"which projects are open?"* → an answer that matches `orch status`.
   (Optionally quit `orch tui` and repeat 6–7: with no client attached the
   router creates and primes the workingman agent's session itself.)
8. [ ] `/help`, `/status`, `/who` answer instantly, without the agent.
9. [ ] From a **different** phone (or edit `allow_from` temporarily) send a
   message → no reply, and `channels.log` shows `sender_not_allowlisted`.
10. [ ] POST a forged body to the public URL without a signature
   (`curl -X POST https://<tunnel-host>/whatsapp/webhook -d '{}'`) → `401`;
   `/health` `rejected_signature` goes up.
11. [ ] Create a project and make it blocked (`status: blocked` with a
   `blocked_reason`). Within seconds exactly **one** `[wolf] 🐺 wolf is running
   for <project>` message arrives. Touch the project file again: no second one
   (rate limit).
12. [ ] **Reply** to that message (long-press → Reply): the answer comes back as
   `[wolf <project>] …`, and the wolf's tab in the TUI shows your text.
13. [ ] Send a plain message (not a reply): it goes to the workingman agent,
   not the wolf. `/wolf` binds the chat to the wolf; `/agent` unbinds.
14. [ ] If the wolf asks for a tool permission, the `🔐 Permission needed` prompt
   arrives; `no` rejects it, silence rejects after `permission_timeout`.
15. [ ] Resolve the block (set the project to `ready`): after the unblock grace
   a `🐺 wolf finished for <project>` message arrives.
16. [ ] Stop the daemon (Ctrl-C): it exits promptly, the webhook port is free,
   `/health` no longer answers; the workingman agent's sandbox stops and the next
   start launches a fresh one.
17. [ ] Wait out the 24-hour window (or use a number that hasn't written for a
   day) and trigger a wolf: the audit log shows `channel_send_error` mentioning
   the 24-hour window, and the daemon carries on.
18. [ ] Grep `~/.workingman/**/*.log`, the audit log and your phone's messages
   for the access token and app secret: no hits.
