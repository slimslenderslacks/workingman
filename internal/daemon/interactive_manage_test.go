package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeSbxState is a fake sbx whose `ls --json` reports what its ls.json holds,
// whose `rm` empties it (or fails while rm-fail exists), and which logs every
// call.
type fakeSbxState struct {
	dir, bin, log string
}

func newFakeSbxState(t *testing.T, ls string) *fakeSbxState {
	t.Helper()
	dir := t.TempDir()
	f := &fakeSbxState{dir: dir, bin: filepath.Join(dir, "sbx"), log: filepath.Join(dir, "sbx.log")}
	f.setLS(t, ls)
	script := "#!/bin/sh\necho \"$*\" >> " + f.log + "\n" +
		"[ \"$1\" = ls ] && cat " + filepath.Join(dir, "ls.json") + "\n" +
		"if [ \"$1\" = rm ]; then [ -e " + filepath.Join(dir, "rm-fail") + " ] && { echo boom >&2; exit 1; }; echo '[]' > " + filepath.Join(dir, "ls.json") + "; fi\n" +
		// The in-sandbox steps exec (sbx.RunSteps): every step succeeds.
		"if [ \"$1\" = exec ] && [ \"$7\" = sh ]; then shift 7; while [ $# -ge 3 ]; do printf '\\n@@workingman-step %s 0\\n' \"$1\"; shift 3; done; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(f.bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeSbxState) setLS(t *testing.T, ls string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "ls.json"), []byte(ls), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeSbxState) failRm(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "rm-fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeSbxState) calls(t *testing.T, verb string) []string {
	t.Helper()
	raw, _ := os.ReadFile(f.log)
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, verb+" ") {
			out = append(out, l)
		}
	}
	return out
}

// exitedConcierge opens the concierge sandbox "demo" with the given tab
// launcher state, closes its tab, and points the daemon at a fake sbx that
// lists the sandbox as live.
func exitedConcierge(t *testing.T) (*Daemon, *livenessLauncher, *fakeSbxState, string) {
	t.Helper()
	d, _, _, _ := newConciergeDaemon(t)
	l := &livenessLauncher{open: map[string]bool{}}
	d.runner.Launcher = l
	ws := t.TempDir()
	fs := newFakeSbxState(t, `[{"name":"ix-demo","workspaces":["`+ws+`"]}]`)
	d.runner.SbxPath = fs.bin
	off := false
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name: "demo", Model: "haiku", StaticMCPs: []string{"github"}, DynamicMCPs: &off, Workspaces: []string{ws},
	}); err != nil {
		t.Fatal(err)
	}
	return d, l, fs, ws
}

func TestRestartInteractiveSessionReopensExistingSandbox(t *testing.T) {
	d, l, fs, ws := exitedConcierge(t)
	launches := len(l.specs)
	if got := d.ListInteractiveSessions(); got[0].Status != SessionStatusExited {
		t.Fatalf("status = %q, want exited", got[0].Status)
	}

	target, err := d.RestartInteractiveSession(context.Background(), "ix-demo")
	if err != nil {
		t.Fatal(err)
	}
	if target != "ix-demo" || len(l.specs) != launches+1 {
		t.Fatalf("target = %q, launches = %d, want one more than %d", target, len(l.specs), launches)
	}
	spec := l.specs[len(l.specs)-1]
	cmd := tabCommand(spec)
	for _, want := range []string{" run --name ix-demo", "--resume " + sessionUUID("concierge/demo"), "--model haiku", "Remove it manually"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("restart command lacks %q:\n%s", want, cmd)
		}
	}
	if spec.Workspace != ws || spec.Title != "ix-demo" {
		t.Errorf("spec workspace/title = %q/%q", spec.Workspace, spec.Title)
	}
	// The existing sandbox is reused: only the first open may have created it.
	if got := fs.calls(t, "create"); len(got) != 0 {
		t.Errorf("restart created a sandbox: %v", got)
	}
	if got := fs.calls(t, "rm"); len(got) != 0 {
		t.Errorf("restart removed a sandbox: %v", got)
	}
}

func TestRestartInteractiveSessionKeepsMCPChoice(t *testing.T) {
	d, _, _, _ := exitedConcierge(t)
	rec, err := d.interactiveRecord("ix-demo")
	if err != nil {
		t.Fatal(err)
	}
	spec := restartSpec(rec)
	if len(spec.StaticMCPs) != 1 || spec.StaticMCPs[0] != "github" || spec.DynamicMCPs == nil || *spec.DynamicMCPs || !spec.NoRecreate || spec.Harness != "" {
		t.Errorf("spec = %+v", spec)
	}
}

func TestRestartTaskSessionConversationAndTitle(t *testing.T) {
	spec := restartSpec(InteractiveSession{Name: "session-widget-t1", Kind: InteractiveKindTask, Sandbox: "session-widget-t1", WorkStream: "widget", Task: "t1", Harness: "default", Model: "default", Mounts: []string{"/w"}, Cwd: "/w"})
	if spec.ClaudeSessionID != sessionUUID("widget/t1") || spec.Title != "widget t1" {
		t.Errorf("spec = %+v", spec)
	}
	spec = restartSpec(InteractiveSession{Name: "session-widget", Kind: InteractiveKindSession, Sandbox: "session-widget", WorkStream: "widget", Harness: "default", Model: "default", Mounts: []string{"/w"}, Cwd: "/w"})
	if spec.ClaudeSessionID != sessionUUID("widget") || spec.Title != "widget" {
		t.Errorf("spec = %+v", spec)
	}
}

func TestRestartInteractiveSessionErrors(t *testing.T) {
	d, l, fs, _ := exitedConcierge(t)
	ctx := context.Background()
	if _, err := d.RestartInteractiveSession(ctx, "nope"); !errors.Is(err, ErrInteractiveNotFound) {
		t.Errorf("unknown name: err = %v", err)
	}

	// Sandbox gone: nothing to resume, and nothing launched.
	fs.setLS(t, `[]`)
	launches := len(l.specs)
	if _, err := d.RestartInteractiveSession(ctx, "ix-demo"); !errors.Is(err, ErrInteractiveSandboxGone) {
		t.Errorf("gone sandbox: err = %v", err)
	}
	if len(l.specs) != launches {
		t.Error("a tab was launched for a sandbox that is gone")
	}
}

func TestDeleteInteractiveSessionRemovesSandboxAndRecord(t *testing.T) {
	d, _, fs, _ := exitedConcierge(t)
	if err := d.DeleteInteractiveSession(context.Background(), "ix-demo"); err != nil {
		t.Fatal(err)
	}
	if got := fs.calls(t, "rm"); len(got) != 1 || got[0] != "rm --force ix-demo" {
		t.Errorf("sbx rm calls = %v", got)
	}
	if got := d.ListInteractiveSessions(); len(got) != 0 {
		t.Errorf("sessions after delete = %+v", got)
	}
	if got := d.interactiveReg().path; got != "" {
		raw, err := os.ReadFile(got)
		if err != nil || strings.Contains(string(raw), "ix-demo") {
			t.Errorf("registry file still names the session (err %v):\n%s", err, raw)
		}
	}
	if err := d.DeleteInteractiveSession(context.Background(), "ix-demo"); !errors.Is(err, ErrInteractiveNotFound) {
		t.Errorf("second delete: err = %v", err)
	}
}

func TestDeleteInteractiveSessionRefusesRunning(t *testing.T) {
	d, l, fs, _ := exitedConcierge(t)
	l.open["ix-demo"] = true
	if err := d.DeleteInteractiveSession(context.Background(), "ix-demo"); !errors.Is(err, ErrInteractiveRunning) {
		t.Fatalf("err = %v, want ErrInteractiveRunning", err)
	}
	if got := fs.calls(t, "rm"); len(got) != 0 || len(d.ListInteractiveSessions()) != 1 {
		t.Errorf("running session was touched: rm=%v", got)
	}
}

func TestDeleteInteractiveSessionKeepsRecordWhenRmFails(t *testing.T) {
	d, _, fs, _ := exitedConcierge(t)
	fs.failRm(t)
	if err := d.DeleteInteractiveSession(context.Background(), "ix-demo"); err == nil {
		t.Fatal("expected the sbx rm failure")
	}
	if got := d.ListInteractiveSessions(); len(got) != 1 {
		t.Errorf("record dropped although the sandbox is still there: %+v", got)
	}
}

func TestDeleteInteractiveSessionSandboxAlreadyGone(t *testing.T) {
	d, _, fs, _ := exitedConcierge(t)
	fs.setLS(t, `[]`)
	if err := d.DeleteInteractiveSession(context.Background(), "ix-demo"); err != nil {
		t.Fatal(err)
	}
	if got := fs.calls(t, "rm"); len(got) != 0 {
		t.Errorf("rm of a missing sandbox: %v", got)
	}
	if len(d.ListInteractiveSessions()) != 0 {
		t.Error("record kept")
	}
}

func TestInteractiveAPIActions(t *testing.T) {
	d, l, _, _ := exitedConcierge(t)
	src := apiSource{d: d}
	ctx := context.Background()

	if _, err := src.RestartInteractive(ctx, api.WriteRequest{}, "nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("restart unknown: %v", err)
	}
	if _, err := src.DeleteInteractive(ctx, api.WriteRequest{}, "nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("delete unknown: %v", err)
	}
	res, err := src.RestartInteractive(ctx, api.WriteRequest{}, "ix-demo")
	if err != nil || res.Noop {
		t.Fatalf("restart: %+v, %v", res, err)
	}
	l.open["ix-demo"] = true
	if _, err := src.DeleteInteractive(ctx, api.WriteRequest{}, "ix-demo"); !errors.Is(err, api.ErrInvalidState) {
		t.Errorf("delete running: %v", err)
	}
	l.open["ix-demo"] = false
	res, err = src.DeleteInteractive(ctx, api.WriteRequest{}, "ix-demo")
	if err != nil {
		t.Fatal(err)
	}
	if body, ok := res.Body.(InteractiveDeleted); !ok || !body.Deleted || body.Sandbox != "ix-demo" {
		t.Errorf("body = %+v", res.Body)
	}
}

// A restarted session opens the way it was first opened: the placement is
// recorded with the session and handed back to the terminal.
func TestRestartInteractiveSessionKeepsPlacement(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	l := &placedLauncher{}
	d.runner.Launcher = l
	ws := t.TempDir()
	fs := newFakeSbxState(t, `[{"name":"ix-demo","workspaces":["`+ws+`"]}]`)
	d.runner.SbxPath = fs.bin
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name: "demo", Workspaces: []string{ws}, Placement: "panel",
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := d.interactiveRecord("ix-demo")
	if err != nil || rec.Placement != terminal.PlacementPanel {
		t.Fatalf("record placement = %q, %v; want panel", rec.Placement, err)
	}
	// The daemon's default changing later does not move a restarted session.
	d.concierge = &conciergeAgent{}
	if err := d.SetConciergePlacement(terminal.PlacementTab); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RestartInteractiveSession(context.Background(), "ix-demo"); err != nil {
		t.Fatal(err)
	}
	if want := []terminal.Placement{terminal.PlacementPanel, terminal.PlacementPanel}; !reflect.DeepEqual(l.placements, want) {
		t.Errorf("placements = %q, want %q", l.placements, want)
	}
	if spec := restartSpec(InteractiveSession{Name: "s", Kind: InteractiveKindSession, Harness: "default"}); spec.Placement != terminal.PlacementDefault {
		t.Errorf("a record without a placement restarts with %q", spec.Placement)
	}
}
