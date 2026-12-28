> **Draft:** proposed replacement for the README's title, intro and Features section. Doc links are written relative to `README.md`; image paths are relative to this file and need a `docs/proposals/` prefix once pasted.

# workingman — sandboxed agents that move projects forward

workingman (`orch`) moves a project toward its goal by launching a series of
agents and giving each one the capabilities it needs for its part of the job,
in a sandbox of its own. You describe the goal. Agents plan the work, do it,
review it and integrate it, and they ask you when they need help. A few simple
principles hold it together.

### 1. A project collects context

Goals, repositories, documents, the plan and new requests are all files in the
project: `project.md` / `project.yaml`, `intake/`, `tasks/` and a git
workspace. Nothing else holds a project's state, so a restarted daemon picks
up where it left off.

![A project is a set of files: project.md, project.yaml, intake/, tasks/ and a workspace of repos](readme-summary/1-project-context.svg)

### 2. The daemon watches the context and launches agents

The daemon watches every project's files and decides what should run next. Its
only way to move a project forward is to launch an agent, each one through
`acp-wrapper` into its own `sbx` sandbox.

![The daemon watches the project files and launches a sandboxed agent](readme-summary/2-daemon-watches-launches.svg)

### 3. Only agents change the project

The daemon never writes goals, plans or code; it only does bookkeeping such as
marking a task `running` and pushing the branch from the host. Agents (and
you) write the files, and the daemon reacts to what they write.

![The daemon reads the project and launches agents; only agents write to it](readme-summary/3-only-agents-write.svg)

### 4. Every agent gets its own sandbox, so every agent gets its own capabilities

At launch the daemon decides what each agent can do: its image, harness
(Claude Code or Codex), model, MCP servers (credentials stay on the host),
network policies and mounts. Siblings in the same project can differ. An agent
that needs more asks for it, through the Step-Up agent and your approval.
(Skills are installed by the same launch step, but no task field selects them
yet.)

![Three sandboxes with different harnesses, models, mounts, MCP servers and network rules](readme-summary/4-capabilities-per-sandbox.svg)

### 5. A simple task model lets planning agents create work

A task is one YAML file: a description, `depends_on`, optional `touches`
hints, its capabilities and a `status`. Because the model is that small,
agents can write tasks for other agents. The planning agent turns goals and
intake into `tasks/*.yaml`, and the review agent turns PR comments into more.
The daemon runs each task once its dependencies are committed, in parallel
when they don't overlap, and a commit agent integrates each one.

![A planning agent writes task files; the daemon launches an agent per ready task](readme-summary/5-planners-create-tasks.svg)

## How the pieces fit

- **Daemon**: watches project and task files and decides what's next. Its only
  way to move a project is to launch an agent with `acp-wrapper`, and at
  launch it decides what that agent can do (image, MCP servers, network
  policy, mounts).
- **Post-office**: a capability granted at launch, as an MCP server on the
  sandbox's gateway; it can't be added later. The sender's identity comes from
  the sandbox, never from a tool parameter. Delivery is asynchronous and
  durable, and a receiver reads its mail during a turn. It is the only way
  agents talk to each other, and how they send requests and notifications to
  you. Step-Up, the workingman agent, the concierge, interactive sandboxes and
  live task sessions (as session prompts) can receive mail.
- **Channels** (WhatsApp, Signal, Slack): for humans only, running in the
  daemon process. They are an extra delivery surface for your post-office
  mail, alongside the TUI inbox (the first answer wins, and mail addressed to
  agents never goes to channels to be answered). They also let you join a live
  conversation with the persistent agents, the wolf and the workingman agent,
  over the session's `agent.sock`, as the TUI does.

More: [concepts](docs/explanation/concepts.md) ·
[agent-to-agent](docs/explanation/agent-to-agent.md) ·
[channels](docs/explanation/channels.md) ·
[MCP gateway](docs/explanation/mcp-gateway.md)
