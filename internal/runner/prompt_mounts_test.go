package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A sandbox may mount neither a prompt dir, nor anything inside one, nor a
// directory holding one; read-only mounts count too
// (docs/proposals/agent-extensibility.md X.8).
func TestCheckPromptMounts(t *testing.T) {
	base := t.TempDir()
	prompts := filepath.Join(base, "team", "prompts")
	if err := os.MkdirAll(filepath.Join(prompts, "partials"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "team"), link); err != nil {
		t.Fatal(err)
	}
	r := &Runner{PromptDirs: []string{prompts}}
	for _, tc := range []struct {
		mounts []string
		ok     bool
	}{
		{[]string{filepath.Join(base, "other")}, true},
		{[]string{filepath.Join(base, "team", "prompts-old")}, true},
		{nil, true},
		{[]string{prompts}, false},
		{[]string{filepath.Join(prompts, "partials")}, false},
		{[]string{filepath.Join(base, "team")}, false},
		{[]string{filepath.Join(base, "other"), base + ReadOnlySuffix}, false},
		{[]string{link}, false},
	} {
		err := r.checkPromptMounts(tc.mounts)
		if (err == nil) != tc.ok {
			t.Errorf("checkPromptMounts(%v) = %v, want ok=%v", tc.mounts, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "prompt dir") {
			t.Errorf("err = %v", err)
		}
	}
	if err := (&Runner{}).checkPromptMounts([]string{prompts}); err != nil {
		t.Errorf("no prompt dirs: %v", err)
	}
}
