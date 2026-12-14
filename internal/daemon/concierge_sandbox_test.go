package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/terminal"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// newConciergeDaemon builds a daemon whose runner launches through a fake sbx
// (logged to the returned path) and a recording tab launcher.
func newConciergeDaemon(t *testing.T) (*Daemon, *dirTabLauncher, *bytes.Buffer, string) {
	t.Helper()
	buf := &bytes.Buffer{}
	launcher := &dirTabLauncher{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf))
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "sbx.log")
	d.runner = &runner.Runner{
		Launcher:     launcher,
		Workspaces:   workspace.NewStub(t.TempDir()),
		Audit:        audit.New(buf),
		SbxPath:      fakeSbx(t, log),
		SessionsRoot: filepath.Join(t.TempDir(), "sessions"),
		Kit:          "/kits/acp-kit",
		Image:        "acp:1",
	}
	return d, launcher, buf, log
}

func TestOpenConciergeSandboxOpensIxTab(t *testing.T) {
	d, launcher, buf, log := newConciergeDaemon(t)
	ws := t.TempDir()
	other := t.TempDir()
	off := false

	target, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name:        "demo",
		Model:       "haiku",
		StaticMCPs:  []string{"github"},
		DynamicMCPs: &off,
		Workspaces:  []string{ws, other},
	})
	if err != nil {
		t.Fatal(err)
	}
	if target != "ix-demo" || len(launcher.specs) != 1 {
		t.Fatalf("target = %q, specs = %v", target, launcher.specs)
	}
	spec := launcher.specs[0]
	if spec.Workspace != ws {
		t.Errorf("cwd = %q, want %q", spec.Workspace, ws)
	}
	cmd := tabCommand(spec)
	// A sandbox just created has no transcript: the conversation starts, with
	// no probe for one to resume.
	for _, want := range []string{" run --name ix-demo", "--session-id " + sessionUUID("concierge/demo"), "--model haiku", "built by the concierge"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command lacks %q:\n%s", want, cmd)
		}
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var create string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "create ") {
			create = l
		}
	}
	for _, want := range []string{"create claude --name ix-demo", "--kit /kits/acp-kit", "-t acp:1", ws + " " + other} {
		if !strings.Contains(create, want) {
			t.Errorf("sbx create lacks %q: %s", want, create)
		}
	}
	if !strings.Contains(buf.String(), "interactive_open") || !strings.Contains(buf.String(), "concierge") {
		t.Errorf("audit lacks the open event:\n%s", buf)
	}
}

// The codex harness builds a codex sandbox from the codex image — no claude
// kit, no claude conversation id — and attaches with codex's --model.
func TestOpenConciergeSandboxCodex(t *testing.T) {
	d, launcher, _, log := newConciergeDaemon(t)
	d.runner.CodexImage = "codex:2"
	ws := t.TempDir()
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name: "cdx", Harness: " codex-acp ", Model: "gpt-6.1-sol", Workspaces: []string{ws},
	}); err != nil {
		t.Fatal(err)
	}
	if len(launcher.specs) != 1 {
		t.Fatalf("specs = %v", launcher.specs)
	}
	cmd := tabCommand(launcher.specs[0])
	if !strings.Contains(cmd, " run --name ix-cdx") || !strings.Contains(cmd, "-- --model gpt-6.1-sol") || strings.Contains(cmd, "--session-id") {
		t.Errorf("attach command:\n%s", cmd)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var create string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "create ") {
			create = l
		}
	}
	if !strings.Contains(create, "create codex --name ix-cdx") || !strings.Contains(create, "-t codex:2") || strings.Contains(create, "--kit") {
		t.Errorf("sbx create = %s", create)
	}
}

// A reused sandbox built for the other agent is a conflict: nothing is
// removed unless the request says Replace.
func TestOpenConciergeSandboxAgentConflict(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	ws := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "sbx.log")
	bin := filepath.Join(t.TempDir(), "sbx")
	// Lists ix-demo with the same mounts until it is removed; the agent probe
	// says claude.
	gone := filepath.Join(t.TempDir(), "gone")
	script := "#!/bin/sh\necho \"$*\" >> " + logPath + "\n" +
		"[ \"$1\" = rm ] && touch " + gone + "\n" +
		"[ \"$1\" = ls ] && { [ -e " + gone + " ] && echo '[]' || echo '[{\"name\":\"ix-demo\",\"workspaces\":[\"" + ws + "\"]}]'; }\n" +
		"if [ \"$1\" = exec ] && [ \"$7\" = sh ]; then shift 7; while [ $# -ge 3 ]; do [ \"$1\" = agent ] && echo claude; printf '\\n@@workingman-step %s 0\\n' \"$1\"; shift 3; done; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.runner.SbxPath = bin

	_, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Harness: "codex-acp", Workspaces: []string{ws}})
	var conflict *runner.SandboxConflictError
	if !errors.As(err, &conflict) || conflict.ExistingAgent != "claude" || conflict.WantedAgent != "codex" {
		t.Fatalf("err = %v, want an agent SandboxConflictError", err)
	}
	if raw, _ := os.ReadFile(logPath); strings.Contains(string(raw), "rm ") || strings.Contains(string(raw), "create ") {
		t.Errorf("sandbox changed without Replace:\n%s", raw)
	}

	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Harness: "codex-acp", Workspaces: []string{ws}, Replace: true}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(logPath); !strings.Contains(string(raw), "rm --force ix-demo") || !strings.Contains(string(raw), "create codex --name ix-demo") {
		t.Errorf("Replace did not recreate the sandbox as codex:\n%s", raw)
	}
}

func TestOpenConciergeSandboxRejectsBadRequests(t *testing.T) {
	ws := t.TempDir()
	file := filepath.Join(ws, "f")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	many := make([]string, 9)
	for i := range many {
		many[i] = ws
	}
	base := func() ConciergeSandboxRequest {
		return ConciergeSandboxRequest{Name: "demo", Workspaces: []string{ws}}
	}
	cases := []struct {
		name string
		mod  func(*ConciergeSandboxRequest)
		want string
	}{
		{"empty name", func(r *ConciergeSandboxRequest) { r.Name = "" }, "invalid sandbox name"},
		{"upper case", func(r *ConciergeSandboxRequest) { r.Name = "Demo" }, "invalid sandbox name"},
		{"underscore", func(r *ConciergeSandboxRequest) { r.Name = "a_b" }, "invalid sandbox name"},
		{"slash", func(r *ConciergeSandboxRequest) { r.Name = "../x" }, "invalid sandbox name"},
		{"prefix", func(r *ConciergeSandboxRequest) { r.Name = "ix-demo" }, "invalid sandbox name"},
		{"unknown harness", func(r *ConciergeSandboxRequest) { r.Harness = "nope" }, "unknown harness"},
		{"bad model", func(r *ConciergeSandboxRequest) { r.Model = "a b;rm" }, "invalid model"},
		{"bad mcp", func(r *ConciergeSandboxRequest) { r.StaticMCPs = []string{"a/b"} }, "invalid MCP"},
		{"too many mcps", func(r *ConciergeSandboxRequest) { r.StaticMCPs = make([]string, 17) }, "too many static MCPs"},
		{"no workspaces", func(r *ConciergeSandboxRequest) { r.Workspaces = nil }, "at least one workspace"},
		{"too many workspaces", func(r *ConciergeSandboxRequest) { r.Workspaces = many }, "too many workspaces"},
		{"relative path", func(r *ConciergeSandboxRequest) { r.Workspaces = []string{"rel/dir"} }, "not an absolute path"},
		{"missing dir", func(r *ConciergeSandboxRequest) { r.Workspaces = []string{filepath.Join(ws, "gone")} }, "does not exist"},
		{"file not dir", func(r *ConciergeSandboxRequest) { r.Workspaces = []string{file} }, "does not exist"},
		{"cwd outside", func(r *ConciergeSandboxRequest) { r.Cwd = t.TempDir() }, "not one of the workspaces"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, launcher, buf, log := newConciergeDaemon(t)
			req := base()
			c.mod(&req)
			_, err := d.OpenConciergeSandbox(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
			if len(launcher.specs) != 0 {
				t.Errorf("no tab should open; got %v", launcher.specs)
			}
			if _, err := os.Stat(log); err == nil {
				t.Error("sbx must not run for a rejected request")
			}
			if !strings.Contains(buf.String(), "concierge_rejected") {
				t.Errorf("rejection not audited:\n%s", buf)
			}
		})
	}
}

func TestOpenConciergeSandboxNormalizesWorkspaces(t *testing.T) {
	d, launcher, _, _ := newConciergeDaemon(t)
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	// Duplicates and unclean paths collapse; cwd may be a later workspace.
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name:       "demo",
		Workspaces: []string{ws, ws + "/./", sub},
		Cwd:        sub + "/",
	}); err != nil {
		t.Fatal(err)
	}
	if got := launcher.specs[0].Workspace; got != sub {
		t.Errorf("cwd = %q, want %q", got, sub)
	}
}

func TestOpenConciergeSandboxNeedsRunner(t *testing.T) {
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(&bytes.Buffer{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "x"}); err == nil || !strings.Contains(err.Error(), "need a runner") {
		t.Errorf("err = %v", err)
	}
}

// openerLauncher is a launcher that also implements the runner's tabOpener, so
// it can report a tab that is already open.
type openerLauncher struct{ dirTabLauncher }

func (l *openerLauncher) Open(_ context.Context, spec agent.Spec) (*terminal.TabSession, error) {
	return nil, &terminal.AlreadyOpenError{Name: spec.Name, Title: spec.Title}
}

func TestOpenConciergeSandboxAlreadyOpen(t *testing.T) {
	d, _, buf, _ := newConciergeDaemon(t)
	d.runner.Launcher = &openerLauncher{}
	target, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Workspaces: []string{t.TempDir()}})
	var already *terminal.AlreadyOpenError
	if !errors.As(err, &already) {
		t.Fatalf("err = %v, want AlreadyOpenError", err)
	}
	if target != "ix-demo" {
		t.Errorf("target = %q", target)
	}
	if !strings.Contains(buf.String(), "concierge_already_open") {
		t.Errorf("already-open not audited:\n%s", buf)
	}
}

// An existing sandbox with different mounts is not removed unless the request
// says Replace.
func TestOpenConciergeSandboxConflictAndReplace(t *testing.T) {
	d, launcher, _, _ := newConciergeDaemon(t)
	ws := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "sbx.log")
	bin := filepath.Join(t.TempDir(), "sbx")
	script := "#!/bin/sh\necho \"$*\" >> " + logPath + "\n[ \"$1\" = ls ] && echo '[{\"name\":\"ix-demo\",\"workspaces\":[\"/elsewhere\"]}]'\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.runner.SbxPath = bin

	_, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Workspaces: []string{ws}})
	var conflict *runner.SandboxConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want SandboxConflictError", err)
	}
	if raw, _ := os.ReadFile(logPath); strings.Contains(string(raw), "rm ") {
		t.Errorf("sandbox removed without Replace:\n%s", raw)
	}
	if len(launcher.specs) != 0 {
		t.Errorf("no tab should open; got %v", launcher.specs)
	}

	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Workspaces: []string{ws}, Replace: true}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(logPath); !strings.Contains(string(raw), "rm --force ix-demo") {
		t.Errorf("Replace did not remove the sandbox:\n%s", raw)
	}
}

// failingLauncher's tab open always fails, like a terminal that refuses.
type failingLauncher struct{ openerLauncher }

func (l *failingLauncher) Open(context.Context, agent.Spec) (*terminal.TabSession, error) {
	return nil, errors.New("ghostty: open tab \"ix-slim\": boom")
}

func TestOpenConciergeSandboxTabFailureSuggestsAttachCommand(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	d.runner.Launcher = &failingLauncher{}
	_, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "slim", Workspaces: []string{t.TempDir()}})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"boom", "to attach by hand", " run --name ix-slim"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}
