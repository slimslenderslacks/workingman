# Clean up and archive a finished project

A finished project is retired in one step from the TUI's `:` command menu on
the work streams pane: **`:cleanup`**. The cleanup leaves every repo clean,
committing and pushing only what needs it, and **on success the daemon
archives the project itself**. There is no separate `:archive` command.

The request and the result are recorded in `project.yaml` as two independent
boolean flags, `cleanup:` and `archive:`
([reference/project-yaml.md § Lifecycle flags](../reference/project-yaml.md#lifecycle-flags)).
Neither one is a `status:`, so a project keeps whatever status it already had.
`:cleanup` is meant for `merged` projects, where every PR has landed. When a
`merged` project is selected, the `:` menu highlights `cleanup`, but the
command is accepted in any status.

## `:cleanup`: the cleanup agent

`:cleanup` sets `cleanup: true` and returns immediately. The daemon notices
the flag before its normal status routing and launches the **cleanup agent**
(internally the "archive agent") in the project's wsp workspace. The agent
runs on its own as a one-shot ACP session in its own `<work-stream>-archive`
sandbox. There is nothing to attach to; watch it in the TUI's tab view like any
other ACP agent. In every repo of the workspace it:

1. Checks for uncommitted work (`git status --porcelain`).
2. Sorts out what's there. Anything that plainly doesn't belong in the repo
   (build artifacts, editor scratch files, local caches) is **not** committed
   and **not** deleted, and the agent never edits `.gitignore` itself. Since
   nobody is there to answer, it doesn't ask. It leaves that repo alone and
   reports the exact `.gitignore` edit it would have made as outstanding work
   for you.
3. Makes one final commit, but only if there is something to commit.
4. Pushes to the branch **actually checked out in that workspace**
   (`git rev-parse --abbrev-ref HEAD`), not a hardcoded branch name, never as
   a force-push, and only if there is something to push. It first asks whether
   an upstream exists at all (`git rev-parse --abbrev-ref
   --symbolic-full-name @{upstream}`), then counts how far ahead the branch is
   (`git rev-list --count @{upstream}..HEAD`). It pushes when that count is
   above zero, or when there really is no upstream configured. A repo already
   level with its upstream is reported as *"already clean, nothing to push"*.
   There is no no-op push, and no empty commit or force/`--set-upstream`
   workaround to make one.

There are no other pre-commit steps: no tests, no lint, no formatting, no
scratch-file cleanup. A repo that needed neither a commit nor a push counts as
a success. On success the agent sets `archive: true` in `project.yaml` and
leaves `status:` untouched. If it can't finish, it leaves `archive` unset and
says what's outstanding. Its final message is the whole report, so read the
session tab when a cleanup doesn't set the flag.

Because the agent pushes, the daemon allows its sandbox to reach `github.com`
on dispatch. sbx denies network by default, and the archive agent has no task
file to declare the rule itself. acp-wrapper also runs the same push preflight
it runs for the commit agent, so a forwarded SSH agent with no usable key
fails the launch loudly instead of failing mid-push. See `workingman-check-signing`
and [ssh-signing.md](ssh-signing.md).

The daemon clears `cleanup:` when the session ends, whether or not it
succeeded, so a cleanup is never retried behind your back. Re-run `:cleanup`
yourself. Exactly one cleanup agent runs per request, and a second `:cleanup`
while one is running does nothing. A project that is already cleaned up
(`archive: true`) is refused outright.

## Automatic archive

The project is archived only after a **successful** cleanup: the agent set
`archive: true` *and* its session ended without error. Then, with the request
flag already cleared, the daemon archives the project:

1. It removes the project's task worktrees, its `.orch` directory and its
   **wsp workspace** (`wsp rm <branch>`).
2. It moves the project directory to the sibling backup root, adding a UTC
   timestamp to its name (`~/orch/my-feature` →
   `~/orch.backup/my-feature-20261202-190330`). Archiving the same name again
   never overwrites an earlier archive.

The workspace is removed first on purpose. If `wsp rm` fails, the archive stops
with the project still in place. The daemon drops the project on its next scan,
so the move is the only cleanup needed. If the cleanup fails or is incomplete
(`archive_incomplete`), nothing is archived and the project stays where it is.

The cleanup agent's sandbox mounts a backup directory read-write, next to the
workspace and the orch directory: `<root>/<name>.backup`, which the daemon
creates at dispatch. The archive itself goes to `<root>.backup/`, so after a
successful archive the daemon removes `<root>/<name>.backup` again (audit
`archive_backup_dir_removed`). A failed archive keeps it. The daemon only
removes it while it is empty; if something was written there it is left in
place with a warning (`archive_backup_dir_kept`). At startup the daemon also
removes any empty `<root>/<name>.backup` whose project already has an archive
in `<root>.backup/`, left by archives from before this cleanup existed.

## Failure notifications

Problems are reported to you as post-office notifications in the Inbox and on
your channels. Each is sent at most once per project and reason per daemon
run:

- a cleanup agent that failed to launch (`cleanup_launch_failed`),
- one that ended incomplete (`cleanup_incomplete`),
- an archive that failed after a good cleanup (`archive_failed`; the project
  is left in place),
- a project becoming `blocked`.

To find out that a cleanup needs you, check the Inbox (or the audit log), not
the session tab.

In the TUI's work-stream gallery, a project with `archive: true` has a **blue
border** while it sits between a successful cleanup and the daemon's archive,
or if the archive failed and it was left in place. See
[reference/tui.md § Gallery border colours](../reference/tui.md#gallery-border-colours).

## Archive by hand

To archive by hand instead (say, after a failed archive):

```sh
rm ~/orch/my-feature/project.yaml
rm -rf ~/orch/my-feature/{tasks,.orch}
wsp rm feat/healthz-probe
```

The daemon's side of the contract is in
[explanation/state-machine.md § 3](../explanation/state-machine.md#3-the-cleanup--archive-side-flow-orthogonal-to-status).
