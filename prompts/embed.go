// Package prompts holds the default agent prompt templates that orch embeds.
//
// The templates are rendered by internal/prompts; this package only embeds
// them. Override them at runtime with --prompts-dir.
package prompts

import "embed"

// FS holds the default *.tmpl files in this directory.
//
//go:embed *.tmpl
var FS embed.FS
