package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// newConciergeExec builds an executor over a concierge daemon whose allowed
// root is root; the home directory is a separate temp dir.
func newConciergeExec(t *testing.T) (*conciergeExecutor, *dirTabLauncher, string, string) {
	t.Helper()
	d, launcher, _, log := newConciergeDaemon(t)
	root := t.TempDir()
	d.concierge = &conciergeAgent{cfg: ConciergeConfig{DirRoots: []string{root}, Home: t.TempDir(), MaxPerHour: 2}, dir: filepath.Join(t.TempDir(), "concierge")}
	e, err := d.newConciergeExecutor()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{e.requests(), e.results(), e.info()} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e, launcher, root, log
}

func submit(t *testing.T, e *conciergeExecutor, id, body string) conciergeResult {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.requests(), id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	e.drain(context.Background())
	data, err := os.ReadFile(filepath.Join(e.results(), id+".yaml"))
	if err != nil {
		t.Fatalf("no result for %s: %v", id, err)
	}
	var res conciergeResult
	if err := yaml.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.requests(), id+".yaml")); err == nil {
		t.Errorf("request %s not removed", id)
	}
	return res
}

func reqYAML(id, name string, ws ...string) string {
	return "version: 1\nid: " + id + "\nop: launch_interactive_sandbox\nspec:\n  name: " + name + "\n  model: haiku\n  static_mcps: [github]\n  workspaces:\n    - " + strings.Join(ws, "\n    - ") + "\nreason: demo\n"
}

func TestConciergeExecutorLaunches(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws))
	if res.Status != conciergeOpened || res.Sandbox != "ix-demo" || len(launcher.specs) != 1 {
		t.Fatalf("result = %+v, launches = %d", res, len(launcher.specs))
	}
}

// A codex-acp request is accepted and its sandbox built from the codex image
// as a codex sandbox.
func TestConciergeExecutorLaunchesCodex(t *testing.T) {
	e, launcher, root, log := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(reqYAML("req_1", "demo", ws), "  model: haiku", "  harness: codex-acp\n  model: gpt-6.1-sol", 1)
	res := submit(t, e, "req_1", body)
	if res.Status != conciergeOpened || res.Sandbox != "ix-demo" || len(launcher.specs) != 1 {
		t.Fatalf("result = %+v, launches = %d", res, len(launcher.specs))
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "create codex --name ix-demo") || !strings.Contains(string(raw), "-t "+runner.DefaultCodexImage) {
		t.Errorf("sbx create is not a codex one from the codex image:\n%s", raw)
	}
}

func TestConciergeExecutorRejects(t *testing.T) {
	e, launcher, root, log := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(e.home, ".ssh")
	_ = os.MkdirAll(ssh, 0o755)
	cases := map[string]string{
		"unknown field": "version: 1\nid: req_a\nop: launch_interactive_sandbox\nbogus: 1\nspec: {name: x, workspaces: [" + ws + "]}\n",
		"wrong version": strings.Replace(reqYAML("req_b", "x", ws), "version: 1", "version: 2", 1),
		"wrong op":      strings.Replace(reqYAML("req_c", "x", ws), "launch_interactive_sandbox", "rm_rf", 1),
		"bad name":      reqYAML("req_e", "Bad_Name", ws),
		"ix prefix":     reqYAML("req_f", "ix-x", ws),
		"relative":      reqYAML("req_g", "x", "proj"),
		"missing dir":   reqYAML("req_h", "x", filepath.Join(root, "nope")),
		"outside root":  reqYAML("req_i", "x", outside),
		"symlink":       reqYAML("req_j", "x", link),
		"home":          reqYAML("req_k", "x", e.home),
		"ssh":           reqYAML("req_l", "x", ssh),
		"bad model":     strings.Replace(reqYAML("req_m", "x", ws), "haiku", "a b;rm", 1),
		"bad harness":   strings.Replace(reqYAML("req_o", "x", ws), "  model: haiku", "  harness: nope\n  model: haiku", 1),
		"no workspaces": "version: 1\nid: req_n\nop: launch_interactive_sandbox\nspec: {name: x}\n",
	}
	for name, body := range cases {
		id := strings.TrimSuffix(strings.TrimPrefix(strings.SplitN(body, "\n", 3)[1], "id: "), "")
		res := submit(t, e, id, body)
		if res.Status != conciergeRejected {
			t.Errorf("%s: status = %q (%s)", name, res.Status, res.Detail)
		}
	}
	if len(launcher.specs) != 0 {
		t.Errorf("launched %d tabs for rejected requests", len(launcher.specs))
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "create") {
		t.Errorf("sbx create ran: %s", b)
	}
}

func TestConciergeExecutorKillFileAndRateLimit(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	for i, id := range []string{"req_1", "req_2"} {
		if res := submit(t, e, id, reqYAML(id, "n"+string(rune('a'+i)), ws)); res.Status != conciergeOpened {
			t.Fatalf("%s: %+v", id, res)
		}
	}
	if res := submit(t, e, "req_3", reqYAML("req_3", "nc", ws)); res.Status != conciergeRejected || !strings.Contains(res.Detail, "rate limit") {
		t.Fatalf("rate limit: %+v", res)
	}
	e.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if res := submit(t, e, "req_4", reqYAML("req_4", "nd", ws)); res.Status != conciergeOpened {
		t.Fatalf("after window: %+v", res)
	}
	if err := os.WriteFile(filepath.Join(e.dir, conciergeKillFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := submit(t, e, "req_5", reqYAML("req_5", "ne", ws)); res.Status != conciergeRejected || !strings.Contains(res.Detail, "disabled") {
		t.Fatalf("kill file: %+v", res)
	}
}

func TestConciergeExecutorAlreadyOpenAndConflict(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	e.d.runner.Launcher = &openerLauncher{}
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	if res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws)); res.Status != conciergeAlreadyOpen {
		t.Fatalf("already open: %+v", res)
	}
}

func TestConciergeChoicesWritten(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	repo := filepath.Join(root, "repo")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	_ = os.Mkdir(filepath.Join(root, "plain"), 0o755)
	e.d.runner.MCPGatewayServers = []string{"github"}
	e.refreshChoices(context.Background())
	data, err := os.ReadFile(filepath.Join(e.info(), conciergeChoicesFile))
	if err != nil {
		t.Fatal(err)
	}
	var c conciergeChoices
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Harnesses) != 2 || !c.Harnesses[0].Default || !c.MCP.DynamicDefault || len(c.Directories.Candidates) != 1 || c.Directories.Candidates[0].Path != repo {
		t.Fatalf("choices = %s", data)
	}
	if h := c.Harnesses[0]; h.Name != task.HarnessDefault || h.Image != "acp:1" || h.Models != "" {
		t.Errorf("default harness = %+v", h)
	}
	if h := c.Harnesses[1]; h.Name != task.HarnessCodex || h.Default || h.Image != runner.DefaultCodexImage || h.Kit != "" ||
		!strings.Contains(h.Description, "Codex") || !strings.Contains(h.Models, "do not apply") {
		t.Errorf("codex harness = %+v", h)
	}
	names := map[string]string{}
	for _, m := range c.Models.Options {
		names[m.Name] = m.ResolvesTo
	}
	if names["haiku"] != "claude-haiku-5-5" || names["opus"] == "" || names["default"] == "" {
		t.Fatalf("models = %v", names)
	}
	before, _ := os.Stat(filepath.Join(e.info(), conciergeChoicesFile))
	e.refreshChoices(context.Background())
	after, _ := os.Stat(filepath.Join(e.info(), conciergeChoicesFile))
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("choices.json rewritten without a change")
	}
}

func TestResolveConciergeRejectsOverlap(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	d.concierge = &conciergeAgent{cfg: ConciergeConfig{Dir: filepath.Join(d.roots[0], "c")}}
	if err := d.resolveConcierge(); err == nil {
		t.Fatal("expected overlap error")
	}
	d.concierge = &conciergeAgent{cfg: ConciergeConfig{Dir: filepath.Join(t.TempDir(), "c")}}
	if err := d.resolveConcierge(); err != nil || d.ConciergeDir() == "" {
		t.Fatalf("err = %v, dir = %q", err, d.ConciergeDir())
	}
}

func TestParseConciergeRequestIDMismatch(t *testing.T) {
	if _, err := parseConciergeRequest([]byte(reqYAML("req_zzz", "x", "/tmp")), "req_other"); err == nil {
		t.Fatal("expected id mismatch error")
	}
}

func writeReq(t *testing.T, e *conciergeExecutor, id, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.requests(), id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func resultPath(e *conciergeExecutor, id string) string {
	return filepath.Join(e.results(), id+".yaml")
}

func TestConciergeExecutorEmptyFileWaits(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	writeReq(t, e, "req_1", "")
	e.drain(context.Background())
	if _, err := os.Stat(resultPath(e, "req_1")); err == nil {
		t.Fatal("empty file was answered")
	}
	if _, err := os.Stat(filepath.Join(e.requests(), "req_1.yaml")); err != nil {
		t.Fatal("empty file was removed")
	}
	// Once written it is processed.
	if res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws)); res.Status != conciergeOpened || len(launcher.specs) != 1 {
		t.Fatalf("result = %+v", res)
	}
}

func TestConciergeExecutorTruncatedThenCompleted(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	full := reqYAML("req_1", "demo", ws)
	writeReq(t, e, "req_1", "version: 1\nid: req_1\nop: launch_interactive_sandbox\nspec: {name: dem")
	for i := 0; i < 3; i++ {
		e.drain(context.Background())
	}
	if _, err := os.Stat(resultPath(e, "req_1")); err == nil {
		t.Fatal("truncated file was answered")
	}
	writeReq(t, e, "req_1", full)
	e.drain(context.Background())
	e.drain(context.Background())
	data, err := os.ReadFile(resultPath(e, "req_1"))
	if err != nil || !strings.Contains(string(data), conciergeOpened) {
		t.Fatalf("result = %s, %v", data, err)
	}
	if len(launcher.specs) != 1 {
		t.Fatalf("launched %d times, want 1", len(launcher.specs))
	}
}

func TestConciergeExecutorPersistentlyInvalidRejected(t *testing.T) {
	e, launcher, _, _ := newConciergeExec(t)
	clock := time.Now()
	e.now = func() time.Time { return clock }
	writeReq(t, e, "req_1", "version: 1\nspec: {name: dem")
	e.drain(context.Background())
	if _, err := os.Stat(resultPath(e, "req_1")); err == nil {
		t.Fatal("rejected before the settle time")
	}
	clock = clock.Add(defaultConciergeSettle + time.Second)
	e.drain(context.Background())
	data, err := os.ReadFile(resultPath(e, "req_1"))
	if err != nil || !strings.Contains(string(data), conciergeRejected) {
		t.Fatalf("result = %s, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(e.requests(), "req_1.yaml")); err == nil {
		t.Error("request not removed")
	}
	if len(launcher.specs) != 0 {
		t.Error("launched for an invalid request")
	}
}

// The sandbox and tab are named "ix-<requested name>", whatever other requests
// came before (the same executor handles several, as the operator's did).
func TestConciergeExecutorUsesRequestedName(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"research", "post-quantum-cryptography"} {
		id := "req_20261205_" + string(rune('1'+i))
		res := submit(t, e, id, reqYAML(id, name, ws))
		want := "ix-" + name
		if res.Status != conciergeOpened || res.Sandbox != want || res.Detail != "opened tab "+want {
			t.Fatalf("%s: result = %+v", name, res)
		}
		got := launcher.specs[len(launcher.specs)-1]
		if got.Name != want || got.Title != want {
			t.Errorf("%s: tab name/title = %q/%q, want %q", name, got.Name, got.Title, want)
		}
		if !strings.Contains(tabCommand(got), "--name "+want) {
			t.Errorf("%s: command %q does not run sandbox %q", name, got.Command, want)
		}
	}
}

// scriptedSbx is a fake sbx that logs its calls and runs extra (sh) first, so
// a case can fail or answer a command.
func scriptedSbx(t *testing.T, extra string) (bin, log string) {
	t.Helper()
	log = filepath.Join(t.TempDir(), "sbx.log")
	bin = filepath.Join(t.TempDir(), "sbx")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n" + extra + "\n[ \"$1\" = ls ] && echo '[]'\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// The tab opens before setup and the result is only "opened" once setup has
// handed the tab its attach command; the session is tracked and audited.
func TestConciergeExecutorOpenedAfterSetup(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	buf := &bytes.Buffer{}
	e.log, e.d.audit = audit.New(buf), audit.New(buf)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws))
	if res.Status != conciergeOpened || len(launcher.specs) != 1 {
		t.Fatalf("result = %+v, launches = %d", res, len(launcher.specs))
	}
	attach := strings.Join(runner.TabAttachCommand(launcher.specs[0].Command), " ")
	if !strings.Contains(attach, " run --name ix-demo") || !strings.Contains(attach, "--model haiku") {
		t.Errorf("attach command = %q", attach)
	}
	if got := e.d.ListInteractiveSessions(); len(got) != 1 || got[0].Name != "ix-demo" {
		t.Errorf("tracked sessions = %+v", got)
	}
	for _, want := range []string{"concierge_pending", "interactive_open", "concierge_opened"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("audit lacks %s:\n%s", want, buf)
		}
	}
}

// A setup failure after the tab opened is "failed" with the error; the tab
// gets the error instead of an attach command, and nothing is tracked.
func TestConciergeExecutorSetupFailure(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	buf := &bytes.Buffer{}
	e.log, e.d.audit = audit.New(buf), audit.New(buf)
	e.d.runner.SbxPath, _ = scriptedSbx(t, `[ "$1" = create ] && { echo "image pull failed"; exit 1; }`)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws))
	if res.Status != conciergeFailed || !strings.Contains(res.Detail, "image pull failed") || res.Tab != "" {
		t.Fatalf("result = %+v", res)
	}
	if len(launcher.specs) != 1 {
		t.Fatalf("launches = %d, want the progress tab", len(launcher.specs))
	}
	cmd := launcher.specs[0].Command
	if runner.TabAttachCommand(cmd) != nil || !strings.Contains(runner.TabSetupError(cmd), "image pull failed") {
		t.Errorf("tab attach = %v, error = %q", runner.TabAttachCommand(cmd), runner.TabSetupError(cmd))
	}
	if got := e.d.ListInteractiveSessions(); len(got) != 0 {
		t.Errorf("failed session tracked: %+v", got)
	}
	if !strings.Contains(buf.String(), "concierge_failed") || strings.Contains(buf.String(), "interactive_open") {
		t.Errorf("audit:\n%s", buf)
	}
}

// A mount conflict is rejected before any tab opens, and nothing is removed.
func TestConciergeExecutorConflictOpensNoTab(t *testing.T) {
	e, launcher, root, _ := newConciergeExec(t)
	var log string
	e.d.runner.SbxPath, log = scriptedSbx(t, `[ "$1" = ls ] && { echo '[{"name":"ix-demo","workspaces":["/elsewhere"]}]'; exit 0; }`)
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws))
	if res.Status != conciergeRejected || !strings.Contains(res.Detail, "nothing was removed") {
		t.Fatalf("result = %+v", res)
	}
	if len(launcher.specs) != 0 {
		t.Errorf("a rejected request opened a tab: %v", launcher.specs)
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "rm ") || strings.Contains(string(raw), "create ") {
		t.Errorf("conflict changed the sandbox:\n%s", raw)
	}
}

// An already-open tab is focused without running setup a second time.
func TestConciergeExecutorAlreadyOpenSkipsSetup(t *testing.T) {
	e, _, root, log := newConciergeExec(t)
	e.d.runner.Launcher = &openerLauncher{}
	ws := filepath.Join(root, "proj")
	_ = os.Mkdir(ws, 0o755)
	if res := submit(t, e, "req_1", reqYAML("req_1", "demo", ws)); res.Status != conciergeAlreadyOpen || res.Tab != "ix-demo" {
		t.Fatalf("already open: %+v", res)
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "create") || strings.Contains(string(raw), "secret") {
		t.Errorf("setup ran for an already-open tab:\n%s", raw)
	}
}

// placedLauncher is a tab launcher that can place tabs, like
// terminal.TabLauncher.OpenPlaced; it records each placement.
type placedLauncher struct {
	dirTabLauncher
	placements []terminal.Placement
}

func (l *placedLauncher) OpenPlaced(_ context.Context, spec agent.Spec, p terminal.Placement) (*terminal.TabSession, error) {
	l.specs = append(l.specs, spec)
	l.placements = append(l.placements, p)
	return nil, nil
}

// spec.placement reaches the terminal; a request without one gets the
// daemon's default, and an unknown one is rejected before anything launches.
func TestConciergeExecutorPlacement(t *testing.T) {
	e, _, root, _ := newConciergeExec(t)
	e.cfg.MaxPerHour = 10
	l := &placedLauncher{}
	e.d.runner.Launcher = l
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	withPlacement := func(id, name, p string) string {
		return strings.Replace(reqYAML(id, name, ws), "  model: haiku", "  model: haiku\n  placement: "+p, 1)
	}

	res := submit(t, e, "req_1", withPlacement("req_1", "a", "tab"))
	if res.Status != conciergeOpened || res.Detail != "opened ix-a in a tab" {
		t.Fatalf("tab: %+v", res)
	}
	res = submit(t, e, "req_2", reqYAML("req_2", "b", ws))
	if res.Status != conciergeOpened || res.Detail != "opened tab ix-b" {
		t.Fatalf("no placement: %+v", res)
	}
	if err := e.d.SetConciergePlacement(terminal.PlacementPanel); err != nil {
		t.Fatal(err)
	}
	res = submit(t, e, "req_3", reqYAML("req_3", "c", ws))
	if res.Status != conciergeOpened || res.Detail != "opened ix-c in a panel" {
		t.Fatalf("daemon default: %+v", res)
	}
	// The request's own placement beats the daemon's default.
	if res := submit(t, e, "req_4", withPlacement("req_4", "d", "TAB")); res.Status != conciergeOpened {
		t.Fatalf("request over default: %+v", res)
	}
	want := []terminal.Placement{terminal.PlacementTab, terminal.PlacementDefault, terminal.PlacementPanel, terminal.PlacementTab}
	if !reflect.DeepEqual(l.placements, want) {
		t.Errorf("placements = %q, want %q", l.placements, want)
	}

	res = submit(t, e, "req_5", withPlacement("req_5", "e", "window"))
	if res.Status != conciergeRejected || !strings.Contains(res.Detail, `invalid placement "window"`) || !strings.Contains(res.Detail, `"panel"`) {
		t.Fatalf("bad placement: %+v", res)
	}
	if len(l.placements) != len(want) {
		t.Errorf("a rejected request launched a tab")
	}
}

func TestSetConciergePlacement(t *testing.T) {
	e, _, _, _ := newConciergeExec(t)
	if err := e.d.SetConciergePlacement("sideways"); err == nil {
		t.Error("bad placement accepted")
	}
	if err := e.d.SetConciergePlacement(" Tab "); err != nil || e.d.ConciergePlacement() != terminal.PlacementTab {
		t.Errorf("err = %v, placement = %q", err, e.d.ConciergePlacement())
	}
	if err := e.d.SetConciergePlacement(""); err != nil || e.d.ConciergePlacement() != terminal.PlacementDefault {
		t.Errorf("err = %v, placement = %q", err, e.d.ConciergePlacement())
	}
	d, _, _, _ := newConciergeDaemon(t)
	d.concierge = nil
	if err := d.SetConciergePlacement(terminal.PlacementTab); !errors.Is(err, ErrConciergeUnavailable) {
		t.Errorf("without a concierge: err = %v", err)
	}
	if d.ConciergePlacement() != terminal.PlacementDefault {
		t.Error("placement without a concierge")
	}
}

// choices.json advertises the placements and follows the daemon's default.
func TestConciergeChoicesPlacement(t *testing.T) {
	e, _, _, _ := newConciergeExec(t)
	read := func() conciergeChoices {
		t.Helper()
		e.refreshChoices(context.Background())
		data, err := os.ReadFile(filepath.Join(e.info(), conciergeChoicesFile))
		if err != nil {
			t.Fatal(err)
		}
		var c conciergeChoices
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := read()
	if c.Placement.Default != "" || !reflect.DeepEqual(c.Placement.Options, []string{"tab", "panel"}) || !strings.Contains(c.Placement.Description, "Rex") {
		t.Fatalf("placement = %+v", c.Placement)
	}
	if err := e.d.SetConciergePlacement(terminal.PlacementTab); err != nil {
		t.Fatal(err)
	}
	if c := read(); c.Placement.Default != "tab" {
		t.Errorf("default after set = %q, want tab", c.Placement.Default)
	}
}

// choices.json lists the interactive sandboxes that still exist, with whether
// their terminal is open, and follows tab and `sbx ls` changes.
func TestConciergeChoicesSandboxes(t *testing.T) {
	e, _, _, _ := newConciergeExec(t)
	l := &livenessLauncher{open: map[string]bool{}}
	e.d.runner.Launcher = l
	for _, name := range []string{"demo", "gone"} {
		if _, err := e.d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
			Name: name, Model: "haiku", Workspaces: []string{t.TempDir()},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ls := `[{"name": "ix-demo", "workspaces": []}, {"name": "other", "workspaces": []}]`
	var lsErr error
	e.d.sbxList = &sbx.ListCache{Client: sbx.Client{Attempts: 1, Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte(ls), nil, lsErr
	}}}
	read := func() []conciergeSandboxInfo {
		t.Helper()
		e.d.sbxList.Invalidate()
		e.refreshChoices(context.Background())
		data, err := os.ReadFile(filepath.Join(e.info(), conciergeChoicesFile))
		if err != nil {
			t.Fatal(err)
		}
		var c conciergeChoices
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatal(err)
		}
		return c.Sandboxes
	}

	l.open["ix-demo"] = true
	got := read()
	if len(got) != 1 {
		t.Fatalf("sandboxes = %+v, want ix-demo only", got)
	}
	if s := got[0]; s.Name != "ix-demo" || s.Sandbox != "ix-demo" || s.Kind != InteractiveKindConcierge || s.Status != "running" ||
		s.Harness != "default" || s.Model != "haiku" || len(s.Mounts) != 1 || s.Cwd != s.Mounts[0] {
		t.Errorf("sandbox = %+v", s)
	}

	l.open["ix-demo"] = false
	if got := read(); len(got) != 1 || got[0].Status != "exited" {
		t.Errorf("after the tab closed = %+v, want ix-demo exited", got)
	}

	// An open tab is listed even before its sandbox shows in `sbx ls`.
	l.open["ix-gone"] = true
	if got := read(); len(got) != 2 || got[1].Name != "ix-gone" || got[1].Status != "running" {
		t.Errorf("with ix-gone's tab open = %+v", got)
	}
	l.open["ix-gone"] = false

	// `sbx rm` outside orch: the sandbox drops out.
	ls = `[]`
	if got := read(); len(got) != 0 {
		t.Errorf("after sbx rm = %+v, want none", got)
	}

	// A failed `sbx ls` drops nothing.
	lsErr = errors.New("sbx down")
	if got := read(); len(got) != 2 {
		t.Errorf("with sbx ls failing = %+v, want both records", got)
	}
}
