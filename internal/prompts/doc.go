// Package prompts renders the per-kind instruction text that orch writes to
// .orch/instructions.md for a newly launched agent.
//
// Role: daemon
//
// Each agent gets two files in its working directory:
//
//  1. .orch/context.yaml — structured data (paths, branch, current task, ...),
//     written by internal/setup.
//  2. .orch/instructions.md — rendered here from prompts/<kind>.tmpl
//     (the top-level prompts/ package of the repo).
//
// The initial message piped to claude is short and just points it at those two
// files. So the templates hold the role-specific behavior (what to do, which
// files to touch, when to exit), and context.yaml holds the role-specific data.
//
// The default templates live in the top-level prompts/ directory, a one-file
// package that embeds them with go:embed as defaults.FS. A [Store] holds the
// parsed set built from a list of layers (today only the embedded one,
// [EmbeddedLayer]); before each render it stats its inputs and rebuilds and
// validates the set when one changed, keeping the last good set if the
// rebuild fails (docs/proposals/agent-extensibility.md X.3). Validation
// executes every kind template against every [Fixture] of its kind. [Render]
// and [Schedulable] use [DefaultStore], built from the embedded layer at init,
// so a bad default template panics at startup, not at launch time. There is one template per [agent.Kind], named after
// [agent.Kind.String]. Templates can call a few helpers, most importantly
// nameBudget (sbx.NameBudget), which gives the task-name length limit for a
// work stream so that prompts never hardcode it.
//
// The ephemeral agents (project, planning, task, commit, wolf, review and
// archive) also include one shared snippet, the "escalation" template defined
// in prompts/escalation.tmpl via {{template "escalation" .}}. It tells them
// to report trouble they cannot resolve to the human operator through the
// post-office MCP server (what they were doing, what failed, what they tried)
// rather than fail silently. The interactive helpers (workingman, sleepy-head,
// step-up, concierge) do not include it.
//
// Each kind template also has one empty hook block, {{block "<kind>-extra" .}}
// (for the task agent, just before its exit instructions). A partial that
// defines the block adds site guidance there; undefined, it renders nothing,
// so the default prompts are unchanged. [HookNames] lists them.
//
// One template is not an agent kind's instructions: prompts/schedulable.tmpl,
// rendered by [Schedulable], is the system prompt a schedulable concierge
// sandbox's claude is started with (`--append-system-prompt`,
// docs/explanation/schedulable-sandboxes.md §5.3).
//
// # Key types
//
//   - [Data] — the template input shared by every kind. Each template uses
//     only the fields that apply to its role; the field comments say which
//     kind reads each one.
//   - [Render] — renders the template for a Kind, or returns an error when the
//     Kind has none.
//   - [Store] and [Rendered] — [Store.Render] also returns the render's
//     template_version (sha256 over the sources of the templates it can
//     reach), rendered_sha and per-template sources (docs/proposals/agent-extensibility.md X.4).
//   - [Fixtures] — the per-kind Data values the tests and validation render.
//
// # Collaborators
//
// Uses internal/agent for Kind and internal/sbx for the sandbox-name budget.
// Used only by internal/runner, which fills a Data from its Plan and passes the
// rendered text to setup.Apply. The behavior each template asks for is described
// in docs/reference/agents.md.
package prompts
