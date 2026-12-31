# Terminal control for host sessions

How orch controls the host terminal: it opens, finds and switches to the
tabs and panels that host sessions run in.

orch doesn't use tmux. Most agents run as ACP sessions (`--acp-image`). You
watch those in the TUI's `a` tab view and never need a terminal of their own.
The sessions that do need a human at a real TTY each open in a **new tab (in Rex, a panel; see
[Tab or panel](#tab-or-panel)) of the terminal your `orch tui` runs in** (or, with no TUI attached, the
terminal the daemon (`orch daemon`) was started from; see
[Which terminal](#which-terminal)). The daemon always opens them: `:session`, `:orch`, `:intake` and `:workspace` in an attached `orch tui` are
API calls that ask the daemon to open the tab:

| session | opened by | session name | tab title |
|---|---|---|---|
| host wolf (`--wolf-host`) | the daemon, when the project blocks | `wolf-<branch>` | project name |
| `:session` claude (in the `session-<work-stream>` sandbox) | the daemon, on the TUI command | `session-<work-stream>` | project name |
| `:orch` shell (bash in the work stream's orch directory) | the daemon, on the TUI command | `orch-<work-stream>` | project name |
| `:intake` editor (neovim on a new intake file in the work stream's `intake/` directory) | the daemon, on the TUI command, in a panel to the right of the current session | `intake-<work-stream>` | `<work-stream>-intake` |
| `:workspace` shell (bash at the root of the wsp workspace) | the daemon, on the TUI command | `workspace-<work-stream>` | project name |
| any agent, when orch runs **without** `--acp-image` (or `--acp-kit`) | the daemon | `<kind>-<task-or-branch>` | project name |

The tab title is always the project's (work stream's) name. The session name
is the key orch uses to track the tab.

## Tab or panel

A terminal orch opens can be a new **tab** or a **panel**: a split to the
right of the pane orch (the TUI, or the daemon) runs in. `terminal.Tab` has a
`Placement` field: `tab`, `panel`, or empty for the terminal's default
(`terminal.ParsePlacement` reads it from a flag or YAML value; `default` means
the same as empty).

Callers choose it through `terminal.TabLauncher.OpenPlaced(ctx, spec,
placement)`; `Open` and `Launch` ask for the default. The runner passes
`runner.InteractiveSpec.Placement` to `OpenPlaced` whenever its launcher has
it. Today only concierge `ix-` sandboxes set it: from the request's
`spec.placement`, or else from the daemon's concierge default
(`Daemon.SetConciergePlacement`, which the `orch concierge` TUI sets per
summon) — see [concierge](../research/concierge.md) §6.2. The placement is recorded with
the interactive session, so restarting an exited `ix-` session from the TUI or
the API opens it the same way. Every other launch (`:session`, `:orch`,
`:workspace`, the host wolf) gets the default. The placement applies only to a
new terminal: one that is already open is focused where it is.

| terminal | default | `panel` | `tab` |
|---|---|---|---|
| Rex | panel | `rex split` of orch's block | `rex window new` |
| WezTerm | tab | `wezterm cli split-pane --right` | `wezterm cli spawn` |
| kitty | tab | `kitty @ launch --type=window --location=vsplit` | `kitty @ launch --type=tab` |
| Ghostty | tab | a tab (Ghostty can't split from the outside) | a tab |

Everything else on this page applies to panels too: a panel takes focus, is
tracked by the pid of its command (closing the panel ends the command), and
running the same command again switches to the open panel. "Tab" below means
either.

## New tabs take focus

Every tab orch opens, whichever path opens it (`:session`, `:orch`,
`:workspace`, a concierge `ix-` sandbox, the host wolf, a non-ACP agent),
becomes the selected tab and brings its window and the terminal to the front,
where the terminal allows it. All of them go through `terminal.TabLauncher`,
so this is done once, in each terminal's `OpenTab` (see
[Per-terminal mechanics](#per-terminal-mechanics)). Ghostty on Linux can't
switch tabs from the outside, so there the new tab only gets whatever focus
Ghostty gives it.

If the tab opens but switching to it fails, the open still succeeds: the tab
is tracked as usual and the runner writes a `tab_focus_failed` audit line with
the reason.

## One tab per session

If a session's tab is already open, orch doesn't open a second one. Running
`:session`, `:orch` or `:workspace` again for the same work stream:

1. leaves the existing tab running,
2. switches to it (brings its window and the terminal to the front), and
3. shows a warning in the TUI footer:
   `⚠ session tab for <project> is already open — switched to it`.

   If the terminal can't switch tabs from the outside (Ghostty on Linux), the
   warning says to switch to it yourself instead.

The daemon side behaves the same way. If orch restarts while the host wolf's
tab is still open, the relaunched wolf adopts that tab instead of opening a
duplicate.

**Attaching from the sessions pane.** Enter or click on a session row:

- **ACP session:** opens the TUI's ACP tab view on that session, as before.
- **Session in a terminal tab:** switches to that tab. If the switch fails, the
  footer shows `attach <name>: …`. Typical reasons: the tab was closed, or the
  terminal can't switch tabs.

### How open tabs are tracked

`terminal.TabLauncher` (`internal/terminal/tabs.go`) keeps its tracking files
in `~/.workingman/tabs/`, so tracking survives an orch restart:

- `<session>.json` holds the title, the terminal, the terminal's tab id, the
  placement it was asked for (omitted for the default), and when the tab was
  opened. It's written as soon as the terminal accepts the
  tab.
- `<session>.pid` holds the pid of the command running in the tab. The command
  is wrapped in `sh -c 'echo $$ > <session>.pid; exec "$@"'`, so the recorded
  pid belongs to the command itself.

A session counts as open while that pid is alive. During the first minute
after a tab opens, before its command has recorded a pid, the `.json` alone
counts. Stale files are removed when they're noticed.

Tracking by pid rather than by asking the terminal works the same way on every
terminal, including ones whose scripting can't list tabs. Closing a tab sends
the command SIGHUP, so tracking follows the tab. The daemon stopping a session
(for example `:stop` on a host-wolf project) sends that same SIGHUP.

The tab's process is a child of the terminal, not of orch, so it wouldn't
inherit orch's environment. `PATH` (augmented at startup) and `SSH_AUTH_SOCK`
(the private signing agent from `service.sh`) are passed through explicitly
(`terminal.ForwardedEnv`).

## Which terminal

The daemon is often started without a terminal of its own: under
`brew services` launchd sets none of the variables below, and a daemon
restarted from a script or a different terminal sees the wrong ones. So the
terminal is resolved **each time a tab is opened or focused**, not at
startup, and the first choice is the terminal you are looking at: the one
your `orch tui` runs in. `Daemon.ResolveTerminal` (`internal/daemon/tab_terminal.go`)
tries, in order:

1. **The attached TUI** (source `tui`). The terminal reported by the most
   recently attached `orch tui` that is still connected (see
   [How the TUI reports its terminal](#how-the-tui-reports-its-terminal)).
   Its tabs open in that terminal even when the daemon has no terminal
   variables at all. A TUI running in a terminal orch can't open tabs in
   (Terminal.app, iTerm2) still registers, with no name; the daemon then
   falls through to the next step, and the error in step 4 says so.
2. **The daemon's environment** (source `env`). The terminal the daemon was
   started from, detected from its own environment (`scripts/service.sh` passes that
   environment on to `orch daemon`). Rex is checked before anything else:
   `REX_BLOCK` (which Rex sets in every terminal it opens), `TERM_PROGRAM=rex`
   or `TERM=xterm-rex` selects Rex. Rex is built on libghostty and is often
   started from another terminal, so its terminals can also carry Ghostty's
   (or that terminal's) variables; Rex wins over them. After that,
   `TERM_PROGRAM` is checked (`ghostty`, `WezTerm`, `kitty`), then
   terminal-specific variables: `GHOSTTY_RESOURCES_DIR`/`GHOSTTY_BIN_DIR`,
   `WEZTERM_PANE`/`WEZTERM_UNIX_SOCKET`, `KITTY_WINDOW_ID`/`KITTY_PID`, and
   `TERM=xterm-ghostty` / `xterm-kitty`. The same detection
   (`terminal.Detect`) is what the TUI runs on its own environment for step 1.
3. **Settings** (source `settings`). Otherwise the daemon reads
   `~/.config/workingman/settings.yaml` (or
   `$XDG_CONFIG_HOME/workingman/settings.yaml` when that's set):

   ```yaml
   # The terminal orch opens session tabs in when no attached TUI reports
   # one and the daemon can't tell which terminal it's running in:
   # ghostty, wezterm, kitty or rex.
   terminal: ghostty
   ```

   A missing file is fine. An unsupported value or malformed YAML is an error.
   The setting is the fallback, so an attached TUI or a detected terminal wins
   over it.
4. **None.** The launch that needed the tab fails, and the sandbox or session
   it was for is left as it is (a concierge `ix-` sandbox is still created).
   The error is shown in the TUI footer for `:session`/`:orch`/`:workspace`,
   reported back to the concierge for an `ix-` sandbox, or as
   `session_start_error` in the audit log for the wolf. It says why each
   source failed and how to fix it:

   ```
   don't know how to open a terminal tab: no TUI is attached to report its
   terminal, and none was detected here (TERM_PROGRAM=unknown): run the TUI
   from ghostty/wezterm/kitty/rex, or set `terminal: ghostty` in
   ~/.config/workingman/settings.yaml
   ```

   With a TUI attached from an unsupported terminal the first clause reads
   `the attached TUI runs in a terminal orch can't open tabs in (unknown)`.

A `terminal.TabLauncher` without the daemon's resolver (`terminal.Resolve`)
uses steps 2–4 only.

### How the TUI reports its terminal

When `orch tui` attaches to the daemon over the API, it runs
`terminal.Report` on its own environment: `terminal.Detect`, plus the few
variables that terminal's launcher needs to reach *this* instance of it. It
sends them as `POST /api/v1/tui-clients`:

```json
{"id": "tui-3f9a0c1d2e4b5a69",
 "terminal": {"name": "kitty",
              "env": {"KITTY_LISTEN_ON": "unix:/tmp/kitty-1234", "KITTY_WINDOW_ID": "3"}}}
```

Only an allowlist per terminal is forwarded, never the TUI's whole
environment:

| terminal | variables forwarded | why |
|---|---|---|
| `rex` | `REX_SESSION`, `REX_BLOCK`, `REX_BIN_DIR` | the `rex` CLI targets the session in `REX_SESSION` (or, without one, the block in `REX_BLOCK`); `REX_BIN_DIR` picks the binary matching the running Rex server |
| `wezterm` | `WEZTERM_UNIX_SOCKET`, `WEZTERM_PANE` | `wezterm cli` finds the GUI through its socket and spawns next to the pane |
| `kitty` | `KITTY_LISTEN_ON`, `KITTY_WINDOW_ID`, `KITTY_PID` | `kitty @` reaches kitty through `KITTY_LISTEN_ON` when it is not run from inside one of its windows, as the daemon never is |
| `ghostty` | `GHOSTTY_BIN_DIR`, `DBUS_SESSION_BUS_ADDRESS` | `ghostty +new-tab` (Linux) reaches the running instance over the D-Bus session bus; `GHOSTTY_BIN_DIR` picks the matching `ghostty` binary. On macOS the AppleScript path needs no environment |

The daemon builds that terminal's launcher with `terminal.ForReported`: its
commands (`rex`, `wezterm cli`, `kitty @`, `ghostty +new-tab`) run under
`env`, with exactly the reported values of those variables and with the
ones the report lacks removed, so the daemon's own (possibly stale) values
can't redirect the tab to another terminal. Everything else in the tab's
environment is as described in [How open tabs are tracked](#how-open-tabs-are-tracked).

A registration is a lease, not a property of the TUI's event stream, which
drops and resumes in normal operation. The TUI renews it with
`POST /api/v1/tui-clients/{id}/heartbeat` every 15 s; one not renewed for
45 s expires (audit line `tui_expired`), so a TUI that was killed or whose
machine slept stops counting within a minute. A clean exit drops it at once
with `DELETE /api/v1/tui-clients/{id}`. The registry is in memory, so after a
daemon restart the next heartbeat gets a 404, or the event stream comes back
with `replay: reset`, and the TUI registers again. With several TUIs
attached, the most recently attached one wins; when it detaches or expires,
the previous one takes over. The GUI and other API clients don't register.

Reporting never stops the TUI from attaching. A failure (an older daemon that
doesn't serve `/tui-clients`, a refusal) is printed as
`orch tui: warning: reporting this terminal to the daemon: …` after the TUI
exits, and tabs fall back to steps 2–4. The endpoints need the API's write
scope; registering and unregistering are audited as `api_write` lines like
other writes, heartbeats are not.

### Seeing which terminal was chosen

Every resolution is audited:

- `terminal_resolved terminal=kitty source=tui` (`source` is `tui`, `env` or
  `settings`), or
- `terminal_resolve_failed err="don't know how to open a terminal tab: …"`.

The last one is also the snapshot's `terminal` field
([state-snapshot.md](../reference/state-snapshot.md#terminal)), shown by
`orch status` as `terminal: kitty (source: tui)` or `terminal: none (<error>)`.
It is absent until the daemon first opens or focuses a tab.

The `daemon_start` audit line's `terminal_env=…` is only step 2 at startup
(what the daemon's own environment says), not necessarily where tabs open.

## Per-terminal mechanics

### Ghostty on macOS

orch drives Ghostty through its AppleScript dictionary with `osascript -e …`.

To open a tab:

```applescript
tell application "Ghostty"
	set cfg to new surface configuration
	set initial working directory of cfg to "/path/to/workspace"
	set command of cfg to "sh -c '…' … env PATH=… claude --dangerously-skip-permissions …"
	if (count of windows) is 0 then
		set w to new window with configuration cfg
		set t to selected tab of w
	else
		set w to front window
		set t to new tab in front window with configuration cfg
	end if
	set name override of t to "my-project"
	try
		select tab t
		activate window w
		activate
	on error errMsg
		return (id of t) & linefeed & errMsg
	end try
	return id of t
end tell
```

- With no Ghostty window open there is no window to add a tab to, so the first
  tab opens as a new window; otherwise it is always a tab.
- `new tab` names its window (`in front window`): bare, it can fail with
  AppleScript error -1708 ("Can't continue new tab"). If the script still fails,
  orch retries once with a script that always opens a new window, and the final
  error says what failed, why, and what to check (Ghostty running, Automation
  permission). For sandboxed sessions the runner also appends the
  `sbx run --name <sandbox>` command to attach by hand.
- Ghostty runs the `command` through the user's shell, so orch shell-quotes
  the argv first.
- The title is set as a *name override*, so the program in the tab can't
  retitle it with an escape sequence.
- orch keeps the returned stable tab id.
- The new tab takes focus the same way an existing one is focused (below):
  `select tab`, `activate window`, `activate`. A tab has no `window` property,
  so the script keeps the window it added the tab to. The focus steps run in a
  `try`, so a failed switch doesn't fail the script (which would trigger the
  retry and open a second tab); the error comes back on a line after the id.

To focus a tab, orch walks `windows` → `tabs`, matching on `id` (or on `name`
when no id was recorded). Then it runs `select tab`, `activate window`, and
`activate`.

AppleScript needs to be enabled. It is by default; check that
`macos-applescript = false` isn't in your Ghostty config. macOS also asks once
to let your terminal control Ghostty (Privacy & Security → Automation).

### Ghostty on Linux and other platforms

orch runs the CLI action:

```
ghostty +new-tab --working-directory=<dir> --title=<project> -e <command…>
```

This needs a GTK build of Ghostty with D-Bus activation set up (see Ghostty's
`+new-tab --help`). The CLI has no way to select an existing tab, so focusing
is unsupported, both for an existing tab and for the new one (Ghostty
decides whether `+new-tab` brings it forward). The duplicate-tab warning still
fires, telling you to switch to the open tab yourself.

### WezTerm

- Open: `wezterm cli spawn --cwd <dir> -- <command…>`, then
  `wezterm cli set-tab-title --pane-id <id> <project>`, then
  `wezterm cli activate-pane --pane-id <id>`, because `spawn` doesn't
  reliably make the new pane active.
- Focus: `wezterm cli activate-pane --pane-id <id>`.
- Panel: `wezterm cli split-pane --right --cwd <dir> -- <command…>` splits
  `WEZTERM_PANE` (orch's pane; the TUI's, when it reported its terminal) and
  prints the new pane's id, which is then activated and focused like a tab's.
  The panel isn't titled: `set-tab-title` would rename orch's own tab.

### kitty

- Open: `kitty @ launch --type=tab --tab-title <project> --cwd <dir> <command…>`.
  `launch` switches to the new tab unless it's given `--keep-focus`, which orch
  never passes, so no extra focus step is needed.
- Focus: `kitty @ focus-window --match id:<id>`.
- Panel: `kitty @ launch --type=window --location=vsplit --next-to id:$KITTY_WINDOW_ID --title <project> --cwd <dir> <command…>`
  (`--next-to` only when the TUI reported `KITTY_WINDOW_ID`; otherwise it goes
  next to the active window). kitty honours `vsplit` only in the `splits`
  layout; in other layouts the panel is placed as that layout places any new
  window. It is focused by its window id like a tab.

This needs remote control enabled (`allow_remote_control yes`, or a
`listen_on` socket, in `kitty.conf`).

### Rex

orch drives [Rex](https://www.superlogical.com/rex/docs/what-is-rex) with its
`rex` CLI ([reference](https://www.superlogical.com/rex/docs/reference/cli)).
By default orch opens a **panel**: a new block split to the right of orch's
own block. With placement `tab` it opens a Rex *window* of the session orch
is running in instead, rather than a new app window.

- Open a panel: `rex split [-s $REX_SESSION] -b $REX_BLOCK --split right --cwd <dir> --label <project> --json -- <command…>`.
  The anchor is orch's own block: `REX_BLOCK`, or a block ID found in
  `REX_SESSION`. Without either (orch outside Rex with `terminal: rex`) `-b` is
  left out and Rex splits the focused block. The new block is labelled with
  the project name. orch keeps `block_ids[0]` from the JSON output, then runs
  `rex block focus [-s $REX_SESSION] <block-id>` so the panel takes focus even
  when orch's window isn't the one in front.
- Open a tab: `rex window new [-s $REX_SESSION] --cwd <dir> --json <project> -- <command…>`.
  The new window is labelled with the project name and becomes the session's
  active window. orch keeps the `window_id` from the JSON output, then runs
  `rex window focus [-s $REX_SESSION] <window-id>` (or the label, without an
  id) so the new window takes focus even if `window new` left another one in
  front.
- Focus: by the recorded id, `rex block focus [-s $REX_SESSION] <block-id>`
  for a panel or `rex window focus [-s $REX_SESSION] <window-id>` for a tab.
  With no id recorded, orch tries the label (the project name) as a window,
  then as a block.

`-s` takes a session target, and `REX_BLOCK` is a block ID, so orch never passes
it as one (Rex rejects it with `"block:…" is a block ID, not a session`); a
panel passes it only as the `-b` split anchor. orch passes
`-s $REX_SESSION` when that is set to a session; otherwise (including when
orch runs outside Rex with `terminal: rex`) it leaves out `-s`, and the CLI
falls back to `REX_SESSION` or, failing that, the only session. Because the CLI
reads those variables itself, a block ID in `REX_SESSION` (and `REX_BLOCK`, when
no session is passed) is stripped from the child's environment by running rex
under `env -u`; the anchor still reaches `rex split` as its `-b` argument. A
failed open reports the rex command that was run. orch runs `$REX_BIN_DIR/rex` when
`REX_BIN_DIR` is set (so the CLI matches the running server), else `rex` from
`PATH`.

No Rex configuration is needed beyond a running Rex server. Focus is limited to
the targeted session: a window or panel that was closed, moved to another
session, or (when falling back to the label) shares its label with another
makes `rex window focus` / `rex block focus` exit 3, which orch reports as
tab-not-found.

Adding another terminal means implementing `terminal.Launcher`
(`Name`/`OpenTab`/`FocusTab`) and registering it in `terminal.ForName` and
`terminal.Detect`. Its `OpenTab` should also switch to the new tab, returning
the id with an error wrapping `ErrNotFocused` when only that switch fails, and
honour `Tab.Placement` (or open a tab for `panel` and say so here).

## Code map

- `internal/terminal/terminal.go`: the `Launcher` interface, `Tab`/`TabRef`,
  `Placement` and `ParsePlacement`, the `ErrFocusUnsupported`/`ErrTabNotFound`
  sentinels, and quoting helpers.
- `internal/terminal/ghostty.go`, `others.go`, `rex.go`: the per-terminal
  launchers.
- `internal/terminal/detect.go`: `Detect`, `Settings`/`LoadSettings`, and
  `Resolve`.
- `internal/terminal/report.go`: `Reported`, `Report` (the TUI's detection and
  env allowlist), `ForReported`, `Source`, and `ResolveFrom` (the TUI → env →
  settings order and the no-terminal error).
- `internal/api/tui_clients.go`, `client_tui.go`: the `/tui-clients`
  endpoints, their lease constants, and `Client.AttachTUI`, which keeps a
  TUI registered.
- `internal/daemon/tui_registry.go`, `api_tui_clients.go`: the daemon's
  in-memory registry of attached TUIs (`Daemon.TUITerminal`) behind those
  endpoints.
- `internal/daemon/tab_terminal.go`: `Daemon.ResolveTerminal`, the `Resolve`
  of the daemon's `TabLauncher`; it writes the `terminal_resolved` audit
  lines and the snapshot's `terminal`.
- `internal/tui/backend_api_terminal.go`: the API backend reports the TUI's
  terminal while it is attached.
- `internal/terminal/tabs.go`: `TabLauncher` (the `agent.Launcher` the
  runner uses), `TabSession` (with `FocusErr` for a new tab that couldn't take
  focus), and `AlreadyOpenError`.
- `internal/runner/runner.go`: `Start` sets `agent.Spec.Title` to the project
  name. `LaunchInteractive` (the TUI commands and the concierge) calls
  `TabLauncher.Open` and passes an `*AlreadyOpenError` back up. Both write
  `tab_focus_failed` when a new tab couldn't take focus.
- `internal/tui/interactive.go`: `handleInteractiveLaunched` shows the
  duplicate-tab warning.
- `internal/tui/tab_attach.go`: enter or click on a session row calls
  `TabLauncher.Focus`.

## Manual test plan

Build with `task build`, start the daemon
(`scripts/service.sh`, or `bin/orch daemon --root … --acp-image … &`) and attach with
`bin/orch tui` in a Ghostty tab.

1. **New tab.** Select a work stream whose workspace exists and run
   `:workspace`. Expect a new Ghostty tab titled with the work stream's name,
   running bash at its wsp workspace root, selected and in front. The footer reads
   `opened workspace in a new tab → workspace-<work-stream>`.
2. **Duplicate.** Switch back to the TUI's tab and run `:workspace` again. Expect no new
   tab: Ghostty switches to the existing one, and orch's footer shows the
   `⚠ … already open — switched to it` warning.
3. **Reopen after close.** Close the workspace tab (or `exit` in it), then run
   `:workspace` again. Expect a fresh tab.
   A sandbox tab (`:session`, concierge `ix-` sandboxes) runs its command
   under a small `sh` wrapper that always exits 0, so leaving the sandbox
   shell or agent is not reported by Ghostty or the TUI as a failure. Launch
   failures (sandbox creation) happen before the tab opens and still surface
   as errors.
4. **`:session`.** Same as steps 1–3, with a claude session in the
   `session-<work-stream>` sandbox, attached with `sbx run`. In it, `/mcp`
   lists only `okta-gateway`, with `mcp-find` and `mcp-add` and no servers
   until you add one.
   Concierge `ix-` tabs additionally print, when the session ends, that the
   sandbox still exists and must be removed manually (`sbx rm <name>`), then
   wait for Enter before closing. `:session` tabs print no such notice.
5. **Host wolf.** Run `bin/orch daemon --root … --acp-image … --wolf-host` and block a
   project (`status: blocked`). Expect a tab titled with the project name
   running claude. Enter on the wolf's row in the sessions pane switches to
   that tab. Close the tab, and the row disappears within a second.
6. **Headless daemon.** Run the daemon as the brew service (or start it with
   `env -i HOME=$HOME PATH=$PATH bin/orch daemon …` so it has no terminal
   variables) and attach `bin/orch tui` from Ghostty. `orch status` shows no
   `terminal:` line yet. Run `:workspace`: the tab opens in Ghostty, and
   `orch status` shows `terminal: ghostty (source: tui)`; the audit log has
   `terminal_resolved terminal=ghostty source=tui`.
7. **Most recent TUI wins.** With the TUI from step 6 still running, attach a
   second `bin/orch tui` from WezTerm or kitty and run `:workspace` on another
   work stream there: the tab opens in that terminal. Quit the second TUI
   and run `:workspace` from the first: the tab opens in Ghostty again.
8. **No terminal.** Quit every TUI, keep the headless daemon from step 6 and
   remove the settings file. A concierge `ix-` launch (or a TUI attached from
   Terminal.app running `:workspace`) fails with
   `don't know how to open a terminal tab: no TUI is attached …` (or
   `the attached TUI runs in a terminal orch can't open tabs in …`); `orch
   status` shows `terminal: none (…)`. Add `terminal: ghostty` to
   `~/.config/workingman/settings.yaml` and retry: the tab opens in Ghostty
   with `source: settings`.

### Rex

Attach `bin/orch tui` from a terminal inside a Rex session (check
`echo $REX_BLOCK` is set). Tabs should resolve as
`terminal_resolved terminal=rex source=tui`, even when Rex was started from
Ghostty and wherever the daemon was started. (A daemon started inside Rex
also shows `terminal_env=rex` on its `daemon_start` line.)

1. **`:workspace`.** Expect a new panel to the right of the TUI's block,
   labelled with the work stream's name and focused, running bash at the
   wsp workspace root. No Ghostty tab and no new Rex window opens.
2. **Duplicate.** Focus the TUI's block again and run `:workspace` again.
   Expect no new panel: Rex focuses the existing one, and orch's footer
   shows the `⚠ … already open — switched to it` warning.
3. **`:session`.** Same as steps 1–2, with the claude session in the
   `session-<work-stream>` sandbox. Enter on its row in the sessions pane
   focuses its panel, also from another Rex window.
4. **Concierge.** Ask the concierge for a sandbox. Expect the `ix-<name>`
   terminal to open as a panel beside the TUI, not in Ghostty.
5. **Closed panel.** Close the workspace panel, then run `:workspace` again.
   Expect a fresh panel.
6. **Tab placement.** Ask the concierge for a sandbox with placement `tab`:
   expect a new window in the
   current Rex session, labelled and made active, as before panels.
