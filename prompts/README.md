# Default prompts

These are the default prompt templates that `orch` ships with: one
`<kind>.tmpl` per agent kind, plus the shared `escalation.tmpl` snippet and
`schedulable.tmpl`, the system prompt of a schedulable concierge sandbox.
They are compiled into the binary (`embed.go`), so an installed `orch` never
reads this directory from disk.

Override them with `--prompts-dir`: a prompt directory holds template files
named as here, and a file there replaces the default of the same name. See
`docs/proposals/agent-extensibility.md` (X.1, X.2).

The templates are parsed and rendered by `internal/prompts`, whose golden
tests pin the rendered output of these defaults.
