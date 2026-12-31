# workingman documentation

The docs are organised with the [Diataxis](https://diataxis.fr) framework into
four kinds, each answering a different need:

- **[Tutorials](#tutorials)**: learning by doing. Follow the steps and get a
  working result.
- **[How-to guides](#how-to-guides)**: steps for a specific goal, for someone
  who already knows what they want.
- **[Reference](#reference)**: facts to look up: flags, config keys, schemas,
  the package index.
- **[Explanation](#explanation)**: background, design and the reasons behind it.

Two more directories hold **design history**, kept for context but not
maintained as current docs: [proposals/](#proposals) and [research/](#research).

The project overview, features and quick start (prerequisites, installation,
basic usage) are in the top-level [README.md](../README.md). The per-agent
reference, written for agents working on this repo, is
[reference/agents.md](reference/agents.md): one section per agent kind, with
links to the tutorials, how-tos and explanations for each.

## Tutorials

| Doc | What it covers |
|---|---|
| [first-project.md](tutorials/first-project.md) | Your first project end to end: start the daemon, an empty `project.yaml`, planning, tasks, the Inbox, stop. Start here. |
| [concierge-demo.md](tutorials/concierge-demo.md) | Summon the sandbox-concierge and launch an interactive sandbox in a new terminal tab. |
| [messaging-smoke-test.md](tutorials/messaging-smoke-test.md) | End-to-end run of a task that asks questions (answered in the TUI and in Slack) and gets a network route through Step-Up. |

## How-to guides

| Doc | What it covers |
|---|---|
| [setup.md](how-to/setup.md) | Local setup with `service.sh`, `sbx-create.sh` and `sbx-rm.sh`: prerequisite checks, signing key and the interactive sandbox protocol. |
| [ssh-signing.md](how-to/ssh-signing.md) | Set up the private ssh-agent for sandbox commit signing and the daemon's host-side push: the 1Password service account, the key's vault, `check-signing.sh`. |
| [mcp-gateway.md](how-to/mcp-gateway.md) | Start the codemode gateway (maintained in [codemode's docs](https://github.com/slimslenderslacks/standalone-codemode/blob/main/docs/workingman.md)) and point orch at it; choose a sandbox's servers. |
| [sandbox-image.md](how-to/sandbox-image.md) | Use the prebuilt sandbox image, the optional acp-kit, and when the workingman agent's sandbox is recreated. |
| [toolchain-image.md](how-to/toolchain-image.md) | For an image maintainer: the contract for a tool chain image derived from the ACP image (Dockerfile, `PATH`, CA, tagging); register it in `harnesses.yaml`, test it with `orch harness ls/check`, choose it with a project or task `harness:`. workingman does not build images. |
| [custom-prompts.md](how-to/custom-prompts.md) | Override the agents' prompts from host directories (`--prompts-dir`, `$WORKINGMAN_PROMPTS_DIR`, a prompts git repo), add guidance with partials and `{{block}}` hooks, `prompts.yaml`, `orch prompts export/check/which/diff/render/show`, last known good and `--prompts-strict`, versioning, audit and security. |
| [task-gates.md](how-to/task-gates.md) | Add a task gate: a declared `task-gate` kind file in the agents dir (`--agents-dir`), its prompt template (`.GateResultPath`, `.Extra`), the result file (`pass`/`fail`/`block`), enabling it with `pipeline.task_gates`, and debugging with the `gates:` block and audit events. |
| [llm-gateway.md](how-to/llm-gateway.md) | Route agents through the LLM gateway with a global sbx secret; "Self-signed certificate detected"; the TLS preflights and sbx retries. |
| [custom-ca.md](how-to/custom-ca.md) | Make sandboxes trust a TLS-inspecting VPN's CA: export the root, enable `--extra-ca-certs`, prove it with `check-ca.sh`. |
| [messaging.md](how-to/messaging.md) | Set up post-office, give a task the messaging capability, use the TUI inbox, Slack and the Step-Up agent; resume a stalled agent with `orch session prompt` or `/resume`. |
| [channels.md](how-to/channels.md) | Landing page for the messaging channels: pick one, the quick start, using several together, the WhatsApp Cloud webhook and smoke test, shared troubleshooting. Sub-pages below. |
| ↳ [channels/signal.md](how-to/channels/signal.md) | Set up the Signal channel through signal-cli and bind the workingman agent and the wolf to it. |
| ↳ [channels/whatsapp-bridge.md](how-to/channels/whatsapp-bridge.md) | Pair a personal WhatsApp number through the Baileys bridge backend, and what it risks. |
| ↳ [channels/slack-mcp.md](how-to/channels/slack-mcp.md) | Set up the Slack channel over the Slack MCP with `orch slack`: config, what is different about Slack, how the channel uses the MCP, smoke test. |
| [merge-upstream.md](how-to/merge-upstream.md) | Keep a project current with its upstream base branch: when the merge agent asks, what the daemon fetches and when, what the merge task does and does not do, opting out. |
| [run-as-service.md](how-to/run-as-service.md) | Run workingman as a macOS launchd service (`brew services start workingman`, which runs `service.sh`), pause on battery (`--require-ac`), catch up missed schedules with sleepy-head. |
| [release.md](how-to/release.md) | For maintainers: tag a release, the `HOMEBREW_TAP_GITHUB_TOKEN` secret, what the GoReleaser workflow and formula bump do. |

## Reference

| Doc | What it covers |
|---|---|
| [toolchain-file.md](reference/toolchain-file.md) | The `.workingman-toolchain.yaml` file: fields, validation, rewriting, merging a workspace, the digest. |
| [project-yaml.md](reference/project-yaml.md) | `project.yaml` fields: status routing, example, cron stop conditions, lifecycle flags, task model/harness fields. |
| [observability.md](reference/observability.md) | Audit and other logs, terminal and ACP session tabs, the workingman agent, files the daemon writes. |
| [agents.md](reference/agents.md) | The per-agent reference: one section per agent kind (kind, template, trigger, workspace/session, reads/writes, prompt structure, lifecycle), with links to the docs for each. |
| [packages.md](reference/packages.md) | Generated index of every `internal/` package: role, synopsis, exported types, import graph. Read it first to find your way around the code. |
| [prompt-data.md](reference/prompt-data.md) | Generated reference for the prompt template data contract: every `prompts.Data` field and the kinds that read it, the template helpers, the `{{block}}` hook names, `DataVersion`. |
| [setup-scripts.md](reference/setup-scripts.md) | Environment variables and flags of `service.sh`, `acp-wrapper` and `sbx-create.sh`. |
| [channels-config.md](reference/channels-config.md) | `channels.yaml` keys, routes and topics, routing rules and chat commands, audit events, limits, WhatsApp backends and hermes-agent parity tables. |
| [state-snapshot.md](reference/state-snapshot.md) | The daemon state snapshot (`--state-file`, `orch status`): schema version 1, session keys, audit events. |
| [wolf-notify.md](reference/wolf-notify.md) | Wolf start/end messages sent over channels: format, rate limit, audit events. |

## Explanation

| Doc | What it covers |
|---|---|
| [concepts.md](explanation/concepts.md) | The core concepts: a project is files, the daemon watches them and launches sandboxed agents that write back; agent capabilities and how agents ask for more; the ACP data plane, projects and their worktrees, planning and tasks, the agents that move work between them, and why this helps plan coding work. Start here. |
| [daemon-post-office-channels.md](explanation/daemon-post-office-channels.md) | A short map of how post-office and channels augment the daemon: the daemon launches agents, post-office lets agents ask the operator or each other, channels let the human answer and join live sessions from a phone. |
| [design.md](explanation/design.md) | The original spec for the orchestrator daemon. Background; the implementation has moved past it in places. |
| [state-machine.md](explanation/state-machine.md) | The project and task status machines the daemon actually drives, plus cleanup/archive and `stopped`. |
| [parallel-task-worktrees.md](explanation/parallel-task-worktrees.md) | Running a project's tasks in parallel in per-task git worktrees, with the commit agent serializing integration. |
| [channels.md](explanation/channels.md) | Channel architecture: router, conversation index, post-office delivery, observe mode, robustness and the security model. |
| [messaging-design.md](explanation/messaging-design.md) | Design of agent messaging: message model, post-office MCP, delivery and fan-out, Slack, the TUI inbox, Step-Up. |
| [session-prompts.md](explanation/session-prompts.md) | Sending a turn into a live agent session (`session:<id>` recipients): why a post-office recipient and not an inbox file, sender rules, the mid-turn queue and rejection rules, stalled sessions. |
| [agent-to-agent.md](explanation/agent-to-agent.md) | The agent-to-agent interactions that exist today (Step-Up, concierge ↔ `ix-` sandboxes, the workingman agent, session prompts): who talks to whom, over which tool, and why; how they would map to A2A. |
| [mcp-gateway.md](explanation/mcp-gateway.md) | How orch mints each sandbox's sub-gateway of codemode, the sandbox image, and the daemon's own gateway. |
| [schedulable-sandboxes.md](explanation/schedulable-sandboxes.md) | Design (not implemented yet) of schedulable `ix-` sandboxes that propose a cron project to the concierge over post-office. |
| [dynamic-toolchains.md](explanation/dynamic-toolchains.md) | Dynamic toolchain images: repo toolchain files merged into an image key, the cache and registry check, podman build and push, the fallback to the static images, the record-as-you-go loop, flags and prerequisites; flag off is unchanged. |
| [sandbox-lifecycle-log.md](explanation/sandbox-lifecycle-log.md) | The `sandbox lifecycle:` daemon.log lines that time each sandbox creation, and how to tabulate them. |
| [terminal-control.md](explanation/terminal-control.md) | How orch controls the host terminal: why and how sessions that need a TTY open in a new tab or panel (Ghostty, Rex). |
| [sandbox-custom-ca.md](explanation/sandbox-custom-ca.md) | Design and measurements behind the optional per-laptop custom CA. |
| [ssh-agent.md](explanation/ssh-agent.md) | SSH agent flow: signing in sandboxes, pushing from the host. |
| [package-docs.md](explanation/package-docs.md) | How the `internal/` packages are documented (`doc.go` convention) and why. |

## Proposals

Design history: proposals, some partly implemented. Each states its own status.

| Doc | What it covers |
|---|---|
| [workingman-gui.md](proposals/workingman-gui.md) | Draft design for a local web GUI next to the TUI, driven by a daemon API. |
| [research/workingman-gui-survey.md](proposals/research/workingman-gui-survey.md) | Grounding survey of how orch worked when the GUI proposal was written. |
| [sandbox-provider-design.md](proposals/sandbox-provider-design.md) | Proposal (not implemented) for a sandbox provider interface over sbx. |
| [agent-extensibility.md](proposals/agent-extensibility.md) | Draft design for new agent images (a harness registry), declared agent kinds, state machine hook points (task gates), and prompts kept outside the codebase so they can be edited live, with versioning and audit. |

## Research

Design history: research notes written before a feature was built. They
describe the code as it was then.

| Doc | What it covers |
|---|---|
| [mcp-async-requests.md](research/mcp-async-requests.md) | How the post-office MCP should handle requests whose answer may take hours. |
| [orch-integration.md](research/orch-integration.md) | Where messaging plugs into orch. |
| [concierge.md](research/concierge.md) | Design of the sandbox-concierge helper agent. |
| [internal-package-deps.md](research/internal-package-deps.md) | Which `internal/` packages each binary and `orch` sub-command reaches (reach matrix), the core daemon closure, the component grouping, and how decoupled the daemon is from acp-wrapper, the channels, the TUI/GUI, op-read and post-office. Updated after the decoupling. |
| [component-decoupling.md](research/component-decoupling.md) | The component-level cycles (post-office ↔ channels, core daemon ↔ channels, core daemon ↔ tui/gui): every edge and the identifiers behind it, and proposals to break them (the `channelapi` contract package, regrouping `acpchat`, splitting the GUI bundle out of `api` into `internal/gui`). A status section records which were implemented, in which commits, and the before/after edges; the component graph is now acyclic. |
