package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// TestConciergeEndToEnd walks the whole flow with the existing fakes: summon
// marker -> ACP session -> choices.json -> request file -> ix-<name> terminal
// tab built by the :session-style path (not an ACP session).
func TestConciergeEndToEnd(t *testing.T) {
	d, launcher, _, sbxLog := newConciergeDaemon(t)
	acp := &recordingACP{}
	d.runner.AcpLauncher = acp
	root := t.TempDir()
	d.concierge = &conciergeAgent{cfg: ConciergeConfig{DirRoots: []string{root}, Home: t.TempDir(), MaxPerHour: 2}, dir: filepath.Join(t.TempDir(), "concierge")}
	if err := d.resolveConcierge(); err != nil {
		t.Fatal(err)
	}
	e, err := d.newConciergeExecutor()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{e.requests(), e.results(), e.info()} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()

	// 1. Summon: the marker produces exactly one ACP session, no terminal tab.
	if _, err := RequestConciergeSummon(e.dir); err != nil {
		t.Fatal(err)
	}
	e.consumeSummon(ctx)
	if len(acp.specs) != 1 || acp.specs[0].Kind != agent.ConciergeAgent {
		t.Fatalf("ACP launches = %+v", acp.specs)
	}
	if len(launcher.specs) != 0 {
		t.Fatalf("summon opened terminal tabs: %d", len(launcher.specs))
	}

	// 2. Discovery: choices.json lists the candidate working directory.
	ws := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.refreshChoices(ctx)
	choices, err := os.ReadFile(filepath.Join(e.info(), conciergeChoicesFile))
	if err != nil || !strings.Contains(string(choices), ws) {
		t.Fatalf("choices.json lacks %s (err %v):\n%s", ws, err, choices)
	}

	// 3. Launch: the request becomes an interactive ix-<name> tab.
	res := submit(t, e, "req_e2e", reqYAML("req_e2e", "demo", ws))
	if res.Status != conciergeOpened || res.Sandbox != "ix-demo" {
		t.Fatalf("result = %+v", res)
	}
	if len(launcher.specs) != 1 || launcher.specs[0].Workspace != ws {
		t.Fatalf("terminal launches = %+v", launcher.specs)
	}
	if len(acp.specs) != 1 {
		t.Errorf("the sandbox was launched as an ACP session: %d", len(acp.specs))
	}
	raw, err := os.ReadFile(sbxLog)
	if err != nil || !strings.Contains(string(raw), "create claude --name ix-demo") {
		t.Errorf("sbx log lacks the ix-demo create (err %v):\n%s", err, raw)
	}
}
