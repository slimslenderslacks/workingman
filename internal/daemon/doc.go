// Package daemon is the orch control loop: it watches the orch roots, drives
// each project and task through its state machine, and launches the agent
// sessions that do the work.
//
// Role: daemon
//
// A [Daemon] watches every root recursively with fsnotify and reacts to four
// kinds of file: project.yaml (route on the project's status), project.md (a
// seed for a new project), intake/*.md (a request for the planner) and
// tasks/*.yaml (audit only). Task lifecycle is driven off session-end
// callbacks rather than task-file events, so an agent that writes
// status:success and exits at once cannot race the session tracker. Events
// run on their own goroutines, chained per directory so one project's events
// stay in order while unrelated projects proceed in parallel.
//
// The transitions themselves are documented in docs/explanation/state-machine.md and the
// agent kinds (project, planning, task, commit, wolf, archive, review,
// workingman, sleepy-head, step-up) in docs/reference/agents.md; this comment is a map of
// where each lives.
//
// Each project's session slots are keyed by its project.yaml path: the bare
// path for its project and review agents, "<path>#task:<name>" for each task
// agent, "#commit" for its one commit agent, and "#planning", "#wolf" and
// "#archive" for the others. The workingman and Step-Up agents, which
// belong to no project, have fixed keys. A project runs up to max_parallel_tasks tasks at
// once (one by default), and integrates them one at a time through its
// commit queue (docs/explanation/parallel-task-worktrees.md). The daemon writes project.yaml and task files
// itself (status transitions) and ignores the fsnotify events its own writes
// cause. It also polls each project.yaml, since fsnotify can lose its events
// (on macOS, for good, once the file is replaced by a rename at the wrong
// moment).
//
// Run as a launchd service (`brew services start workingman`, which runs
// workingman-service) the daemon lives in the background; with --require-ac
// it gates itself on AC power. See docs/how-to/run-as-service.md.
//
// Without [WithRunner] the daemon only observes: it audit-logs what it would
// dispatch but launches nothing.
//
// # Files
//
//   - daemon.go: [Daemon], [New], the [Option]s, [Daemon.Run], the per-directory
//     event chains and the session tracker that runs each session's end
//     callback.
//   - watcher.go: recursive watch setup, routing by file name, and the
//     startup scan that re-evaluates every project.yaml already on disk.
//   - project_watch.go: what the daemon knows of each project.yaml's
//     versions, the poll that delivers the events fsnotify loses (or reads
//     around one stuck in its chain), and updateProject, the daemon's
//     read-modify-write that neither overwrites nor hides an agent's write it
//     has not read yet.
//   - dispatch.go: handleProject and dispatchProject, the per-status router
//     (unpopulated → project agent, ready → planning, working → a scheduling
//     pass, cleanup → archive), plus the planning, project and task agents,
//     their circuit breakers and backoff, and cron registration.
//   - schedule.go: the scheduling pass. It starts the commit queue's head,
//     then fills the free task slots within the project's limit, the global
//     cap ([WithMaxParallelTasks]) and the tasks' independence hints. Also
//     the slot keys and the global task tokens.
//   - dispatch_lifecycle.go: what happens when a session ends. Task results
//     lead to the commit queue, retry or block; commit results lead to the
//     next pass or project completion. Also the commit agent, the idle and
//     blocked transitions, the wolf agent and the archive (cleanup) agent, plus
//     the archive of the project once that cleanup succeeds.
//   - publish.go: publishAhead, the daemon's one rule for publishing a
//     project branch, shared by the review loop, push tasks and the archive:
//     per repo, hostgit.CheckAhead against the pinned URL, then push what is
//     ahead (or missing on the remote) through pushProjectBranch and skip
//     what is in sync. A remote behind or diverged from the local branch is
//     refused with a precise reason (the archive's lenient rule skips behind
//     and pushes diverged instead). A dirty shared checkout is audit-warned
//     (publish_dirty) and pushed anyway; every repo's state is audit-logged
//     (publish_check).
//   - push.go: pushProjectBranch, which fast-forwards the project branch at
//     each repo's pinned URL through internal/hostgit and verifies it, and
//     push tasks (source.kind pr-push), now manual/legacy since nothing
//     writes them: the daemon runs one itself at the commit queue's head,
//     with no agent or sandbox, through publishAhead, and commits the task
//     or blocks it and the project with the reason or git's output.
//   - archive_push.go: publishArchive, the daemon's push after a cleanup that
//     ended `cleaned: true`: every repo whose branch is ahead of, diverged
//     from or missing on its remote goes through pushProjectBranch, and only
//     once all succeed is `archive: true` written. A project that watches no
//     PR is published only here.
//   - cron_missed.go: sleep-aware cron. Persists when each schedule last
//     fired ([WithCronState]), counts ticks lost to daemon downtime or host
//     sleep into one [MissedSchedule] per project, and never fires them itself.
//   - sleepy_head.go: when schedules were missed, opens the interactive
//     sleepy-head agent (an ACP session in its own sandbox) once at startup to
//     report them; `orch catchup` drops a
//     marker that [RequestCatchup] writes and the daemon turns into exactly one
//     cron firing per approved project.
//   - power_gate.go: with `--require-ac`, pauses dispatch while on battery
//     (running sessions are left alone) and records cron firings as missed.
//   - intake.go: intake/*.md requests, which get a planner onto new work
//     whatever the project is doing.
//   - repo_sync.go: before each planning run, clones repos added since the
//     last plan into the existing workspace and summarises what changed for
//     the planning prompt.
//   - review.go: the PR-resolution loop. A finished project that has a PR
//     becomes idle and watched; an adaptive #review poll compares PR
//     fingerprints and runs the review agent on change, with fix-cycle and
//     crash limits; merged PRs move the project to merged. Its invariant: a
//     watched project's review agent never runs with committed-but-
//     unpublished work. dispatchReviewAgent, the one choke point for every
//     launch, takes the commit reservation as #publish and publishThenReview
//     publishes (publishAhead) first; a refused or rejected push blocks the
//     project instead of launching, and what was published is kept for the
//     snapshot's review_poll.last_publish.
//   - merge.go: the upstream-merge check. A #merge-poll (every 15m) of a
//     working project fetches each repo's origin base branch on the host
//     (worktree.FetchBase) and, when the project branch does not contain its
//     tip, launches the merge agent in its own #merge slot (which never makes
//     the project busy) with the repos and commits that moved. Deduped per
//     origin commit in project.yaml's merge_asked, so the operator is not
//     re-asked after answering or a restart; skipped while a merge agent runs
//     or a merge task (fetch_base) is ready, running or at success. A project
//     opts out with merge_upstream: false. Its session end re-dispatches the
//     project so the merge task the agent wrote is scheduled.
//   - review_gateway.go: the daemon's own github-only MCP gateway
//     ([WithReviewGateway]) for the PR fingerprint check, an
//     mcpgateway.DaemonGateway: minted at Run (a stale one a crashed run
//     recorded is deleted first), retried with backoff on failure, deleted at
//     shutdown.
//   - review_mcp.go: the PR fingerprint probe — github MCP pull_request_read
//     calls on one lazily opened mcpgateway.DaemonSession over that gateway,
//     recreated with backoff when lost and closed at shutdown before the
//     gateway.
//     The daemon needs no gh CLI or local GitHub auth. The lifecycle, the
//     fingerprint signals, the agent-recorded fallback, the poll backoff and
//     the review_gateway_* / review_mcp_* / review_fingerprint_error audit
//     events are documented in docs/explanation/mcp-gateway.md.
//   - stop.go: status:stopped kills every session of the project and drops
//     its schedules.
//   - reaper.go: the stranded-session reaper, which closes sessions whose
//     agent finished or went idle but whose acp-wrapper never exited. A
//     stalled session (stall.go) is idle on purpose and is left alone.
//   - priming.go, stall.go: the primer, which attaches with acpchat and sends
//     a session's opening prompt, then disconnects at the end of that turn.
//     When the turn ends in an auth/API error (classifyTurnError: 401/token
//     expired, "Authentication required", 5xx/overloaded, rate limit) the
//     primer instead holds the session open, stalled, for a grace period
//     ([WithStallGrace], default 2h) so a resume turn can be sent to it, and
//     releases it when a later turn ends normally, the grace expires or the
//     daemon stops (session_stalled, session_unstalled,
//     session_stall_expired). [Daemon.SessionStalled] answers "is it
//     stalled?"; the snapshot shows stalled, stalled_reason and stalled_at.
//   - session_prompt.go: session prompt delivery
//     (docs/explanation/session-prompts.md). Every open post-office request
//     addressed to session:<session-id> is re-checked against
//     postoffice.MaySendSessionPrompt ([WithSessionPromptSenders]) and sent
//     into that session's agent.sock as a new session/prompt turn, adopting
//     the existing ACP session, with sender attribution in its _meta so
//     stream.log shows it. Only live sessions get one; a prompt for a
//     session that is mid-turn (or not yet primed) is queued FIFO per session
//     and sent when it is next idle, and one for an unknown or ended session
//     is rejected. The outcome (delivered, or rejected with a reason) is
//     claimed on the message; session_prompt_queued, session_prompt_injected,
//     session_prompt_rejected, session_prompt_dropped and
//     session_prompt_turn_error are audited, never with the body.
//   - reconcile.go: at startup, adopts ACP sessions left on disk by a
//     previous orch process so they are not dispatched twice.
//   - tui_registry.go, api_tui_clients.go: the TUIs attached over the API
//     that reported their terminal (POST /tui-clients, the api.TUIClients
//     the daemon's source implements): an in-memory registry of leases
//     renewed by heartbeat, pruned when they expire (tui_expired), with
//     [Daemon.TUITerminal] returning the most recently attached live one.
//   - tab_terminal.go: [Daemon.ResolveTerminal], the Resolve of cmd/orch's
//     terminal.TabLauncher, so every daemon tab (the wolf, :session/:orch/
//     :workspace, concierge `ix-` sandboxes) resolves its terminal here:
//     the attached TUI's ([Daemon.TUITerminal]), else the daemon's own
//     environment, else `terminal:` in settings.yaml
//     (terminal.ResolveFrom). Each resolution is audited
//     (terminal_resolved with terminal and source, or
//     terminal_resolve_failed) and kept as the snapshot's terminal
//     ([TerminalSnapshot]).
//   - interactive.go: [Daemon.OpenInteractiveSession],
//     [Daemon.OpenTaskSession], [Daemon.OpenOrchDirTab],
//     [Daemon.OpenWorkspaceDirTab] and [Daemon.OpenTaskWorktreeDirTab], which
//     back the open-session/open-shell API actions (the TUI's :session, :orch
//     and :workspace).
//   - problem_notify.go: [WithProblemSink] and notifyProblem, the once-per-
//     reason post-office notifications for failed cleanups and archives,
//     blocked projects and other daemon errors.
//   - archive_worktrees.go: the archive agent's pre-launch worktree cleanup
//     and its list of unintegrated task work.
//   - archive_backup.go: removal of the dispatch backup dir
//     (<root>/<name>.backup) the archive agent's mount needed: after a
//     successful archive, and at startup for leftovers whose project already
//     has an archive in <root>.backup/. Only empty dirs go; one with contents
//     is kept with a warning and an archive_backup_dir_kept audit event.
//   - workingman_agent.go: supervises the always-on workingman agent
//     ([WithWorkingmanAgent]), restarting it with backoff (superviseAgent,
//     shared with the Step-Up agent).
//   - step_up.go: the always-on Step-Up agent ([WithStepUpAgent]): its plan
//     (post-office as its only, static MCP server; no orch roots), its
//     supervision, and the driver that prompts it whenever the post-office
//     store holds work for it.
//   - github_issue.go: the always-on GitHub-issue agent
//     ([WithGithubIssueAgent]): supervised like the workingman agent, mounting
//     only its scratch dir and the first orch root, and prompted by the daemon
//     every interval to turn new issues in the tracked repos into projects.
//   - step_up_exec.go, step_up_rules.go: the Step-Up executor, which applies
//     the agent's change requests (requests/<op-id>.yaml) as `sbx policy`
//     commands after checking each against the limits of
//     docs/explanation/messaging-design.md §8.4 (target derived from the agent's
//     post-office request, operator approval with the exact CHANGE line,
//     resource validation, rate limits, kill switch), persists them to the
//     task's policies:, and writes results/, audit.jsonl and an operator
//     notification.
//   - channels_notify.go: wolf start and end messages on the `wolf` channel
//     topic ([WithChannels]), with message IDs recorded so replies can find
//     the wolf again.
//     Every wolf creation path (daemon-driven block, TUI/GUI summon, re-summon
//     with no live wolf) funnels through launchWolfAgent and is announced; a
//     reused live wolf is not a new wolf and stays silent, as does a daemon
//     with no channels. The per-work-stream rate limit only suppresses
//     relaunches while the previous wolf's block is unresolved.
//   - inbox_notify.go: with channels enabled, a watcher on the post-office
//     inbox ([postoffice.Store.Watch]) that sends one concise notice (kind,
//     sender, subject, truncated body) on the `post-office` topic for each
//     message arriving after startup, exactly once however Watch coalesces.
//     Operator-addressed mail is left to the post-office Dispatcher. Failures
//     are audit-logged (channel_send_error) and never block the daemon; with
//     no channels it is a silent no-op.
//   - router_support.go: the read-only views the inbound-message router
//     needs: [Daemon.WolfSessions], [Daemon.StatusSummary].
//   - sessions.go: [Daemon.ListSessions], the live sessions behind the API's
//     session resources.
//   - interactive_tracking.go: the persisted record of sandboxed agents opened
//     in terminal tabs (`:session`, concierge `ix-` sandboxes), running or
//     exited by their tab; the snapshot and GET /interactive-sessions report
//     them.
//   - interactive_manage.go: [Daemon.RestartInteractiveSession] (a new tab on
//     the exited agent's existing sandbox) and [Daemon.DeleteInteractiveSession]
//     (`sbx rm` it and drop the record), behind the TUI's `r`/`d` and the
//     restart/delete endpoints under /interactive-sessions/{name}.
//   - unsummon.go: [Daemon.UnsummonAgent] kills a summoned helper agent
//     (concierge, sleepy-head): closes its ACP session, `sbx rm`s its sandbox
//     and clears its session and harness records, behind the ACP tab view's
//     `u` and POST /agents/{kind}/unsummon.
//   - snapshot.go, snapshot_live.go, snapshot_text.go: the runtime-state
//     snapshot. snapshot.go has the JSON model, the project/task collector
//     and the offline builder; snapshot_live.go publishes it to --state-file;
//     snapshot_text.go renders it and reads it back. See
//     docs/reference/state-snapshot.md.
//   - api.go: the optional read-only HTTP API ([WithAPI]). Run starts the
//     internal/api listener after the startup scan and shutdown closes it; a
//     bind failure is logged as api_listen_error and the daemon runs on. The
//     API's reads come from the snapshot builder.
//   - api_projects.go, api_sessions.go, api_audit.go: the API's resources
//     (docs/proposals/workingman-gui.md §A.1): projects, tasks, the task
//     graph, intake and PRs; sessions with their sandbox and gateway,
//     transcripts, prompt files, sandboxes and the daemon-owned agents; the
//     audit ring by seq and the operator's post-office messages. Each is the
//     snapshot model plus the file fields the snapshot leaves out, read
//     through api_files.go's caches (keyed on mtime and size), and the
//     sandboxes come from a cached `sbx ls` (sbx.ListCache).
//   - api_relay.go: the session relay's daemon side (§A.5.2): api.Relays
//     over the tracked ACP sessions. It resolves a session to its record,
//     reads its stream.log (redacted like the transcript) and joins it with
//     acpchat, adopting the ACP session and never creating one or sending
//     the opening prompt. Browsers may prompt persistent kinds other than
//     Step-Up only.
//   - api_tasks.go: the API's task writes (§A.4.4) and host tabs
//     (§A.4.6). Retry (option R1: the task back to ready, then a
//     project.yaml nudge, or an unblock when the project's blocked_reason
//     names that task alone), save-sandbox and the task edit go through
//     internal/control with If-Match checked on the task file under its
//     lock; open-session and open-shell call the Open* functions behind the
//     TUI's :session, :orch and :workspace.
//   - api_events.go: the event stream's publisher (§A.3.2). It hooks
//     markSnapshotDirty (and a 2 s tick), rebuilds the resource model,
//     diffs it per resource against the previous pass and publishes
//     project.*, task.*, queue.updated, session.*, intake.*, pr.updated and
//     message.* events, plus one audit event per new audit line, on the
//     internal/api Hub. State always comes from the diff, so writes made
//     outside the daemon produce events too. A message that leaves the
//     inbox (post-office finalised it) is a message.removed. The publisher
//     runs only with the API ([WithAPI]); [Daemon.Events] is its hub.
//
// # Key types
//
//   - [Daemon] — the control loop. Built by [New] from the roots, an audit
//     logger and [Option]s, then run with [Daemon.Run]. cmd/orch owns the
//     only instance.
//   - [Option] — functional options for [New]: [WithRunner], [WithScheduler],
//     [WithNotifier], [WithChannels], [WithStateFile], [WithRuntimeInfo],
//     [WithWorkingmanAgent], [WithStepUpAgent], [WithSessionIdleTimeout],
//     [WithReviewGateway], [WithStallGrace], [WithSessionPromptSenders],
//     [WithAPI].
//   - [ReviewGatewayConfig] — the codemode root and record
//     directory ([ReviewGatewayStateDir]) for the daemon's github-only
//     gateway, given to [WithReviewGateway].
//   - [ChannelSender] — interface for sending to a channel topic;
//     *channels.Registry implements it. Given to [WithChannels].
//   - [SessionInfo] — one live session, as [Daemon.ListSessions] reports it
//     and the API's session resources are built from.
//   - [WolfSession], [WorkingmanAgentSession], [SleepyHeadSession] — live
//     sessions the router can
//     attach to; cmd/orch adapts them to router.Session.
//     [StepUpAgentSession] is the Step-Up agent's, which only the daemon's
//     own driver attaches to.
//   - [StallInfo] — why and since when a session is stalled, from
//     [Daemon.SessionStalled].
//   - [PrimeConversation], [SessionPromptConversation] — what the primer and
//     session prompt delivery need of an attached session;
//     *acpchat.Conversation implements both, tests substitute fakes.
//   - [Snapshot] — the JSON state document ([ProjectSnapshot],
//     [SessionSnapshot], [AuditEvent], ...) behind --state-file and
//     `orch status`. Built live by [Daemon.Snapshot], from disk alone by
//     [BuildOfflineSnapshot], and read back by [ReadSnapshot].
//     [TerminalSnapshot] is its last tab-terminal resolution.
//   - [TUIUnregisterResult] — the DELETE /tui-clients/{id} body.
//
// # Collaborators
//
// Imported only by cmd/orch, which builds the Daemon, runs it (`orch
// daemon`, always on its own: no TUI runs in its process), adapts it to
// router.Source for internal/router, and reads snapshots for `orch status`
// (and, in a test, by internal/tui's end-to-end smoke test, which attaches
// to a real daemon over its API).
// This package does not import internal/tui, even in tests: the TUI and the
// GUI are clients of the daemon's API (internal/api), and that is the only
// place they meet.
//
// It builds on [github.com/slimslenderslacks/work/internal/runner] to launch
// sessions and [github.com/slimslenderslacks/work/internal/agent] for agent
// kinds. It reads and writes project and task files through
// [github.com/slimslenderslacks/work/internal/project] and
// [github.com/slimslenderslacks/work/internal/task], and orders tasks with
// [github.com/slimslenderslacks/work/internal/taskgraph]. Cron and review
// polls go through [github.com/slimslenderslacks/work/internal/scheduler],
// on-disk ACP session records through
// [github.com/slimslenderslacks/work/internal/session], and workspaces
// through [github.com/slimslenderslacks/work/internal/workspace]. It also
// uses internal/audit (event log), internal/notify and internal/channelapi
// (wolf alerts and the conversations they start; the channels themselves
// come from cmd/orch), internal/policy (sandbox rules), internal/sbx (sandbox
// liveness), internal/gitsign (git identity and signing key),
// internal/hostgit (hardened host git, pushes), internal/terminal (host
// tabs and their terminal's resolution), and internal/postoffice and internal/acpchat (the Step-Up driver
// reads the message store and prompts the agent's session; session prompt
// delivery reads session: requests, claims their outcome and prompts the
// target session).
package daemon
