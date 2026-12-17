package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
)

// The tests in this file run a cleanup end to end against real git: the
// archive agent (a recorded session the test ends) reports `cleaned: true`,
// and the daemon publishes the shared workspace's gateway repo to a local bare
// repo standing in for the pinned remote before it archives.

// archivePushEnv is a pushEnv with an archive-test daemon on its git stub.
type archivePushEnv struct {
	*pushEnv
	d    *Daemon
	lch  *recordingLauncher
	sink *recordingSink
}

func newArchivePushEnv(t *testing.T) *archivePushEnv {
	t.Helper()
	pe := newPushEnv(t)
	d, lch, buf, _ := archiveTestDaemonWith(t, pe.stub, "")
	// archiveTestDaemonWith stands the publish step in; run the real one.
	archivePublish = (*Daemon).publishArchive
	pe.buf = buf
	sink := &recordingSink{}
	d.problemSink = sink
	return &archivePushEnv{pushEnv: pe, d: d, lch: lch, sink: sink}
}

// runCleanup requests a cleanup of a gateway project, has the agent report
// `cleaned: true`, and ends its session. It returns the project path.
func (e *archivePushEnv) runCleanup() string {
	e.t.Helper()
	dir := projectDirIn(e.t, e.d, "proj")
	p := &project.Project{
		Description: "cleanup me",
		Branch:      wtBranch,
		Status:      project.StatusWorking,
		Repos:       []project.Repo{{Org: "docker", Name: "gateway"}},
		Cleanup:     true,
	}
	projectPath := seedCleanupProject(e.t, dir, p)
	e.d.dispatchProject(projectPath, p)
	if got := e.lch.countKind(agent.ArchiveAgent); got != 1 {
		e.t.Fatalf("archive launches = %d, want 1.\naudit:\n%s", got, e.buf.String())
	}
	done := *p
	done.Cleaned = true
	if err := project.SaveAs(projectPath, &done, project.WriterAgent); err != nil {
		e.t.Fatalf("agent SaveAs: %v", err)
	}
	e.lch.closeKind(e.t, agent.ArchiveAgent)
	return projectPath
}

// expectArchived waits for the archive and checks the project left the root.
func (e *archivePushEnv) expectArchived(projectPath string) string {
	e.t.Helper()
	snap := e.wait("archived")
	if _, err := os.Stat(projectPath); !os.IsNotExist(err) {
		e.t.Errorf("project still in place after archive: %v", err)
	}
	if strings.Contains(snap, "archive_incomplete") {
		e.t.Errorf("archive_incomplete logged for a successful cleanup:\n%s", snap)
	}
	return snap
}

// TestCleanupPushesWhenAhead: a branch with commits the remote lacks is
// published by the daemon — verified, audit-logged — before `archive: true`
// is written and the project archived.
func TestCleanupPushesWhenAhead(t *testing.T) {
	e := newArchivePushEnv(t)
	e.publish()
	tip := e.commit("final.txt")
	projectPath := e.runCleanup()

	snap := e.expectArchived(projectPath)
	if got := e.remoteTip(); got != tip {
		t.Errorf("remote tip = %q, want the local %q", got, tip)
	}
	line := pushLine(t, snap)
	for _, want := range []string{"branch=" + wtBranch, "local=" + tip, "outcome=fast-forwarded"} {
		if !strings.Contains(line, want) {
			t.Errorf("push audit entry lacks %q: %s", want, line)
		}
	}
	// The push lands before archive: true does, and that before the archive.
	push, cleared, archived := strings.Index(snap, line), strings.Index(snap, "cleanup_flag_cleared"), strings.Index(snap, "archived ")
	if !(push < cleared && cleared < archived) || !strings.Contains(snap, "archive=true") {
		t.Errorf("want push, then archive=true clear, then archive:\n%s", snap)
	}
}

// TestCleanupFirstPublishPushes: a branch the remote has never seen is ahead
// too, and gets its upstream.
func TestCleanupFirstPublishPushes(t *testing.T) {
	e := newArchivePushEnv(t)
	tip := e.commit("first.txt")
	projectPath := e.runCleanup()

	snap := e.expectArchived(projectPath)
	if got := e.remoteTip(); got != tip {
		t.Errorf("remote tip = %q, want %q", got, tip)
	}
	if line := pushLine(t, snap); !strings.Contains(line, "outcome=created") {
		t.Errorf("push audit entry = %s, want outcome=created", line)
	}
}

// TestCleanupNothingAheadArchivesWithoutPush: a branch already level with the
// remote is not pushed, and the cleanup still succeeds.
func TestCleanupNothingAheadArchivesWithoutPush(t *testing.T) {
	e := newArchivePushEnv(t)
	e.commit("done.txt")
	e.publish()
	tip := e.remoteTip()
	projectPath := e.runCleanup()

	snap := e.expectArchived(projectPath)
	if strings.Contains(snap, " push path=") {
		t.Errorf("daemon pushed a branch with nothing ahead:\n%s", snap)
	}
	if !strings.Contains(snap, "archive_push_skipped") || !strings.Contains(snap, "state=in-sync") {
		t.Errorf("no archive_push_skipped state=in-sync entry:\n%s", snap)
	}
	if got := e.remoteTip(); got != tip {
		t.Errorf("remote tip moved to %q, want %q", got, tip)
	}
}

// TestCleanupRejectedPushDoesNotArchive: when the remote moved on, nothing is
// forced: the project stays, `archive` stays unset, the request and the
// agent's `cleaned` are cleared, and the operator is told, with git's output.
func TestCleanupRejectedPushDoesNotArchive(t *testing.T) {
	e := newArchivePushEnv(t)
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
	e.commit("ours.txt")
	projectPath := e.runCleanup()

	snap := e.wait("cleanup_flag_cleared")
	if !strings.Contains(snap, "archive_push_failed") || !strings.Contains(snap, "archive_incomplete") {
		t.Errorf("rejected push not recorded as an incomplete cleanup:\n%s", snap)
	}
	if strings.Contains(snap, "archived ") {
		t.Errorf("project archived despite a rejected push:\n%s", snap)
	}
	p, err := project.Load(projectPath)
	if err != nil {
		t.Fatalf("project gone after a rejected push: %v", err)
	}
	if p.Archive || p.Cleanup || p.Cleaned {
		t.Errorf("archive/cleanup/cleaned = %t/%t/%t, want all false", p.Archive, p.Cleanup, p.Cleaned)
	}
	if got := e.remoteTip(); got != theirs {
		t.Errorf("remote tip = %s, want their %s kept", got, theirs)
	}
	msgs := e.sink.all()
	if len(msgs) != 1 {
		t.Fatalf("problem notifications = %d, want 1: %+v", len(msgs), msgs)
	}
	body := msgs[0].Body
	if !strings.Contains(body, "push") || !(strings.Contains(body, "rejected") || strings.Contains(body, "non-fast-forward") || strings.Contains(body, "fetch first")) {
		t.Errorf("notification lacks git's rejection:\n%s", body)
	}
	// Routing resumed: the revisit after the cleared request dispatches the
	// ready task. Wait for that launch to finish, too — it cuts a worktree and
	// writes under the project directory, which must not race the test's
	// TempDir cleanup.
	e.wait("session_started kind=task")
	if got := e.lch.countKind(agent.ArchiveAgent); got != 1 {
		t.Errorf("archive launches = %d after the revisit, want exactly 1", got)
	}
}

// TestCleanupPushRecordsTransport: the archive's push is audit-logged with the
// transport for the repo's org, as a push task's is.
func TestCleanupPushRecordsTransport(t *testing.T) {
	e := newArchivePushEnv(t)
	e.useOrg("slimslenderslacks", true)
	tip := e.commit("final.txt")
	projectPath := e.runCleanup()

	line := pushLine(t, e.expectArchived(projectPath))
	if !strings.Contains(line, "local="+tip) || !strings.Contains(line, "transport=daemon-agent") || !strings.Contains(line, "key="+stubKey) {
		t.Errorf("push audit entry = %s, want local=%s transport=daemon-agent key=%s", line, tip, stubKey)
	}
}

// TestCleanupAtkoWithoutOCMDoesNotArchive: an atko* repo with ocm missing is
// not pushed (no fallback to the daemon key), so the project is not archived,
// and archive_push_failed and the operator's notification give the reason.
func TestCleanupAtkoWithoutOCMDoesNotArchive(t *testing.T) {
	e := newArchivePushEnv(t)
	e.useOrg("atko-sandbox", false)
	e.commit("final.txt")
	projectPath := e.runCleanup()

	snap := e.wait("cleanup_flag_cleared")
	var failed string
	for _, line := range strings.Split(snap, "\n") {
		if strings.Contains(line, "archive_push_failed") {
			failed = line
		}
	}
	if !strings.Contains(failed, "ocm not found: atko repos require it") || !strings.Contains(failed, "transport=ocm") {
		t.Errorf("archive_push_failed entry = %q, want the ocm reason and transport=ocm", failed)
	}
	if strings.Contains(snap, "archived ") || strings.Contains(snap, "transport=daemon-agent") {
		t.Errorf("archived, or fell back to the daemon agent:\n%s", snap)
	}
	if p, err := project.Load(projectPath); err != nil || p.Archive {
		t.Errorf("project archived (or gone: %v) despite the missing ocm", err)
	}
	if got := e.remoteTip(); got != "" {
		t.Errorf("remote got %s, want nothing pushed", got)
	}
	if msgs := e.sink.all(); len(msgs) != 1 || !strings.Contains(msgs[0].Body, "ocm not found") {
		t.Errorf("problem notifications = %+v, want one with the ocm reason", msgs)
	}
	e.wait("session_started kind=task")
}
