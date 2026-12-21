// Package conciergetui is `orch concierge`: a small chat TUI over a running
// daemon's API for talking to the sandbox-concierge agent.
//
// Role: tui
//
// [Run] summons the concierge (POST /agents/concierge/summon, with the
// [Options] placement of the terminals its sandboxes open), attaches to
// its session relay (GET /sessions/{sid}/acp, mode interactive) and shows a
// scrolling transcript: what the user typed, the agent's streamed reply, and
// one short line per tool call or status change. Until the agent first shows
// output (or, joining a concierge already running, its conversation arrives)
// a spinner line above the input says the concierge is spinning up; a failed
// summon or attach, or the session ending, clears it too. Enter sends the line as a
// prompt, Esc or Ctrl-C during a turn cancels it, Ctrl-T flips the placement
// between tab and panel (summoning again with it) and the header shows it, and
// Ctrl-C at an idle prompt or Ctrl-D quits. While it runs it reports its terminal to the daemon
// ([api.Client.AttachTUI]), so the `ix-` sandbox tabs the concierge has the
// daemon open land in the terminal the user ran `orch concierge` from, and it
// polls GET /interactive-sessions to say in the chat when one opens or
// closes. However it exits — quit key, SIGINT/SIGTERM, a failure — it
// un-summons the concierge (POST /agents/concierge/unsummon). The sandboxes
// the concierge launched are left alone.
//
// # Key types
//
//   - [Client] and [Relay] — the daemon seams the model drives; [APIClient]
//     implements Client over an [api.Client], and *api.RelayConn is a Relay.
//     Tests use fakes.
//   - [Model] — the bubbletea model: phases (summoning, attaching, ready,
//     ended), the transcript and the input line. [New] makes one.
//   - [Sandbox] — the part of an interactive-session resource the chat
//     reports.
//   - [Options] — Run's input, output, stderr and placement.
//
// # Collaborators
//
// Built on [github.com/slimslenderslacks/work/internal/api] (Client, the
// session relay, the TUI registration) and
// [github.com/slimslenderslacks/work/internal/acpclient] (ParseStreamFrame
// and ParsePromptRecord decode the relay's frames, as internal/tui's
// remote_acp.go does), with internal/terminal detecting the terminal to
// report. It does not use internal/tui: the line input is a copy of that
// package's lineInput. Used by cmd/orch (concierge.go). See
// docs/explanation/concierge.md §4.2.
package conciergetui
