// Package tui is the orch terminal UI: a bubbletea program that shows live
// agent sessions, the work-stream (project) gallery and its tasks, and the
// post-office inbox, and lets the user steer work streams by writing their
// project.yaml files and answer agents' requests.
//
// Role: tui
//
// [Run] is the entry point. It takes a [Backend], the one seam between the
// model and its data: the backend's feeds deliver every snapshot the panes
// render, and every write the operator makes goes back through it. cmd/orch
// passes the event backend ([NewHubBackend]) in integrated mode (`orch
// --root=...`, daemon running in the same process: fed by the daemon's
// in-process event bus, with its sessions feed, ACP sessions root and
// interactive launcher), the API backend ([NewAPIBackend]) for `orch tui
// --api <socket>` (a TUI attached to a running daemon over its API) and the
// file backend ([NewFileBackend]) in standalone mode (`orch tui`, no daemon:
// polling, no sessions feed, no ACP tabs, no interactive launcher). Run
// blocks until the user quits or ctx is cancelled.
//
// # Screens
//
// The body has three columns, each made of bordered panes that ctrl+h/ctrl+j/
// ctrl+k/ctrl+l move focus between:
//
//   - Sessions (left, toggled by "tl") — live agent sessions from the
//     daemon's feed, one compact box each: the agent, its project/task, and
//     its status and age. Enter or a click attaches: an ACP session opens its tab
//     in the ACP view, any other session focuses its terminal tab. Agents opened
//     in terminal tabs (`:session`, concierge sandboxes) are listed too, as
//     "interactive" rows marked running or exited.
//   - Work streams and Tasks (center) — the project gallery as a grid of
//     cards (border colour shows cleaned-up (archive: true), live cron, PR watch, load
//     errors; hidden streams appear only with "tp"), and the selected
//     project's tasks, most recent first. The Tasks table lists every task,
//     with no cap on its length; j/k move the selection a row, ctrl+f/ctrl+b
//     a page (the table's visible rows less two), and the window scrolls to
//     keep the selection on screen, so enter, "y" and the viewer's n/p reach
//     every task. Above the table, a tree (task_tree.go) draws every task of
//     the project: tasks with no dependency among the project's tasks,
//     isolated ones included, are roots, and each branch descends through
//     "depends on me" edges. Each task is drawn once: a task with several
//     dependencies hangs under the one latest in topological order, and a dim
//     "also needs: …" note names the others. It may use half the pane's data
//     rows, leaving the rest to the table; when it does not fit, it is
//     windowed around the selected task's line, with "… N more above" / "… N
//     more" lines marking the cut ends. After each name, dim, comes why the
//     edge into it exists — the task's recorded depends_on_reasons entry for
//     its parent, else the touches globs and areas the two share ("shares
//     area:go-deps"), else "builds on" — then the "also needs" note and, for a
//     ready task whose dependencies have committed but which overlaps a task
//     in flight, "deferred: overlaps <task> (<glob/area>)".
//   - Project detail (right, toggled by "tr", hidden by default) — a
//     dashboard of the selected project: status, badges, repos, the git
//     changes in its workspace, and the task graph. The git section
//     (project_git.go) has one line per repo checkout ("workingman  3
//     commits · 5 files +120 −14 · 2 uncommitted", or a dim "clean") against
//     the repo's default branch, and lists each file with its +/− counts and
//     last commit subject when a repo changed at most five. It is gathered
//     off the render path — a slow tick runs git for the selected project
//     while the pane is visible and caches the result per project for 15s —
//     through a [WorkspaceResolver] (the daemon's workspace resolution);
//     standalone `orch tui` has none and shows no git section.
//
// Below the columns, across the full width and above the footer, the status
// panel (status_panel.go) summarizes the focused pane's selection: the
// agent's project, task, status, sandbox, harness, model, mounts and MCPs;
// the work stream's status, blocked reason, branch, repos, task counts and
// running tasks; or the task's status, attempts, dependencies, failure or
// blocked reason, touches and summary. It is three rows (a rule naming the
// item, then up to two lines of `key: value` pairs) and is also shown in the
// zoomed layout; it is dropped when the terminal is too short to keep one
// row of work-stream cards above it, and hidden by the full-screen views.
//
// Overlays sit on top of the columns: "z" zooms the focused pane, ":" opens
// the command picker (dir, session, wolf, orch, workspace, review, cleanup, stop,
// start, hide, show), and "a"
// opens the full-window ACP tab view, one tab per live ACP session with its
// transcript (prompts, streamed text, tool calls, plans). Conversational
// sessions such as the wolf accept typed messages there.
//
// Enter on the Tasks pane opens the full-screen task viewer (task_viewer.go)
// on the selected task's tasks/<name>.yaml: a formatted view of its fields,
// or the raw YAML ("r"). It follows the file live as an agent rewrites it
// (the formatted view from the refreshed [TaskView], the raw view re-read on
// each refresh). j/k and ctrl+f/ctrl+b scroll, n/p step to the next/previous
// task, "y" copies the raw YAML (the Tasks pane's own "y" copies the path),
// "e" opens the file in $EDITOR (else $PAGER, else less) through
// tea.ExecProcess, and esc or enter close it. See docs/reference/tui.md.
//
// Enter on the Work streams pane opens the same viewer on the selected
// project's project.yaml (project_viewer.go), with the same keys: its formatted
// view (status, blocked reason, branch, repos, task counts, the task list,
// timestamps) renders from the refreshed [ProjectView], and n/p step through
// the work streams. The two are one file viewer parameterised by a fileViewer,
// so they can't drift.
//
// "I" opens the post-office inbox (inbox.go) from every mode that isn't
// typing text: the messages agents sent the operator, which can be answered
// (typed, or 1-9 for an option) or dismissed there, plus read-only rows for
// messages to other agents. A badge ("✉ 2 ?" while operator requests wait)
// leads the footer and ends the ACP header and modal hints, and a new
// operator request rings the terminal bell ($WORKINGMAN_TUI_BELL=0 turns it
// off). See docs/explanation/messaging-design.md §7; for users, docs/how-to/messaging.md.
//
// The mouse is not captured by default, so the terminal's native click-drag
// selection can highlight and copy any text. "m" toggles mouse capture (click
// to focus/select/attach), and "y" copies the focused selection — or, in the
// ACP view, the transcript — to the clipboard via OSC 52 (clipboard.go).
//
// # Files
//
//   - tui.go — the model, Update loop, key/mouse handling, layout and
//     rendering of the columns, and [Run].
//   - backend.go — the [Backend] seam: [Feeds], [ProjectActions], and the
//     [LiveState] a daemon-fed backend attaches to projects and tasks.
//   - backend_file.go — [FileBackend], the polling, file-writing backend.
//   - backend_events.go — [EventBackend] and [NewHubBackend], the backend
//     fed by a daemon's event stream.
//   - backend_api.go — [APIBackend], the backend of `orch tui --api`: the
//     event store over the API socket, writes as API calls, and the
//     launcher over the open-session/open-shell actions.
//   - remote_events.go, remote_acp.go — its read side: the resource lists
//     and the resumed SSE stream, and the ACP tabs over the session relay.
//   - events_store.go, events_wire.go — the event store: the API's
//     resources as decoded from the stream's frames, and their rendering as
//     the views.
//   - projects.go — [ProjectView] and [TaskView], [ScanProjects] and the
//     polling [WatchProjects], plus selection helpers.
//   - sessions.go — [SessionView] and sessions-pane selection.
//   - project_detail.go — the right-column dashboard.
//   - status_panel.go — the full-width status panel for the selection.
//   - command_picker.go — the ":" menu and dispatch of each command.
//   - control.go — thin wrappers over internal/control, which holds the
//     project-file writes behind :wolf, :review, :cleanup, :stop/:start,
//     :hide/:show, with their preconditions and refusal text; the file
//     backend's [ProjectActions].
//   - interactive.go — :session, :orch and :workspace through [InteractiveLauncher];
//     from the Tasks pane, :session and :workspace open the selected task's worktree.
//     Also :concierge, through [ConciergeSummoner]: it summons (or focuses) the
//     sandbox-concierge ACP tab and works from every pane.
//   - interactive_manage.go — `r` (restart) and `d` (delete, behind a y/n
//     confirm modal) on an exited interactive agent of the agents pane, through
//     [InteractiveManager].
//   - unsummon.go — `u` in the ACP tab view (then y/n) un-summons the selected
//     tab's helper agent (concierge, sleepy-head) through [AgentUnsummoner]:
//     kills it, removes its sandbox and closes the tab.
//   - tab_attach.go — attaching to non-ACP sessions through [TabFocuser].
//   - acpwatch.go — [WatchACPSessions]: discovers ACP sessions on disk,
//     dials their sockets, sends the opening prompt and streams events.
//     Replaying stream.log, it renders each recorded client prompt
//     (acpclient.ParsePromptRecord) as a user turn, marking injected ones
//     with their sender, and does not repeat its own opening prompt.
//   - acptabs.go — the ACP tab view's pure state and rendering.
//   - inbox.go — [WatchInbox], the inbox badge, view and keys.
//   - task_tree.go — the Tasks pane's dependency-graph tree, one line per
//     task, with edge reasons, "also needs" and deferred-for-overlap notes.
//   - task_viewer.go — the full-screen task.yaml viewer: formatted and raw
//     views, keys, and the $EDITOR/$PAGER/less command behind "e".
//   - lineinput.go — the single-line text field shared by the ACP message
//     line and the inbox reply line.
//   - clipboard.go — "m" mouse-capture toggle and "y" OSC 52 copy.
//   - filetime_*.go — file birth time per platform, for task ages.
//
// # Talking to the daemon
//
// The TUI holds no handle on the daemon; everything goes through the
// [Backend] Run is given. [Backend.Open] returns its [Feeds] — projects,
// sessions, ACP tab events and inbox items, any of which may be absent —
// and the backend carries the writes: [ProjectActions] for the project
// commands, Claim for inbox answers and dismissals, RemoveSession and
// SendACP for ACP tabs, and Launcher for :session and the other
// interactive commands. A write's error is shown verbatim on the status
// line (or the inbox reply line), so a backend talking to a daemon's API can
// pass on the API's refusal text and the TUI refuses with the GUI's words.
// [ProjectView.Live] and [TaskView.Live] carry the daemon's in-memory state
// (deferred, review_poll, integrating, ...) for the card, the detail pane,
// the Tasks pane rows and the task viewer; the file backend has no such
// state and leaves them nil, which renders nothing.
//
// The event backend ([EventBackend]) replaces the file backend's three
// pollers with the daemon's event stream, the frames GET /api/v1/events
// sends (internal/api Hub). Its event store keeps the API's resources from
// the frames: hello{replay:"full"} starts over and the created events that
// follow are the state, hello{replay:"delta"} keeps it, and a reset frame
// refetches it whole. Projects, tasks, the commit queue and the project's
// live block become [ProjectView]s and [TaskView]s with their Live states;
// sessions become [SessionView]s; message.created/closed/removed become
// inbox items. The store renders once a burst of frames settles, re-reading
// a project's files (for its repos, its tasks' ages and dependency reasons,
// which the API does not serve) only when a frame names that project and
// never for a live-only change. The ACP tab watcher is the file backend's,
// woken by session.started/updated/ended instead of a 500ms tick (and every
// 15s while a session is starting, to reap a stale one); it still dials
// each session's agent.sock. Writes go through internal/control and the
// post-office store as the file backend's do. The store only consumes a
// channel of frames and a refetch func, so a client of a daemon's API
// socket can feed it from SSE. In integrated mode the hub is the daemon's
// own ([NewHubBackend], over daemon.Daemon.Events, which the daemon runs
// even with --api=off), the in-process Stream resumes from the ring like an
// SSE client when it falls behind, and the sessions pane keeps the daemon's
// session feed, which also lists the :session terminal tabs the API leaves
// out. The API lists only the operator's messages, so the event-fed inbox
// has no read-only rows for messages between agents.
//
// The API backend ([APIBackend]) is the same store fed over a daemon's API
// socket (or loopback listener): [NewAPIBackend] lists the resources (GET
// /projects, each project's tasks, /sessions, /messages), which also proves
// the address answers and the token is good, then GET /events is read as
// SSE, resumed with Last-Event-ID when it drops; a reset refetches the
// lists. The sessions pane adds the daemon's interactive sessions (GET
// /interactive-sessions, re-listed every 2s, since no event announces
// them). ACP tabs attach through the session relay (GET
// /sessions/{sid}/acp) instead of agent.sock, and follow its rules: the
// TUI never sends an opening prompt, a one-shot session is only observed,
// and typing into an interactive one sends a prompt per turn. Every write
// is an API call — the project actions (If-Match "*"), message answer and
// dismiss, unsummon, interactive-session restart and delete, and :session,
// :orch and :workspace as the open-session/open-shell actions, which open
// the tab in the daemon's terminal — and a refusal is shown in the API's
// own words. What has no API equivalent (:concierge, the git section, a
// dead tab's directory) says so or is left out.
//
// The file backend ([FileBackend]), standalone `orch tui`'s, uses five
// channels:
//
//   - Project files, read. [WatchProjects] re-scans the --root directories
//     for project.yaml and tasks/*.yaml every second and sends a snapshot
//     when something changed. Files that fail to parse are shown as error
//     cards rather than dropped.
//   - Project files, written. Every command except :session, :orch and :workspace works by editing the selected project.yaml through
//     internal/project and letting the daemon's fsnotify watch react: :wolf
//     sets status blocked, :cleanup sets cleanup, :review sets review or
//     review_now, :stop/:start set status stopped and back. These are saved
//     as `agent`, because the daemon ignores its own `daemon` writes.
//     :hide/:show are saved as `daemon` on purpose, so that a display toggle
//     doesn't trigger dispatch.
//   - Sessions feed. The sessions pane reads a channel of [SessionView]
//     snapshots that cmd/orch adapts from the daemon's WatchSessions; nil in
//     standalone mode.
//   - ACP session directories and sockets. When given a sessions root
//     (default ~/.workingman/sessions), [WatchACPSessions] polls
//     <root>/<id>/session.json through internal/session and dials each
//     running session's <root>/<id>/agent.sock with internal/acpclient. The
//     TUI drives these sessions itself: it sends the opening prompt (once,
//     recorded in session.json's PromptCount, so a restarted TUI reconnects
//     and replays the transcript instead of prompting again), and it gives up
//     on hung handshakes and silent turns. Before trusting a socket it checks the
//     sandbox still exists (internal/sbx), and it removes the directories of
//     dead sessions.
//   - The post-office store (default ~/.workingman/post-office). [WatchInbox]
//     polls its inbox/, deliveries/ and outbox/ every second through
//     internal/postoffice, and an answer or dismissal is a Store.Claim that
//     post-office then delivers and finalises. No daemon is involved, so the
//     inbox works in standalone mode too.
//
// # Key types
//
//   - [Run] — starts the program over a [Backend] and a [TabFocuser].
//   - [Backend], [Feeds], [ProjectActions] — the data-source seam: the feeds
//     the panes render and the writes they make. Its ACP feed carries this
//     package's tab events, so backends live in this package.
//   - [APIBackend] / [NewAPIBackend] — the API backend, over an api.Client.
//   - [FileBackend] / [NewFileBackend] — the file backend: the roots, the
//     sessions feed, the ACP sessions root, the post-office store root and an
//     [InteractiveLauncher].
//   - [ProjectView] — read-only snapshot of one project.yaml and its tasks;
//     what the gallery, Tasks pane and detail pane render. Built by
//     [ScanProjects] for the file backend.
//   - [LiveState] — one piece of the daemon's live state of a project or
//     task (the Live* constants name them), for a daemon-fed backend.
//   - [TaskView] — one task's snapshot; [TaskView.Recency] is the Tasks pane's
//     sort key.
//   - [SessionView] — one live agent session, adapted from the daemon's
//     SessionInfo by cmd/orch so this package doesn't import internal/daemon.
//   - [InteractiveLauncher] — interface for :session, :orch and :workspace; implemented in
//     cmd/orch over the daemon's OpenInteractiveSession/OpenTaskSession/OpenOrchDirTab/
//     OpenWorkspaceDirTab/OpenTaskWorktreeDirTab.
//   - [WorkspaceResolver] — optional interface on the InteractiveLauncher
//     mapping a project to its workspace directory for the detail pane's git
//     summary; implemented in cmd/orch over the daemon's WorkspaceDir.
//   - [InteractiveManager] — interface for restarting and deleting an exited
//     interactive agent; implemented in cmd/orch over the daemon's
//     RestartInteractiveSession/DeleteInteractiveSession.
//   - [AgentUnsummoner] — interface for un-summoning a helper agent from its
//     ACP tab; implemented in cmd/orch over the daemon's UnsummonAgent.
//   - [TabFocuser] — interface to focus a session's terminal tab; implemented
//     by terminal.TabLauncher, shared with the daemon by cmd/orch.
//   - [InboxStore] and [InboxItem] — the store interface the inbox reads and
//     claims through (a *postoffice.Store; faked in tests), and one open
//     message as shown.
//   - [ScanProjects], [WatchProjects], [WatchACPSessions], [WatchInbox] — the
//     data sources behind the panes.
//
// # Collaborators
//
// Uses internal/project and internal/task to read work-stream files and
// internal/control to write them, internal/policy for task policy rules, internal/session,
// internal/acpclient and internal/sbx for ACP sessions, internal/postoffice
// for the inbox, internal/terminal
// for tab focus. Used only by
// cmd/orch. See docs/explanation/terminal-tabs.md and docs/reference/state-snapshot.md;
// docs/research/tui-survey.md is the original design survey and is now partly out of
// date.
package tui
