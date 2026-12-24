# Customise agent prompts

Every agent's instructions come from a template that the daemon renders into
the agent's `.orch/instructions.md` at launch. The defaults ship in the
binary, built from the top-level [`prompts/`](../../prompts) directory of
this repo. You can override any of them, whole or in part, from host
directories that the daemon reads on every launch. You do not need a
rebuild or a restart.

This page shows where override directories live, how to start one, how to
add guidance without forking a template, how to check and inspect what the
daemon will use, and what happens when an edit is bad. The design is
[agent-extensibility X](../proposals/agent-extensibility.md#x-external-prompts).
The fields and helpers a template can use are in
[prompt-data.md](../reference/prompt-data.md). What each default prompt asks
an agent to do is in [agents.md](../reference/agents.md).

## Where override directories live

A **prompt directory** has the same layout as `prompts/`:

```
~/.config/workingman/prompts/
  task.tmpl              # replaces the task agent's prompt
  escalation.tmpl        # replaces the shared snippet in every kind that includes it
  partials/              # extra {{define}} blocks, available to every template
    house-style.tmpl
  prompts.yaml           # optional: per-kind reload policy and contract-lint severity
```

A template file is named after the kind it renders (`<kind>.tmpl`):
`project`, `planning`, `task`, `commit`, `wolf`, `archive`, `review`,
`workingman`, `sleepy-head`, `step-up` and `concierge`. There are two more
files. `escalation.tmpl` is the snippet the ephemeral kinds include, and
`schedulable.tmpl` is the system prompt of a schedulable `ix-` sandbox. Only
`*.tmpl` files at the top of the directory and `partials/*.tmpl` are read.
Other files are ignored.

`orch daemon` picks its directories in this order, highest priority first:

1. Each `--prompts-dir <dir>`, in the order given. The flag is repeatable.
2. Each entry of `$WORKINGMAN_PROMPTS_DIR`, a colon-separated list, in order.
   A leading `~/` is expanded.
3. If neither of the above names a directory, `~/.config/workingman/prompts`
   is used when it exists. `$XDG_CONFIG_HOME/workingman/prompts` is used
   instead when `XDG_CONFIG_HOME` is set.

The embedded defaults sit below all of them. The same set applies to every
project the daemon runs, because there are no per-project prompts.

```bash
orch daemon --root ~/orch \
  --prompts-dir ~/.config/workingman/prompts \
  --prompts-dir ~/src/team-prompts
```

Lookup is **per template name**. In the example above, `task.tmpl` comes from
the personal directory if it has one, else from the team directory, else
from the embedded defaults. Each other template is resolved the same way, on
its own. A directory that does not exist is an empty layer.

A prompt directory may not overlap a `--root`. `orch daemon` refuses to start
if one is inside the other, because control dirs are mounted into sandboxes
([Security](#security)).

### Under `service.sh` (launchd)

`service.sh` passes `WORKINGMAN_PROMPTS_DIR` through to `orch daemon`, and
`WORKINGMAN_PROMPTS_STRICT=1` adds `--prompts-strict`. Set them where you set
the service's other variables ([run-as-service.md](run-as-service.md),
[setup-scripts.md](../reference/setup-scripts.md)). With neither set, the
default `~/.config/workingman/prompts` applies as above.

### A prompts git repo as a layer

A prompt directory can be a git checkout, for example a repo a team shares:

```bash
git clone git@github.com:my-org/workingman-prompts.git ~/src/team-prompts
orch daemon --root ~/orch --prompts-dir ~/src/team-prompts
```

The daemon never pulls, commits or checks anything out. It reads whatever is
checked out, so `git pull` in that checkout is a live edit like any other.
For each template it records the commit it saw, as
`<dir>/<file> git:<commit>`, with `+dirty` added when the file differs from
`HEAD` ([Versioning and audit](#versioning-and-audit)). Put a personal
directory first to override a team template for yourself only.

The repo's own CI can validate it with `orch prompts check --dir .`
([Check](#check-a-prompt-dir-orch-prompts-check)).

### Editing the defaults in a checkout

To work on a default template, point the daemon at the checkout's own
`prompts/`:

```bash
orch daemon --root ~/orch --prompts-dir ./prompts
```

The checkout is then an ordinary override layer that holds the same files.
An edit is picked up at the next launch, and committing it changes the
embedded default at the next build. The tests in `internal/prompts` pin the
defaults, so run `go test ./internal/prompts/...` after editing them.

## When an edit takes effect

- **The next launch of that kind uses it.** Before each render the daemon
  checks the size, modification time and content of every file in every
  layer, and rebuilds the set if anything changed. It also watches the
  directories, so it validates a file as soon as you save it.
- **A running ephemeral agent keeps what it launched with.** Planning, task,
  commit, review, archive and project agents never have their
  `instructions.md` rewritten under them. A retry, an integration re-run or
  a relaunch after a restart is a new launch, so it gets the current prompt.
- **Persistent agents follow their reload policy.** The workingman agent,
  Step-Up, the concierge and sleepy-head default to `notify`. The daemon
  rewrites their `instructions.md` and tells them to re-read it, at a point
  where no turn is in flight. The wolf defaults to `pin`, and keeps its
  prompt until the next block launches a new wolf. You can change a policy
  in [`prompts.yaml`](#promptsyaml), or apply it at once with
  [`orch prompts reload`](#apply-a-change-now-orch-prompts-reload).

The opening turn ("Read .orch/instructions.md and .orch/context.yaml, then
follow the instructions.") and Step-Up's per-turn prompt are not templates
and cannot be overridden.

## Start from the defaults: `orch prompts export`

`orch prompts export` copies embedded templates into a prompt directory, so
you edit the current default instead of starting from nothing:

```bash
orch prompts export task escalation    # just these two
orch prompts export --dir ~/src/team-prompts   # every template
```

```
wrote /Users/me/.config/workingman/prompts/task.tmpl (based-on 74d98e733465)
wrote /Users/me/.config/workingman/prompts/escalation.tmpl (based-on a94f366d9ecf)
```

`--dir` defaults to `~/.config/workingman/prompts` (honouring
`XDG_CONFIG_HOME`) and is created if it is missing. A name may be given as
`task` or `task.tmpl`. Export never overwrites: if any target file exists,
it writes nothing and names the files in the way.

Each file starts with a header comment:

```
{{/* workingman-prompt based-on=74d98e733465 data-version=1 */ -}}
```

`based-on` is the embedded version you exported, which
[`orch prompts diff`](#compare-with-the-default-orch-prompts-diff) uses to
show upstream changes since. `data-version` is the template data contract
version (`prompts.DataVersion`, see [prompt-data.md](../reference/prompt-data.md)),
which [`orch prompts check`](#check-a-prompt-dir-orch-prompts-check)
compares with the running orch. Keep the header. It renders as nothing, so an
unedited export produces the same text as the default.

Only export the templates you mean to change. A template you copy no longer
gets upstream fixes until you merge them by hand.

## Add guidance without forking: partials and `{{block}}` hooks

Every template in the set, embedded or not, is parsed into one
`text/template` set. A `{{define "name"}}` in a higher layer replaces that
name's definition from a lower layer. Each kind template ends with an empty
hook block that you can fill this way:

| Hook | In |
|---|---|
| `project-extra` | `project.tmpl` |
| `planning-extra` | `planning.tmpl` |
| `task-extra` | `task.tmpl` (before the exit instructions) |
| `commit-extra` | `commit.tmpl` |
| `wolf-extra` | `wolf.tmpl` |
| `archive-extra` | `archive.tmpl` |
| `review-extra` | `review.tmpl` |
| `workingman-extra` | `workingman.tmpl` |
| `sleepy-head-extra` | `sleepy-head.tmpl` |
| `step-up-extra` | `step-up.tmpl` |
| `concierge-extra` | `concierge.tmpl` |

Define a hook in a file under `partials/`. Partials are parsed after every
layer's top-level templates, so their definitions apply to every template,
whichever layer it came from:

```
{{/* ~/.config/workingman/prompts/partials/house-style.tmpl */}}
{{define "task-extra"}}
## House style

Run `make lint` before you finish, and keep commits to one logical change.

{{end}}
```

With only this file in the directory, the task agent still gets the
embedded `task.tmpl`, with the house style added before the exit
instructions. Fixes to the default still reach you. A partial can read the
same data as the template that calls it, for example `{{.TaskName}}`.

The same mechanism works on whole snippets. Overriding `escalation.tmpl`
alone changes the escalation text in every kind that includes it, and
overriding `task.tmpl` alone keeps the embedded escalation.

A template can read any field of `prompts.Data` and call the helpers listed
in [prompt-data.md](../reference/prompt-data.md). It cannot add helpers.

## Check a prompt dir: `orch prompts check`

```bash
orch prompts check --dir ~/src/team-prompts
```

```
ok /Users/me/src/team-prompts, embedded@0.1.8: 0 warning(s)
```

`check` runs offline the same validation the daemon runs on every rebuild:

1. **Parse.** Every file in every layer must parse. A call to an unknown
   function is an error.
2. **Execute against fixtures.** Every kind template is rendered with each of
   its kind's fixtures (first attempt, retry, integration re-run, re-plan,
   intake and so on), so a typo such as `{{.TaksPath}}` in a branch only one
   case reaches is still caught.
3. **Contract lint.** Some fields are how the daemon and the agent agree on
   the protocol. A task prompt that never mentions `.TaskPath` cannot tell the
   agent where to write `status: success`. A template that cannot reach its
   kind's required fields gets a `prompt_contract_warning`:

   | Kind | Required fields |
   |---|---|
   | `planning` | `.TasksDir` |
   | `task` | `.TaskPath` |
   | `commit` | `.TaskPath`, `.TaskBranch` |
   | `wolf` | `.BlockedSessionPath` |

   [`prompts.yaml`](#promptsyaml) can make a warning an error, or turn it off.
4. **Size.** A render over 64 KiB is a warning.
5. **The directory itself.** A missing directory, a `*.tmpl` file whose name
   is not an embedded template (no kind renders it unless a template calls
   it), and an export header for a different data version are reported.

Errors exit 1. Warnings alone exit 0. `--dir` is repeatable, with the first
taking priority. When you give `--dir`, `$WORKINGMAN_PROMPTS_DIR` is
ignored, and with no `--dir` the directories `orch daemon` would use are
checked.

`check` only checks structure, not meaning. An override that tells the task
agent to commit its own work will load. The daemon's own invariant checks,
such as blocking a task an agent set to `committed`, still apply.

## See what resolves where: `orch prompts which`

```bash
orch prompts which          # every template
orch prompts which task     # just one
```

```
from: the daemon at /Users/me/.workingman/api.sock
layers (highest first): /Users/me/.config/workingman/prompts, embedded@0.1.8

TEMPLATE             LAYER                                 VERSION       SHADOWS
archive.tmpl         embedded                              7b8a29d7523f  -
...
task.tmpl            /Users/me/.config/workingman/prompts  3c77f862320b  embedded
partials/house.tmpl  /Users/me/.config/workingman/prompts  -             -
```

`which` asks the running daemon (`GET /api/v1/prompts`), so the answer is the
set the daemon launches with. If the newest files do not build, it says so
and shows the last good set. When no daemon answers, or with `--offline` or
`--prompts-dir`, it resolves offline from the flags and environment, as
`orch daemon` would. `SHADOWS` lists the lower layers that also define the
template. `--json` prints the whole resolution, including each template's
source. `--api-listen` and `--sessions-root` point it at a daemon whose API
is not in the default place.

## Compare with the default: `orch prompts diff`

```bash
orch prompts diff           # every override in the prompt dirs
orch prompts diff task
```

```
--- embedded/task.tmpl
+++ /Users/me/.config/workingman/prompts/task.tmpl
@@ -1,4 +1,4 @@
-You are a task agent for the orchestrator.
+You are a careful task agent for the orchestrator.
...
/Users/me/.config/workingman/prompts/task.tmpl: based on the current embedded version 74d98e733465
```

`diff` prints each override template as a unified diff against the embedded
default, leaving out the export header. If the file has an export header and
the embedded template has changed since then, `diff` says so. If the prompt
history holds the version the file is based on, it also shows the upstream
changes you have not merged. `--prompts-dir` chooses the directories as for
`which`, and `--history-dir` chooses the history to look in.

## Preview a prompt: `orch prompts render`

```bash
orch prompts render task --fixture retry
orch prompts render commit --task ~/orch/myproj/tasks/api.yaml
```

`render` renders a kind's `instructions.md` from the prompt set to stdout
without launching anything. It writes the template version, rendered sha
and sources to stderr. The data is one of two things:

- **A fixture:** one of the fixtures validation uses, with `--fixture <name>`.
  Without the flag, the kind's first fixture is used. An unknown name lists
  the kind's fixtures, for example
  `first-attempt, retry, resumed, integration-conflict, ...` for `task`.
- **A real task:** the data a launch for that task file would get, with
  `--task <path>`. This works for the `task` and `commit` kinds. The
  project's shared workspace is only known to the running daemon. Pass
  `--workspace <dir>` to fill it in when the task has no worktree on record.

`--prompts-dir` chooses the directories, as for `which`. Use `render` after
an edit to read the text an agent will get, including the branches a first
launch does not take.

## Find the prompt an agent ran with: `orch prompts show`

```bash
orch prompts show 3c77f862320b
orch prompts show 3c77f862320b --template task.tmpl
```

Every new template version is stored once under
`~/.workingman/prompt-history/<version>/`. Each stored version is a manifest
plus the template files. The history is content-addressed and is never
rewritten or pruned. `show` prints a version's manifest (kind, orch version,
when it was stored and each file's source), then each template file.
`--template` prints only one file's text, and `--json` prints the manifest
as JSON. A version may be the full hash or a unique prefix, such as the
12-character short form that task files and sessions record.
`--history-dir` reads another history.

## Apply a change now: `orch prompts reload`

```bash
orch prompts reload                              # every live persistent session
orch prompts reload --kind concierge
orch prompts reload --session workingman-agent --policy restart
```

The daemon checks its persistent sessions every 30 seconds and when a prompt
directory changes. `reload` asks the running daemon (`POST
/api/v1/prompts/reload`) to apply each selected session's reload policy now,
and prints what it did to each: `reloaded` (instructions rewritten, and the
reload turn queued for the kinds that take one), `restart_queued`,
`up_to_date`, `skipped` with the reason, or `error`. It exits 1 if any session
reports an error.

- With no flags it applies to every live persistent session: the workingman
  agent, Step-Up, the concierge, sleepy-head and the wolf. `--kind` and
  `--session` (a session id, as `orch status` shows it) narrow that down.
- **`--policy p`** applies `p` instead of the kind's policy, for this call
  only. `--policy restart` restarts a session even when its prompt has not
  changed, which gives it a clean context. `--policy notify` reloads a pinned
  wolf once.
- An ephemeral session (task, commit, planning and the rest) is listed when
  you name its kind or id, but is always `skipped`: it keeps the prompt it
  launched with, whatever `--policy` says.
- A restart still waits for the session's turn to end, and an adopted
  session (one that a restarted daemon picked up) cannot be restarted.
  `--json` prints the daemon's reply as JSON.

## `prompts.yaml`

An optional `prompts.yaml` in a prompt directory sets two things:

```yaml
reload:
  workingman: restart     # next-launch, notify, restart or pin
  wolf: pin
lint:
  task:
    .TaskPath: error      # warn (the default), error or off
  commit:
    "*": off              # every required field of the kind
```

- **`reload`** sets a persistent kind's reload policy:
  - `notify` rewrites `instructions.md` and tells the session to re-read it.
  - `restart` closes the session when it is idle and launches it again. The
    session starts with a clean context, but loses its conversation.
  - `pin` never changes the prompt under a live session.
  - `next-launch` does nothing until the next launch.

  Ephemeral kinds always use `next-launch`, whatever this file says.
- **`lint`** sets the contract-lint severity for each kind and field, or for
  all of a kind's required fields with `"*"`.

When several directories have a `prompts.yaml`, they are merged, and the
higher layer wins for each kind (`reload`) and for each kind and field
(`lint`). An unknown key, policy or severity is an error. An unknown kind is
only a warning.

## When an edit is bad: last known good

If a rebuild fails validation, the daemon does not stop:

- **While running**, it keeps launching with the **last good set**. It audits
  `prompt_set_invalid` with the file and the error, and sends you one
  post-office notification for each bad version of the files. Fix the file
  and save it. The next save is picked up without a restart.
- **At startup**, there is no good set yet, so a bad override layer is
  skipped. The daemon runs on the embedded defaults only, and reports the
  problem the same way.

`orch prompts which` shows a warning while the newest files do not build.

**`--prompts-strict`** turns both cases into failures. `orch daemon` exits
if an override layer is bad at startup, and a launch fails for as long as an
edit leaves the set invalid. Use it if you would rather block work than run
an older or default prompt. The default is lenient, so that a typo in an
override does not block every project.

Run `orch prompts check` before you save into a live directory, or edit in a
copy and move it into place, to avoid both outcomes.

## Versioning and audit

Every render produces two hashes:

- **`template_version`** is a sha256 over the templates the render can reach:
  the kind's template, every template it calls, and the partials. It changes
  only when an edit can affect that kind. Its first 12 hex characters are
  the short form shown everywhere.
- **`rendered_sha`** is a sha256 of the rendered `instructions.md`.

Each template also has a **source**: `embedded@<orch version>`, or
`<dir>/<file>`, followed by `git:<commit>` (and `+dirty`) when the directory
is in a git work tree.

They are recorded in these places:

| Where | What |
|---|---|
| Audit log | `prompt_rendered kind= session= project= task= template_version= rendered_sha= sources=`, once per launch. `prompt_reloaded session= from= to= policy= kind=` for a mid-session reload, and `prompt_reload_requested kind= session= policy= sessions=` for each `orch prompts reload`. Also `prompt_set_invalid`, `prompt_contract_warning` and `prompt_set_warning`. |
| `.orch/context.yaml` | A `prompt:` block with `version` and `sources`, so the agent, and a wolf inspecting a failed task's workspace, can see what it was told. |
| `session.json` | `prompt_version`, updated on reload. It records the version *sent* to the session, not one the agent confirmed. |
| Snapshot, API and TUI | Each session's `prompt_version` in the [state snapshot](../reference/state-snapshot.md#sessions) and `orch status`, the API's session view (`GET /api/v1/sessions`) and the TUI's agent panel (`prompt:`). A session whose prompt is not embedded-only (one of its templates came from a prompt directory) is marked **custom prompt** (`prompt_custom` in the snapshot and API), so you can tell which sessions may not behave as the docs describe. |
| Task file | `resolved_prompt: <short version>`, written at dispatch next to `resolved_model` and `resolved_harness`, so the file shows which prompt each attempt ran under. |
| Prompt history | `~/.workingman/prompt-history/<version>/`, read with `orch prompts show`. |

To trace an agent's behaviour back to its text, take `resolved_prompt` from
the task file (or `prompt_version` from the session) and run
`orch prompts show <version>`.

## Security

A prompt is a privilege: it decides what an agent does with its mounts,
tokens and network routes. So prompts are host-only:

- **Prompt directories are never mounted into a sandbox.** No agent can write
  its own prompt or another agent's. This is why a prompt directory may not
  sit inside a `--root`, because the planning agent, the wolf and the
  workingman agent can write under the orch roots.
- **Only a user on the host edits prompts.** No MCP tool or API endpoint
  writes a prompt directory, and the `orch prompts` commands that write files
  (`export`) run on the host. There are no per-project prompts, so nothing a
  project's agents write ever becomes part of a prompt.
- **An agent can overwrite its own rendered copy.** `.orch/instructions.md`
  is in the agent's working dir, as it always was. The daemon always renders
  from the prompt directories and never reads `instructions.md` back as
  input, so this affects only that agent.
- **Treat a shared prompts repo like code.** Anyone who can push to it
  controls what every agent on every daemon that reads it is told. Review
  changes to it as you would review changes to `orch` itself.
- **Audit is the backstop.** Every launch records the version and sources of
  its prompt ([Versioning and audit](#versioning-and-audit)).
