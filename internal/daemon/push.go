package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// The daemon is the only thing that pushes to git. A push task (source.kind
// pr-push) stays in the task graph exactly as before — the review agent
// inserts it, it waits on its fix tasks, the commit queue hands it out — but
// when its turn comes the daemon publishes the project branch itself, on the
// host, through internal/hostgit, instead of launching a commit agent to run
// `git push` in a sandbox. hostgit runs no hooks and none of the
// program-running config an agent could have written into the shared repo's
// .git, and pushes to a URL pinned from the project's repo identity, never
// to whatever `origin` or url.*.insteadOf say.

// pushTimeout bounds one repo's push: the pre-check, the push and its
// verification.
const pushTimeout = 5 * time.Minute

// pushURL is the remote a repo of the project is pushed to: the SSH URL of
// its wsp identity (github.com/<org>/<name>), which is project.yaml's
// org/name. Tests point it at a local bare repo.
var pushURL = func(r workspace.Repo) string { return hostgit.IdentityURL(r.Identity) }

// pushTransport is the ssh transport hostgit picks for a pinned URL: the
// daemon's agent pinned to its default key, or ocm for atko* repos. A var
// so tests can stand in a policy (hostgit's is installed once per process).
var pushTransport = hostgit.Transport

// usableTransport is the transport a push to url uses, or, when the policy
// has none available for it (ocm missing for an atko repo, no daemon agent
// for any other), the error the push fails with up front. There is no
// fallback to the other transport.
func usableTransport(url string) (hostgit.SSH, error) {
	s := pushTransport(url)
	if s.Err != nil {
		return s, fmt.Errorf("%w (ssh transport %q for %s; no fallback)", s.Err, s.Name, url)
	}
	return s, nil
}

// transportAttrs is the audit fields naming the transport a push to url
// uses: transport, and key (the pinned key's fingerprint) when it has one,
// as the daemon-agent transport does. None when url is "".
func transportAttrs(url string) []string {
	if url == "" {
		return nil
	}
	s := pushTransport(url)
	kv := []string{"transport", s.Name}
	if s.Key != "" {
		kv = append(kv, "key", s.Key)
	}
	return kv
}

// pushErrorAttrs is transportAttrs for the URL of the *pushError in err.
func pushErrorAttrs(err error) []string {
	var pe *pushError
	if errors.As(err, &pe) {
		return transportAttrs(pe.url)
	}
	return nil
}

// pushOpts narrows pushProjectBranch.
type pushOpts struct {
	// task names the push task the push is for, for the audit log ("" for
	// a push of the daemon's own, e.g. the archive's).
	task string
	// why is what the push is for, for the audit log: "push_task",
	// "archive", "review".
	why string
	// repo, when set, is the one "org/name" to push (a push task's
	// source.repo); otherwise every repo of the project is pushed.
	repo string
}

// repoPush is one repo's successful push, or (skipped) publishAhead's
// decision that it needed none.
type repoPush struct {
	repo   string // the repo's directory in the workspace
	url    string
	result hostgit.PushResult
	// ahead is publishAhead's pre-check of the repo (zero from a bare
	// pushProjectBranch).
	ahead hostgit.AheadResult
	// skipped: publishAhead did not push the repo (in sync, or the archive's
	// behind); result then says where both refs already are.
	skipped bool
}

// pushed reports whether the push moved the remote ref (it was not already
// at the local tip).
func (r repoPush) pushed() bool { return !r.skipped && r.result.Status != hostgit.UpToDate }

// pushError is a failed push of one repo. Output is git's output (empty when
// the failure was not git's, e.g. a missing workspace), what goes into
// blocked_reason.
type pushError struct {
	repo   string
	url    string // the pinned URL, "" when the repo has none
	err    error
	output string
}

func (e *pushError) Error() string {
	msg := fmt.Sprintf("push of %s failed: %v", e.repo, e.err)
	if e.output != "" && !strings.Contains(msg, e.output) {
		msg += "\n" + e.output
	}
	return msg
}

func (e *pushError) Unwrap() error { return e.err }

// pushProjectBranch publishes the project branch of each of the project's
// repos (or only o.repo) from the shared workspace: a plain fast-forward push
// of refs/heads/<branch> to the repo's pinned URL, never forced, verified by
// reading the remote ref back. Upstream is recorded only when the branch has
// none yet and is not on the remote either — its first publish. A repo
// already level with the remote succeeds without pushing. Every push is
// audit-logged. It stops at the first repo that fails, returning the pushes
// that succeeded before it and a *pushError.
//
// The caller holds whatever keeps the shared tree still: a push task runs it
// under the commit reservation and the project's worktree lock.
func (d *Daemon) pushProjectBranch(projectPath string, p *project.Project, o pushOpts) ([]repoPush, error) {
	repos, err := pushRepos(p, o.repo)
	if err != nil {
		return nil, err
	}
	if d.runner == nil || d.runner.Workspaces == nil {
		return nil, errors.New("no workspace manager to push from")
	}
	shared, err := d.runner.Workspaces.Path(p.Branch)
	if err != nil {
		return nil, fmt.Errorf("workspace for %s: %w", p.Branch, err)
	}
	ctx := d.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var done []repoPush
	for _, r := range repos {
		rp, err := d.pushRepo(ctx, projectPath, shared, p.Branch, r, o)
		if err != nil {
			return done, err
		}
		done = append(done, rp)
	}
	return done, nil
}

// pushRepos is the project's repos to push: every one, or the one named
// "org/name" by only.
func pushRepos(p *project.Project, only string) ([]workspace.Repo, error) {
	all := workspaceReposFor(p)
	if only == "" {
		return all, nil
	}
	for _, r := range all {
		if strings.EqualFold(r.Identity, "github.com/"+only) {
			return []workspace.Repo{r}, nil
		}
	}
	return nil, fmt.Errorf("repo %q is not one of the project's repos", only)
}

// pushRepo pushes one repo and audit-logs the outcome.
func (d *Daemon) pushRepo(ctx context.Context, projectPath, shared, branch string, r workspace.Repo, o pushOpts) (repoPush, error) {
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	rp := repoPush{repo: r.DirName(), url: pushURL(r)}
	dir := filepath.Join(shared, rp.repo)
	fail := func(err error) (repoPush, error) {
		pe := &pushError{repo: rp.repo, url: rp.url, err: err}
		var ge *hostgit.Error
		if errors.As(err, &ge) {
			pe.output = ge.Output
		}
		d.audit.Log("push", append([]string{"path", projectPath, "task", o.task, "why", o.why, "repo", rp.repo, "branch", branch,
			"url", rp.url, "local", rp.result.Local, "remote", rp.result.Before,
			"outcome", "rejected", "err", err.Error()}, transportAttrs(rp.url)...)...)
		return rp, pe
	}
	if rp.url == "" {
		return fail(fmt.Errorf("no remote URL for repo identity %q", r.Identity))
	}
	if _, err := usableTransport(rp.url); err != nil {
		return fail(err)
	}
	first, err := firstPublish(ctx, dir, branch, rp.url)
	if err != nil {
		return fail(err)
	}
	res, err := hostgit.Push(ctx, hostgit.PushOptions{Dir: dir, Branch: branch, URL: rp.url, SetUpstream: first})
	rp.result = res
	if err != nil {
		return fail(err)
	}
	d.audit.Log("push", append([]string{"path", projectPath, "task", o.task, "why", o.why, "repo", rp.repo, "branch", branch,
		"url", rp.url, "local", res.Local, "remote_before", res.Before, "remote", res.Local,
		"outcome", string(res.Status), "upstream_set", fmt.Sprint(res.UpstreamSet)}, transportAttrs(rp.url)...)...)
	return rp, nil
}

// firstPublish reports whether pushing branch from dir is its first publish:
// it has no upstream yet and does not exist at url. Only then may the push
// record an upstream.
func firstPublish(ctx context.Context, dir, branch, url string) (bool, error) {
	if out, err := hostgit.Output(ctx, dir, "config", "--get", "branch."+branch+".remote"); err == nil && strings.TrimSpace(string(out)) != "" {
		return false, nil
	}
	remote, err := hostgit.RemoteRef(ctx, url, branch)
	if err != nil {
		return false, err
	}
	return remote == "", nil
}

// startPushTask executes push task t in place of a commit agent, with the
// project's commit reservation already taken (release ends it). It marks the
// task running and pushes off the scheduling goroutine, under the project's
// worktree lock, as a commit agent's launch would take it; the outcome is
// routed by finishPushTask. The push goes through publishAhead, so a remote
// that is ahead of or diverged from the local branch blocks with a precise
// reason before anything is pushed, while a remote already at the local tip
// is still an up-to-date success.
func (d *Daemon) startPushTask(projectPath string, p *project.Project, t *task.Task, release func()) {
	if !d.beginHandler() {
		release() // shutting down: the task stays ready for the next daemon
		return
	}
	d.markTaskRunning(t, "")
	repo := ""
	if t.Source != nil {
		repo = t.Source.Repo
	}
	d.audit.Log("push_task_started", "path", projectPath, "task", t.Name, "branch", p.Branch, "repo", repo)
	go func() {
		defer d.handlers.Done()
		defer release()
		if d.isStopped(projectPath) {
			d.releaseRunningTask(t.Path, "stopped")
			return
		}
		wtMu := d.worktreeLock(projectPath)
		wtMu.Lock()
		// Provisioned under the lock as for a commit agent; normally a no-op.
		if d.runner != nil && d.runner.Workspaces != nil {
			_, _ = d.runner.Workspaces.Create(d.ctx, p.Branch, workspaceReposFor(p))
		}
		pushes, err := d.publishAhead(projectPath, p, publishOpts{
			pushOpts:   pushOpts{task: t.Name, why: "push_task", repo: repo},
			pushInSync: true,
		})
		wtMu.Unlock()
		d.finishPushTask(projectPath, p, t, pushes, err, release)
		release()
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	}()
}

// finishPushTask records a push task's outcome. Success writes it committed,
// with a commits: entry (repo, tip) for every repo whose remote branch is now
// verified at its local tip — pushed now or already there, so a push the
// daemon died after and re-ran still records what it published — and hands it
// to afterCommitSession, the path a commit agent's committed push task always
// took. A failed push writes the task blocked and blocks the project with
// git's output, for a human (or the wolf) to resolve — the remote moved, the
// branch needs a rebase, or the credentials are wrong; it is never forced.
func (d *Daemon) finishPushTask(projectPath string, p *project.Project, t *task.Task, pushes []repoPush, pushErr error, release func()) {
	if pushErr != nil {
		if d.isStopped(projectPath) {
			// Stopped mid-push: `:start` re-runs it; the push is idempotent.
			d.releaseRunningTask(t.Path, "stopped")
			return
		}
		reason := fmt.Sprintf("push task %q: %v", t.Name, pushErr)
		if err := task.Update(t.Path, func(cur *task.Task) bool {
			cur.Status = task.StatusBlocked
			cur.BlockedReason = reason
			return true
		}); err != nil {
			d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		}
		d.audit.Log("push_task_failed", append([]string{"path", projectPath, "task", t.Name, "err", pushErr.Error()},
			pushErrorAttrs(pushErr)...)...)
		d.transitionProjectBlocked(projectPath, p, reason)
		return
	}
	var commits []task.Commit
	var parts []string
	for _, rp := range pushes {
		commits = append(commits, task.Commit{Repo: rp.repo, Hash: rp.result.Local})
		if rp.pushed() {
			parts = append(parts, fmt.Sprintf("%s %s to %s", rp.repo, rp.result.Status, rp.result.Local))
		} else {
			parts = append(parts, fmt.Sprintf("%s already at %s", rp.repo, rp.result.Local))
		}
	}
	summary := fmt.Sprintf("The daemon published %s: %s.", p.Branch, strings.Join(parts, "; "))
	if err := task.Update(t.Path, func(cur *task.Task) bool {
		cur.Status = task.StatusCommitted
		cur.Commits = commits
		cur.Summary = summary
		cur.BlockedReason = ""
		return true
	}); err != nil {
		d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("push task %q pushed but could not be saved: %v", t.Name, err))
		return
	}
	d.audit.Log("push_task_committed", "path", projectPath, "task", t.Name, "commits", formatCommits(commits))
	d.afterCommitSession(projectPath, t.Path, p, "", nil, release)
}
