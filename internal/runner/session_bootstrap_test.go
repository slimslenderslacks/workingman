package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// orderLauncher records, when a tab opens, how many sbx commands had run.
type orderLauncher struct {
	fakeLauncher
	fs       *fakeSbx
	atOpen   [][]string
	sessions []*fakeSession
}

func (l *orderLauncher) Launch(ctx context.Context, spec agent.Spec) (agent.Session, error) {
	l.atOpen = append([][]string{}, l.fs.cmds...)
	_, _ = l.fakeLauncher.Launch(ctx, spec)
	s := &fakeSession{name: spec.Name}
	l.sessions = append(l.sessions, s)
	return s, nil
}

func bootstrapRunner(t *testing.T, fs *fakeSbx) (*Runner, *orderLauncher) {
	t.Helper()
	gwSrv, _ := newGatewayServer(t)
	l := &orderLauncher{fs: fs}
	return &Runner{
		Launcher:      l,
		SbxPath:       "/bin/sbx",
		SessionsRoot:  filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL: gwSrv.URL,
		BootstrapDir:  t.TempDir(),
		sbxRun:        fs.run,
	}, l
}

// The tab opens before the sandbox is set up; LaunchInteractive returns once
// the tab has been handed its attach command.
func TestLaunchInteractiveOpensTabBeforeSetup(t *testing.T) {
	for _, noRecreate := range []bool{false, true} {
		fs := &fakeSbx{}
		r, l := bootstrapRunner(t, fs)
		if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", NoRecreate: noRecreate,
		}); err != nil {
			t.Fatal(err)
		}
		// Only the NoRecreate conflict check (`sbx ls`) may run first.
		for _, c := range l.atOpen {
			if len(c) < 2 || c[1] != "ls" || !noRecreate {
				t.Errorf("noRecreate=%v: sbx %v ran before the tab opened", noRecreate, c)
			}
		}
		if fs.find("create") == nil {
			t.Errorf("sandbox not created after the tab opened: %v", fs.cmds)
		}
		if got := innerCommand(l.last.Command); len(got) < 4 || strings.Join(got[:4], " ") != "/bin/sbx run --name ix-a" {
			t.Errorf("attach command = %v", got)
		}
		progress, _ := os.ReadFile(filepath.Join(l.last.Command[5], "progress"))
		for _, want := range []string{"Waiting for the MCP gateway", "Creating sandbox ix-a", "Attaching to ix-a"} {
			if !strings.Contains(string(progress), want) {
				t.Errorf("progress lacks %q:\n%s", want, progress)
			}
		}
	}
}

// failingCreate is fakeSbx with a failing `sbx create`.
func failingCreate(fs *fakeSbx) func(context.Context, string, ...string) ([]byte, error) {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := fs.run(ctx, name, args...)
		if len(args) > 0 && args[0] == "create" {
			return []byte("no space left"), errors.New("exit status 1")
		}
		return out, err
	}
}

// A setup failure is returned and handed to the tab, which shows it and does
// not attach; a retry closes that tab instead of focusing it.
func TestLaunchInteractiveSetupFailureShownInTab(t *testing.T) {
	fs := &fakeSbx{}
	r, l := bootstrapRunner(t, fs)
	r.sbxRun = failingCreate(fs)
	spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", ExitNotice: "notice"}
	_, err := r.LaunchInteractive(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("err = %v", err)
	}
	cmd := l.last.Command
	if got := innerCommand(cmd); got != nil {
		t.Errorf("a failed setup must hand over no attach command: %v", got)
	}
	if msg := TabSetupError(cmd); !strings.Contains(msg, "no space left") {
		t.Errorf("tab error = %q", msg)
	}
	if !r.failedTabOpen("ix-a") {
		t.Error("failed tab not remembered")
	}

	c := exec.Command(cmd[0], cmd[1:]...)
	c.Stdin = strings.NewReader("\n")
	out, err := c.Output()
	if err != nil {
		t.Errorf("tab script must exit 0: %v", err)
	}
	if s := string(out); !strings.Contains(s, "Setup failed") || !strings.Contains(s, "no space left") || strings.Contains(s, "notice") {
		t.Errorf("tab output = %q", s)
	}

	r.sbxRun = fs.run
	if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if len(l.sessions) != 2 || !l.sessions[0].closed {
		t.Errorf("retry must close the failed tab and open a new one: %d sessions", len(l.sessions))
	}
	if r.failedTabOpen("ix-a") {
		t.Error("failed tab still remembered after a successful retry")
	}
}

// An already-open sandbox tab is focused without setting anything up.
func TestLaunchInteractiveAlreadyOpenSkipsSetup(t *testing.T) {
	fs := &fakeSbx{}
	opener := &fakeTabOpener{}
	r, _ := bootstrapRunner(t, fs)
	r.Launcher = opener
	target, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
	})
	if !errors.As(err, new(*terminal.AlreadyOpenError)) || target != "ix-a" {
		t.Fatalf("target, err = %q, %v", target, err)
	}
	if len(fs.cmds) != 0 {
		t.Errorf("already-open tab must not set up: %v", fs.cmds)
	}
	if left, _ := os.ReadDir(r.BootstrapDir); len(left) != 0 {
		t.Errorf("handoff dir left behind: %v", left)
	}
}

// A tab whose daemon went away mid-setup gives up instead of waiting forever.
func TestBootstrapScriptDaemonGone(t *testing.T) {
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	r := &Runner{BootstrapDir: t.TempDir()}
	b, err := r.newTabBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	b.step("Creating sandbox ix-a…")
	cmd := b.command("", "")
	cmd[6] = strconv.Itoa(dead.Process.Pid)
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Stdin = strings.NewReader("\n")
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); !strings.Contains(s, "Creating sandbox ix-a") || !strings.Contains(s, "daemon exited") {
		t.Errorf("output = %q", s)
	}
}

// Progress written while the tab waits is printed in order, then the attach
// command runs with its arguments intact.
func TestBootstrapScriptStreamsProgress(t *testing.T) {
	r := &Runner{BootstrapDir: t.TempDir()}
	b, err := r.newTabBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	cmd := b.command("banner", "")
	c := exec.Command(cmd[0], cmd[1:]...)
	var out strings.Builder
	c.Stdout = &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	// The tab is already waiting when setup reports.
	b.step("one")
	b.step("two\nlines")
	if err := b.ready([]string{"printf", "[%s]", "it's", "a b", "line\nbreak", ""}); err != nil {
		t.Fatal(err)
	}
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	want := "banner\n\n→ one\n→ two lines\n[it's][a b][line\nbreak][]"
	if out.String() != want {
		t.Errorf("output = %q\nwant     %q", out.String(), want)
	}
}
