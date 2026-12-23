package prompts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkTestLayers refuses, under go test, a directory layer outside the temp
// dir, so no test reads a real prompt directory such as
// ~/.config/workingman/prompts (docs/proposals/agent-extensibility.md X.7).
func checkTestLayers(layers []Layer) error {
	if !testing.Testing() {
		return nil
	}
	tmp := realPath(os.TempDir())
	for _, l := range layers {
		if l.Dir == "" {
			continue
		}
		dir := realPath(l.Dir)
		if dir != tmp && !strings.HasPrefix(dir, tmp+string(filepath.Separator)) {
			return fmt.Errorf("prompts: test built a store with layer %s outside the temp dir %s", l.Dir, tmp)
		}
	}
	return nil
}

func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.Clean(p)
}

// NewTestStore writes files (name relative to the layer, e.g. "task.tmpl" or
// "partials/x.tmpl", to content) into a temp dir and returns a store with
// that dir above the embedded layer, along with the dir. It fails tb if the
// store does not build.
func NewTestStore(tb testing.TB, files map[string]string) (*Store, string) {
	tb.Helper()
	dir := tb.TempDir()
	WriteTestFiles(tb, dir, files)
	s, err := NewStore(DirLayer(dir), EmbeddedLayer())
	if err != nil {
		tb.Fatalf("prompts.NewTestStore: %v", err)
	}
	s.Logf = tb.Logf
	return s, dir
}

// WriteTestFiles writes files into dir, creating subdirectories.
func WriteTestFiles(tb testing.TB, dir string, files map[string]string) {
	tb.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
}
