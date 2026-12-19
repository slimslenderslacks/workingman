package conciergetui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// Kind is the agent kind summoned and un-summoned.
const Kind = "concierge"

// SessionKey is the concierge's session-map key (runner.ConciergeSession),
// which the relay accepts as a session id: the fallback when the summon
// response names none.
const SessionKey = "sandbox-concierge"

// SandboxKind is the interactive-session kind of a sandbox the concierge
// launched (the daemon's InteractiveKindConcierge).
const SandboxKind = "concierge"

// Client is the daemon the chat talks to.
type Client interface {
	// Summon starts the concierge, or finds the one running, and returns
	// its session id. placement becomes the daemon's default placement of
	// the terminals the concierge's sandboxes open in; PlacementDefault is
	// the terminal's own (a panel in Rex, a tab elsewhere).
	Summon(ctx context.Context, placement terminal.Placement) (sid string, existing bool, err error)
	// Unsummon ends the concierge. One that is not running is not an
	// error.
	Unsummon(ctx context.Context) error
	// Dial attaches to session sid's relay in interactive mode, replaying
	// as replay says ("" for all).
	Dial(ctx context.Context, sid, replay string) (Relay, error)
	// Sandboxes lists the interactive sessions the daemon opened in
	// terminal tabs.
	Sandboxes(ctx context.Context) ([]Sandbox, error)
	// AttachTerminal reports the terminal the TUI runs in to the daemon
	// until ctx is done, passing retryable failures to onErr; it returns a
	// refusal that will not change at once.
	AttachTerminal(ctx context.Context, onErr func(error)) error
}

// Relay is one session relay connection: *api.RelayConn.
type Relay interface {
	Hello() api.RelayHello
	Next(ctx context.Context) (api.RelayMessage, error)
	Prompt(ctx context.Context, text string) error
	Cancel(ctx context.Context) error
	Close() error
}

// Sandbox is the part of an interactive-session resource (GET
// /interactive-sessions) the chat reports.
type Sandbox struct {
	// Name is the tab's session name.
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Sandbox string `json:"sandbox"`
	Cwd     string `json:"cwd"`
	// Status is "running" while its tab is open, else "exited".
	Status string `json:"status"`
}

// APIClient is the [Client] over c. The terminal it reports is detected in
// the process environment.
func APIClient(c *api.Client) Client { return &apiClient{c: c, getenv: os.Getenv} }

type apiClient struct {
	c      *api.Client
	getenv func(string) string
}

func (a *apiClient) Summon(ctx context.Context, placement terminal.Placement) (string, bool, error) {
	p := string(placement)
	if placement == terminal.PlacementDefault {
		p = api.PlacementDefault
	}
	res, err := a.c.SummonAgentWith(ctx, Kind, api.SummonRequest{Placement: p})
	if err != nil {
		return "", false, err
	}
	var s struct {
		Session  string `json:"session"`
		Existing bool   `json:"existing"`
	}
	_ = json.Unmarshal(res.Body, &s)
	if s.Session == "" {
		s.Session = SessionKey
	}
	return s.Session, s.Existing || res.Noop(), nil
}

func (a *apiClient) Unsummon(ctx context.Context) error {
	_, err := a.c.UnsummonAgent(ctx, Kind)
	var se *api.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil
	}
	return err
}

func (a *apiClient) Dial(ctx context.Context, sid, replay string) (Relay, error) {
	rc, err := a.c.DialRelay(ctx, sid, api.RelayOptions{Mode: api.ModeInteractive, Replay: replay})
	if err != nil {
		return nil, err
	}
	return rc, nil
}

func (a *apiClient) Sandboxes(ctx context.Context) ([]Sandbox, error) {
	l, err := api.ListInteractiveSessions[Sandbox](ctx, a.c)
	return l.Items, err
}

func (a *apiClient) AttachTerminal(ctx context.Context, onErr func(error)) error {
	r := terminal.Report(a.getenv)
	return a.c.AttachTUI(ctx, api.NewTUIClientID(), api.TUITerminal{Name: r.Name, Env: r.Env}, onErr)
}
