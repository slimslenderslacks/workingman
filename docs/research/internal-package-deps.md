# Internal package dependencies by binary and orch sub-command

Research note, written 2026-12-26 against commit `3192675`. It describes the
code as it was then. It answers how much each binary (`orch`, `acp-wrapper`,
`op-read`, `post-office`), and each `orch` sub-command, depends on the
`internal/` packages, and how decoupled the core daemon is from the channels,
the TUI and GUI, `acp-wrapper`, `op-read` and `post-office`. Nothing was
changed in the code. The "suggested" edges below are suggestions only.

## Summary

- **acp-wrapper and orch are decoupled at the code level.** Neither imports the
  other: `orch` starts `acp-wrapper` as a host process (`runner.AcpWrapperPath`,
  `agent.ProcessLauncher`), and no package outside `cmd/acp-wrapper` imports
  `internal/acpwrapper`. They share 11 packages, all in the shared foundation
  (`session`, `task`, `project`, `sbx`, `mcpgateway`, `policy`, `gitsign`,
  `hostgit`, `lifecycle`, `acpclient`, `pathlock`). Those packages are the
  contract between the two: file formats and wire protocols both sides read
  and write.
- **The core daemon is decoupled from the concrete channels.** `internal/daemon`
  imports only the channel contract `internal/channels` (and `notify`). It
  never imports `channels/slack`, `channels/signal`, `channels/whatsapp` or
  `router`. Those are wired in `cmd/orch/channels.go` through a factory table,
  `daemon.WithChannels` and a `router.Source` adapter. The `orch daemon`
  closure is 35 packages, `internal/daemon` alone is 30, and the 5-package
  difference is exactly the concrete channels plus `router`.
- **The core daemon is not decoupled from the GUI.** `internal/daemon` imports
  `internal/api`, the package that holds the HTTP server, the client, the wire
  types *and* the embedded web GUI bundle (`//go:embed web`). In the other
  direction the TUI does not import the daemon. But `internal/tui`'s
  file-based backend imports daemon-side packages directly (`control`,
  `taskgraph`, `terminal`, `postoffice`), so the TUI closure (19 packages)
  overlaps the daemon closure in 18 of them.
- **op-read is fully decoupled** (its closure is `onepassword` only, which the
  daemon never reaches). **post-office is decoupled from the daemon** (it
  imports no daemon package). But the daemon imports `internal/postoffice`
  (the message store) and `internal/postoffice/mcpserver` (for three recipient
  names), and `postoffice` imports the channel contract `internal/channels`.
- **Side finding:** five light sub-commands (`status`, `catchup`, `harness`,
  `prompts`, `slack status` / `whatsapp status`) reach the whole 30-package
  daemon closure only to read the state snapshot or a path helper from
  `internal/daemon`.

The follow-up [component-decoupling.md](component-decoupling.md) explains
the component cycles (post-office ↔ channels, core daemon ↔ channels, core
daemon ↔ tui/gui) symbol by symbol, and proposes how to break them.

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
  `internal/channels/channeltest`. That leaves 46 packages.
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
| `acpchat` | core daemon |  |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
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
| `channels` | channels |  |  | ○ | ● | ● | ○ |  |  | ○ | ○ |  | ○ | ○ | ○ | ○ |  |  | ● | ● | ● |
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
| `postoffice/mcpserver` | post-office |  |  | ● | ● | ○ |  |  |  | ○ | ● |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `postoffice/tokensync` | post-office |  |  | ● | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `api` | tui/gui |  |  |  | ● | ● | ● | ● | ● | ● | ● | ● | ○ |  | ○ | ● |  |  | ○ |  | ○ |
| `conciergetui` | tui/gui |  |  |  | ● |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |
| `tui` | tui/gui |  |  |  | ● |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| `acpwrapper` | acp-wrapper | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| `onepassword` | op-read/onepassword |  | ● | ● | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `launchconfig` | orch cli |  |  |  | ● |  |  |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |
| `service` | orch cli |  |  |  | ● |  |  |  |  |  |  |  |  |  |  |  | ● |  |  |  |  |
| `acpclient` | shared foundation | ○ |  |  | ○ | ○ | ○ |  | ○ | ○ |  |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
| `audit` | shared foundation |  |  | ○ | ● | ● | ○ |  |  | ○ | ○ |  | ○ | ○ | ○ | ○ |  |  | ○ |  | ○ |
| `gitsign` | shared foundation | ● |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `hostgit` | shared foundation | ● |  |  | ● | ● | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `lifecycle` | shared foundation | ○ |  |  | ○ | ○ |  |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `mcpgateway` | shared foundation | ● |  | ● | ● | ● |  |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ● |  | ○ |
| `notify` | shared foundation |  |  | ○ | ● | ● | ○ |  |  | ○ | ○ |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ | ○ |
| `pathlock` | shared foundation | ○ |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `policy` | shared foundation | ● |  | ○ | ○ | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `project` | shared foundation | ○ |  |  | ○ | ○ | ○ |  |  | ○ |  |  | ○ |  | ○ | ○ |  |  | ○ |  | ○ |
| `sbx` | shared foundation | ○ |  | ○ | ● | ● | ○ |  |  | ○ | ● |  | ○ |  | ● | ○ |  |  | ○ |  | ○ |
| `session` | shared foundation | ○ |  | ● | ● | ● | ● | ● | ● | ● | ● | ● | ○ | ● | ○ | ● |  |  | ○ |  | ○ |
| `task` | shared foundation | ○ |  | ○ | ● | ○ | ○ |  |  | ○ | ○ |  | ○ |  | ● | ○ |  |  | ○ |  | ○ |

The channel sub-commands (`orch slack|signal|whatsapp <sub>`):

| package | group | slack setup | slack status | slack test | signal setup | signal status | signal test | whatsapp setup | whatsapp status | whatsapp test | whatsapp pair |
|---|---|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|
| `acpchat` | core daemon |  | ○ |  |  |  |  |  | ○ |  |  |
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
| `postoffice/mcpserver` | post-office |  | ○ |  |  |  |  |  | ○ |  |  |
| `postoffice/tokensync` | post-office |  |  |  |  |  |  |  |  |  |  |
| `api` | tui/gui |  | ○ |  |  |  |  |  | ○ |  |  |
| `conciergetui` | tui/gui |  |  |  |  |  |  |  |  |  |  |
| `tui` | tui/gui |  |  |  |  |  |  |  |  |  |  |
| `acpwrapper` | acp-wrapper |  |  |  |  |  |  |  |  |  |  |
| `onepassword` | op-read/onepassword |  |  |  |  |  |  |  |  |  |  |
| `launchconfig` | orch cli |  |  |  |  |  |  |  |  |  |  |
| `service` | orch cli |  |  |  |  |  |  |  |  |  |  |
| `acpclient` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
| `audit` | shared foundation |  | ○ |  |  |  |  |  | ○ |  |  |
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
35 packages of `orch daemon`. Everything else in its closure it shares with
the daemon.

| entry point | closure | cmd/orch files reached | only it | outside the daemon closure |
|---|--:|---|---|---|
| acp-wrapper | 12 | — | `acpwrapper` | `acpwrapper` |
| op-read | 1 | — | — | `onepassword` |
| post-office | 13 | — | — | `onepassword`, `postoffice/tokensync` |
| orch (all) | 45 | all | — | `tui`, `conciergetui`, `channels/{slack,signal,whatsapp}/setup`, `channels/yamledit`, `launchconfig`, `service`, `onepassword`, `postoffice/tokensync` |
| orch daemon | 35 | main, daemon, daemon_flags, channels, acpkit, api, extraca, sshpolicy, status, session_prompt, step_up_agent, workingman_agent, concierge, whatsapp_setup | — | — |
| orch tui | 19 | tui, api, channels, main | `tui` | `tui` |
| orch gui-login | 2 | gui, api | — | — |
| orch concierge | 6 | concierge, tui, api | `conciergetui` | `conciergetui` |
| orch status | 30 | status, api, main | — | — |
| orch setup | 15 | setup, api, channels | `launchconfig` | `launchconfig`, `onepassword`, `postoffice/tokensync` |
| orch api | 2 | api | — | — |
| orch catchup | 30 | catchup, status | — | — |
| orch session | 8 | session_prompt | — | — |
| orch harness | 30 | harness, acpkit, daemon_flags, status | — | — |
| orch prompts | 30 | prompts*, api, daemon_flags, status, whatsapp_setup | — | — |
| orch service | 1 | service | `service` | `service` |
| orch version | 0 | version | — | — |
| orch slack | 35 | slack, channels, whatsapp_setup, whatsapp_status | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack setup | 9 | slack, whatsapp_setup | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack status | 35 | slack, channels, whatsapp_setup, whatsapp_status | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| ↳ slack test | 9 | slack, whatsapp_setup | `channels/slack/setup` | `channels/slack/setup`, `channels/yamledit` |
| orch signal | 7 | signal, whatsapp_setup, whatsapp_status | `channels/signal/setup` | `channels/signal/setup`, `channels/yamledit` |
| ↳ signal setup / status / test | 7 | signal, whatsapp_setup and/or whatsapp_status | `channels/signal/setup` | `channels/signal/setup`, `channels/yamledit` |
| orch whatsapp | 33 | whatsapp, whatsapp_setup, whatsapp_status, status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp setup | 5 | whatsapp_setup | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp status | 33 | whatsapp_status, whatsapp_setup, status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp test | 5 | whatsapp_setup, whatsapp_status | `channels/whatsapp/setup` | `channels/whatsapp/setup` |
| ↳ whatsapp pair | 4 | whatsapp, status | — | — |

Notes on the table:

- Only six packages are used by a single entry point: `acpwrapper`, `tui`,
  `conciergetui`, `launchconfig`, `service` and the three `channels/*/setup`
  packages (each by its own channel's sub-command). Everything else is shared.
- `channels/yamledit` is shared by `orch slack` and `orch signal` only.
  `onepassword` and `postoffice/tokensync` are shared by `op-read`,
  `post-office` and `orch setup` only. None of them is in the daemon.
- Most sub-commands are small once `internal/daemon` is out of the way: `api`
  and `gui-login` need 2 packages, `concierge` 6, `session` 8, `whatsapp
  setup/test` 5. The ones at 30 to 35 packages are there because they import
  `internal/daemon` (see section 4.5).
- `slack status` and `whatsapp status` reach the daemon, but `slack setup/test`
  and `whatsapp setup/test` do not. So the umbrella `orch slack` / `orch
  whatsapp` columns show the heavier of their sub-commands.

## 3. The core daemon closure and the component grouping

### The core daemon closure

What `orch daemon` needs is the closure of `internal/daemon` plus what
`cmd/orch/channels.go` wires into it:

- **`internal/daemon` closure (30 packages):** `daemon`, `runner`,
  `scheduler`, `control`, `taskgraph`, `prompts`, `workspace`, `worktree`,
  `power`, `setup`, `acpchat`, `agent`, `terminal`, `api`, `postoffice`,
  `postoffice/mcpserver`, `channels`, `session`, `task`, `project`, `policy`,
  `sbx`, `pathlock`, `hostgit`, `gitsign`, `lifecycle`, `mcpgateway`,
  `acpclient`, `audit`, `notify`.
- **`orch daemon` closure (35 packages):** the 30 above, plus
  `channels/slack`, `channels/signal`, `channels/whatsapp`,
  `channels/whatsapp/bridge` and `router`, all from `setupChannels` and
  `daemonChannels.start` in `cmd/orch/channels.go`.

The 30-package set is "the core daemon closure" in the rest of this note. It
is also exactly the closure of `orch status`, `catchup`, `harness` and
`prompts`.

### Component grouping (package → group)

The follow-up visualization task uses this grouping. Each of the 46 counted
packages is in exactly one group. The script holds the same map (`groups` in
[internal-package-deps.go](internal-package-deps.go)) and fails if a package
is missing from it. The maintained copy is the `Groups` table in
[`internal/tools/pkgdoc/groups.go`](../../internal/tools/pkgdoc/groups.go),
which drives the generated
[component graph](../reference/packages.md#component-graph).

| group | packages | rule |
|---|---|---|
| **core daemon** | `daemon`, `runner`, `scheduler`, `control`, `taskgraph`, `prompts`, `workspace`, `worktree`, `power`, `setup`, `acpchat`, `agent`, `terminal` | in the core daemon closure, and the daemon side owns it (the control loop, agent launch, sandbox and workspace provisioning, prompts, terminal tabs) |
| **channels** | `channels`, `channels/slack`, `channels/slack/setup`, `channels/signal`, `channels/signal/setup`, `channels/whatsapp`, `channels/whatsapp/bridge`, `channels/whatsapp/setup`, `channels/yamledit`, `router` | the messaging-channel contract (`channels`), the concrete channels, their setup helpers, and the inbound router |
| **tui/gui** | `tui`, `conciergetui`, `api` | the terminal UIs, and the daemon's HTTP API with its embedded web GUI bundle |
| **post-office** | `postoffice`, `postoffice/mcpserver`, `postoffice/tokensync` | the message store, the post-office MCP server, the token sync |
| **op-read/onepassword** | `onepassword` | the 1Password reader behind `op-read` |
| **acp-wrapper** | `acpwrapper` | the core of the `acp-wrapper` binary |
| **orch cli** | `launchconfig`, `service` | used only by one CLI sub-command each (`orch setup`, `orch service`). This group is an addition to the six the task named, because these two fit none of them. |
| **shared foundation** | `session`, `task`, `project`, `policy`, `sbx`, `pathlock`, `hostgit`, `gitsign`, `lifecycle`, `mcpgateway`, `acpclient`, `audit`, `notify` | data models, on-disk formats and leaf helpers used by two or more groups. It imports nothing outside itself. |

Two placements are judgment calls, and the follow-up should keep them:

- `channels` (the contract) is in **channels**, not the foundation, even
  though `daemon` and `postoffice` import it. So the diagram shows the
  daemon → channels and post-office → channels edges, labelled "contract
  only".
- `terminal`, `control` and `taskgraph` are in **core daemon** even though
  `tui` and `conciergetui` import them. That is the TUI → core coupling
  section 4.3 is about.

## 4. How decoupled are they?

The component-level import edges (from `go run ... | sed -n '/component
edges/,$p'`; foundation edges left out):

| from → to | package edges |
|---|---|
| core daemon → channels | `daemon → channels` |
| core daemon → post-office | `daemon → postoffice`, `daemon → postoffice/mcpserver` |
| core daemon → tui/gui | `daemon → api` |
| channels → core daemon | `router → acpchat` |
| channels → post-office | `router → postoffice` |
| post-office → channels | `postoffice → channels` |
| post-office → op-read/onepassword | `postoffice/tokensync → onepassword` |
| tui/gui → core daemon | `tui → control`, `tui → taskgraph`, `tui → terminal`, `conciergetui → terminal` |
| tui/gui → post-office | `tui → postoffice` |
| acp-wrapper → (only) shared foundation | `acpwrapper → acpclient, gitsign, lifecycle, mcpgateway, policy, project, sbx, session, task` |

No internal package outside **channels** imports a concrete channel. Nothing
imports `acpwrapper`, `tui`, `conciergetui` or `onepassword` except their own
binary or sub-command code in `cmd/` (and, for `onepassword`,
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

**Well decoupled. The daemon sees only interfaces, and `cmd/orch` wires the
concrete channels in.**

- `internal/daemon` imports `internal/channels` (the contract:
  `channels.Registry`, `ConversationIndex`, `ConversationTarget`,
  `SendResult`, the conversation kinds, `DefaultWolfStartInterval`) and
  `internal/notify` (`notify.Sender`). That is all.
- `internal/channels` itself imports only `notify`.
- The concrete channels enter in `cmd/orch/channels.go`. `setupChannels`
  builds a factory table (`whatsapp.Factory`, `signal.Factory`,
  `slack.Factory`) into a `channels.Registry`. `daemonChannels.options`
  passes it as `daemon.WithChannels(...)` / `daemon.WithNotifier(...)`.
  `daemonChannels.start` builds the `router.Router` over a `daemonSource`
  adapter (`router.Source`) and a `postoffice.Dispatcher`.
- `router` (inbound messages → agent sessions) is not imported by
  `internal/daemon` either. It depends on the daemon side only through
  `router → acpchat` (joining an ACP conversation) and `router → postoffice`.

Edges that couple them, and what would change:

1. `daemon → channels`: the contract. To cut even this, the handful of types
   the daemon needs (`Registry` as an interface, `ConversationTarget`,
   `SendResult`) could move into a small contract package (or into `notify`,
   which is already the daemon's notification interface). Then the
   channel-foundation helpers (chunking, config, routing) would sit wholly on
   the channels side.
2. `postoffice → channels`: the post-office `Dispatcher` (fan-out to channels)
   lives in the store package. So everything that imports `postoffice` (the
   `post-office` binary, the TUI, the daemon) also links the channel
   contract. Moving `Dispatcher` and the `Route`/`Resolver` glue into a
   sub-package (e.g. `postoffice/dispatch`) would remove `channels` and
   `notify` from the post-office binary and from the TUI.
3. Within channels: `channels/slack → channels/whatsapp` and
   `channels/signal → channels/whatsapp` exist only for
   `whatsapp.ChunkMessage`. So Slack and Signal pull in WhatsApp and its
   Baileys `bridge`. Moving `ChunkMessage` into `internal/channels` (which
   already defines the `Chunker` interface) would make the three channels
   independent of one another.
4. `channels/slack → mcpgateway` is inherent: Slack is spoken over the Slack
   MCP through the daemon's gateway.

### 4.3 How decoupled is the core daemon from the TUI and GUI?

**The TUI and GUI never import the daemon. But the daemon imports the GUI's
package, and the TUI imports daemon-side packages.**

- `daemon → api` is a heavy edge (`api.WriteResult`, `api.Event`,
  `api.Server`, `api.Hub`, `api.Relays`, the `Action*` / `Event*` constants,
  and so on). `internal/api` is one package that holds the HTTP server, the
  client (`api.Client`, used by `tui`, `conciergetui`, `gui-login`,
  `status --api`, `prompts which/reload`), the shared wire types, and the
  embedded web GUI (`internal/api/web.go`: `//go:embed web`, about 290 KB of
  source). `api` imports no internal package, so the edge adds only `api` itself to
  the daemon's closure. It is a conceptual coupling: the daemon and every API
  client link the same package, GUI bundle included.
- `orch gui-login` is already minimal: `api` + `session`.
- `internal/tui` has two backends. The API backend needs only `api`. The
  file-based backend (`orch tui --root`, `--no-api`, in
  `internal/tui/backend_file.go`, `control.go` and `acpwatch.go`) reads and
  writes the daemon's files itself. That is where the TUI → core edges come
  from: `tui → control` (`control.Stop/Start/SummonWolf/Review/Cleanup`, the
  same write actions the daemon runs), `tui → taskgraph`, `tui → postoffice`
  (`postoffice.Open`, the inbox), `tui → session`, `tui → task`,
  `tui → project`, `tui → sbx` (`sbx.Alive`), and `tui → terminal` (opening
  tabs). As a result 18 of the TUI's 19 packages are also in the core daemon
  closure.
- `conciergetui → terminal` is for the `terminal.Placement` type and
  `terminal.Report`. `terminal` pulls in `agent` with it.

Edges that would need to change to decouple further:

1. Split `internal/api` into wire types and client (`api`), the server
   (`api/server`, the only part `daemon` needs beyond the types), and the GUI
   bundle (`api/web`, imported by the server only). Then `daemon → api/server`
   is the only daemon → GUI edge, and API clients stop linking the bundle.
2. Move the TUI's file backend into its own package (e.g. `tui/filebackend`)
   behind the `tui.Backend` interface that `FileBackend` and `APIBackend` already implement. Then `tui` on its own
   depends on `api` (plus shared types), and the
   `control`/`taskgraph`/`postoffice` edges belong to the file backend only.
   Going further, the file mode could be retired in favour of always talking
   to a daemon over the API.
3. Move `terminal.Placement` / `Report` (the values the TUIs pass to the
   daemon) into `api` or a small types package. Then `conciergetui` and the
   API-mode TUI no longer import `terminal` (and `agent`).

### 4.4 How decoupled is the core daemon from op-read and post-office?

**op-read: fully.** Its closure is `onepassword` alone, and no package in the
core daemon closure reaches `onepassword`. It is shared only with
`post-office` and `orch setup`, through `postoffice/tokensync → onepassword`.

**post-office: one way.** The `post-office` binary imports no core-daemon,
tui/gui or concrete-channel package. Its closure is the post-office group,
`onepassword`, and the foundation (`mcpgateway`, `session`, `task`, `sbx`,
`policy`, `pathlock`, `audit`), plus `channels` and `notify` through
`postoffice → channels`. The daemon, though, imports the post-office group:

1. `daemon → postoffice` is heavy and intended. The daemon reads and writes
   the same on-disk message store (`postoffice.Store`, `Message`,
   `Resolution`, the `Dir*` layout, session-prompt rules) that the
   `post-office` MCP server writes. The store package is the contract between
   the two processes. Like `session` for acp-wrapper, it could be called
   foundation.
2. `daemon → postoffice/mcpserver` is light: only
   `mcpserver.RecipientConcierge`, `RecipientWorkingmanAgent` and
   `DefaultRecipients` (`internal/daemon/recipient_inbox.go`,
   `schedulable.go`). Moving those recipient names into `postoffice` would
   drop the MCP server package from the daemon. Today that adds no new
   packages to the closure, since its imports are all there already. It would
   cut the last daemon → post-office-server edge.
3. `postoffice → channels` (see 4.2 point 2) is what makes the `post-office`
   binary link the channel contract.

### 4.5 Side finding: light sub-commands that link the whole daemon

These sub-commands reach the 30-package core daemon closure only for a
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

Groups as nodes, from the component edges in section 4. The shared
foundation is drawn once at the bottom. Every group except op-read and orch cli
depends on it. Binaries are drawn as stadium-shaped nodes, and dashed edges are
process-level relationships (no import).

```mermaid
flowchart TB
    orch([orch binary])
    acpbin([acp-wrapper binary])
    pobin([post-office binary])
    opbin([op-read binary])

    core[core daemon<br/>daemon, runner, scheduler, control,<br/>taskgraph, prompts, workspace, worktree, ...]
    ch[channels<br/>channels contract, slack, signal,<br/>whatsapp, router, setup helpers]
    ui[tui/gui<br/>tui, conciergetui, api + web bundle]
    po[post-office<br/>postoffice, mcpserver, tokensync]
    op[op-read/onepassword]
    acp[acp-wrapper<br/>acpwrapper]
    cli[orch cli<br/>launchconfig, service]
    found[(shared foundation<br/>session, task, project, sbx, policy,<br/>mcpgateway, gitsign, hostgit, audit, ...)]

    orch --> core
    orch -->|cmd/orch/channels.go wires| ch
    orch --> ui
    orch -->|orch setup| po
    orch --> cli
    acpbin --> acp
    pobin --> po
    opbin --> op

    core -->|daemon→channels, contract only| ch
    core -->|daemon→postoffice store,<br/>→mcpserver names| po
    core -->|daemon→api| ui
    ch -->|router→acpchat| core
    ch -->|router→postoffice| po
    po -->|postoffice→channels, contract only| ch
    po -->|tokensync→onepassword| op
    ui -->|tui file backend→control, taskgraph,<br/>→terminal| core
    ui -->|tui→postoffice| po

    core --> found
    ch --> found
    ui --> found
    po --> found
    acp --> found

    core -.->|launches as a process| acpbin
```

The heaviest edges to watch are `core → ui` (`daemon → api`), `ui → core`
(the TUI file backend), and the two "contract only" edges into channels. The
dashed `core ⇢ acp-wrapper` edge is the only link between the daemon and
`acp-wrapper`.
