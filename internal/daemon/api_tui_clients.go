package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// The /tui-clients endpoints (api.TUIClients), over the daemon's
// tuiRegistry (tui_registry.go). They write no file: the registry is in
// memory.

// TUIUnregisterResult is the DELETE /tui-clients/{id} body.
type TUIUnregisterResult struct {
	ID       string `json:"id"`
	Detached bool   `json:"detached"`
	Noop     bool   `json:"noop,omitempty"`
}

func tuiLease(id, name string, expires time.Time) api.TUILease {
	return api.TUILease{ID: id, Terminal: name, LeaseSeconds: int(api.TUILeaseTTL / time.Second), ExpiresAt: expires.UTC()}
}

func (s apiSource) RegisterTUI(_ context.Context, w api.WriteRequest, req api.TUIRegistration) (api.WriteResult, error) {
	t := req.Terminal
	// "" is a TUI in a terminal orch cannot open tabs in: registered all the
	// same, so the resolver can say so.
	if t.Name != "" && !slices.Contains(terminal.Supported, t.Name) {
		return api.WriteResult{}, fmt.Errorf("%w: unknown terminal %q (orch opens tabs in %s)", api.ErrInvalid, t.Name, strings.Join(terminal.Supported, ", "))
	}
	if t.Name == "" && len(t.Env) > 0 {
		return api.WriteResult{}, fmt.Errorf("%w: a terminal with no name carries no env", api.ErrInvalid)
	}
	expires := s.d.tuiClients.register(req.ID, terminal.Reported{Name: t.Name, Env: t.Env}, w.Client)
	return api.WriteResult{Body: tuiLease(req.ID, t.Name, expires)}, nil
}

func (s apiSource) RenewTUI(_ context.Context, _ api.WriteRequest, id string) (api.WriteResult, error) {
	rep, expires, ok := s.d.tuiClients.renew(id)
	if !ok {
		return api.WriteResult{}, fmt.Errorf("%w: no TUI client %q is registered (its lease may have expired); register again", api.ErrNotFound, id)
	}
	return api.WriteResult{Body: tuiLease(id, rep.Name, expires)}, nil
}

func (s apiSource) UnregisterTUI(_ context.Context, _ api.WriteRequest, id string) (api.WriteResult, error) {
	if !s.d.tuiClients.unregister(id) {
		return api.WriteResult{Noop: true, Body: TUIUnregisterResult{ID: id, Noop: true}}, nil
	}
	return api.WriteResult{Body: TUIUnregisterResult{ID: id, Detached: true}}, nil
}
