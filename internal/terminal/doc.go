// Package terminal opens sessions in new tabs of the user's terminal emulator
// (Ghostty, WezTerm, kitty or Rex) and tracks those tabs across orch restarts.
//
// Role: shared (daemon and TUI)
//
// Sessions that need a human at a real TTY each open in their own terminal tab,
// titled after their work stream: the --wolf-host wolf, the TUI's `:orch`/`:workspace`
// shells and `:session` claude session, and every agent when orch runs without
// --acp-image (or --acp-kit). ACP agents never get a tab.
//
// [Launcher] is the small interface the rest of orch uses ("open a tab titled X
// running Y", "focus tab X"). [Ghostty], [WezTerm], [Kitty] and [Rex] implement
// it by shelling out (AppleScript, `wezterm cli`, `kitty @`, `rex window`)
// through a [Runner], so tests can capture the argv. [Tab.Placement] picks a
// new tab or a panel (a split to the right of orch's pane, [PlacementPanel]);
// [ParsePlacement] reads it from flags and YAML. Rex opens a panel by default
// (`rex split` of orch's block, REX_BLOCK), and a tab as a window of the Rex
// session orch runs in. The others open tabs by default; WezTerm
// (`split-pane --right`) and kitty (`launch --location=vsplit`) also open
// panels, and Ghostty opens a tab either way. [ResolveFrom] picks the implementation and
// reports which [Source] it came from: first the terminal the attached TUI
// reported ([Reported], made by [Report] from the TUI's own environment, which
// [ForReported] turns into a Launcher whose commands run with the TUI's
// terminal variables, so a headless daemon still targets the TUI's terminal);
// then the terminal orch is running in, if [Detect] recognizes it (Rex first,
// since its terminals may inherit Ghostty's variables); then the `terminal:`
// setting in ~/.config/workingman/settings.yaml ([Settings]); otherwise an
// error that says no TUI is attached and explains how to set the setting.
// [Resolve] is ResolveFrom without a TUI source.
//
// Every new tab takes focus where the terminal allows it: OpenTab switches to
// the tab it opened (Ghostty's open script selects it and activates its window,
// WezTerm follows `spawn` with `activate-pane`, kitty's `launch` focuses by
// itself, Rex follows `window new` with `window focus` and a panel's `split`
// with `block focus`). Ghostty's Linux CLI
// can't switch tabs. A tab that opened but couldn't take focus is still opened
// and tracked: OpenTab wraps [ErrNotFocused], and TabLauncher reports it as
// [TabSession.FocusErr] (which internal/runner audits) instead of failing.
//
// [TabLauncher] adds session tracking on top. It adapts a Launcher to
// agent.Launcher and allows only one tab per session name: launching a session
// whose tab is still open focuses that tab instead. Tracking is file-based, in
// ~/.workingman/tabs/<name>.{json,pid}. The tab's command is wrapped so that it
// records its own pid, so tracking survives orch restarts and works the same
// way on every terminal.
//
// # Key types
//
//   - [Launcher] — one terminal emulator: Name, OpenTab, FocusTab.
//   - [Reported] — a terminal a client detected, with the allowlisted
//     variables its launcher needs; JSON-tagged for the daemon API.
//   - [Source] — where [ResolveFrom] found the terminal: "tui", "env" or
//     "settings".
//   - [Tab] and [TabRef] — what to open, and how to find an open tab again.
//   - [Placement] — tab or panel; "" is the terminal's default.
//   - [TabLauncher] — the agent.Launcher for tab sessions; [TabLauncher.Open]
//     also reports an already-open tab, and [TabLauncher.Focus] switches to a
//     session's tab by name.
//   - [TabSession] — the agent.Session for a command in a tab. Wait polls the
//     pid; Close sends SIGHUP; FocusErr says why a new tab didn't take focus.
//   - [AlreadyOpenError], [ErrFocusUnsupported], [ErrTabNotFound] — errors
//     the TUI turns into footer warnings. [ErrNotFocused] — a new tab opened
//     but couldn't take focus.
//
// # Collaborators
//
// Uses internal/agent for Spec, Session and the Launcher interface it
// implements. cmd/orch creates one TabLauncher and gives it to internal/runner
// (as Runner.Launcher, for host-wolf and `:session`/`:orch`/`:workspace` tabs) and to
// internal/tui, which uses TabLauncher.Focus to attach to a session's tab and
// turns ErrTabNotFound and ErrFocusUnsupported into footer warnings.
// internal/runner and internal/daemon pass AlreadyOpenError back to the TUI.
// cmd/orch also logs Detect's result at startup. See docs/explanation/terminal-control.md.
package terminal
