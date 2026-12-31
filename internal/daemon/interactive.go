package daemon

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/terminal"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// OpenOrchDirTab opens a host shell in a new terminal tab whose working
// directory is the work stream's orch directory (the project.md's parent).
// Backs the TUI's `:orch` command. It fails, without opening a tab, when the
// directory does not exist.
func (d *Daemon) OpenOrchDirTab(ctx context.Context, projectPath string) (string, error) {
	orchDir := filepath.Dir(projectPath)
	return d.openDirTab(ctx, "orch", orchDir, orchDir)
}

// OpenWorkspaceDirTab opens a host shell in a new terminal tab whose working
// directory is the root of the work stream's wsp workspace. Backs the TUI's
// `:workspace` command. Unlike `:session` it never provisions: it fails, without
// opening a tab, when the workspace does not exist.
func (d *Daemon) OpenWorkspaceDirTab(ctx context.Context, projectPath string) (string, error) {
	dir, err := d.WorkspaceDir(projectPath)
	if err != nil {
		return "", err
	}
	return d.openDirTab(ctx, "workspace", filepath.Dir(projectPath), dir)
}

// WorkspaceDir resolves a project's multi-repo workspace directory from its
// branch through the workspace manager, without checking that it exists.
// Backs OpenWorkspaceDirTab and the TUI detail pane's git summary.
func (d *Daemon) WorkspaceDir(projectPath string) (string, error) {
	if d.runner == nil || d.runner.Workspaces == nil {
		return "", fmt.Errorf("workspaces need a workspace manager (none configured)")
	}
	p, err := project.Load(projectPath)
	if err != nil {
		return "", fmt.Errorf("load project: %w", err)
	}
	if p.Branch == "" {
		return "", fmt.Errorf("project %q has no branch to resolve a workspace from", projectPath)
	}
	dir, err := d.runner.Workspaces.Path(p.Branch)
	if err != nil {
		return "", fmt.Errorf("resolve workspace for %q: %w", p.Branch, err)
	}
	return dir, nil
}

// OpenTaskWorktreeDirTab opens a host shell in a new terminal tab whose working
// directory is the task's own worktree (its `worktree:` field,
// docs/explanation/parallel-task-worktrees.md D5). Backs `:workspace` when the TUI's Tasks
// pane has a task with a worktree selected. It fails, without opening a tab,
// when the task has no worktree or the directory is gone.
func (d *Daemon) OpenTaskWorktreeDirTab(ctx context.Context, projectPath, taskPath string) (string, error) {
	t, err := task.Load(taskPath)
	if err != nil {
		return "", fmt.Errorf("load task: %w", err)
	}
	if t.Worktree == "" {
		return "", fmt.Errorf("task %q has no worktree", t.Name)
	}
	return d.openDirTabNamed(ctx, "worktree", filepath.Dir(projectPath), t.Worktree, t.Name)
}

// openDirTab verifies dir exists and opens a host bash there in a terminal tab
// named "<kind>-<work-stream>", titled after the work stream. An already-open
// tab is focused and reported with a *terminal.AlreadyOpenError.
func (d *Daemon) openDirTab(ctx context.Context, kind, orchDir, dir string) (string, error) {
	return d.openDirTabNamed(ctx, kind, orchDir, dir, "")
}

// openDirTabNamed is openDirTab with an optional suffix, so that one work
// stream can have a tab per task: "<kind>-<work-stream>-<suffix>".
func (d *Daemon) openDirTabNamed(ctx context.Context, kind, orchDir, dir, suffix string) (string, error) {
	if d.runner == nil {
		return "", fmt.Errorf("terminal tabs need a runner (none configured)")
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s directory %s does not exist", kind, dir)
	}
	workStream := filepath.Base(orchDir)
	name, title := kind+"-"+workStream, workStream
	if suffix != "" {
		name += "-" + suffix
		title += " " + suffix
	}
	target, err := d.runner.LaunchInteractive(ctx, runner.InteractiveSpec{
		Cwd:   dir,
		Inner: []string{"bash"},
		Name:  name,
		Title: title,
	})
	var already *terminal.AlreadyOpenError
	if errors.As(err, &already) {
		return target, err
	}
	if err != nil {
		return "", err
	}
	d.audit.Log("interactive_open", "work_stream", workStream, "kind", kind, "target", target)
	return target, nil
}

// OpenInteractiveSession opens (or resumes) the work stream's persistent
// interactive claude session in its `session-<work-stream>` sandbox — both the
// workspace worktree and the orch control dir mounted, cwd the worktree's root,
// no prompt injected. It is not an ACP session: the sandbox is set up the way
// sbx-create.sh does it (a dynamic MCP gateway with no servers preselected,
// the ACP image (and kit, if set), the claude env) and attached to the tab's pty with
// `sbx run`. The claude session id is derived deterministically from the work
// stream name, so closing the tab and re-running the command resumes the same
// conversation. The tab first prints sharedSessionBanner: with per-task
// worktrees, edits left in the shared tree block integration
// (docs/explanation/parallel-task-worktrees.md X3).
// It returns the session name the TUI can focus the tab by. Backs the TUI's
// `:session` command. If the work stream's session tab is already open it is
// focused instead, and a *terminal.AlreadyOpenError is returned with the name.
func (d *Daemon) OpenInteractiveSession(ctx context.Context, projectPath string) (_ string, err error) {
	p, err := d.loadInteractiveProject(projectPath)
	if err != nil {
		return "", err
	}
	orchDir := filepath.Dir(projectPath)
	workStream := filepath.Base(orchDir)
	tr := d.newLifecycleTrace("session", sanitizeSandboxName("session-"+workStream), nil)
	ctx = lifecycle.With(ctx, tr)
	defer func() { tr.End(err) }() // a no-op once LaunchInteractive has ended it

	// Provision (idempotent) or resolve the workspace worktree — the same call
	// the task/commit agents make, so an already-provisioned work stream is a
	// cheap no-op and a fresh one gets set up on first use.
	span := tr.Begin("workspace_provision")
	workspaceDir, err := d.runner.Workspaces.Create(ctx, p.Branch, workspaceReposFor(p))
	span.End(err)
	if err != nil {
		return "", fmt.Errorf("provision workspace for %q: %w", p.Branch, err)
	}
	// Mount both the worktree and the orch control dir, like the task
	// agents, so the session can see the code and the project.yaml / tasks.
	// cwd is the worktree.
	return d.launchSession(ctx, workStream, "", []string{workspaceDir, orchDir}, workspaceDir,
		d.sharedSessionBanner(projectPath, p), runner.SigningRepos(workspaceDir, workspaceReposFor(p)))
}

// OpenTaskSession is `:session` for a task that has its own worktree (its
// `worktree:` field), opened from the TUI's Tasks pane: the interactive claude
// session runs in that worktree, the useful place to poke at a failed or
// blocked task (docs/explanation/parallel-task-worktrees.md X3). It gets a sandbox, tab
// and conversation of its own (`session-<work-stream>-<task>`), mounted the
// way the task agent's is (W5): the worktree first (the cwd), every repo's
// git common dir, and the orch control dir. The shared tree is not mounted,
// so the session cannot leave it dirty. The tab first prints
// taskSessionBanner. It fails, without opening a tab, when the task has no
// worktree or the directory is gone.
func (d *Daemon) OpenTaskSession(ctx context.Context, projectPath, taskPath string) (_ string, err error) {
	p, err := d.loadInteractiveProject(projectPath)
	if err != nil {
		return "", err
	}
	t, err := task.Load(taskPath)
	if err != nil {
		return "", fmt.Errorf("load task: %w", err)
	}
	tr := d.newLifecycleTrace("task-session", sanitizeSandboxName("session-"+filepath.Base(filepath.Dir(projectPath))+"-"+t.Name), nil)
	ctx = lifecycle.With(ctx, tr)
	defer func() { tr.End(err) }() // a no-op once LaunchInteractive has ended it
	if t.Worktree == "" {
		return "", fmt.Errorf("task %q has no worktree", t.Name)
	}
	if fi, err := os.Stat(t.Worktree); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("worktree directory %s does not exist", t.Worktree)
	}
	shared, err := d.runner.Workspaces.Path(p.Branch)
	if err != nil {
		return "", fmt.Errorf("resolve workspace for %q: %w", p.Branch, err)
	}
	mounts, err := d.worktreeMounts(shared, repoDirNames(p))
	if err != nil {
		return "", err
	}
	orchDir := filepath.Dir(projectPath)
	workspaces := append(append([]string{t.Worktree}, mounts...), orchDir)
	return d.launchSession(ctx, filepath.Base(orchDir), t.Name, workspaces, t.Worktree,
		taskSessionBanner(p, t), runner.SigningRepos(shared, workspaceReposFor(p)))
}

// loadInteractiveProject checks the daemon can open a `:session` and loads
// the project, which must have a branch to resolve a workspace from.
func (d *Daemon) loadInteractiveProject(projectPath string) (*project.Project, error) {
	if d.runner == nil {
		return nil, fmt.Errorf("interactive sessions need a runner (none configured)")
	}
	if d.runner.Workspaces == nil {
		return nil, fmt.Errorf("interactive sessions need a workspace manager (none configured)")
	}
	p, err := project.Load(projectPath)
	if err != nil {
		return nil, fmt.Errorf("load project: %w", err)
	}
	if p.Branch == "" {
		return nil, fmt.Errorf("project %q has no branch to resolve a workspace from", projectPath)
	}
	return p, nil
}

// launchSession opens the `session-<work-stream>[-<suffix>]` sandbox's
// interactive claude in a tab, with the given mounts (first is primary), cwd
// and banner. The suffix (a task name) gives a task's session a sandbox, tab
// and conversation of its own.
func (d *Daemon) launchSession(ctx context.Context, workStream, suffix string, workspaces []string, cwd, banner string, signingRepos []gitsign.Repo) (string, error) {
	name, title, convo := "session-"+workStream, workStream, workStream
	if suffix != "" {
		name += "-" + suffix
		title += " " + suffix
		convo += "/" + suffix
	}
	// Resolve the host git identity and the signing keys so a `:session`
	// tab commits as the user and SSH-signs, just like the ACP commit
	// agent: each repo's key is chosen by its project.yaml org
	// (sessionSigning), and the runner preflights the forwarded agent for
	// those keys before actually forcing commit.gpgsign on.
	tr := lifecycle.From(ctx)
	span := tr.Begin("git_identity")
	gitName, gitEmail := gitsign.Identity()
	signing := d.sessionSigning(signingRepos)
	span.End(nil)
	spec := runner.InteractiveSpec{
		SandboxName: sanitizeSandboxName(name),
		Workspaces:  workspaces,
		Cwd:         cwd,
		// Open (or resume) a stable per-session claude conversation. No
		// prompt is injected — claude opens at its prompt awaiting the user.
		ClaudeSessionID: sessionUUID(convo),
		Name:            name,
		Title:           title,
		GitName:         gitName,
		GitEmail:        gitEmail,
		Signing:         signing,
		SigningRepos:    signingRepos,
		Banner:          banner,
	}

	target, err := d.runner.LaunchInteractive(ctx, spec)
	var already *terminal.AlreadyOpenError
	kind := InteractiveKindSession
	if suffix != "" {
		kind = InteractiveKindTask
	}
	if errors.As(err, &already) {
		d.trackInteractive(spec, kind, workStream, suffix, true)
		d.audit.Log("interactive_already_open",
			"work_stream", workStream,
			"kind", "session",
			"target", target,
		)
		return target, err
	}
	if err != nil {
		return "", err
	}
	d.trackInteractive(spec, kind, workStream, suffix, false)
	kv := []string{"work_stream", workStream, "kind", "session", "sandbox", spec.SandboxName, "target", target}
	if suffix != "" {
		kv = append(kv, "task", suffix)
	}
	d.audit.Log("interactive_open", kv...)
	return target, nil
}

// sessionSigning chooses an interactive session's signing keys: by each
// repo's org, with the same org globs as the daemon's push transport
// (runner.SigningOrgs, i.e. --ssh-ocm-orgs), from the agent's identity
// contract or else the host git config for the repo's pinned URL. repos come
// from project.yaml, never from a repo's config; none signs with the default
// identity.
func (d *Daemon) sessionSigning(repos []gitsign.Repo) gitsign.Signing {
	orgs := hostgit.DefaultOCMOrgs
	if d.runner != nil && strings.TrimSpace(d.runner.SigningOrgs) != "" {
		orgs = d.runner.SigningOrgs
	}
	globs, err := hostgit.ParseOrgGlobs(orgs)
	if err != nil {
		// orch validates --ssh-ocm-orgs at startup; fall back to the default
		// rather than sign atko repos with the default key.
		d.audit.Log("interactive_signing_orgs_invalid", "orgs", orgs, "error", err.Error())
		globs, _ = hostgit.ParseOrgGlobs(hostgit.DefaultOCMOrgs)
	}
	return gitsign.LoadKeys(globs).For(repos)
}

// sharedSessionBanner is what a `:session` tab on the shared workspace prints
// before claude starts (docs/explanation/parallel-task-worktrees.md X3, R4, R8). With
// per-task worktrees, the shared tree belongs to the commit queue: uncommitted
// edits left in it block the next integration, and a commit on the shared
// branch while one is running races it. Without worktrees there is no queue
// to disturb, and no banner.
func (d *Daemon) sharedSessionBanner(projectPath string, p *project.Project) string {
	if !d.worktreesEnabled() {
		return ""
	}
	lines := []string{
		"⚠ This is the shared workspace of " + p.Branch + ". Tasks work in their own",
		"  worktrees (.worktrees/<task>/) and the commit queue integrates them here.",
		"  - Never leave uncommitted changes in this tree: they block the next integration.",
		"  - Don't commit on " + p.Branch + " while an integration is in flight (a task at",
		"    success, or live.integrating in the state snapshot). Route changes",
		"    through a task instead, or wait for the queue to drain.",
		"  - To work on one task, open :session from the Tasks pane on that task.",
	}
	if d.commitReserved(projectPath) {
		now := "  An integration is in flight right now"
		if name := d.integratingTask(projectPath); name != "" {
			now += " (task " + name + ")"
		}
		lines = append(lines, now+".")
	}
	return strings.Join(lines, "\n")
}

// integratingTask is the task the project's commit agent is integrating, ""
// when none is running.
func (d *Daemon) integratingTask(projectPath string) string {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	return d.sessions[commitSessionKey(projectPath)].taskName
}

// taskSessionBanner is what a task's `:session` tab prints before claude
// starts: where it is, and the rules the task agent works under.
func taskSessionBanner(p *project.Project, t *task.Task) string {
	branch := t.TaskBranch
	if branch == "" {
		branch = worktree.BranchName(p.Branch, t.Name)
	}
	return strings.Join([]string{
		"This is task " + t.Name + "'s worktree (status " + string(t.Status) + "), one git worktree",
		"per repo, each on " + branch + ".",
		"  - Commit here, on " + branch + " only. Never move " + p.Branch + " or any other",
		"    branch: the commit queue integrates this branch when the task is at success.",
		"  - Whatever you leave here is what the task's next run starts from.",
	}, "\n")
}

// sanitizeSandboxName rewrites characters sbx rejects (underscores) to hyphens
// and shortens an over-long name, mirroring runner.SandboxNameFor so the name we
// ask for is the one sbx registers. Both share sbx.SanitizeName so the two paths
// can't drift.
func sanitizeSandboxName(name string) string {
	return sbx.SanitizeName(name)
}

// sessionUUID derives a stable RFC-4122 v5 UUID from the work stream name so the
// `:session` claude invocation can pass the same --session-id on every launch
// and resume the same conversation. The namespace prefix keeps it distinct from
// any other UUIDv5 the caller might derive from the same names.
func sessionUUID(workStream string) string {
	sum := sha1.Sum([]byte("orch-session:" + workStream))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC-4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// conciergeSandboxPrefix starts the name of every sandbox, and tab, the
// concierge opens, so they can never collide with a `:session`, task or
// agent sandbox (docs/research/concierge.md §6.4).
const conciergeSandboxPrefix = "ix-"

var (
	conciergeNameRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	conciergeModelRE = regexp.MustCompile(`^[A-Za-z0-9._\[\]-]{1,64}$`)
	conciergeMCPRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

const (
	conciergeMaxWorkspaces = 8
	conciergeMaxMCPs       = 16
)

// ConciergeSandboxRequest asks for one interactive sandbox, built the way
// `:session` builds its own but with a chosen harness, model and MCP set.
type ConciergeSandboxRequest struct {
	// Name becomes the sandbox and tab name "ix-<Name>". Required.
	Name string
	// Harness defaults to the default harness (claude-acp); codex-acp builds
	// a Codex sandbox. Model defaults to the agent's own ("default" or
	// empty).
	Harness string
	Model   string
	// StaticMCPs are the gateway's catalog servers. DynamicMCPs nil is the
	// `:session` default (on unless the gateway is static).
	StaticMCPs  []string
	DynamicMCPs *bool
	// Workspaces are the host directories to mount; the first is primary.
	// Required, at most 8. Cwd must be one of them; empty means the first.
	Workspaces []string
	Cwd        string
	// Replace allows an existing sandbox of this name with different mounts to
	// be removed and recreated. Without it that is a *runner.SandboxConflictError.
	Replace bool
	// Placement opens the terminal as a "tab" or a "panel" beside orch's
	// pane. Empty is the daemon's default (SetConciergePlacement), itself
	// empty for the terminal's own default.
	Placement string
	// Schedulable adds post-office to StaticMCPs and gives the agent the
	// schedulable role instructions, so it can propose a scheduled project
	// to the concierge (docs/explanation/schedulable-sandboxes.md §5). It
	// works with any harness and needs the MCP gateway.
	Schedulable bool
}

// OpenConciergeSandbox validates req and opens (or resumes) the interactive
// sandbox "ix-<name>" in a new terminal tab, like OpenInteractiveSession does
// for `:session`: not an ACP session, but the sandbox's own agent (claude, or
// Codex for the codex-acp harness) on the tab's pty, resuming the same
// conversation when reopened. It returns the session
// name the TUI can focus the tab by. If the tab is already open it is focused
// and a *terminal.AlreadyOpenError is returned with the name. A request that
// fails validation opens nothing.
//
// The launch is timed on ctx's lifecycle trace (the concierge executor's,
// begun when it picked the request up), or on one of its own.
func (d *Daemon) OpenConciergeSandbox(ctx context.Context, req ConciergeSandboxRequest) (_ string, err error) {
	if d.runner == nil {
		return "", fmt.Errorf("concierge sandboxes need a runner (none configured)")
	}
	tr := lifecycle.From(ctx)
	if tr == nil {
		tr = d.newLifecycleTrace("concierge", "", nil)
		ctx = lifecycle.With(ctx, tr)
	}
	defer func() { tr.End(err) }() // a no-op once LaunchInteractive has ended it
	span := tr.Begin("request_validate")
	req, err = d.validateConciergeRequest(req)
	span.End(err)
	if err != nil {
		d.audit.Log("concierge_rejected", "name", req.Name, "error", err.Error())
		return "", err
	}
	name := conciergeSandboxPrefix + req.Name
	tr.SetSandbox(sanitizeSandboxName(name))
	span = tr.Begin("git_identity")
	gitName, gitEmail := gitsign.Identity()
	// A concierge sandbox mounts arbitrary host paths, not a project's
	// repos, so there is no pinned org to choose by: the default identity.
	signing := d.sessionSigning(nil)
	span.End(nil)
	placement := terminal.Placement(req.Placement)
	if placement == terminal.PlacementDefault {
		placement = d.ConciergePlacement()
	}
	spec := runner.InteractiveSpec{
		SandboxName:     sanitizeSandboxName(name),
		Workspaces:      req.Workspaces,
		Cwd:             req.Cwd,
		ClaudeSessionID: sessionUUID("concierge/" + req.Name),
		Name:            name,
		Title:           name,
		Placement:       placement,
		GitName:         gitName,
		GitEmail:        gitEmail,
		Signing:         signing,
		Banner:          conciergeBanner(req, harnessRoleHook(d.runner, req.Harness)),
		ExitNotice:      conciergeExitNotice(sanitizeSandboxName(name)),
		Harness:         req.Harness,
		Model:           req.Model,
		StaticMCPs:      req.StaticMCPs,
		DynamicMCPs:     req.DynamicMCPs,
		NoRecreate:      !req.Replace,
		Schedulable:     req.Schedulable,
	}
	if req.Schedulable {
		if spec.RoleInstructions, err = schedulableRoleInstructions(spec.SandboxName); err != nil {
			return "", err
		}
	}
	kv := []string{"kind", "concierge", "sandbox", spec.SandboxName,
		"harness", req.Harness, "model", req.Model,
		"static_mcps", strings.Join(req.StaticMCPs, ","),
		"workspaces", strings.Join(req.Workspaces, ","),
		"placement", placementName(placement)}
	if req.DynamicMCPs != nil {
		kv = append(kv, "dynamic_mcps", fmt.Sprint(*req.DynamicMCPs))
	}
	if req.Schedulable {
		kv = append(kv, "schedulable", "true")
	}

	target, err := d.runner.LaunchInteractive(ctx, spec)
	var already *terminal.AlreadyOpenError
	if errors.As(err, &already) {
		d.trackInteractive(spec, InteractiveKindConcierge, "", "", true)
		d.audit.Log("concierge_already_open", append(kv, "target", target)...)
		return target, err
	}
	if err != nil {
		d.audit.Log("concierge_failed", append(kv, "error", err.Error())...)
		return "", err
	}
	d.trackInteractive(spec, InteractiveKindConcierge, "", "", false)
	d.audit.Log("interactive_open", append(kv, "target", target)...)
	return target, nil
}

// validateConciergeRequest checks and normalizes req (cleaned paths, default
// cwd, trimmed names) without touching sbx or the terminal.
func (d *Daemon) validateConciergeRequest(req ConciergeSandboxRequest) (ConciergeSandboxRequest, error) {
	req.Name = strings.TrimSpace(req.Name)
	if !conciergeNameRE.MatchString(req.Name) || strings.HasPrefix(req.Name, conciergeSandboxPrefix) {
		return req, fmt.Errorf("invalid sandbox name %q: want lowercase letters, digits and hyphens, starting with a letter or digit, at most 41 characters, not starting with %q", req.Name, conciergeSandboxPrefix)
	}
	if got := sanitizeSandboxName(conciergeSandboxPrefix + req.Name); got != conciergeSandboxPrefix+req.Name {
		return req, fmt.Errorf("sandbox name %q is not accepted by sbx as is (would become %q)", conciergeSandboxPrefix+req.Name, got)
	}

	placement, err := terminal.ParsePlacement(req.Placement)
	if err != nil {
		return req, fmt.Errorf("invalid placement %q: want %q, %q, or empty for the default", req.Placement, terminal.PlacementTab, terminal.PlacementPanel)
	}
	req.Placement = string(placement)

	req.Harness = strings.TrimSpace(req.Harness)
	if err := d.runner.CheckHarness(req.Harness); err != nil {
		return req, err
	}
	// Any harness CheckHarness accepts may be schedulable.
	if req.Schedulable && strings.TrimSpace(d.runner.MCPGatewayURL) == "" {
		return req, errors.New(schedulableGatewayNote)
	}
	req.Model = strings.TrimSpace(req.Model)
	if req.Model != "" && !conciergeModelRE.MatchString(req.Model) {
		return req, fmt.Errorf("invalid model %q", req.Model)
	}

	if len(req.StaticMCPs) > conciergeMaxMCPs {
		return req, fmt.Errorf("too many static MCPs: %d (max %d)", len(req.StaticMCPs), conciergeMaxMCPs)
	}
	mcps := []string{}
	seen := map[string]bool{}
	for _, m := range req.StaticMCPs {
		m = strings.TrimSpace(m)
		if !conciergeMCPRE.MatchString(m) {
			return req, fmt.Errorf("invalid MCP server name %q", m)
		}
		if !seen[m] {
			seen[m] = true
			mcps = append(mcps, m)
		}
	}
	// The forced post-office counts toward the cap.
	if req.Schedulable && !seen[runner.PostOfficeMCP] {
		mcps = append(mcps, runner.PostOfficeMCP)
	}
	if len(mcps) > conciergeMaxMCPs {
		return req, fmt.Errorf("too many static MCPs: %d (max %d, post-office included)", len(mcps), conciergeMaxMCPs)
	}
	// Non-nil even when empty: "no static MCPs" must not fall back to the
	// `:session` default servers.
	req.StaticMCPs = mcps

	if len(req.Workspaces) == 0 {
		return req, fmt.Errorf("at least one workspace is required")
	}
	if len(req.Workspaces) > conciergeMaxWorkspaces {
		return req, fmt.Errorf("too many workspaces: %d (max %d)", len(req.Workspaces), conciergeMaxWorkspaces)
	}
	var dirs []string
	seen = map[string]bool{}
	for _, w := range req.Workspaces {
		if !filepath.IsAbs(w) {
			return req, fmt.Errorf("workspace %q is not an absolute path", w)
		}
		w = filepath.Clean(w)
		if fi, err := os.Stat(w); err != nil || !fi.IsDir() {
			return req, fmt.Errorf("workspace directory %s does not exist", w)
		}
		if !seen[w] {
			seen[w] = true
			dirs = append(dirs, w)
		}
	}
	req.Workspaces = dirs
	if req.Cwd == "" {
		req.Cwd = dirs[0]
	} else {
		req.Cwd = filepath.Clean(req.Cwd)
		if !seen[req.Cwd] {
			return req, fmt.Errorf("cwd %s is not one of the workspaces", req.Cwd)
		}
	}
	return req, nil
}

// conciergeBanner is what an `ix-` tab prints before its agent starts: what
// the sandbox was built with, useful when the tab is reopened later.
// roleHook says whether a schedulable sandbox's harness takes the role
// instructions on attach; without it they come by post-office.
func conciergeBanner(req ConciergeSandboxRequest, roleHook bool) string {
	harness, model, dynamic := req.Harness, req.Model, "default"
	if harness == "" {
		harness = "default"
	}
	if model == "" {
		model = "default"
	}
	if req.DynamicMCPs != nil {
		dynamic = fmt.Sprint(*req.DynamicMCPs)
	}
	mcps := "none"
	if len(req.StaticMCPs) > 0 {
		mcps = strings.Join(req.StaticMCPs, ", ")
	}
	lines := []string{
		"Sandbox " + conciergeSandboxPrefix + req.Name + " (built by the concierge)",
		"  harness: " + harness + "   model: " + model,
		"  static MCPs: " + mcps + "   dynamic MCPs: " + dynamic,
		"  mounts: " + strings.Join(req.Workspaces, ", "),
	}
	if req.Schedulable {
		lines = append(lines, "  schedulable: yes (post-office recipient "+conciergeSandboxPrefix+req.Name+"; talks to the "+conciergeRecipient+")")
		if !roleHook {
			lines = append(lines, "  role: via the concierge's first post-office message")
		}
	}
	return strings.Join(lines, "\n")
}

// conciergeExitNotice is what an `ix-` tab prints when its session ends:
// closing the tab does not remove the sandbox.
func conciergeExitNotice(sandbox string) string {
	return "Sandbox " + sandbox + " still exists and was not removed.\n" +
		"Remove it manually when you are done with it:  sbx rm " + sandbox
}

// newLifecycleTrace begins the `sandbox lifecycle:` trace of one sandbox
// creation (internal/lifecycle) on the daemon's clock, or on now when set.
func (d *Daemon) newLifecycleTrace(kind, sandbox string, now func() time.Time) *lifecycle.Trace {
	if now == nil {
		now = d.clock
	}
	return lifecycle.New(lifecycle.Options{Kind: kind, Sandbox: sandbox, Now: now, Logf: d.lifecycleLogf})
}

// OpenIntakeEditor opens nvim on a new intake file for the work stream, in a
// terminal panel to the right of orch's pane (a tab where the terminal can't
// split). It returns the path nvim was given. The file is not created: the
// daemon ignores a blank intake file, and an unsaved buffer then leaves
// nothing behind. Like control.QueueIntake it refuses (control.ErrState) a
// stopped or unpopulated project, and it fails without opening anything when
// nvim is not on PATH. An already-open editor tab is focused and reported with
// a *terminal.AlreadyOpenError.
func (d *Daemon) OpenIntakeEditor(ctx context.Context, projectPath string) (string, error) {
	if d.runner == nil {
		return "", fmt.Errorf("terminal tabs need a runner (none configured)")
	}
	p, err := project.Load(projectPath)
	if err != nil {
		return "", fmt.Errorf("load project: %w", err)
	}
	name := control.DisplayName(projectPath)
	switch {
	case p.Status == project.StatusStopped:
		return "", fmt.Errorf("%w: %s is stopped, and an intake request would flip it to ready; :start it first", control.ErrState, name)
	case p.Unpopulated():
		return "", fmt.Errorf("%w: %s has no status yet: the project agent has not filled it in", control.ErrState, name)
	}
	_, err = exec.LookPath("nvim")
	if err != nil {
		return "", fmt.Errorf("nvim is not on PATH: install neovim to write intake requests")
	}
	intakeName := control.DefaultIntakeName("tui", time.Now())
	if err := control.ValidIntakeName(intakeName); err != nil {
		return "", err
	}
	path, _, _ := control.IntakePaths(projectPath, intakeName)
	dir := control.IntakeDir(projectPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create intake dir: %w", err)
	}
	workStream := filepath.Base(filepath.Dir(projectPath))
	target, err := d.runner.LaunchInteractive(ctx, runner.InteractiveSpec{
		Cwd:       dir,
		Inner:     []string{"nvim", path},
		Name:      "intake-" + workStream,
		Title:     workStream + "-intake",
		Placement: terminal.PlacementPanel,
	})
	var already *terminal.AlreadyOpenError
	if errors.As(err, &already) {
		return target, err
	}
	if err != nil {
		return "", err
	}
	d.audit.Log("interactive_open", "work_stream", workStream, "kind", "intake", "target", target)
	return path, nil
}
