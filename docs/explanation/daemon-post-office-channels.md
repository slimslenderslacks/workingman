# The daemon, post-office and channels

A short map of three pieces that are easy to blur together: the daemon,
the post-office MCP and the messaging channels. The daemon is the core.
Post-office and channels each add one thing to it, and both are optional.

| Piece | What it adds | Who uses it |
|---|---|---|
| **Daemon** | Notices that work is ready and launches a sandboxed agent for it | nobody directly; it watches files |
| **Post-office** | A durable mailbox, so an agent can ask the human or another agent for something | agents (granted at launch) and the operator |
| **Channels** | A phone link, so the human can be reached away from the TUI | the operator only |

```mermaid
flowchart LR
    files[("project files<br/>project.yaml, tasks/*.yaml")]
    daemon["daemon<br/>watch + launch"]
    agent["agent session<br/>(sandbox, agent.sock)"]
    po[("post-office<br/>~/.workingman/post-office/")]
    other["other agents<br/>step-up, concierge,<br/>workingman agent, ix-*"]
    tui["TUI"]
    chan["channels<br/>WhatsApp / Signal / Slack"]
    phone([operator's phone])

    files --> daemon
    daemon -->|"launches"| agent
    agent -->|"writes back"| files
    agent <-->|"post-office MCP"| po
    po <--> other
    po <-->|"inbox"| tui
    po <-->|"Dispatcher"| chan
    chan <--> phone
    chan <-.->|"router joins live session<br/>(wolf, workingman agent)"| agent
    tui <-.->|"attach"| agent
```

## The daemon: notice and launch

The daemon watches every project's files (`internal/daemon/watcher.go`) and
decides what should run next. Its only way to move a project is to **launch
an agent**: an `acp-wrapper` process creates the sandbox, starts the agent in
it, and serves the agent's conversation on a unix socket, `agent.sock`. The
agent does the work and writes back to the files, and the loop goes round
again ([concepts.md](concepts.md#the-picture)).

At launch the daemon fixes what the agent may do: its image, model, MCP
servers, network policies and mounts. Nothing here needs post-office or
channels. A daemon with neither still plans, runs and integrates work; the
operator watches it in the TUI.

## Post-office: agents can ask

Post-office gives a running agent a way to reach someone outside its sandbox.
It is an MCP server on the agent's gateway, and like every other capability
it is granted at launch (`runner.PostOfficeMCP`); an agent cannot attach it
later with `mcp-add`.

- **Messages are files** under `~/.workingman/post-office/`, so they survive
  restarts and nothing is lost if the recipient is busy.
- **Recipients** are the operator, a fixed set of agents (`step-up`,
  `workingman-agent`, `concierge`, `ix-<name>`), or a live session
  (`session:<id>`, delivered as a new turn). The sender is never an argument:
  post-office works it out from the calling sandbox.
- **It is asynchronous.** An agent reads its mail only during a turn, and the
  daemon is what gives it that turn (the Step-Up driver, the inbox nudge, or
  the session prompt itself).

Post-office is the only way agents talk to each other: there is no shared
socket and no direct call ([agent-to-agent.md](agent-to-agent.md)). Without
channels, operator messages land in the TUI inbox.

## Channels: the human can be reached

Channels are transports between the daemon and the operator's phone:
WhatsApp, Signal and Slack, configured in `channels.yaml`. Agents never use a
channel; they only see post-office. A channel does two jobs:

1. **Carry post-office mail.** The Dispatcher
   (`internal/postoffice/dispatch.go`) sends every operator request and
   notification to each open channel, as well as the TUI inbox. Replying in
   the chat answers the request; the first answer wins, whether it came from
   the TUI or any channel. Mail between agents is never put to a channel to
   answer.
2. **Join a live conversation.** The router attaches to a persistent agent's
   `agent.sock`, the same handle the TUI uses, so the phone, the TUI and the
   daemon share one conversation. This is the two-way, live part: chatting
   with the wolf or the workingman agent, seeing what the wolf says while
   someone else drives it, and answering its permission prompts.

A channel is not attached to every agent's stream. Every session's socket is
the shared handle for watching and steering it, and the router is just one
more client of it, used for the persistent agents chats are bound to. A task
agent is reached from a chat indirectly, with a session prompt (`/resume`),
which is a post-office message again.

### Chat commands

The router also answers slash commands itself, before anything else
happens to the message (`internal/router/commands.go`). They never reach an
LLM and never wait behind a running turn. Some just answer: the command
list (`/help`), the daemon's status line (`/status`), who the chat is bound
to (`/who`) and the open operator requests (`/inbox`). Some change which agent the chat's
later messages go to (`/agent`, `/wolf [work-stream]`, `/sleepy`). One,
`/resume <session-id> [text]`, writes a `session:<id>` request to
post-office, which the daemon then delivers into the session as a new turn.

## Putting it together

- The **daemon** turns ready work into running agents.
- **Post-office** lets those agents ask for help, durably and asynchronously.
- **Channels** let the human answer, and talk to the persistent agents live,
  from a phone.

Remove channels and everything still works from the TUI. Remove post-office
and agents can only finish or fail, never ask.

## Further reading

- [concepts.md](concepts.md): the daemon loop, capabilities, the ACP data plane
- [agent-to-agent.md](agent-to-agent.md): who talks to whom over post-office
- [messaging-design.md](messaging-design.md): the post-office design
- [channels.md](channels.md): channel architecture, router and security model
- [session-prompts.md](session-prompts.md): sending a turn into a live session
