package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// publishAhead is the daemon's one rule for "does this project branch need
// publishing": per repo, hostgit.CheckAhead against the pinned URL, then push
// what is ahead through pushProjectBranch. The archive, push tasks and (via
// why "review") the review loop all go through it, so they cannot drift into
// different policies.

// publishOpts narrows publishAhead.
type publishOpts struct {
	pushOpts
	// lenient is the archive's rule: a repo behind its remote (which already
	// holds all of it) is skipped, and a diverged one is pushed anyway so its
	// rejection comes back with git's output. Otherwise both are refused,
	// before any push, with a precise reason.
	lenient bool
	// pushInSync pushes a repo already level with its remote too — an
	// up-to-date no-op that re-verifies the remote ref — as a push task always
	// has; otherwise an in-sync repo is skipped.
	pushInSync bool
}

// publishAhead publishes, from the shared workspace, the project branch of
// each of the project's repos (or only o.repo) that is ahead of the branch at
// its pinned URL, including one not on the remote yet (its first publish, which
// records the upstream). An in-sync repo is skipped; a behind or diverged one
// is a *pushError saying so (see publishOpts for the archive's exceptions).
// Every repo's state is audit-logged (publish_check), and a dirty shared
// checkout is warned about but pushed anyway: only commits are published.
//
// It returns every repo it handled, in order — pushed, or skipped with
// repoPush.skipped set — and stops at the first that fails, returning those
// before it and a *pushError. The caller holds the project's worktree lock
// (and, outside a cleanup, the commit reservation), so the branch is still.
func (d *Daemon) publishAhead(projectPath string, p *project.Project, o publishOpts) ([]repoPush, error) {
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
		rp, err := d.publishRepo(ctx, projectPath, shared, p, r, o)
		if err != nil {
			return done, err
		}
		done = append(done, rp...)
	}
	return done, nil
}

// publishRepo is publishAhead for one repo.
func (d *Daemon) publishRepo(ctx context.Context, projectPath, shared string, p *project.Project, r workspace.Repo, o publishOpts) ([]repoPush, error) {
	dir := r.DirName()
	url := pushURL(r)
	if url == "" {
		return nil, &pushError{repo: dir, err: fmt.Errorf("no remote URL for repo identity %q", r.Identity)}
	}
	checkout := filepath.Join(shared, dir)
	ahead, err := checkAhead(ctx, checkout, url, p.Branch)
	if err != nil {
		d.audit.Log("publish_check_failed", append([]string{"path", projectPath, "task", o.task, "why", o.why, "repo", dir,
			"branch", p.Branch, "url", url, "err", err.Error()}, transportAttrs(url)...)...)
		pe := &pushError{repo: dir, url: url, err: err}
		var ge *hostgit.Error
		if errors.As(err, &ge) {
			pe.output = ge.Output
		}
		return nil, pe
	}
	d.audit.Log("publish_check", "path", projectPath, "task", o.task, "why", o.why, "repo", dir,
		"branch", p.Branch, "url", url, "local", ahead.Local, "remote", ahead.Remote, "state", string(ahead.State))

	skip := func() ([]repoPush, error) {
		return []repoPush{{repo: dir, url: url, ahead: ahead, skipped: true,
			result: hostgit.PushResult{Status: hostgit.UpToDate, Local: ahead.Local, Before: ahead.Remote}}}, nil
	}
	switch ahead.State {
	case hostgit.InSync:
		if !o.pushInSync {
			return skip()
		}
	case hostgit.Behind:
		if o.lenient {
			return skip()
		}
		return nil, d.refusePush(projectPath, p.Branch, url, dir, ahead, o, fmt.Sprintf(
			"remote %s is ahead of local (%s vs %s): someone pushed to the PR branch; fetch/rebase needed",
			p.Branch, shortSHA(ahead.Remote), shortSHA(ahead.Local)))
	case hostgit.Diverged:
		if !o.lenient {
			return nil, d.refusePush(projectPath, p.Branch, url, dir, ahead, o, fmt.Sprintf(
				"remote %s has diverged from local (%s vs %s): someone pushed to the PR branch; fetch/rebase needed",
				p.Branch, shortSHA(ahead.Remote), shortSHA(ahead.Local)))
		}
	}

	d.warnIfDirty(ctx, projectPath, checkout, dir, o)
	pushes, err := d.pushProjectBranch(projectPath, p, pushOpts{task: o.task, why: o.why, repo: strings.TrimPrefix(r.Identity, "github.com/")})
	for i := range pushes {
		pushes[i].ahead = ahead
	}
	return pushes, err
}

// refusePush is the *pushError for a repo the pre-check will not push (its
// remote is behind or diverged from it), audit-logged as a rejected push so
// the push log shows every publish that did not land.
func (d *Daemon) refusePush(projectPath, branch, url, repo string, ahead hostgit.AheadResult, o publishOpts, reason string) error {
	err := errors.New("refusing a non-fast-forward push: " + reason)
	d.audit.Log("push", append([]string{"path", projectPath, "task", o.task, "why", o.why, "repo", repo, "branch", branch,
		"url", url, "local", ahead.Local, "remote", ahead.Remote, "state", string(ahead.State),
		"outcome", "rejected", "err", err.Error()}, transportAttrs(url)...)...)
	return &pushError{repo: repo, url: url, err: err}
}

// warnIfDirty audit-logs a warning when the shared checkout has uncommitted
// changes at publish time. It never blocks: what is published is the branch's
// commits, and prepareIntegration already refuses a dirty tree where that can
// corrupt an integration.
func (d *Daemon) warnIfDirty(ctx context.Context, projectPath, checkout, repo string, o publishOpts) {
	out, err := hostgit.Output(ctx, checkout, "status", "--porcelain")
	if err != nil {
		d.audit.Log("publish_status_failed", "path", projectPath, "task", o.task, "why", o.why, "repo", repo,
			"err", err.Error())
		return
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return
	}
	shown := lines
	if len(shown) > 10 {
		shown = append(shown[:10:10], fmt.Sprintf("... and %d more", len(lines)-10))
	}
	d.audit.Log("publish_dirty", "path", projectPath, "task", o.task, "why", o.why, "repo", repo,
		"count", fmt.Sprint(len(lines)), "status", strings.Join(shown, "; "))
}

// shortSHA abbreviates a commit for a message; "" (no remote branch) is "missing".
func shortSHA(sha string) string {
	switch {
	case sha == "":
		return "missing"
	case len(sha) > 12:
		return sha[:12]
	}
	return sha
}
