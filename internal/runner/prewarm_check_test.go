package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/sbx"
)

// checkSbx scripts the sbx calls of CheckHarnessImage: create, policy, the
// batched preflight exec (each step answered by step) and rm.
type checkSbx struct {
	failCreate bool
	failRm     bool
	step       func(name, script, arg string) (string, int)
	mu         sync.Mutex
	cmds       [][]string
}

func (f *checkSbx) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, args)
	f.mu.Unlock()
	switch args[0] {
	case "create":
		if _, err := os.Stat(args[len(args)-1]); err != nil {
			return []byte("no such workspace"), err
		}
		if f.failCreate {
			return []byte("PREPARE IMAGE: 403"), errors.New("exit status 1")
		}
	case "rm":
		if f.failRm {
			return []byte("busy"), errors.New("exit status 1")
		}
	case "exec":
		step := f.step
		if step == nil {
			step = func(string, string, string) (string, int) { return "", 0 }
		}
		if out, ok := sbx.FakeSteps(args, step); ok {
			return out, nil
		}
	}
	return nil, nil
}

func (f *checkSbx) subcommands() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.cmds {
		s = append(s, c[0])
	}
	return strings.Join(s, ",")
}

func (f *checkSbx) find(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if c[0] == sub {
			return c
		}
	}
	return nil
}

// harnessFileOf is a harnesses file holding body.
func harnessFileOf(t *testing.T, body string) *HarnessFile {
	t.Helper()
	p := filepath.Join(t.TempDir(), "harnesses.yaml")
	writeHarnesses(t, p, body, 0)
	return NewHarnessFile(p, nil)
}

const checkHarnessesYAML = `harnesses:
  - name: claude-acp-java
    agent: claude
    image: ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21
    tools: [java, mvn]
`

func stepStatus(c HarnessCheck) string {
	var s []string
	for _, st := range c.Steps {
		s = append(s, st.Name+"="+st.Status)
	}
	return strings.Join(s, " ")
}

// A passing check creates the throwaway from the entry's image, runs every
// preflight in one exec — the entrypoint, each tool, the okta-gateway
// registration at a freshly minted gateway — and removes the sandbox and the
// gateway again.
func TestCheckHarnessImagePasses(t *testing.T) {
	gw := newFakeGateway(t)
	f := &checkSbx{}
	r := &Runner{
		Image: "acp:1", SessionsRoot: filepath.Join(t.TempDir(), "sessions"), MCPGatewayURL: gw.srv.URL,
		HarnessFile: harnessFileOf(t, checkHarnessesYAML), sbxRun: f.run,
	}
	var url string
	f.step = func(name, script, arg string) (string, int) {
		if name == CheckOktaGateway {
			url = arg
			if !strings.Contains(script, "CLAUDE_ACP_REGISTER_ONLY=1 claude-acp-client") {
				t.Errorf("okta script = %s", script)
			}
		}
		return "/usr/local/bin/" + arg, 0
	}
	c, err := r.CheckHarnessImage(context.Background(), "claude-acp-java")
	if err != nil {
		t.Fatal(err)
	}
	if !c.OK {
		t.Fatalf("check failed: %s", stepStatus(c))
	}
	if got, want := stepStatus(c), "create=ok extra_ca=skipped entrypoint=ok tool:java=ok tool:mvn=ok okta_gateway=ok"; got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
	if got := f.subcommands(); got != "rm,create,policy,exec,rm" {
		t.Errorf("sbx calls = %s", got)
	}
	create := strings.Join(f.find("create"), " ")
	if !strings.HasPrefix(create, "create claude --name "+c.Sandbox+" -t ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21 --pull missing ") {
		t.Errorf("create = %s", create)
	}
	if !strings.HasPrefix(url, "http://host.docker.internal:") {
		t.Errorf("okta check against %q", url)
	}
	if len(gw.created) != 1 || len(gw.deleted) != 1 || len(gw.live) != 0 {
		t.Errorf("gateways created %v, deleted %v, live %v", gw.created, gw.deleted, gw.live)
	}
	if c.Template != "ghcr.io/acme/claude-code-acp-java:0.90.0-jdk21" || c.Harness != "claude-acp-java" || c.Took == "" {
		t.Errorf("check = %+v", c)
	}
}

// Failing preflights are reported one by one, and the sandbox is still
// removed; a failed create stops the checks but removes it too.
func TestCheckHarnessImageFailures(t *testing.T) {
	gw := newFakeGateway(t)
	f := &checkSbx{step: func(name, _, arg string) (string, int) {
		switch {
		case name == CheckEntrypoint:
			return "", 1
		case arg == "mvn":
			return "", 1
		case name == CheckOktaGateway:
			return "", oktaExitStale
		}
		return "/bin/" + arg, 0
	}}
	r := &Runner{
		Image: "acp:1", SessionsRoot: filepath.Join(t.TempDir(), "sessions"), MCPGatewayURL: gw.srv.URL,
		HarnessFile: harnessFileOf(t, checkHarnessesYAML), sbxRun: f.run,
	}
	c, err := r.CheckHarnessImage(context.Background(), "claude-acp-java")
	if err != nil {
		t.Fatal(err)
	}
	if c.OK || strings.Join(c.Failed(), ",") != "entrypoint,tool:mvn,okta_gateway" {
		t.Errorf("steps = %s", stepStatus(c))
	}
	if d := c.Steps[len(c.Steps)-1].Detail; !strings.Contains(d, "too old to register okta-gateway") {
		t.Errorf("okta detail = %q", d)
	}
	if !strings.HasSuffix(f.subcommands(), ",rm") {
		t.Errorf("sandbox not removed: %s", f.subcommands())
	}

	f = &checkSbx{failCreate: true, failRm: true}
	r.sbxRun = f.run
	c, err = r.CheckHarnessImage(context.Background(), "claude-acp-java")
	if err != nil {
		t.Fatal(err)
	}
	if c.OK || stepStatus(c) != "create=failed" || !strings.Contains(c.Steps[0].Detail, "PREPARE IMAGE") {
		t.Errorf("create failure: %s %+v", stepStatus(c), c.Steps)
	}
	if f.subcommands() != "rm,create,rm" || !strings.Contains(c.Cleanup, "busy") {
		t.Errorf("sbx calls = %s, cleanup %q", f.subcommands(), c.Cleanup)
	}
	if len(gw.live) != 0 {
		t.Errorf("gateways left: %v", gw.live)
	}
}

// Without a gateway the okta-gateway check is skipped; with an extra CA it is
// installed and its trust checked in the same exec; a codex harness checks
// codex-acp-client; an unknown name is an error before any sbx call.
func TestCheckHarnessImageOptions(t *testing.T) {
	caPath, _ := writeRunnerTestCA(t)
	f := &checkSbx{}
	r := &Runner{CodexImage: "codex:1", ExtraCACerts: caPath, SessionsRoot: filepath.Join(t.TempDir(), "sessions"), sbxRun: f.run}
	var steps []string
	f.step = func(name, _, arg string) (string, int) {
		steps = append(steps, name+"="+arg)
		return "", 0
	}
	c, err := r.CheckHarnessImage(context.Background(), "codex-acp")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stepStatus(c), "create=ok extra_ca=ok entrypoint=ok okta_gateway=skipped"; got != want || !c.OK {
		t.Errorf("steps = %s, want %s", got, want)
	}
	if len(steps) != 2 || !strings.HasPrefix(steps[0], CheckExtraCA+"=") || steps[1] != "entrypoint=codex-acp-client" {
		t.Errorf("exec steps = %v", steps)
	}
	if create := f.find("create"); create[1] != AgentCodex {
		t.Errorf("create = %v", create)
	}

	f = &checkSbx{}
	r.sbxRun = f.run
	if _, err := r.CheckHarnessImage(context.Background(), "nope"); err == nil || f.subcommands() != "" {
		t.Errorf("unknown harness: %v, sbx %s", err, f.subcommands())
	}
}

// The last check is stored per harness beside the sessions root.
func TestHarnessCheckStore(t *testing.T) {
	home := t.TempDir()
	r := &Runner{SessionsRoot: filepath.Join(home, "sessions")}
	if _, ok, err := r.LastHarnessCheck("claude-acp"); ok || err != nil {
		t.Fatalf("empty store: %v %v", ok, err)
	}
	c := HarnessCheck{Harness: "claude-acp", OK: true, CheckedAt: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC), Steps: []HarnessCheckStep{{Name: CheckCreate, Status: CheckOK}}}
	if err := r.SaveHarnessCheck(c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "harness-checks", "claude-acp.json")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := r.LastHarnessCheck("claude-acp")
	if err != nil || !ok || !got.OK || !got.CheckedAt.Equal(c.CheckedAt) || len(got.Steps) != 1 {
		t.Errorf("LastHarnessCheck = %+v, %v, %v", got, ok, err)
	}
}
