package runner

import (
	"testing"

	"github.com/slimslenderslacks/work/internal/prompts"
)

// promptsStore is a prompt store with files (e.g. "task.tmpl" to its
// content) in a temp layer above the embedded defaults, for Runner.Prompts.
func promptsStore(t *testing.T, files map[string]string) *prompts.Store {
	t.Helper()
	s, _ := prompts.NewTestStore(t, files)
	return s
}
