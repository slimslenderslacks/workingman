package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// fakeHarnessSbx answers the sbx calls of `orch harness`: template ls from
// templates, every preflight step with ok unless it is in failSteps.
type fakeHarnessSbx struct {
	templates string
	failSteps map[string]bool
	mu        sync.Mutex
	cmds      []string
}

func (f *fakeHarnessSbx) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, args[0])
	f.mu.Unlock()
	switch args[0] {
	case "template":
		return []byte(f.templates), nil
	case "exec":
		out, _ := sbx.FakeSteps(args, func(name, _, arg string) (string, int) {
			if f.failSteps[arg] {
				return "", 1
			}
			return "/usr/bin/" + arg, 0
		})
		return out, nil
	}
	return nil, nil
}

func withHarnessSbx(t *testing.T, f *fakeHarnessSbx) {
	t.Helper()
	harnessSbxRun = f.run
	t.Cleanup(func() { harnessSbxRun = nil })
}

// harnessTestArgs points `orch harness` at a temp harnesses file and
// sessions root, away from the real daemon's snapshot.
func harnessTestArgs(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	hf := filepath.Join(dir, "harnesses.yaml")
	if err := os.WriteFile(hf, []byte(`harnesses:
  - name: claude-acp-java
    agent: claude
    image: acme/java:1
    tools: [java, mvn]
  - name: big
    agent: claude
    image: acme/big:1
    prewarm: false
`), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{"--harnesses-file", hf, "--sessions-root", filepath.Join(dir, "sessions"),
		"--state-file", filepath.Join(dir, "none.json"), "--acp-image", "acme/acp:1", "--codex-image", "acme/codex:1",
		"--mcp-gateway-url", "", "--extra-ca-certs", ""}
}

// `orch harness check` reports each preflight, stores the result, and exits
// 1 when one failed; `orch harness ls` then shows it beside each entry's
// image and prewarm state.
func TestHarnessCheckAndLs(t *testing.T) {
	f := &fakeHarnessSbx{templates: "acme/acp:1\n", failSteps: map[string]bool{"mvn": true}}
	withHarnessSbx(t, f)
	args := harnessTestArgs(t)

	var out, errb bytes.Buffer
	code := runHarness(append([]string{"check"}, append(args, "claude-acp-java")...), &out, &errb)
	if code != 1 {
		t.Fatalf("check exit %d\n%s%s", code, out.String(), errb.String())
	}
	for _, want := range []string{"ok      create", "ok      entrypoint", "failed  tool:mvn", "skipped  okta_gateway", "harness claude-acp-java: FAILED (tool:mvn)"} {
		if !strings.Contains(strings.Join(strings.Fields(out.String()), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("check output lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.HasSuffix(strings.Join(f.cmds, ","), "create,exec,rm") {
		t.Errorf("sbx calls = %v", f.cmds)
	}

	out.Reset()
	if code := runHarness(append([]string{"ls", "--json"}, args...), &out, &errb); code != 0 {
		t.Fatalf("ls exit %d: %s", code, errb.String())
	}
	var rows []harnessListing
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	got := map[string]harnessListing{}
	var names []string
	for _, r := range rows {
		got[r.Name] = r
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "claude-acp,codex-acp,claude-acp-java,big" {
		t.Errorf("names = %v", names)
	}
	if got["claude-acp"].Prewarm != runner.PrewarmCached || got["claude-acp-java"].Prewarm != runner.PrewarmMissing || got["big"].Prewarm != runner.PrewarmOff {
		t.Errorf("prewarm = %+v", rows)
	}
	if c := got["claude-acp-java"].LastCheck; c == nil || c.OK || strings.Join(c.Failed(), ",") != "tool:mvn" {
		t.Errorf("last check = %+v", c)
	}
	if got["claude-acp"].LastCheck != nil || got["codex-acp"].Image != "acme/codex:1" {
		t.Errorf("rows = %+v", rows)
	}

	out.Reset()
	if code := runHarness(append([]string{"ls"}, args...), &out, &errb); code != 0 {
		t.Fatalf("ls exit %d", code)
	}
	text := out.String()
	for _, want := range []string{"NAME", "PREWARM", "LAST CHECK", "acme/java:1", "java,mvn", "failed (tool:mvn)", "never"} {
		if !strings.Contains(text, want) {
			t.Errorf("ls lacks %q:\n%s", want, text)
		}
	}
}

// A passing check exits 0; an unknown harness or a missing name is a usage
// error, with no sandbox created.
func TestHarnessCheckExitCodes(t *testing.T) {
	f := &fakeHarnessSbx{}
	withHarnessSbx(t, f)
	args := harnessTestArgs(t)
	var out, errb bytes.Buffer
	if code := runHarness(append([]string{"check"}, append(args, "codex-acp")...), &out, &errb); code != 0 {
		t.Errorf("codex-acp check exit %d:\n%s%s", code, out.String(), errb.String())
	}
	f.cmds = nil
	if code := runHarness(append([]string{"check"}, append(args, "nope")...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "unknown harness") {
		t.Errorf("unknown: exit %d, %s", code, errb.String())
	}
	if code := runHarness(append([]string{"check"}, args...), &out, &errb); code != 2 {
		t.Errorf("no name: exit %d", code)
	}
	if len(f.cmds) != 0 {
		t.Errorf("sbx ran: %v", f.cmds)
	}
	if code := runHarness([]string{"frob"}, &out, &errb); code != 2 {
		t.Errorf("unknown subcommand: exit %d", code)
	}
}
