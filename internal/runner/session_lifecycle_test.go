package runner

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// lifecycleLines records a runner's `sandbox lifecycle:` lines on a clock
// that advances 5ms per read.
type lifecycleLines struct {
	mu    sync.Mutex
	lines []string
	now   time.Time
}

func recordLifecycle(r *Runner) *lifecycleLines {
	l := &lifecycleLines{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	r.lifecycleNow = func() time.Time {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.now = l.now.Add(5 * time.Millisecond)
		return l.now
	}
	r.lifecycleLogf = func(format string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, fmt.Sprintf(format, args...))
	}
	return l
}

func (l *lifecycleLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// with returns the first line holding every one of fields, "" when none.
func (l *lifecycleLines) with(fields ...string) string {
	for _, line := range l.all() {
		ok := true
		for _, f := range fields {
			ok = ok && strings.Contains(line+" ", " "+f+" ")
		}
		if ok {
			return line
		}
	}
	return ""
}

// A sandboxed interactive launch logs one line per phase and per sbx command,
// all under one id, the tab-visible and handoff milestones, and the total.
func TestLaunchInteractiveLogsLifecycle(t *testing.T) {
	fs := &fakeSbx{}
	r, _ := bootstrapRunner(t, fs)
	l := recordLifecycle(r)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", ClaudeSessionID: "id-1",
	}); err != nil {
		t.Fatal(err)
	}
	lines := l.all()
	if len(lines) == 0 || !strings.Contains(lines[0], "event=begin") {
		t.Fatalf("no begin line: %v", lines)
	}
	id := strings.Fields(strings.TrimPrefix(lines[0], lifecycle.Prefix))[0]
	for _, line := range lines {
		if !strings.HasPrefix(line, lifecycle.Prefix+" "+id+" ") {
			t.Errorf("line not under %s: %s", id, line)
		}
	}
	for _, want := range [][]string{
		{"event=phase", "phase=close_failed_tab", "outcome=ok"},
		{"event=phase", "phase=tab_open", "outcome=ok"},
		{"event=mark", "phase=tab_visible"},
		{"event=phase", "phase=gateway_wait", "outcome=ok"},
		{"event=cmd", "phase=sbx:secret:ls", "in=llm_secret_check", "outcome=ok"},
		{"event=cmd", "phase=sbx:ls", "in=sandbox_list"},
		{"event=phase", "phase=gateway_prepare"},
		{"event=cmd", "phase=sbx:create", "in=sandbox_create", "outcome=ok"},
		{"event=phase", "phase=sandbox_create", "sandbox=ix-a", "outcome=ok"},
		{"event=cmd", "phase=sbx:policy:allow", "in=policy_apply"},
		{"event=phase", "phase=gateway_save"},
		{"event=phase", "phase=sandbox_ensure", "outcome=ok"},
		{"event=cmd", "phase=sbx:exec", "in=sandbox_prepare", "outcome=ok"},
		{"event=phase", "phase=sandbox_prepare", "outcome=ok"},
		{"event=phase", "phase=handoff", "outcome=ok"},
		{"event=mark", "phase=attach_handed"},
		{"event=end", "phase=total", "outcome=ok"},
	} {
		if l.with(want...) == "" {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	// A just-created sandbox: the minted gateway is used as is (no Ensure),
	// and there is no transcript to probe; one policy call, one exec.
	for _, gone := range []string{"phase=gateway_ensure", "phase=session_args"} {
		if l.with(gone) != "" {
			t.Errorf("unexpected %s on create:\n%s", gone, strings.Join(lines, "\n"))
		}
	}
	if n := strings.Count(strings.Join(lines, "\n"), "phase=sbx:policy:allow"); n != 1 {
		t.Errorf("%d policy calls, want 1", n)
	}
	if n := strings.Count(strings.Join(lines, "\n"), "phase=sbx:exec"); n != 1 {
		t.Errorf("%d sbx exec calls, want 1", n)
	}
	if _, steps := fs.stepsCmd(); strings.Join(steps, ",") != stepPersistEnv {
		t.Errorf("steps = %v, want only %s", steps, stepPersistEnv)
	}
	for _, line := range lines {
		if strings.Contains(line, "MCP_URL") || strings.Contains(line, "/ws") {
			t.Errorf("argv leaked into the log: %s", line)
		}
	}
	// The tab is visible before the sandbox is created.
	if strings.Index(strings.Join(lines, "\n"), "phase=tab_visible") > strings.Index(strings.Join(lines, "\n"), "phase=sbx:create") {
		t.Errorf("tab_visible after sbx create:\n%s", strings.Join(lines, "\n"))
	}
}

// Reopening a sandbox: the recorded gateway is checked (gateway_ensure), and
// the env file, the signing check and the transcript probe share one exec.
func TestLaunchInteractiveReuseLogsLifecycle(t *testing.T) {
	fs := &fakeSbx{ls: `[{"name":"ix-a","workspaces":["/ws"]}]`, resume: true}
	r, launcher := bootstrapRunner(t, fs)
	l := recordLifecycle(r)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", ClaudeSessionID: "id-1",
		Signing: gitsign.Single(testSigningKey),
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]string{
		{"event=cmd", "phase=sbx:policy:allow", "in=policy_reapply"},
		{"event=phase", "phase=gateway_ensure", "outcome=ok"},
		{"event=cmd", "phase=sbx:exec", "in=sandbox_prepare", "outcome=ok"},
		{"event=phase", "phase=sandbox_prepare", "outcome=ok"},
	} {
		if l.with(want...) == "" {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(l.all(), "\n"))
		}
	}
	if n := strings.Count(strings.Join(l.all(), "\n"), "phase=sbx:exec"); n != 1 {
		t.Errorf("%d sbx exec calls, want 1", n)
	}
	if _, steps := fs.stepsCmd(); strings.Join(steps, ",") != "persist_env,ssh_agent,agent,transcript" {
		t.Errorf("steps = %v", steps)
	}
	argv := innerCommand(launcher.last.Command)
	if s := strings.Join(argv, " "); !strings.HasSuffix(s, "-- --resume id-1") || !strings.Contains(s, "GIT_CONFIG_VALUE_0="+testSigningKey) {
		t.Errorf("attach = %s", s)
	}
}

// A failed setup ends the trace with the error, on the phase that failed.
func TestLaunchInteractiveLogsLifecycleFailure(t *testing.T) {
	fs := &fakeSbx{}
	r, _ := bootstrapRunner(t, fs)
	r.sbxRun = failingCreate(fs)
	l := recordLifecycle(r)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
	}); err == nil {
		t.Fatal("want an error")
	}
	if l.with("event=phase", "phase=sandbox_create", "outcome=error") == "" {
		t.Errorf("sandbox_create not logged as failed:\n%s", strings.Join(l.all(), "\n"))
	}
	end := l.with("event=end")
	if !strings.Contains(end, "outcome=error") || !strings.Contains(end, "no space left") {
		t.Errorf("end line = %q", end)
	}
	if l.with("phase=attach_handed") != "" {
		t.Error("attach_handed on a failed setup")
	}
}

// A trace the caller put in the context is the one continued: no second
// begin line, the caller's id throughout.
func TestLaunchInteractiveContinuesCallerTrace(t *testing.T) {
	fs := &fakeSbx{}
	r, _ := bootstrapRunner(t, fs)
	l := recordLifecycle(r)
	tr := lifecycle.New(lifecycle.Options{ID: "lc-caller", Kind: "concierge", Now: r.lifecycleNow, Logf: r.lifecycleLogf})
	if _, err := r.LaunchInteractive(lifecycle.With(context.Background(), tr), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
	}); err != nil {
		t.Fatal(err)
	}
	begins := 0
	for _, line := range l.all() {
		if !strings.Contains(line, " id=lc-caller ") || !strings.Contains(line, " kind=concierge ") {
			t.Errorf("line not on the caller's trace: %s", line)
		}
		if strings.Contains(line, "event=begin") {
			begins++
		}
	}
	if begins != 1 {
		t.Errorf("%d begin lines, want 1", begins)
	}
}

// tab_attached is marked once the tab has taken its attach command, i.e.
// removed its handoff directory.
func TestTabPickupMarked(t *testing.T) {
	defer func(p time.Duration) { tracePickupPoll = p }(tracePickupPoll)
	tracePickupPoll = time.Millisecond
	r := &Runner{BootstrapDir: t.TempDir()}
	l := recordLifecycle(r)
	_, tr := r.lifecycleTrace(context.Background(), "interactive", "ix-a")
	boot, err := r.newTabBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	boot.watchPickup(tr)
	time.Sleep(5 * time.Millisecond)
	if l.with("phase=tab_attached") != "" {
		t.Fatal("tab_attached before the tab took its command")
	}
	_ = os.RemoveAll(boot.dir)
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if l.with("event=mark", "phase=tab_attached") != "" {
			return
		}
	}
	t.Fatalf("tab_attached never marked: %v", l.all())
}

// A task launch over ACP logs the runner's phases and hands the trace to the
// acp-wrapper (--lifecycle-id/-start, and --lifecycle-log when set); its end
// is the wrapper's to log, once the agent is ready.
func TestACPLaunchHandsLifecycleToWrapper(t *testing.T) {
	orchDir := t.TempDir()
	projectPath := orchDir + "/project.yaml"
	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(t.TempDir()),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Image:        "acp:1",
		SessionsRoot: t.TempDir(),
		LifecycleLog: "/var/log/daemon.log",
	}
	l := recordLifecycle(r)
	if _, err := r.Start(context.Background(), Plan{
		Kind: agent.TaskAgent, Branch: "feat-x", ProjectPath: projectPath, TaskName: "first",
		TaskPath: orchDir + "/tasks/first.yaml",
	}); err != nil {
		t.Fatal(err)
	}
	cmd := acp.last.Command
	id := argValue(cmd, "--lifecycle-id")
	if !strings.HasPrefix(id, "lc-") || argValue(cmd, "--lifecycle-log") != "/var/log/daemon.log" {
		t.Fatalf("wrapper argv lacks the trace: %v", cmd)
	}
	if _, err := time.Parse(time.RFC3339Nano, argValue(cmd, "--lifecycle-start")); err != nil {
		t.Fatalf("--lifecycle-start: %v", err)
	}
	for _, want := range [][]string{
		{"id=" + id, "event=begin", "kind=task"},
		{"id=" + id, "phase=workspace_resolve", "outcome=ok"},
		{"id=" + id, "phase=instructions_write", "outcome=ok"},
		{"id=" + id, "phase=session_record", "outcome=ok"},
		{"id=" + id, "phase=wrapper_spawn", "outcome=ok"},
	} {
		if l.with(want...) == "" {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(l.all(), "\n"))
		}
	}
	if l.with("event=end") != "" {
		t.Errorf("the runner ended a trace the wrapper continues:\n%s", strings.Join(l.all(), "\n"))
	}
}
