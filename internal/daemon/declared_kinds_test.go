package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

const declaredGateTemplate = "Review {{.TaskBranch}}; write {{.GateResultPath}}.\n"

// The daemon loads the agents dir against its runner's harness registry and
// its prompt store, and installs it for agent.ParseKind.
func TestDeclaredKindsLoaded(t *testing.T) {
	promptsDir, agentsDir := t.TempDir(), t.TempDir()
	prompts.WriteTestFiles(t, promptsDir, map[string]string{"gate.tmpl": declaredGateTemplate})
	prompts.WriteTestFiles(t, agentsDir, map[string]string{
		"gate.yaml":        "name: gate\nshape: task-gate\nprompt: gate\nharness: codex-acp\n",
		"scanners.yaml":    "name: scanners\nshape: task-gate\nprompt: gate\nharness: no-such-harness\n",
		"untemplated.yaml": "name: untemplated\nshape: task-gate\nprompt: untemplated\n",
	})
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), WithRunner(&runner.Runner{}),
		WithPrompts(PromptsConfig{Dirs: []string{promptsDir}}), WithDeclaredKinds(DeclaredKindsConfig{Dir: agentsDir}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.watcher.Close(); agent.UseRegistry(nil) })

	k, ok := agent.ParseKind("gate")
	if !ok || k.Profile().DefaultHarness != "codex-acp" {
		t.Fatalf("ParseKind(gate) = %v, %v", k, ok)
	}
	if _, ok := agent.ParseKind("scanners"); ok {
		t.Error("a kind with an unknown harness was registered")
	}
	if _, ok := agent.ParseKind("untemplated"); ok {
		t.Error("a kind with no template was registered")
	}
	if err := d.DeclaredKinds().Check("scanners"); err == nil || !strings.Contains(err.Error(), "not in the harness registry") {
		t.Errorf("Check(scanners) = %v", err)
	}
	invalid := auditLines(buf, "agent_registry_invalid")
	if len(invalid) != 2 {
		t.Errorf("agent_registry_invalid events = %d:\n%s", len(invalid), buf.String())
	}
	if loaded := auditLines(buf, "agent_registry_loaded"); len(loaded) != 1 || !strings.Contains(loaded[0], "kinds=gate") {
		t.Errorf("agent_registry_loaded = %v", loaded)
	}
}

// The watch audits a bad edit when it is saved, keeping the last good kind.
func TestDeclaredKindsWatch(t *testing.T) {
	promptsDir, agentsDir := t.TempDir(), t.TempDir()
	prompts.WriteTestFiles(t, promptsDir, map[string]string{"gate.tmpl": declaredGateTemplate})
	prompts.WriteTestFiles(t, agentsDir, map[string]string{"gate.yaml": "name: gate\nshape: task-gate\nprompt: gate\n"})
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf), WithRunner(&runner.Runner{}),
		WithPrompts(PromptsConfig{Dirs: []string{promptsDir}}), WithDeclaredKinds(DeclaredKindsConfig{Dir: agentsDir}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = d.watcher.Close(); agent.UseRegistry(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.beginDeclaredKinds(ctx)

	if err := os.WriteFile(filepath.Join(agentsDir, "gate.yaml"), []byte("name: gate\nshape: task-gate\nprompt: gate\npersistent: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(auditLines(buf, "agent_registry_invalid")) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no agent_registry_invalid after a bad edit:\n%s", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := agent.ParseKind("gate"); !ok {
		t.Error("last good kind lost")
	}
}

// The agents dir may not overlap a watched root.
func TestDeclaredKindsDirOverlapsRoot(t *testing.T) {
	root := t.TempDir()
	_, err := newDaemon(t, []string{root}, audit.New(&safeBuf{}), WithRunner(&runner.Runner{}),
		WithDeclaredKinds(DeclaredKindsConfig{Dir: filepath.Join(root, "agents")}))
	if err == nil || !strings.Contains(err.Error(), "overlaps watched root") {
		t.Fatalf("New = %v, want an overlap error", err)
	}
}
