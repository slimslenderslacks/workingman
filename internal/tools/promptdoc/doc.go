// Command promptdoc generates docs/reference/prompt-data.md, the reference for
// the prompt template data contract (docs/proposals/agent-extensibility.md
// X.5), from internal/prompts.
//
// It parses the package's non-test Go files with go/ast for the comments of
// prompts.Data, the types its fields use, SchedulableData, tmplFuncs and
// DataVersion, and asks the package itself for the rest: which kinds' default
// templates read each field (prompts.DataFields), the helper signatures
// (prompts.Helpers), the {{block}} hook names (prompts.HookNames) and the
// contract-lint table (prompts.RequiredFields).
//
// Usage, from anywhere in the module (it finds the root by its go.mod):
//
//	go generate ./internal/prompts            # writes docs/reference/prompt-data.md
//	go run ./internal/tools/promptdoc -o -    # writes to stdout
//
// TestPromptDataUpToDate fails if the committed file is stale.
package main
