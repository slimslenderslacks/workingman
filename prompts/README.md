# Default prompts

These are the default prompt templates that `orch` ships with: one
`<kind>.tmpl` per agent kind, plus the shared `escalation.tmpl` snippet and
`schedulable.tmpl`, the system prompt of a schedulable concierge sandbox.
They are compiled into the binary (`embed.go`), so an installed `orch` never
reads this directory from disk.

Override them with `--prompts-dir`: a prompt directory holds template files
named as here, and a file there replaces the default of the same name. See
`docs/proposals/agent-extensibility.md` (X.1, X.2).

Each `<kind>.tmpl` has one empty hook block, `{{block "<kind>-extra" .}}`
(for `task.tmpl`, just before the exit instructions). A partial that defines
it adds site guidance at that place without forking the whole template:

```
{{define "task-extra"}}Follow the conventions in each repo's CONTRIBUTING.md.

{{end}}
```

The hook sits between two paragraphs, so start the text at the `}}` and end
it with a blank line. Undefined, a hook renders nothing. `prompts.HookNames`
in `internal/prompts` lists the hooks.

The templates are parsed and rendered by `internal/prompts`, whose golden
tests pin the rendered output of these defaults.
