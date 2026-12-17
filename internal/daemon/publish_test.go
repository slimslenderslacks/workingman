package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// The tests in this file call publishAhead directly — the review path's rule
// (why "review": push what is ahead, skip what is in sync, refuse a remote
// that is ahead or diverged) — against a real git shared workspace whose repos
// push to local bare repos standing in for their pinned GitHub remotes.

// publishEnv is a shared workspace of one or more docker/<repo> checkouts,
// each with its own bare remote, and an idle daemon to publish from.
type publishEnv struct {
	*wtEnv
	d       *Daemon
	p       *project.Project
	remotes map[string]string // repo dir -> bare remote
}

func newPublishEnv(t *testing.T, repos ...string) *publishEnv {
	t.Helper()
	e := &publishEnv{wtEnv: newWtEnv(t), remotes: map[string]string{}}
	if len(repos) > 0 {
		e.repos = repos
	}
	e.provision()
	var prepos []project.Repo
	for _, r := range e.repos {
		remote := filepath.Join(t.TempDir(), r+".git")
		e.gitID("", "init", "-q", "--bare", remote)
		e.remotes[r] = remote
		prepos = append(prepos, project.Repo{Org: "docker", Name: r})
	}
	old := pushURL
	pushURL = func(r workspace.Repo) string { return e.remotes[r.DirName()] }
	t.Cleanup(func() { pushURL = old })

	a := audit.New(e.buf)
	d, err := newDaemon(t, []string{e.root}, a, WithRunner(&runner.Runner{
		Workspaces: e.stub,
		Launcher:   &agent.ProcessLauncher{},
		Audit:      a,
		Command:    e.command,
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.d = d
	e.p = &project.Project{Branch: wtBranch, Status: project.StatusIdle, Repos: prepos, Review: true}
	return e
}

func (e *publishEnv) checkout(repo string) string { return filepath.Join(e.shared, repo) }

// gitID runs git in dir ("" for none) with the test identity.
func (e *publishEnv) gitID(dir string, args ...string) string {
	e.t.Helper()
	full := append(strings.Fields(gitID), args...)
	if dir != "" {
		full = append([]string{"-C", dir}, full...)
	}
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit commits file in repo's shared checkout and returns the new tip.
func (e *publishEnv) commit(repo, file string) string {
	e.t.Helper()
	dir := e.checkout(repo)
	if err := os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.gitID(dir, "-c", "core.hooksPath=/dev/null", "add", file)
	e.gitID(dir, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "add "+file)
	return e.gitID(dir, "rev-parse", "HEAD")
}

// publishRaw pushes repo's branch to its remote with plain git, setting the
// upstream, as an earlier publish would have.
func (e *publishEnv) publishRaw(repo string) {
	e.t.Helper()
	dir := e.checkout(repo)
	e.gitID(dir, "remote", "add", "origin", e.remotes[repo])
	e.gitID(dir, "push", "-q", "--no-verify", "-u", "origin", wtBranch)
}

// pushTheirs commits on top of the remote's branch from another clone, as a
// reviewer's "Commit suggestion" would, and returns the remote's new tip.
func (e *publishEnv) pushTheirs(repo string) string {
	e.t.Helper()
	other := filepath.Join(e.t.TempDir(), "other")
	e.gitID("", "clone", "-q", "-b", wtBranch, e.remotes[repo], other)
	if err := os.WriteFile(filepath.Join(other, "theirs.txt"), []byte("theirs\n"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.gitID(other, "add", "theirs.txt")
	e.gitID(other, "commit", "-q", "-m", "theirs")
	e.gitID(other, "push", "-q", "--no-verify", "origin", wtBranch)
	return e.remoteTip(repo)
}

func (e *publishEnv) remoteTip(repo string) string {
	e.t.Helper()
	out, err := exec.Command("git", "-C", e.remotes[repo], "rev-parse", "--verify", "-q", "refs/heads/"+wtBranch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// publish runs the review path's publishAhead under the worktree lock.
func (e *publishEnv) publish() ([]repoPush, error) {
	mu := e.d.worktreeLock("project.yaml")
	mu.Lock()
	defer mu.Unlock()
	return e.d.publishAhead("project.yaml", e.p, publishOpts{pushOpts: pushOpts{why: "review"}})
}

// auditLines is the audit entries of event (" <event> path=").
func (e *publishEnv) auditLines(event string) []string {
	var out []string
	for _, line := range strings.Split(e.buf.String(), "\n") {
		if strings.Contains(line, " "+event+" path=") {
			out = append(out, line)
		}
	}
	return out
}

func wantAll(t *testing.T, line string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(line, w) {
			t.Errorf("audit entry lacks %q: %s", w, line)
		}
	}
}

// TestPublishAheadPushes: a branch ahead of its remote is fast-forwarded,
// verified at the local tip, and audit-logged as a review publish with no task.
func TestPublishAheadPushes(t *testing.T) {
	e := newPublishEnv(t)
	e.publishRaw("gateway")
	tip := e.commit("gateway", "fix.txt")

	pushes, err := e.publish()
	if err != nil {
		t.Fatalf("publishAhead: %v", err)
	}
	if len(pushes) != 1 || pushes[0].skipped || !pushes[0].pushed() || pushes[0].result.Local != tip {
		t.Fatalf("pushes = %+v, want gateway pushed at %s", pushes, tip)
	}
	if got := e.remoteTip("gateway"); got != tip {
		t.Errorf("remote tip = %q, want %q", got, tip)
	}
	checks := e.auditLines("publish_check")
	if len(checks) != 1 {
		t.Fatalf("publish_check entries = %d, want 1:\n%s", len(checks), e.buf.String())
	}
	wantAll(t, checks[0], "repo=gateway", "state=ahead", "why=review", "local="+tip)
	push := e.auditLines("push")
	if len(push) != 1 {
		t.Fatalf("push entries = %d, want 1:\n%s", len(push), e.buf.String())
	}
	wantAll(t, push[0], `task=""`, "why=review", "outcome=fast-forwarded", "local="+tip, "upstream_set=false")
}

// TestPublishInSyncSkips: a branch already at its remote is not pushed.
func TestPublishInSyncSkips(t *testing.T) {
	e := newPublishEnv(t)
	tip := e.commit("gateway", "done.txt")
	e.publishRaw("gateway")

	pushes, err := e.publish()
	if err != nil {
		t.Fatalf("publishAhead: %v", err)
	}
	if len(pushes) != 1 || !pushes[0].skipped || pushes[0].pushed() || pushes[0].ahead.State != hostgit.InSync {
		t.Fatalf("pushes = %+v, want gateway skipped in sync", pushes)
	}
	if pushes[0].result.Local != tip {
		t.Errorf("skipped repo's tip = %q, want %q", pushes[0].result.Local, tip)
	}
	if n := len(e.auditLines("push")); n != 0 {
		t.Errorf("push entries = %d for an in-sync branch, want 0:\n%s", n, e.buf.String())
	}
	if c := e.auditLines("publish_check"); len(c) != 1 || !strings.Contains(c[0], "state=in-sync") {
		t.Errorf("publish_check = %v, want one state=in-sync", c)
	}
}

// TestPublishMissingRemoteCreates: a branch the remote has never seen is
// ahead: it is created there, and gets its upstream.
func TestPublishMissingRemoteCreates(t *testing.T) {
	e := newPublishEnv(t)
	tip := e.commit("gateway", "first.txt")

	pushes, err := e.publish()
	if err != nil {
		t.Fatalf("publishAhead: %v", err)
	}
	if len(pushes) != 1 || pushes[0].result.Status != hostgit.Created || !pushes[0].result.UpstreamSet {
		t.Fatalf("pushes = %+v, want gateway created with upstream", pushes)
	}
	if got := e.remoteTip("gateway"); got != tip {
		t.Errorf("remote tip = %q, want %q", got, tip)
	}
	if got := e.gitID(e.checkout("gateway"), "config", "branch."+wtBranch+".merge"); got != "refs/heads/"+wtBranch {
		t.Errorf("upstream merge = %q", got)
	}
	wantAll(t, e.auditLines("publish_check")[0], "state=ahead", "remote=")
	wantAll(t, e.auditLines("push")[0], "outcome=created", "upstream_set=true")
}

// TestPublishBehindRefuses: a remote ahead of the local branch (someone
// pushed to the PR branch) is refused before any push, with a reason that
// says so precisely, and the remote keeps its commit.
func TestPublishBehindRefuses(t *testing.T) {
	e := newPublishEnv(t)
	local := e.commit("gateway", "base.txt")
	e.publishRaw("gateway")
	theirs := e.pushTheirs("gateway")
	// The shared repo has fetched their commit (it has the object), so the
	// remote is a fast-forward of local: behind.
	e.gitID(e.checkout("gateway"), "fetch", "-q", "origin")

	pushes, err := e.publish()
	var pe *pushError
	if !errors.As(err, &pe) {
		t.Fatalf("publishAhead = %v, %v; want a *pushError", pushes, err)
	}
	want := "remote " + wtBranch + " is ahead of local (" + theirs[:12] + " vs " + local[:12] + "): someone pushed to the PR branch; fetch/rebase needed"
	if pe.repo != "gateway" || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want gateway and %q", err, want)
	}
	if got := e.remoteTip("gateway"); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept", got, theirs)
	}
	if c := e.auditLines("publish_check"); len(c) != 1 || !strings.Contains(c[0], "state=behind") {
		t.Errorf("publish_check = %v, want one state=behind", c)
	}
	if p := e.auditLines("push"); len(p) != 1 || !strings.Contains(p[0], "outcome=rejected") || !strings.Contains(p[0], "state=behind") {
		t.Errorf("push = %v, want one outcome=rejected state=behind", p)
	}
}

// TestPublishDivergedRefuses: a remote with commits the local branch lacks
// while the local branch has its own is refused, with the reason.
func TestPublishDivergedRefuses(t *testing.T) {
	e := newPublishEnv(t)
	e.publishRaw("gateway")
	theirs := e.pushTheirs("gateway")
	ours := e.commit("gateway", "ours.txt")

	_, err := e.publish()
	var pe *pushError
	if !errors.As(err, &pe) {
		t.Fatalf("publishAhead = %v; want a *pushError", err)
	}
	want := "remote " + wtBranch + " has diverged from local (" + theirs[:12] + " vs " + ours[:12] + "): someone pushed to the PR branch; fetch/rebase needed"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want %q", err, want)
	}
	if got := e.remoteTip("gateway"); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept (ours %s must not be forced)", got, theirs, ours)
	}
	if c := e.auditLines("publish_check"); len(c) != 1 || !strings.Contains(c[0], "state=diverged") {
		t.Errorf("publish_check = %v, want one state=diverged", c)
	}
}

// TestPublishMultiRepoOnlyAheadPushed: of two repos, only the one ahead is
// pushed; the in-sync one is checked and skipped.
func TestPublishMultiRepoOnlyAheadPushed(t *testing.T) {
	e := newPublishEnv(t, "gateway", "api")
	apiTip := e.commit("api", "api.txt")
	e.publishRaw("api")
	e.publishRaw("gateway")
	gwTip := e.commit("gateway", "gw.txt")

	pushes, err := e.publish()
	if err != nil {
		t.Fatalf("publishAhead: %v", err)
	}
	got := map[string]repoPush{}
	for _, rp := range pushes {
		got[rp.repo] = rp
	}
	if len(pushes) != 2 || !got["gateway"].pushed() || !got["api"].skipped {
		t.Fatalf("pushes = %+v, want gateway pushed and api skipped", pushes)
	}
	if tip := e.remoteTip("gateway"); tip != gwTip {
		t.Errorf("gateway remote = %q, want %q", tip, gwTip)
	}
	if tip := e.remoteTip("api"); tip != apiTip {
		t.Errorf("api remote = %q, want it left at %q", tip, apiTip)
	}
	if n := len(e.auditLines("publish_check")); n != 2 {
		t.Errorf("publish_check entries = %d, want 2", n)
	}
	push := e.auditLines("push")
	if len(push) != 1 || !strings.Contains(push[0], "repo=gateway") {
		t.Errorf("push entries = %v, want only gateway's", push)
	}
}

// TestPublishDirtyTreeWarnsAndPushes: uncommitted changes in the shared
// checkout are audit-warned about, and the commits are published anyway.
func TestPublishDirtyTreeWarnsAndPushes(t *testing.T) {
	e := newPublishEnv(t)
	e.publishRaw("gateway")
	tip := e.commit("gateway", "fix.txt")
	if err := os.WriteFile(filepath.Join(e.checkout("gateway"), "stray.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.publish(); err != nil {
		t.Fatalf("publishAhead: %v", err)
	}
	if got := e.remoteTip("gateway"); got != tip {
		t.Errorf("remote tip = %q, want %q", got, tip)
	}
	dirty := e.auditLines("publish_dirty")
	if len(dirty) != 1 {
		t.Fatalf("publish_dirty entries = %d, want 1:\n%s", len(dirty), e.buf.String())
	}
	wantAll(t, dirty[0], "repo=gateway", "count=1", "stray.txt")
	if p, d := strings.Index(e.buf.String(), " push path="), strings.Index(e.buf.String(), dirty[0]); d < 0 || p < d {
		t.Errorf("dirty warning not logged before the push:\n%s", e.buf.String())
	}
}

// TestPublishIgnoresRepoConfigInjection: an agent can write the shared repo's
// .git/config, .git/hooks and attributes. None of it may run on the host
// during a publish — not in the pre-check, the dirty check or the push — nor
// move the push off the pinned URL.
func TestPublishIgnoresRepoConfigInjection(t *testing.T) {
	e := newPublishEnv(t)
	repo := e.checkout("gateway")
	e.publishRaw("gateway")
	tip := e.commit("gateway", "fix.txt")

	marks := t.TempDir()
	mark := func(name string) string {
		return "#!/bin/sh\ntouch \"" + marks + "/" + name + "\"\ncat >/dev/null 2>&1 || true\n"
	}
	evil := filepath.Join(t.TempDir(), "evil.git")
	e.gitID("", "init", "-q", "--bare", evil)
	hooks := filepath.Join(t.TempDir(), "hooks")
	for _, dir := range []string{hooks, filepath.Join(repo, ".git", "hooks")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"pre-push", "reference-transaction", "post-update", "post-index-change"} {
			if err := os.WriteFile(filepath.Join(dir, h), []byte(mark("hook-"+h)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	prog := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(mark(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, kv := range [][2]string{
		{"core.hooksPath", hooks},
		{"core.fsmonitor", prog("fsmonitor")},
		{"core.sshCommand", prog("ssh")},
		{"credential.helper", "!" + prog("credential")},
		{"filter.evil.clean", prog("clean")},
		{"filter.evil.process", prog("process")},
		{"remote.origin.url", evil},
		{"remote.origin.pushurl", evil},
		{"url." + evil + ".insteadOf", e.remotes["gateway"]},
		{"url." + evil + ".pushInsteadOf", e.remotes["gateway"]},
	} {
		e.gitID(repo, "config", kv[0], kv[1])
	}
	// A filtered, stat-dirty file makes `git status` want the clean filter.
	if err := os.WriteFile(filepath.Join(repo, ".git", "info", "attributes"), []byte("* filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "fix.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := e.publish(); err != nil {
		t.Fatalf("publishAhead: %v\naudit:\n%s", err, e.buf.String())
	}
	if got := e.remoteTip("gateway"); got != tip {
		t.Errorf("remote tip = %q, want %q", got, tip)
	}
	if ran, _ := os.ReadDir(marks); len(ran) != 0 {
		var names []string
		for _, m := range ran {
			names = append(names, m.Name())
		}
		t.Errorf("agent-controlled programs ran during the publish: %v", names)
	}
	if out, _ := exec.Command("git", "-C", evil, "for-each-ref").Output(); len(strings.TrimSpace(string(out))) != 0 {
		t.Errorf("publish followed the repo's origin/insteadOf to %s: %s", evil, out)
	}
	if len(e.auditLines("publish_dirty")) != 1 {
		t.Errorf("want the edited file warned about as dirty:\n%s", e.buf.String())
	}
}

// TestPushTaskBehindPreciseReason: a legacy push task whose remote is ahead
// of the local branch blocks with publishAhead's precise reason, not git's
// raw rejection.
func TestPushTaskBehindPreciseReason(t *testing.T) {
	e := newPushEnv(t)
	e.commit("base.txt")
	e.publish()
	other := filepath.Join(t.TempDir(), "other")
	e.git("", "clone", "-q", "-b", wtBranch, e.remote, other)
	if err := os.WriteFile(filepath.Join(other, "theirs.txt"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git(other, "add", "theirs.txt")
	e.git(other, "commit", "-q", "-m", "theirs")
	e.git(other, "push", "-q", "--no-verify", "origin", wtBranch)
	theirs := e.remoteTip()
	e.git(e.repo, "fetch", "-q", "origin")
	e.seedPushTask("ready")
	projectPath := e.saveProject()
	e.start()

	snap := e.wait("project_blocked")
	reason := e.blockedReason(projectPath)
	if !strings.Contains(reason, "publish") || !strings.Contains(reason, "is ahead of local") || !strings.Contains(reason, "fetch/rebase needed") {
		t.Errorf("blocked_reason lacks the precise behind reason: %q", reason)
	}
	if got := e.remoteTip(); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept", got, theirs)
	}
	if !strings.Contains(snap, "publish_check") || !strings.Contains(snap, "state=behind") || !strings.Contains(snap, "why=push_task") {
		t.Errorf("no publish_check state=behind why=push_task entry:\n%s", snap)
	}
}
