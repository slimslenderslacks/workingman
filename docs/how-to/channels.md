# Set up a messaging channel (WhatsApp, Signal and Slack)

With a channel configured, the daemon talks to a human on their phone in both
directions: wolf start/end messages and post-office requests go out, and
replies come back to the wolf, the post-office request or the always-on
**workingman agent** ([agents.md §8](../../agents.md#8-workingman-agent)).
This guide sets each channel up and checks it works.

How the pieces fit together (architecture, post-office delivery, observe mode,
robustness, security model) is in
[explanation/channels.md](../explanation/channels.md). The `channels.yaml` keys,
routes and topics, routing rules, audit events and limits are in
[reference/channels-config.md](../reference/channels-config.md). Wolf
notifications are described in [reference/wolf-notify.md](../reference/wolf-notify.md).

This mirrors hermes-agent's WhatsApp gateway (`gateway/platforms/whatsapp_cloud.py`,
`whatsapp_common.py`, `scripts/whatsapp-bridge/`) and Signal adapter
(`gateway/platforms/signal.py`); see the parity tables in
[reference/channels-config.md](../reference/channels-config.md#backends-and-feature-parity). Signal has its own page: [signal.md](signal.md).

Contents: [Quick start](#quick-start) · [Signal](#signal) · [Slack](#slack) ·
[Tunnel setup](#exposing-the-webhook-tunnel-setup) · [Troubleshooting](#troubleshooting) ·
[Manual smoke test](#manual-smoke-test-real-meta-test-number) ·
[Signal smoke test](signal.md#manual-smoke-test) ·
[Slack smoke test](#slack-smoke-test)

## Quick start

```sh
orch whatsapp setup        # credentials, owner allowlist, webhook; prints what to paste into Meta
orch whatsapp status       # masked config, Graph reachability, webhook listener
orch whatsapp test         # send a test message to the owner

# the workingman agent turns itself on whenever --acp-image is set
orch daemon --root ~/orch --acp-image <image>
```

`orch whatsapp setup` writes `~/.workingman/channels.yaml` (no secrets) and a
0600 `~/.workingman/secrets.yaml`. For a personal number via the Baileys bridge
use `orch whatsapp pair` instead ([whatsapp-bridge.md](whatsapp-bridge.md)).
For Signal use `orch signal setup` / `status` / `test` instead (no tunnel, no
console, no secrets file; it needs a running signal-cli daemon): see
[Signal](#signal) and [signal.md](signal.md). For Slack use `orch slack setup` /
`status` / `test` (no token at all; it needs the host's standalone-codemode
gateway with the `slack` server): see [Slack](#slack).

Channels work the same whether or not a TUI (`orch tui`) or the web GUI
(`orch gui`) is attached: the daemon sends every new agent session its opening
prompt itself. For the workingman agent the router does it (it creates the ACP
session and sends the standard "read `.orch/instructions.md`…" opening prompt
before the first question); wolves and the other ACP sessions are primed by the
daemon, so they start working with no client attached.

## Signal

Signal is a second transport behind the same registry, routes and router, so
everything above (wolf-start messages, quote-replies routed through the
conversation index, the allowlist) works the same. It talks to a
[signal-cli](https://github.com/AsamK/signal-cli) daemon (`signal-cli -a
+15551234567 daemon --http 127.0.0.1:8080`): inbound over its SSE stream,
outbound as JSON-RPC. Compared with WhatsApp cloud there is **no Meta console,
no webhook, no tunnel and no 24-hour window**. The full guide, including the
step-by-step "bind the workingman agent and the wolf to Signal", is
[signal.md](signal.md); the short version:

```sh
orch signal setup    # signal-cli URL, account, owner allowlist, optional groups; writes the signal section and routes
orch signal status   # masked config + signal-cli reachable / account registered   (--offline skips the check)
orch signal test [--to <number|uuid|group:ID>] [message]
```

`setup` is interactive, or driven by flags (`--http-url`, `--account`,
`--allow-from`, `--note-to-self`, `--groups`, `--group-allow-from`,
`--route-topics`, `--no-routes`) / `SIGNAL_HTTP_URL`, `SIGNAL_ACCOUNT`,
`SIGNAL_ALLOW_FROM` with `--non-interactive`. It is idempotent, preserves the rest
of `channels.yaml`, adds `wolf` and `workingman` routes to the first owner, and
refuses to save when signal-cli is unreachable or the account is not registered
unless `--skip-validate` is given.

### Worked example (Signal)

```yaml
# ~/.workingman/channels.yaml
channels:
  signal:
    type: signal
    options:
      http_url: http://127.0.0.1:8080      # default
      account: "+15551234567"              # the number signal-cli is registered or linked as
      access:
        allow_from: ["+15557654321"]       # the owner; E.164 numbers or UUIDs; empty = nobody
        # note_to_self: true               # admit the account's own "Note to Self" chat
        # groups: true
        # group_allow_from: ["<group id>"] # groups need an explicit list

routes:
  - {topic: wolf,       channel: signal, chat: "+15557654321"}
  - {topic: workingman, channel: signal, chat: "+15557654321"}
```

No credentials are required; the account number may instead be given as
`credentials: {account: {env: SIGNAL_ACCOUNT}}`.

### Signal alongside WhatsApp

Define both channels (different instance names) in the same file. A topic routed
to both is sent on both; a reply is answered on the channel the question arrived
on; each chat keeps its own `/wolf` / `/agent` binding. Give the same topic one
route per channel:

```yaml
routes:
  - {topic: wolf, channel: whatsapp, chat: "15551234567"}
  - {topic: wolf, channel: signal,   chat: "+15557654321"}
```

### Reply-to routing on Signal

Signal's *Reply* sends a quote whose id is the quoted message's timestamp. The
channel returns that timestamp as the id of every message it sends, so the
conversation index maps a swipe-reply to a `🐺 wolf is running…` message back to
that wolf, exactly as WhatsApp's `context.message_id` does. Outbound, the first
chunk of a reply quotes the message it answers in direct chats (not in groups).

## Slack

Slack is a third transport behind the same registry, routes and router. It
has no Slack app or token of its own: it talks to the **Slack MCP** behind the
host's standalone-codemode gateway (`internal/channels/slack`, design:
[messaging-design.md §6](../explanation/messaging-design.md#6-slack-channel), research:
[research/slack-mcp.md](../research/slack-mcp.md)). The channel mints its own
static sub-gateway over the `slack` catalog server (record
`~/.workingman/gateways/daemon/orch-slack.json`, deleted on shutdown) and the
gateway's host header script is the authentication. Slack is a **work setup
only** channel: `mcp-servers-personal.json` has no Slack entry.

```yaml
# ~/.workingman/channels.yaml
channels:
  slack:
    type: slack
    options:
      gateway_url: http://localhost:3333   # default
      channel: U0CC1K1MFNX                 # a channel id, or your own user id for the DM-to-self
      allow_from: [U0CC1K1MFNX]            # Slack user ids; empty = nobody
      poll_interval: 20s                   # default; min 5s
      watch_ttl: 168h                      # how long a request's thread is watched (default 7 days)
routes:
  - {topic: post-office, channel: slack, chat: U0CC1K1MFNX}
```

Unknown options are rejected, and so is any `credentials:` block.

**What is different about Slack:**

- **Posts are made as you.** The MCP uses your own user token, so every post
  the daemon makes has your name on it, and Slack will most likely **not
  push-notify you** about it. Treat Slack as a place to answer, not a place
  that pings you: keep Signal, WhatsApp or the TUI for alerts. Because the
  author cannot tell our posts from yours, the channel records the ts of
  everything it posts (`~/.workingman/slack/sent.json`, 30 days) and treats
  every other message as yours.
- **No push: replies are polled.** Every `poll_interval` the channel reads the
  conversation (`slack_read_channel`). A new top-level message from you goes
  to the router like any chat message (so `/inbox`, `#r1t8w staging` and
  questions for the workingman agent all work). A sent post-office request is
  *watched* (`~/.workingman/slack/watch.json`); when its thread's reply count
  rises, the thread is read (`slack_read_thread`) and each reply answers the
  request. If the read text format ever stops parsing, `channels.log` says so
  loudly and the channel falls back to reading each watched thread.
- **One call at a time.** The host header script fails under concurrent
  calls, so every Slack call runs on one worker, and a `header script failed`
  error is retried (1 s, 2 s, 4 s, 4 s). A send whose response is lost is
  looked up in Slack rather than posted twice.
- **"Answered elsewhere"** cannot edit the original message. The channel
  implements `channels.Resolver`: a thread reply with the closing note, and a
  reaction on the request — ✅ answered, ⌛ expired, 🚫 cancelled. A later
  reply in a closed thread gets `This request is already closed (answered via
  tui).` and goes nowhere.
- `allow_from` is checked before the router sees a message. In the DM-to-self
  only you can write; in a shared channel everyone else is dropped and logged
  (without their text).

### Setting it up: `orch slack`

```sh
orch slack setup     # gateway URL, conversation (default: your DM-to-self), allow_from; writes the slack section and the post-office route
orch slack status    # config, gateway serves the slack tools, daemon gateway record, watch list and cursors   (--offline skips the gateway)
orch slack test [--to <id>] [--wait 3m] [--no-wait] [message]   # post a test message, wait for your reply in its thread
```

All three reach Slack the way the daemon does, but on a **temporary**
sub-gateway of their own (`POST /gateways` over `slack`, deleted on exit), so
they work whether or not the daemon is running and never touch the daemon's
`orch-slack` gateway. A gateway that comes up serving the slack backend with
"0 tools" is replaced, up to three times.

- **`setup`** mints the gateway, reads your profile
  (`slack_read_user_profile`, which is who every post is made as) and lists
  your conversations (`slack_list_user_channels`, public and private
  channels and DMs). Pick one by number, type an id, or type text to filter
  by name; Enter keeps the current value or, for a new channel, takes the
  **DM-to-self** (your own user id). `allow_from` defaults to you. It then
  writes `channels.slack` and a `{topic: post-office, channel: slack, chat:
  <conversation>}` route with the same `yaml.Node` editor as `orch signal
  setup` (`internal/channels/yamledit`): comments, other channels and routes,
  and the options it does not manage (`watch_ttl`) are kept, a route that
  already exists is not added twice, and nothing is written if the result
  does not validate. Flags: `--gateway-url` (`$WORKINGMAN_MCP_GATEWAY_URL`),
  `--conversation` (`$SLACK_CHANNEL`), `--allow-from` (`$SLACK_ALLOW_FROM`),
  `--poll-interval`, `--route-topics` (default `post-office`), `--no-routes`,
  `--non-interactive`, `--skip-validate` (no gateway; then `--conversation` is
  required), and `--list`, which only prints the conversations and their ids.
  `--channel <name>` manages another instance (its daemon gateway is then
  `orch-slack-<name>`). The daemon reads `channels.yaml` only when it starts,
  so restart a running daemon after `setup` for the channel to go live.
- **`status`** prints the config, warns about an empty `allow_from`, and notes
  when no `post-office` or `*` route points at the channel (post-office
  messages then go to `options.channel`). Online, it checks the gateway mints with `slack` serving and
  serves every tool the channel calls (`slack_send_message`,
  `slack_add_reaction`, `slack_read_channel`, `slack_read_thread`), shows the
  daemon's own gateway record (`~/.workingman/gateways/daemon/orch-slack.json`)
  and whether that gateway is still registered, and then the channel state in
  `~/.workingman/slack/`: the resolved conversation id, the top-level cursor,
  the size of the sent set, and each watched request with its reply count,
  thread cursor and open/closed state. It exits 1 when something needs
  attention. `--sessions-root` locates `~/.workingman` the way the daemon does.
- **`test`** posts `[orch slack test] …` to the configured conversation (or
  `--to`) and polls its thread until you reply (default 3 minutes), then adds
  ✅ to it and checks your reply's author is in `allow_from`. That is the
  whole round trip the channel depends on: post, read a thread reply, react.
  The daemon's poll ignores top-level Slack MCP posts starting with
  `[orch slack test]`, so a running daemon neither forwards the test message
  to the workingman agent nor watches its thread.

### Slack smoke test

Run once against the real Slack MCP, on the work setup (the gateway's catalog
must have `slack`). Everything goes to your DM-to-self unless you pick
another conversation.

1. [ ] `curl http://localhost:3333/healthz` answers 200.
2. [ ] `orch slack setup --list` prints `U… DM-to-self (you)` and your
   channels with their ids, and writes nothing.
3. [ ] `orch slack setup`, pressing Enter at every prompt: it reports
   `signed in to Slack as <you> (U…)` and saves `channels.slack` with
   `channel` and `allow_from` set to your user id, and a post-office route.
   Run it again: nothing changes and no route is added.
4. [ ] `orch slack status` exits 0: the gateway serves every tool the
   channel uses, no daemon gateway is recorded yet, and the watch list is
   empty.
5. [ ] `orch slack test`. The `[orch slack test]` message appears in Slack;
   reply to it **in its thread**, from the phone if you can (and note whether
   the phone notified you about the test post: §6.7 Q1 of
   messaging-design.md). The command prints your reply and `round trip
   works`, and the post gets a ✅.
6. [ ] Start the daemon (`orch daemon --root <dir> --acp-image <image>`). `orch slack
   status` now shows the daemon gateway as still registered, and the
   conversation id resolved to your `D…` DM.
7. [ ] Run `orch slack test --no-wait` with the daemon running: the
   workingman agent does **not** answer the test message.
8. [ ] Write a top-level message such as `/inbox` in the conversation: within
   one poll interval (20 s) the router answers it in Slack.
9. [ ] Have a task with `static_mcps: [post-office]` call `send_request` (or
   use the TUI-inbox steps in [Post-office messages](../explanation/channels.md#post-office-messages)):
   the `❓ [req …]` post appears; `orch slack status` lists it as an open
   watched request. Reply in its thread: the agent gets the answer, the
   thread gets `✅ Sent to <sender>`, and status shows it closed.
10. [ ] Answer a second request from the TUI instead: the Slack post gets
   `✅ Answered via tui: …` in its thread and a ✅ reaction. A later reply in
   that thread gets `This request is already closed (answered via tui).`
11. [ ] Stop the daemon: `~/.workingman/gateways/daemon/orch-slack.json` is
   gone, and `orch slack status` says no daemon gateway is recorded.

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
| Signal: `orch signal status` / `test` fails, or no messages arrive | signal-cli daemon not running, `http_url` mismatch, account not registered, sender not on `allow_from`: see [signal.md troubleshooting](signal.md#troubleshooting) |
| Slack: `orch slack setup` / `status` cannot mint a gateway, or the slack server has 0 tools | standalone-codemode not running at `gateway_url`, the catalog has no `slack` (work setup only), or its backend failed to attach (re-run after a minute) |
| Slack: requests are posted but answers are ignored | the answer was not a **thread** reply, its author is not in `allow_from` (`channels.log`: `dropped message from a sender not in allow_from`), or the request is older than `watch_ttl`; `orch slack status` shows the watch list |
| A bridge-mode channel stopped after "logged out" | WhatsApp unlinked the device (exit 78); run `orch whatsapp pair --reset` |

Signal has no tunnel, webhook or 24-hour window to go wrong; its failures are
signal-cli being down or unregistered and the allowlist.

Logs: the audit log (`router_*`, `wolf_*`, `channel_*` events), `channels.log`
beside it (webhook and send details, ids masked), `whatsapp-bridge.log` for the
bridge backend. `orch whatsapp status` (or `orch signal status`, `orch slack
status`) is the quickest health check.

## Manual smoke test (real Meta test number)

For Signal see [signal.md](signal.md#manual-smoke-test).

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
