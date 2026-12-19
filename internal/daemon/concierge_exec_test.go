package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/control"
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

func deleteYAML(id, name string) string {
	return "version: 1\nid: " + id + "\nop: delete_interactive_sandbox\nspec:\n  name: " + name + "\nreason: tab closed\n"
}

// deleteExec is an executor whose concierge sandbox "demo" was launched
// through a request, whose tab is closed, and which the fake sbx lists.
func deleteExec(t *testing.T) (*conciergeExecutor, *livenessLauncher, *fakeSbxState, string, *bytes.Buffer) {
	t.Helper()
	e, _, root, _ := newConciergeExec(t)
	e.cfg.MaxPerHour = 10
	buf := &bytes.Buffer{}
	e.log, e.d.audit = audit.New(buf), audit.New(buf)
	l := &livenessLauncher{open: map[string]bool{}}
	e.d.runner.Launcher = l
	fs := newFakeSbxState(t, `[]`)
	e.d.runner.SbxPath = fs.bin
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if res := submit(t, e, "req_launch", reqYAML("req_launch", "demo", ws)); res.Status != conciergeOpened {
		t.Fatalf("launch: %+v", res)
	}
	fs.setLS(t, `[{"name":"ix-demo","workspaces":["`+ws+`"]}]`)
	e.d.sandboxLister().Invalidate()
	return e, l, fs, root, buf
}

func readChoices(t *testing.T, e *conciergeExecutor) conciergeChoices {
	t.Helper()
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

// A delete removes the sandbox and the record like the TUI's `d`, rewrites
// choices.json without it, and frees the name for a launch with other mounts
// at once.
func TestConciergeExecutorDeletes(t *testing.T) {
	e, l, fs, root, buf := deleteExec(t)
	e.refreshChoices(context.Background())
	if got := readChoices(t, e).Sandboxes; len(got) != 1 || got[0].Name != "ix-demo" {
		t.Fatalf("choices before the delete = %+v", got)
	}

	res := submit(t, e, "req_del", deleteYAML("req_del", "ix-demo"))
	if res.Status != conciergeDeleted || res.Sandbox != "ix-demo" || !strings.Contains(res.Detail, "deleted sandbox ix-demo") {
		t.Fatalf("delete: %+v", res)
	}
	if got := fs.calls(t, "rm"); len(got) != 1 || got[0] != "rm --force ix-demo" {
		t.Errorf("sbx rm calls = %v", got)
	}
	if got := e.d.ListInteractiveSessions(); len(got) != 0 {
		t.Errorf("sessions after delete = %+v", got)
	}
	if got := readChoices(t, e).Sandboxes; len(got) != 0 {
		t.Errorf("choices after delete = %+v, want none", got)
	}
	for _, want := range []string{"concierge_request", "concierge_delete_pending", "interactive_delete", "concierge_deleted"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("audit lacks %s:\n%s", want, buf)
		}
	}

	// The name is free: a launch with different mounts is no conflict.
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	launches := len(l.specs)
	if res := submit(t, e, "req_again", reqYAML("req_again", "demo", other)); res.Status != conciergeOpened || res.Sandbox != "ix-demo" {
		t.Fatalf("relaunch: %+v", res)
	}
	if len(l.specs) != launches+1 || len(fs.calls(t, "create")) != 2 {
		t.Errorf("relaunch: launches %d -> %d, creates %v", launches, len(l.specs), fs.calls(t, "create"))
	}
	if got := e.d.ListInteractiveSessions(); len(got) != 1 || got[0].Mounts[0] != other {
		t.Errorf("sessions after relaunch = %+v", got)
	}
}

// A concierge sandbox can be named without its ix- prefix; one already
// removed outside orch just drops its record.
func TestConciergeExecutorDeletesBareNameAndGoneSandbox(t *testing.T) {
	e, _, fs, _, _ := deleteExec(t)
	fs.setLS(t, `[]`)
	e.d.sandboxLister().Invalidate()
	if res := submit(t, e, "req_del", deleteYAML("req_del", "demo")); res.Status != conciergeDeleted || res.Sandbox != "ix-demo" {
		t.Fatalf("delete: %+v", res)
	}
	if got := fs.calls(t, "rm"); len(got) != 0 {
		t.Errorf("rm of a missing sandbox: %v", got)
	}
	if got := e.d.ListInteractiveSessions(); len(got) != 0 {
		t.Errorf("sessions after delete = %+v", got)
	}
}

func TestConciergeExecutorDeleteRejects(t *testing.T) {
	e, l, fs, _, buf := deleteExec(t)
	l.open["ix-demo"] = true
	res := submit(t, e, "req_1", deleteYAML("req_1", "ix-demo"))
	if res.Status != conciergeRejected || !strings.Contains(res.Detail, "still open") || !strings.Contains(res.Detail, "close that tab") {
		t.Errorf("open tab: %+v", res)
	}
	l.open["ix-demo"] = false

	cases := map[string]string{
		"unknown name":  deleteYAML("req_2", "ix-nope"),
		"empty name":    "version: 1\nid: req_3\nop: delete_interactive_sandbox\nspec: {name: \"\"}\n",
		"no spec":       "version: 1\nid: req_4\nop: delete_interactive_sandbox\n",
		"launch field":  "version: 1\nid: req_5\nop: delete_interactive_sandbox\nspec: {name: ix-demo, workspaces: [/tmp]}\n",
		"unknown field": "version: 1\nid: req_6\nop: delete_interactive_sandbox\nspec: {name: ix-demo, force: true}\n",
		"long name":     deleteYAML("req_7", strings.Repeat("a", conciergeMaxDeleteName+1)),
	}
	for name, body := range cases {
		id := strings.TrimPrefix(strings.SplitN(body, "\n", 3)[1], "id: ")
		if res := submit(t, e, id, body); res.Status != conciergeRejected {
			t.Errorf("%s: status = %q (%s)", name, res.Status, res.Detail)
		}
	}
	if res := submit(t, e, "req_8", deleteYAML("req_8", "ix-nope")); !strings.Contains(res.Detail, "choices.json") {
		t.Errorf("unknown name detail = %q", res.Detail)
	}

	if err := os.WriteFile(filepath.Join(e.dir, conciergeKillFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := submit(t, e, "req_9", deleteYAML("req_9", "ix-demo")); res.Status != conciergeRejected || !strings.Contains(res.Detail, "disabled") {
		t.Errorf("kill file: %+v", res)
	}

	if got := fs.calls(t, "rm"); len(got) != 0 {
		t.Errorf("a rejected delete ran sbx rm: %v", got)
	}
	if len(e.d.ListInteractiveSessions()) != 1 {
		t.Error("a rejected delete dropped the record")
	}
	if !strings.Contains(buf.String(), "concierge_delete_rejected") {
		t.Errorf("audit lacks concierge_delete_rejected:\n%s", buf)
	}
}

// The launch spec stays strict too: a field no op knows is rejected.
func TestParseConciergeRequestSpecPerOp(t *testing.T) {
	if _, err := parseConciergeRequest([]byte("version: 1\nid: req_1\nop: launch_interactive_sandbox\nspec: {name: x, bogus: 1}\n"), "req_1"); err == nil {
		t.Error("unknown launch field accepted")
	}
	req, err := parseConciergeRequest([]byte(deleteYAML("req_1", "ix-x")), "req_1")
	if err != nil || req.Delete.Name != "ix-x" || req.Launch.Name != "" {
		t.Errorf("delete: %+v, %v", req.Delete, err)
	}
	if _, err := parseConciergeRequest([]byte("version: 1\nid: req_1\nop: rm_rf\nspec: {name: x}\n"), "req_1"); err == nil || !strings.Contains(err.Error(), opDeleteInteractiveSandbox) {
		t.Errorf("unknown op: %v", err)
	}
}

// A failed `sbx rm` is "failed" and keeps the record so the delete can be
// retried.
func TestConciergeExecutorDeleteRmFails(t *testing.T) {
	e, _, fs, _, buf := deleteExec(t)
	fs.failRm(t)
	res := submit(t, e, "req_1", deleteYAML("req_1", "ix-demo"))
	if res.Status != conciergeFailed || !strings.Contains(res.Detail, "ix-demo") {
		t.Fatalf("result = %+v", res)
	}
	if len(e.d.ListInteractiveSessions()) != 1 {
		t.Error("record dropped although the sandbox is still there")
	}
	if !strings.Contains(buf.String(), "concierge_delete_failed") {
		t.Errorf("audit lacks concierge_delete_failed:\n%s", buf)
	}
}

// Deletes have their own hourly limit: spent launches do not block them.
func TestConciergeExecutorDeleteRateLimit(t *testing.T) {
	e, _, fs, _, _ := deleteExec(t)
	now := e.now()
	e.launches = nil
	for i := 0; i < 10; i++ {
		e.launches = append(e.launches, now)
	}
	for i := 0; i < defaultConciergeDeleteLimit; i++ {
		e.deletes = append(e.deletes, now)
	}
	if res := submit(t, e, "req_1", deleteYAML("req_1", "ix-demo")); res.Status != conciergeRejected || !strings.Contains(res.Detail, "deletes per hour") {
		t.Fatalf("delete over the limit: %+v", res)
	}
	e.deletes = e.deletes[:defaultConciergeDeleteLimit-1]
	if res := submit(t, e, "req_2", deleteYAML("req_2", "ix-demo")); res.Status != conciergeDeleted {
		t.Fatalf("delete with launches spent: %+v", res)
	}
	if got := fs.calls(t, "rm"); len(got) != 1 {
		t.Errorf("sbx rm calls = %v", got)
	}
}

// fakeConciergeGateway is a /gateways API that records each POST body's
// servers; with unknownPostOffice it refuses post-office as unknown to its
// catalog, as a catalog without the entry does.
func fakeConciergeGateway(t *testing.T, unknownPostOffice bool) (string, *[][]string) {
	t.Helper()
	var posts [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/gateways" {
			var b struct {
				Servers []string `json:"servers"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			posts = append(posts, b.Servers)
			if unknownPostOffice && slices.Contains(b.Servers, runner.PostOfficeMCP) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "unknown_servers", "unknown": []string{runner.PostOfficeMCP}})
				return
			}
			id := fmt.Sprintf("gw%d", len(posts))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "url": "http://localhost:3333/gateways/" + id})
			return
		}
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed) // GET /gateways/<id>: alive
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &posts
}

// schedulableExec is an executor whose runner has the fake gateway, a tab
// launcher that reports liveness, and a fake sbx that lists ix-demo over the
// workspace it returns, so a second launch reuses the sandbox.
func schedulableExec(t *testing.T, unknownPostOffice bool) (*conciergeExecutor, *livenessLauncher, string, *[][]string, *bytes.Buffer) {
	t.Helper()
	e, _, root, _ := newConciergeExec(t)
	e.cfg.MaxPerHour = 10
	buf := &bytes.Buffer{}
	e.log, e.d.audit = audit.New(buf), audit.New(buf)
	l := &livenessLauncher{open: map[string]bool{}}
	e.d.runner.Launcher = l
	url, posts := fakeConciergeGateway(t, unknownPostOffice)
	e.d.runner.MCPGatewayURL = url
	ws := filepath.Join(root, "proj")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	e.d.runner.SbxPath, _ = scriptedSbx(t, `[ "$1" = ls ] && { echo '[{"name":"ix-demo","workspaces":["`+real+`"]}]'; exit 0; }`)
	return e, l, ws, posts, buf
}

func schedulableYAML(id, name, ws, extra string) string {
	return strings.Replace(reqYAML(id, name, ws), "  model: haiku", "  model: haiku\n  schedulable: true"+extra, 1)
}

// schedulable needs the gateway, and checks the harness as any launch does;
// a refusal launches nothing.
func TestConciergeExecutorSchedulableRejects(t *testing.T) {
	e, l, ws, posts, _ := schedulableExec(t, false)
	res := submit(t, e, "req_1", schedulableYAML("req_1", "demo", ws, "\n  harness: nope"))
	want := e.d.runner.CheckHarness("nope")
	if want == nil || res.Status != conciergeRejected || res.Detail != want.Error() {
		t.Errorf("unknown harness: %+v, want %v", res, want)
	}
	e.d.runner.MCPGatewayURL = ""
	res = submit(t, e, "req_2", schedulableYAML("req_2", "demo", ws, ""))
	if res.Status != conciergeRejected || !strings.Contains(res.Detail, "--mcp-gateway-url") {
		t.Errorf("no gateway: %+v", res)
	}
	res = submit(t, e, "req_3", schedulableYAML("req_3", "demo", ws, "\n  harness: codex-acp"))
	if res.Status != conciergeRejected || !strings.Contains(res.Detail, "--mcp-gateway-url") {
		t.Errorf("codex, no gateway: %+v", res)
	}
	if len(l.specs) != 0 || len(*posts) != 0 {
		t.Errorf("a rejected request launched: specs %d, gateway posts %v", len(l.specs), *posts)
	}
	// Without the gateway choices.json says so, and still lists the harnesses.
	e.refreshChoices(context.Background())
	if c := readChoices(t, e).Schedulable; c.Available || c.Note != schedulableGatewayNote || len(c.Harnesses) != 2 {
		t.Errorf("schedulable choices without a gateway = %+v", c)
	}
}

// The forced post-office counts toward the MCP cap.
func TestValidateConciergeRequestSchedulableMCPs(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	d.runner.MCPGatewayURL = "http://127.0.0.1:1"
	ws := t.TempDir()
	for _, c := range []struct {
		in   []string
		want []string
	}{
		{nil, []string{runner.PostOfficeMCP}},
		{[]string{"github"}, []string{"github", runner.PostOfficeMCP}},
		{[]string{runner.PostOfficeMCP, "github", runner.PostOfficeMCP}, []string{runner.PostOfficeMCP, "github"}},
	} {
		got, err := d.validateConciergeRequest(ConciergeSandboxRequest{Name: "demo", Schedulable: true, StaticMCPs: c.in, Workspaces: []string{ws}})
		if err != nil || !reflect.DeepEqual(got.StaticMCPs, c.want) {
			t.Errorf("%v: mcps = %v, err = %v, want %v", c.in, got.StaticMCPs, err, c.want)
		}
	}
	full := make([]string, conciergeMaxMCPs)
	for i := range full {
		full[i] = fmt.Sprintf("srv%d", i)
	}
	if _, err := d.validateConciergeRequest(ConciergeSandboxRequest{Name: "demo", StaticMCPs: full, Workspaces: []string{ws}}); err != nil {
		t.Errorf("16 MCPs without schedulable: %v", err)
	}
	if _, err := d.validateConciergeRequest(ConciergeSandboxRequest{Name: "demo", Schedulable: true, StaticMCPs: full, Workspaces: []string{ws}}); err == nil || !strings.Contains(err.Error(), "post-office included") {
		t.Errorf("16 MCPs plus post-office: err = %v", err)
	}
	for _, h := range []string{task.HarnessDefault, task.HarnessCodex} {
		if _, err := d.validateConciergeRequest(ConciergeSandboxRequest{Name: "demo", Schedulable: true, Harness: h, Workspaces: []string{ws}}); err != nil {
			t.Errorf("schedulable %s: %v", h, err)
		}
	}
}

// A schedulable launch mints the gateway with post-office (once), attaches
// claude with the schedulable prompt after its other arguments, and is
// recorded, audited and listed in choices.json as schedulable. A restart
// keeps all of it.
func TestConciergeExecutorSchedulableLaunch(t *testing.T) {
	e, l, ws, posts, buf := schedulableExec(t, false)
	body := strings.Replace(schedulableYAML("req_1", "demo", ws, ""), "static_mcps: [github]", "static_mcps: [github, post-office]", 1)
	res := submit(t, e, "req_1", body)
	if res.Status != conciergeOpened || len(res.Warnings) != 0 || res.RoleInstructions != "" || len(l.specs) != 1 {
		t.Fatalf("result = %+v, launches = %d", res, len(l.specs))
	}
	if !reflect.DeepEqual(*posts, [][]string{{"github", runner.PostOfficeMCP}}) {
		t.Errorf("gateway posts = %v", *posts)
	}
	prompt, err := schedulableRoleInstructions("ix-demo")
	if err != nil || !strings.Contains(prompt, "recipient `ix-demo`") || !strings.Contains(prompt, "recipient `concierge`") {
		t.Fatalf("prompt = %q, err = %v", prompt, err)
	}
	attach := runner.TabAttachCommand(l.specs[0].Command)
	i := slices.Index(attach, "--")
	if i < 0 || !reflect.DeepEqual(attach[i+1:], []string{"--session-id", sessionUUID("concierge/demo"), "--model", "haiku", "--append-system-prompt", prompt}) {
		t.Errorf("attach = %q", attach)
	}
	if cmd := tabCommand(l.specs[0]); !strings.Contains(cmd, "schedulable: yes (post-office recipient ix-demo; talks to the concierge)") {
		t.Errorf("banner lacks the schedulable line:\n%s", cmd)
	}
	opened := false
	for _, line := range strings.Split(buf.String(), "\n") {
		opened = opened || strings.Contains(line, " interactive_open ") && strings.Contains(line, " schedulable=true")
	}
	if !opened {
		t.Errorf("interactive_open audit lacks schedulable=true:\n%s", buf)
	}

	rec, err := e.d.interactiveRecord("ix-demo")
	if err != nil || !rec.Schedulable || !reflect.DeepEqual(rec.MCPs, []string{"github", runner.PostOfficeMCP}) {
		t.Fatalf("record = %+v, err = %v", rec, err)
	}
	raw, err := os.ReadFile(e.d.interactiveReg().path)
	if err != nil || !strings.Contains(string(raw), `"schedulable": true`) {
		t.Errorf("registry file = %s (%v)", raw, err)
	}

	e.refreshChoices(context.Background())
	c := readChoices(t, e)
	wantHarnesses := []conciergeSchedulableHarness{{Name: task.HarnessDefault, RoleHook: true}, {Name: task.HarnessCodex, RoleHook: true}}
	if !c.Schedulable.Available || c.Schedulable.Note != conciergeSchedulableNote || !reflect.DeepEqual(c.Schedulable.Harnesses, wantHarnesses) {
		t.Errorf("schedulable choices = %+v", c.Schedulable)
	}
	if len(c.Sandboxes) != 1 || !c.Sandboxes[0].Schedulable {
		t.Errorf("sandboxes = %+v", c.Sandboxes)
	}

	spec := restartSpec(rec)
	if !spec.Schedulable || spec.RoleInstructions != prompt || !slices.Contains(spec.StaticMCPs, runner.PostOfficeMCP) {
		t.Errorf("restart spec = %+v", spec)
	}
	if _, err := e.d.RestartInteractiveSession(context.Background(), "ix-demo"); err != nil {
		t.Fatal(err)
	}
	if got := agentArgsAfterDash(l.specs[len(l.specs)-1].Command); len(got) < 2 || got[len(got)-2] != "--append-system-prompt" || got[len(got)-1] != prompt {
		t.Errorf("restart attach = %q", got)
	}
	if rec, _ := e.d.interactiveRecord("ix-demo"); !rec.Schedulable {
		t.Error("restart dropped schedulable from the record")
	}
}

// A schedulable codex-acp launch opens, gets the role instructions as
// Codex's developer_instructions, and a restart keeps both.
func TestConciergeExecutorSchedulableCodexLaunch(t *testing.T) {
	e, l, ws, posts, _ := schedulableExec(t, false)
	res := submit(t, e, "req_1", schedulableYAML("req_1", "bar", ws, "\n  harness: codex-acp"))
	if res.Status != conciergeOpened || len(res.Warnings) != 0 || res.RoleInstructions != "" || len(l.specs) != 1 {
		t.Fatalf("result = %+v, launches = %d", res, len(l.specs))
	}
	if !reflect.DeepEqual(*posts, [][]string{{"github", runner.PostOfficeMCP}}) {
		t.Errorf("gateway posts = %v", *posts)
	}
	prompt, err := schedulableRoleInstructions("ix-bar")
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(prompt)
	want := []string{"-c", "developer_instructions=" + string(quoted), "--model", "haiku"}
	if got := agentArgsAfterDash(l.specs[0].Command); !reflect.DeepEqual(got, want) {
		t.Errorf("attach = %q, want %q", got, want)
	}
	if cmd := tabCommand(l.specs[0]); !strings.Contains(cmd, "schedulable: yes") || strings.Contains(cmd, "role: via") {
		t.Errorf("banner:\n%s", cmd)
	}
	rec, err := e.d.interactiveRecord("ix-bar")
	if err != nil || !rec.Schedulable || rec.Harness != task.HarnessCodex {
		t.Fatalf("record = %+v, err = %v", rec, err)
	}
	spec := restartSpec(rec)
	if !spec.Schedulable || spec.RoleInstructions != prompt || spec.Harness != task.HarnessCodex {
		t.Errorf("restart spec = %+v", spec)
	}
	real, _ := filepath.EvalSymlinks(ws)
	e.d.runner.SbxPath, _ = scriptedSbx(t, `[ "$1" = ls ] && { echo '[{"name":"ix-bar","workspaces":["`+real+`"]}]'; exit 0; }`)
	if _, err := e.d.RestartInteractiveSession(context.Background(), "ix-bar"); err != nil {
		t.Fatal(err)
	}
	if got := agentArgsAfterDash(l.specs[len(l.specs)-1].Command); len(got) < 2 || got[0] != "-c" || got[1] != want[1] {
		t.Errorf("restart attach = %q", got)
	}
}

// A harness without a role hook opens schedulable too: the result carries
// the role text for the concierge's first notification, with a warning,
// and the banner says how the role arrives.
func TestConciergeExecutorSchedulableNoRoleHook(t *testing.T) {
	e, l, ws, _, _ := schedulableExec(t, false)
	orig := harnessRoleHook
	harnessRoleHook = func(*runner.Runner, string) bool { return false }
	t.Cleanup(func() { harnessRoleHook = orig })
	res := submit(t, e, "req_1", schedulableYAML("req_1", "demo", ws, ""))
	prompt, _ := schedulableRoleInstructions("ix-demo")
	if res.Status != conciergeOpened || res.RoleInstructions != prompt {
		t.Fatalf("result = %+v", res)
	}
	want := "claude-acp has no role hook: send role_instructions to ix-demo as your first notification"
	if !reflect.DeepEqual(res.Warnings, []string{want}) {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if cmd := tabCommand(l.specs[0]); !strings.Contains(cmd, "  role: via the concierge's first post-office message") {
		t.Errorf("banner lacks the role line:\n%s", cmd)
	}
	raw, err := os.ReadFile(filepath.Join(e.results(), "req_1.yaml"))
	if err != nil || !strings.Contains(string(raw), "role_instructions:") {
		t.Errorf("result file = %s (%v)", raw, err)
	}
	// already_open carries it too; a non-schedulable launch never does.
	e.d.runner.Launcher = &openerLauncher{}
	if res := submit(t, e, "req_2", schedulableYAML("req_2", "demo", ws, "")); res.Status != conciergeAlreadyOpen || res.RoleInstructions != prompt {
		t.Errorf("already_open = %+v", res)
	}
	e.d.runner.Launcher = l
	if res := submit(t, e, "req_3", reqYAML("req_3", "plain", ws)); res.RoleInstructions != "" || len(res.Warnings) != 0 {
		t.Errorf("plain launch = %+v", res)
	}
	e.refreshChoices(context.Background())
	for _, h := range readChoices(t, e).Schedulable.Harnesses {
		if h.RoleHook {
			t.Errorf("choices harness %+v has a role hook", h)
		}
	}
}

func agentArgsAfterDash(command []string) []string {
	attach := runner.TabAttachCommand(command)
	if i := slices.Index(attach, "--"); i >= 0 {
		return attach[i+1:]
	}
	return nil
}

// Flipping schedulable on a sandbox whose tab is open is refused; with the tab
// closed the sandbox is reused, its gateway re-minted without (or with)
// post-office, and the prompt dropped (or added).
func TestConciergeExecutorSchedulableFlip(t *testing.T) {
	e, l, ws, posts, _ := schedulableExec(t, false)
	if res := submit(t, e, "req_1", schedulableYAML("req_1", "demo", ws, "")); res.Status != conciergeOpened {
		t.Fatalf("launch: %+v", res)
	}
	l.open["ix-demo"] = true
	res := submit(t, e, "req_2", reqYAML("req_2", "demo", ws))
	if res.Status != conciergeRejected || res.Detail != "ix-demo's terminal is open; close it, then resend to turn schedulable off" {
		t.Fatalf("open-tab flip: %+v", res)
	}
	// Same schedulable, tab open: already_open as before.
	l.open["ix-demo"] = false
	e.d.runner.Launcher = &openerLauncher{}
	if res := submit(t, e, "req_3", schedulableYAML("req_3", "demo", ws, "")); res.Status != conciergeAlreadyOpen {
		t.Fatalf("same flag, open: %+v", res)
	}
	e.d.runner.Launcher = l
	if len(*posts) != 1 {
		t.Fatalf("gateway posts before the flip = %v", *posts)
	}

	res = submit(t, e, "req_4", reqYAML("req_4", "demo", ws))
	if res.Status != conciergeOpened {
		t.Fatalf("closed-tab flip off: %+v", res)
	}
	if got := (*posts)[len(*posts)-1]; !reflect.DeepEqual(got, []string{"github"}) {
		t.Errorf("re-minted gateway servers = %v, want [github]", got)
	}
	if got := agentArgsAfterDash(l.specs[len(l.specs)-1].Command); slices.Contains(got, "--append-system-prompt") {
		t.Errorf("non-schedulable attach = %q", got)
	}
	if rec, _ := e.d.interactiveRecord("ix-demo"); rec.Schedulable {
		t.Error("record still schedulable")
	}

	l.open["ix-demo"] = true
	if res := submit(t, e, "req_5", schedulableYAML("req_5", "demo", ws, "")); res.Status != conciergeRejected || !strings.HasSuffix(res.Detail, "turn schedulable on") {
		t.Fatalf("open-tab flip on: %+v", res)
	}
	l.open["ix-demo"] = false
	if res := submit(t, e, "req_6", schedulableYAML("req_6", "demo", ws, "")); res.Status != conciergeOpened {
		t.Fatalf("closed-tab flip on: %+v", res)
	}
	if got := (*posts)[len(*posts)-1]; !reflect.DeepEqual(got, []string{"github", runner.PostOfficeMCP}) {
		t.Errorf("re-minted gateway servers = %v", got)
	}
	if got := agentArgsAfterDash(l.specs[len(l.specs)-1].Command); !slices.Contains(got, "--append-system-prompt") {
		t.Errorf("schedulable attach = %q", got)
	}
}

// A gateway minted without post-office (the catalog lacks it) still opens
// the sandbox, with a warning.
func TestConciergeExecutorSchedulablePostOfficeMissing(t *testing.T) {
	e, _, ws, posts, _ := schedulableExec(t, true)
	res := submit(t, e, "req_1", schedulableYAML("req_1", "demo", ws, ""))
	if res.Status != conciergeOpened {
		t.Fatalf("result = %+v", res)
	}
	want := "post-office is not on ix-demo's gateway (is it in the catalog?): its agent cannot reach the concierge"
	if !reflect.DeepEqual(res.Warnings, []string{want}) {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if len(*posts) != 2 || !reflect.DeepEqual((*posts)[1], []string{"github"}) {
		t.Errorf("gateway posts = %v", *posts)
	}
}

// projectYAML is a create_scheduled_project request from ix-foo, with spec
// lines replaced or added by extra (a "key: value" line per entry; an empty
// value drops the key).
func projectYAML(id string, extra ...string) string {
	fields := [][2]string{
		{"name", "nightly-deps"},
		{"description", "|\n    Check the workingman repo's go.mod for outdated direct dependencies.\n    Open an issue listing them."},
		{"cron", `"0 3 * * *"`},
		{"cron_max_runs", "30"},
		{"cron_until", "2027-01-31T00:00:00Z"},
		{"static_mcps", "[github]"},
		{"repos", "[slimslenderslacks/workingman]"},
		{"network", "[proxy.golang.org]"},
		{"source_sandbox", "ix-foo"},
	}
	for _, x := range extra {
		k, v, _ := strings.Cut(x, ": ")
		found := false
		for i := range fields {
			if fields[i][0] == k {
				fields[i][1], found = v, true
			}
		}
		if !found {
			fields = append(fields, [2]string{k, v})
		}
	}
	var b strings.Builder
	b.WriteString("version: 1\nid: " + id + "\nop: create_scheduled_project\nspec:\n")
	for _, f := range fields {
		if f[1] != "" {
			b.WriteString("  " + f[0] + ": " + f[1] + "\n")
		}
	}
	b.WriteString("reason: ix-foo proposed a nightly dependency check; user said yes\n")
	return b.String()
}

// projectExec is an executor at a fixed time whose daemon tracks ix-foo
// (schedulable) and ix-plain (not), and whose first orch root is returned.
func projectExec(t *testing.T) (*conciergeExecutor, string, *bytes.Buffer) {
	t.Helper()
	e, _, _, _ := newConciergeExec(t)
	buf := &bytes.Buffer{}
	e.log, e.d.audit = audit.New(buf), audit.New(buf)
	now := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	reg := e.d.interactiveReg()
	reg.mu.Lock()
	reg.recs["ix-foo"] = InteractiveSession{Name: "ix-foo", Kind: InteractiveKindConcierge, Sandbox: "ix-foo", Schedulable: true}
	reg.recs["ix-plain"] = InteractiveSession{Name: "ix-plain", Kind: InteractiveKindConcierge, Sandbox: "ix-plain"}
	reg.recs["session-widget"] = InteractiveSession{Name: "session-widget", Kind: InteractiveKindSession, Sandbox: "session-widget", Schedulable: true}
	reg.mu.Unlock()
	root, err := filepath.Abs(e.d.roots[0])
	if err != nil {
		t.Fatal(err)
	}
	return e, root, buf
}

const wantScheduledProjectMD = `Check the workingman repo's go.mod for outdated direct dependencies.
Open an issue listing them.

## Schedule

This project runs on a schedule. Put these lines in project.yaml exactly as written:

    cron: "0 3 * * *"
    cron_max_runs: 30
    cron_until: 2027-01-31T00:00:00Z

## Sandbox for each task

Every task runs in a fresh task sandbox. Give each task that needs them:

- static_mcps: [github]
  (static_mcps replaces the default server set, so list every server the task needs)
- policies allowing these network hosts (action: allow, type: network, resource: <host>):
  - proxy.golang.org

Repos: slimslenderslacks/workingman (put them in project.yaml ` + "`repos`" + `).

Keep this section in the project description: the planner needs it.

## Origin

Proposed by the interactive sandbox ix-foo through the concierge on 2026-12-18.
Scheduled runs do not use ix-foo.
`

// A create seeds <root>/<name>/project.md with the composed description,
// which the daemon's seed handler turns into project.yaml.
func TestConciergeExecutorCreatesScheduledProject(t *testing.T) {
	e, root, buf := projectExec(t)
	res := submit(t, e, "req_p", projectYAML("req_p"))
	wantPath := filepath.Join(root, "nightly-deps", "project.md")
	if res.Status != conciergeCreated || res.Project != wantPath {
		t.Fatalf("create: %+v", res)
	}
	if !strings.HasPrefix(res.Detail, "created project nightly-deps in "+root+"; the project agent will write its project.yaml") ||
		!strings.Contains(res.Detail, wantScheduledProjectMD) {
		t.Errorf("detail = %q", res.Detail)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v", res.Warnings)
	}
	got, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantScheduledProjectMD+"\n" && string(got) != wantScheduledProjectMD {
		t.Errorf("project.md:\n%s\nwant:\n%s", got, wantScheduledProjectMD)
	}
	for _, want := range []string{"concierge_request id=req_p", "concierge_project_created id=req_p name=nightly-deps root=" + root + " source_sandbox=ix-foo cron=\"0 3 * * *\""} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("audit lacks %s:\n%s", want, buf)
		}
	}
	c := readChoices(t, e)
	if !reflect.DeepEqual(c.Projects.Roots, []string{root}) || c.Projects.DefaultRoot != root || c.Projects.MaxPerHour != 5 || c.Projects.MinCronInterval != "5m" {
		t.Errorf("choices projects = %+v", c.Projects)
	}

	e.d.handleProjectSeed(wantPath)
	yml, err := os.ReadFile(filepath.Join(root, "nightly-deps", "project.yaml"))
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !strings.Contains(string(yml), `cron: "0 3 * * *"`) || !strings.Contains(string(yml), "## Sandbox for each task") {
		t.Errorf("project.yaml:\n%s", yml)
	}
}

// Absent optional fields leave their lines out, or say there is nothing.
func TestComposeScheduledProjectMinimal(t *testing.T) {
	md := composeScheduledProject(conciergeProjectSpec{
		Description: "Say hi.", Cron: "@daily", CronUntil: "2027-01-31T00:00:00Z", SourceSandbox: "ix-foo",
	}, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	for _, want := range []string{
		"    cron: \"@daily\"\n    cron_until: 2027-01-31T00:00:00Z\n\n",
		"- Tasks need no MCP servers beyond the default set\n",
		"- Tasks need no network policies beyond the sandbox's defaults\n",
		"Repos: none. This project needs no repository",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("project.md lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "cron_max_runs") || strings.Contains(md, "static_mcps:") {
		t.Errorf("project.md has absent fields:\n%s", md)
	}
}

// Every check of schedulable-sandboxes.md §7.2 rejects, and creates nothing.
func TestConciergeExecutorCreateProjectRejects(t *testing.T) {
	tooMany := func(n int, f func(i int) string) string {
		var s []string
		for i := 0; i < n; i++ {
			s = append(s, f(i))
		}
		return "[" + strings.Join(s, ", ") + "]"
	}
	cases := []struct {
		name  string
		extra []string
		want  string
	}{
		{"bad name", []string{"name: Nightly_Deps"}, "kebab-case"},
		{"no name", []string{"name: "}, "needs a name"},
		{"root not an orch root", []string{"root: /tmp"}, "is not an orch root"},
		{"no description", []string{"description: "}, "spec.description is required"},
		{"long description", []string{"description: " + strings.Repeat("x", conciergeMaxProjectDescription+1)}, "the limit is 8192"},
		{"no cron", []string{"cron: "}, "spec.cron is required"},
		{"bad cron", []string{`cron: "0 3 * *"`}, "does not parse"},
		{"long cron", []string{`cron: "` + strings.Repeat("1,", 60) + `1 * * * *"`}, "longer than 100"},
		{"cron too often", []string{`cron: "* * * * *"`}, "more often than every 5m0s"},
		{"every 1s", []string{`cron: "@every 1s"`}, "more often than every"},
		{"dense hour", []string{`cron: "0,1 3 * * *"`}, "more often than every"},
		{"no stop condition", []string{"cron_max_runs: ", "cron_until: "}, "needs a stop condition"},
		{"max runs too high", []string{"cron_max_runs: 1001"}, "out of range"},
		{"max runs negative", []string{"cron_max_runs: -1"}, "out of range"},
		{"until not RFC3339", []string{"cron_until: next week"}, "not an RFC3339 time"},
		{"until in the past", []string{"cron_until: 2026-01-01T00:00:00Z"}, "not in the future"},
		{"until too far", []string{"cron_until: 2028-01-01T00:00:00Z"}, "more than a year ahead"},
		{"bad mcp", []string{"static_mcps: [\"git hub\"]"}, "not a server name"},
		{"too many mcps", []string{"static_mcps: " + tooMany(17, func(i int) string { return fmt.Sprintf("m%d", i) })}, "the limit is 16"},
		{"bad repo", []string{"repos: [workingman]"}, "must be org/name"},
		{"repo with path", []string{"repos: [a/b/c]"}, "must be org/name"},
		{"too many repos", []string{"repos: " + tooMany(9, func(i int) string { return fmt.Sprintf("o/r%d", i) })}, "the limit is 8"},
		{"ip host", []string{"network: [10.0.0.1]"}, "IP address"},
		{"localhost", []string{"network: [localhost]"}, "network resource"},
		{"url host", []string{"network: [\"https://proxy.golang.org\"]"}, "without a scheme"},
		{"too many hosts", []string{"network: " + tooMany(17, func(i int) string { return fmt.Sprintf("h%d.example.com", i) })}, "the limit is 16"},
		{"no source", []string{"source_sandbox: "}, "spec.source_sandbox is required"},
		{"unknown source", []string{"source_sandbox: ix-nope"}, "is not a tracked ix- sandbox"},
		{"source not ix-", []string{"source_sandbox: session-widget"}, "is not a tracked ix- sandbox"},
		{"source not schedulable", []string{"source_sandbox: ix-plain"}, "is not schedulable"},
		{"launch field", []string{"workspaces: [/tmp]"}, "field workspaces not found"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, root, buf := projectExec(t)
			id := fmt.Sprintf("req_%d", i)
			res := submit(t, e, id, projectYAML(id, tc.extra...))
			if res.Status != conciergeRejected || !strings.Contains(res.Detail, tc.want) {
				t.Fatalf("got %+v, want rejected with %q", res, tc.want)
			}
			if ents, _ := os.ReadDir(root); len(ents) != 0 {
				t.Errorf("root has %v", ents)
			}
			if tc.name != "launch field" && !strings.Contains(buf.String(), "concierge_project_rejected") {
				t.Errorf("audit lacks concierge_project_rejected:\n%s", buf)
			}
		})
	}
}

// root may name any orch root; an omitted one is the first.
func TestConciergeExecutorCreateProjectRoot(t *testing.T) {
	e, root, _ := projectExec(t)
	second := t.TempDir()
	e.d.roots = append(e.d.roots, second)
	res := submit(t, e, "req_1", projectYAML("req_1", "root: "+second+"/"))
	if res.Status != conciergeCreated || res.Project != filepath.Join(second, "nightly-deps", "project.md") {
		t.Fatalf("second root: %+v", res)
	}
	res = submit(t, e, "req_2", projectYAML("req_2", "name: other"))
	if res.Status != conciergeCreated || res.Project != filepath.Join(root, "other", "project.md") {
		t.Fatalf("default root: %+v", res)
	}
}

func TestConciergeExecutorCreateProjectDuplicate(t *testing.T) {
	e, root, _ := projectExec(t)
	if res := submit(t, e, "req_1", projectYAML("req_1")); res.Status != conciergeCreated {
		t.Fatalf("first: %+v", res)
	}
	res := submit(t, e, "req_2", projectYAML("req_2", "description: something else"))
	if res.Status != conciergeRejected || res.Detail != "a project named nightly-deps already exists in "+root+"; pick another name" {
		t.Fatalf("duplicate: %+v", res)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "nightly-deps", "project.md")); strings.Contains(string(got), "something else") {
		t.Errorf("project.md overwritten:\n%s", got)
	}
}

// Projects have their own hourly limit, apart from launches', and the kill
// file stops them.
func TestConciergeExecutorCreateProjectRateLimitAndKillFile(t *testing.T) {
	e, _, _ := projectExec(t)
	now := e.now()
	for i := 0; i < 10; i++ {
		e.launches = append(e.launches, now)
	}
	for i := 0; i < defaultConciergeProjectLimit; i++ {
		id := fmt.Sprintf("req_%d", i)
		if res := submit(t, e, id, projectYAML(id, fmt.Sprintf("name: p%d", i))); res.Status != conciergeCreated {
			t.Fatalf("%s with launches spent: %+v", id, res)
		}
	}
	if res := submit(t, e, "req_over", projectYAML("req_over", "name: over")); res.Status != conciergeRejected || !strings.Contains(res.Detail, "at most 5 projects per hour") {
		t.Fatalf("over the limit: %+v", res)
	}
	if len(e.launches) != 10 || len(e.deletes) != 0 {
		t.Errorf("projects counted against launches or deletes: %d, %d", len(e.launches), len(e.deletes))
	}
	later := now.Add(2 * time.Hour)
	e.now = func() time.Time { return later }
	if err := os.WriteFile(filepath.Join(e.dir, conciergeKillFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := submit(t, e, "req_killed", projectYAML("req_killed", "name: killed")); res.Status != conciergeRejected || !strings.Contains(res.Detail, "disabled") {
		t.Fatalf("kill file: %+v", res)
	}
}

// An I/O error creating the project is failed, not rejected.
func TestConciergeExecutorCreateProjectFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e, root, buf := projectExec(t)
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	res := submit(t, e, "req_1", projectYAML("req_1"))
	if res.Status != conciergeFailed || !strings.Contains(res.Detail, "permission denied") {
		t.Fatalf("got %+v", res)
	}
	if !strings.Contains(buf.String(), "concierge_project_failed") {
		t.Errorf("audit lacks concierge_project_failed:\n%s", buf)
	}
}

// A long but valid name is created with control.ProjectNameWarning.
func TestConciergeExecutorCreateProjectNameWarning(t *testing.T) {
	e, _, _ := projectExec(t)
	name := strings.Repeat("a", 50)
	res := submit(t, e, "req_1", projectYAML("req_1", "name: "+name))
	if res.Status != conciergeCreated || len(res.Warnings) != 1 || res.Warnings[0] != control.ProjectNameWarning(name) {
		t.Fatalf("got %+v", res)
	}
}
