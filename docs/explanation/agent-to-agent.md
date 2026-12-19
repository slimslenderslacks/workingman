# Agent-to-agent interactions

A survey of the ways one workingman agent talks to another today. There are
only a few, and all of them go through post-office: a message is a durable
file in `~/.workingman/post-office/`, and agents create and read it with the
post-office MCP tools on their sandbox's gateway. Nothing else carries
messages between agents: no shared socket, no direct calls. The design is in
[messaging-design.md](messaging-design.md). This page only lists who talks to
whom, and why.

The last section sketches how the same traffic could be modelled with
[A2A](#modelling-it-as-a2a) (the Agent2Agent protocol).

## The building blocks

**Capability.** An agent can use post-office only when its gateway was minted
with the `post-office` server (`runner.PostOfficeMCP`). That happens for:

- the ephemeral kinds in `runner.EscalationKinds` (review, archive, project,
  planning, task, commit, wolf, concierge), when an MCP gateway is configured
  (`Runner.MCPServersFor`). Their prompts only tell them to escalate to the
  operator (`escalation.tmpl`), except where noted below;
- the workingman agent (also in `MCPServersFor`) and the Step-Up agent (its
  only server);
- a task whose `static_mcps` lists `post-office`. The planning prompt adds it
  when a task may need to ask the operator or another agent, such as
  `step-up`;
- a schedulable `ix-<name>` sandbox, which gets it forced into its
  `static_mcps`.

`mcp-add` cannot attach post-office later. The sleepy-head agent never has it.

**Identity.** The sender is never a tool argument. post-office derives it from
the calling gateway (`mcpserver.Resolver`): the sandbox's newest live session
gives the agent kind, project and task; `workingman-agent`, `step-up` and
`sleepy-head` are known by their fixed sandbox names; an `ix-` sandbox, which
has no session, is found in the daemon's interactive registry and becomes
`{agent: "interactive", sandbox: "ix-<name>"}`.

**Recipients.** `recipient` is one of:

| Recipient | Who receives | Defined in |
|---|---|---|
| empty or `operator` | the human: TUI inbox and every open channel | `postoffice.RecipientOperator` |
| `step-up` | the Step-Up agent, sandbox `step-up` | `mcpserver.DefaultRecipients` |
| `workingman-agent` | the workingman agent, sandbox `workingman-agent` | `mcpserver.DefaultRecipients`, `RecipientWorkingmanAgent` |
| `concierge` | the concierge, sandbox `sandbox-concierge` | `mcpserver.DefaultRecipients`, `RecipientConcierge` |
| `ix-<name>` | a concierge-opened interactive sandbox; only the concierge may send to it | `postoffice.InteractivePrefix`, `Server.recipientSandbox` |
| `session:<session-id>` | a live ACP session, as a new turn; only some senders | `postoffice.RecipientSessionPrefix`, `MaySendSessionPrompt` |

Any other name is rejected. A recipient cannot send to itself.
[schedulable-sandboxes.md §4.4](schedulable-sandboxes.md#44-who-may-send-to-whom)
has the full sender/recipient matrix.

**Tools.** Any caller with the capability gets the sender tools:
`send_notification` (one-way, `status: sent`), `send_request` (waits up to
50 s, then `status: pending` with a `request_id`), `wait_for_response`,
`check_response`, `cancel_request` and `list_requests`. Recipients (the three
registered names and identified `ix-` callers) also get the receiver tools:
`next_message` (each message handed out once; a notification is dismissed as
it is handed out), `reply` (answers a request, or reports `status: closed`
with the outcome that won) and `list_inbox`, plus `in_reply_to` on
`send_request` to link a request of their own to the one it serves.
`prompt_session` is `send_request` to `session:<session_id>`, listed only for
callers allowed to send session prompts.

**Turns.** A receiver only reads its mail during a turn. Who starts that turn
differs per agent, and is the main difference between the interactions
below:

| Receiver | What gives it a turn when mail arrives |
|---|---|
| Step-Up | the daemon's driver (`driveStepUp`, `internal/daemon/step_up.go`): on new mail, when one of its own requests closes, and every 10 minutes while it holds an unanswered request |
| concierge, workingman agent | the daemon's inbox nudge (`internal/daemon/recipient_inbox.go`): one coalesced "You have N new post-office message(s) …" turn through the session-prompt queue, when the session is live and idle; audit prefixes `concierge_nudge` and `workingman_nudge` |
| `ix-<name>` | nobody: it is a terminal agent on a pty. It reads its mail at the start of each turn its user starts, and waits with `wait_for_response` inside a turn |
| a `session:<id>` target | the prompt itself is the turn: the daemon writes it into the session (`internal/daemon/session_prompt.go`) |

**Visibility.** Agent-addressed messages never go to channels as messages to
answer. They show in the TUI inbox as read-only "To agents" rows, and the
daemon's inbox watcher (`inbox_notify.go`) announces each arrival on the
channels as `inbox_arrival`.

## The interactions

### 1. Any agent → Step-Up: ask for more capability

- **Who:** a task agent (or any caller with post-office) → `step-up`.
- **How:** `send_request(recipient: "step-up", …)`, then `wait_for_response`.
  A request.
- **What for:** a capability the sandbox lacks, most often a network route
  ("I need https://proxy.golang.org for go mod download").
- **Then:** the daemon's driver gives Step-Up a turn; it takes the request
  with `next_message` and either refuses it with `reply`, or asks the operator
  (interaction 2). Once the operator approves, Step-Up writes a request file in
  `~/.workingman/step-up/requests/`, the daemon's executor
  (`step_up_exec.go`) checks and applies it and writes `results/`, and Step-Up
  `reply`s to the asking agent. The asking agent's `wait_for_response` returns
  that answer ("Granted: network allow proxy.golang.org. Retry now.").

Details: [messaging-design.md §8](messaging-design.md#8-step-up-agent),
[how-to/messaging.md, Step-Up](../how-to/messaging.md#step-up),
`step-up.tmpl`.

### 2. Step-Up → operator, on behalf of an agent

- **Who:** `step-up` → the operator.
- **How:** `send_request` with no `recipient`, `wait_seconds: 0`, and
  `in_reply_to` set to the agent request it serves; `check_response` on later
  turns, never `wait_for_response`. A request with options (`approve` /
  `deny`).
- **What for:** the approval interaction 1 needs. It is not agent-to-agent
  itself, but it is half of the only chain where one agent's request is
  answered by another agent after a human decides. `in_reply_to` records the
  link.

The daemon's executor also writes a Step-Up notification to the operator for
each applied change (`stepUpNotifier`). That is the daemon, not an agent.

### 3. Concierge → `ix-<name>`: role and outcome notices

- **Who:** the concierge → a schedulable `ix-<name>` sandbox. Only the
  concierge may send to `ix-` recipients (`only the concierge may message ix-
  sandboxes; you are …`).
- **How:** `send_notification(recipient: "ix-<name>", …)`. A notification.
- **What for:** right after a schedulable launch (subject `You are a
  schedulable sandbox`), to tell the agent it can propose a schedule and how;
  for a harness with no role hook the body is the full role text
  (`schedulable.tmpl`). At the end of a negotiation, to report the outcome:
  `CREATED: <project path>` or `DECLINED: <detail>`.

### 4. `ix-<name>` ↔ concierge: propose a scheduled project

- **Who:** a schedulable `ix-<name>` agent ↔ `concierge`.
- **How:** the ix- agent `send_request(recipient: "concierge", …)` with the
  headed lines NAME, WHAT, SCHEDULE, STOP, … and waits with
  `wait_for_response`. The daemon nudges the concierge; it takes the proposal
  with `next_message`. For missing details it sends its own
  `send_request(recipient: "ix-<name>", wait_seconds: 0)` starting
  `QUESTION:`, which the ix- agent answers with `reply`, and keeps the
  proposal open. When it is settled it `reply`s to the proposal with
  `AGREED:` (or `DECLINED:`), and after the user decides it sends the outcome
  as a notification (interaction 3). Requests both ways; after 3 rounds
  without an answer the concierge hands the question to the user.
- **What for:** turning something the user built interactively into a cron
  project. Once the user agrees, the concierge writes a
  `create_scheduled_project` request for the daemon (`concierge_exec.go`),
  which creates `<root>/<name>/project.md`.

Details: [schedulable-sandboxes.md §3](schedulable-sandboxes.md#3-the-flow),
§8, `concierge.tmpl` (SCHEDULING), `schedulable.tmpl`.

### 5. Concierge (or a task agent) → workingman agent: hand something over

- **Who:** the concierge, or any agent with post-office → `workingman-agent`.
  The concierge prompt names it as the alternative to the operator for
  problems; the workingman prompt says "task agents, the concierge" may write
  to it.
- **How:** `send_notification` or `send_request(recipient:
  "workingman-agent")`. Either kind.
- **What for:** reporting a problem to, or asking something of, the always-on
  orch observer instead of the human. The workingman agent gets a nudge turn,
  takes the message with `next_message`, checks the evidence it can see (the
  snapshot, the audit log, session logs) and `reply`s to requests. It can ask
  the operator itself with `send_request` (no `recipient`).

### 6. Workingman agent or wolf → a live session: resume a stalled agent

- **Who:** the workingman agent (agent kind `workingman` in sandbox
  `workingman-agent`) or the wolf → `session:<session-id>` of another agent,
  usually a task agent (`task-<task-name>`). The operator can do the same
  with `orch session prompt` or `/resume` in a chat.
- **How:** `prompt_session(session_id, text)`, which is `send_request` to
  `session:<session-id>`. A request, because the sender needs the outcome:
  the daemon claims it `delivered` or `rejected` (with a reason such as
  `session not live`); it can also be cancelled or expire (default 1 h).
  Nobody `reply`s.
- **What for:** "Please continue where you left off." to an agent whose turn
  ended in an API or authentication error, so its conversation is not lost.
  The workingman agent's prompt has it send one only after the human agrees.
  The sender rule is
  `postoffice.MaySendSessionPrompt`, checked by post-office at send time and
  by the daemon again at delivery; post-office's `--session-prompt-senders`
  widens the send-time check only.

Details: [session-prompts.md](session-prompts.md),
[how-to/messaging.md, Prompt a live session](../how-to/messaging.md#prompt-a-live-session).

### Not agent-to-agent

These use the same store but have a human or the daemon on one end:

- every agent's escalation to the operator (`escalation.tmpl`, the wolf's
  questions, the concierge's problem reports);
- the daemon's own notifications: problem notices (`problem_notify.go`,
  sender `orch`) and Step-Up change notices;
- the daemon's nudge turns and Step-Up driver turns, which are ACP prompts,
  not post-office messages;
- agent → daemon request directories (Step-Up's `requests/`, the concierge's
  `requests/`), which are files the daemon checks and acts on, not messages.

## Modelling it as A2A

If we adopted [A2A](https://a2a-protocol.org), the mapping is close, because
post-office already has addressed agents, durable asynchronous requests and
a broker in the middle:

| post-office today | A2A |
|---|---|
| a recipient (`step-up`, `workingman-agent`, `concierge`, `ix-<name>`) | an A2A agent with an Agent Card: name, description, skills (e.g. Step-Up's "grant network access"), and the endpoint post-office serves for it |
| `mcpserver.DefaultRecipients` plus the interactive registry | the registry of Agent Cards; post-office as the broker that serves them and routes to them |
| `send_request` | `message/send`, creating a task (state `submitted`, then `working` once `next_message` hands it out) |
| `wait_for_response` / `check_response` | `tasks/get` (or `message/stream` / push notifications instead of polling) |
| `reply` | the task reaching `completed`, with the response as its artifact or final message |
| `cancel_request`, expiry | `tasks/cancel` → `canceled`; expiry as `failed` or `canceled` |
| `in_reply_to`, concierge `QUESTION:` rounds | the same `contextId` (or `referenceTaskIds`); a question back could be `input-required` on the original task instead of a new request |
| `send_notification` | a one-way message, with no task or no wait |
| `prompt_session` | outside A2A's model: it injects a turn into a session rather than addressing an agent; it would stay a workingman extension |

What would not change: the sender would still come from the gateway, not
from the message, and the daemon would still have to give a receiver its
turn (the driver, the nudge), since none of our agents runs an always-listening
A2A server.
