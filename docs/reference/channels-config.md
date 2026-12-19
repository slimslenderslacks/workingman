# Channels reference: configuration, routes, routing rules, audit events

Reference for the messaging channels (WhatsApp, Signal, Slack). To set a
channel up, see the how-to guide [channels.md](../how-to/channels.md); for how
the pieces fit together and the security model, see
[explanation/channels.md](../explanation/channels.md).

## Configuration reference

`orch daemon --channels-config <file>` — default `~/.workingman/channels.yaml`, or
`$WORKINGMAN_CHANNELS_CONFIG`. A missing file (or one with every channel
`enabled: false`) disables channels and the daemon behaves exactly as before.
Unknown keys are errors, so a typo cannot silently weaken the config.

### Worked example (WhatsApp Cloud API)

```yaml
# ~/.workingman/channels.yaml
channels:
  whatsapp:                              # instance name (lowercase, [a-z0-9_-])
    type: whatsapp
    # enabled: false                     # keep the config but switch it off
    credentials:                         # references only — never inline values
      access_token: {file: ~/.workingman/secrets.yaml, key: whatsapp_access_token}
      app_secret:   {file: ~/.workingman/secrets.yaml, key: whatsapp_app_secret}
      verify_token: {file: ~/.workingman/secrets.yaml, key: whatsapp_verify_token}
      # or from the environment:  {env: WHATSAPP_ACCESS_TOKEN}
    options:
      mode: cloud                        # cloud (default) | bridge
      phone_number_id: "109876543210987" # Meta's id for the sending number (not the phone number)
      # waba_id: "123456789"             # also bind the webhook to your business account
      # api_version: v20.0
      # graph_base_url: https://graph.facebook.com
      webhook_host: 127.0.0.1            # loopback by default; front it with a tunnel
      webhook_port: 8090
      webhook_path: /whatsapp/webhook
      # insecure_skip_signature: true    # DANGEROUS: accept unsigned POSTs (only without an app secret)
      access:                            # who may talk to the daemon; empty = nobody
        allow_from: ["+1 555 123 4567"]  # the owner
        # deny_reply: "Sorry, I can't chat with you."   # off by default: strangers get silence
        # deny_reply_interval: 1h

routes:                                  # where the daemon's own messages go
  - {topic: wolf,       channel: whatsapp, chat: "15551234567"}
  - {topic: workingman, channel: whatsapp, chat: "15551234567"}
  # - {topic: "*",      channel: whatsapp, chat: "15551234567"}   # everything else

notify:
  wolf_start_interval: 10m               # at most one wolf-start message per project per interval (0s = no limit)

router:                                  # inbound router (all optional)
  permission_timeout: 2m                 # unanswered agent permission requests are rejected after this
  turn_timeout: 5m                       # a turn is cancelled after this long
  thinking_after: 10s                    # "…thinking" ack for turns longer than this
  queue_size: 5                          # messages queued per chat behind the running turn
```

```yaml
# ~/.workingman/secrets.yaml   (chmod 600 — the daemon refuses anything looser)
whatsapp_access_token: EAAG...
whatsapp_app_secret: 0123456789abcdef0123456789abcdef
whatsapp_verify_token: a-long-random-string
```

### Keys

| Key | Meaning |
|---|---|
| `channels.<name>.type` | selects the factory: `whatsapp` or `signal` |
| `channels.<name>.enabled` | default `true` |
| `channels.<name>.credentials.<cred>` | `{env: NAME}` or `{file: PATH, key: KEY}`; a file must be mode 0600. WhatsApp cloud credentials: `access_token` (required), `app_secret` (required for the webhook), `verify_token` (the subscription handshake) |
| `…options.mode` | `cloud` (default) or `bridge` |
| `…options.phone_number_id`, `waba_id`, `api_version`, `graph_base_url` | Cloud API identity and endpoint |
| `…options.webhook_host` / `webhook_port` / `webhook_path` | where the webhook listens (default `127.0.0.1:8090/whatsapp/webhook`; `/health` is reserved) |
| `…options.insecure_skip_signature` | accept unsigned POSTs; only honoured when no app secret is set |
| `…options.access.mode` | `bot` (default, a number of its own) or `self-chat` (bridge only) |
| `…options.access.allow_from` | admitted senders (phone numbers or LIDs); `*` is rejected |
| `…options.access.allow_all` | **dangerous** opt-in: admit everyone, logs a loud warning |
| `…options.access.groups`, `group_allow_from`, `require_mention`, `mention_patterns`, `free_response_chats` | group chats (bridge only; the Cloud API serves direct chats) |
| `…options.access.deny_reply`, `deny_reply_interval` | optional reply to a denied sender, rate-limited per sender |
| `…options.access.self_ids`, `reply_prefix`, `forward_owner_messages` | self-chat / owner-message handling (bridge) |
| `…options.bridge.*` | Baileys bridge supervision: see [whatsapp-bridge.md](../how-to/whatsapp-bridge.md) |
| Signal: `…options.http_url`, `account`, `plain_text`, `access.allow_from` / `note_to_self` / `groups` / `group_allow_from` / `allow_all`; `credentials.account` | see [signal.md](../how-to/signal.md#configuration) |
| `routes[]` | `{topic, channel, chat}`, plus `notify: false` on a `post-office` route to keep notifications off it; see below. Post-office messages need no route: they reach every open channel |
| `notify.wolf_start_interval` | rate limit for wolf-start messages |
| `router.*` | inbound router timeouts and queue |

Daemon flags that matter here: `--channels-config`, `--workingman-agent[=auto|on|off]`,
`--acp-image`, `--sessions-root`, `--state-file`, `--wolf-host`,
`--wolf-unblock-grace`, `--wolf-idle-timeout` (`orch daemon -h`).

## Routes and topics

A *topic* is a free-form tag on an outbound message. A route says "messages with
this topic go to this chat on this channel":

- `wolf` — the daemon's wolf-start / wolf-end messages, and every relayed wolf
  answer (shown as `[wolf <work-stream>]`).
- `workingman` — reserved for the workingman agent's own messages. Replies to a
  question go back to the chat that asked it, so a route is optional.
- `post-office` — operator requests and notifications from agents
  ([Post-office messages](../explanation/channels.md#post-office-messages)). These go to **every open
  channel**, whether or not it has a `post-office` route; see
  [Which chats get post-office messages](../explanation/channels.md#which-chats-get-post-office-messages).
  A `post-office` route may set `notify: false` to receive requests but not
  notifications.
- `*` — wildcard: receives a message only when its topic has **no** exact route.
  Plain notifications (e.g. "Project blocked")
  have no topic and so reach only wildcard routes.

A topic may have several routes; each receives the message, concurrently, and one
channel failing never holds up the others. A topic with no route is not an error:
nothing is sent. The topic is shown as a `[topic] ` prefix, since neither
WhatsApp nor Signal has threads. A `chat` is a phone number for WhatsApp, and for
Signal an E.164 number, a UUID or `group:<groupId>`. For Slack it is a channel id
(`C…`, `G…`, `D…`) or a user id (`U…`, which Slack posts to as the DM with that
user, so your own id is the DM-to-self).

A Slack route's `chat` *replaces* `options.channel` as the place post-office
messages go; it is not posted to as well (`options.channel` is only the fallback
when no route names a chat; see
[Which chats get post-office messages](../explanation/channels.md#which-chats-get-post-office-messages)).
The channel reads top-level messages (`/inbox`, `#r1t8w staging`) only in
`options.channel`, while thread replies to a request are read wherever the
request was posted, so give the route the same id as `options.channel`.

## Routing rules

A message is handled by the first rule that applies.

1. **Commands.** A message that starts with `/command` is answered by the
   router itself — no LLM, and never queued behind a running turn:

   | Command | Effect |
   |---|---|
   | `/help` | list the commands |
   | `/status` | one-line summary from the daemon snapshot: projects by status, live sessions by kind, task counts |
   | `/wolf [work-stream]` | bind this chat to a live wolf: the named project's (exact name, else a unique substring), or the only one. `no wolf running` when there is none; several wolves and no name lists them |
   | `/sleepy` | bind this chat to the sleepy-head agent while it is catching up missed schedules (ACP only) |
   | `/agent` | bind the chat back to the workingman agent |
   | `/who` | show what the chat is bound to |
   | `/inbox` | list the open operator requests from agents, oldest first, with their short ids |
   | `/resume <session-id> [text]` | send a prompt, as the operator, into a live agent session, e.g. one stalled after an API error (default text "Please continue where you left off."). Replies with the queued id, then the outcome: delivered, rejected (with the reason) or expired. With no id, lists the live sessions. See [session prompts](../how-to/messaging.md#prompt-a-live-session) |

   Paths such as `/etc/hosts` are not commands; they are ordinary text.

2. **An answer to a post-office request.** A reply-to of a request's message
   (`❓ [req r1t8w] …`, found in the conversation index), or a top-level
   message starting with `#<short id>` (`#r1t8w staging`), answers that
   request; see [Post-office messages](../explanation/channels.md#post-office-messages). A `#word` that
   is not an open request's id is ordinary text.

3. **A pending permission request.** If an agent asked this chat for
   permission ([observe mode](../explanation/channels.md#observe-mode-and-permissions-chat-bound-to-a-wolf)), the message is the answer.

4. **A reply to a wolf notification.** When the message is a reply-to
   (`InboundMessage.ReplyToID`) of a message in the conversation index — the
   "🐺 wolf is running for …" start message, or an answer the router relayed
   from a wolf — the text goes to **that wolf session** as a prompt and the
   wolf's answer comes back labelled `[wolf <work-stream>]`. A reply does not
   change the chat's binding. If the wolf has ended, or the notification was
   from an earlier session of the same project, the router says so instead of
   guessing. A reply to the "😴 sleepy-head is running" message (or to an
   answer relayed from it) goes to the sleepy-head session the same way,
   labelled `[sleepy-head]`.

5. **The chat's binding.** By default the chat is bound to the **workingman
   agent**: the text is sent to it with `Ask` and its reply is sent back. After
   `/wolf` the chat is bound to a wolf and its messages go there (replies are
   labelled `[wolf <work-stream>]`) until `/agent` — or until the wolf session
   ends, at which point the chat falls back to the workingman agent and is told
   so. The message that discovered the ended wolf is *not* forwarded to a
   different agent; resend it.

## Audit events

`router_inbound`, `router_command`, `router_route`, `router_queued`,
`router_queue_full`, `router_turn_done`, `router_turn_error`,
`router_agent_down`, `router_attached`, `router_bind`, `router_binding_ended`,
`router_observe_relay`, `router_permission_asked`,
`router_permission_answered`, `router_permission_timeout`,
`router_permission_rejected`, `router_reply_unroutable`, `router_send_error`,
`router_index_error`, `router_attach_error`, `router_primed`,
`router_prime_error`, `router_postoffice_answered`,
`router_postoffice_already_closed`, `router_postoffice_not_found`,
`router_postoffice_ambiguous`, `router_postoffice_unavailable`,
`router_postoffice_error`.

The Dispatcher logs `postoffice_dispatcher_start`, `postoffice_delivered`,
`postoffice_delivery_error`, `postoffice_closed_notified`,
`postoffice_close_error`, `postoffice_index_error` and
`postoffice_dispatch_error` (ids and channel names only, never text).

Each line identifies the chat as `<channel>:<first 8 hex digits of the SHA-256
of the chat id>` and carries message *lengths*, never the message text or the
raw chat id.

## Limits

The router attaches to sessions that already exist (`acpchat.Attach` adopts the
ACP session id recorded in the session's `stream.log`); the one exception is the
workingman agent, whose session the router creates (and primes) when nobody else
has. A wolf running on the host in a terminal tab (`--wolf-host`) has no ACP session, so
`/wolf` reports that it cannot be attached. The wire behaviour of the real
`claude-acp-client` when it receives a prompt for a session this connection did
not create is the one thing that needs a live smoke test (see the `acpchat`
package comment, and steps 6 and 12 above).

## Backends and feature parity

### WhatsApp backends

Two backends, chosen per channel with `options.mode`:

| | `cloud` (default, supported) | `bridge` (unofficial) |
|---|---|---|
| Transport | Meta WhatsApp Cloud API: signed webhook in, Graph API out | Baileys linked device, run as a supervised local Node process |
| Needs | Meta app + phone-number id, public https URL (tunnel) | Node ≥ 18, a phone to scan a QR code; no public URL |
| Number | a Meta (test or business) number | your personal number (`self-chat`) or a spare one (`bot`) |
| Ban risk | none — official API | **real**: Baileys speaks the unofficial WhatsApp Web protocol; WhatsApp can disconnect or ban numbers that use it. Use a number you can afford to lose and keep traffic low |
| Setup | `orch whatsapp setup` | `orch whatsapp pair` |

### WhatsApp parity with hermes-agent

✅ supported · ➖ partly · ❌ not supported

| Feature | hermes-agent | workingman cloud | workingman bridge |
|---|---|---|---|
| Cloud API backend (webhook + Graph) | ✅ | ✅ | n/a |
| Baileys bridge backend | ✅ | n/a | ✅ (bridge vendored from hermes) |
| Setup wizard / pairing | ✅ | ✅ `orch whatsapp setup` | ✅ `orch whatsapp pair` |
| Bot mode (dedicated number) | ✅ | ✅ | ✅ |
| Self-chat mode (personal number) | ✅ | ❌ (the API never delivers it) | ✅ |
| Allowlist, default deny | ✅ | ✅ (no wildcard; `allow_all` is an explicit opt-in) | ✅ |
| Reply to unauthorised senders | pairing code, or ignore | silent by default; optional `deny_reply` | same |
| Webhook signature + verify handshake | ✅ | ✅ | n/a |
| Group chats | ✅ | ❌ (direct chats only) | ✅ (`groups`, `group_allow_from`, mention gating) |
| Text in / out | ✅ | ✅ | ✅ |
| Markdown → WhatsApp formatting, 4096-char chunking | ✅ | ✅ | ✅ |
| Quoted replies (reply-to) | ✅ | ✅ — also how a wolf message is answered | ✅ |
| Typing indicator | ✅ | ✅ | ✅ |
| Read receipts | ✅ | ❌ not sent | ➖ opt-in (`send_read_receipts`) |
| Images, voice, documents | ✅ | ➖ captions kept, media not downloaded or sent | ➖ same |
| Voice transcription | ✅ | ❌ | ❌ |
| Polls, locations, interactive buttons | ✅ | ❌ (permission prompts are plain text: reply `yes`/`no`) | ❌ |
| Message batching (debounce) | ✅ | ❌ one turn at a time per chat, bounded queue | ❌ |
| Tool-progress messages | ✅ | ❌ only the agent's final text segment is sent | ❌ |
| Template messages outside the 24 h window | n/a | ❌ typed error (`ErrOutsideServiceWindow`), audit-logged | n/a |
| Session survives restarts | ✅ | n/a (stateless) | ✅ (`~/.workingman/whatsapp/session`) |

What is specific to workingman: the **wolf channel** (topic `wolf`: start/end
messages, reply-to routing, `/wolf`, relayed tool-permission requests), the
**workingman agent** (an ACP session in its own sandbox; the orch roots, daemon
snapshot, audit log and agent sessions are mounted read-only, except the roots,
which are writable only for creating new `project.md` / intake files), the
commands `/help /status /wolf /agent /who`, and the redaction of every outgoing
reply. The WhatsApp numbers allowed to talk to the daemon are an allowlist;
nothing else reaches an agent.

### Signal parity with hermes-agent

How Signal differs from WhatsApp is tabulated in
[how-to/signal.md § Differences from WhatsApp](../how-to/signal.md#differences-from-whatsapp).

✅ supported · ➖ partly · ❌ not supported

| Feature | hermes-agent | workingman |
|---|---|---|
| signal-cli HTTP daemon: SSE in, JSON-RPC out | ✅ | ✅ |
| Setup wizard | ✅ `hermes gateway setup` | ✅ `orch signal setup` (validates signal-cli and the account) |
| Allowlist, default deny | ✅ | ✅ (no wildcard; `allow_all` is an explicit opt-in) |
| Unknown sender → pairing code | ✅ | ❌ silent denial |
| Group chats | ✅ (`*` allowed) | ➖ only listed groups, and the sender must be allowlisted |
| Note to Self, echo protection | ✅ | ✅ (opt-in) |
| Quoted replies | ✅ | ✅ in direct chats — also how a wolf message is answered |
| Native formatting, 8000-char chunking | ✅ | ✅ |
| Typing indicator | ✅ | ✅ |
| Reconnect with backoff | ✅ | ✅ (2s → 60s) |
| Phone-number redaction in logs | ✅ | ✅ (`***4321`) |
| Attachments, voice, reactions | ✅ | ❌ text only |
| Tool-progress messages | suppressed | ❌ only the agent's final text segment is sent |

The security model matches WhatsApp: only allowlisted numbers reach an agent,
and the signal-cli data directory (account keys, `~/.local/share/signal-cli/`
by default) must be kept private. Both channels can be enabled at once.
