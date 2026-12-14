package tui

import (
	"context"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
)

// EventBackend is the [Backend] fed by a daemon's event stream instead of
// polling: an event store (events_store.go) turns the stream's frames into
// the projects, sessions and inbox feeds, and the ACP tab watcher lists the
// sessions root only when a session event says something changed (dialing
// each session's agent.sock as the file backend does). Writes go through
// internal/control and the post-office store, as the file backend's do, so
// it suits a TUI on the daemon's host: [NewHubBackend] builds the
// integrated one, over the daemon's in-process hub.
type EventBackend struct {
	// Stream opens the event stream: frames as GET /api/v1/events sends
	// them, from a hello on. Open calls it once.
	Stream func(ctx context.Context) <-chan api.Event
	// Refetch returns the whole state as a full replay's events, for a
	// reset frame.
	Refetch func(ctx context.Context) ([]api.Event, error)
	// SessionFeed, when set, is the sessions pane's source instead of the
	// stream's session events: in integrated mode the daemon's own feed,
	// which also lists the :session terminal tabs the API does not.
	SessionFeed <-chan []SessionView
	// SessionsRoot is the ACP sessions root to show tabs for; "" means no
	// ACP tab view.
	SessionsRoot string
	// PostOfficeRoot is the post-office store answers are claimed in; ""
	// means no inbox.
	PostOfficeRoot string
	// Interactive is the launcher for :session and friends; nil for none.
	Interactive InteractiveLauncher
	// ReadFiles fills in, from the project and post-office files, what the
	// API's resources leave out: a project's repos, its tasks' ages and
	// dependency reasons, and the channels a message went to. The files are
	// read only when an event says they changed.
	ReadFiles bool

	fileActions
	store *postoffice.Store
	wake  chan struct{}
}

// NewHubBackend returns the event backend over a daemon's in-process hub
// (daemon.Daemon.Events): the integrated TUI. sessCh is the daemon's session
// feed (nil to take the sessions from the hub), sessionsRoot and
// postOfficeRoot the ACP sessions root and the post-office store ("" for
// neither), and interactive the launcher.
func NewHubBackend(hub *api.Hub, sessCh <-chan []SessionView, sessionsRoot, postOfficeRoot string, interactive InteractiveLauncher) *EventBackend {
	return &EventBackend{
		Stream: func(ctx context.Context) <-chan api.Event { return hub.Stream(ctx, "") },
		Refetch: func(context.Context) ([]api.Event, error) {
			_, evs := hub.State()
			return evs, nil
		},
		SessionFeed:    sessCh,
		SessionsRoot:   sessionsRoot,
		PostOfficeRoot: postOfficeRoot,
		Interactive:    interactive,
		ReadFiles:      true,
	}
}

// Open subscribes to the stream and starts the store and the ACP watcher.
func (b *EventBackend) Open(ctx context.Context) Feeds {
	st := newEventStore()
	ef := eventFeeds{projects: make(chan []ProjectView, 1)}
	f := Feeds{Projects: ef.projects, Sessions: b.SessionFeed}
	if b.SessionFeed == nil {
		ef.sessions = make(chan []SessionView, 1)
		f.Sessions = ef.sessions
	}
	if b.SessionsRoot != "" {
		b.wake = make(chan struct{}, 1)
		ef.wake = b.wake
		probe := sandboxProbe(sbx.Alive)
		if p, ok := b.Interactive.(SandboxProber); ok {
			probe = p.SandboxAlive
		}
		f.ACP = watchACPSessionsOn(ctx, b.SessionsRoot, 0, b.wake, realDialer, probe, defaultACPPrompt)
	}
	if b.PostOfficeRoot != "" {
		if store, err := postoffice.Open(b.PostOfficeRoot); err != nil {
			f.Status = "inbox unavailable: " + err.Error()
		} else {
			b.store = store
			ef.inbox = make(chan []InboxItem, 1)
			f.Inbox = ef.inbox
		}
	}
	if b.ReadFiles {
		st.projectFiles = loadProjectView
		if b.store != nil {
			store := b.store
			st.deliveries = func(id string) []string {
				if d, ok, err := store.Deliveries(id); err == nil && ok {
					return d.DeliveredTo()
				}
				return nil
			}
		}
	}
	go runEventStore(ctx, st, b.Stream(ctx), b.Refetch, ef, time.Now)
	return f
}

// Claim closes a message in the post-office store.
func (b *EventBackend) Claim(r postoffice.Resolution) (postoffice.Resolution, error) {
	if b.store == nil {
		return postoffice.Resolution{}, errNoPostOffice
	}
	return b.store.Claim(r)
}

// RemoveSession deletes the session's directory under SessionsRoot and
// has the ACP watcher drop its tab.
func (b *EventBackend) RemoveSession(id string) error {
	err := session.Store{Root: b.SessionsRoot}.Remove(id)
	if b.wake != nil {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
	return err
}

// SendACP queues text for the session's watcher.
func (b *EventBackend) SendACP(id, text string) error { return acpInputs.Send(id, text) }

// Launcher returns Interactive.
func (b *EventBackend) Launcher() InteractiveLauncher { return b.Interactive }
