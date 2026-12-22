# Set up the Slack channel

The Slack channel lets you answer post-office requests, and talk to the
workingman agent, from Slack. It is one of the transports in
[channels.md](../channels.md), behind the same registry, routes and router as
Signal and WhatsApp.

It has no Slack app or token of its own: it talks to the **Slack MCP** behind
the host's standalone-codemode gateway (`internal/channels/slack`; design:
[messaging-design.md §6](../../explanation/messaging-design.md#6-slack-channel)).
The channel mints its own static sub-gateway over the `slack` catalog server
(record `~/.workingman/gateways/daemon/orch-slack.json`, deleted on shutdown)
and the gateway's host header script is the authentication. Slack is a **work
setup only** channel: `mcp-servers-personal.json` has no Slack entry.

Contents: [Configuration](#configuration) ·
[What is different about Slack](#what-is-different-about-slack) ·
[Setting it up: `orch slack`](#setting-it-up-orch-slack) ·
[How the channel uses the Slack MCP](#how-the-channel-uses-the-slack-mcp) ·
[Smoke test](#slack-smoke-test) · [Troubleshooting](#troubleshooting)

## Configuration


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

Unknown options are rejected, and so is any `credentials:` block. The
`channels.yaml` keys common to every channel, routes and topics are in
[reference/channels-config.md](../../reference/channels-config.md).

## What is different about Slack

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

## Setting it up: `orch slack`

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
  `orch-slack-<name>`).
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

## How the channel uses the Slack MCP

What the `slack` server gives the channel, and the limits the design works
around. This was measured against the real server (research date 2026-11-20)
and is what `internal/channels/slack` is built on.

**Tools.** The gateway serves the Slack tools under a backend prefix
(`slack_xaa-slack_send_message`, not the catalog name `slack`), so the channel
resolves each one from `tools/list` by suffix rather than hard-coding the
prefix. The daemon uses four:

| Tool | What the channel does with it |
| --- | --- |
| `slack_send_message` | Post at top level, or as a thread reply (`thread_ts`). The only tool that answers in JSON: `message_context.message_ts` and the **resolved** `channel_id` (a user id comes back as its `D…` DM), which become the message id `<channel_id>:<ts>`. |
| `slack_read_channel` | Top-level history from a cursor, with each message's `Thread: N replies` count: the cheap signal that a watched request has new replies. |
| `slack_read_thread` | A request's parent plus the replies newer than `oldest` (exclusive), so "last ts seen" is a cursor that needs no dedup. |
| `slack_add_reaction` | Mark a request ✅ answered, ⌛ expired or 🚫 cancelled. |

`orch slack setup` also uses `slack_read_user_profile` (who posts are made as)
and `slack_list_user_channels` (the conversation picker).

**Text, not JSON.** The read tools answer in a markdown-ish "detailed" text
format (`Message TS:` lines, `From: Name <email> (U…)`, `Thread: N replies`).
The channel always asks for `response_format: detailed` (`concise` drops the
`Message TS` lines) and parses it (`parse.go`, golden-file tests under
`testdata/`). The format is the remote server's presentation layer, not a
contract: when a non-empty response has no `Message TS:` line, the channel
logs loudly and falls back to reading each watched thread until the text
parses again.

**What the server cannot do**, and what the channel does instead:

- **No push.** The server advertises only `listChanged`; there is no resource
  subscription and no Slack events. Inbound is polled every `poll_interval`.
- **No edit, no delete, no reaction removal, no "who reacted".** "Answered
  elsewhere" is a thread reply plus a reaction; a human reaction is not read
  as an answer.
- **Posts are made as you.** The token is your own user token, so the author
  of the daemon's posts and of your replies is the same user. The Slack MCP
  appends a `*Sent using* <@…|Slack MCP>` trailer to every post, but any other
  Slack MCP client you run adds it too, so the channel relies on its sent set
  to tell the two apart. The trailer is only a hint: it marks `orch slack
  test` posts for the poll to skip, and narrows the lookup for a send whose
  response was lost.
- **Concurrent calls fail.** Parallel calls regularly fail with
  `header script failed: …fetch-mcp-headers-xaa.sh exited with status 1`, while
  sequential ones succeed. The failure happens before the request leaves the
  gateway, which is why one worker runs every call and even a send is retried.
- **No rate-limit information.** The MCP reports none; behind it are Slack's
  Web API tiers on the user token. The 20 s default poll, one call per
  interval plus one per thread with new activity, stays well inside them.

## Slack smoke test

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
   [messaging-design.md](../../explanation/messaging-design.md)). The command prints your reply and
   `round trip works`, and the post gets a ✅.
6. [ ] Start the daemon (`orch daemon --root <dir> --acp-image <image>`). `orch slack
   status` now shows the daemon gateway as still registered, and the
   conversation id resolved to your `D…` DM.
7. [ ] Run `orch slack test --no-wait` with the daemon running: the
   workingman agent does **not** answer the test message.
8. [ ] Write a top-level message such as `/inbox` in the conversation: within
   one poll interval (20 s) the router answers it in Slack.
9. [ ] Have a task with `static_mcps: [post-office]` call `send_request` (or
   use the TUI-inbox steps in [Post-office messages](../../explanation/channels.md#post-office-messages)):
   the `❓ [req …]` post appears; `orch slack status` lists it as an open
   watched request. Reply in its thread: the agent gets the answer, the
   thread gets `✅ Sent to <sender>`, and status shows it closed.
10. [ ] Answer a second request from the TUI instead: the Slack post gets
   `✅ Answered via tui: …` in its thread and a ✅ reaction. A later reply in
   that thread gets `This request is already closed (answered via tui).`
11. [ ] Stop the daemon: `~/.workingman/gateways/daemon/orch-slack.json` is
   gone, and `orch slack status` says no daemon gateway is recorded.

## Troubleshooting

| Symptom | Likely cause / fix |
|---|---|
| `orch slack setup` / `status` cannot mint a gateway, or the slack server has 0 tools | standalone-codemode not running at `gateway_url`, the catalog has no `slack` (work setup only), or its backend failed to attach (re-run after a minute) |
| Requests are posted but answers are ignored | the answer was not a **thread** reply, its author is not in `allow_from` (`channels.log`: `dropped message from a sender not in allow_from`), or the request is older than `watch_ttl`; `orch slack status` shows the watch list |
| `channels.log` says the read_channel text could not be parsed | the Slack MCP changed its text format; the channel keeps answering requests by reading each watched thread, but fresh top-level messages are not picked up until the text parses again |
| `header script failed` errors in `channels.log` | expected occasionally and retried; if every call fails, the host header script itself is broken (run it by hand) |
| Your phone does not notify you about the daemon's posts | posts are made as you; keep Signal, WhatsApp or the TUI for alerts |

Problems common to every channel (config errors, the workingman agent not
starting) are in [channels.md](../channels.md#troubleshooting).
