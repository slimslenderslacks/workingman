# Agent extensibility: new images, new agent kinds, external prompts

Status: **Draft, not implemented.** Nothing in this document exists in the
code yet. Each phase in the [implementation plan](#p-phased-implementation-plan)
states its scope and the code it touches.

## Summary

**Goal.** Make three things possible without editing Go code. Today each one
needs a code change and a rebuild of `orch`:

1. **New agent images.** Run a task in a sandbox built from an image with a
   different tool chain, such as Java, Node or Python, and let a project or a
   task choose that image.
2. **New agent kinds.** Declare a new agent role with its own prompt (for
   example a `test-writer`, a `security-review` gate or a `docs` agent) and
   wire it into the daemon at well-defined points.
3. **State machine hooks.** Let those new kinds run at named points in the
   project and task lifecycles, without opening the status enums up to
   arbitrary values.

**Hard requirement: prompts live outside the codebase.** Every agent's
instructions come from template files on disk that can be edited while the
daemon runs. The next launch of that kind picks up the edit. A persistent
session (the workingman agent, Step-Up, the concierge, the wolf) can be told
to re-read its instructions without being restarted. The embedded templates
stay in the binary as the fallback and as the test fixtures. Every launch
records which prompt version it ran with.

**What each section covers.**

- **[S. What is hard-coded today](#s-what-is-hard-coded-today)** surveys the
  current code with file references: prompts, harnesses and images, agent
  kinds, and the two status machines.
- **[X. External prompts](#x-external-prompts)** covers where prompts live,
  the lookup and override order, reload semantics (per launch and mid
  session), versioning and audit, the template data contract and its
  validation, and how tests keep working. This is the part the other three
  depend on, so it comes first.
- **[I. New agent images](#i-new-agent-images)** proposes a harness registry
  file, project-level and per-kind defaults, how a planner picks a harness, and
  how images are built, published, prewarmed and checked.
- **[K. New agent kinds](#k-new-agent-kinds)** turns today's per-kind `if`
  chains into a profile table, then lets a profile be declared in a file for a
  small set of supported shapes.
- **[M. State machine hooks](#m-state-machine-hooks)** weighs new statuses
  against hook points and a configurable pipeline, recommends hook points, and
  lists the invariants any change has to keep.
- **[A. Alternatives considered](#a-alternatives-considered)**,
  **[R. Risks](#r-risks)**, **[Q. Open questions](#q-open-questions)** and
  **[P. Phased implementation plan](#p-phased-implementation-plan)**.

**Grounding.** The code references were read against `ea2c42f`. Line numbers
drift, so treat the function names next to them as the stable anchor.

## Contents

- [Summary](#summary)
- [S. What is hard-coded today](#s-what-is-hard-coded-today)
  - [S.1 Prompts](#s1-prompts)
  - [S.2 Harnesses and images](#s2-harnesses-and-images)
  - [S.3 Agent kinds](#s3-agent-kinds)
  - [S.4 The status machines](#s4-the-status-machines)
- [X. External prompts](#x-external-prompts)
  - [X.1 Where prompts live](#x1-where-prompts-live)
  - [X.2 Lookup and override order](#x2-lookup-and-override-order)
  - [X.3 Reload semantics](#x3-reload-semantics)
  - [X.4 Versioning and audit](#x4-versioning-and-audit)
  - [X.5 Template data contract and validation](#x5-template-data-contract-and-validation)
  - [X.6 Tooling: `orch prompts`](#x6-tooling-orch-prompts)
  - [X.7 How tests keep working](#x7-how-tests-keep-working)
  - [X.8 Security](#x8-security)
- [I. New agent images](#i-new-agent-images)
  - [I.1 The harness registry](#i1-the-harness-registry)
  - [I.2 How a project, task or kind picks a harness](#i2-how-a-project-task-or-kind-picks-a-harness)
  - [I.3 Building and publishing images](#i3-building-and-publishing-images)
  - [I.4 Prewarm, checks and recreation](#i4-prewarm-checks-and-recreation)
- [K. New agent kinds](#k-new-agent-kinds)
  - [K.1 Step one: built-in kinds as profiles](#k1-step-one-built-in-kinds-as-profiles)
  - [K.2 Step two: declared kinds](#k2-step-two-declared-kinds)
  - [K.3 Identity, sessions and restart adoption](#k3-identity-sessions-and-restart-adoption)
- [M. State machine hooks](#m-state-machine-hooks)
  - [M.1 Options](#m1-options)
  - [M.2 Recommended: named hook points](#m2-recommended-named-hook-points)
  - [M.3 The task gate in detail](#m3-the-task-gate-in-detail)
  - [M.4 Invariants a hook must keep](#m4-invariants-a-hook-must-keep)
- [A. Alternatives considered](#a-alternatives-considered)
- [R. Risks](#r-risks)
- [Q. Open questions](#q-open-questions)
- [P. Phased implementation plan](#p-phased-implementation-plan)
- [References](#references)

## S. What is hard-coded today

### S.1 Prompts

- **Embedded templates.** `internal/prompts/prompts.go:15` embeds
  `templates/*.tmpl` with `go:embed`. Line 232 parses the whole set once at
  package init (`template.Must`), so a bad template panics at startup.
  There is one template per `agent.Kind`, named `<Kind.String()>.tmpl`
  (`Render`, line 235): `project`, `planning`, `task`, `commit`, `wolf`,
  `archive`, `review`, `workingman`, `sleepy-head`, `step-up` and `concierge`.
  Two more are not kind templates. `escalation.tmpl` is a shared snippet
  pulled in with `{{template "escalation" .}}` by the ephemeral kinds.
  `schedulable.tmpl` is the `--append-system-prompt` text of a schedulable
  `ix-` sandbox (`internal/prompts/schedulable.go`).
- **Rendered once per launch.** `Runner.startConfigured`
  (`internal/runner/runner.go`, around line 880) fills a `prompts.Data`,
  calls `prompts.Render` (line 927) and passes the text to `setup.Apply`
  (line 972). `setup.Apply` writes it to `<workdir>/.orch/instructions.md`
  (`internal/setup/setup.go:136`), next to `.orch/context.yaml`. Every launch
  rewrites both files (`internal/setup/doc.go`). **So a prompt is already
  resolved at launch time, not at build time. Only its source is fixed at
  build time.** This proposal builds on that.
- **The opening prompt is a pointer.** The first turn sent to an agent is the
  constant "Read .orch/instructions.md and .orch/context.yaml, then follow the
  instructions." It is defined three times: `runner.go:292`
  (`OpeningPrompt`), `internal/router/turn.go:106` and
  `internal/tui/acpwatch.go:113`. Step-Up's per-turn prompt
  (`internal/daemon/step_up.go:86`, `StepUpPrompt`) already says "if you have
  not yet in this conversation", which is a re-read hook [X.3](#x3-reload-semantics)
  reuses.
- **The data contract is one struct.** `prompts.Data` (`prompts.go:20`) holds
  about 45 fields. Each field's comment names the kinds that read it.
  `setup.Context` mirrors it field for field (`internal/setup/doc.go`). Templates
  can call six helpers (`tmplFuncs`, `prompts.go:223`): `intakeRef`, `sub`,
  `add`, `nameBudget`, `dir` and `join`.
- **Tests pin the embedded text.** `internal/prompts/prompts_test.go` asserts
  substrings for each kind. `hints_test.go` and `schedulable_test.go` compare
  output with `testdata/*.golden` (`-update` rewrites them).
- **Behaviour is documented against the embedded text.** `docs/reference/agents.md` describes
  what each template asks for. Once prompts can be overridden, that file
  describes the defaults.

### S.2 Harnesses and images

- **Two harnesses, chosen by a closed switch.** `task.HarnessDefault =
  "claude-acp"` and `task.HarnessCodex = "codex-acp"`
  (`internal/task/task.go:36-53`). `Runner.resolveHarness`
  (`runner.go:1651`) maps a name to a `runner.Harness{Name, Agent, Kit, Image,
  RoleHook}`. `claude-acp` uses `--acp-image` plus `--acp-kit`. `codex-acp`
  uses `--codex-image`, which defaults to `DefaultCodexImage`
  (`docker.io/slimslenderslacks/codex-acp:0.1.0`). Any other name fails the
  launch. `HarnessNames` (line 1644) is the list the concierge publishes in
  `choices.json` (`internal/daemon/concierge_exec.go:1115`). The code says it
  outright: "Adding a harness is adding an entry here".
- **The image is a daemon flag.** `--acp-image`, `--acp-kit` and
  `--codex-image` (`cmd/orch/daemon_flags.go:66-68`). `service.sh:385`
  defaults `ACP_IMAGE` to `slimslenderslacks/claude-code-acp:0.90.0`, and
  `sbx-create.sh:47` repeats that default. `--prewarm-image` (line 78)
  pulls only `--acp-image`.
- **Only a task can choose.** `task.Task.Harness` and `Model`
  (`task.go:252-280`) are copied into the task agent's plan
  (`launchTaskAgent`, `internal/daemon/dispatch.go:1303`). The commit agent
  inherits both, so a `verify:` build check runs on the task's tool chain
  (`startCommitAgent`, `internal/daemon/dispatch_lifecycle.go`). Planning, the
  wolf, review, archive and the persistent agents always get the default
  harness. `project.yaml` has no `harness:`. The planning prompt tells the
  planner to leave `harness:` out because `claude-acp` is "the only one
  available today" (`templates/planning.tmpl:358`).
- **What actually ran is recorded.** acp-wrapper writes `resolved_harness`
  (the template image) and `resolved_model` back to the task file. It also
  keeps a per-sandbox `harnessRecord` (kit, kit digest, image, MCP set, agent)
  under `~/.workingman/sandboxes/` (`internal/acpwrapper/harness.go`), so a
  reused sandbox built from a different image or kit is recreated.
- **The agent inside the image is also a closed set.** `acpwrapper.Agent` is
  `claude` or `codex` (`internal/acpwrapper/agent.go`). Each has an
  `agentSpec`: the `sbx create <agent>` argument, the entrypoint
  (`claude-acp-client` / `codex-acp-client`), env and model env.
- **Images are built elsewhere.** The ACP images come from acp-kit
  (`make image-build`, see
  [Loading the image](../explanation/mcp-gateway.md#loading-the-image)). The
  image's `claude-acp-client` and `claude` shim register `okta-gateway`.
  workingman relies on that contract and preflights it
  (`--require-okta-gateway` for the workingman and Step-Up agents,
  `runner.go:1862`).

### S.3 Agent kinds

A kind is defined in at least eight places, all in Go:

| Where | What is per-kind |
|---|---|
| `internal/agent/agent.go:10-70` | The `Kind` iota enum ("new kinds are appended so the iota values don't shift"), `String`, `ParseKind` (line 104), `Interactive` (line 150: wolf, sleepy-head, concierge). |
| `internal/prompts` | `templates/<kind>.tmpl`; the kind-specific fields of `Data`; whether it includes `escalation`. |
| `internal/setup` | The kind-specific fields of `Context` (context.yaml). |
| `internal/runner/runner.go` | About 40 `Kind` comparisons: `UsesACP` (line 737, the wolf's host escape hatch); the per-kind blocks at the top of `startConfigured` (session name, `Persistent`, scratch dir, default MCPs for the workingman, Step-Up, concierge and sleepy-head agents); `Sandboxed`; `signingRepos`; `SandboxNameFor` / `ACPSandboxNameFor` (lines 2220, 2275); `sandboxWorkspaces` (line 2352, the mount shape); `MCPGatewayDynamic` (line 1911); `EscalationKinds` (line 1945, which kinds get post-office); `acpGateway`; and the persistent-session end conditions in `acpWrapperCommand` (`--unblock-grace` for the wolf only, no `--idle-timeout` for workingman and Step-Up). |
| `internal/daemon/dispatch.go`, `dispatch_lifecycle.go`, `review.go`, `workingman_agent.go`, `step_up.go`, `concierge.go`, `sleepy_head.go` | One `launch*Agent` function and one `after*Session` callback per kind, plus a session key scheme (`planningSessionKey`, `wolfSessionKey`, `archiveSessionKey`, `taskSessionKey`). |
| `internal/daemon/reconcile.go:55` | `reconcileSessions` switches on the kind read back from `session.json` to adopt live sessions after a restart and reattach the right end callback. |
| `internal/daemon/reaper.go` | "Terminal for its stage" differs by kind (task: `success`/`failed`; commit: `committed`). |
| `internal/postoffice/session.go:55,142` | Sender identities `wolf` and `workingman` that may send session prompts. |

The important point is that **the launcher does not care about kind**
(`agent.Spec` just carries a command). Everything kind-specific is either
*data* (mounts, MCPs, names, timeouts, prompt) or *a lifecycle decision* (when
to launch, what the end callback does with the result). The first can move
into a table. The second has to stay in Go, behind a small number of hook
points.

### S.4 The status machines

- **Closed enums, strictly validated.** Task status (`internal/task/task.go:20-28`)
  is `ready`, `running`, `success`, `failed`, `blocked` or `committed`.
  `Status.UnmarshalYAML` (line 160) **rejects** any other value, so a task
  file with an unknown status fails to load. Project status
  (`internal/project/status.go:11-71`) is `ready`, `working`, `blocked`,
  `idle`, `stopped` or `merged`, plus the unpopulated `""` sentinel.
- **Transitions are spread out.** `dispatchProject`'s `switch p.Status`
  (`dispatch.go:247`) routes `ready` → planning, `working` → task dispatch
  (and in-flight intake planning), `blocked` → wolf, `idle` → manual tasks and
  the review poll, `merged` → nothing. Task transitions are decided only in
  session-end callbacks: `afterTaskSession` (`dispatch_lifecycle.go:45`) and
  `afterCommitSession` (line 215). Task files are deliberately not watched for
  lifecycle (`handleTask`), to avoid an exit/observe race.
- **Orthogonal flags already exist.** `cleanup` / `archive`, `review: true`,
  `cron:` and `stopped` sit beside the status enum, not inside it
  ([state-machine.md §1, §3, §4](../explanation/state-machine.md)). `idle`
  absorbed the old `done` and `reviewing` statuses: "whether an idle project
  is also being watched for PR review is a property of its DATA". That
  precedent drives the recommendation in [M](#m-state-machine-hooks).
- **Many consumers read status.** `taskgraph.Ready`, `Queued`, `Runnable`, the
  scheduler (`schedule.go`), the reaper, `internal/control` preconditions
  (`RetryTask`, `EditTask`), the TUI, the snapshot (`snapshot.go`) and the API
  all branch on the enums.

## X. External prompts

### X.1 Where prompts live

A **prompt directory** holds template files laid out exactly like
`internal/prompts/templates/`:

```
~/.config/workingman/prompts/
  task.tmpl              # overrides the task agent's prompt
  escalation.tmpl        # overrides the shared snippet everywhere it is included
  security-review.tmpl   # the prompt of a declared kind (K.2)
  partials/              # extra {{define}} blocks, available to every template
    repo-conventions.tmpl
  prompts.yaml           # optional: per-kind reload policy, required-field lint (X.3, X.5)
```

- **Default location:** `~/.config/workingman/prompts`. This sits next to
  `~/.config/workingman/settings.yaml` (`internal/terminal/detect.go`) and
  `.config/workingman/signing` (`internal/gitsign/keys.go`), the existing
  human-owned configuration. Runtime state stays under `~/.workingman/`.
- **Flag and env:** `orch daemon --prompts-dir <dir>` (repeatable) and
  `WORKINGMAN_PROMPTS_DIR` (colon-separated), passed through by `service.sh`.
- **A prompts repo is just a directory.** It can be a git checkout (say
  `~/src/workingman-prompts`, shared by a team) listed as a `--prompts-dir`.
  The daemon never pulls or commits. It reads whatever is checked out and
  records the commit it saw ([X.4](#x4-versioning-and-audit)). Updating
  prompts with `git pull` is a live edit like any other.
- **Not in a project's control dir.** See [X.8](#x8-security): the control
  dir is mounted read-write into planning and wolf sandboxes, and the
  workingman agent edits the roots on request. An agent must not be able to
  rewrite the prompt of the next agent. Per-project overrides are an
  [open question](#q-open-questions).

### X.2 Lookup and override order

Lookup is **per template name**, highest priority first:

1. Each `--prompts-dir`, in the order given (so a personal dir can sit above a
   team prompts repo).
2. The embedded defaults (`go:embed`, unchanged).

A template is replaced as a whole file. Partial overrides work through
`{{define}}` blocks, because every template is parsed into one
`template.Template` set:

- The loader parses the embedded set first. It then parses each override file
  into the same set, which replaces the definition of that name. Partials
  from `partials/` are added last. text/template allows a name to be
  redefined before first execution, and the set is built fresh each time, so
  this is safe ([X.3](#x3-reload-semantics)).
- Overriding `escalation.tmpl` alone changes the snippet in every kind that
  includes it. Overriding `task.tmpl` alone keeps the embedded escalation.
- To make whole-file overrides less necessary, the embedded templates gain a
  few empty hook blocks, for example `{{block "task-extra" .}}{{end}}` before
  the exit instructions. A site can then add guidance (repo conventions, a
  house style) in a partial without forking the whole prompt and drifting
  from upstream fixes.

`orch prompts which <name>` prints the layer each template resolved from
([X.6](#x6-tooling-orch-prompts)).

### X.3 Reload semantics

**Per launch: always.** `Render` already runs on every launch
(`runner.go:927`). The change is that the template set comes from a
`prompts.Store` instead of the package-level `tmpls`:

- The store keeps the parsed set and a fingerprint of its inputs (path, size,
  mtime and sha256 of every file in every layer). Before each render it does a
  cheap stat pass. If any input changed, it rebuilds and validates
  ([X.5](#x5-template-data-contract-and-validation)) the whole set. The stat
  pass is enough: prompt directories hold a few dozen small files, and
  launches happen at most a few times a minute. An fsnotify watch on the prompt
  dirs can trigger the rebuild early, so an operator sees a validation error
  in the audit log when they save the file, not at the next launch.
- **Last known good.** If a rebuild fails validation, the store keeps the
  previous good set and logs `prompt_set_invalid` (file, error). It also sends
  one post-office notification to the operator for each bad fingerprint. Launches
  keep using the last good set. At startup, with no good set yet, a bad
  override layer is skipped (embedded defaults only) and reported the same
  way. `--prompts-strict` turns both cases into launch failures for people who
  would rather block than run an older prompt. The default is lenient,
  because a typo in an override should not block every project.
- **Ephemeral agents keep what they launched with.** Planning, task, commit,
  review, archive and project agents run one turn. Their `.orch/instructions.md`
  is **never rewritten** under a live session, because the agent may re-read
  it mid-turn and should see one consistent version. A retry (`handleTaskFailure`),
  an integration re-run or a restart-driven relaunch is a new launch, so it
  gets the current prompt and records the new version.

**Mid-session: persistent agents.** The workingman agent, Step-Up, the
concierge, sleepy-head and the ACP wolf are long-lived ACP sessions. Each is
`--persistent` (`acpWrapperCommand`), and each reads its `.orch/instructions.md`
from a working dir that is bind-mounted into its sandbox, so the sandbox sees
a rewrite at once. Each kind gets a **reload policy** (defaults in the kind
profile, [K.1](#k1-step-one-built-in-kinds-as-profiles), overridable in
`prompts.yaml`):

| Policy | What the daemon does when the kind's rendered prompt changes | Default for |
|---|---|---|
| `next-launch` | Nothing until the next launch. | All ephemeral kinds. |
| `notify` | Re-render with the session's original `Data` (kept by the daemon, see below), rewrite `.orch/instructions.md` atomically (temp file and rename), then queue one turn into the session: "Your instructions changed (prompt version `a1b2c3` → `d4e5f6`). Re-read .orch/instructions.md and follow the new version from now on." | workingman, step-up, concierge, sleepy-head. |
| `restart` | Close the session at its next idle point (no turn in flight) and launch it again. That gives a clean context but loses the conversation. | Opt-in, for a change that the old context would contradict. |
| `pin` | Never change the prompt under this session. | The wolf (see below). |

- **Delivery uses the existing session-prompt path.** The daemon already
  delivers turns into a live session's `agent.sock` for `session:<id>`
  post-office recipients, with mid-turn queueing and rejection rules
  (`internal/daemon/session_prompt.go`,
  [session-prompts.md](../explanation/session-prompts.md)). The reload turn is
  sent by the daemon itself and is subject to the same "never interrupt a turn"
  rule. If the session is mid-turn, the reload waits for the turn to end.
- **Step-Up and the workingman agent need no extra turn.** The daemon drives
  their turns already (`StepUpPrompt`). The per-turn prompt gains the
  version: "Read .orch/instructions.md (version `d4e5f6`) if you have not read
  that version in this conversation." The re-read happens on the next real turn
  and costs nothing while they are idle.
- **Why the wolf pins.** A wolf is mid-diagnosis of one blocked project and is
  often talking to a human. A changed prompt mid-conversation is more likely to
  confuse that than help it. The next block gets a new wolf with the new prompt.
- **The data has to be kept.** A re-render needs the `Data` the session
  launched with. The runner already writes it as `.orch/context.yaml`. The
  daemon also keeps the `prompts.Data` in memory beside the session it
  tracks. For a session adopted after a restart (`reconcileSessions`), it
  rebuilds the `Data` as a relaunch would. If that is not possible, it falls
  back to `next-launch` and logs `prompt_reload_skipped`.
- **The operator can force it.** `orch prompts reload [--kind k] [--session
  id]` applies a kind's policy now. `--policy restart` overrides the policy for
  one call.

### X.4 Versioning and audit

Every render produces two hashes:

- **`template_version`**: sha256 over the sources of the templates that this
  render could reach. That is the kind's template plus every `{{template}}`
  it calls, found by walking the parse tree, plus the partials. It changes
  only when an edit can affect this kind. The first 12 hex characters are the
  short form shown everywhere.
- **`rendered_sha`**: sha256 of the rendered `instructions.md`.

Each template also records its **source**: `embedded@<orch version>`, or
`<dir>/<file>`. If the dir is a git work tree, the source also carries
`git:<commit>` and a `+dirty` mark when the file differs from `HEAD`.

Where they are recorded:

- **Audit:** `prompt_rendered kind=<k> session=<id> project=<p> task=<t>
  template_version=<v> rendered_sha=<s> sources=<kind:layer,...>`, logged once
  per launch, and `prompt_reloaded session=<id> from=<v1> to=<v2>
  policy=<p>` for mid-session reloads.
- **`.orch/context.yaml`:** a `prompt:` block (`version`, `sources`), so
  the agent, and the wolf inspecting a failed task's workspace, can see what
  it was told.
- **`session.json`:** `prompt_version`, updated on reload, so the snapshot,
  the API and the TUI's session view can show it next to the harness and model
  (`runner.SessionConfig` already carries `Harness` and `Model`).
- **Task file:** `resolved_prompt: <short version>`, written by the daemon at
  dispatch in the same `task.Update` as `status: running` (`markTaskRunning`).
  It goes next to `resolved_model` and `resolved_harness`, so the file shows
  which prompt each attempt ran under.
- **Prompt history:** each new `template_version` stores its sources once
  under `~/.workingman/prompt-history/<version>/` (content-addressed, small,
  never rewritten). Any session can then be traced back to the exact
  template text, even after the override file is edited again or the prompts
  repo is rebased. `orch prompts show <version>` prints it. Garbage
  collection: keep every version that a live task file, session or audit
  window refers to (an [open question](#q-open-questions) for how long).

### X.5 Template data contract and validation

**The contract is `prompts.Data` plus `tmplFuncs`.** An override can read any
field and call any of the six helpers. It cannot add helpers. The contract is
made explicit:

- **`prompts.DataVersion`**, an integer bumped when a field is removed or
  changes meaning. Adding a field is not a bump. Exported overrides carry it in
  a header comment ([X.6](#x6-tooling-orch-prompts)). A layer written for a
  different major version is reported by `orch prompts check`.
- **A generated reference**, `docs/reference/prompt-data.md`, built from the
  field comments the struct already has. It lists the kinds that read each
  field, the helper signatures, the `{{block}}` hook names, and the per-kind
  data each declared kind adds (`Extra`, [K.2](#k2-step-two-declared-kinds)).

**Validation, run on every rebuild of the set ([X.3](#x3-reload-semantics)):**

1. **Parse.** Every file in every layer must parse with the shared
   `FuncMap`. A call to an unknown function is a parse error.
2. **Execute against fixtures.** Each kind template is executed against the
   per-kind fixture `Data` values the tests use. These cover the first plan,
   a re-plan, intake, a retry, an integration re-run and a sandboxed wolf.
   The `prompts_test.go` and golden cases become exported fixtures in
   `prompts/fixtures.go`. text/template already fails on an unknown field of a
   struct. Running every branch-relevant fixture catches `{{.TaksPath}}`
   typos in branches a single render would miss. Templates execute with
   `Option("missingkey=error")` for map data (`Extra`).
3. **Lint for contract fields (warn by default).** Some fields are how the
   daemon and an agent agree on the protocol. A task prompt that never names
   `.TaskPath` cannot tell the agent where to write `status: success`. A
   commit prompt without `.TaskBranch` cannot integrate a worktree task. Each
   kind profile lists its **required references**. The loader walks the parse
   tree and warns (`prompt_contract_warning`) when a required field is
   unreachable. `prompts.yaml` can make a warning an error, or silence it for
   a deliberate rewrite.
4. **Size limit.** A rendered prompt over a limit (say 64 KiB) is a warning.
   A runaway `range` or a pasted log should be visible.

Validation does not try to check *meaning*. An override that tells the task
agent to commit itself will load. The daemon's invariant checks (for example
`afterTaskSession` blocking a task that ends at `committed`) still catch the
consequences. Those checks are the real contract, and they stay in Go
([M.4](#m4-invariants-a-hook-must-keep)).

### X.6 Tooling: `orch prompts`

| Command | What it does |
|---|---|
| `orch prompts export [--dir d] [name...]` | Writes the embedded templates (all, or the named ones) into the prompt dir as a starting point. Each file gets a header comment, `{{/* workingman-prompt based-on=<embedded version> data-version=<n> */}}`. Refuses to overwrite. |
| `orch prompts check [--dir d]` | Runs [X.5](#x5-template-data-contract-and-validation) validation offline and exits non-zero on errors. Usable in a prompts repo's own CI. |
| `orch prompts which [name]` | Shows the layer and version each template resolves to. |
| `orch prompts diff [name]` | Diffs an override against the embedded default. With the `based-on` header it also reports "embedded changed since you exported", which is a three-way view showing upstream fixes you have not taken. |
| `orch prompts render <kind> [--fixture f \| --task path]` | Renders a kind with a fixture, or with the `Data` a real launch for that task would get, without launching anything. |
| `orch prompts show <version>` | Prints a historical version from the prompt history. |
| `orch prompts reload [--kind k] [--session id] [--policy p]` | Applies the reload policy now ([X.3](#x3-reload-semantics)). |

The commands talk to a running daemon through the existing API where they
need live state (`which`, `reload`). `export`, `check`, `diff`, `render` with
a fixture, and `show` work offline.

### X.7 How tests keep working

- **The embedded set stays the test subject.** `prompts.Render` keeps its
  signature and renders from a package default store that holds **only the
  embedded layer**. The daemon builds its own store with its `--prompts-dir`
  layers and hands it to the runner (`Runner.Prompts`). No test reads
  `~/.config` or `WORKINGMAN_PROMPTS_DIR`: the env var is read only in
  `cmd/orch` flag parsing, never in `internal/prompts`. A test helper fails the
  test if a store with a non-temp layer is built under `go test`.
- **The existing substring and golden tests are unchanged.** They still pin
  the shipped defaults, which is what `docs/reference/agents.md` documents.
- **New tests cover the loader:** layer order; per-name replacement;
  partials and `{{block}}` hooks; last known good after a bad edit; startup
  with a bad layer (lenient and strict); fingerprint-driven rebuild; version
  hashing (stable across runs, changes only for reachable templates); git
  source detection; the contract lint.
- **Every embedded template passes `orch prompts check`.** This is a unit test
  that runs the validator on the embedded set with every fixture. A template
  edit that breaks a fixture branch fails CI, not a user's next launch.
- **Runner and daemon tests inject a store.** `testhelpers_test.go` gets a
  `promptsStore(t, files map[string]string)` helper. Reload tests use the
  existing fake ACP session plumbing in `session_prompt_test.go`.

### X.8 Security

A prompt is privilege: it decides what an agent does with its mounts, tokens
and network routes. So:

- **Prompt directories are never mounted into a sandbox.** No agent can write
  its own prompt or another agent's prompt. That is the reason for keeping them
  out of the control dir. The planning agent, the wolf and the workingman agent
  can all write under the orch roots.
- **The rendered `instructions.md` is in the agent's working dir**, as today,
  so an agent can overwrite its *own* copy. That changes nothing: it is the
  same agent. The daemon always re-renders from the store and never reads
  `instructions.md` back as input. The API's session view reads it only for
  display (`api_sessions.go:508`).
- **The workingman agent does not edit prompts in phase 1.** A later
  "propose a prompt change" flow could have it write a candidate to a
  staging dir that a human promotes with `orch prompts promote`. That is an
  [open question](#q-open-questions).
- **Audit is the backstop.** Every launch records the version and source, so
  an unexpected behaviour can be traced to the exact text.

## I. New agent images

### I.1 The harness registry

Replace the `resolveHarness` switch with a registry. The built-in entries are
derived from today's flags, so nothing changes unless a file adds entries:

```yaml
# ~/.config/workingman/harnesses.yaml
harnesses:
  - name: claude-acp-java
    agent: claude                 # acpwrapper.Agent: claude | codex
    image: ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21
    kit: none                     # none | inherit (the daemon's --acp-kit) | <ref>
    description: >
      Claude Code with JDK 21, Maven and Gradle. Use for Java/Kotlin repos.
    tools: [java, mvn, gradle]
  - name: claude-acp-node
    agent: claude
    image: ghcr.io/acme/claude-code-acp-node:0.90.0-node24
    description: Claude Code with Node 24, pnpm and yarn.
    tools: [node, pnpm, yarn]
```

- **Built-ins.** `claude-acp` is `{agent: claude, image: --acp-image, kit:
  --acp-kit, role_hook: true}` and `codex-acp` is `{agent: codex, image:
  --codex-image}`, exactly as `resolveHarness` builds them today. A file may
  not redefine a built-in name.
- **`agent` stays a closed set.** A new tool chain is a new *image* for an
  existing agent (claude or codex), not a new agent. A third agent (another
  ACP client) needs an `agentSpec` in `internal/acpwrapper/agent.go`
  (entrypoint, env, model env, preflight CLI). That is a code change on
  purpose, because the preflight and the okta-gateway check depend on it.
- **`kit`.** The default for a file entry is `none`. A kit's install step
  rewrites `claude-acp-client` ([sandbox-image.md](../how-to/sandbox-image.md)),
  which would undo a derived image's entrypoint if the kit is older.
- **`role_hook`** defaults from the agent (true for both today).
- **Load and validate** like prompts: read at startup and re-read on change
  (stat fingerprint), keep the last good registry, and log
  `harness_registry_invalid`. Names must be kebab-case and unique.
- **`HarnessNames` becomes `Registry.Names()`.** The concierge's
  `choices.json` then lists every harness with its `description` and `tools`.
  No concierge code changes beyond that, because `concierge.tmpl` already
  tells it to read the list from `choices.json`.

### I.2 How a project, task or kind picks a harness

Precedence, first match wins:

1. **Task `harness:`**: unchanged, as written by the planner, the wolf or a
   human. The commit agent keeps inheriting it, so `verify:` runs on the same
   tool chain.
2. **Project `harness:`** (new, in `project.yaml`): the default for that
   project's task and commit agents, for example `harness: claude-acp-java`
   for a Java monorepo. Planning and the wolf also use it when they read
   source (they mount the wsp worktree), so they can run `mvn -q dependency:tree`
   while they plan or diagnose. That is opt-in per kind: the profile field
   `harness_from_project: true` ([K.1](#k1-step-one-built-in-kinds-as-profiles)).
3. **Kind profile `harness:`**: for a declared kind that always needs a
   specific image (a `security-review` kind with scanners baked in).
4. **The daemon default** (`claude-acp`).

Persistent daemon-owned agents (workingman, Step-Up, concierge, sleepy-head)
ignore 1 and 2, because they have no project.

**The planner picks per task.** `planning.tmpl:358` stops saying "the only one
available today". Instead `prompts.Data` gains `Harnesses []HarnessInfo`
(name, description, tools) and `ProjectHarness`. The prompt then says: leave
`harness:` out to use the project default; set it only when a task needs a
different tool chain, choosing from this list. A multi-repo project (Go
service plus a Node front end) can then run each task in the right image.

**Validated before launch, not at launch.** Today an unknown harness "fails
the launch" (`task.go:271`), which blocks the project through
`launchTaskAgent`'s error path. Instead:

- `taskgraph.Load` checks `harness:` against the registry and reports an
  unknown name as a per-task warning. `loadTaskGraph` blocks the project with
  a clear reason before any worktree is cut.
- `control.EditTask` and the API's task patch accept `harness` and refuse an
  unknown name with `ErrInvalid`.
- A project `harness:` naming an unknown harness blocks the project at
  planning with that reason.

**Recorded as today.** `resolved_harness` already records the image a sandbox
was created from. The new fields are display only: the snapshot's
`acp_image` becomes a list of registry entries with their images.

### I.3 Building and publishing images

workingman should **not** build images. It consumes them as it consumes
`--acp-image` today. What it provides is a documented contract and a check:

- **Derive from the ACP base image.** A tool chain image is
  `FROM slimslenderslacks/claude-code-acp:<IMAGE_VERSION>` plus the tool
  chain. Because it inherits `claude-acp-client`, the `claude` shim and the
  okta-gateway registration, every workingman preflight keeps working. A new
  how-to, `docs/how-to/toolchain-image.md`, gives the Dockerfile pattern
  (install as root, return to the sandbox user, keep `PATH` changes in
  `/etc/profile.d` so `sbx exec` sees them). It also covers proxy and CA
  concerns (the image must not bake a CA, see
  [custom-ca.md](../how-to/custom-ca.md)), and tagging:
  `<base IMAGE_VERSION>-<toolchain>`, so a base bump is visible in the tag.
- **Publish anywhere `sbx create -t` can pull from** (Docker Hub, GHCR, a
  private registry the sandbox runtime can reach). Sandboxes are created with
  `--pull missing` ([Loading the image](../explanation/mcp-gateway.md#loading-the-image)),
  so a rebuilt image **must get a new tag**. Re-pushing a tag leaves old
  sandboxes and caches on the old image. The registry check warns about
  mutable tags such as `latest`.
- **A sample set in acp-kit, not here.** If there should be shared
  Java/Node/Python images, acp-kit is the right home, because it already owns
  the base image and its `IMAGE_VERSION`. That is an
  [open question](#q-open-questions) for that repo.

### I.4 Prewarm, checks and recreation

- **Prewarm every registry image.** `--prewarm-image` (`daemon_flags.go:78`)
  pulls `--acp-image` today. It would pull each registry image that
  `sbx template ls` does not list, in the background, one at a time. An
  entry with `prewarm: false` (a large image) opts out.
- **`orch harness check <name>`.** Creates a throwaway sandbox from the entry
  and runs the same preflights acp-wrapper runs: the entrypoint exists, the
  okta-gateway registration works (`--require-okta-gateway` logic), the
  declared `tools` resolve on `PATH`, and the extra-CA trust works when
  configured. It reports and removes the sandbox. `orch harness ls` lists
  entries, images, prewarm state and last check.
- **Recreation already works.** A reused sandbox whose `harnessRecord` image
  differs from the requested one is recreated (`internal/acpwrapper/harness.go`).
  A task that moves to another harness between attempts gets a fresh sandbox.
  Its worktree is a bind mount, so no work is lost.

## K. New agent kinds

### K.1 Step one: built-in kinds as profiles

Before anything can be declared in a file, the per-kind data from
[S.3](#s3-agent-kinds) moves into one table in Go, with no behaviour change:

```go
// internal/agent/profile.go
type Profile struct {
    Name        string       // "task"; also the template name and session.json kind
    Interactive bool         // Kind.Interactive today
    Persistent  bool         // --persistent (workingman, step-up, concierge, sleepy-head, ACP wolf)
    Workdir     WorkdirShape // ControlDir | SharedWorkspace | TaskWorktree | Scratch
    Mounts      MountSet     // + OrchDir, + SourceWorktree, + ReadOnlyObserve, + BackupRoot ...
    Sandbox     string       // name pattern: "{stream}-{task}-commit", "workingman-agent", ...
    MCP         MCPProfile   // default servers, dynamic, post-office (EscalationKinds), require okta-gateway
    EndOn       EndConditions // exit-when-empty | idle-timeout | unblock-grace
    Signing     SigningScope // which repos pick signing keys (signingRepos)
    Harness     HarnessPolicy // fixed | from-task | from-project (I.2)
    Reload      ReloadPolicy // X.3
    Requires    []string     // contract fields for the prompt lint (X.5)
    Done        []string     // statuses that are "terminal for its stage" (reaper)
}
```

- `runner.go`'s per-kind blocks then read the profile: the session name and
  `Persistent` in `startConfigured`, `SandboxNameFor`, `sandboxWorkspaces`,
  `MCPGatewayDynamic`, `EscalationKinds`, `acpGateway`, the end conditions in
  `acpWrapperCommand` and `signingRepos`. So does `reaper.go`'s stage check.
  Each refactor is pinned by the existing runner tests (argv and mount
  assertions) before and after.
- `agent.Kind` stays as the in-code handle for the built-ins. `Kind.Profile()`
  returns the entry. New built-ins still append to the iota.
- What does **not** move into the profile: when a kind is launched and what
  its end callback decides. `launchPlanningAgent`, `afterTaskSession`,
  `afterCommitSession`, `launchWolfAgent` and the review poll stay Go. They are
  the state machine.

This step is worth doing on its own. Adding a built-in kind today means
touching about 15 functions in the runner. With profiles it is one table
entry, one template, one launch function and one end callback.

### K.2 Step two: declared kinds

A **declared kind** is a profile plus a prompt, loaded from a file. It is
limited to shapes the daemon already knows how to run safely:

```yaml
# ~/.config/workingman/agents/security-review.yaml
name: security-review
shape: task-gate              # task-gate | project-hook (M.2); helper is later
description: Review the task's diff for secrets, injection and unsafe deps.
prompt: security-review       # template name, looked up like any prompt (X.2)
harness: claude-acp-scanners  # optional (I.2)
workdir: task-worktree        # must be one the shape allows
access: read-only             # read-only | read-write (task worktree only)
mcp:
  servers: [post-office]
  dynamic: false
timeout: 15m
extra:                        # free-form data the template sees as .Extra
  severity_threshold: medium
```

- **Shapes fix the dangerous parts.** A `task-gate` runs on one task's
  worktree, in its own sandbox named `{stream}-{task}-{kind}`, with the orch
  dir mounted for writing its result, and with no route to `github.com` (like
  the commit agent). A `project-hook` runs in the control dir with the source
  worktree mounted read-only, like planning. A declared kind cannot ask for
  the observe mounts (snapshot, audit, sessions), the roots, the backup root,
  the step-up or concierge dirs, or `--persistent`. Those stay built-in only.
  A file asking for them fails validation.
- **Prompt data.** A declared kind's template receives the same `prompts.Data`
  as the built-in kind whose shape it borrows (a `task-gate` sees the task
  fields, `TaskWorktree`, `TaskBranch` and `TaskBase`) plus `.Extra` from the
  file. Its contract fields come from the shape. A gate must reference
  `.GateResultPath` ([M.3](#m3-the-task-gate-in-detail)).
- **Registered by the same loader** as prompts and harnesses: watched, last
  known good, logged with `agent_registry_invalid`. A kind referenced by a
  pipeline ([M.2](#m2-recommended-named-hook-points)) but missing or invalid
  blocks the project with that reason. It is never silently skipped, because a
  silently skipped security gate is worse than a blocked project.
- **Interactive helpers are later.** A persistent, human-driven helper like
  the concierge needs its own request directory, its own executor and its own
  summon path (`internal/daemon/concierge.go`). That is not data. Making it
  declarable is deferred ([Q](#q-open-questions)).

### K.3 Identity, sessions and restart adoption

- **Kinds are identified by name.** `session.json` already stores the kind as
  a string, and `agent.ParseKind` maps it back (`agent.go:104`). For declared
  kinds, `ParseKind` falls back to the registry and returns a dynamic kind
  (`agent.Kind` gains a string-keyed form, or the daemon carries
  `agent.Profile` where it carries `Kind` today).
- **A declared kind may not shadow a built-in name**, and it may not use a
  reserved sandbox suffix (`-commit`, `-wolf`, `-review`, `-archive`,
  `-project`).
- **Restart adoption.** `reconcileSessions` (`reconcile.go:55`) gets one
  generic branch for each shape. A live `task-gate` session is adopted and
  given the gate's end callback ([M.3](#m3-the-task-gate-in-detail)), keyed by
  `taskSessionKey(...) + "#" + kind`. A session whose kind is no longer
  registered is adopted as "unknown". It is allowed to finish and is then
  treated as a failed gate run.
- **Post-office identity.** A declared kind sends as agent `<name>`.
  `MaySendSessionPrompt` (`postoffice/session.go:142`) already takes an
  `extra` allowlist, so declared kinds get no session-prompt rights unless
  that list is configured to include them.

## M. State machine hooks

### M.1 Options

| Option | What it means | Verdict |
|---|---|---|
| **New statuses** | For example a task status `reviewing` between `success` and `committed`, or a project status `verifying`. | **No.** `Status.UnmarshalYAML` rejects unknown values (`task.go:160`, `status.go:65`), and every consumer in [S.4](#s4-the-status-machines) switches on the enums. A declared status would have to be understood by `taskgraph.Ready` and `Queued`, the scheduler's in-flight count, the reaper, `control` preconditions, the TUI, the snapshot schema and the planner and wolf prompts. `idle` replaced `done` and `reviewing` precisely to get state *out* of the enum. |
| **Configurable pipeline (DSL)** | `project.yaml` (or a global file) declares states and transitions, and the daemon interprets them. | **Not now.** The transitions carry invariants that live in Go and are subtle: only the commit agent integrates, only the daemon pushes, the retry budget, the dispatch-time `running` write, restart adoption, the reaper's stage completion, `stopped` and `cleanup` overriding everything. A DSL would have to express all of them, or quietly allow breaking them. |
| **Named hook points** | A fixed set of places in the existing machine where declared kinds may run. Their outcome maps onto transitions that already exist. Progress is recorded in **data on the task or project file**, not in the status. | **Recommended** ([M.2](#m2-recommended-named-hook-points)). This follows the `idle` + `review: true` precedent. |

### M.2 Recommended: named hook points

A project opts in with a `pipeline:` block. A global default can live in
`~/.config/workingman/pipeline.yaml`. The project block replaces it, and
`pipeline: {}` turns hooks off for one project.

```yaml
# project.yaml
pipeline:
  task_gates:            # after a task agent reports success, before the commit queue
    - security-review
    - test-coverage
  after_plan:            # after planning writes tasks, before the first dispatch
    - plan-critic
```

| Hook | Shape | Runs when | Outcomes and the existing transition each maps to |
|---|---|---|---|
| `task_gates` | `task-gate` | `afterTaskSession` sees `success`. Gates run in order, one at a time per task, before the task joins the commit queue. | **pass**: next gate, then the commit queue. **fail**: the same path as a failed integration (`Integration` report, I4). The task goes back to `ready` with the gate's findings in `failure_reason` and one attempt spent. **block**: the project blocks with the gate's reason, and the wolf takes it. |
| `after_plan` | `project-hook` | `afterPlanningSession` saw a productive plan (`working`), before `dispatchNextTask`. | **pass**: dispatch. **revise**: the planner is relaunched with the critique (as `ProjectChanges`-style input). Bounded by `backoffPlanning`'s retry count. **block**: the project blocks. |
| `after_integrate` | `project-hook` | Later. After `afterCommitSession` stamps `committed`. | Informational only (a release-notes or docs agent). It cannot fail the task, because the work is already on the branch. |
| `before_idle` | `project-hook` | Later. When `AllCommitted()`, before `transitionProjectComplete`. | **pass**: idle. **fail**: new ready tasks, the same as the review agent's "turn feedback into tasks". |

The review agent is already an informal hook of this kind (idle and
watching, on a poll, turning PR signals into tasks). `before_idle` generalises
it, but the review agent itself stays built-in.

### M.3 The task gate in detail

This is the hook with the most value (verification before integration) and
the most risk, so here it is in full:

- **State lives on the task file**, in a new daemon-written block. The
  status stays `success` throughout:

  ```yaml
  status: success
  gates:
    - kind: security-review
      result: pass          # pending | running | pass | fail | block
      prompt: d4e5f6a1b2c3  # template_version it ran with (X.4)
      at: 2026-12-22T10:04:00Z
    - kind: test-coverage
      result: running
  ```

- **`taskgraph.Queued` admits a `success` task only when its gates are all
  `pass`.** The commit queue therefore stays FIFO by `succeeded_at` among
  gated-through tasks. A task held at a gate does not block the queue head.
  This is the one change to a shared consumer, and it is a filter, not a new
  status.
- **Concurrency.** A gate run holds the task's parallelism token
  (`releaseToken` happens when the last gate ends, not at task end), so
  `max_parallel_tasks` still bounds the number of sandboxes. It counts as "in
  flight" exactly as a `success` task waiting for the queue does today.
- **The result is written to a result file** (`.GateResultPath`, under the
  orch dir), not to the task file. The daemon reads it in the gate's end
  callback and writes `gates:` itself. This keeps the rule that agents don't
  write fields the daemon owns, and a gate cannot flip `status`. A gate whose
  session ends with no result file is a **fail**, the same as a task agent
  that ends at `running`.
- **Retries.** A gate fail sends the task back to `ready`, with the findings
  in `failure_reason` and in the task prompt (a new `GateFindings` field,
  rendered like `Integration`). That spends an attempt against
  `task.MaxAttempts`. A gate that fails because its own sandbox broke
  (`waitErr != nil`) does not spend the task's attempt. It retries the gate
  once, then blocks. On re-run, `gates:` resets to `pending`.
- **Restart.** A `gates:` entry at `running` with no adopted session is
  reset to `pending` by `releaseOrphanedTasks`'s sibling. Gates are idempotent
  reviewers, so they are re-run.
- **`stopped` and `cleanup`** kill gate sessions like any other. The entry
  goes back to `pending`.
- **Reaper.** The gate's `Done` condition is "the result file exists". Past
  `sessionDoneGrace` the session is force-closed, as for task agents.
- **The wolf and the planner learn about gates.** The wolf's prompt lists the
  gate results of failed and blocked tasks. The planner's prompt lists the
  configured gates so it can size tasks for them. The TUI and snapshot show
  `gates:` next to the task.

### M.4 Invariants a hook must keep

Any hook, now or later, must keep these:

1. Only the commit agent integrates and only the daemon pushes
   ([state-machine.md, push tasks](../explanation/state-machine.md#push-tasks-the-daemon-publishes)).
   No hook shape gets a `github.com` route or write access to the shared
   workspace.
2. Task lifecycle is decided in session-end callbacks, never on fsnotify of
   task files (`handleTask` stays observation-only).
3. The daemon writes `running` at dispatch, and every path that frees a task
   without a judging callback releases it (`releaseRunningTask`).
4. Every agent-reported outcome has a defined "agent ended without one" case
   that maps to failure.
5. `stopped` and `cleanup` pre-empt every hook.
6. The retry budget is the task's. Hooks don't get a second, hidden one,
   except the one infrastructure retry for a gate described in
   [M.3](#m3-the-task-gate-in-detail).
7. A restart either adopts a hook session with its callback or resets the
   hook's state so it re-runs.

## A. Alternatives considered

- **Keep `go:embed` and hot-restart the daemon after a rebuild.** A restart
  already adopts live sessions (`reconcileSessions`). But it still needs a Go
  toolchain and a rebuild for a wording change. It cannot update a persistent
  session's prompt. It fails the live-update requirement.
- **Prompts per project, in the control dir.** This is convenient and fits
  "files are the source of truth". It is rejected for phase 1 because the
  control dir is writable from inside the planning, wolf and workingman
  sandboxes ([X.8](#x8-security)): an agent could rewrite the next agent's
  prompt. A per-project *selection* of a named prompt set from the prompt dir
  (`prompts: java-house-style`) gets most of the value without that hole
  ([Q](#q-open-questions)).
- **Agents fetch their prompt at run time** (a prompts MCP server, or a
  mounted prompts dir the agent reads). This gives live updates mid turn for
  free. It is rejected because the agent decides when and whether to read, so
  there is no reliable record of which version it followed. Rendering also
  needs daemon-side data (`InFlightTasks`, `UnintegratedTasks`,
  `BehindProjects`) that the agent cannot compute.
- **Claude skills or `CLAUDE.md` as the carrier.** `setup.Apply` already
  installs skills (`Plan.Skills`), and a site could put guidance there. That
  fits additive guidance (house style, repo conventions) and should be
  documented as such. It is not a replacement: the kind prompt carries the
  protocol (which file to write, which status to set), and skills are not
  versioned or audited per launch.
- **A different template engine** (Go plugins, Lua, CUE). This is rejected.
  text/template is what the embedded prompts use, an override is then a copy
  and edit, and no new dependency is needed.
- **Tool chains installed at sandbox start** (mise, asdf, Nix, a
  `devcontainer.json` feature list). This needs no image builds, and per-repo
  config could drive it. But it adds minutes to every launch, needs network
  routes to package mirrors from every sandbox (a Step-Up request each time),
  and is not reproducible. It is worth supporting later as a registry entry
  with `setup:` commands for small additions. It is not the primary mechanism.
- **One fat image with every tool chain.** This is the simplest option. But it
  is slow to pull, every sandbox pays for every tool chain, and one tool
  chain's update forces a rebuild of all of them.
- **New statuses or a pipeline DSL.** See [M.1](#m1-options).

## R. Risks

| Risk | Mitigation |
|---|---|
| A live prompt edit breaks every project at once. | Validation on load with last known good; `orch prompts check` before saving (and in the prompts repo's CI); the fixture renders; the contract lint; the audit trail to find what changed. |
| Overrides drift from upstream fixes (a fix in the embedded `task.tmpl` never reaches a forked override). | The `based-on` header and `orch prompts diff`; `{{block}}` hooks so most sites never fork a whole template; the startup log lists active overrides. |
| `docs/reference/agents.md` and the docs describe behaviour an override changed. | The docs describe the defaults and say so. The snapshot and TUI show "custom prompt" on sessions not running an embedded version. |
| A mid-session reload confuses a persistent agent. | Reload only between turns; an explicit version in the reload turn; `pin` for the wolf; `restart` available. |
| Prompt injection through a writable prompt location. | Prompt dirs are never mounted into sandboxes, and there is no per-project override layer ([X.8](#x8-security)). |
| A tool chain image breaks the ACP entrypoint or okta-gateway. | Derive from the base image; `orch harness check`; the existing acp-wrapper preflights; `kit: none` by default. |
| Mutable image tags leave sandboxes on stale images. | Registry warning; tag convention; the `harnessRecord` image check already recreates mismatched sandboxes. |
| Gates add latency and sandboxes to every task. | Opt-in per project; one gate at a time per task within the task's token; `max_parallel_tasks` still bounds the total. |
| A gate's fail/retry loop burns the attempt budget on a flaky gate. | The infrastructure failure retry does not spend attempts; findings reach the task agent's prompt, so a retry can address them; the wolf sees gate history. |
| The profile refactor regresses a built-in kind. | It is done first with no behaviour change, pinned by the existing runner argv and mount tests, one kind per change. |

## Q. Open questions

1. **Per-project prompts.** Should a project be able to *select* a named prompt
   set (`prompts: <set>` resolving to `<prompts-dir>/sets/<set>/`), and is
   that enough? Or is a real per-project override needed, which would need a
   location outside every agent-writable mount?
2. **Who may edit prompts?** Only humans on the host, or can the workingman
   agent propose changes into a staging dir for `orch prompts promote`?
3. **Prompt history retention.** Keep every version forever (it is small), or
   prune versions no live task, session or archived project refers to after N
   days?
4. **Should the opening prompt and `StepUpPrompt` become templates too?**
   They are short protocol pointers. Externalising them adds risk (an
   override that drops "Read .orch/instructions.md" breaks every agent) for
   little gain. The proposal keeps them in Go, with the reload version added
   to `StepUpPrompt`.
5. **Do mid-session reloads need the agent to confirm?** For example, a reply
   echoing the version it now follows, recorded in `session.json`. Without
   that, `prompt_version` records what was *sent*, not what the agent read.
6. **Shared tool chain images:** should a Java/Node/Python set live in
   acp-kit next to the base image, and who maintains it?
7. **Project `harness:` for planning and the wolf.** Should they follow the
   project's harness by default, or only when asked? Planning in a 2 GB JDK
   image is slower to start.
8. **Declared interactive helpers.** Is there demand for a declarable
   concierge-like helper? It would need a generic request/result directory
   protocol and executor.
9. **Gate access.** Can a `task-gate` ever be read-write, for example a
   formatter or a test-writer that commits to the task branch? If so, its
   changes have to land before `base:` is re-stamped and before the commit
   agent's diff. That interacts with `restampBase` and the integration report.
10. **Global pipeline default.** Is a global `pipeline.yaml` wanted, or should
    hooks be strictly per project to keep surprises local?

## P. Phased implementation plan

Each phase can ship on its own and leaves the system working.

### P.0 Groundwork: prompt store and versions (no user-visible change)

- `internal/prompts`: a `Store` type (layers, fingerprint, build, validate,
  last known good) with the embedded layer only. `Render` uses a package
  default store. Version hashing over reachable templates. Exported fixtures
  (`fixtures.go`) and the "every embedded template validates" test.
- `internal/runner`: `Runner.Prompts` (defaults to the package store).
  `context.yaml` gets a `prompt:` block.
- `internal/daemon`: the `prompt_rendered` audit event; `resolved_prompt` in
  `markTaskRunning`; `prompt_version` in `session.json` (`internal/session`).
- Docs: `docs/reference/prompt-data.md` (generated).

### P.1 External prompts, reloaded per launch

- `cmd/orch`: `--prompts-dir` (repeatable), `WORKINGMAN_PROMPTS_DIR`,
  `--prompts-strict`; `service.sh` passes them through.
- `internal/prompts`: directory layers, `partials/`, `{{block}}` hooks added
  to the embedded templates, the contract lint, `prompts.yaml`.
- `cmd/orch prompts`: `export`, `check`, `which`, `diff`, `render`, `show`.
- Prompt history store under `~/.workingman/prompt-history/`.
- Notifications for `prompt_set_invalid`.
- Docs: a how-to, `docs/how-to/custom-prompts.md`, and a note in `docs/reference/agents.md`
  that it describes the defaults.

### P.2 Mid-session reload for persistent agents

- Reload policies on the built-in kinds (a small table until P.4 lands).
- The daemon keeps each persistent session's `prompts.Data`. On a version
  change it rewrites `instructions.md` and queues the reload turn through the
  session-prompt delivery code. `StepUpPrompt` and the workingman driver carry
  the version.
- `orch prompts reload`. Audit `prompt_reloaded`. Snapshot and TUI show the
  version.

### P.3 Harness registry

- `internal/runner`: a `Registry` in place of the `resolveHarness` switch;
  built-ins from flags; `harnesses.yaml` with last known good.
- `project.yaml` `harness:`; the precedence in [I.2](#i2-how-a-project-task-or-kind-picks-a-harness);
  validation in `taskgraph.Load`, `control.EditTask` and the API.
- The planning prompt gets `Harnesses` and `ProjectHarness`; `choices.json`
  lists registry entries.
- Prewarm all entries; `orch harness ls|check`.
- Docs: `docs/how-to/toolchain-image.md`; `project-yaml.md`'s `harness:` row.

### P.4 Kind profiles (refactor, no behaviour change)

- `internal/agent/profile.go`, with the runner's per-kind branches, the
  reaper's stage check and `EscalationKinds` reading it, one kind per commit,
  each pinned by existing tests.

### P.5 Declared kinds and task gates

- The `agents/*.yaml` loader with the `task-gate` shape; dynamic kinds in
  `ParseKind` and `reconcileSessions`.
- `pipeline.task_gates`; the `gates:` task-file block; the `taskgraph.Queued`
  filter; the gate launch and end callback; `GateFindings` in the task
  prompt; wolf and planner prompt updates; TUI and snapshot fields.
- Docs: `state-machine.md` gains a gates section; a how-to for writing a gate.

### P.6 Project hooks and later work

- `after_plan` with the `project-hook` shape; then `before_idle` and
  `after_integrate`.
- Revisit the open questions: per-project prompt sets, declared interactive
  helpers, and registry entries with `setup:` commands.

| Phase | User-visible result | Main packages |
|---|---|---|
| P.0 | Prompt version in audit, task file, session and snapshot | prompts, runner, daemon, session |
| P.1 | Edit `~/.config/workingman/prompts/*.tmpl`; next launch uses it | prompts, cmd/orch |
| P.2 | Persistent agents pick up edits without a restart | daemon, prompts |
| P.3 | Java/Node/Python images per project or task | runner, project, task, taskgraph, control, daemon (concierge) |
| P.4 | None (refactor) | agent, runner, daemon |
| P.5 | Declared gate agents between success and integration | agent, daemon, task, taskgraph, prompts, tui |
| P.6 | Plan critics and pre-idle hooks | daemon, prompts |

## References

- [state-machine.md](../explanation/state-machine.md): the project and task
  status machines this proposal hooks into.
- [parallel-task-worktrees.md](../explanation/parallel-task-worktrees.md):
  task worktrees, the commit queue and integration reports (I4), which the
  gate failure path reuses.
- [session-prompts.md](../explanation/session-prompts.md): delivering turns
  into live sessions, used for mid-session reloads.
- [sandbox-image.md](../how-to/sandbox-image.md) and
  [mcp-gateway.md](../explanation/mcp-gateway.md): the ACP image, the kit and
  the okta-gateway contract that tool chain images must keep.
- [concierge.md](../research/concierge.md): `choices.json` and harness
  choice for interactive sandboxes.
- [project-yaml.md](../reference/project-yaml.md): today's task `model:` and
  `harness:` fields.
- [agents.md](../reference/agents.md): what each built-in kind's prompt asks for.
- [workingman-gui.md](workingman-gui.md): the API that `orch prompts which` and
  `reload` would use, and where prompt versions would surface in a GUI.
