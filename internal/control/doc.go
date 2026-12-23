// Package control holds the write actions that steer a work stream through its
// files: stop/start, summon the wolf, review, cleanup, hide/show and archive
// on project.yaml, the catch-up marker beside it, the create-only new
// project and intake, and the task actions on tasks/<name>.yaml, each with
// its precondition and its user-facing refusal text.
//
// Role: shared (TUI today; the GUI API later)
//
// The daemon has no request API. A front end steers a work stream by writing
// its project.yaml, and the daemon's fsnotify handler reacts to the write.
// Each action here is one small read-modify-write of that file through
// project.UpdateIf, so the whole load–mutate–save holds the in-process write
// lock for the path (internal/pathlock). Every action except [Hide]/[Show] writes as
// project.WriterAgent, because the daemon ignores its own `updated_by: daemon`
// writes and must see the request. Hide and Show write as project.WriterDaemon
// on purpose, so a display toggle is never routed. [Archive] is not a file
// write: it tears down the work stream's worktrees and wsp workspace and moves
// its directory to the sibling <root>.backup as <name>-<YYYYMMDD-HHMMSS> (UTC).
// The archive agent's backup mount, created by the daemon at dispatch, is a
// different directory, <root>/<name>.backup ([DispatchBackupDir]); the daemon
// removes it once the archive has succeeded, and only while it is empty
// ([RemoveDispatchBackupDir], [DispatchBackupLeftovers] for older leftovers).
//
// The create-only actions add a file the daemon reacts to, as a human dropping
// it would: [NewProject] writes <root>/<name>/project.md, [QueueIntake] writes
// <project>/intake/<name>.md, and [WithdrawIntake] renames a pending request
// to <name>.withdrawn, which nothing reads. A new file is written to a temp
// name no daemon handler matches and hard-linked into place, so the daemon sees
// it once and complete and an existing name is refused, not replaced. Their
// refusals wrap [ErrInvalid], [ErrExists], [ErrNotFound], [ErrProcessed] or
// [ErrState], so a caller can pick a status.
//
// The project-file actions take [Option]s the TUI does not pass: [Check] runs
// on the file's bytes under the lock before the action reads them (the API's
// If-Match: a write that landed since the client loaded the project is
// refused, not lost), [ReportNoop] has [Cleanup], [Hide], [Show] and a
// pending [Review] kick report "already so" instead of rewriting or refusing,
// and [WolfReason] replaces [SummonReason]. [RequestCatchup] creates the
// catch-up marker `orch catchup` writes, never rewriting a pending one.
//
// The task actions (§A.4.4) are read-modify-writes of one task file through
// task.UpdateIf, which runs a check (the API's If-Match) on the file's bytes
// under its lock. [RetryTask] is the wolf's "re-run it" path (option R1): the
// task back to ready with its reasons cleared (and, on request, its attempts),
// then a project.yaml write so the daemon notices — a re-save as agent on a
// working project, or status working with blocked_reason cleared on one
// blocked by that task alone ([RetryUnblocks]); a block that covers more is
// refused for the wolf. [SaveSandbox] sets save_sandbox. [EditTask] applies a
// merge-patch of description, depends_on, touches, areas and harness, only on
// a ready, failed or blocked task, and loads the task graph with the edit in
// place (taskgraph.Load) first: an edit that would leave it unloadable, or
// give the task a hint the scheduler cannot read, is refused with [ErrGraph];
// a harness the daemon's registry does not know, with [ErrInvalid].
//
// A refused action returns an error whose text is meant for the user (the TUI
// shows it on its status line) and leaves the file untouched. The project-file
// actions' refusals wrap [ErrState]. Keeping the
// preconditions and their wording here is what lets every front end refuse the
// same actions with the same words.
//
// # Key types
//
//   - [Stop], [Start], [SummonWolf], [Review], [Cleanup], [Hide], [Show] — the
//     project-file writes behind the TUI's :stop, :start, :wolf, :review,
//     :cleanup, :hide and :show, and the API's project actions (§A.4.2);
//     [Option], [Check], [ReportNoop], [WolfReason] adjust them for the API.
//   - [RequestCatchup], [CatchupMarker] — the catch-up request behind `orch
//     catchup` and the API's catchup action.
//   - [LoadArchivable], [Archive] — the archive precondition and teardown the daemon runs after a successful cleanup.
//   - [NewProject], [QueueIntake], [WithdrawIntake] — the create-only writes
//     behind the API's POST /projects and /projects/{id}/intake (§A.4.3);
//     [ValidProjectName], [ValidIntakeName], [ProjectNameWarning],
//     [DefaultIntakeName] — their name rules.
//   - [RetryTask], [Retry], [RetryResult], [Retryable], [RetryUnblocks] —
//     task retry R1 (§A.4.4); [SaveSandbox]; [EditTask], [TaskEdit],
//     [EditableStatus] — the task edit, checked with taskgraph.Load.
//   - [WorkspaceRemover] — the part of workspace.Manager that [Archive] needs.
//   - [DisplayName], [BackupRoot], [ArchiveDest] — the names used in confirmations.
//
// # Collaborators
//
// Uses internal/project and internal/task for the files, internal/taskgraph
// to validate a task edit, internal/pathlock for the in-process write lock,
// internal/sbx for the sandbox-name budget and internal/worktree for the
// archive's task-worktree teardown. Used by internal/tui and
// internal/daemon (the API's writes). See docs/proposals/workingman-gui.md
// §A.4.1, §A.4.2, §A.4.3, §A.4.4 and §A.7.
package control
