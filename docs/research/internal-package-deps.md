# Internal package dependencies by binary and orch sub-command

Research note, first written 2026-12-26 against commit `3192675` and
**updated the same day against commit `4c3e410`**, after the decoupling in
[component-decoupling.md](component-decoupling.md) was implemented. The
tables, numbers and answers describe the code at `4c3e410`. It answers how
much each binary (`orch`, `acp-wrapper`, `op-read`, `post-office`), and each
`orch` sub-command, depends on the `internal/` packages, and how decoupled the
core daemon is from the channels, the TUI and GUI, `acp-wrapper`, `op-read`
and `post-office`. The "suggested" edges below are suggestions only.

## What changed at `4c3e410`

Four commits implemented proposals D, B, A, C1 and C2 of
[component-decoupling.md](component-decoupling.md#status):

| commit | proposal | effect on this note |
|---|---|---|
| `1601c1f` | **A**: new foundation package `internal/channelapi` (the channel contract), with aliases in `channels` | `daemon → channels` and `postoffice → channels` are now `→ channelapi`. `channels` and `notify` leave the `post-office`, `tui` and `internal/daemon` closures; `channelapi` joins them and every channel sub-command. |
| `7c59b70` | **D**: `RecipientConcierge`, `RecipientWorkingmanAgent` moved from `postoffice/mcpserver` to `postoffice` | `daemon → postoffice/mcpserver` is gone. `mcpserver` leaves the closure of `internal/daemon`, `orch daemon`, `status`, `catchup`, `harness`, `prompts` and `slack/whatsapp status`. |
| `81c5b78` | **B**: `acpchat` regrouped into the shared foundation | `router → acpchat` is no longer a channels → core daemon edge. |
| `4c3e410` | **C1** + **C2**: the GUI bundle moved from `internal/api` to `internal/gui`; `api` gets its own **api** group, `gui` joins **tui/gui** | `daemon → api` is core daemon → api, not → tui/gui. `gui` is a new package, imported only by `cmd/orch`'s daemon wiring. |

So the counted packages go from 46 to 48 (`channelapi`, `gui`), and the
component graph has **no cycles** any more. Rows and points that changed are
marked *(changed at `4c3e410`)* below; the numbers as of `3192675` are
given next to the new ones where they matter. The sub-command attribution
(which `cmd/orch` files each sub-command reaches) did not change.

## Summary

- **acp-wrapper and orch are decoupled at the code level** (unchanged).
  Neither imports the other: `orch` starts `acp-wrapper` as a host process
  (`runner.AcpWrapperPath`, `agent.ProcessLauncher`), and no package outside
  `cmd/acp-wrapper` imports `internal/acpwrapper`. They share 11 packages, all
  in the shared foundation (`session`, `task`, `project`, `sbx`, `mcpgateway`,
  `policy`, `gitsign`, `hostgit`, `lifecycle`, `acpclient`, `pathlock`). Those
  packages are the contract between the two: file formats and wire protocols
  both sides read and write.
- **The core daemon and the channels no longer import each other** *(changed
  at `4c3e410`)*. `internal/daemon` imports only the stdlib-only contract
  `internal/channelapi` (and `notify`), both in the shared foundation. It
  imports no package of the channels group: not `channels`, a concrete
  channel, nor `router`. Those are wired in `cmd/orch/channels.go` through a
  factory table, `daemon.WithChannels` and a `router.Source` adapter. In the
  other direction `router` reaches the daemon side only through `acpchat`,
  now a foundation package. The `orch daemon` closure is 36 packages (was
  35), `internal/daemon` alone is 29 (was 30). The 7-package difference is
  `channels`, the concrete channels, `router` and `gui`.
- **The core daemon no longer depends on the GUI** *(changed at `4c3e410`)*.
  `internal/daemon` still imports `internal/api`, but `api` is now the
  daemon's HTTP API only (server, wire types, client) and is its own **api**
  component. The 292 KB web bundle is `internal/gui`, which only `cmd/orch`
  imports (`apiCfg.Web = gui.Handler()`). The TUI still does not import the
  daemon, and its file-based backend still imports daemon-side packages
  (`control`, `taskgraph`, `terminal`, `postoffice`), so the TUI closure (18
  packages, was 19) overlaps the daemon closure in 17 of them. That edge is
  one-way, so it is not a cycle.
- **op-read is fully decoupled** (unchanged: its closure is `onepassword`
  only, which the daemon never reaches). **post-office is decoupled from the
  daemon**: it imports no daemon package. The daemon imports only the store,
  `internal/postoffice` *(changed at `4c3e410`: no longer
  `postoffice/mcpserver`)*, and `postoffice` imports `channelapi` instead of
  `channels`, so the `post-office` binary links no channels package (12
  packages, was 13).
- **Side finding** (unchanged): five light sub-commands (`status`,
  `catchup`, `harness`, `prompts`, `slack status` / `whatsapp status`) reach
  the whole 29-package daemon closure only to read the state snapshot or a
  path helper from `internal/daemon`.

The follow-up [component-decoupling.md](component-decoupling.md) explains
the component cycles as they were (post-office ↔ channels, core daemon ↔
channels, core daemon ↔ tui/gui) symbol by symbol, how they were broken,
and what was left for later.

The generated [package index](../reference/packages.md) now draws the
component grouping and the core daemon closure from section 3, and is kept
up to date by `task docs`: the
[component graph](../reference/packages.md#component-graph), the
[core daemon graph](../reference/packages.md#core-daemon) and the per-binary
[reach matrix](../reference/packages.md#reach-matrix). The per-`orch`
sub-command attribution below can't be computed from `go list`, so it stays
here.

## Method

The data comes from [internal-package-deps.go](internal-package-deps.go), a
throwaway, build-ignored, stdlib-only script next to this doc. Rerun it from
the repository root:

```sh
go run docs/research/internal-package-deps.go               # the tables below, and more
go run docs/research/internal-package-deps.go -json         # raw data: import graph and closures
go run docs/research/internal-package-deps.go -why status   # which cmd/orch declarations pull in which packages
```

- Like `pkgdoc`, `go list -deps` runs with `GOOS=linux GOARCH=amd64
  CGO_ENABLED=0`. Only non-test imports count (`go list`'s `Imports`, not
  `TestImports`). `internal/tools/` is left out, and so is the test-only
  `internal/channels/channeltest`. That leaves 48 packages (46 at `3192675`;
  `channelapi` and `gui` are new).
- A binary's closure is the transitive `internal/` closure of its `cmd/` package.
- `cmd/orch` is one `package main`, so the script type-checks it against the
  export data `go list -export` writes. Every package-level declaration
  (function, method, type, var, const) becomes a node. Its edges go to the
  package-main declarations and the `internal/` packages its body refers to.
  A sub-command's root is the function `main` dispatches it to (`runTUI`,
  `runDaemonCommand`, `runGUI`, ...). Using a named type reaches all its
  methods, so a type that only satisfies an interface (e.g. `daemonSource`, a
  `router.Source`) is still counted. `cmd/orch` has no `init` functions. Its
  package-level vars are test seams (`var slackDial = slack.Dial`), counted
  only where referenced.
- The sub-command closure is then the transitive `internal/` closure of the
  packages its reached declarations import.
- `step-up-agent` and `workingman-agent` are not sub-commands.
  `step_up_agent.go` and `workingman_agent.go` hold `orch daemon` flag
  helpers (`stepUpAgentEnabled`, `workingmanAgentEnabled`), and the agents
  themselves run inside `internal/daemon`. They are part of the `daemon`
  column.

The function-level attribution is conservative in one way: a reached function
counts all the packages it refers to, even on branches a given flag never
takes. For example, `orch tui --api` and `orch tui --root` share one column.

## 1. Reach matrix

● = imported directly by the entry point's own code (the binary's `cmd/`
package, or the `cmd/orch` declarations the sub-command reaches). ○ = reached
only transitively. Blank = not reached. Rows are ordered by component group
(section 3). "orch (all)" is the whole `orch` binary.

| package | group | acp-wrapper | op-read | post-office | orch (all) | daemon | tui | gui-login | concierge | status | setup | api | catchup | session | harness | prompts | service | version | slack | signal | whatsapp |
|---|---|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|
| `agent` | core daemon |  |  |  | ● | ● | ○ |  | ○ | ○ |  |  | ○ |  | ○ | ● |  |  | ○ |  | ○ |
| `control` | core daemon |  |  |  | ○ | ○ | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `daemon` | core daemon |  |  |  | ● | ● |  |  |  | ● |  |  | ● |  | ● | ● |  |  | ● |  | ● |
| `power` | core daemon |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `prompts` | core daemon |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ |  | ○ | ● |  |  | ○ |  | ○ |
| `runner` | core daemon |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ |  | ● | ○ |  |  | ○ |  | ○ |
| `scheduler` | core daemon |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `setup` | core daemon |  |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `taskgraph` | core daemon |  |  |  | ○ | ○ | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `terminal` | core daemon |  |  |  | ● | ● | ○ |  | ● | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `workspace` | core daemon |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `worktree` | core daemon |  |  |  | ○ | ○ | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `channels` | channels |  |  |  | ● | ● |  |  |  |  |  |  |  | ○ |  |  |  |  | ● | ● | ● |
| `channels/signal` | channels |  |  |  | ● | ● |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| `channels/signal/setup` | channels |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| `channels/slack` | channels |  |  |  | ● | ● |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |  |
| `channels/slack/setup` | channels |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |  |
| `channels/whatsapp` | channels |  |  |  | ● | ● |  |  |  |  |  |  |  |  |  |  |  |  | ○ | ○ | ● |
| `channels/whatsapp/bridge` | channels |  |  |  | ○ | ○ |  |  |  |  |  |  |  |  |  |  |  |  | ○ | ○ | ○ |
| `channels/whatsapp/setup` | channels |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |
| `channels/yamledit` | channels |  |  |  | ○ |  |  |  |  |  |  |  |  |  |  |  |  |  | ○ | ○ |  |
| `router` | channels |  |  |  | ● | ● |  |  |  |  |  |  |  | ● |  |  |  |  |  |  |  |
| `postoffice` | post-office |  |  | ● | ● | ● | ● |  |  | ○ | ● |  | ○ | ● | ○ | ○ |  |  | ○ |  | ○ |
| `postoffice/mcpserver` | post-office |  |  | ● | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `postoffice/tokensync` | post-office |  |  | ● | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `api` | api |  |  |  | ● | ● | ● | ● | ● | ● | ● | ● | ○ |  | ○ | ● |  |  | ○ |  | ○ |
| `conciergetui` | tui/gui |  |  |  | ● |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |
| `gui` | tui/gui |  |  |  | ● | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| `tui` | tui/gui |  |  |  | ● |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| `acpwrapper` | acp-wrapper | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| `onepassword` | op-read/onepassword |  | ● | ● | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `launchconfig` | orch cli |  |  |  | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `service` | orch cli |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  | ● |  |  |  |  |
| `acpchat` | shared foundation |  |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
| `acpclient` | shared foundation | ○ |  |  | ○ | ○ | ○ |  | ○ | ○ |  |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
| `audit` | shared foundation |  |  | ○ | ● | ● | ○ |  |  | ○ | ○ |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
| `channelapi` | shared foundation |  |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ |  | ○ | ○ | ○ | ○ |  |  | ● | ● | ● |
| `gitsign` | shared foundation | ● |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `hostgit` | shared foundation | ● |  |  | ● | ● | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `lifecycle` | shared foundation | ○ |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `mcpgateway` | shared foundation | ● |  | ● | ● | ● |  |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ● |  | ○ |
| `notify` | shared foundation |  |  |  | ● | ● |  |  |  | ○ |  |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ | ○ |
| `pathlock` | shared foundation | ○ |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `policy` | shared foundation | ● |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `project` | shared foundation | ○ |  |  | ○ | ○ | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `sbx` | shared foundation | ○ |  | ○ | ● | ● | ○ |  |  | ○ | ● |  | ○ |  | ● | ○ |  |  | ○ |  | ○ |
| `session` | shared foundation | ○ |  | ● | ● | ● | ● | ● | ● | ● | ● | ● | ○ | ● | ○ | ● |  |  | ○ |  | ○ |
| `task` | shared foundation | ○ |  | ○ | ● | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ● | ○ |  |  | ○ |  | ○ |

The channel sub-commands (`orch slack|signal|whatsapp <sub>`):

| package | group | slack setup | slack status | slack test | signal setup | signal status | signal test | whatsapp setup | whatsapp status | whatsapp test | whatsapp pair |
|---|---|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|
| `agent` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `control` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `daemon` | core daemon |  | ● |  |  |  |  |  | ● |  |  |
| `power` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `prompts` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `runner` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `scheduler` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `setup` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `taskgraph` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `terminal` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `workspace` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `worktree` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
| `channels` | channels | ● | ● | ● | ● | ● | ● | ● | ● | ● | ● |
| `channels/signal` | channels |  |  |  | ● | ● | ● |  |  |  |  |
| `channels/signal/setup` | channels |  |  |  | ● | ● | ● |  |  |  |  |
| `channels/slack` | channels | ● | ● | ● |  |  |  |  |  |  |  |
| `channels/slack/setup` | channels | ● | ● | ● |  |  |  |  |  |  |  |
| `channels/whatsapp` | channels | ○ | ○ | ○ | ○ | ○ | ○ | ● | ● | ● | ● |
| `channels/whatsapp/bridge` | channels | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ |
| `channels/whatsapp/setup` | channels |  |  |  |  |  |  | ● | ● | ● |  |
| `channels/yamledit` | channels | ○ | ○ | ○ | ○ | ○ | ○ |  |  |  |  |
| `router` | channels |  |  |  |  |  |  |  |  |  |  |
| `postoffice` | post-office |  | ○ |  |  |  |  |  | ○ |  |  |
| `postoffice/mcpserver` | post-office |  |  |  |  |  |  |  |  |  |  |
| `postoffice/tokensync` | post-office |  |  |  |  |  |  |  |  |  |  |
| `api` | api |  | ○ |  |  |  |  |  | ○ |  |  |
| `conciergetui` | tui/gui |  |  |  |  |  |  |  |  |  |  |
| `gui` | tui/gui |  |  |  |  |  |  |  |  |  |  |
| `tui` | tui/gui |  |  |  |  |  |  |  |  |  |  |
| `acpwrapper` | acp-wrapper |  |  |  |  |  |  |  |  |  |  |
| `onepassword` | op-read/onepassword |  |  |  |  |  |  |  |  |  |  |
| `launchconfig` | orch cli |  |  |  |  |  |  |  |  |  |  |
| `service` | orch cli |  |  |  |  |  |  |  |  |  |  |
| `acpchat` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `acpclient` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `audit` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `channelapi` | shared foundation | ● | ● | ○ | ● | ● | ○ | ● | ● | ○ | ○ |
| `gitsign` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `hostgit` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `lifecycle` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `mcpgateway` | shared foundation | ● | ● | ○ |  |  |  |  | ○ |  |  |
| `notify` | shared foundation | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ | ○ |
| `pathlock` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `policy` | shared foundation | ○ | ○ | ○ |  |  |  |  | ○ |  |  |
| `project` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `sbx` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `session` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `task` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |

## 2. Per entry point: what only it uses, what it shares

"Only it" means no other binary or top-level `orch` sub-command reaches the
package. For channel sub-sub-commands, it means none outside their own
channel. "Outside the daemon closure" is what the entry point needs beyond the
36 packages of `orch daemon`. Everything else in its closure it shares with
the daemon.

| entry point | closure | cmd/orch files reached | only it | outside the daemon closure |
|---|--:|---|---|---|
| acp-wrapper | 12 | — | `acpwrapper` | `acpwrapper` |
| op-read | 1 | — | — | `onepassword` |
| post-office | 12 | — | — | `onepassword`, `postoffice/mcpserver`, `postoffice/tokensync` |
| orch (all) | 47 | all | — | `channels/{slack,signal,whatsapp}/setup`, `channels/yamledit`, `conciergetui`, `launchconfig`, `onepassword`, `postoffice/mcpserver`, `postoffice/tokensync`, `service`, `tui` |
| orch daemon | 36 | main, daemon, daemon_flags, channels, acpkit, api, extraca, sshpolicy, status, session_prompt, step_up_agent, workingman_agent, concierge, whatsapp_setup | `gui` | — |
| orch tui | 18 | tui, api, channels, main | `tui` | `tui` |
| orch gui-login | 2 | gui, api | — | — |
| orch concierge | 6 | concierge, tui, api | `conciergetui` | `conciergetui` |
| orch status | 29 | status, api, main | — | — |
| orch setup | 14 | setup, api, channels | `launchconfig` | `launchconfig`, `onepassword`, `postoffice/mcpserver`, `postoffice/tokensync` |
| orch api | 2 | api | — | — |
| orch catchup | 29 | catchup, status | — | — |
| orch session | 9 | session_prompt | — | — |
| orch harness | 29 | harness, acpkit, daemon_flags, status | — | — |
| orch prompts | 29 | prompts*, api, daemon_flags, status, whatsapp_setup | — | — |
| orch service | 1 | service | `service` | `service` |
| orch version | 0 | version | — | — |
| orch slack | 35 | slack, channels, whatsapp_setup, whatsapp_status | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack setup | 10 | slack, whatsapp_setup | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack status | 35 | slack, channels, whatsapp_setup, whatsapp_status | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack test | 10 | slack, whatsapp_setup | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| orch signal | 8 | signal, whatsapp_setup, whatsapp_status | `channels/signal/setup` | `channels/signal/setup`, `channels/yamledit` |
| ↳ signal setup / status / test | 8 | signal, whatsapp_setup and/or whatsapp_status | `channels/signal/setup` | `channels/signal/setup`, `channels/yamledit` |
| orch whatsapp | 33 | whatsapp, whatsapp_setup, whatsapp_status, status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp setup | 6 | whatsapp_setup | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp status | 33 | whatsapp_status, whatsapp_setup, status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp test | 6 | whatsapp_setup, whatsapp_status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp pair | 5 | whatsapp, status | — | — |

Notes on the table:

- Only these packages are used by a single entry point: `acpwrapper`, `tui`,
  `conciergetui`, `launchconfig`, `service`, the three `channels/*/setup`
  packages (each by its own channel's sub-command) and, new at `4c3e410`,
  `gui` (by `orch daemon`, which serves the bundle). Everything else is
  shared.
- `channels/yamledit` is shared by `orch slack` and `orch signal` only.
  `onepassword` and `postoffice/tokensync` are shared by `op-read`,
  `post-office` and `orch setup` only. None of them is in the daemon.
  *(Changed at `4c3e410`:)* `postoffice/mcpserver` has joined them: it is
  now reached only by `post-office` and `orch setup`, not by the daemon.
- Most sub-commands are small once `internal/daemon` is out of the way: `api`
  and `gui-login` need 2 packages, `concierge` 6, `session` 9, `whatsapp
  setup/test` 6. The ones at 29 to 36 packages are there because they import
  `internal/daemon` (see section 4.5).
- *(Changed at `4c3e410`:)* every channel sub-command gained one package,
  `channelapi`, which `channels` now imports for its aliases; `session` gained
  it through `router`. The daemon-reaching ones lost `postoffice/mcpserver`
  in exchange, so `slack status` and `whatsapp status` stay at 35 and 33.
  `cmd/orch` does not import `channelapi`. The ● for it in the `slack`,
  `signal` and `whatsapp` columns is an artefact of the method: those
  declarations use `channels.Route` and the like, which are aliases, and the
  type checker resolves an alias to the `channelapi` type.
- `slack status` and `whatsapp status` reach the daemon, but `slack setup/test`
  and `whatsapp setup/test` do not. So the umbrella `orch slack` / `orch
  whatsapp` columns show the heavier of their sub-commands.

## 3. The core daemon closure and the component grouping

### The core daemon closure

What `orch daemon` needs is the closure of `internal/daemon` plus what
`cmd/orch` wires into it:

- **`internal/daemon` closure (29 packages):** `daemon`, `runner`,
  `scheduler`, `control`, `taskgraph`, `prompts`, `workspace`, `worktree`,
  `power`, `setup`, `agent`, `terminal`, `api`, `postoffice`, `acpchat`,
  `channelapi`, `session`, `task`, `project`, `policy`, `sbx`, `pathlock`,
  `hostgit`, `gitsign`, `lifecycle`, `mcpgateway`, `acpclient`, `audit`,
  `notify`. *(Changed at `4c3e410`: was 30. `postoffice/mcpserver` and
  `channels` left, `channelapi` joined.)*
- **`orch daemon` closure (36 packages):** the 29 above, plus `channels`,
  `channels/slack`, `channels/signal`, `channels/whatsapp`,
  `channels/whatsapp/bridge` and `router`, all from `setupChannels` and
  `daemonChannels.start` in `cmd/orch/channels.go`, and `gui`, from
  `runDaemon` in `cmd/orch/main.go`. *(Changed at `4c3e410`: was 35.)*

The 29-package set is "the core daemon closure" in the rest of this note. It
is also exactly the closure of `orch status`, `catchup`, `harness` and
`prompts`.

### Component grouping (package → group)

Each of the 48 counted packages is in exactly one group. The script holds
the same map (`groups` in [internal-package-deps.go](internal-package-deps.go))
and fails if a package is missing from it. The maintained copy is the
`Groups` table in
[`internal/tools/pkgdoc/groups.go`](../../internal/tools/pkgdoc/groups.go),
which drives the generated
[component graph](../reference/packages.md#component-graph).

| group | packages | rule |
|---|---|---|
| **core daemon** | `daemon`, `runner`, `scheduler`, `control`, `taskgraph`, `prompts`, `workspace`, `worktree`, `power`, `setup`, `agent`, `terminal` | in the core daemon closure, and the daemon side owns it (the control loop, agent launch, sandbox and workspace provisioning, prompts, terminal tabs) |
| **channels** | `channels`, `channels/slack`, `channels/slack/setup`, `channels/signal`, `channels/signal/setup`, `channels/whatsapp`, `channels/whatsapp/bridge`, `channels/whatsapp/setup`, `channels/yamledit`, `router` | the channel registry, config and `Notifier` (`channels`, which re-exports the contract from `channelapi`), the concrete channels, their setup helpers, and the inbound router |
| **post-office** | `postoffice`, `postoffice/mcpserver`, `postoffice/tokensync` | the message store, the post-office MCP server, the token sync |
| **api** *(new at `4c3e410`)* | `api` | the daemon's HTTP API: server, wire types and event hub, and the client. It imports no internal package. |
| **tui/gui** | `tui`, `conciergetui`, `gui` | the terminal UIs, and the embedded web GUI bundle (`gui`, split out of `api` at `4c3e410`) |
| **op-read/onepassword** | `onepassword` | the 1Password reader behind `op-read` |
| **acp-wrapper** | `acpwrapper` | the core of the `acp-wrapper` binary |
| **orch cli** | `launchconfig`, `service` | used only by one CLI sub-command each (`orch setup`, `orch service`). This group is an addition to the six the task named, because these two fit none of them. |
| **shared foundation** | `session`, `task`, `project`, `policy`, `sbx`, `pathlock`, `hostgit`, `gitsign`, `lifecycle`, `mcpgateway`, `acpclient`, `audit`, `notify`, `channelapi`, `acpchat` | data models, on-disk formats, contracts and leaf helpers used by two or more groups. It imports nothing outside itself. `channelapi` (new) and `acpchat` (from core daemon) joined at `4c3e410`. |

The placements that are judgment calls:

- `channels` stays in **channels**, not the foundation, even though it is the
  package most of the code names the contract by. What the daemon and
  `postoffice` need now lives in `channelapi`, which is in the foundation, so
  neither imports `channels` any more. *(Changed at `4c3e410`: before, the
  daemon → channels and post-office → channels edges were "contract only".)*
- `acpchat` is in the **shared foundation** *(changed at `4c3e410`, was core
  daemon)*. It imports only `acpclient` and `session`, and is an ACP client
  library used by both the daemon and the router.
- `terminal`, `control` and `taskgraph` are in **core daemon** even though
  `tui` and `conciergetui` import them. That is the TUI → core coupling
  section 4.3 is about.

## 4. How decoupled are they?

The component-level import edges at `4c3e410` (from `go run ... | sed -n
'/component edges/,$p'`; foundation edges left out):

| from → to | package edges |
|---|---|
| core daemon → post-office | `daemon → postoffice` |
| core daemon → api | `daemon → api` |
| channels → post-office | `router → postoffice` |
| post-office → op-read/onepassword | `postoffice/tokensync → onepassword` |
| tui/gui → core daemon | `tui → control`, `tui → taskgraph`, `tui → terminal`, `conciergetui → terminal` |
| tui/gui → post-office | `tui → postoffice` |
| tui/gui → api | `tui → api`, `conciergetui → api` |
| acp-wrapper → (only) shared foundation | `acpwrapper → acpclient, gitsign, lifecycle, mcpgateway, policy, project, sbx, session, task` |

*(Changed at `4c3e410`.)* The edges that are gone, and the commit that
removed each:

| edge at `3192675` | package edge | removed by |
|---|---|---|
| core daemon → channels | `daemon → channels` | `1601c1f` (A): now `daemon → channelapi`, into the foundation |
| post-office → channels | `postoffice → channels` | `1601c1f` (A): now `postoffice → channelapi` |
| core daemon → post-office | `daemon → postoffice/mcpserver` | `7c59b70` (D); `daemon → postoffice` stays |
| channels → core daemon | `router → acpchat` | `81c5b78` (B): `acpchat` is now foundation |
| core daemon → tui/gui | `daemon → api` | `4c3e410` (C1, C2): now core daemon → api |

The component graph is now acyclic. Computing strongly connected components
over the group edges above gives only single-group components; at
`3192675` core daemon, channels, post-office and tui/gui formed one strongly
connected set. A topological order is: foundation, op-read/onepassword <
post-office, api < core daemon, channels < tui/gui; acp-wrapper and orch cli
depend on the foundation (or nothing) only.

No internal package outside **channels** imports a concrete channel. Nothing
imports `acpwrapper`, `tui`, `conciergetui`, `gui` or `onepassword` except
their own binary or sub-command code in `cmd/` (and, for `onepassword`,
`postoffice/tokensync`).

### 4.1 Are acp-wrapper and orch decoupled?

**Yes, at the code level.** No package imports `internal/acpwrapper` except
`cmd/acp-wrapper`, and `acp-wrapper` imports nothing from the core daemon,
channels, tui/gui or post-office groups. The runner starts it as a host
process (`runner.Runner.AcpWrapperPath`, `AcpLauncher` =
`agent.ProcessLauncher`). The two talk only through files and sockets.

What they share is the 11-package shared-foundation part of the
`acp-wrapper` closure, which is all in the core daemon closure too:

| shared package | what acp-wrapper uses it for | coupling it represents |
|---|---|---|
| `session` | `session.Session`, `Store`, `SocketName`, statuses | the `session.json` / `agent.sock` record the daemon reads |
| `task` | `task.Load`, `task.Update`, statuses | acp-wrapper **writes** task status into `tasks/*.yaml` |
| `project` | `project.Load`, `StatusBlocked` | it watches `project.yaml` for the blocked → resolved transition |
| `sbx` | `sbx.Client`, `ExecOutput`, extra-CA and env helpers | the sbx CLI conventions both sides use |
| `mcpgateway` | `Manager`, `StateDir`, env args | per-sandbox gateway records the daemon's sweep reads |
| `gitsign`, `hostgit` | commit signing as the host user | shared signing setup |
| `lifecycle` | `sandbox lifecycle:` log lines | the trace format daemon.log interleaves |
| `policy` | per-task sandbox policy | shared rule type |
| `acpclient` | ACP client protocol | the session protocol the daemon's `acpchat` also speaks |
| `pathlock` | (via `task`, `project`) | in-process file locking |

**Possible further decoupling:** this is a healthy shape already. The one
edge worth questioning is `acpwrapper → task` (`task.Update`). It makes
acp-wrapper a second writer of the task file format. If the wrapper reported
its outcome only in `session.json`, and the daemon translated that into task
status, `task`, `project` and `pathlock` would leave its closure. Its
remaining contract with the daemon would then be `session`, `sbx`,
`mcpgateway`, `lifecycle` and `acpclient`.

### 4.2 How decoupled is the core daemon from the channels?

**Fully at the package level** *(changed at `4c3e410`)*. **There is no import
edge between the core daemon and channels groups in either direction; they
meet only in `cmd/orch`.**

- `internal/daemon` imports `internal/channelapi` (`SendResult`,
  `ConversationIndex`, `ConversationTarget`, the conversation kinds,
  `DefaultWolfStartInterval`) and `internal/notify` (`notify.Sender`), both
  foundation packages. That is all. Before `1601c1f` it imported
  `internal/channels` for the same identifiers.
- `internal/channelapi` is stdlib-only. `internal/channels` imports
  `channelapi` and `notify`, and re-exports the contract as type aliases
  (`internal/channels/aliases.go`), so the concrete channels, the router and
  `cmd/orch` still write `channels.Channel` and so on.
- The concrete channels enter in `cmd/orch/channels.go`. `setupChannels`
  builds a factory table (`whatsapp.Factory`, `signal.Factory`,
  `slack.Factory`) into a `channels.Registry`. `daemonChannels.options`
  passes it as `daemon.WithChannels(...)` / `daemon.WithNotifier(...)`.
  `daemonChannels.start` builds the `router.Router` over a `daemonSource`
  adapter (`router.Source`) and a `postoffice.Dispatcher`.
- `router` (inbound messages → agent sessions) is not imported by
  `internal/daemon`. It imports `acpchat` (joining an ACP conversation), now
  a foundation package, and `postoffice`. Neither is in the core daemon
  group.

Edges that remain, and what could still change:

1. `router → postoffice` (channels → post-office) is real domain coupling:
   answering a post-office request from a chat is a store operation. It is
   one-way, so it is not a cycle.
2. Within channels: `channels/slack → channels/whatsapp` and
   `channels/signal → channels/whatsapp` still exist only for
   `whatsapp.ChunkMessage`, so Slack and Signal still pull in WhatsApp and
   its Baileys `bridge`. Moving `ChunkMessage` next to the `Chunker`
   interface (now in `channelapi`, or in `channels`) would make the three
   channels independent of one another. *Not done yet.*
3. `channels/slack → mcpgateway` is inherent: Slack is spoken over the Slack
   MCP through the daemon's gateway.

### 4.3 How decoupled is the core daemon from the TUI and GUI?

**One-way now** *(changed at `4c3e410`)*. **The daemon no longer imports any
tui/gui package. The TUI still imports daemon-side packages, which is not a
cycle.**

- `daemon → api` is still a heavy edge (`api.WriteResult`, `api.Event`,
  `api.Server`, `api.Hub`, `api.Relays`, the `Action*` / `Event*` constants,
  and so on). But since `4c3e410` `internal/api` is the HTTP API only: the
  server, the wire types and the client (`api.Client`, used by `tui`,
  `conciergetui`, `gui-login`, `status --api`, `prompts which/reload`). It is
  its own **api** component and still imports no internal package. The web
  GUI bundle (`//go:embed web`, 16 files, 292 KB) is `internal/gui`.
  `api.Config.Web` takes the handler for non-`/api/` paths (nil serves 404),
  and `runDaemon` in `cmd/orch/main.go` sets it to `gui.Handler()`. So
  `cmd/orch` is the only importer of `gui`, and the daemon package and the
  API clients (`tui`, `conciergetui`, `gui-login`) no longer link the bundle.
- `orch gui-login` is already minimal: `api` + `session`.
- `internal/tui` has two backends. The API backend needs only `api`. The
  file-based backend (`orch tui --root`, `--no-api`, in
  `internal/tui/backend_file.go`, `control.go` and `acpwatch.go`) reads and
  writes the daemon's files itself. That is where the TUI → core edges come
  from: `tui → control` (`control.Stop/Start/SummonWolf/Review/Cleanup`, the
  same write actions the daemon runs), `tui → taskgraph`, `tui → postoffice`
  (`postoffice.Open`, the inbox), `tui → session`, `tui → task`,
  `tui → project`, `tui → sbx` (`sbx.Alive`), and `tui → terminal` (opening
  tabs). As a result 17 of the TUI's 18 packages are also in the core daemon
  closure (was 18 of 19: `channels` and `notify` left it with `1601c1f`,
  `channelapi` joined).
- `conciergetui → terminal` is for the `terminal.Placement` type and
  `terminal.Report`. `terminal` pulls in `agent` with it.

Edges that would need to change to decouple further (none of these is done;
they are proposals C3 and C4 in
[component-decoupling.md](component-decoupling.md#4-core-daemon--tuigui-question-3)):

1. Split `internal/api` into wire types and client (`api`) and the server
   (`api/server`). Then API clients stop linking the server. *(C3. The GUI
   bundle half of the original suggestion was done in `4c3e410`.)*
2. Move the TUI's file backend into its own package (e.g. `tui/filebackend`)
   behind the `tui.Backend` interface that `FileBackend` and `APIBackend`
   already implement. Then `tui` on its own depends on `api` (plus shared
   types), and the `control`/`taskgraph`/`postoffice` edges belong to the
   file backend only. Going further, the file mode could be retired in
   favour of always talking to a daemon over the API.
3. Move `terminal.Placement` / `Report` (the values the TUIs pass to the
   daemon) into `api` or a small types package, and regroup `taskgraph` into
   the foundation. Then `conciergetui` and the API-mode TUI no longer import
   `terminal` (and `agent`). *(C4.)*

### 4.4 How decoupled is the core daemon from op-read and post-office?

**op-read: fully** (unchanged). Its closure is `onepassword` alone, and no
package in the core daemon closure reaches `onepassword`. It is shared only
with `post-office` and `orch setup`, through
`postoffice/tokensync → onepassword`.

**post-office: one way, and now through the store only** *(changed at
`4c3e410`)*. The `post-office` binary imports no core-daemon, channels,
api or tui/gui package. Its closure (12 packages, was 13) is the post-office
group, `onepassword`, and the foundation (`channelapi`, `mcpgateway`,
`session`, `task`, `sbx`, `policy`, `pathlock`, `audit`). `channels` and
`notify` left it with `1601c1f`. The daemon imports one post-office package:

1. `daemon → postoffice` is heavy and intended. The daemon reads and writes
   the same on-disk message store (`postoffice.Store`, `Message`,
   `Resolution`, the `Dir*` layout, session-prompt rules, and since
   `7c59b70` the recipient names `RecipientConcierge` and
   `RecipientWorkingmanAgent`) that the `post-office` MCP server writes. The
   store package is the contract between the two processes. Like `session`
   for acp-wrapper, it could be called foundation.
2. `daemon → postoffice/mcpserver` is **gone** (`7c59b70`). With it,
   `postoffice/mcpserver` and 34 packages from outside the module (29
   third-party, including the MCP go-sdk, `jsonschema-go`, `oauth2`,
   `segmentio/{asm,encoding}` and `x/time/rate`, plus 5 stdlib:
   `encoding/gob`, `hash/maphash`, `log/slog` and its two internal
   packages) left `internal/daemon`'s closure, measured with
   `go list -deps ./internal/daemon` at `1601c1f` and `7c59b70`. The `orch`
   binary still links them through `orch setup` and the post-office wiring.
3. `postoffice → channels` is **gone** (`1601c1f`): the Dispatcher uses
   `channelapi`.

### 4.5 Side finding: light sub-commands that link the whole daemon

These sub-commands reach the 29-package core daemon closure only for a
snapshot reader, a path helper or a type from `internal/daemon` (found with
`-why`):

| sub-command | daemon symbols used | from |
|---|---|---|
| `orch status` | `ReadSnapshot`, `Snapshot`, `BuildOfflineSnapshot`, `OfflineOptions`, `DefaultStateFile`, `DaemonStateRunning` | `status.go` (`runStatusCtx`, `resolveStateFile`) |
| `orch catchup` | `RequestCatchup` | `catchup.go` |
| `orch harness` | `ReadSnapshot` | `harness.go` (`harnessFlags.runner`), and `status.go` `resolveStateFile` |
| `orch prompts` | `PromptReloadResult`, `PersistentPromptKinds`, `TaskLaunchData`, `PromptsConfig` | `prompts_reload.go`, `prompts_render.go`, `daemon_flags.go` |
| `orch whatsapp status` | `ReadSnapshot`, `DaemonStateRunning` | `whatsapp_status.go` (`daemonRunning`) |
| `orch slack status` | `DefaultStateFile` (via `stateDirFor`), `ReviewGatewayStateDir` | `channels.go`, `slack.go` |

A small leaf package for the snapshot schema and state paths
(`daemon.Snapshot`, `ReadSnapshot`, `DefaultStateFile`,
`ReviewGatewayStateDir`, `DaemonStateRunning`, the catchup request file)
would bring `status`, `catchup`, `whatsapp status` and `slack status` down to
a few packages each. `prompts render` genuinely needs `daemon.TaskLaunchData`,
and `harness` needs `runner`.

## 5. Component diagram

A generated version of this diagram, with edges weighted by how many package
imports cross them, is the
[component graph](../reference/packages.md#component-graph) in packages.md.
The one below is hand-drawn and adds the process-level edges `go list` can't
see.

Groups as nodes, from the component edges in section 4, at `4c3e410`
*(changed: redrawn after the decoupling)*. The shared foundation is drawn
once at the bottom. Every group except op-read and orch cli depends on it.
Binaries are drawn as stadium-shaped nodes, and dashed edges are
process-level relationships (no import).

```mermaid
flowchart TB
    orch([orch binary])
    acpbin([acp-wrapper binary])
    pobin([post-office binary])
    opbin([op-read binary])

    core[core daemon<br/>daemon, runner, scheduler, control,<br/>taskgraph, prompts, workspace, worktree, ...]
    ch[channels<br/>channels registry + aliases, slack, signal,<br/>whatsapp, router, setup helpers]
    api[api<br/>HTTP server, wire types, client]
    ui[tui/gui<br/>tui, conciergetui, gui bundle]
    po[post-office<br/>postoffice, mcpserver, tokensync]
    op[op-read/onepassword]
    acp[acp-wrapper<br/>acpwrapper]
    cli[orch cli<br/>launchconfig, service]
    found[(shared foundation<br/>session, task, project, sbx, policy,<br/>mcpgateway, gitsign, hostgit, audit, ...,<br/>channelapi, acpchat)]

    orch -->|wires channels, router,<br/>Dispatcher into the daemon| core
    orch -->|cmd/orch/channels.go| ch
    orch -->|gui.Handler into api.Config.Web| ui
    orch --> api
    orch -->|orch setup| po
    orch --> cli
    acpbin --> acp
    pobin --> po
    opbin --> op

    core -->|daemon→postoffice store| po
    core -->|daemon→api| api
    ch -->|router→postoffice| po
    po -->|tokensync→onepassword| op
    ui -->|tui, conciergetui→api client| api
    ui -->|tui file backend→control, taskgraph,<br/>→terminal| core
    ui -->|tui→postoffice| po

    core -->|incl. channelapi, acpchat| found
    ch -->|incl. channelapi, acpchat| found
    ui --> found
    po -->|incl. channelapi| found
    acp --> found

    core -.->|launches as a process| acpbin
```

There are no cycles: every arrow between groups points down the order
foundation < op-read < post-office, api < core daemon, channels < tui/gui.
The heaviest edges to watch are `core → api` (`daemon → api`, the daemon's
own API layer), and `ui → core` (the TUI file backend), which is one-way and
the main target of the remaining proposal C4. The dashed
`core ⇢ acp-wrapper` edge is still the only link between the daemon and
`acp-wrapper`.

As of `3192675`, before the decoupling, the diagram had four more group edges:
`core → ch` (`daemon → channels`, contract only), `po → ch`
(`postoffice → channels`, contract only), `ch → core` (`router → acpchat`)
and `core → ui` (`daemon → api`, with `api` holding the GUI bundle); and
`core → po` also carried `daemon → postoffice/mcpserver`. Together they made core
daemon, channels, post-office and tui/gui one strongly connected set.
