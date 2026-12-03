package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/runner"
)

// livenessLauncher is a tab launcher that can say which tabs are open.
type livenessLauncher struct {
	dirTabLauncher
	open map[string]bool
}

func (l *livenessLauncher) IsOpen(name string) bool { return l.open[name] }

var _ agent.Launcher = (*livenessLauncher)(nil)

func openTestConcierge(t *testing.T, name string) (*Daemon, *livenessLauncher) {
	t.Helper()
	d, _, _, _ := newConciergeDaemon(t)
	l := &livenessLauncher{open: map[string]bool{}}
	d.runner.Launcher = l
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{
		Name: name, Model: "haiku", Workspaces: []string{t.TempDir()},
	}); err != nil {
		t.Fatal(err)
	}
	return d, l
}

func TestInteractiveSessionTrackedRunningThenExited(t *testing.T) {
	d, l := openTestConcierge(t, "demo")
	l.open["ix-demo"] = true

	got := d.ListInteractiveSessions()
	if len(got) != 1 {
		t.Fatalf("sessions = %+v, want 1", got)
	}
	s := got[0]
	if s.Name != "ix-demo" || s.Sandbox != "ix-demo" || s.Kind != InteractiveKindConcierge ||
		s.Model != "haiku" || s.Harness != "default" || s.Cwd == "" || len(s.Mounts) != 1 ||
		s.Status != SessionStatusRunning || s.StartedAt.IsZero() {
		t.Errorf("session = %+v", s)
	}

	l.open["ix-demo"] = false
	if got := d.ListInteractiveSessions(); got[0].Status != SessionStatusExited {
		t.Errorf("status after tab closed = %q, want exited", got[0].Status)
	}
}

func TestInteractiveSessionsListedWithACPSessions(t *testing.T) {
	d, l := openTestConcierge(t, "demo")
	l.open["ix-demo"] = true

	infos := d.listAllSessions()
	if len(infos) != 1 {
		t.Fatalf("infos = %+v", infos)
	}
	i := infos[0]
	if !i.Terminal || i.AgentName != "interactive" || i.ID != "interactive:ix-demo" || i.TabName != "ix-demo" ||
		i.SandboxName != "ix-demo" || i.Status != SessionStatusRunning || i.Project != "concierge" {
		t.Errorf("info = %+v", i)
	}
	if i.Mounts[0] == "" {
		t.Errorf("mounts = %v", i.Mounts)
	}

	// A status change is a change the watcher emits.
	l.open["ix-demo"] = false
	if sessionInfoSlicesEqual(infos, d.listAllSessions()) {
		t.Error("running→exited not seen as a change")
	}
}

func TestInteractiveSessionAppearsInSnapshotAndSurvivesRestart(t *testing.T) {
	d, l := openTestConcierge(t, "demo")
	l.open["ix-demo"] = true
	path := d.interactiveReg().path
	if path == "" {
		t.Fatal("registry is not persisted")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if got := d.buildSnapshot(true).InteractiveSessions; len(got) != 1 || got[0].Name != "ix-demo" {
		t.Errorf("snapshot interactive_sessions = %+v", got)
	}

	// A new daemon on the same sessions root reads the file: the tab is gone,
	// so the session is listed as exited.
	d2, _, _, _ := newConciergeDaemon(t)
	d2.runner.SessionsRoot = d.runner.SessionsRoot
	d2.runner.Launcher = &livenessLauncher{open: map[string]bool{}}
	got := d2.ListInteractiveSessions()
	if len(got) != 1 || got[0].Name != "ix-demo" || got[0].Status != SessionStatusExited {
		t.Errorf("after restart = %+v", got)
	}
}

func TestInteractiveSessionLauncherWithoutLivenessIsExited(t *testing.T) {
	d, _, _, _ := newConciergeDaemon(t)
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "demo", Workspaces: []string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	if got := d.ListInteractiveSessions(); len(got) != 1 || got[0].Status != SessionStatusExited {
		t.Errorf("sessions = %+v", got)
	}
}

func TestOpenInteractiveSessionIsTracked(t *testing.T) {
	d, _, projectPath := newDirTabDaemon(t, t.TempDir())
	d.runner.SbxPath = fakeSbx(t, filepath.Join(t.TempDir(), "sbx.log"))
	d.runner.SessionsRoot = filepath.Join(t.TempDir(), "sessions")
	d.runner.Kit, d.runner.Image = "/kits/acp-kit", "acp:1"
	if _, err := d.OpenInteractiveSession(context.Background(), projectPath); err != nil {
		t.Fatal(err)
	}
	got := d.ListInteractiveSessions()
	if len(got) != 1 {
		t.Fatalf("sessions = %+v", got)
	}
	if s := got[0]; s.Kind != InteractiveKindSession || s.WorkStream != "widget" || s.Name != "session-widget" ||
		s.Task != "" || s.Cwd == "" || len(s.Mounts) != 2 {
		t.Errorf("session = %+v", s)
	}
}

// Host shells are not agents.
func TestHostShellTabNotTracked(t *testing.T) {
	d := &Daemon{}
	d.trackInteractive(runner.InteractiveSpec{Name: "orch-widget"}, InteractiveKindSession, "widget", "", false)
	if got := d.ListInteractiveSessions(); len(got) != 0 {
		t.Errorf("sessions = %+v", got)
	}
}

func TestPruneInteractiveDropsExitedWithoutSandbox(t *testing.T) {
	d, l := openTestConcierge(t, "a")
	if _, err := d.OpenConciergeSandbox(context.Background(), ConciergeSandboxRequest{Name: "b", Workspaces: []string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	l.open["ix-a"] = true // open tab: kept even though its sandbox is not listed
	d.pruneInteractiveExcept(map[string]bool{})
	got := d.ListInteractiveSessions()
	if len(got) != 1 || got[0].Name != "ix-a" {
		t.Errorf("after prune = %+v", got)
	}
	d.pruneInteractiveExcept(map[string]bool{"ix-a": true})
	if len(d.ListInteractiveSessions()) != 1 {
		t.Error("session with a live sandbox was pruned")
	}
}

func TestReopenKeepsStartedAtWhenAlreadyOpen(t *testing.T) {
	d, _ := openTestConcierge(t, "demo")
	reg := d.interactiveReg()
	reg.mu.Lock()
	rec := reg.recs["ix-demo"]
	rec.StartedAt = time.Unix(1000, 0)
	reg.recs["ix-demo"] = rec
	reg.mu.Unlock()
	d.trackInteractive(runner.InteractiveSpec{Name: "ix-demo", SandboxName: "ix-demo"}, InteractiveKindConcierge, "", "", true)
	if got := d.ListInteractiveSessions()[0].StartedAt; !got.Equal(time.Unix(1000, 0)) {
		t.Errorf("StartedAt = %v, want unchanged", got)
	}
}
