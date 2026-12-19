# Messaging channels: architecture and design

How the daemon's messaging channels (WhatsApp, Signal, Slack), the router and
the post-office Dispatcher fit together, and why the defaults are what they
are. To set a channel up, see the how-to guide
[channels.md](../how-to/channels.md); the config keys, routes, routing rules
and audit events are in [reference/channels-config.md](../reference/channels-config.md).

## Architecture

```mermaid
flowchart LR
    phone([Owner's phone])

    subgraph meta["Meta (WhatsApp cloud mode)"]
        graphapi[Graph API]
        hook[Webhook delivery]
    end
    tunnel[[HTTPS tunnel<br/>cloudflared / ngrok / tailscale]]

    signalsvc[(Signal service)]
    sigcli["signal-cli daemon<br/>--http 127.0.0.1:8080"]

    subgraph orch["orch daemon (host)"]
        direction TB
        chan["whatsapp channel<br/>webhook :8090 + Cloud client<br/>(or the Baileys bridge)"]
        sigchan["signal channel<br/>SSE in, JSON-RPC out"]
        policy{"access policy<br/>per channel, allowlist, default deny"}
        router["router<br/>commands, reply-to, binding"]
        index[("conversation index<br/>channel-conversations.json")]
        notify["wolf start/end<br/>notifications"]
        daemon["daemon<br/>state machine + snapshot"]
        acpchat["acpchat<br/>(joins a live ACP session)"]
    end

    subgraph sandboxes["sbx sandboxes (one ACP session each)"]
        wolf["wolf agent<br/>per blocked project"]
        wm["workingman agent<br/>observer<br/>(+ edits project/task files on request)"]
    end

    phone <--> graphapi
    phone <--> signalsvc
    signalsvc <--> sigcli
    hook --> tunnel --> chan
    sigcli -->|"SSE events"| sigchan
    sigchan -->|"JSON-RPC send"| sigcli
    chan -->|"signed POST, verified"| policy
    sigchan --> policy
    policy --> router
    router --> acpchat
    acpchat <-->|"unix socket agent.sock"| wolf
    acpchat <-->|"unix socket agent.sock"| wm
    router -->|"replies"| chan
    router -->|"replies"| sigchan
    daemon -->|"project blocked: launch"| wolf
    daemon --> notify
    notify -->|"send + register message id"| chan
    notify -->|"send + register message id"| sigchan
    notify --> index
    router -->|"reply-to lookup"| index
    daemon -. "snapshot.json, audit log,<br/>sessions (read-only mounts)" .-> wm
    chan -->|"send"| graphapi
```

Two things to keep in mind:

- The daemon never runs the agents' conversations itself. Each agent is a
  persistent ACP session (`acp-wrapper --persistent`) in its own sandbox; the
  router *attaches* to it (`acpchat.Attach`) over the session's unix socket,
  exactly as the TUI does, so the TUI, the daemon and the phone all share one
  conversation.
- Only messages that pass the channel's access policy reach the router. The
  router does no authorisation of its own.
- Channels are independent transports behind one registry: WhatsApp and Signal
  can run at the same time.

## Post-office messages

Agents with the `post-office` MCP send the operator **requests** (which
expect an answer) and **notifications** (which do not). They are files under
`~/.workingman/post-office/` (design: [messaging-design.md](messaging-design.md)
§2–§5; operator guide: [messaging.md](../how-to/messaging.md)). The orch TUI inbox
reads them directly; when channels are configured, the daemon's
**Dispatcher** (`internal/postoffice/dispatch.go`, started by
`daemonChannels.start`) also sends them to the phone.

**Outbound.** Every operator message in `inbox/` without a
`deliveries/<id>.json` is rendered and sent on topic `post-office` to every
open channel (see below):

```
❓ [req r1t8w] task fix-ci (workingman-messaging)
Which bucket for the export?

…body…

Options: 1) staging  2) prod
Reply to this message, or send #r1t8w <answer>. Expires in 24h.
```

Notifications start with `📣 [note …]` and have no last two lines. Messages
to agents (Step-Up) are never sent to channels. Each route's outcome is
recorded in `deliveries/<id>.json` (which the TUI shows as "sent to signal,
whatsapp"), and each sent request's message ids are registered in the
conversation index as kind `post-office`. A failed send is retried after 30 s,
2 m and 10 m, then recorded as failed; the other routes are not held up. A
daemon restart mid-send can cause at most one duplicate post per channel. The
Dispatcher passes over the whole store on startup, and on every change (with
a 5 s poll as fallback), so nothing sent or closed while it was down is
missed.

### Which chats get post-office messages

Every new operator message — request or notification — goes to every channel
the daemon started, once per chat. Precedence is per channel, so a
`post-office` route on one channel never silences another. For each channel the
first of these that names a chat is used:

1. its `post-office` routes (a route that is configured but whose channel did
   not start is still tried, so the failure is recorded and retried);
2. its `*` routes;
3. the chats of its routes for other topics (`wolf`, `workingman`, …) — what
   `orch signal setup` and the WhatsApp guide write;
4. the chat the channel's own options name: Slack's `options.channel`;
   Signal's first `access.allow_from` number, or the account with
   `note_to_self`; WhatsApp's first `access.self_ids` (self-chat) or
   `access.allow_from` (bot) entry;
5. the chats the channel has received an admitted message from since the
   daemon started.

Only the first step that names a chat is used, so a Slack `post-office` route
to your user id (the DM-to-self) means nothing goes to a different
`options.channel`. To use a channel, point the route at that channel's id.

A `notify: false` route still keeps notifications off its chat: they do not
fall through to steps 2–5. A message no open channel has a chat for yet is
audit-logged once as `postoffice_no_route` and sent on a later pass, for
example once the operator messages the daemon. The daemon's inbox arrival
notices for agent mail (`📬 new request from …`) follow the same rules.

**Answering.** Reply to the request's message, or send `#<short id> <answer>`
from anywhere in the chat. The router claims the request (`Store.Claim`,
first answer wins) and replies `✅ Sent to <sender>`. If the request had
options, `1`, `2` … or the option's text select it; any other text is still a
valid answer. If someone answered first (in the TUI, or another channel), or
the request was cancelled or has expired, the reply says so (`Already
answered via tui.`) and nothing is sent to the agent. `/inbox` lists what is
still open.

**Closing notes.** When post-office finalises a request (it appears in
`done/`), every *other* delivery gets a reply to its original message:

- `✅ [req r1t8w] Answered via <tui|signal|…>: <first 200 characters>`
- `⌛ [req r1t8w] No longer needed — <the sender's reason>`
- `⌛ [req r1t8w] Expired — the agent stopped waiting`

The chat that answered gets no note. A channel that implements the optional
`channels.Resolver` interface ([Slack](../how-to/channels.md#slack): a thread reply plus a reaction) is
resolved through it instead of a plain reply. Notifications get no closing
note. Once every note is sent, the record is marked `closed_notified`, and it
is removed 30 days later.

## Observe mode and permissions (chat bound to a wolf)

- Anything the wolf says while someone **else** drives it (the TUI user typing
  into the same ACP session) is relayed to every chat bound to it, labelled
  `[wolf <work-stream>]`. The router's own turns are not repeated.
- The wolf's tool-permission requests are put to the chat:

  ```
  [wolf alpha] 🔐 Permission needed: Run `git push`
  1) Allow once
  2) Always allow
  3) Reject
  Reply yes or no (or an option number). I'll reject it if there's no answer in 2m.
  ```

  The chat's next message answers it: `yes`/`ok`/`allow` (allow once),
  `always`, `no`/`deny`/`stop` (reject), an option number, or an option's own
  name. Anything else is not consumed as an answer; the router asks again. An
  unanswered request is **rejected** after `router.permission_timeout`
  (default 2m), and a request with no chat to ask — nobody is bound to the wolf
  and no turn of the router's is in flight — is rejected at once. A permission
  request raised while the router's own turn is waiting for the agent is asked
  of that chat, and the answer bypasses the queue.

## Robustness

- **One turn at a time per chat**, through a bounded queue
  (`router.queue_size`, default 5). A message that arrives while a turn runs is
  acknowledged ("The agent is busy with your previous message; yours is queued
  (#1)"); past the bound it is dropped with a message. Turns for the same
  agent from different chats are serialised too.
- **Slow turns.** The typing indicator is shown (channels with one, refreshed
  every 20s), and a turn still running after `router.thinking_after` (default
  10s) gets a single "…thinking" message.
- **Turn timeout** — `router.turn_timeout` (default 5m): the agent is asked to
  cancel and the chat gets a friendly message with whatever text had arrived.
- **Agent down.** While the daemon has no live workingman agent (starting, or
  being relaunched after a crash) the reply is immediate: *"The workingman agent
  is starting up, try again in a minute."* The same reply is used when the
  session is listed but cannot be attached to yet. Nothing hangs.
- **Long replies** are cut at 12000 characters, and split by the channel's own
  chunking: WhatsApp splits under 4096 characters inside `Send`; a channel
  implementing `channels.Chunker` is split by the router instead.
- **No secrets echoed.** Every reply, permission prompt and error passes
  through `audit.Redact` (the same helper the state snapshot uses): tokens, API
  keys, passwords, bearer headers, URL credentials and private-key blocks
  become `[REDACTED]`. Only the agent's final text segment is sent, not its
  tool-call narration.

## Router wiring

The `router:` block of `channels.yaml` (see the configuration reference) is
optional.

The router is created when the daemon starts its channels
(`daemonChannels.start` in `cmd/orch/channels.go`), after the wolf-start wiring,
and is closed with them. It reaches the daemon through `router.Source`
(`WorkingmanAgentSession`, `WolfSessions`, `StatusSummary`) and the ACP
sessions through `acpchat.Attach`.

## Security model

This channel lets a phone drive an agent that can read your orch state, so every
default is fail-closed.

- **Allowlist, default deny.** A zero-value config, an empty `allow_from`, a
  missing self id or an unknown chat type all deny. `*` is rejected in
  `allow_from`; the only way to admit everyone is the explicit, loudly-logged
  `allow_all: true`. A denied sender gets no reply (unless `deny_reply` is set),
  and denials are logged with the reason and a masked id, never the message
  text. Ids are normalised (`+1 (555) 123-4567`, `15551234567@s.whatsapp.net`,
  LIDs) the way hermes-agent does, so formatting cannot bypass the list.
- **Authenticated webhook.** Every POST must carry a valid `X-Hub-Signature-256`
  (HMAC-SHA256 of the raw body keyed by the app secret, constant-time compare);
  otherwise `401`. The webhook refuses to start without an app secret unless
  `insecure_skip_signature` is set. Bodies are capped at 3 MiB, messages are
  de-duplicated by `wamid`, and the subscription handshake compares the verify
  token in constant time. The listener binds loopback by default and warns when
  bound elsewhere.
- **Scoped agent sandbox.** The workingman agent runs in its own sbx sandbox
  whose writable mounts are a scratch directory and the orch roots; the
  state-snapshot directory, the audit-log directory and the ACP sessions root
  are mounted `:ro` (the mount enforces it — the prompt does not; an audit-log
  directory inside a root is covered by the root's writable mount instead). It
  has no GitHub or other secrets and no extra network policy. It edits
  `project.yaml` / `tasks/*.yaml` and creates `project.md` / `intake/*.md`, but
  only on request and after confirming the change with the human — the prompt is
  the guard there. Anyone who can message it can therefore change project
  state (but nothing on the host: no push, no wsp, no cleanup or archive), so keep the
  channel allowlist to people you would hand the TUI. The wolf is sandboxed too and can only write its project's control
  directory (+ its worktree). The workingman agent is told its replies go out
  over a phone messenger (short, plain text, no secrets).
- **Tool permissions are asked, not assumed.** When a wolf raises a permission
  request, the router puts it to the bound chat; no answer within
  `router.permission_timeout` (or nobody to ask) is a **rejection**.
- **Secrets handling.** Credentials are references (`env` / `0600` secrets file);
  inline values are a config error. They are held in a `channels.Secret` that
  prints as `[REDACTED]` through `fmt`, JSON and `slog`; the Cloud client scrubs
  the token from errors. Everything the router sends back, and every audit line,
  passes through `audit.Redact` (tokens, API keys, passwords, bearer headers,
  URL credentials, private-key blocks). Router audit lines identify a chat by a
  short hash and carry message *lengths*, not text. Keep the secrets file
  **outside** the directories mounted into the workingman agent (the default
  `~/.workingman/secrets.yaml` is), and note that `channels.log` lives beside the
  audit log, which that agent can read.
- **24-hour window (WhatsApp only).** Meta only lets a business message a user who wrote in the
  last 24 hours (templates excepted; the daemon sends none). A wolf-start message
  to a chat that has been silent for a day fails with a typed error
  (`channel_send_error` in the audit log) rather than being dropped silently.
