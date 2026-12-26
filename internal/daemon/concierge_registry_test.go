package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// choices.json lists every registry harness, the harnesses file's entries
// after the built-ins with their description and tools, and offers each as
// schedulable.
func TestConciergeChoicesListRegistryHarnesses(t *testing.T) {
	e, _, _, _ := newConciergeExec(t)
	path := filepath.Join(t.TempDir(), "harnesses.yaml")
	if err := os.WriteFile(path, []byte(`harnesses:
  - name: claude-acp-java
    agent: claude
    image: ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21
    description: Claude Code with JDK 21.
    tools: [java, mvn]
  - name: codex-node
    agent: codex
    image: ghcr.io/acme/codex-node:1
    role_hook: false
`), 0o644); err != nil {
		t.Fatal(err)
	}
	e.d.runner.HarnessFile = runner.NewHarnessFile(path, nil)
	e.refreshChoices(context.Background())
	c := readChoices(t, e)
	var names []string
	for _, h := range c.Harnesses {
		names = append(names, h.Name)
	}
	if want := []string{task.HarnessDefault, task.HarnessCodex, "claude-acp-java", "codex-node"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("harnesses = %q, want %q", names, want)
	}
	if h := c.Harnesses[2]; h.Default || h.Image != "ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21" || h.Kit != "" ||
		h.Description != "Claude Code with JDK 21." || !reflect.DeepEqual(h.Tools, []string{"java", "mvn"}) || h.Models != "" {
		t.Errorf("java harness = %+v", h)
	}
	if h := c.Harnesses[3]; h.Models != conciergeCodexModels {
		t.Errorf("codex-node harness = %+v, want the codex models note", h)
	}
	if h := c.Harnesses[0]; h.Tools != nil || h.Description == "" {
		t.Errorf("built-in harness = %+v", h)
	}
	want := []conciergeSchedulableHarness{
		{Name: task.HarnessDefault, RoleHook: true}, {Name: task.HarnessCodex, RoleHook: true},
		{Name: "claude-acp-java", RoleHook: true}, {Name: "codex-node", RoleHook: false},
	}
	if !reflect.DeepEqual(c.Schedulable.Harnesses, want) {
		t.Errorf("schedulable harnesses = %+v, want %+v", c.Schedulable.Harnesses, want)
	}
}
