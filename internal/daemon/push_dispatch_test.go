package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// The tests in this file run push tasks end to end: the daemon, not a commit
// agent, publishes the project branch from a real git shared workspace to a
// local bare repo standing in for the pinned GitHub remote.

// pushEnv is a worktree env whose gateway repo pushes to a local bare repo.
type pushEnv struct {
	*wtEnv
	repo   string // the shared workspace's gateway checkout
	remote string // the bare repo pushURL resolves github.com/docker/gateway to
}

func newPushEnv(t *testing.T) *pushEnv {
	t.Helper()
	e := &pushEnv{wtEnv: newWtEnv(t)}
	e.provision()
	e.repo = filepath.Join(e.shared, "gateway")
	e.remote = filepath.Join(t.TempDir(), "gateway.git")
	e.git("", "init", "-q", "--bare", e.remote)
	old := pushURL
	pushURL = func(r workspace.Repo) string {
		if r.Identity == "github.com/docker/gateway" {
			return e.remote
		}
		return ""
	}
	t.Cleanup(func() { pushURL = old })
	return e
}

// git runs git in dir ("" for none) with the test identity.
func (e *pushEnv) git(dir string, args ...string) string {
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

// commit makes a commit in the shared checkout and returns HEAD.
func (e *pushEnv) commit(file string) string {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.repo, file), []byte(file+"\n"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.git(e.repo, "add", file)
	e.git(e.repo, "commit", "-q", "-m", "add "+file)
	return e.git(e.repo, "rev-parse", "HEAD")
}

// publish pushes the branch to the remote as the PR's first publish would
// have, with an upstream.
func (e *pushEnv) publish() {
	e.t.Helper()
	e.git(e.repo, "remote", "add", "origin", e.remote)
	e.git(e.repo, "push", "-q", "--no-verify", "-u", "origin", wtBranch)
}

func (e *pushEnv) remoteTip() string {
	e.t.Helper()
	out, err := exec.Command("git", "-C", e.remote, "rev-parse", "--verify", "-q", "refs/heads/"+wtBranch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// seedPushTask writes a ready pr-push task for docker/gateway.
func (e *pushEnv) seedPushTask(status task.Status) {
	e.t.Helper()
	mustSaveTask(e.t, e.taskPath("publish"), &task.Task{
		Name:   "publish",
		Status: status,
		Source: &task.Source{Kind: task.SourceKindPush, Repo: "docker/gateway"},
	})
}

// expectCommitted waits for the push task to be committed and checks it
// recorded want as gateway's commit, and that no agent ran it.
func (e *pushEnv) expectCommitted(want string) string {
	e.t.Helper()
	snap := e.wait("push_task_committed")
	tk := e.loadTask("publish")
	if tk.Status != task.StatusCommitted {
		e.t.Fatalf("push task status = %s, want committed\naudit:\n%s", tk.Status, snap)
	}
	if len(tk.Commits) != 1 || tk.Commits[0].Repo != "gateway" || tk.Commits[0].Hash != want {
		e.t.Errorf("commits = %+v, want gateway=%s", tk.Commits, want)
	}
	if got := e.remoteTip(); got != want {
		e.t.Errorf("remote tip = %q, want %q", got, want)
	}
	if n := e.count(agent.CommitAgent) + e.count(agent.TaskAgent); n != 0 {
		e.t.Errorf("push task launched %d agents, want 0", n)
	}
	return snap
}

// pushLine is the audit line of the daemon's push of gateway.
func pushLine(t *testing.T, snap string) string {
	t.Helper()
	for _, line := range strings.Split(snap, "\n") {
		if strings.Contains(line, " push path=") && strings.Contains(line, "repo=gateway") {
			return line
		}
	}
	t.Fatalf("no push audit entry:\n%s", snap)
	return ""
}

// TestPushTaskPushedByDaemon: a ready pr-push task is executed by the daemon
// itself — never a commit agent — as a fast-forward of the PR branch,
// recorded committed with the pushed tip and audit-logged.
func TestPushTaskPushedByDaemon(t *testing.T) {
	e := newPushEnv(t)
	e.publish()
	tip := e.commit("fix.txt")
	e.seedPushTask(task.StatusReady)
	e.saveProject()
	e.start()

	snap := e.expectCommitted(tip)
	line := pushLine(t, snap)
	for _, want := range []string{"task=publish", "branch=" + wtBranch, "local=" + tip, "outcome=fast-forwarded", "upstream_set=false"} {
		if !strings.Contains(line, want) {
			t.Errorf("push audit entry lacks %q: %s", want, line)
		}
	}
	// The task skips the task agent, so the daemon marks it running itself,
	// before it pushes.
	if r, p := strings.Index(snap, "task_running task=publish"), strings.Index(snap, line); r < 0 || r > p {
		t.Errorf("push task not marked running before the push:\n%s", snap)
	}
}

// TestPushTaskFirstPublishSetsUpstream: a branch with no upstream that the
// remote does not have yet is created there and gets its upstream.
func TestPushTaskFirstPublishSetsUpstream(t *testing.T) {
	e := newPushEnv(t)
	tip := e.commit("first.txt")
	e.seedPushTask(task.StatusReady)
	e.saveProject()
	e.start()

	snap := e.expectCommitted(tip)
	line := pushLine(t, snap)
	if !strings.Contains(line, "outcome=created") || !strings.Contains(line, "upstream_set=true") {
		t.Errorf("push audit entry = %s, want outcome=created upstream_set=true", line)
	}
	if got := e.git(e.repo, "config", "branch."+wtBranch+".merge"); got != "refs/heads/"+wtBranch {
		t.Errorf("upstream merge = %q", got)
	}
}

// TestPushTaskNothingToPush: a remote already at the local tip is success.
func TestPushTaskNothingToPush(t *testing.T) {
	e := newPushEnv(t)
	e.commit("done.txt")
	e.publish()
	tip := e.git(e.repo, "rev-parse", "HEAD")
	e.seedPushTask(task.StatusReady)
	e.saveProject()
	e.start()

	snap := e.expectCommitted(tip)
	if line := pushLine(t, snap); !strings.Contains(line, "outcome=up-to-date") {
		t.Errorf("push audit entry = %s, want outcome=up-to-date", line)
	}
}

// TestPushTaskRejectedBlocksProject: when the remote branch moved on (a
// non-fast-forward), nothing is forced: the task and the project are blocked
// with git's output, and the remote keeps its commit.
func TestPushTaskRejectedBlocksProject(t *testing.T) {
	e := newPushEnv(t)
	e.publish()
	// Someone else pushes to the PR branch...
	other := filepath.Join(t.TempDir(), "other")
	e.git("", "clone", "-q", "-b", wtBranch, e.remote, other)
	if err := os.WriteFile(filepath.Join(other, "theirs.txt"), []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git(other, "add", "theirs.txt")
	e.git(other, "commit", "-q", "-m", "theirs")
	e.git(other, "push", "-q", "--no-verify", "origin", wtBranch)
	theirs := e.remoteTip()
	// ...while our fix is committed locally.
	local := e.commit("ours.txt")
	e.seedPushTask(task.StatusReady)
	projectPath := e.saveProject()
	e.start()

	snap := e.wait("project_blocked")
	reason := e.blockedReason(projectPath)
	if !strings.Contains(reason, "publish") || !(strings.Contains(reason, "rejected") || strings.Contains(reason, "non-fast-forward") || strings.Contains(reason, "fetch first")) {
		t.Errorf("blocked_reason lacks the task or git's rejection: %q", reason)
	}
	tk := e.loadTask("publish")
	if tk.Status != task.StatusBlocked || tk.BlockedReason == "" {
		t.Errorf("push task = %s (%q), want blocked with a reason", tk.Status, tk.BlockedReason)
	}
	if got := e.remoteTip(); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept (ours %s must not be forced)", got, theirs, local)
	}
	if line := pushLine(t, snap); !strings.Contains(line, "outcome=rejected") || !strings.Contains(line, "local="+local) {
		t.Errorf("push audit entry = %s, want outcome=rejected local=%s", line, local)
	}
	if n := e.count(agent.CommitAgent); n != 0 {
		t.Errorf("push task launched %d commit agents, want 0", n)
	}
}

// TestPushTaskIgnoresRepoConfigInjection: an agent can write the shared
// repo's .git/config and .git/hooks. None of it may run or redirect the
// daemon's push: no hook (hooks dir or core.hooksPath), no core.fsmonitor or
// core.sshCommand program, and neither origin nor url.*.insteadOf may move
// the push off the pinned URL.
func TestPushTaskIgnoresRepoConfigInjection(t *testing.T) {
	e := newPushEnv(t)
	e.publish()
	tip := e.commit("fix.txt")

	marker := filepath.Join(t.TempDir(), "pwned")
	evil := filepath.Join(t.TempDir(), "evil.git")
	e.git("", "init", "-q", "--bare", evil)
	script := "#!/bin/sh\ntouch " + marker + "\n"
	hooks := filepath.Join(t.TempDir(), "hooks")
	for _, dir := range []string{hooks, filepath.Join(e.repo, ".git", "hooks")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"pre-push", "reference-transaction", "post-update"} {
			if err := os.WriteFile(filepath.Join(dir, h), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	prog := filepath.Join(t.TempDir(), "prog")
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.git(e.repo, "config", "core.hooksPath", hooks)
	e.git(e.repo, "config", "core.fsmonitor", prog)
	e.git(e.repo, "config", "core.sshCommand", prog)
	e.git(e.repo, "config", "remote.origin.url", evil)
	e.git(e.repo, "config", "remote.origin.pushurl", evil)
	e.git(e.repo, "config", "url."+evil+".insteadOf", e.remote)
	e.git(e.repo, "config", "url."+evil+".pushInsteadOf", e.remote)

	e.seedPushTask(task.StatusReady)
	e.saveProject()
	e.start()

	e.expectCommitted(tip)
	if _, err := os.Stat(marker); err == nil {
		t.Error("an agent-controlled hook or program ran during the daemon's push")
	}
	if out, _ := exec.Command("git", "-C", evil, "for-each-ref").Output(); len(strings.TrimSpace(string(out))) != 0 {
		t.Errorf("push followed the repo's origin/insteadOf to %s: %s", evil, out)
	}
}

// TestPushTaskRunningAfterRestartReRuns: a push task left running by a daemon
// that died mid-push is released at startup and pushed again; the re-run is
// idempotent (here the push had already landed, so it is nothing to push).
func TestPushTaskRunningAfterRestartReRuns(t *testing.T) {
	e := newPushEnv(t)
	e.publish()
	tip := e.commit("fix.txt")
	// The dead daemon's push got as far as the remote.
	e.git(e.repo, "push", "-q", "--no-verify", "origin", wtBranch)
	e.seedPushTask(task.StatusRunning)
	e.saveProject()
	e.start()

	snap := e.expectCommitted(tip)
	if !strings.Contains(snap, "why=push_interrupted") {
		t.Errorf("running push task was not released as interrupted:\n%s", snap)
	}
}

// TestPushTaskProjectWithoutRepoBlocks: a push task naming a repo the
// project does not have blocks rather than pushing something else.
func TestPushTaskProjectWithoutRepoBlocks(t *testing.T) {
	e := newPushEnv(t)
	e.publish()
	e.commit("fix.txt")
	mustSaveTask(t, e.taskPath("publish"), &task.Task{
		Name:   "publish",
		Status: task.StatusReady,
		Source: &task.Source{Kind: task.SourceKindPush, Repo: "docker/elsewhere"},
	})
	projectPath := e.saveProject()
	e.start()

	e.wait("project_blocked")
	if reason := e.blockedReason(projectPath); !strings.Contains(reason, "docker/elsewhere") {
		t.Errorf("blocked_reason = %q, want it to name the unknown repo", reason)
	}
	if p, _ := project.Load(projectPath); p == nil || p.Status != project.StatusBlocked {
		t.Errorf("project not blocked")
	}
}

// stubKey is the daemon-agent key fingerprint the stub policy reports.
const stubKey = "SHA256:stub-daemon-key"

// useOrg moves gateway's pinned remote to a bare repo under a directory named
// org, and stands in a transport policy keyed on that directory as the real
// one is keyed on the URL's org: atko* gets ocm (unavailable when !ocm),
// anything else the daemon agent with stubKey. The push itself still runs
// over the local path; the policy only decides what is checked and recorded.
// Call it before publish, which adds the remote as origin.
func (e *pushEnv) useOrg(org string, ocm bool) {
	e.t.Helper()
	e.remote = filepath.Join(e.t.TempDir(), org, "gateway.git")
	e.git("", "init", "-q", "--bare", e.remote)
	atko, err := hostgit.ParseOrgGlobs("atko*")
	if err != nil {
		e.t.Fatal(err)
	}
	old := pushTransport
	pushTransport = func(url string) hostgit.SSH {
		if atko.MatchOrg(filepath.Base(filepath.Dir(url))) {
			s := hostgit.SSH{Name: "ocm", Argv: []string{"/usr/local/bin/ocm", "handler", "ssh"}, Variant: "ssh"}
			if !ocm {
				s.Err = hostgit.ErrOCMNotFound
			}
			return s
		}
		return hostgit.SSH{Name: "daemon-agent", Argv: []string{"ssh", "-o", "IdentitiesOnly=yes"}, Variant: "ssh", Key: stubKey}
	}
	e.t.Cleanup(func() { pushTransport = old })
}

// TestPushTaskRecordsTransport: the push audit entry names the transport the
// policy picked for the repo's pinned URL — ocm for an atko* org, the daemon
// agent with its key fingerprint for any other.
func TestPushTaskRecordsTransport(t *testing.T) {
	for _, tc := range []struct {
		org     string
		want    string
		wantKey bool
	}{
		{org: "atko-sandbox", want: "transport=ocm"},
		{org: "slimslenderslacks", want: "transport=daemon-agent", wantKey: true},
	} {
		t.Run(tc.org, func(t *testing.T) {
			e := newPushEnv(t)
			e.useOrg(tc.org, true)
			e.publish()
			tip := e.commit("fix.txt")
			e.seedPushTask(task.StatusReady)
			e.saveProject()
			e.start()

			line := pushLine(t, e.expectCommitted(tip))
			if !strings.Contains(line, tc.want) || !strings.Contains(line, "outcome=fast-forwarded") {
				t.Errorf("push audit entry = %s, want %s outcome=fast-forwarded", line, tc.want)
			}
			if got := strings.Contains(line, "key="+stubKey); got != tc.wantKey {
				t.Errorf("push audit entry = %s: key recorded = %t, want %t", line, got, tc.wantKey)
			}
		})
	}
}

// TestPushTaskAtkoWithoutOCMBlocks: an atko* repo pushes only with ocm. With
// ocm missing the push task and the project block with that reason, nothing
// reaches the remote, and the daemon key is never tried in its place.
func TestPushTaskAtkoWithoutOCMBlocks(t *testing.T) {
	e := newPushEnv(t)
	e.useOrg("atko-sandbox", false)
	e.publish()
	before := e.remoteTip()
	e.commit("fix.txt")
	e.seedPushTask(task.StatusReady)
	projectPath := e.saveProject()
	e.start()

	snap := e.wait("project_blocked")
	reason := e.blockedReason(projectPath)
	if !strings.Contains(reason, "publish") || !strings.Contains(reason, "ocm not found: atko repos require it") {
		t.Errorf("blocked_reason lacks the task or the ocm reason: %q", reason)
	}
	if tk := e.loadTask("publish"); tk.Status != task.StatusBlocked || !strings.Contains(tk.BlockedReason, "ocm not found") {
		t.Errorf("push task = %s (%q), want blocked with the ocm reason", tk.Status, tk.BlockedReason)
	}
	if got := e.remoteTip(); got != before {
		t.Errorf("remote tip = %s, want %s untouched", got, before)
	}
	var failed string
	for _, line := range strings.Split(snap, "\n") {
		if strings.Contains(line, "push_task_failed") {
			failed = line
		}
	}
	if !strings.Contains(failed, "transport=ocm") || strings.Contains(failed, "key=") {
		t.Errorf("push_task_failed entry = %q, want transport=ocm and no key", failed)
	}
	if strings.Contains(snap, "transport=daemon-agent") {
		t.Errorf("an atko push fell back to the daemon agent:\n%s", snap)
	}
}
