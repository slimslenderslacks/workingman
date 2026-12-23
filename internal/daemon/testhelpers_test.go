package daemon

import (
	"os"
	"testing"

	"github.com/slimslenderslacks/work/internal/prompts"
)

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o644)
}

func mkdirAll(path string) error {
	return os.MkdirAll(path, 0o755)
}

// promptsStore is a prompt store with files (e.g. "task.tmpl" to its
// content) in a temp layer above the embedded defaults, for runner.Runner's
// Prompts.
func promptsStore(t *testing.T, files map[string]string) *prompts.Store {
	t.Helper()
	s, _ := prompts.NewTestStore(t, files)
	return s
}
