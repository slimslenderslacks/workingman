package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
)

// terminalDaemon is a scripted daemon for the terminal report: empty lists,
// an event stream the test drives, and a /tui-clients registry that records
// each call (or fails with fail, when set).
type terminalDaemon struct {
	mu      sync.Mutex
	calls   []string
	regs    []api.TUIRegistration
	fail    int
	streams chan []api.Event // each /events request sends the next, then ends
	called  chan struct{}
}

func newTerminalDaemon() *terminalDaemon {
	return &terminalDaemon{streams: make(chan []api.Event, 4), called: make(chan struct{}, 16)}
}

func (d *terminalDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, api.Prefix)
	switch {
	case path == "/events":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case evs := <-d.streams:
			for i, e := range evs {
				b, _ := json.Marshal(e)
				fmt.Fprintf(w, "id: %d\ndata: %s\n\n", i+1, b)
			}
			w.(http.Flusher).Flush()
		}
	case strings.HasPrefix(path, "/tui-clients"):
		d.mu.Lock()
		call := r.Method + " " + path
		d.calls = append(d.calls, call)
		var reg api.TUIRegistration
		if r.Method == http.MethodPost && path == "/tui-clients" {
			json.NewDecoder(r.Body).Decode(&reg)
			d.regs = append(d.regs, reg)
		}
		fail := d.fail
		d.mu.Unlock()
		d.called <- struct{}{}
		if fail != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fail)
			fmt.Fprint(w, `{"error":{"code":"internal","message":"registry broke"}}`)
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(api.TUILease{ID: reg.ID, Terminal: reg.Terminal.Name, LeaseSeconds: 45})
	default:
		json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	}
}

func (d *terminalDaemon) snapshot() ([]string, []api.TUIRegistration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...), append([]api.TUIRegistration(nil), d.regs...)
}

// waitCalls waits for the registry to have seen n calls.
func (d *terminalDaemon) waitCalls(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if calls, _ := d.snapshot(); len(calls) >= n {
			return calls
		}
		select {
		case <-d.called:
		case <-deadline:
			calls, _ := d.snapshot()
			t.Fatalf("want %d /tui-clients calls, got %q", n, calls)
		}
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func openTerminalBackend(t *testing.T, d *terminalDaemon, getenv func(string) string, warn func(string)) (*APIBackend, Feeds, context.CancelFunc) {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b, err := NewAPIBackend(ctx, &api.Client{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	b.Getenv, b.Warn = getenv, warn
	return b, b.Open(ctx), cancel
}

// TestAPIBackendReportsTerminal: attaching registers the terminal detected
// in the injected environment, with its launcher's variables and nothing
// else, and detaching unregisters it.
func TestAPIBackendReportsTerminal(t *testing.T) {
	d := newTerminalDaemon()
	_, _, cancel := openTerminalBackend(t, d, envOf(map[string]string{
		"TERM_PROGRAM": "rex",
		"REX_SESSION":  "s1",
		"REX_BLOCK":    "b7",
		"HOME":         "/home/me",
		"API_SECRET":   "hunter2",
	}), nil)
	d.waitCalls(t, 1)
	_, regs := d.snapshot()
	want := api.TUITerminal{Name: "rex", Env: map[string]string{"REX_SESSION": "s1", "REX_BLOCK": "b7"}}
	if len(regs) != 1 || !reflect.DeepEqual(regs[0].Terminal, want) || !strings.HasPrefix(regs[0].ID, "tui-") {
		t.Fatalf("registrations = %+v, want one of %+v", regs, want)
	}
	cancel()
	calls := d.waitCalls(t, 2)
	if calls[1] != "DELETE /tui-clients/"+regs[0].ID {
		t.Fatalf("calls = %q, want the registration dropped on detach", calls)
	}
}

// TestAPIBackendReportsUnknownTerminal: a terminal orch does not know is
// still reported, with no name and no variables.
func TestAPIBackendReportsUnknownTerminal(t *testing.T) {
	d := newTerminalDaemon()
	openTerminalBackend(t, d, envOf(map[string]string{"TERM_PROGRAM": "Apple_Terminal", "HOME": "/home/me"}), nil)
	d.waitCalls(t, 1)
	_, regs := d.snapshot()
	if len(regs) != 1 || regs[0].Terminal.Name != "" || len(regs[0].Terminal.Env) != 0 {
		t.Fatalf("registrations = %+v, want one with an empty terminal", regs)
	}
}

// TestAPIBackendReregistersAfterReset: when the event stream comes back
// reset (a restarted daemon, with an empty registry), the TUI registers
// again at once, under the same id, without waiting for a heartbeat.
func TestAPIBackendReregistersAfterReset(t *testing.T) {
	d := newTerminalDaemon()
	openTerminalBackend(t, d, envOf(map[string]string{"TERM_PROGRAM": "WezTerm", "WEZTERM_PANE": "3"}), nil)
	d.waitCalls(t, 1)
	hello, _ := json.Marshal(api.Hello{Replay: api.ReplayReset})
	d.streams <- []api.Event{{Type: api.EventHello, Data: hello}}
	calls := d.waitCalls(t, 3)
	_, regs := d.snapshot()
	if len(regs) != 2 || regs[0].ID != regs[1].ID || regs[1].Terminal.Name != "wezterm" || regs[1].Terminal.Env["WEZTERM_PANE"] != "3" {
		t.Fatalf("calls = %q, registrations = %+v: want the same terminal registered again", calls, regs)
	}
	if calls[2] != "POST /tui-clients" {
		t.Fatalf("calls = %q, want a registration last", calls)
	}
}

// TestAPIBackendReportFailureDoesNotStopAttach: a registry that fails is
// warned about, and the TUI is attached all the same.
func TestAPIBackendReportFailureDoesNotStopAttach(t *testing.T) {
	for name, status := range map[string]int{"retried": http.StatusInternalServerError, "refused": http.StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			d := newTerminalDaemon()
			d.fail = status
			warns := make(chan string, 4)
			_, f, _ := openTerminalBackend(t, d, envOf(map[string]string{"TERM_PROGRAM": "ghostty"}), func(m string) {
				select {
				case warns <- m:
				default:
				}
			})
			select {
			case m := <-warns:
				if !strings.Contains(m, "reporting this terminal to the daemon") {
					t.Fatalf("warning = %q", m)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no warning for the failed report")
			}
			select {
			case <-f.Projects:
			case <-time.After(5 * time.Second):
				t.Fatal("the projects feed did not deliver: the TUI is not attached")
			}
		})
	}
}
