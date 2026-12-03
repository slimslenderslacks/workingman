package daemon

import (
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
)

// problemSender is how the daemon identifies itself on problem notifications.
var problemSender = postoffice.Sender{Agent: "orch", Sandbox: reviewGatewayKey}

// problemSink is the part of the post-office store notifyProblem needs.
type problemSink interface {
	Put(postoffice.Message) error
}

// problemNotes is the daemon's dedupe state for problem notifications.
type problemNotes struct {
	mu   sync.Mutex
	sent map[[2]string]bool // (project, reason)
}

// WithProblemSink replaces the post-office store that problem notifications
// are written to. Without it the daemon opens the store at postOfficeDir on
// first use, and does nothing when there is none.
func WithProblemSink(s problemSink) Option {
	return func(d *Daemon) { d.problemSink = s }
}

// problemStore returns the sink, opening the default store lazily. It returns
// nil when post-office is not configured.
func (d *Daemon) problemStoreOrNil() problemSink {
	d.problems.mu.Lock()
	defer d.problems.mu.Unlock()
	if d.problemSink != nil {
		return d.problemSink
	}
	dir := d.postOfficeDir()
	if dir == "" {
		return nil
	}
	store, err := postoffice.Open(dir)
	if err != nil {
		d.audit.Log("problem_notify_error", "dir", dir, "err", err.Error())
		return nil
	}
	d.problemSink = store
	return store
}

// notifyProblem tells the human operator, through a post-office notification,
// that something went wrong in the daemon. It is best-effort and never blocks
// dispatch: with no post-office configured it is a no-op, and a failure is
// only audit-logged. Each (project, reason) is sent at most once per daemon
// run, so retries and repeated events do not repeat the notification.
// reason is the dedupe key (a short stable string); subject and body are what
// the operator reads.
func (d *Daemon) notifyProblem(projectPath, reason, subject, body string) {
	key := [2]string{projectPath, reason}
	d.problems.mu.Lock()
	if d.problems.sent[key] {
		d.problems.mu.Unlock()
		return
	}
	d.problems.mu.Unlock()

	sink := d.problemStoreOrNil()
	if sink == nil {
		d.audit.Log("problem_notify_skipped", "path", projectPath, "reason", reason)
		return
	}
	from := problemSender
	from.Project = projectPath
	m, err := postoffice.NewMessage(postoffice.Draft{
		Kind: postoffice.KindNotification, From: from, Subject: subject, Body: body,
	}, time.Now())
	if err == nil {
		err = sink.Put(m)
	}
	if err != nil {
		// Not marked sent: a later occurrence may succeed.
		d.audit.Log("problem_notify_error", "path", projectPath, "reason", reason, "err", err.Error())
		return
	}
	d.problems.mu.Lock()
	if d.problems.sent == nil {
		d.problems.sent = map[[2]string]bool{}
	}
	d.problems.sent[key] = true
	d.problems.mu.Unlock()
	d.audit.Log("problem_notified", "path", projectPath, "reason", reason, "id", m.ID)
}
