package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// TUI clients: an `orch tui` attached over the API reports the terminal it
// runs in, so the daemon (often started headless, with none of the
// terminal's variables) can open tabs there.
//
// Liveness is a lease, not the client's /events stream. The TUI registers
// with POST /tui-clients and renews the lease with POST
// /tui-clients/{id}/heartbeat every [TUIHeartbeatInterval]; a lease not
// renewed for [TUILeaseTTL] expires and the registration is dropped, and
// DELETE /tui-clients/{id} drops it at once on a clean detach. A lease fits
// better than tying the registration to /events: the event stream is
// dropped and resumed (a client that falls behind reconnects with
// Last-Event-ID), and a registration that vanished on every such reconnect
// would flap; the stream is also shared with the GUI and the in-process TUI,
// which report nothing. A heartbeat is not audited (it would add a line per
// TUI every 15 s); registering and unregistering are api_write lines like
// any write.

const (
	// TUILeaseTTL is how long a TUI's registration lives without a
	// heartbeat.
	TUILeaseTTL = 45 * time.Second
	// TUIHeartbeatInterval is how often a TUI renews its lease: a third of
	// the TTL, so two heartbeats can be lost before it expires.
	TUIHeartbeatInterval = TUILeaseTTL / 3

	// MaxTUIClientID bounds a client id; maxTUIEnv, maxTUIEnvKey and
	// maxTUIEnvValue bound a report's env.
	MaxTUIClientID = 64
	maxTUIEnv      = 16
	maxTUIEnvKey   = 64
	maxTUIEnvValue = 4096
)

// TUITerminal is the terminal a TUI detected in its own environment: its
// settings name ("" for a terminal orch cannot open tabs in) and the
// variables its launcher needs to reach it. It is internal/terminal's
// Reported on the wire; this package imports nothing internal, so the daemon
// converts between the two.
type TUITerminal struct {
	Name string            `json:"name"`
	Env  map[string]string `json:"env,omitempty"`
}

// TUIRegistration is the POST /tui-clients body.
type TUIRegistration struct {
	// ID names the TUI process for its heartbeats and its DELETE: 1 to
	// [MaxTUIClientID] of [A-Za-z0-9._-], picked by the client
	// ([NewTUIClientID]). Registering an id again re-attaches it.
	ID       string      `json:"id"`
	Terminal TUITerminal `json:"terminal"`
}

// TUILease is the body of a registration and of a heartbeat: the lease the
// client holds until ExpiresAt unless it renews it.
type TUILease struct {
	ID string `json:"id"`
	// Terminal is the registered terminal's name.
	Terminal     string    `json:"terminal"`
	LeaseSeconds int       `json:"lease_seconds"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// TUIClients is the registry behind /tui-clients, which the daemon's source
// implements beside [Actions]. A source without it serves those endpoints as
// 503s.
type TUIClients interface {
	// RegisterTUI records (or re-records) a TUI's terminal under a fresh
	// lease, making it the most recently attached TUI. An unknown terminal
	// name is ErrInvalid.
	RegisterTUI(ctx context.Context, w WriteRequest, req TUIRegistration) (WriteResult, error)
	// RenewTUI extends a TUI's lease; ErrNotFound when the id is not
	// registered (never was, unregistered or expired), so the client
	// registers again.
	RenewTUI(ctx context.Context, w WriteRequest, id string) (WriteResult, error)
	// UnregisterTUI drops a TUI's registration; a Noop when there is none.
	UnregisterTUI(ctx context.Context, w WriteRequest, id string) (WriteResult, error)
}

// ValidTUIClientID reports whether id can name a TUI client.
func ValidTUIClientID(id string) bool {
	if id == "" || len(id) > MaxTUIClientID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func checkTUIClientID(id string) error {
	if !ValidTUIClientID(id) {
		return fmt.Errorf("%w: a TUI client id is 1 to %d characters of A-Z, a-z, 0-9, '.', '_' and '-'", ErrInvalid, MaxTUIClientID)
	}
	return nil
}

func checkTUITerminal(t TUITerminal) error {
	if len(t.Env) > maxTUIEnv {
		return fmt.Errorf("%w: the terminal's env has more than %d variables", ErrInvalid, maxTUIEnv)
	}
	for k, v := range t.Env {
		if k == "" || len(k) > maxTUIEnvKey {
			return fmt.Errorf("%w: the terminal's env has a variable name that is empty or longer than %d bytes", ErrInvalid, maxTUIEnvKey)
		}
		if len(v) > maxTUIEnvValue {
			return fmt.Errorf("%w: the terminal's env variable %s is longer than %d bytes", ErrInvalid, k, maxTUIEnvValue)
		}
	}
	return nil
}

// tuiClients is the source's TUI registry; nil when it has none.
func (s *Server) tuiClients() TUIClients {
	t, _ := s.src.(TUIClients)
	return t
}

var errNoTUIClients = fmt.Errorf("%w: this API keeps no TUI clients", ErrUnavailable)

// handleRegisterTUI serves POST /tui-clients.
func (s *Server) handleRegisterTUI(r *http.Request, w WriteRequest) (WriteResult, error) {
	tc := s.tuiClients()
	if tc == nil {
		return WriteResult{}, errNoTUIClients
	}
	var req TUIRegistration
	if err := decodeBody(r, &req); err != nil {
		return WriteResult{}, err
	}
	if err := checkTUIClientID(req.ID); err != nil {
		return WriteResult{}, err
	}
	if err := checkTUITerminal(req.Terminal); err != nil {
		return WriteResult{}, err
	}
	return tc.RegisterTUI(r.Context(), w, req)
}

// handleUnregisterTUI serves DELETE /tui-clients/{id}.
func (s *Server) handleUnregisterTUI(r *http.Request, w WriteRequest) (WriteResult, error) {
	tc := s.tuiClients()
	if tc == nil {
		return WriteResult{}, errNoTUIClients
	}
	id := r.PathValue("id")
	if err := checkTUIClientID(id); err != nil {
		return WriteResult{}, err
	}
	return tc.UnregisterTUI(r.Context(), w, id)
}

// handleTUIHeartbeat serves POST /tui-clients/{id}/heartbeat. It checks the
// write scope and the body as a write does, but is not a [Server.write]: a
// heartbeat is neither audited nor kept for Idempotency-Key replays (it is
// idempotent anyway). A refusal is still logged as api_write_refused.
func (s *Server) handleTUIHeartbeat(w http.ResponseWriter, r *http.Request) {
	a := authFrom(r.Context())
	client := clientID(a)
	if !hasScope(a, ScopeWrite) {
		s.log("api_write_refused", "action", "tui_heartbeat", "code", CodeForbidden, "client", client)
		writeError(w, http.StatusForbidden, CodeForbidden, "this session lacks the "+ScopeWrite+" scope")
		return
	}
	res, err := func() (WriteResult, error) {
		tc := s.tuiClients()
		if tc == nil {
			return WriteResult{}, errNoTUIClients
		}
		var req struct{}
		if err := decodeBody(r, &req); err != nil {
			return WriteResult{}, err
		}
		id := r.PathValue("id")
		if err := checkTUIClientID(id); err != nil {
			return WriteResult{}, err
		}
		return tc.RenewTUI(r.Context(), WriteRequest{IfMatch: r.Header.Get("If-Match"), Client: client}, id)
	}()
	if err != nil {
		status, code := writeErrStatus(err)
		if !errors.Is(err, ErrNotFound) {
			// An expired lease's 404 is routine: the client registers again.
			s.log("api_write_refused", "action", "tui_heartbeat", "code", code, "client", client, "err", err.Error())
		}
		writeError(w, status, code, err.Error())
		return
	}
	writeWritten(w, r, http.StatusOK, res.ETag, res.Body)
}
