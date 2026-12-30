package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/launchconfig"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// GitHub-issue agent.
//
// The always-on watcher that turns new issues in the tracked repositories (the
// github_repos of daemon.yaml, handed to the daemon as Repos) into projects.
// It is supervised exactly like the workingman agent (superviseAgent) and, like
// the Step-Up agent, nobody types into it, so the daemon drives it
// (driveGithubIssue): one prompted turn at start and one every Interval.
//
// Its reach is deliberately small. It runs in its own sandbox with the github
// and post-office MCP servers and two mounts: its scratch directory (holding
// its seen-issues state) and the FIRST orch root, read-write. It creates a
// project by making <root>/<name>/project.md there, which the daemon sees like
// any other new project; it can neither reach the other roots, the daemon's
// state, nor any API, so a confused or prompt-injected agent can at worst
// create junk projects under one root. Issue text is untrusted input: the
// prompt tells the agent to copy it as data only.

const (
	// githubIssueSessionKey is the session-map key of the agent. Like the
	// workingman agent it belongs to no project.
	githubIssueSessionKey = runner.GithubIssueSession

	// githubIssueScratchName is its scratch directory, a sibling of the
	// sessions root.
	githubIssueScratchName = "github-issue-agent"

	// defaultGithubIssueInterval is how often the agent is asked to look for
	// new issues; defaultGithubIssueTurnTimeout bounds one such turn.
	defaultGithubIssueInterval    = 10 * time.Minute
	defaultGithubIssueTurnTimeout = 30 * time.Minute

	githubIssueAttachRetry     = 5 * time.Second
	githubIssueDiscoverTimeout = 20 * time.Second
)

// githubIssuePromptServe is what a driven turn asks of the agent; the rest is
// in its instructions.
const githubIssuePromptServe = "Check the tracked repositories for issues you have not seen and start a project " +
	"for each, as they describe, then end your turn. You will be prompted again later."

// GithubIssuePrompt is the turn sent when the session's prompt version is
// unknown; it also serves as the opening prompt of a session nobody else has
// prompted.
const GithubIssuePrompt = "Read .orch/instructions.md and .orch/context.yaml if you have not yet in this conversation. " +
	githubIssuePromptServe

// GithubIssuePromptFor is the turn for a session last sent prompt version
// (docs/proposals/agent-extensibility.md X.3).
func GithubIssuePromptFor(version string) string {
	if version == "" {
		return GithubIssuePrompt
	}
	return promptVersionLine(version) + " Read .orch/context.yaml if you have not yet. " + githubIssuePromptServe
}

// GithubIssueConversation is what the driver needs of an attached session;
// *acpchat.Conversation implements it.
type GithubIssueConversation = StepUpConversation

// GithubIssueAgentConfig tunes WithGithubIssueAgent. Only Repos is required.
type GithubIssueAgentConfig struct {
	// Repos are the tracked repositories (owner/name). Required, and validated
	// by New; an agent with nothing to watch is a configuration error, not a
	// silent no-op (the CLI turns it off by default instead).
	Repos []string
	// Dir is the agent's writable scratch directory. Default:
	// <sessions-root>/../github-issue-agent. It must lie outside every watched
	// root.
	Dir string
	// AuditLog is the audit log file; recorded in the agent's context.
	AuditLog string
	// Policies are sbx policy rules applied to its sandbox after creation.
	Policies []policy.Rule

	// MinBackoff / MaxBackoff / StableAfter override the restart backoff (the
	// workingman agent's defaults); non-positive values keep the defaults.
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	StableAfter time.Duration

	// Interval and TurnTimeout override the driver's timing; non-positive
	// values keep the defaults.
	Interval    time.Duration
	TurnTimeout time.Duration

	// Attach joins the agent's session; nil means acpchat.Attach. Test seam.
	Attach func(ctx context.Context, ref string, opts acpchat.Options) (GithubIssueConversation, error)
}

// githubIssueAgent is the daemon's supervision state for the agent.
type githubIssueAgent struct {
	cfg  GithubIssueAgentConfig
	dir  string // resolved scratch directory
	root string // the one orch root it may write: the first --root, absolute

	// ended is poked whenever the tracked session ends, started whenever one is
	// tracked (the driver attaches to it).
	ended   chan struct{}
	started chan struct{}
}

func (g *githubIssueAgent) signalEnded() { poke(g.ended) }

// WithGithubIssueAgent makes the daemon run the GitHub-issue agent: started when
// Run begins, relaunched with exponential backoff whenever it exits, prompted
// every cfg.Interval to turn new issues in cfg.Repos into projects, and stopped
// on shutdown. A failing launch is audit-logged and retried; it never delays
// project dispatch. Needs a runner with an ACP launcher and an MCP gateway
// (the github server) — without them it is skipped and audit-logged
// (github_issue_agent_unavailable).
func WithGithubIssueAgent(cfg GithubIssueAgentConfig) Option {
	return func(d *Daemon) {
		d.githubIssue = &githubIssueAgent{cfg: cfg, ended: make(chan struct{}, 1), started: make(chan struct{}, 1)}
	}
}

// GithubIssueAgentSession describes the live agent's ACP session.
type GithubIssueAgentSession struct {
	ID          string
	Dir         string
	SocketPath  string
	SandboxName string
	StartedAt   time.Time
}

// GithubIssueAgentSession returns the live agent's session, or false when it
// is not running.
func (d *Daemon) GithubIssueAgentSession() (GithubIssueAgentSession, bool) {
	if d.githubIssue == nil {
		return GithubIssueAgentSession{}, false
	}
	d.sessionsMu.Lock()
	e, ok := d.sessions[githubIssueSessionKey]
	d.sessionsMu.Unlock()
	if !ok {
		return GithubIssueAgentSession{}, false
	}
	out := GithubIssueAgentSession{
		ID:          e.sess.Name(),
		SandboxName: runner.GithubIssueSandbox,
		StartedAt:   e.startedAt,
	}
	if d.runner != nil {
		if root, err := d.runner.ResolveSessionsRoot(); err == nil {
			store := session.Store{Root: root}
			out.Dir = store.Dir(out.ID)
			out.SocketPath = store.SocketPath(out.ID)
			if rec, err := store.Read(out.ID); err == nil {
				if rec.SocketPath != "" {
					out.SocketPath = rec.SocketPath
				}
				if rec.SandboxName != "" {
					out.SandboxName = rec.SandboxName
				}
			}
		}
	}
	return out, true
}

// resolveGithubIssue validates the config and fills in the scratch directory
// and the writable root; called from New once the options are applied.
func (d *Daemon) resolveGithubIssue() error {
	g := d.githubIssue
	if g == nil {
		return nil
	}
	if len(g.cfg.Repos) == 0 {
		return errors.New("github-issue agent: no repositories to track (set github_repos in daemon.yaml: orch setup --github-repos)")
	}
	if err := launchconfig.ValidateRepos(g.cfg.Repos); err != nil {
		return fmt.Errorf("github-issue agent: %w", err)
	}
	if len(d.roots) == 0 {
		return errors.New("github-issue agent: needs an orch root to create projects in")
	}
	root, err := filepath.Abs(d.roots[0])
	if err != nil {
		return fmt.Errorf("github-issue agent root %q: %w", d.roots[0], err)
	}
	g.root = root
	if d.runner == nil {
		return nil // observation-only: Run audit-logs that
	}
	dir := g.cfg.Dir
	if dir == "" {
		sr, err := d.runner.ResolveSessionsRoot()
		if err != nil {
			return fmt.Errorf("github-issue agent: %w", err)
		}
		dir = filepath.Join(filepath.Dir(filepath.Clean(sr)), githubIssueScratchName)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("github-issue agent dir %q: %w", dir, err)
	}
	for _, r := range d.roots {
		rabs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		if within(abs, rabs) || within(rabs, abs) {
			return fmt.Errorf("github-issue agent dir %s overlaps watched root %s: the agent's scratch writes would feed the daemon's own file watcher; pick a dir outside every --root", abs, rabs)
		}
	}
	g.dir = abs
	return nil
}

// githubIssuePlan builds the launch Plan: the scratch dir (the working dir) and
// the first orch root writable, nothing else mounted; github and post-office as
// the static MCP servers. The prompt sees only that one root.
func (d *Daemon) githubIssuePlan() (runner.Plan, error) {
	g := d.githubIssue
	obs := runner.Observe{
		Roots:      []string{g.root},
		AuditLog:   g.cfg.AuditLog,
		IssueRepos: append([]string(nil), g.cfg.Repos...),
	}
	if obs.AuditLog == "" {
		obs.AuditLog = d.snapshot.info.AuditLog
	}
	return runner.Plan{
		Kind:           agent.GithubIssueAgent,
		WorkingDir:     g.dir,
		SessionName:    runner.GithubIssueSession,
		Persistent:     true,
		StaticMCPs:     runner.GithubIssueMCPs,
		WritableMounts: []string{g.root},
		Observe:        obs,
		Policies:       g.cfg.Policies,
	}, nil
}

// startGithubIssueAgent launches one agent and tracks it.
func (d *Daemon) startGithubIssueAgent() error {
	g := d.githubIssue
	plan, err := d.githubIssuePlan()
	if err != nil {
		return err
	}
	started, err := d.startSessionTracked(githubIssueSessionKey, plan, func(waitErr error) {
		fields := []string{}
		if waitErr != nil {
			fields = append(fields, "err", waitErr.Error())
		}
		d.audit.Log("github_issue_agent_ended", fields...)
		g.signalEnded()
	})
	if err != nil {
		return err
	}
	poke(g.started)
	if started {
		d.audit.Log("github_issue_agent_started",
			"session", d.sessionName(githubIssueSessionKey),
			"sandbox", runner.GithubIssueSandbox,
			"dir", g.dir,
			"root", g.root,
			"repos", strings.Join(g.cfg.Repos, ","),
			"mcp_servers", strings.Join(d.runner.MCPServersFor(plan), ","),
			"mcp_dynamic", strconv.FormatBool(d.runner.MCPGatewayDynamic(agent.GithubIssueAgent)),
		)
	}
	return nil
}

// beginGithubIssueAgent starts supervision and the driver from Run, or
// audit-logs why it cannot.
func (d *Daemon) beginGithubIssueAgent(ctx context.Context) {
	g := d.githubIssue
	if g == nil {
		return
	}
	if d.runner == nil || !d.runner.UsesACP(agent.GithubIssueAgent) {
		d.audit.Log("github_issue_agent_unavailable", "reason", "needs a runner with an ACP launcher (--acp-image)")
		return
	}
	if strings.TrimSpace(d.runner.MCPGatewayURL) == "" {
		// Without a gateway the agent has no github MCP server, so nothing to do.
		d.audit.Log("github_issue_agent_unavailable", "reason", "needs an MCP gateway (--mcp-gateway-url) to reach the github MCP server")
		return
	}
	d.audit.Log("github_issue_agent_enabled", "dir", g.dir, "root", g.root, "repos", strings.Join(g.cfg.Repos, ","))
	go d.superviseAgent(ctx, agentSupervision{
		key:         githubIssueSessionKey,
		event:       "github_issue_agent",
		start:       d.startGithubIssueAgent,
		ended:       g.ended,
		minBackoff:  g.cfg.MinBackoff,
		maxBackoff:  g.cfg.MaxBackoff,
		stableAfter: g.cfg.StableAfter,
	})
	go d.driveGithubIssue(ctx)
}

// driveGithubIssue gives the agent its turns until ctx is done: it attaches to
// whichever session is live, and re-attaches after the session goes away.
func (d *Daemon) driveGithubIssue(ctx context.Context) {
	g := d.githubIssue
	for ctx.Err() == nil {
		sess, ok := d.GithubIssueAgentSession()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-g.started:
			case <-time.After(githubIssueAttachRetry):
			}
			continue
		}
		if err := d.driveGithubIssueSession(ctx, sess); err != nil && ctx.Err() == nil {
			d.audit.Log("github_issue_driver_detached", "session", sess.ID, "err", err.Error())
		}
		if !d.sleepCtx(ctx, githubIssueAttachRetry) {
			return
		}
	}
}

// driveGithubIssueSession attaches to one session and prompts it now and every
// Interval, until the conversation ends.
func (d *Daemon) driveGithubIssueSession(ctx context.Context, sess GithubIssueAgentSession) error {
	g := d.githubIssue
	attach := g.cfg.Attach
	if attach == nil {
		attach = func(ctx context.Context, ref string, opts acpchat.Options) (GithubIssueConversation, error) {
			return acpchat.Attach(ctx, ref, opts)
		}
	}
	ref := sess.Dir
	if ref == "" {
		ref = sess.ID
	}
	root, _ := d.runner.ResolveSessionsRoot()
	conv, err := attach(ctx, ref, acpchat.Options{
		Root: root,
		// The agent's own session: create it if no client has, so it works
		// with nobody attached.
		CreateIfMissing: true,
		DiscoverTimeout: githubIssueDiscoverTimeout,
		// bypassPermissions is set at session/new; nothing should ask.
		OnPermission: func(context.Context, acpchat.PermissionRequest) acpchat.PermissionDecision {
			return acpchat.PermissionDecision{}
		},
	})
	if err != nil {
		return err
	}
	defer conv.Close()
	d.audit.Log("github_issue_driver_attached", "session", sess.ID, "created", strconv.FormatBool(conv.Created()))

	interval, turnTimeout := g.cfg.Interval, g.cfg.TurnTimeout
	if interval <= 0 {
		interval = defaultGithubIssueInterval
	}
	if turnTimeout <= 0 {
		turnTimeout = defaultGithubIssueTurnTimeout
	}
	events := conv.Events()
	for ctx.Err() == nil {
		d.audit.Log("github_issue_prompted", "repos", strconv.Itoa(len(g.cfg.Repos)))
		tctx, cancel := context.WithTimeout(ctx, turnTimeout)
		_, err := conv.Ask(tctx, GithubIssuePromptFor(d.sessionPromptVersion(githubIssueSessionKey)))
		cancel()
		switch {
		case errors.Is(err, acpchat.ErrSessionGone), errors.Is(err, acpchat.ErrClosed):
			return err
		case err != nil && ctx.Err() == nil:
			d.audit.Log("github_issue_turn_error", "err", err.Error())
		}
		// Wait out the interval, watching for the session going away.
		timer := time.NewTimer(interval)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
				break wait
			case ev, ok := <-events:
				if !ok {
					timer.Stop()
					return acpchat.ErrClosed
				}
				if ev.Kind == acpchat.EventGone {
					timer.Stop()
					return ev.Err
				}
			}
		}
	}
	return nil
}
