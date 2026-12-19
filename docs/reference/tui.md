# TUI reference: keys, views and gallery colours

The TUI is `orch tui`, a client of the daemon (`orch daemon`): it attaches
over the daemon's API, or reads the project files on its own when no daemon is
running (see [how-to/background-daemon.md](../how-to/background-daemon.md#attach-with-orch-tui)). Other TUI features have their own pages:

- the Inbox (`I`): [how-to/messaging.md § The TUI inbox](../how-to/messaging.md#the-tui-inbox)
- `:hide` / `:show` / `tp`: [how-to/hide-work-streams.md](../how-to/hide-work-streams.md)
- `:cleanup`: [how-to/cleanup-and-archive.md](../how-to/cleanup-and-archive.md)
- `:concierge`: [tutorials/concierge-demo.md](../tutorials/concierge-demo.md)
- `:session`, `:orch`, `:workspace` terminal tabs, and how an attached TUI
  reports its terminal so the daemon opens tabs there:
  [explanation/terminal-tabs.md](../explanation/terminal-tabs.md#which-terminal)

Every command in the `:` menu is chosen by highlighting it with `j`/`k` (or
the arrow keys) and pressing `enter`. None has a letter shortcut.

## Moving between panes: ctrl+h/ctrl+j/ctrl+k/ctrl+l

On the main screen (and in a maximized pane), Control moves focus between
panes:

| Key | Effect |
|-----|--------|
| `ctrl-j` / `ctrl-k` | next / previous pane in the center column (Work streams ↔ Tasks) |
| `ctrl-h` / `ctrl-l` | one column left / right (sessions ← center → detail) |

In the [ACP view](#acp-view-keys), `ctrl-j`/`ctrl-k` switch tabs, including
while you type a message. Terminals send these keys as plain control
characters, so no terminal configuration is needed; Ghostty and Rex pass them
through by default. If a terminal, multiplexer or shell plugin of yours binds
one of them (for example tmux with vim-tmux-navigator), unbind it there, or the
TUI never sees the key. In Rex, `rex keymap` lists what is bound.

ctrl-h is the same byte (BS) that some terminals send for Backspace. In that
case Backspace also moves one column left on the main screen, while in text
fields it still deletes. Enter (CR) and ctrl-j (LF) are different keys.

## Status panel

Under the three columns, just above the footer, a short panel shows more about
whatever is selected in the focused pane. It spans the full terminal width, so
it has room for details that don't fit in the narrow columns:

| Focused pane | The panel shows |
|--------------|-----------------|
| Sessions (agents) | project, task, status and age, sandbox, harness, model, mounts, MCP servers, dynamic MCPs |
| Work streams, project detail | status, blocked reason, branch, repos, task counts by status, running and integrating tasks, commit queue, cron schedule, age |
| Tasks | status, attempts, dependencies, failure or blocked reason, model, touches, and the first line of the summary (or of the description, before there is a summary) |

```
─ task: wire-api ──────────────────────────────────────────────────────────────
status: running │ attempts: 2 │ depends on: scaffold ✓ │ model: claude-opus-5-5
touches: api/**, web/client.go │ summary: Wired the API client.
```

The panel takes three rows: a rule naming the item, then up to two lines of
`key: value` pairs. Fields that don't apply are left out, and what doesn't fit
on the second line is cut with `…`. Because the full detail lives here, each
agent box in the sessions column shows only the agent, its project/task and
its status. The panel stays when a pane is zoomed (`z`). It is left out when
the terminal is too short (under 14 rows), and in the full-screen views (ACP
view, inbox, task and project viewers, `:` menu). Clicking on it does nothing.

## Project detail pane

The right-hand column (`tr` toggles it; hidden by default) is a dashboard for
the selected work stream: its status, branch and repos, badges (hidden,
archivable, cron, watching a PR, blocked), the parallel pipeline, then a **Git
changes** section, then the task graph. On a short pane the task graph is cut
first.

The git section summarizes the work stream's workspace (the checkout
`:workspace` opens; task worktrees under `.worktrees/` are not included). Each
repo checkout gets one line, measured against the repo's default branch
(`origin/HEAD`, else `main`/`master`):

```
Git changes
workingman  3 commits · 5 files +120 −14 · 2 uncommitted
  A internal/tui/project_git.go  +410 −0  tui: summarize git changes
  M internal/tui/tui.go  +14 −0  modified, uncommitted
hivemind  clean
```

File counts and `+`/`−` totals cover committed and uncommitted changes
together; "uncommitted" counts the paths `git status` reports. When a repo has
five or fewer changed files, each is listed with its kind (`A`dded,
`M`odified, `D`eleted, `R`enamed, `?` untracked), its line counts, and the
subject of the last commit that touched it (or "uncommitted"). The summary is
gathered in the background while the pane is visible and refreshed every 15
seconds; it shows `(loading…)` until the first result, and an error line if the
workspace doesn't exist yet or git fails. Standalone `orch tui` (no daemon)
has no git section.

## ACP view keys

The ACP view (`a` in the TUI) has two scroll modes per tab, shown at the end of
the tab's status line:

- **live** (the default): the view stays pinned to the newest output as it
  streams in.
- **inspection**: entered as soon as you scroll up off the bottom. The view
  stays on the history you're reading while new output keeps buffering below
  it, and the status line reads `inspection — press G to follow`. Scrolling
  back to the bottom with `j`/`ctrl-f`, or pressing `G`, returns to live.

| Key | Effect |
|-----|--------|
| `j` / `k` | scroll down / up one line |
| `ctrl-f` / `ctrl-b` | scroll down / up a page |
| `G` | jump to the newest output and return to live |
| `ctrl-j` / `ctrl-k` (or `l` / `h`) | next / previous tab |
| `z` | expand / collapse tool-call output |
| `x` | dismiss a dead session's tab |
| `y` | copy the selected tab's whole transcript (plain text) to the clipboard |
| `m` | toggle mouse capture (see [Selecting and copying text](#selecting-and-copying-text)) |
| `enter` (or `i`) | type a message to a conversational tab (the wolf) |
| `esc` (or `a`) | back to the main view |
| `I` | open the [inbox](../how-to/messaging.md#the-tui-inbox) (not while typing a message) |
| `q` | quit |

`j`/`k` here are scroll keys, not tab switches. Tabs move with
`ctrl-j`/`ctrl-k` (as on the main screen) or `h`/`l`. While you type a
message, letters are text, so only `ctrl-f`/`ctrl-b` scroll. Sending a message
(`enter`) or pressing `esc` stops typing and gives you `j`/`k`/`G` back; press
`enter` again to type another. Each tab keeps its own scroll position, and a
scrollback of its session's output: the most recent ~5000 lines. Older output
is dropped, with a marker saying how much.

## Tasks pane keys

The Tasks pane lists every task of the selected project, most recent first.
No task is dropped to keep the list short: when the list is longer than the
pane, it scrolls, and the visible window follows the selection so the
selected row stays on screen.

| Key | Effect |
|-----|--------|
| `j` / `k` | select the next / previous task, one row at a time |
| `ctrl-f` / `ctrl-b` | page down / up: move the selection by the table's visible rows, less two rows of overlap |
| `enter` | open the selected task in the [task viewer](#task-viewer-keys) |
| `y` | copy the selected task's file path to the clipboard |

`j`/`k` and `ctrl-f`/`ctrl-b` stop at the first and last task. Every task in
the list is reachable this way, and `enter`, `y` and the viewer's `n`/`p` work
on any of them, not only the ones that fit on screen. `ctrl-f`/`ctrl-b` page
only the Tasks pane; with another pane focused they do nothing. While the
Tasks pane has focus, the footer shows `^f/^b: page tasks`. Zoom the pane
(`z`) to see more rows at once; paging then steps by the taller table.

## Tasks pane dependency tree

Above the Tasks table, the pane draws the selected project's whole task graph
as a tree, one line per task. Tasks with no dependency among the project's
tasks are roots. That includes isolated tasks with no edges at all, which get
a line of their own. Each branch then descends through "depends on me" edges,
in the order a build would run them. Every task gets exactly one line. A task
with several dependencies is drawn under the one that comes latest in
topological order (its deepest prerequisite, ties broken by task order), so it
never sits above something it waits on. Its other dependencies are listed in a
dim `also needs: …` note instead of repeating the task under each of them. The
selected task's line is bold, and each line has the same status glyph and
colour as the task's row.

```
├── ✓ snapshot-deferred-overlap-detail
└── ✓ task-depends-on-reasons
    └── ● tui-task-graph-reasons · draws the reasons · also needs: snapshot-deferred-overlap-detail
        └── ○ tui-task-graph-docs · documents the tree · deferred: overlaps readme-rewrite (area:generated-docs)
```

A dependency cycle has no topological order. The tree breaks it by treating
the cycle's earliest task as a root, with its unmet dependencies in a
`needs: …` note, so every task is still listed once.

Dim notes after a task's name say:

- **why the edge into it exists.** This is the task's
  [`depends_on_reasons`](project-yaml.md#task-fields-shown-in-the-tui)
  entry for its parent when the planner recorded one. Otherwise it is what
  the two tasks' hints have in common (`shares area:go-deps`,
  `shares internal/tui/**`, or `shares <glob> & <glob>` for two globs that
  could match the same path). Failing both, it is `builds on`.
- **`also needs: <task>, …`**, the task's other dependencies when it has
  more than one (see above).
- **`deferred: overlaps <task> (<glob/area>)`**, on a ready task whose
  dependencies have all committed but whose hints overlap a task in flight,
  so scheduling will not start it yet. The reason in brackets is what they
  share, or `exclusive` when either task declares no hints. The TUI works
  this out from the task files. It shows only the in-flight half of the
  daemon's `live.deferred.overlap_detail` (see
  [state-snapshot.md](state-snapshot.md#projectslive-daemon-snapshots-only)),
  not tasks held back behind others admitted or deferred in the same pass.

The tree may use up to half of the pane's rows (after the border and the
table's header), so the table always keeps the other half for the task list.
When the graph does not fit, the tree scrolls with the selection: it shows a
window around the selected task's line, with `… N more above` as its first
line and `… N more` as its last when lines are cut off at that end. Moving
the selection with `j`/`k` or `ctrl-f`/`ctrl-b` therefore brings every task's
line into view. Lines are cut at the pane's width. Zoom the pane (`z`) to see
more of a large graph.

## Task viewer keys

`enter` on the Tasks pane opens the selected task's `tasks/<name>.yaml` full
screen. The formatted view (the default) shows the short fields first: name,
status, attempts, model and harness (requested → resolved), `depends_on` (each
dependency with its current status), worktree, task branch, completion time
and file path. Then come sections for the description, failure and blocked
reasons, summary, commits, created files, static MCPs, policies and
`touches`. `r` switches to the raw YAML. The title shows the task's position in the list (for example
`3/7`).

The viewer updates live: while an agent rewrites the file, the formatted view
follows the TUI's once-a-second project refresh, and the raw view re-reads the
file on each refresh. If the task leaves the project (archived, renamed or
deleted), the viewer says so; `n`/`p` move to another task.

| Key | Effect |
|-----|--------|
| `j` / `k` | scroll down / up one line |
| `ctrl-f` / `ctrl-b` | scroll down / up a page |
| `n` / `p` | next / previous task in the Tasks pane's order (the Tasks pane selection follows) |
| `r` | toggle formatted / raw YAML |
| `y` | copy the task file's raw YAML to the clipboard (on the Tasks pane itself, `y` copies the file's path) |
| `e` | open the file in `$EDITOR`, falling back to `$PAGER` and then `less`. The TUI resumes when it exits |
| `esc` / `enter` | close the viewer and return to the main screen |

`y` copies via OSC 52, like the main screen's `y` (see
[Selecting and copying text](#selecting-and-copying-text)). `$EDITOR` and
`$PAGER` may include arguments, such as `code -w`.

## Project viewer keys

`enter` on the Work streams pane opens the selected work stream's
`~/orch/<project>/project.yaml` full screen, in the same viewer as tasks with
exactly the same keys: `j`/`k`, `ctrl-f`/`ctrl-b`, `r`, `y`, `e`, and
`esc`/`enter` to close. `n`/`p` step through the work streams in the
gallery's order, moving the Work streams selection. The formatted view shows
name, status, branch, repos (and repos still to be created), task counts,
running and integrating tasks, commit queue, task limit, cron schedule, open
pull requests, flags (archiving, hidden, watching PR review), created and
updated times and the file path; then sections for the description, blocked
reason and parallelism note, and the task list. A project.yaml that doesn't
parse shows its parse error instead. Like the task viewer it follows the file
live, and says so if the work stream goes away.

## Selecting and copying text

The TUI starts in **select mode**. It does not capture the mouse, so the
terminal's own click-and-drag selection works everywhere: highlight any text
(a path on a card, a task row, a transcript line) and copy it the way your
terminal normally does (`⌘C`, `ctrl-shift-c`, or copy-on-select). Every click
action has a key equivalent, so you lose nothing without the mouse.

| Key | Effect |
|-----|--------|
| `m` | toggle **mouse mode**: clicks focus panes, select cards and task rows, and attach sessions. Press `m` again for select mode |
| `y` | copy the focused pane's selection to the clipboard: a session's tab name, a work stream's directory, a task's file path, or the detail pane's text. In the ACP view, the selected tab's transcript; in the [task viewer](#task-viewer-keys) or [project viewer](#project-viewer-keys), the file's raw YAML |

The footer shows the current mode. In mouse mode, most terminals still let you
select text by holding a modifier while dragging: Shift in most terminals
(GNOME Terminal, kitty, Alacritty, WezTerm, Windows Terminal), Option (⌥) in
iTerm2 and Terminal.app. `y` copies via the OSC 52 escape sequence, so it
works over ssh and inside tmux (with `set -g set-clipboard on`). It needs a
terminal that supports OSC 52: iTerm2 asks you to allow clipboard access, and
Terminal.app does not support it, so select with the mouse there instead.

## Gallery border colours

Each card in the TUI's work-streams gallery has a border colour, so a glance
at the pane tells you what state each project is in:

| Border | Meaning |
|--------|---------|
| **blue** | `archive: true`: cleaned up. Projects are normally archived at once, so a blue card that stays means the archive failed |
| **green** | a live `cron:` schedule: the stop condition hasn't tripped, so the project still wakes itself up |
| grey | nothing special |

A project's own border shows one of these at a time, in this order of
priority: **blue archive > green cron > grey**. Blue beats green because a
cleaned-up project is effectively finished even if a schedule is still
registered for it, so a project that is both loses its green border until it
is archived.

The **selected** card (where the cursor is) gets a second, pink border drawn
*around* its own instead of being recoloured:

```
╭────────────────────────────╮   ← pink: this is the selected card
│╭──────────────────────────╮│   ← blue/green/grey: what the project is
││ weather-tui              ││
│╰──────────────────────────╯│
╰────────────────────────────╯
```

That way the project's state colour stays readable while the cursor is on the
card, and the cursor never disappears onto a blue card. Every card reserves the
ring's two rows and columns whether or not it is selected, so moving the cursor
never reflows the gallery.

The green border follows the same stop condition the daemon unschedules on
(`cron_until` / `cron_max_runs` vs. `cron_runs`, see
[project-yaml.md § Stop conditions](project-yaml.md#stop-conditions)). It
clears itself on the gallery's next refresh once a schedule expires, with no
file edit needed.
