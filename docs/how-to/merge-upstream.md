# Merge a moved upstream base into a project

While a project works, the branch it is based on (`origin/<base>`, usually
`main`) can move on. workingman notices and, with your approval, merges it into
the project branch as an ordinary task. This page explains what happens, what
you do and how to turn it off. The agent reference is
[agents.md § 13](../reference/agents.md#13-merge-agent); the fields are in
[project-yaml.md](../reference/project-yaml.md#upstream-merge-fields).

## What happens

1. **Detection (the daemon, on the host).** A `working` project is checked every
   15 minutes. For each repo the daemon fetches origin's base branch (the repo's
   `base_branch`, else origin's default branch, else `main`) and tests whether
   its tip is already in the project branch. This moves one remote-tracking
   ref, nothing else. A failed fetch is audited (`merge_fetch_failed`) and
   retried on the next tick.
2. **The question (merge agent).** If origin moved, the daemon launches the
   merge agent, which sends you one post-office request to approve or deny the
   merge, with a summary of what landed upstream. It also tells you whenever
   the upstream change contradicts the project's goal or plan, even if you deny.
   You are asked once per origin commit, not again after you answered or after a
   daemon restart; only when origin moves to a new commit.
3. **The merge task.** On approval the agent writes one `ready` task,
   `merge-upstream-<date>`, with `fetch_base: true`. It does nothing else: no
   merge, no git.
4. **The fetch (the daemon, again).** The daemon fetches `origin/<base>` **once
   per launch of a task that carries `fetch_base`**, on the host with its own git
   credentials, **just before the task agent starts**, into the worktree the
   task is given. A retry or resumed run is another launch and fetches again.
   If the fetch fails the launch is refused and the project blocks with the
   reason (audit: `base_fetched`, `base_fetch_failed`).
5. **The merge (the task agent).** The task agent does **not** need to fetch,
   and cannot (the sandbox has no network access to the remote): `origin/<base>`
   is already current. It only performs the merge, resolves conflicts so both
   the project's work and the upstream changes are preserved, and runs the
   build and tests, fixing what the merge broke.
6. **Integration.** The task does not push. As for any task, the commit agent
   integrates its branch and any push is left to the daemon afterwards.

## What you do

Answer the merge agent's request in the TUI inbox or Slack: *approve* or
*deny*. Denying (or letting the request expire) writes no task. The question
returns only when origin's base moves again. While a merge agent session is
live, a `fetch_base` task is in flight or a planner runs, the check stands aside
(`merge_poll_skip` in the audit log).

## Ask for the same thing by hand

Any task may carry the marker; a planner or wolf can write it, or you can add
`fetch_base: true` to a task file whose work needs the latest base (a rebase
instead of a merge, say):

```yaml
name: rebase-on-main
description: |
  Rebase the project branch's work onto origin/main and run the tests.
fetch_base: true
status: ready
```

## Turn it off

Set `merge_upstream: false` in `project.yaml` for a project that must stay on
the base it started from. The poll interval is fixed.

## See also

- [Task fields in project.yaml](../reference/project-yaml.md#task-fields-shown-in-the-tui)
- [parallel-task-worktrees](../explanation/parallel-task-worktrees.md): the task worktree the fetch targets
