# Component cycles and how to decouple them

## Status

*Added 2026-12-26 at commit `4c3e410`.* Everything after this section is the
original analysis, kept as the historical record. It describes the code at
`dd567d0`, before any of it was implemented.

**Implemented** (proposals D, B, A, C1 and C2, the full recommended order of
[section 7](#7-recommended-order)):

| proposal | commit | what landed |
|---|---|---|
| **A** `internal/channelapi` | `1601c1f` | New stdlib-only foundation package holding the channel contract (`Channel` and the message/capability types, `Route`, `SendResult`, `ConversationTarget`/`ConversationIndex`, the `ConversationKind*` consts, `DefaultWolfStartInterval`, `WildcardTopic`, `FormatTopic`). `internal/channels/aliases.go` re-exports them. `postoffice/dispatch.go` and `internal/daemon` import `channelapi` instead of `channels`. |
| **D** recipient names into `postoffice` | `7c59b70` | `RecipientConcierge` and `RecipientWorkingmanAgent` live in `postoffice/model.go`; `mcpserver` keeps aliases. `daemon/recipient_inbox.go` no longer imports `mcpserver`. |
| **B** regroup `acpchat` | `81c5b78` | `internal/acpchat` moved from core daemon to the shared foundation in `groups.go`. No Go code changed. |
| **C1** `internal/gui` | `4c3e410` | `web.go`, `web/` and the bundle's tests moved from `internal/api` to `internal/gui` (`gui.Handler()`). `api.Config.Web` serves non-`/api/` paths (nil serves 404); `runDaemon` in `cmd/orch/main.go` sets it. |
| **C2** **api** group | `4c3e410` | New `api` group (`g_api`) holding `internal/api`; `internal/gui` joins tui/gui. |

The commits landed in the order A, D, B, C rather than D, B, A, C. Each
one regenerated [packages.md](../reference/packages.md).

**Left for later:**

- **C3**, splitting `api` into types+client and `api/server`.
- **C4**, thinning the reverse tui/gui → core daemon edges (`terminal.Placement`
  and `Report` into `api`, `taskgraph` into the foundation, the TUI file
  backend into its own package). `tui → control`, `tui → taskgraph`,
  `tui → terminal` and `conciergetui → terminal` all remain.
- The in-channels **`whatsapp.ChunkMessage`** fix: `channels/slack` and
  `channels/signal` still import `channels/whatsapp` for it.
- The open questions from proposal A: the `channels` aliases were **kept**
  (no caller was migrated to `channelapi` except `daemon` and `postoffice`),
  so two names still exist for every contract type. `channelapi.Resolution`
  was **not renamed** (e.g. to `CloseNotice`), so it still shares its name
  with `postoffice.Resolution`.

### Before and after, measured

Cross-component package edges (foundation edges left out), from the
generated [component graph](../reference/packages.md#component-graph) at
each commit:

| # | from → to (groups) | package edge | at `dd567d0` | at `4c3e410` | removed by |
|---|---|---|:-:|:-:|---|
| e1 | post-office → channels | `postoffice → channels` | ✓ | — | A, `1601c1f` (now `postoffice → channelapi`, foundation) |
| e2 | channels → post-office | `router → postoffice` | ✓ | ✓ | (kept: domain coupling) |
| e3 | core daemon → channels | `daemon → channels` | ✓ | — | A, `1601c1f` (now `daemon → channelapi`, foundation) |
| e4 | channels → core daemon | `router → acpchat` | ✓ | — | B, `81c5b78` (`acpchat` is foundation) |
| e5 | core daemon → post-office | `daemon → postoffice` | ✓ | ✓ | (kept: the store contract) |
| e6 | core daemon → post-office | `daemon → postoffice/mcpserver` | ✓ | — | D, `7c59b70` |
| e7 | core daemon → tui/gui | `daemon → api` | ✓ | — | C2, `4c3e410` (now core daemon → api) |
| e8 | tui/gui → core daemon | `tui → control`, `tui → taskgraph`, `tui → terminal`, `conciergetui → terminal` | ✓ | ✓ | (C4, not done) |
| e9 | tui/gui → post-office | `tui → postoffice` | ✓ | ✓ | |
| — | post-office → op-read | `postoffice/tokensync → onepassword` | ✓ | ✓ | |
| new | core daemon → api | `daemon → api` | — | ✓ | (e7 regrouped) |
| new | tui/gui → api | `tui → api`, `conciergetui → api` | — | ✓ | (C2; was inside tui/gui) |

Cycles, from strongly connected components computed over those group edges
at each commit:

| commit | group edges (non-foundation) | strongly connected sets of more than one group |
|---|--:|---|
| `dd567d0` (before) | 9 | {core daemon, channels, post-office, tui/gui} |
| `1601c1f` (A) | 7 | {core daemon, tui/gui} |
| `7c59b70` (D) | 7 | {core daemon, tui/gui} |
| `81c5b78` (B) | 6 | {core daemon, tui/gui} |
| `4c3e410` (C1, C2) | 7 | **none: the component graph is acyclic** |

A alone broke post-office ↔ channels, core daemon ↔ channels and the
three-group cycle through post-office, as predicted; C2 broke
core daemon ↔ tui/gui. The end state matches [section 6](#6-end-state)
edge for edge, without C4, so `taskgraph` is still core daemon and
`tui → taskgraph` and `conciergetui → terminal` remain.

Other effects, measured:

- `internal/daemon`'s internal closure is 29 packages (30 at `dd567d0`):
  `channels` and `postoffice/mcpserver` left, `channelapi` joined.
- D dropped `postoffice/mcpserver` and **34** packages from outside the module
  from `internal/daemon`'s closure (`go list -deps` at `1601c1f` vs
  `7c59b70`): the 29 third-party ones section 5 predicted, and 5 stdlib ones
  (`encoding/gob`, `hash/maphash`, `log/slog` and its two internal packages)
  rather than the 2 it estimated.
- The `post-office` binary links 12 internal packages (13 before):
  `channels` and `notify` left, `channelapi` joined. The `tui` closure is 18
  (19 before), for the same reason.
- `internal/gui` is imported only by `cmd/orch`.

The updated per-binary and per-sub-command numbers are in
[internal-package-deps.md](internal-package-deps.md).

## Original analysis (at `dd567d0`)

Research note, written 2026-12-26 against commit `dd567d0`. It describes the
code as it was then. It is analysis and design only: nothing in the code was
changed, and every new package, move and edge below is a proposal.

It follows [internal-package-deps.md](internal-package-deps.md), which defines
the component grouping, and the generated
[component graph](../reference/packages.md#component-graph), which shows the
cycles. The grouping is the `Groups` table in
[`internal/tools/pkgdoc/groups.go`](../../internal/tools/pkgdoc/groups.go).

## Summary

- Go forbids import cycles between packages, so every cycle here is between
  **components** (groups of packages). Today four components form a single
  strongly connected set: **core daemon**, **channels**, **post-office** and
  **tui/gui**. Each one can reach each of the others. Nine cross-component
  package edges (excluding the foundation) hold it together. They are
  listed in [section 1](#1-the-edges-today).
- **post-office ↔ channels** (question 1) comes from just two edges. One is
  `internal/postoffice → internal/channels`, for the Dispatcher's
  channel-contract types. The other is `internal/router → internal/postoffice`,
  for the store, which the router uses to answer requests from a chat. A new
  foundation package, `internal/channelapi`, that holds only the channel
  contract (interfaces and value types, stdlib only) removes the
  `postoffice → channels` edge.
- **core daemon ↔ channels** (question 2). The edges are
  `daemon → channels` (contract types again) and `router → acpchat`. The same
  `channelapi` package removes `daemon → channels`, so **one new package
  breaks both cycles**. `router → acpchat` is a grouping artefact: `acpchat`
  imports only `acpclient` and `session`. It is an ACP client library, not
  daemon logic. Moving it into the shared foundation is a one-line change to
  `groups.go` and needs no Go code.
- **core daemon → tui/gui** (question 3) is one edge, `daemon → api`.
  `internal/api` imports no internal package. It is the daemon's own HTTP
  server, its wire types and its client, and the `//go:embed web` GUI bundle
  (292 KB). The edge points into tui/gui only because the bundle and the
  client live in `api`. Moving the bundle into its own package
  (`internal/gui`, wired in by `cmd/orch`) and giving `api` its own **api**
  component removes the `core → tui/gui` edge. The reverse `tui → core` edges
  then no longer form a cycle.
- The `postoffice/mcpserver` recipient names that the task mentions under
  question 3 are a **core → post-office** edge, not a tui/gui one.
  `internal/daemon` imports `postoffice/mcpserver` for two string constants,
  and that one import brings the MCP go-sdk, `jsonschema-go`, `oauth2` and
  about 30 external packages into `internal/daemon`'s closure. Moving the two
  constants next to `postoffice.RecipientOperator` removes the edge.
- With the four proposals (A to D below) applied, the component graph is
  acyclic. Recommended order: D (constants), B (regroup `acpchat`),
  A (`channelapi`), C (GUI split and the **api** component). Only A and C are
  needed to break the cycles. B and D tidy edges that do not.

## Method

Edges were recomputed the way `pkgdoc` and the earlier note compute them:

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go list -deps -json ./...
```

Only non-test `Imports` count. `internal/tools/` and the test-only
`internal/channels/channeltest` are left out. Every edge between two
different groups, other than edges into the shared foundation, is listed
below. They match section 4 of
[internal-package-deps.md](internal-package-deps.md#4-how-decoupled-are-they)
exactly. The identifiers behind each edge come from reading the importing
files, cross-checked by grepping `pkg.Ident` in every non-test file that
imports the package. The before/after cycle sets were checked by computing
strongly connected components over the group edges.

## 1. The edges today

| # | from → to (groups) | package edge | importing files |
|---|---|---|---|
| e1 | post-office → channels | `postoffice → channels` | `postoffice/dispatch.go` |
| e2 | channels → post-office | `router → postoffice` | `router/postoffice.go`, `router/commands_resume.go` |
| e3 | core daemon → channels | `daemon → channels` | `daemon/channels_notify.go`, `inbox_notify.go`, `sleepy_head.go` |
| e4 | channels → core daemon | `router → acpchat` | `router/router.go`, `turn.go`, `permission.go`, `observe.go` |
| e5 | core daemon → post-office | `daemon → postoffice` | 9 files (`api_audit.go`, `api_writes.go`, `session_prompt.go`, `step_up*.go`, ...) |
| e6 | core daemon → post-office | `daemon → postoffice/mcpserver` | `daemon/recipient_inbox.go` |
| e7 | core daemon → tui/gui | `daemon → api` | 12 files (`api*.go`, `daemon.go`, `tui_registry.go`) |
| e8 | tui/gui → core daemon | `tui → control`, `tui → taskgraph`, `tui → terminal`, `conciergetui → terminal` | `tui/control.go`, `projects.go`, `task_tree.go`, `tab_attach.go`, ...; `conciergetui/model.go`, `client.go`, `run.go` |
| e9 | tui/gui → post-office | `tui → postoffice` | `tui/inbox.go`, `backend*.go`, `events_wire.go` |
| — | post-office → op-read | `postoffice/tokensync → onepassword` | (not part of a cycle) |

The cycles these edges close:

| cycle | edges |
|---|---|
| post-office ↔ channels | e1, e2 |
| core daemon ↔ channels | e3, e4 |
| core daemon ↔ tui/gui | e7, e8 |
| core daemon → post-office → channels → core daemon | e5/e6, e1, e4 |

```mermaid
graph LR
  core["core daemon<br/>daemon, runner, acpchat,<br/>terminal, control, taskgraph, ..."]
  ch["channels<br/>channels, channels/*, router"]
  po["post-office<br/>postoffice, mcpserver, tokensync"]
  ui["tui/gui<br/>tui, conciergetui,<br/>api + web bundle"]
  op["op-read/onepassword"]
  found[("shared foundation")]

  po -->|"e1 postoffice→channels<br/>Dispatcher: OutboundMessage, Route,<br/>Channel, Chunker, Resolver, ConversationIndex"| ch
  ch -->|"e2 router→postoffice<br/>Store, Message, Resolution, Outcome*"| po
  core -->|"e3 daemon→channels<br/>SendResult, ConversationTarget,<br/>ConversationIndex, kinds"| ch
  ch -->|"e4 router→acpchat<br/>Attach, Conversation, Event,<br/>PermissionRequest/Decision"| core
  core -->|"e5 daemon→postoffice store<br/>e6 →mcpserver: 2 recipient names"| po
  core -->|"e7 daemon→api<br/>Server, Hub, Event, WriteResult, ..."| ui
  ui -->|"e8 tui→control, taskgraph, terminal<br/>conciergetui→terminal"| core
  ui -->|"e9 tui→postoffice"| po
  po -->|tokensync→onepassword| op

  core --> found
  ch --> found
  po --> found
  ui --> found

  linkStyle 0,1 stroke:#d62728,stroke-width:3px
  linkStyle 2,3 stroke:#ff7f0e,stroke-width:3px
  linkStyle 5,6 stroke:#9467bd,stroke-width:3px
```

Red is the post-office ↔ channels cycle, orange is core ↔ channels, and
purple is core ↔ tui/gui.

## 2. post-office ↔ channels (question 1)

### How they are coupled

**e1: `internal/postoffice → internal/channels`.** Only `dispatch.go`, the
post-office `Dispatcher`, imports `channels`. The Dispatcher fans
operator-addressed messages out to every channel and tells the other channels
when a request is closed. It runs inside the daemon, started by
`daemonChannels.startDispatcher` in `cmd/orch/channels.go`. The Dispatcher
already takes its registry through its own interface, `postoffice.Outbound`
(`BroadcastRoutes`, `Send`, `Get`), which `*channels.Registry` satisfies. So
it uses only contract types from `channels`:

| identifier | kind | use in `dispatch.go` |
|---|---|---|
| `channels.OutboundMessage` | struct | the message `Outbound.Send` delivers |
| `channels.Route` | struct (from `config.go`) | `Outbound.BroadcastRoutes` result, one per delivery |
| `channels.Channel` | interface | `Outbound.Get` result, probed for optional capabilities |
| `channels.Chunker` | interface | `ch.(channels.Chunker)`: split long text before sending |
| `channels.Resolver`, `channels.Resolution` | interface, struct | `ch.(channels.Resolver)`: mark a sent message closed (Slack reaction) |
| `channels.ConversationIndex` | interface | `DispatcherConfig.Index`: record each sent request |
| `channels.ConversationTarget`, `ConversationKindPostOffice` | struct, const | the entry it registers, so a reply reaches the router |
| `channels.Registry` | — | doc comments only |

No other file in the post-office group imports `channels`.
`postoffice/mcpserver` and `postoffice/tokensync` reach it only through
`postoffice`. As a result the `post-office` binary, the TUI and the daemon
all link `channels` (its config parser, `Registry`, `Notifier`) and
`notify`, for a Dispatcher only the daemon runs.

**e2: `internal/router → internal/postoffice`.** Inbound chat messages can
answer post-office requests: a reply to the request's channel message, or a
top-level `#<short> answer`. `/inbox` lists the open requests, and `/resume`
writes a session prompt into the inbox. The router already takes the store
through its own interface (`router.PostOffice`: `Claim`, `ListOpen`, `Lookup`,
plus `commands_resume.go`'s sender interface), implemented by
`*postoffice.Store`. But the interface signatures, and the router's logic, use
the post-office data model:

| identifier | kind | file |
|---|---|---|
| `postoffice.Message`, `postoffice.Resolution` | structs | both files (interface signatures, rendering) |
| `postoffice.Outcome{Answered,Expired,Cancelled,Delivered,Rejected}`, `KindRequest` | consts | both |
| `postoffice.Responder`, `ResponderOperator`, `OperatorSender` | type, consts | both |
| `postoffice.ErrNotFound`, `ErrAlreadyClosed`, `ErrAmbiguousShortID` | errors | both |
| `postoffice.MatchShortID`, `postoffice.HumanDuration` | funcs | `postoffice.go` |
| `postoffice.NewMessage`, `postoffice.Draft`, `ValidSessionID`, `SessionRecipient`, `SessionPromptKind` | func, struct, funcs, const | `commands_resume.go` |
| `postoffice.Store` | struct | doc comments only (`*postoffice.Store implements it`) |

This edge is real domain coupling. Answering a request from a chat is a
post-office operation, and the router is the one that performs it. It
does not need to go away. The cycle only needs one of e1 or e2 removed, and
e1 is the one that is contract-only.

### Options

**A. New contract package `internal/channelapi` (recommended).** It is a
stdlib-only package in the **shared foundation** that holds the channel
contract and nothing else. These move into it from `internal/channels`:

| from | moves to `channelapi` |
|---|---|
| `channel.go` | `Channel`, `InboundHandler`, `InboundMessage`, `OutboundMessage`, `Chunker`, `Typer`, `Resolver`, `Resolution`, `HomeChatter`, `FormatTopic` |
| `config.go` | `Route` (with `Key`, `Notifies`; its yaml tags need no import), `DefaultWolfStartInterval`, `WildcardTopic` |
| `registry.go` | `SendResult` |
| `conversation.go` | `ConversationTarget`, `ConversationIndex`, `ConversationKindWolf`, `ConversationKindSleepyHead`, `ConversationKindPostOffice` |

These stay in `internal/channels`: `Config`/`Load`/`Parse`, `Registry`,
`Build`, `Factory`, `Notifier`, `Secret`/`Credentials` and
`FileConversationIndex`, which is the implementation of `ConversationIndex`.
`channels` gets an `aliases.go` with `type Channel = channelapi.Channel`,
`const ConversationKindWolf = channelapi.ConversationKindWolf`, and so on. So
the concrete channels, the router, `cmd/orch` and all the tests compile
unchanged. `ConversationTarget` keeps its JSON tags, so the on-disk
conversation index format does not change.

Imports after the move:

- `postoffice/dispatch.go` imports `channelapi` instead of `channels`. That is
  about 16 references in one file, a mechanical rename.
- `internal/daemon` imports `channelapi` instead of `channels`
  ([section 3](#3-core-daemon--channels-question-2)).
- `internal/channels` imports `channelapi` (aliases, `Registry`).
- `router` and the concrete channels keep importing `channels`, and can
  move to `channelapi` call by call later.

Resulting edges: `postoffice → channelapi`, `daemon → channelapi` and
`channels → channelapi`, all pointing into the foundation. **e1 and e3 are
gone.** e2 stays, but post-office no longer reaches channels, so
**post-office ↔ channels is no longer a cycle**. The `post-office` binary and
the TUI also stop linking `channels`, `notify` and `log/slog`.

```mermaid
graph LR
  ch["channels<br/>channels (Registry, config, aliases),<br/>channels/*, router"]
  po["post-office"]
  core["core daemon"]
  api[("foundation:<br/>channelapi")]
  ch -->|router→postoffice| po
  po -->|dispatch.go| api
  core -->|channels_notify.go, ...| api
  ch --> api
```

Size: one new package (about 200 lines moved from four files, plus a doc
comment), one alias file (about 30 lines), one changed file in `postoffice`
and three in `daemon` (`daemon/doc.go` comments too), and one line in the
`Groups` table. `internal/channelapi` is a new top-level path, so
`TestGroupsCoverModule` fails until it is added to the foundation group. No
behaviour changes.

Risks: few. Type aliases keep every identifier assignable, and the move does
not touch JSON or YAML formats. One open question is whether to keep the
aliases for good or migrate callers and delete them. If they stay, two names
exist for every type, which is easy to tolerate but should be decided.
`channels.Resolution` (a channel-facing close notice) and
`postoffice.Resolution` (the store's record) share a name. The move is a
chance to rename the channel one, e.g. `channelapi.CloseNotice`.

**A′. Move the Dispatcher out of `postoffice` (weaker).** Moving
`dispatch.go` into the channels group (e.g. `internal/channels/dispatch`)
also removes e1. But the Dispatcher uses unexported store internals
(`putDeliveries`, `listIDs`, `removeIfExists`, `Store.now`), which would have
to be exported. It is the only writer of `deliveries/`, so it belongs with
the store. And it leaves e3, so core ↔ channels stays a cycle. The earlier
note's `postoffice/dispatch` sub-package variant keeps the Dispatcher in the
post-office group, so it does not break this cycle either.

**A″. Regroup `internal/channels` itself into the foundation (zero code,
not recommended).** `internal/channels` imports only `notify`, so moving
the root package into the foundation group (and listing `channels/slack`,
`channels/signal`, ... explicitly in the channels group) makes the graph
acyclic with no Go change. But it hides the coupling rather than removing
it: the store, the TUI and `post-office` would still link the channel
config parser, `Registry` and `Notifier`. The earlier note deliberately put
`channels` in the channels group for this reason.

## 3. core daemon ↔ channels (question 2)

### How they are coupled

**e3: `internal/daemon → internal/channels`.** The daemon already takes its
senders through its own interfaces, `daemon.ChannelSender` (`SendTopic`) and
the inbox broadcaster (`Broadcast`), both implemented by `*channels.Registry`
and passed in by `cmd/orch` through `daemon.WithChannels` and
`daemon.WithNotifier`. What it still needs from `channels` is value types:

| identifier | kind | file and use |
|---|---|---|
| `channels.SendResult` | struct (holds a `Route`) | `channels_notify.go`, `inbox_notify.go`: results of `SendTopic`/`Broadcast`, logged and indexed |
| `channels.ConversationIndex` | interface | `channels_notify.go`: `WithChannels(sender, index, ...)` |
| `channels.ConversationTarget` | struct | `channels_notify.go`, `sleepy_head.go`: what a wolf or sleepy-head message registers, so a reply is routed back to the session |
| `channels.ConversationKindWolf`, `ConversationKindSleepyHead` | consts | same |
| `channels.DefaultWolfStartInterval` | const | `channels_notify.go`: default rate limit |
| `channels.Registry` | — | doc comments only |

`ConversationTarget` is a record that is genuinely shared: the daemon
writes it and the router reads it back, through the same `ConversationIndex`.
So it has to be one type that both can see. That is why inverting the
dependency with a daemon-local copy and an adapter in `cmd/orch` would be
worse than a shared contract.

**e4: `internal/router → internal/acpchat`.** The router attaches to a live
ACP session (the workingman agent, a wolf, sleepy-head) and talks to it. It
already abstracts the session as `router.Agent` (`Ask`, `Events`, `Close`)
with a swappable `router.Attacher`. But those signatures use `acpchat`'s
types:

| identifier | kind | file |
|---|---|---|
| `acpchat.Attach`, `acpchat.Conversation`, `acpchat.Options` | func, struct, struct | `router.go` (`AttachACP`, `Config.AttachOptions`) |
| `acpchat.AskOption`, `acpchat.FinalSegmentOnly` | func type, func | `router.go`, `turn.go` |
| `acpchat.Event`, `EventTurnEnd`, `EventGone` | struct, consts | `router.go`, `observe.go`, `turn.go` |
| `acpchat.PermissionRequest`, `PermissionDecision` | structs | `permission.go`, `turn.go` |
| `acpchat.ErrBusy`, `ErrRefused`, `ErrSessionGone`, `ErrNoSession`, `ErrClosed` | errors | `turn.go` |

`acpchat` imports only `acpclient` and `session`, both foundation packages.
It is a client library over `acpclient` ("join a live ACP session and
converse"), used by the router and by five daemon files (`api_relay.go`,
`step_up.go`, `stall.go`, `session_prompt.go`, `priming.go`). None of the
daemon's control loop is in it. It sits in **core daemon** only because the
daemon closure reaches it.

**The `cmd/orch` wiring is already inverted.** `internal/daemon` never
imports `router` or a concrete channel. `cmd/orch/channels.go` builds the
`channels.Registry`, passes it to the daemon through `daemon.WithChannels`
and `daemon.WithNotifier`, and builds the `router.Router` over
`daemonSource{d}` (a `router.Source` adapter over `*daemon.Daemon`), the
registry and the post-office store. That shape is right, so nothing needs to
change there.

### Proposals

**A (from question 1) removes e3.** Every identifier in the e3 table moves
to `channelapi`. `internal/daemon` then imports `channelapi` and no
`channels` package at all. **So yes, the same new package solves both
cycles:** after A alone, channels → core daemon (e4) still exists, but
nothing in the core daemon reaches channels, so there is no cycle.

**B. Regroup `acpchat` into the shared foundation (recommended, no Go
code).** This removes e4 from the component graph. It is a one-line move in
the `Groups` table (`internal/acpchat` from core daemon to the foundation).
`pkgdoc` then regenerates the graph and the core daemon view. The
foundation's rule ("imports nothing outside itself") holds, because
`acpchat → acpclient, session` are both foundation packages. If the
package's place on disk should match, a later option is
`git mv internal/acpchat internal/acpclient/chat`: 9 importing files, no API
change.

**B′. Invert the dependency instead (not recommended).** The router could
define its own `Event`, `PermissionRequest` and `PermissionDecision` types
and error values, with an adapter in `cmd/orch` translating from `acpchat`.
That would mean mirroring about 20 identifiers, plus an event-translation
goroutine and an error mapping, to decouple from a package that is already a
leaf library. It adds code without removing any real coupling.

After A and B, core daemon and channels have no edge in either direction.
They meet only in `cmd/orch`.

## 4. core daemon → tui/gui (question 3)

### Why the edge exists

**e7: `internal/daemon → internal/api`** is the only core → tui/gui edge.
`internal/api` imports **no internal package**. It contains four things:

1. **The server**: `api.Server`, `New`, `Config`, `Start`, `Close` and
   `Handler`. `daemon.WithAPI` builds it as `api.New(cfg, apiSource{d})`, and
   the daemon implements the server's interfaces (`api.Source`, `Actions`,
   `Resources`, `Relays`, `Prompts`, `PromptReloader`, `TUIClients`). The
   server is already inverted: it calls the daemon through interfaces that
   `api` defines.
2. **The wire types and the event hub**, used by both sides:
   - `api_events.go`: `Event`, `NewEvent`, `Hub`, `NewHub`, `DefaultRingSize`, `Cause*`, 30 or so `Event*` names.
   - `api_writes.go`, `api_tasks.go`, `api_sessions.go`: `WriteRequest`, `WriteResult`, `MatchETag`, `WithCurrent`, `Action*`, `Err*`, the request structs.
   - `api_projects.go`, `api_audit.go`: `ProjectQuery`, `MessageQuery`, `AuditQuery`, `Intake*`, `Messages*`, `Prefix`.
   - `api_relay.go`: `RelaySession`, `RelayState`, `LogFrame`, `LogReader`, `Upstream`.
   - `api_tui_clients.go`, `tui_registry.go`: `TUILease`, `TUILeaseTTL`, `TUIRegistration`.

   That is about 100 distinct identifiers across 12 files.
3. **The client**: `api.Client`, `Discover`, `client_*.go`, `login.go`. It
   is used by `tui`, `conciergetui`, `orch gui-login`, `orch status --api`
   and `orch prompts which/reload`. The daemon does not use it.
4. **The GUI bundle**: `web.go` (`//go:embed web`, `webHandler`) and `web/`
   (16 files, 292 KB). The daemon never names it. It arrives through
   `Server.Handler`, which passes `webHandler()` to `guard` for every
   non-`/api/` path.

The edge counts as core → tui/gui only because the `Groups` table puts
`api` in tui/gui, on account of parts 3 and 4. For parts 1 and 2 (everything
the daemon uses), `api` is the daemon's own API layer.

What the task attributes to this question but is not a tui/gui edge:

- **e6, `daemon → postoffice/mcpserver`**, is core → post-office. In
  `recipient_inbox.go` the daemon uses `mcpserver.RecipientConcierge` and
  `mcpserver.RecipientWorkingmanAgent`, two string constants that name the
  nudged recipients. See proposal D.

The reverse edges, **e8**, are what make core ↔ tui/gui a cycle:

| edge | identifiers | why |
|---|---|---|
| `tui → control` | `Stop`, `Start`, `Show`, `Hide`, `SummonWolf`, `Review`, `Cleanup`, `DisplayName` | the file backend (`orch tui --root`, `--no-api`) performs the daemon's write actions itself |
| `tui → taskgraph` | `Load`, `Runnable`, `Queued`, `InFlight`, `WaitingOnIntegration`, `OverlapReason`, `ExclusiveReason`, `GlobsOverlap`, `ParallelismNote*`, `ExclusiveInvalidHint` | the projects view explains why tasks are queued |
| `tui → terminal` | `TabLauncher`, `ErrTabNotFound`, `ErrFocusUnsupported`, `AlreadyOpenError`, `Report` | the TUI opens and focuses terminal tabs locally |
| `conciergetui → terminal` | `Placement`, `PlacementTab/Panel/Default`, `Report` | values it sends to the daemon's summon request |

### Proposals

**C1. Split the GUI bundle out of `api` into `internal/gui` (recommended).**

- Move `internal/api/web.go` and `internal/api/web/` to `internal/gui`, which
  exports `gui.Handler() http.Handler`. `serveIndex` and the method check
  move with it. The method check uses `api`'s unexported `writeError`, so it
  either gets its own plain JSON error or uses an exported helper from
  `api`. `guiCSP` stays in `api.Server.guard`, which still sets headers on
  every response.
- Add `Web http.Handler` to `api.Config`. `Server.Handler` passes `s.cfg.Web`
  to `guard`, and a nil value serves 404 for non-`/api/` paths. That is a
  sensible default for tests and for a daemon built without the GUI.
- In `cmd/orch/main.go` (`runDaemon`), set `apiCfg.Web = gui.Handler()`
  before `daemon.WithAPI(apiCfg)`. `cmd/orch` is the only importer of `gui`.
- Move `internal/api/web_test.go` to `internal/gui`. The GUI-path cases in
  `login_test.go` set `Config.Web`.

Edges removed: none at package level yet (`daemon → api` stays). Added:
`cmd/orch → gui`. Effect: the daemon and every API client (`tui`,
`conciergetui`, `gui-login`, `status`) stop linking the 292 KB bundle, and
`api` becomes the API alone. Size: 2 Go files and the `web/` directory
moved, about 4 lines changed in `server.go`, 1 field in `config.go`, 1 line in
`cmd/orch`, and 2 test files. Risk: low. The CSP and the
`index.html` fallback for app routes (`/login`, `/projects/{id}`) have to be
preserved. The existing `web_test.go` covers them, and moves with the code.

**C2. Give `api` its own component (recommended, `groups.go` only).** After
C1, `api` is the daemon's HTTP API contract (server, wire types and client)
and imports nothing internal. The grouping should say so. Make it a new
**api** group (Mermaid ID e.g. `g_api`), and leave tui/gui as `tui`,
`conciergetui`, `gui`. Then `daemon → api` is core daemon → api,
`tui → api` is tui/gui → api, and **core → tui/gui is gone**. e8 is still
there, but with no edge back it is not a cycle. C2 alone, without C1, also
breaks the cycle, but it would put the GUI bundle in the "api" box, which
is the same misleading grouping in reverse.

Putting `api` in the shared foundation instead also works mechanically. But
the foundation is "data models, on-disk formats and leaf helpers", and an
HTTP server with login sessions is not one. A separate box is clearer.

**C3. Split `api` into types+client and `api/server` (optional, later).**
This would let API clients stop linking the server, and let the daemon depend
on the server explicitly. `api` is 10.7k lines, and server and client share
unexported helpers (`writeError`, the `Code*` errors, ETag handling). It is a
large refactor, and the component graph does not need it. It is worth doing
only if the client is wanted outside `orch`.

**C4. Thin the reverse edges e8 (optional).** These are not cycles after C1
and C2, but they keep `tui`'s closure at 18 core packages:

- Move `terminal.Placement` (with its constants) and `terminal.Report` /
  `Reported` into `api`: they are values sent over the API. Then
  `conciergetui` no longer imports `terminal` (and `agent`). That is 3 files
  in `conciergetui` and 1 in `tui`, with aliases left in `terminal`.
- Regroup `taskgraph` into the shared foundation. It imports only `project`
  and `task`, and is a read-only analysis of a project's tasks used by the
  daemon, `control` and the TUI. One line in the `Groups` table.
- `tui → control` and `tui → terminal` (`TabLauncher`) are the file backend
  and local tab handling. They go away only if the file backend moves to
  `tui/filebackend` behind `tui.Backend` and is retired, as in section 4.3 of
  [internal-package-deps.md](internal-package-deps.md#43-how-decoupled-is-the-core-daemon-from-the-tui-and-gui).

## 5. Proposal D: recipient names out of `mcpserver`

`postoffice.RecipientOperator` already lives in `postoffice/model.go`. This
proposal moves `RecipientConcierge` (`"concierge"`) and
`RecipientWorkingmanAgent` (`"workingman-agent"`) from
`postoffice/mcpserver/server.go` next to it. `mcpserver` keeps
`const RecipientConcierge = postoffice.RecipientConcierge` aliases for its
own 4 uses, and `daemon/recipient_inbox.go` switches its 2 references to
`postoffice`. Edge removed: e6 (`daemon → postoffice/mcpserver`). The
component edge core → post-office stays (e5). Effect on `internal/daemon`'s
closure: `postoffice/mcpserver` and 31 packages from outside the module (29 third-party, 2 stdlib) drop out,
including `github.com/modelcontextprotocol/go-sdk/*`,
`github.com/google/jsonschema-go`, `golang.org/x/oauth2`,
`github.com/segmentio/{asm,encoding}` and `golang.org/x/time/rate`. The `orch`
binary still links them, through `orch setup` and the post-office wiring, so
its size does not change. Size: 3 files. Risk: none.

## 6. End state

The groups after A to D: **api** is new, `gui` joins tui/gui, and
`channelapi`, `acpchat` (and, with C4, `taskgraph`) are in the foundation.

| from → to | package edges |
|---|---|
| core daemon → post-office | `daemon → postoffice` |
| core daemon → api | `daemon → api` |
| channels → post-office | `router → postoffice` |
| tui/gui → api | `tui → api`, `conciergetui → api` |
| tui/gui → core daemon | `tui → control`, `tui → terminal` (+ `taskgraph`, `conciergetui → terminal` without C4) |
| tui/gui → post-office | `tui → postoffice` |
| post-office → op-read | `tokensync → onepassword` |
| everything → foundation | incl. `daemon, postoffice, channels → channelapi`; `daemon, router → acpchat` |

There are no cycles. The component order is foundation < api, post-office <
core daemon, channels < tui/gui, with `cmd/orch` wiring the channels, the
router, the Dispatcher and the GUI into the daemon.

```mermaid
graph LR
  orch(["cmd/orch"])
  core["core daemon<br/>daemon, runner, terminal,<br/>control, ..."]
  ch["channels<br/>channels, channels/*, router"]
  po["post-office<br/>postoffice, mcpserver, tokensync"]
  api["api (new group)<br/>server, wire types, client"]
  ui["tui/gui<br/>tui, conciergetui, gui (bundle)"]
  op["op-read/onepassword"]
  found[("shared foundation<br/>+ channelapi, acpchat, (taskgraph)")]

  orch -->|wires Registry, router,<br/>Dispatcher, gui.Handler| core
  orch --> ch
  orch --> ui
  core -->|daemon→postoffice| po
  core -->|daemon→api| api
  ch -->|router→postoffice| po
  ui -->|client| api
  ui -->|tui file backend| core
  ui -->|tui→postoffice| po
  po -->|tokensync| op

  core --> found
  ch -->|channelapi, acpchat| found
  po -->|channelapi| found
  ui --> found
```

## 7. Recommended order

| step | proposal | removes | adds | size | needed to break a cycle? |
|---|---|---|---|---|---|
| 1 | **D** recipient names into `postoffice` | e6 `daemon → mcpserver` | — | 3 files | no; trims 31 packages from `daemon`'s closure |
| 2 | **B** regroup `acpchat` into the foundation | e4 at component level | — | `groups.go` 1 line + `task docs` | no, once A is in; alone it breaks nothing |
| 3 | **A** `internal/channelapi` contract with aliases | e1 `postoffice → channels`, e3 `daemon → channels` | `postoffice, daemon, channels → channelapi` | 1 new package, 1 alias file, 4 changed files, `groups.go` 1 line | **yes**: post-office ↔ channels, core ↔ channels |
| 4 | **C1** `internal/gui` bundle, `api.Config.Web` | `daemon`'s and the clients' link to the bundle | `cmd/orch → gui` | 2 Go files + `web/` moved, ~6 lines, 2 tests | no, but C2 relies on it to group honestly |
| 5 | **C2** new **api** group | e7 as core → tui/gui | core → api, tui/gui → api | `groups.go` | **yes**: core ↔ tui/gui |
| later | **C4**, **C3**, and the in-channels `whatsapp.ChunkMessage` fix from section 4.2 of the earlier note | e8 (part) | — | small (C4) to large (C3) | no |

Steps 1 and 2 are independent and safe to land first. Step 3 is the largest
step that changes code, and it is purely mechanical with type aliases. Steps
4 and 5 go together. Each step leaves the build and the tests green on its
own. Steps 2, 3 and 5 change the `Groups` table, so the generated
[component graph](../reference/packages.md#component-graph) changes with them
through `task docs`.
