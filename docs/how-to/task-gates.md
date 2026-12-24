# Add a task gate

A **task gate** is an agent that reviews a task's work after the task agent
reports `success` and before the task joins the commit queue. A security
review, a test-coverage check or a docs check are typical gates. A gate only
reads: it reports `pass`, `fail` or `block`, and the daemon acts on that. A
`fail` sends the task back to its task agent for another attempt, with the
gate's findings in the prompt.

A gate is a **declared agent kind**: a kind file in the agents dir, plus a
prompt template in a prompt dir. A project turns it on by listing it under
`pipeline.task_gates` in its `project.yaml`. Neither step needs a rebuild of
`orch`.

This page shows how to write the kind file, the prompt and the result file,
how to enable the gate for a project, and how to debug one. How gates fit
into the task lifecycle is in
[state-machine.md § task gates](../explanation/state-machine.md#task-gates-success--queued-or-back-to-ready).
The design is
[agent-extensibility K.2](../proposals/agent-extensibility.md#k2-step-two-declared-kinds)
and [M.3](../proposals/agent-extensibility.md#m3-the-task-gate-in-detail).

## Before you start

- **Gates need ACP mode** (`--acp-image` or `--acp-kit`). The `task-gate`
  shape runs only as an ACP session in its own sandbox. Without ACP the
  launch fails (`the <kind> agent needs an ACP launcher`). The daemon retries
  it once and then blocks the project.
- **You need a prompt dir.** A declared kind has no embedded default
  template, so its template must be in one of the daemon's prompt dirs
  (`~/.config/workingman/prompts` by default). See
  [custom-prompts.md § where override directories live](custom-prompts.md#where-override-directories-live).

## 1. Write the kind file

Kind files live in the **agents dir**, one `<name>.yaml` per kind:

1. `orch daemon --agents-dir <dir>`, if given.
2. Otherwise `~/.config/workingman/agents`
   (`$XDG_CONFIG_HOME/workingman/agents` when `XDG_CONFIG_HOME` is set), when
   that directory exists at startup.

If the dir does not exist, no kinds are declared. `orch daemon` refuses to
start if the agents dir overlaps a `--root`: control dirs are mounted into
sandboxes, and an agent that could write a kind file could declare kinds.

```yaml
# ~/.config/workingman/agents/security-review.yaml
name: security-review
shape: task-gate
description: Review the task's diff for secrets, injection and unsafe deps.
prompt: security-review       # renders security-review.tmpl
harness: claude-acp-scanners  # optional; must be in the harness registry
timeout: 15m                  # optional
mcp:                          # optional
  servers: [post-office]
extra:                        # optional, free-form; the template reads .Extra
  severity_threshold: medium
```

| Field | Meaning |
|---|---|
| `name:` | Required. The kind's name, in kebab-case, up to 40 characters. This is the name `pipeline.task_gates` lists. It also names the sandbox (`<stream>-<task>-<name>`), the session and the post-office identity. It may not be a built-in kind's name (`task`, `commit`, `wolf`, ...), or one of `unknown`, `operator`, `interactive` and `daemon`. It may not be `commit`, `wolf`, `review`, `archive` or `project` (the built-ins' sandbox suffixes), and it may not end in `-commit`. |
| `shape:` | Required. `task-gate`. (`project-hook` is reserved for later and fails validation for now.) |
| `description:` | One line, for humans. |
| `prompt:` | Required. The template name, without `.tmpl`, looked up in the prompt dirs like any other template. It must be kebab-case. |
| `harness:` | Optional. A name in the harness registry (`orch harness ls`). It is used only when neither the task nor the project names a harness: a gate runs in the same harness as the task it reviews, so it sees the same tool chain. |
| `workdir:` | Optional. `task-worktree` is the only value the `task-gate` shape allows, and it is the default. |
| `timeout:` | Optional. A Go duration (`15m`, `1h`). The longest one run of the gate may take. A gate still running at the timeout is closed and counts as a `fail`, unless it has already written its result. With no timeout, the reaper's idle timeout still applies. |
| `mcp.servers:` | Optional. The catalog servers on the gate's MCP gateway. The default is `[post-office]`. These are the only servers the gate gets: the daemon's `--mcp-gateway-servers` default set is not added. `github` is refused. |
| `mcp.dynamic:` | Must be `false` (the default) for a gate. A dynamic gateway could add a server with a `github.com` route in the middle of a session. |
| `extra:` | Optional. Any YAML map. The template reads it as `.Extra.<key>`. |

A gate's shape fixes the rest, and a file cannot change it:

- The task's worktree, its repos' git dirs and the staged module cache are
  mounted **read-only** (sbx `:ro`). The gate cannot commit to the task
  branch, amend it or leave files in the worktree.
- The project's orch dir (the directory holding `project.yaml`) is mounted
  writable, so the gate can write its result file there.
- The sandbox has no network policy of its own, so it has no route to
  `github.com`.
- The session is not persistent and has no signing keys.

Keys that would ask for more than that are refused by name, with a reason:
`persistent`, `interactive`, `session`, `sandbox`, `mounts`, `observe`,
`snapshot`, `audit`, `sessions`, `roots`, `backup_root`, `step_up_dir`,
`concierge_dir`, `access`, `writable`, `routes` and `network`. Any other
unknown key is an error too.

## 2. Write the prompt template

Put `<prompt>.tmpl` in a prompt dir, for example
`~/.config/workingman/prompts/security-review.tmpl`. The daemon renders it
into `.orch/instructions.md` in the task worktree, and the gate's session
starts with the same opening turn as every other agent ("Read
.orch/instructions.md and .orch/context.yaml, then follow the
instructions.").

The template sees the same `prompts.Data` as a task agent's, plus two
fields of its own:

| Field | What it holds |
|---|---|
| `.GateResultPath` | The file the gate must write its result to: `<orch dir>/gates/<task>/<kind>.yaml`. **The template must reference it.** A template that cannot reach it fails the contract check, and the kind is unusable. |
| `.Extra` | The kind file's `extra:` map. A key that the template reads but the file does not set fails the render (`missingkey=error`). |
| `.TaskName`, `.TaskPath`, `.ProjectName`, `.ProjectPath`, `.TasksDir`, `.Branch` | The task being reviewed and its project. |
| `.TaskWorktree`, `.TaskBranch`, `.TaskBase` | The task's worktree root (one git worktree per repo), its branch `wm/<branch>/<task>`, and the commit each repo's branch started from (`.Repo`, `.Hash`). This is what to diff against. |
| `.Workspace` | The gate's working dir: the task worktree, or the shared workspace for a legacy task without one. |
| `.Attempt`, `.Touches`, `.Areas` | The task's attempt count and its parallelism hints. |

`.TaskWorktree` is empty for a legacy task that runs in the shared workspace.
The template is checked against that case too, so guard what reads it with
`{{if .TaskWorktree}}`. The full field list is in
[prompt-data.md](../reference/prompt-data.md). Partials and `{{define}}`
blocks from the prompt dirs are available, as in any other template.

```
{{/* ~/.config/workingman/prompts/security-review.tmpl */}}
You are the `security-review` task gate of the work stream {{.ProjectName}}.
The task agent for `{{.TaskName}}` ({{.TaskPath}}) has reported success. Before
its work is integrated, review it for committed secrets, injection and unsafe
new dependencies. Report findings at severity {{.Extra.severity_threshold}} or
above.
{{if .TaskWorktree}}
The task's work is in {{.TaskWorktree}}, one git worktree per repo, on branch
`{{.TaskBranch}}`. Review what the branch adds to the commit each repo started from:
{{range .TaskBase}}
    git -C {{$.TaskWorktree}}/{{.Repo}} diff {{.Hash}}..HEAD
{{- end}}
{{else}}
The task's changes are in {{.Workspace}}, on branch `{{.Branch}}`.
{{end}}
These files are read-only. Do not try to fix anything: say what must change,
and the task agent will make the change on its next attempt.

When you are done, write your verdict to {{.GateResultPath}} as YAML:

    result: pass        # pass, fail or block
    summary: one line   # required for fail and block
    findings: |
      file:line and what to change, one finding per paragraph.

Use `fail` for problems the task agent can fix, and `block` only when a
human must decide. Do not edit the task file or project.yaml: the daemon
records your result.
```

The `prompt:` version that a gate ran with is recorded on its `gates:` entry
and in the `gate_dispatch` audit event, like every launch's
([custom-prompts.md § versioning and audit](custom-prompts.md#versioning-and-audit)).

## 3. The result file

The gate writes one YAML file at `.GateResultPath`:

```yaml
result: fail
summary: logs the Authorization header at info level
findings: |
  gateway/api/handler.go:42 logs r.Header["Authorization"].
  Redact it or drop the field.
```

| Field | Meaning |
|---|---|
| `result:` | Required. `pass`, `fail` or `block` (case does not matter). Anything else, or a file that does not parse, counts as a `fail` ("unreadable result file"). |
| `summary:` | One line. Only the first line is kept. When it is empty the daemon records "no summary given". It goes into the task's `failure_reason` (`gate <kind> failed: <summary>`), the wolf's prompt, the TUI and the snapshot. |
| `findings:` | The full report. The daemon keeps the last 16 KiB on the task file and marks a cut with `…[truncated]`. The task agent's next attempt is told the findings verbatim. |

The daemon removes any old result file before it launches the gate, so a
previous run's verdict is never read. It reads the file when the gate's
session ends, and then writes the task's `gates:` entry itself. The gate
never writes the task file. A session that ends without writing the file is
a `fail` ("the gate ended without writing its result file"). Once the file
exists, the reaper closes a session that is still running after 90 seconds.

What each result does:

- **`pass`**: the next gate runs. When every gate has passed, the task joins
  the commit queue.
- **`fail`**: the task's normal retry. It spends one of the task's attempts
  (3 in all), the task goes back to `ready`, and its next attempt runs in the
  same worktree with the findings in its prompt. Once that attempt reports
  `success`, every gate runs again from the first. When the attempts are
  spent, the project blocks with `gate <kind> failed: <summary>`.
- **`block`**: the project blocks with `gate <kind> blocked task <task>:
  <summary>`, and the wolf is launched. The task stays at `success`, out of
  the commit queue. To go on, the wolf or a human sets the task back to
  `ready` (with `attempts: 0` if its budget is spent). Its next attempt is
  told the findings, and the gates run again after it.

## 4. Enable it for a project

Gates are per project. There is no global default. List the gates in the
project's `project.yaml`, in the order they should run:

```yaml
pipeline:
  task_gates:
    - security-review
    - test-coverage
```

The change applies the next time a task agent reports `success`. A task that
is already in its gates picks up the new list when its next gate starts. See
[project-yaml.md § pipeline](../reference/project-yaml.md#pipeline).

A gate that the pipeline lists but that cannot run **blocks the project**
(`task gate <kind> of task "<task>" cannot run: ...`). It is never skipped.
The daemon checks every listed gate before it runs the first one on a task.
A gate cannot run when:

- no agents dir is loaded, or no kind file declares the name;
- its kind file fails a check now, even if an older version loaded (the last
  good version is not run as a gate);
- its kind has a shape other than `task-gate`.

This is checked when a task reaches `success`, not when `project.yaml` is
saved. To find a bad gate before then, check the audit log for
`agent_registry_invalid` (see below).

## 5. Debug a gate

**Is the kind loaded?** The daemon re-reads the agents dir when it changes,
and checks every kind against the harness registry and the prompt store. It
also re-runs those checks when a kind is looked up and 5 seconds have passed
since the last check, so a template saved after its kind file is picked up
without a restart. The audit log records:

- `agent_registry_loaded kinds=...`: the kinds that passed;
- `agent_registry_invalid path=... kind=... error=...`: a file that failed,
  with the reason (a bad key, a name that shadows a built-in, an unknown
  harness, `no template <name>.tmpl in the prompt set`, a contract error for
  `.GateResultPath`, or a fixture that fails to render).

```bash
grep -E 'agent_registry_(loaded|invalid)' ~/orch/audit.log | tail
```

**Does the template render?** The daemon renders a gate template against
three fixtures: a worktree task, its retry (`Attempt` 1), and a legacy task
with no worktree. `orch prompts check` validates the prompt dir's syntax. It
warns that the gate's template is "not an embedded template name", which is
expected: it does not know declared kinds. `orch prompts render` does not
render declared kinds either. Use the `agent_registry_invalid` error for a
template problem.

**What happened on a task?** Look at the task's `gates:` block, in the task
file, in the TUI's task viewer (a Gates section) or in the state snapshot
(`gates` on each task, `task_gates` on the project):

```yaml
status: success
gates:
  - kind: security-review
    result: pass
    prompt: d4e5f6a1b2c3
    at: 2026-12-22T10:04:00Z
  - kind: test-coverage
    result: running
    prompt: 0a1b2c3d4e5f
    at: 2026-12-22T10:05:12Z
```

Each entry is `pending`, `running`, `pass`, `fail` or `block`, with the
prompt version it ran with. A `fail` or `block` entry also carries its
`summary` and `findings`. The block is daemon-written. Do not edit it by
hand. When the task is committed, the entries stay as the record of what
verified it, but their summaries and findings are dropped, and so is the
task's `gates/<task>/` result dir.

To see what a retry will be told, render the task's next prompt:

```bash
orch prompts render task --task ~/orch/<project>/tasks/<task>.yaml
```

The audit events for a gate run are:

| Event | When |
|---|---|
| `task_gates_started` | A task reached `success`, and its gates were reset to `pending`. |
| `gate_dispatch` | A gate launched (`kind`, `prompt`, `attempt`, `retry`). |
| `gate_passed`, `gate_failed`, `gate_blocked` | The gate's verdict. |
| `task_gates_passed` | Every gate passed. The task is queued. |
| `gate_timeout` | The kind's `timeout:` closed the session. |
| `gate_infra_failure` | The gate could not judge the task because its launch or sandbox broke (`err`). |
| `gate_kind_unusable` | The pipeline names a gate that cannot run. The project blocks. |
| `gate_preempted` | `cleanup` killed a gate session (`:stop` logs `session_end_skipped_stopped`). Its entry went back to `pending`. |
| `gate_released` | A gate entry at `running` had no live session (after a restart or a stop), and went back to `pending`. |
| `task_gates_resumed` | The gates of a task held at `success` started again, after a restart, a `:start` or a cleanup. |
| `gate_kind_unregistered` | A gate session adopted across a restart has a kind that is no longer registered. |
| `task_gates_abandoned` | The task was moved off `success` while its gates ran. |

**A broken sandbox is not a verdict.** A gate whose launch fails, or whose
session ends with an error before it writes a result, spends no attempt and
records no findings. The daemon runs it once more. If that run breaks too,
the entry goes back to `pending` and the project blocks with `gate <kind>
could not run on task "<task>" (retried once): <cause>`. Once the cause is
fixed, the wolf or a human unblocks the project, and the gate re-runs from
`pending`.

**Restarts, `stopped` and `cleanup`.** A gate session that is still alive
across a daemon restart is adopted, and its verdict is read as usual. A gate
entry left at `running` with no live session goes back to `pending` and
re-runs. `:stop` and `:cleanup` kill gate sessions. Their entries go back to
`pending`, and the gates re-run after `:start` or once the cleanup finishes.
Gates are idempotent reviewers, so a re-run is safe.

**A gate that fails the same way on every attempt** spends the task's
attempts and then blocks the project. The daemon does not yet notice
repeated identical findings
([agent-extensibility Q.3](../proposals/agent-extensibility.md#q3-still-open)).
The wolf's prompt lists each gated task's gate results, so it can tell a
gate's verdict from the task's own failure.
