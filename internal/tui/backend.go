package tui

import (
	"context"
	"strings"

	"github.com/slimslenderslacks/work/internal/postoffice"
)

// Backend is the TUI's one data source and write path. Everything the model
// reads arrives on the feeds Open returns, and every change the operator
// asks for goes back through it. Run takes a Backend, so the same model can
// be driven by the file backend ([NewFileBackend], which polls the project
// roots, the ACP sessions dir and the post-office store and writes through
// internal/control, as standalone `orch tui` always has), or by one fed from
// a daemon's event bus or API socket.
//
// The ACP tab feed carries the package's own tab events, so backends are
// implemented in this package.
//
// Write methods report refusals as errors whose text is shown as is on the
// status line (after the command's name, e.g. "stop: <err>"), so a remote
// backend can return the API's refusal message verbatim and the TUI shows the
// same words the GUI does.
type Backend interface {
	// Open starts the feeds under ctx, which Run cancels when the TUI exits.
	// Run calls it once, before the first frame.
	Open(ctx context.Context) Feeds

	ProjectActions

	// Claim closes an inbox message: an answer or a dismissal. Like
	// postoffice.Store.Claim it returns postoffice.ErrAlreadyClosed and the
	// winning resolution when another claim got there first, and
	// postoffice.ErrNotFound for a message that is gone.
	Claim(r postoffice.Resolution) (postoffice.Resolution, error)

	// RemoveSession forgets a dead ACP session when its tab is dismissed
	// (`x`). It is only called when Feeds.ACP is set.
	RemoveSession(id string) error
	// SendACP delivers a message typed into a conversational ACP tab to that
	// session.
	SendACP(id, text string) error

	// Launcher is what :session, :orch and :workspace (and, through the
	// optional interfaces it may implement, restart, delete, unsummon, the
	// concierge and the git section) open sessions with; nil when this
	// backend can't, and those commands then say so.
	Launcher() InteractiveLauncher
}

// Feeds are the read side of a [Backend]. A nil channel means the backend has
// no such source: a nil Sessions shows "(none)" rather than "(loading…)", a
// nil ACP hides the ACP tab view and a nil Inbox disables `I`. Each channel
// is closed, or simply goes quiet, when the ctx passed to Open is cancelled.
type Feeds struct {
	// Projects delivers a full snapshot of the work streams whenever any of
	// them changes.
	Projects <-chan []ProjectView
	// Sessions delivers a full snapshot of the agent sessions.
	Sessions <-chan []SessionView
	// ACP delivers ACP tab mutations: a tab per live non-interactive ACP
	// session, and its transcript.
	ACP <-chan acpTabEvent
	// Inbox delivers the post-office messages, in any order.
	Inbox <-chan []InboxItem
	// Status, when set, is shown on the status line at start: a source that
	// failed to open (e.g. "inbox unavailable: ...") without failing the
	// whole TUI.
	Status string
}

// ProjectActions are the work-stream writes behind :stop, :start, :wolf,
// :review, :merge, :cleanup, :hide and :show. Each takes the project.yaml path the
// TUI keys work streams by and returns the display name to report on success
// ([projectDisplayName] for the file backend).
type ProjectActions interface {
	Stop(projectPath string) (string, error)
	Start(projectPath string) (string, error)
	SummonWolf(projectPath string) (string, error)
	// Review reports kicked when the project was already reviewing and the
	// request only kicked an immediate reconcile.
	Review(projectPath string) (name string, kicked bool, err error)
	// Merge requests an immediate upstream-merge check.
	Merge(projectPath string) (string, error)
	Cleanup(projectPath string) (string, error)
	Hide(projectPath string) (string, error)
	Show(projectPath string) (string, error)
}

// inboxClaimer is the inbox's write path: a [Backend], or (in tests) the
// post-office store itself.
type inboxClaimer interface {
	Claim(r postoffice.Resolution) (postoffice.Resolution, error)
}

// LiveState is one piece of a work stream's or task's daemon-memory state —
// what the daemon is doing about it right now, which no file records. Only
// a backend fed by a daemon fills it in; the file backend leaves
// ProjectView.Live and TaskView.Live nil, and then nothing is rendered.
type LiveState struct {
	// State is a short word naming the state, one of the Live* constants
	// (others render as given).
	State string
	// Detail, when set, qualifies it: what a deferral waits on, the PR
	// poll's schedule, the task being integrated, ...
	Detail string
}

// The live states, named after the fields of the daemon's live block
// (internal/daemon ProjectLive, behind the API's project `live`).
const (
	// LiveDeferred: ready tasks were held back on the last scheduling pass
	// (overlap, the global task cap, AC power).
	LiveDeferred = "deferred"
	// LiveReviewPoll: the #review PR poll is armed.
	LiveReviewPoll = "review_poll"
	// LiveReviewing: a review agent run is active.
	LiveReviewing = "reviewing"
	// LiveIntegrating: a commit agent is landing a task.
	LiveIntegrating = "integrating"
	// LiveCommitReserved: a commit's outcome is still being routed.
	LiveCommitReserved = "commit_reserved"
	// LiveRunning: task agents are working (on a task: this one is).
	LiveRunning = "running"
	// LiveWolf: the wolf agent is running.
	LiveWolf = "wolf"
	// LiveCleanup: the archive agent is cleaning the work stream up.
	LiveCleanup = "cleanup"
	// LiveFailures: consecutive planning/project/review failures.
	LiveFailures = "failures"
)

// String renders s as "state" or "state: detail".
func (s LiveState) String() string {
	if s.Detail == "" {
		return s.State
	}
	return s.State + ": " + s.Detail
}

// liveSummary joins live states into one line, "" for none.
func liveSummary(live []LiveState) string {
	parts := make([]string, 0, len(live))
	for _, s := range live {
		if s.State != "" {
			parts = append(parts, s.String())
		}
	}
	return strings.Join(parts, " · ")
}
