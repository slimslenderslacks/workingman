package daemon

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// recordingSink is a problemSink that keeps what was put.
type recordingSink struct {
	mu   sync.Mutex
	msgs []postoffice.Message
	err  error
}

func (r *recordingSink) Put(m postoffice.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.msgs = append(r.msgs, m)
	return nil
}

func (r *recordingSink) all() []postoffice.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]postoffice.Message(nil), r.msgs...)
}

// discardSink drops problem notifications; newDaemon installs it so tests
// never write to the real post-office store.
type discardSink struct{}

func (discardSink) Put(postoffice.Message) error { return nil }

func TestNotifyProblemSendsOperatorNotificationOnce(t *testing.T) {
	d, _, _, _ := archiveTestDaemon(t)
	sink := &recordingSink{}
	d.problemSink = sink

	d.notifyProblem("/p/project.yaml", "r1", "subj", "body")
	d.notifyProblem("/p/project.yaml", "r1", "subj", "body") // deduped
	d.notifyProblem("/p/project.yaml", "r2", "subj2", "body")
	d.notifyProblem("/q/project.yaml", "r1", "subj", "body")

	got := sink.all()
	if len(got) != 3 {
		t.Fatalf("messages = %d, want 3: %+v", len(got), got)
	}
	m := got[0]
	if m.Kind != postoffice.KindNotification || m.Recipient != postoffice.RecipientOperator && m.Recipient != "" {
		t.Errorf("kind/recipient = %s/%q", m.Kind, m.Recipient)
	}
	if m.Subject != "subj" || m.From.Agent != "orch" || m.From.Project != "/p/project.yaml" {
		t.Errorf("message = %+v", m)
	}
}

func TestNotifyProblemRetriesAfterSendError(t *testing.T) {
	d, _, _, _ := archiveTestDaemon(t)
	sink := &recordingSink{err: errors.New("disk full")}
	d.problemSink = sink
	d.notifyProblem("/p/project.yaml", "r", "s", "b")
	sink.err = nil
	d.notifyProblem("/p/project.yaml", "r", "s", "b")
	if n := len(sink.all()); n != 1 {
		t.Errorf("messages = %d, want 1 (failed send must not mark as sent)", n)
	}
}

func TestNotifyProblemNoopWithoutPostOffice(t *testing.T) {
	buf := &safeBuf{}
	d, err := newDaemon(t, []string{t.TempDir()}, audit.New(buf))
	if err != nil {
		t.Fatal(err)
	}
	d.problemSink = nil                               // no runner and no sessions root: nothing to open
	d.notifyProblem("/p/project.yaml", "r", "s", "b") // must not panic
	if !strings.Contains(buf.String(), "problem_notify_skipped") {
		t.Errorf("skip not logged:\n%s", buf.String())
	}
}

func TestFailedCleanupNotifiesOperator(t *testing.T) {
	d, lch, buf, _ := archiveTestDaemon(t)
	sink := &recordingSink{}
	d.problemSink = sink
	runCleanup(t, d, lch, buf, false)
	if ok, snap := waitFor(t, buf, "problem_notified"); !ok {
		t.Fatalf("no problem_notified.\naudit:\n%s", snap)
	}
	got := sink.all()
	if len(got) != 1 || !strings.HasPrefix(got[0].Subject, "Cleanup incomplete") {
		t.Fatalf("messages = %+v", got)
	}
}

func TestSuccessfulCleanupDoesNotNotify(t *testing.T) {
	stubRoot := t.TempDir()
	d, lch, buf, _ := archiveTestDaemonWith(t, workspace.NewStub(stubRoot), stubRoot)
	sink := &recordingSink{}
	d.problemSink = sink
	runCleanup(t, d, lch, buf, true)
	if ok, snap := waitFor(t, buf, "archived"); !ok {
		t.Fatalf("no archived event.\naudit:\n%s", snap)
	}
	if got := sink.all(); len(got) != 0 {
		t.Errorf("unexpected notifications: %+v", got)
	}
}

func TestArchiveFailureNotifiesOperator(t *testing.T) {
	stubRoot := t.TempDir()
	d, lch, buf, _ := archiveTestDaemonWith(t, failingRemove{workspace.NewStub(stubRoot)}, stubRoot)
	sink := &recordingSink{}
	d.problemSink = sink
	runCleanup(t, d, lch, buf, true)
	if ok, snap := waitFor(t, buf, "problem_notified"); !ok {
		t.Fatalf("no problem_notified.\naudit:\n%s", snap)
	}
	got := sink.all()
	if len(got) != 1 || !strings.HasPrefix(got[0].Subject, "Archive failed") {
		t.Fatalf("messages = %+v", got)
	}
}
