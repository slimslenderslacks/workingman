package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/runner"
)

// giLauncher is a fake ACP launcher recording the GitHub-issue launches.
type giLauncher struct {
	mu       sync.Mutex
	specs    []agent.Spec
	sessions []*stubSession
}

func (l *giLauncher) Launch(_ context.Context, spec agent.Spec) (agent.Session, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := newStubSession(spec.Name)
	if spec.Kind == agent.GithubIssueAgent {
		l.specs = append(l.specs, spec)
		l.sessions = append(l.sessions, s)
	}
	return ctxClosingSession{s}, nil
}

func (l *giLauncher) launches() []agent.Spec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]agent.Spec(nil), l.specs...)
}

func (l *giLauncher) started() []*stubSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*stubSession(nil), l.sessions...)
}

type giHarness struct {
	d        *Daemon
	launcher *giLauncher
	conv     *fakeStepUpConv
	buf      *safeBuf
	base     string
	roots    []string
	cancel   context.CancelFunc
	done     chan struct{}
}

func giRunner(base string, l *giLauncher, a *audit.Logger, gateway string) *runner.Runner {
	return &runner.Runner{
		Launcher:      spawningLauncher{},
		AcpLauncher:   l,
		Kit:           "kit",
		SessionsRoot:  filepath.Join(base, "sessions"),
		MCPGatewayURL: gateway,
		Audit:         a,
	}
}

func newGIHarness(t *testing.T, cfg GithubIssueAgentConfig, gateway string) *giHarness {
	t.Helper()
	base := t.TempDir()
	l := &giLauncher{}
	buf := &safeBuf{}
	a := audit.New(buf)
	conv := &fakeStepUpConv{events: make(chan acpchat.Event)}
	if cfg.Repos == nil {
		cfg.Repos = []string{"acme/widgets", "acme/gadgets"}
	}
	cfg.MinBackoff, cfg.MaxBackoff = 10*time.Millisecond, 40*time.Millisecond
	if cfg.Interval == 0 {
		cfg.Interval = time.Hour
	}
	cfg.Attach = func(context.Context, string, acpchat.Options) (GithubIssueConversation, error) { return conv, nil }
	roots := []string{t.TempDir(), t.TempDir()}
	d, err := newDaemon(t, roots, a,
		WithRunner(giRunner(base, l, a, gateway)),
		WithStateFile(filepath.Join(base, "state", "snapshot.json"), 0),
		WithRuntimeInfo(RuntimeInfo{AuditLog: filepath.Join(base, "logs", "audit.log")}),
		WithGithubIssueAgent(cfg),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &giHarness{d: d, launcher: l, conv: conv, buf: buf, base: base, roots: roots}
}

func (h *giHarness) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan struct{})
	go func() {
		_ = h.d.Run(ctx)
		close(h.done)
	}()
	t.Cleanup(func() {
		if h.cancel != nil {
			h.cancel()
			<-h.done
		}
	})
}

const giGateway = "http://localhost:3333"

func TestGithubIssueAgentStartsWithItsPlan(t *testing.T) {
	h := newGIHarness(t, GithubIssueAgentConfig{}, giGateway)
	h.run(t)
	eventually(t, "github-issue agent tracked", func() bool { return h.d.hasSession(githubIssueSessionKey) })

	specs := h.launcher.launches()
	if len(specs) != 1 {
		t.Fatalf("launches = %d, want 1", len(specs))
	}
	joined := strings.Join(specs[0].Command, " ") + " "
	scratch := filepath.Join(h.base, "github-issue-agent")
	for _, want := range []string{
		"--persistent", "--kind github-issue", "--sandbox github-issue", "--session-id github-issue-agent",
		"--require-okta-gateway", "--mcp-server github ", "--mcp-server post-office ",
		"--workspace " + scratch + " ",
		"--workspace " + h.roots[0] + " ", // the first root, writable
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("wrapper command missing %q:\n%s", want, joined)
		}
	}
	// Least privilege: the second root, the state and the sessions are not
	// mounted at all, and the gateway is static.
	for _, bad := range []string{h.roots[1], filepath.Join(h.base, "state"), filepath.Join(h.base, "sessions") + ":ro", "--mcp-dynamic", "--idle-timeout", "--project-path"} {
		if strings.Contains(joined, bad) {
			t.Errorf("wrapper command must not contain %q:\n%s", bad, joined)
		}
	}

	// The handoff files name the tracked repos and only the first root.
	instr, err := os.ReadFile(filepath.Join(scratch, ".orch", "instructions.md"))
	if err != nil {
		t.Fatalf("handoff files not written to the scratch dir: %v", err)
	}
	for _, want := range []string{"acme/widgets", "acme/gadgets", "  - " + h.roots[0] + "\n", filepath.Join(scratch, "seen-issues.json")} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("instructions missing %q", want)
		}
	}
	if strings.Contains(string(instr), h.roots[1]) {
		t.Error("instructions mention the second root")
	}
	ctxYAML, _ := os.ReadFile(filepath.Join(scratch, ".orch", "context.yaml"))
	if !strings.Contains(string(ctxYAML), "kind: github-issue") || !strings.Contains(string(ctxYAML), "acme/widgets") {
		t.Errorf("context.yaml:\n%s", ctxYAML)
	}

	// Listed under its own name, not as a work stream, and with no project in
	// the snapshot.
	var found bool
	for _, info := range h.d.ListSessions() {
		if info.AgentName == "github-issue" {
			found = true
			if info.Project != "github-issue" || info.SandboxName != "github-issue" || info.Interactive {
				t.Errorf("session info = %+v", info)
			}
		}
	}
	if !found {
		t.Errorf("github-issue agent missing from ListSessions: %+v", h.d.ListSessions())
	}
	for _, s := range h.d.Snapshot().Sessions {
		if s.Kind == "github-issue" && (s.ProjectPath != "" || s.WorkStream != "") {
			t.Errorf("snapshot session = %+v", s)
		}
	}
	sess, ok := h.d.GithubIssueAgentSession()
	if !ok || sess.ID != "github-issue-agent" || sess.SandboxName != "github-issue" || sess.StartedAt.IsZero() {
		t.Errorf("GithubIssueAgentSession = %+v, %v", sess, ok)
	}
	if !strings.Contains(h.buf.String(), "github_issue_agent_started") {
		t.Errorf("no github_issue_agent_started audit event:\n%s", h.buf.String())
	}
}

func TestGithubIssueAgentIsPromptedOnAttachAndEveryInterval(t *testing.T) {
	h := newGIHarness(t, GithubIssueAgentConfig{Interval: 60 * time.Millisecond}, giGateway)
	h.run(t)
	eventually(t, "three prompts", func() bool { return h.conv.count() >= 3 })
	h.conv.mu.Lock()
	first := h.conv.prompts[0]
	h.conv.mu.Unlock()
	if !strings.Contains(first, ".orch/instructions.md") || !strings.Contains(first, "issues you have not seen") {
		t.Errorf("prompt = %q", first)
	}
	if !strings.Contains(h.buf.String(), "github_issue_prompted") {
		t.Errorf("no github_issue_prompted audit event:\n%s", h.buf.String())
	}
}

func TestGithubIssueAgentRestartsAfterCrash(t *testing.T) {
	h := newGIHarness(t, GithubIssueAgentConfig{}, giGateway)
	h.run(t)
	eventually(t, "first launch", func() bool { return len(h.launcher.started()) >= 1 })
	eventually(t, "tracked", func() bool { return h.d.hasSession(githubIssueSessionKey) })
	h.launcher.started()[0].Close() // the agent exits
	eventually(t, "relaunch", func() bool { return len(h.launcher.started()) >= 2 })
	log := h.buf.String()
	for _, want := range []string{"github_issue_agent_ended", "github_issue_agent_restart_scheduled"} {
		if !strings.Contains(log, want) {
			t.Errorf("audit log missing %q:\n%s", want, log)
		}
	}
}

func TestGithubIssueAgentNeedsAGateway(t *testing.T) {
	h := newGIHarness(t, GithubIssueAgentConfig{}, "")
	h.run(t)
	eventually(t, "unavailable logged", func() bool {
		return strings.Contains(h.buf.String(), "github_issue_agent_unavailable")
	})
	time.Sleep(50 * time.Millisecond)
	if n := len(h.launcher.launches()); n != 0 {
		t.Errorf("launched %d times without a gateway", n)
	}
}

func TestGithubIssueAgentConfigErrors(t *testing.T) {
	for name, cfg := range map[string]GithubIssueAgentConfig{
		"no repos":      {Repos: []string{}},
		"bad repo":      {Repos: []string{"widgets"}},
		"duplicate":     {Repos: []string{"a/b", "A/B"}},
		"dir in a root": {Repos: []string{"a/b"}, Dir: "ROOT/scratch"},
	} {
		base := t.TempDir()
		root := t.TempDir()
		cfg.Dir = strings.ReplaceAll(cfg.Dir, "ROOT", root)
		a := audit.New(&safeBuf{})
		_, err := newDaemon(t, []string{root}, a,
			WithRunner(giRunner(base, &giLauncher{}, a, giGateway)),
			WithGithubIssueAgent(cfg),
		)
		if err == nil {
			t.Errorf("%s: New accepted %+v", name, cfg)
		}
	}
}

func TestGithubIssueAgentIsExemptFromTheReaper(t *testing.T) {
	if !agent.GithubIssueAgent.Profile().EndOn.AlwaysOn {
		t.Error("the github-issue agent must be always-on, or the idle reaper stops it")
	}
	if (&Daemon{runner: &runner.Runner{AcpLauncher: &giLauncher{}}}).detachable(agent.GithubIssueAgent) {
		t.Error("the github-issue agent must stop with the daemon")
	}
}

func TestGithubIssueAgentPlanScopesRootAndRepos(t *testing.T) {
	h := newGIHarness(t, GithubIssueAgentConfig{}, giGateway)
	h.run(t)
	eventually(t, "tracked", func() bool { return h.d.hasSession(githubIssueSessionKey) })
	if got := len(h.launcher.launches()); got != 1 {
		t.Fatalf("launches = %d, want 1", got)
	}
	plan, err := h.d.githubIssuePlan()
	if err != nil {
		t.Fatal(err)
	}
	if plan.WorkingDir != filepath.Join(h.base, "github-issue-agent") || len(plan.WritableMounts) != 1 || plan.WritableMounts[0] != h.roots[0] {
		t.Errorf("plan = %+v", plan)
	}
	if data := h.d.runner.PromptData(plan, plan.WorkingDir, ""); len(data.IssueRepos) != 2 || len(data.Roots) != 1 {
		t.Errorf("prompt data = %+v", data)
	}
}
