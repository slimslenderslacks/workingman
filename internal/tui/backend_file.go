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
// daemon, and so has no sessions feed and no launcher: standalone `orch tui`
// (--no-api, or --root without a daemon) uses it.
type FileBackend struct {
	// Roots are the --root directories to scan for project.yaml files; none
	// means no projects feed.
	Roots []string
	// SessionsRoot is the ACP sessions root to watch for tabs; "" means no
	// ACP tab view.
	SessionsRoot string
	// PostOfficeRoot is the post-office store to feed the inbox from; ""
	// means no inbox.
	PostOfficeRoot string

	fileActions
	// store is the post-office store Open opened, nil until then or when it
	// failed to open.
	store *postoffice.Store
}

// NewFileBackend returns the file backend over roots, the ACP sessionsRoot
// and postOfficeRoot ("" for neither).
func NewFileBackend(roots []string, sessionsRoot, postOfficeRoot string) *FileBackend {
	return &FileBackend{
		Roots:          roots,
		SessionsRoot:   sessionsRoot,
		PostOfficeRoot: postOfficeRoot,
	}
}

// Open starts the pollers.
func (b *FileBackend) Open(ctx context.Context) Feeds {
	var f Feeds
	if len(b.Roots) > 0 {
		f.Projects = WatchProjects(ctx, b.Roots, time.Second)
	}
	// Standalone `orch tui` passes no sessions root and gets no ACP tabs,
	// matching its missing sessions feed.
	if b.SessionsRoot != "" {
		f.ACP = watchACPSessions(ctx, b.SessionsRoot, 0, realDialer, sbx.Alive, defaultACPPrompt)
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

// Launcher returns nil: without a daemon there is nothing to launch with.
func (b *FileBackend) Launcher() InteractiveLauncher { return nil }
