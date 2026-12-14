package tui

import (
	"context"
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
)

// FileBackend is the [Backend] that reads and writes the files directly: it
// polls the project roots ([WatchProjects], every second), the ACP sessions
// root (watchACPSessions, every 500ms, dialing each session's agent.sock) and
// the post-office store ([WatchInbox], every second), and writes through
// internal/control, the store's Claim and session.Store.Remove. It needs no
// daemon; in integrated mode cmd/orch adds the daemon's session feed and
// launcher.
type FileBackend struct {
	// Roots are the --root directories to scan for project.yaml files; none
	// means no projects feed.
	Roots []string
	// SessionFeed is the sessions pane's source (the daemon's
	// WatchSessions), nil in standalone mode.
	SessionFeed <-chan []SessionView
	// SessionsRoot is the ACP sessions root to watch for tabs; "" means no
	// ACP tab view.
	SessionsRoot string
	// PostOfficeRoot is the post-office store to feed the inbox from; ""
	// means no inbox.
	PostOfficeRoot string
	// Interactive is the launcher for :session and friends, nil in
	// standalone mode.
	Interactive InteractiveLauncher

	fileActions
	// store is the post-office store Open opened, nil until then or when it
	// failed to open.
	store *postoffice.Store
}

// NewFileBackend returns the file backend over roots, the daemon's session
// feed sessCh (nil standalone), the ACP sessionsRoot and postOfficeRoot (""
// for neither) and the interactive launcher (nil standalone).
func NewFileBackend(roots []string, sessCh <-chan []SessionView, sessionsRoot, postOfficeRoot string, interactive InteractiveLauncher) *FileBackend {
	return &FileBackend{
		Roots:          roots,
		SessionFeed:    sessCh,
		SessionsRoot:   sessionsRoot,
		PostOfficeRoot: postOfficeRoot,
		Interactive:    interactive,
	}
}

// Open starts the pollers.
func (b *FileBackend) Open(ctx context.Context) Feeds {
	f := Feeds{Sessions: b.SessionFeed}
	if len(b.Roots) > 0 {
		f.Projects = WatchProjects(ctx, b.Roots, time.Second)
	}
	// Daemon mode with --acp-image or --acp-kit configures a sessions root;
	// standalone `orch tui` has none and gets no ACP tabs, matching its nil
	// sessions source.
	if b.SessionsRoot != "" {
		// Probe sandboxes through the daemon's cached `sbx ls` when it offers
		// one, rather than an `sbx ls` of our own per probe.
		probe := sandboxProbe(sbx.Alive)
		if p, ok := b.Interactive.(SandboxProber); ok {
			probe = p.SandboxAlive
		}
		f.ACP = watchACPSessions(ctx, b.SessionsRoot, 0, realDialer, probe, defaultACPPrompt)
	}
	// An unusable store costs only the inbox, not the whole TUI.
	if b.PostOfficeRoot != "" {
		if store, err := postoffice.Open(b.PostOfficeRoot); err != nil {
			f.Status = "inbox unavailable: " + err.Error()
		} else {
			b.store = store
			f.Inbox = WatchInbox(ctx, store, time.Second)
		}
	}
	return f
}

// Claim closes a message in the post-office store.
func (b *FileBackend) Claim(r postoffice.Resolution) (postoffice.Resolution, error) {
	if b.store == nil {
		return postoffice.Resolution{}, errNoPostOffice
	}
	return b.store.Claim(r)
}

// RemoveSession deletes the session's directory under SessionsRoot.
func (b *FileBackend) RemoveSession(id string) error {
	return session.Store{Root: b.SessionsRoot}.Remove(id)
}

// SendACP queues text for the session's watcher.
func (b *FileBackend) SendACP(id, text string) error { return acpInputs.Send(id, text) }

// Launcher returns Interactive.
func (b *FileBackend) Launcher() InteractiveLauncher { return b.Interactive }
