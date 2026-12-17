package daemon

import (
	"context"

	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
)

// The archive agent classifies and commits but never pushes: its sandbox has
// no egress to the git host. Once its session ends with `cleaned: true`,
// afterArchiveSession has the daemon publish, on the host, every repo whose
// project branch is ahead of the remote, through pushProjectBranch — the same
// hardened, verified, audit-logged push a push task gets — and only after that
// succeeds does it write `archive: true`.

// archivePublish is the daemon's publish step of a cleanup. A var so the tests
// whose stub workspaces are not git repos can stand it in.
var archivePublish = (*Daemon).publishArchive

// publishArchive pushes the project branch of each of the project's repos that
// is ahead of the branch at its pinned URL — or not on it yet — and skips
// (audit-logging why) each repo with nothing ahead: in sync, or behind a
// remote that already holds all of it. A diverged branch is pushed anyway, so
// its rejection comes back with git's output. It is publishAhead's lenient
// rule, and stops at the first repo that fails, returning a *pushError.
//
// It runs under the project's worktree lock; the cleanup has already drained
// every task and integration, and admits no new one while the request is set.
func (d *Daemon) publishArchive(projectPath string, p *project.Project) error {
	wtMu := d.worktreeLock(projectPath)
	wtMu.Lock()
	defer wtMu.Unlock()
	pushes, err := d.publishAhead(projectPath, p, publishOpts{pushOpts: pushOpts{why: "archive"}, lenient: true})
	for _, rp := range pushes {
		if rp.skipped {
			d.audit.Log("archive_push_skipped", "path", projectPath, "repo", rp.repo, "branch", p.Branch,
				"url", rp.url, "local", rp.ahead.Local, "remote", rp.ahead.Remote, "state", string(rp.ahead.State))
		}
	}
	return err
}

// checkAhead bounds hostgit.CheckAhead's ls-remote as a push is bounded. A
// URL whose transport is unavailable fails before git runs, with the
// transport's reason (see usableTransport).
func checkAhead(ctx context.Context, dir, url, branch string) (hostgit.AheadResult, error) {
	if _, err := usableTransport(url); err != nil {
		return hostgit.AheadResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	return hostgit.CheckAhead(ctx, dir, url, branch)
}
