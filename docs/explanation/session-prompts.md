# Session prompts: sending a turn into a live agent session

A **session prompt** is a message addressed to a live agent session rather
than to a person or a registered agent. The workingman daemon delivers it into
the session's ACP socket (`<sessions-root>/<session-id>/agent.sock`) as a new
`session/prompt` turn, as if the operator had typed it in the session's TUI tab.
This page explains the design and the reasons behind it. The operator's steps
are in [how-to/messaging.md](../how-to/messaging.md#prompt-a-live-session), and
what the wolf and the workingman agent are told is in [agents.md](../reference/agents.md)
(§5, §8 and "Messaging capability").

Contents: [The problem](#the-problem) · [The channel: a post-office recipient](#the-channel-a-post-office-recipient) ·
[Who may send](#who-may-send) · [Delivery](#delivery) ·
[Mid-turn: queue, don't reject](#mid-turn-queue-dont-reject) ·
[Outcomes](#outcomes) · [Visibility: stream.log and audit](#visibility-streamlog-and-audit) ·
[Stalled sessions](#stalled-sessions) · [Entry points](#entry-points) ·
[Limits](#limits) · [Code](#code)

## The problem

A task agent sometimes stops after an API error. In one case, task
`build-gdoc-sync-tool` hit `API Error: 401 Token Expired`, and the audit log
showed:

```
session_prime_turn_error ... err="acpclient: session/prompt: Authentication required"
```

The session was still marked `running`, so the task looked busy. The only
recovery was to kill the agent and re-run the task, which threw away its
conversation and everything it had worked out. What was needed was a way to
say "please continue" to the session that already existed.

## The channel: a post-office recipient

There were two candidate channels:

1. a new post-office recipient, `session:<session-id>`, or
2. a file the daemon watches, such as `<root>/<work-stream>/inbox/<session-id>.md`.

We chose the **post-office recipient**. A session prompt is a post-office
request whose `recipient` is `session:<session-id>`, for example
`session:task-build-gdoc-sync-tool`. Agents send it with the `prompt_session`
tool (a shorthand for `send_request` to that recipient). The operator's CLI and
the `/resume` chat command write the same record into the post-office store.

Post-office already has everything a prompt into someone else's conversation
needs. A file drop has none of it:

| Need | post-office recipient | daemon-watched inbox file |
|---|---|---|
| **Authenticated sender** | The sender is never a tool argument. post-office derives it from the calling sandbox's gateway record and that sandbox's live `session.json` (kind, project, task), so the sender rule can trust it. | Anyone who can write the directory can drop a file, and its contents can claim to be from anyone. Every task agent writes to the orch roots through its mounts, and the workingman agent writes all of them, so the sender rule could not be enforced. |
| **Durability** | Each message is a JSON file under `~/.workingman/post-office/`, written atomically. It survives a daemon restart, and a restarted daemon picks up every unclaimed prompt again. | Also a file, but a half-written or hand-edited one needs its own atomic-write and parse rules. |
| **Expiry** | Every message has `expires_at` (one hour by default for a session prompt), and post-office's expirer closes it. A stale "please continue" is never sent hours later. | It would need its own expiry and cleanup. |
| **Outcome** | The daemon records `delivered` or `rejected` (with a reason) with `Store.Claim`. The sender reads it with `wait_for_response` / `check_response`, and can withdraw an undelivered prompt with `cancel_request`. | The sender learns nothing unless we invent a results directory. |
| **Audit** | Each message has an id that ties the post-office record to the daemon's `session_prompt_*` audit events. | It would need its own ids. |
| **Reach** | The wolf and the workingman agent already have post-office on their gateways (`runner.MCPServersFor`), and the operator has the TUI, the CLI and chat. | The wolf can only write its own project's control directory, so it could not reach every session. |

The cost is that delivery depends on post-office's store and on the daemon
watching it. Agents need post-office running to send. The operator's CLI and
the router write the store directly, so they do not.

## Who may send

`postoffice.MaySendSessionPrompt` allows:

- the **operator** (`postoffice.OperatorSender`): `orch session prompt` and
  the router's `/resume`. No post-office caller can be the operator.
- the **wolf** (agent kind `wolf`).
- the **workingman agent** (agent kind `workingman` in sandbox
  `workingman-agent`).

Ordinary task agents may not, unless they are explicitly allowed. post-office's
`--session-prompt-senders` takes a comma-separated list of extra agent kinds
or sandbox names. The rule is checked twice:

- **At send time**, by post-office. A caller who is not allowed does not see
  `prompt_session` in `tools/list`, and a `send_request` to a `session:`
  recipient from that caller is rejected (`only the operator, the wolf and the
  workingman agent may prompt another session`). A malformed id, a
  `send_notification` to a session (a prompt needs an outcome, so it must be a
  request), and a prompt to the caller's own session are rejected too.
- **At delivery**, by the daemon, against the sender recorded in the message.
  This catches a record written to the store some other way. It is rejected
  with `sender not allowed`.

## Delivery

The daemon watches the post-office inbox and outbox, and also rescans every
second. It takes each open, unclaimed message with a `session:` recipient once.
Then:

1. **Validate.** A malformed recipient, a message that is not a request, or a
   disallowed sender is rejected at once.
2. **Liveness.** Only a live session gets a prompt. Live means: `session.json`
   exists with status `running`, `agent.sock` exists, and the daemon tracks
   the session or it is one of the persistent kinds (wolf, workingman,
   step-up, sleepy-head, concierge). A session the daemon tracks that is still
   `starting` waits. An unknown, ended or failed session is rejected with
   `session not live`, and so is every prompt still queued for a session that
   ends.
3. **Queue.** The prompt joins that session's FIFO queue
   (`session_prompt_queued`, with `ahead=` the number of prompts in front of it).
   Each session has a single worker, so only one prompt is delivered at a time.
4. **Wait for idle.** See the next section.
5. **Send.** The worker attaches with `acpchat` and adopts the existing ACP
   session (never `session/new`, which would start an empty conversation).
   It claims the message `delivered` (`postoffice.DeliveredResolution`), bumps
   `prompt_count` in `session.json`, and sends the body as a `session/prompt`
   with sender attribution in `_meta` (`workingman/sender`,
   `workingman/injected: true`). It stays attached until the queue is empty,
   then disconnects at the end of the last turn.

The claim comes **before** the send. A prompt that was in flight when the daemon
stopped is therefore never sent twice. If the daemon crashed between claiming
and sending, the prompt is lost; a duplicate "please continue" would be worse.

## Mid-turn: queue, don't reject

A prompt for a session that is **mid-turn is queued**. It is delivered when the
session is next idle between turns. It is not rejected.

- *Why queue.* The sender cannot know when a turn will end, and "you're busy,
  try again" would only make every sender write the same retry loop. The
  message already has an expiry, so a queued prompt cannot wait for ever. The
  sender can still `cancel_request` it.
- *Why not interrupt.* Sending a second `session/prompt` during a turn would
  interleave two turns in one conversation. Cancelling the running turn would
  discard the agent's work. Neither is what "please continue" means.

A session is **idle** when all of these hold:

- its opening turn has ended (`prompt_count` is at least 1; the opening prompt
  is never this path's to send);
- its `stream.log`, which records every client's `session/prompt`
  (`_workingman/prompt` lines) and every agent answer, has no prompt still
  waiting for an answer;
- the daemon's own attachment has not seen another client's turn begin
  without ending.

When the daemon sees a turn end, the queue wakes. A queued prompt that expires
is closed by post-office as `expired`, and one the sender cancels as
`cancelled`. The daemon drops both (`session_prompt_dropped`).

A turn that starts in the moment between the idle check and the send can still
overlap the injected one. The bridge serializes the frames, so the agent sees
two prompts back to back.

## Outcomes

Every prompt the daemon takes ends in one terminal state:

| Outcome | Recorded by | What the sender sees |
|---|---|---|
| `delivered` | daemon | `status: delivered`, `delivered_at` |
| `rejected` | daemon | `status: rejected`, `reason`: `session not live`, `sender not allowed`, `malformed recipient` or `not a request` |
| `expired` | post-office's expirer | `status: expired` |
| `cancelled` | post-office (`cancel_request`) | `status: cancelled` |

`status: pending` is not an outcome. It means the prompt is accepted and queued.
Nobody *answers* a session prompt: `Message.Allows` restricts it to these four
outcomes.

## Visibility: stream.log and audit

**stream.log.** The acp-wrapper bridge records every `session/prompt` a client
sends, not just the agent's side. It writes the prompt as an extension
notification rather than the raw request. The raw request's top-level `id` and
`params.sessionId` would look like a response, or like the session's newest id,
to the log's other readers:

```json
{"jsonrpc":"2.0","method":"_workingman/prompt","params":{
  "sender":"wolf","injected":true,"request":{…the raw session/prompt…}}}
```

The TUI replays these lines as prompt blocks. The operator watching the
target's tab sees the injected turn and who sent it.

**Audit log.** The body is never logged. Every event carries
`sender=<display> target=<session-id> msg=<id>`:

| Event | When |
|---|---|
| `session_prompt_queued` | accepted for delivery (`ahead=`) |
| `session_prompt_injected` | sent into the session |
| `session_prompt_rejected` | refused (`reason=`) |
| `session_prompt_dropped` | closed while queued (`outcome=expired\|cancelled`) |
| `session_prompt_turn_error` | the injected turn failed (`err=`) |
| `session_prompt_error` | the daemon could not read the store or claim a message |

`/resume` adds its own audit events: `router_resume_queued`,
`router_resume_outcome`, `router_resume_unknown_session` and
`router_resume_error`.

## Stalled sessions

The motivating case needs one more piece: an agent must still be there to
prompt. A one-shot session normally ends when the daemon's primer disconnects
at the end of the opening turn (the wrapper runs `--exit-when-empty`). So a
session whose opening turn failed would end straight away.

When the turn error is an auth or API error, the primer classifies it as
`auth`, `rate_limit`, `overloaded` or `api_error` and stays attached instead.
It holds the session for a grace period (2 hours by default, `WithStallGrace`)
and marks it **stalled** in the snapshot's `sessions[]`: `stalled: true`,
`stalled_reason`, `stalled_error`, `stalled_at`, `stalled_until`. The reaper
does not idle-reap a stalled session. The hold ends when a later turn ends
normally (`session_unstalled why=resumed`), when the grace runs out
(`session_stall_expired`), when the session ends (`session_unstalled
why=session_gone`), or when the daemon stops. A resume turn that fails again
(`session_stall_turn_failed`) restarts the grace. See
[reference/state-snapshot.md](../reference/state-snapshot.md#stalled-sessions).

Together, these give the resume loop:

1. `stalled: true` in the snapshot, or `session_prime_turn_error` in the
   audit log.
2. Fix the cause if it is still there (refresh the token, wait out the outage).
3. Send a session prompt to that session id.
4. It is delivered at once (a stalled session is idle). The agent carries on
   with its conversation intact, and the stall clears.

**Resume or re-run?** Resume while the session is live and the cause was
transient or has been fixed. Re-run the task when the prompt is rejected as
`session not live`, when resumes keep failing, when the fix needs a new sandbox
(credentials and mounts are set when the sandbox is created), or when the
agent's work itself went wrong.

## Entry points

| Sender | How |
|---|---|
| Operator, shell | `orch session prompt [--wait] [--expires D] <session-id> [text...]` |
| Operator, chat | `/resume <session-id> [text]` to the router (WhatsApp, Signal, Slack) |
| Wolf, workingman agent | post-office `prompt_session` (`session_id`, `text`), or `send_request` with `recipient: "session:<id>"` |

With no text, the CLI and `/resume` send `router.DefaultResumeText`, "Please
continue where you left off."

## Limits

- **Extra senders are only half configurable.** post-office takes
  `--session-prompt-senders`, but the daemon's copy of the list
  (`daemon.WithSessionPromptSenders`) has no `orch` flag yet. A task agent
  allowed by post-office alone is still rejected at delivery with `sender not
  allowed`.
- **Only the opening turn is detected as stalled.** The stall check runs in the
  primer, which only drives a session's opening turn. A later turn that fails
  the same way is not marked stalled, though the session can still be prompted
  while it is live.
- **Overlap at the idle edge**, as described above.

## Code

| Piece | Where |
|---|---|
| Recipient form, sender rule, outcomes | `internal/postoffice/session.go` |
| `prompt_session`, send-time checks | `internal/postoffice/mcpserver` (`server.go`, `tools.go`) |
| Delivery, queue, liveness, audit | `internal/daemon/session_prompt.go` |
| Stall detection and hold | `internal/daemon/stall.go`, `priming.go` |
| `_meta` attribution, `_workingman/prompt` records | `internal/acpclient/prompt_record.go`, `internal/acpwrapper/bridge.go` |
| Operator CLI | `cmd/orch/session_prompt.go` |
| `/resume` | `internal/router/commands_resume.go` |
| Agent instructions | `internal/prompts/templates/wolf.tmpl`, `workingman.tmpl` |
