package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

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
// its rejection comes back with git's output. It stops at the first repo that
// fails, returning a *pushError.
//
// It runs under the project's worktree lock; the cleanup has already drained
// every task and integration, and admits no new one while the request is set.
func (d *Daemon) publishArchive(projectPath string, p *project.Project) error {
	if d.runner == nil || d.runner.Workspaces == nil {
		return errors.New("no workspace manager to push from")
	}
	shared, err := d.runner.Workspaces.Path(p.Branch)
	if err != nil {
		return err
	}
	ctx := d.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	wtMu := d.worktreeLock(projectPath)
	wtMu.Lock()
	defer wtMu.Unlock()
	for _, r := range workspaceReposFor(p) {
		dir := r.DirName()
		url := pushURL(r)
		if url == "" {
			return &pushError{repo: dir, err: errors.New("no remote URL for repo identity " + r.Identity)}
		}
		ahead, err := checkAhead(ctx, filepath.Join(shared, dir), url, p.Branch)
		if err != nil {
			d.audit.Log("archive_push_check_failed", "path", projectPath, "repo", dir, "branch", p.Branch,
				"url", url, "err", err.Error())
			pe := &pushError{repo: dir, err: err}
			var ge *hostgit.Error
			if errors.As(err, &ge) {
				pe.output = ge.Output
			}
			return pe
		}
		if ahead.State == hostgit.InSync || ahead.State == hostgit.Behind {
			d.audit.Log("archive_push_skipped", "path", projectPath, "repo", dir, "branch", p.Branch,
				"url", url, "local", ahead.Local, "remote", ahead.Remote, "state", string(ahead.State))
			continue
		}
		if _, err := d.pushProjectBranch(projectPath, p, pushOpts{repo: strings.TrimPrefix(r.Identity, "github.com/")}); err != nil {
			return err
		}
	}
	return nil
}

// checkAhead bounds hostgit.CheckAhead's ls-remote as a push is bounded.
func checkAhead(ctx context.Context, dir, url, branch string) (hostgit.AheadResult, error) {
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	return hostgit.CheckAhead(ctx, dir, url, branch)
}
