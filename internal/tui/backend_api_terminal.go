package tui

import (
	"context"
	"encoding/json"
	"os"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// The API backend reports the terminal the TUI runs in to the daemon, which
// is often started headless and so cannot detect one of its own: it opens
// tabs in the terminal of the most recently attached TUI. The report is a
// lease ([api.Client.AttachTUI]) held for the TUI's lifetime; a failure to
// report is a warning, never a reason not to attach.

// reportedTerminal is the terminal in getenv's environment as the daemon's
// registry takes it. A terminal orch does not know is reported with an empty
// name, so the daemon still sees the TUI attached.
func reportedTerminal(getenv func(string) string) api.TUITerminal {
	r := terminal.Report(getenv)
	return api.TUITerminal{Name: r.Name, Env: r.Env}
}

// isReset reports whether e is the hello of a stream that could not resume
// where it left off — usually a daemon that restarted, whose registry is
// empty.
func isReset(e api.Event) bool {
	if e.Type != api.EventHello {
		return false
	}
	var h api.Hello
	return json.Unmarshal(e.Data, &h) == nil && h.Replay == api.ReplayReset
}

// reportTerminal keeps the TUI's terminal registered with the daemon until
// ctx is done. A receive on reattach (the event stream came back reset)
// registers again at once rather than at the next heartbeat; it is also how
// a registration the daemon refused for good is tried again, against what
// may be a different daemon. Errors go to b.Warn.
func (b *APIBackend) reportTerminal(ctx context.Context, reattach <-chan struct{}) {
	getenv := b.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	t := reportedTerminal(getenv)
	id := api.NewTUIClientID()
	for ctx.Err() == nil {
		actx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- b.Client.AttachTUI(actx, id, t, b.warnTerminal) }()
		select {
		case <-ctx.Done():
			cancel()
			<-done
			return
		case <-reattach:
			cancel()
			<-done
		case err := <-done:
			cancel()
			if err != nil {
				b.warnTerminal(err)
			}
			select {
			case <-ctx.Done():
				return
			case <-reattach:
			}
		}
	}
}

// warnTerminal passes a failed terminal report to b.Warn, when set.
func (b *APIBackend) warnTerminal(err error) {
	if b.Warn != nil {
		b.Warn("reporting this terminal to the daemon: " + apiWriteError(err).Error())
	}
}
