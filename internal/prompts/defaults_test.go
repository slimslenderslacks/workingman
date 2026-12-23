package prompts

import (
	"io/fs"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// TestDefaultsHaveEveryKind checks that the embedded layer (the top-level
// prompts/ package) holds a template for every agent.Kind plus the shared
// escalation snippet and the schedulable system prompt, so a template left
// behind or not added fails here.
func TestDefaultsHaveEveryKind(t *testing.T) {
	want := []string{"escalation", "schedulable"}
	for k := agent.Kind(0); k.String() != "unknown"; k++ {
		want = append(want, k.String())
	}
	if len(want) < 2+11 {
		t.Fatalf("enumerated only %d names (%v); did agent.Kind change shape?", len(want), want)
	}
	for _, name := range want {
		file := name + ".tmpl"
		if _, err := fs.Stat(defaults.FS, file); err != nil {
			t.Errorf("embedded defaults have no %s: %v", file, err)
		}
		if defaultStore.current().root.Lookup(file) == nil {
			t.Errorf("parsed templates have no %s", file)
		}
	}
}
