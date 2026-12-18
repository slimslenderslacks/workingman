package daemon

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeClock is a settable time source.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestTUIRegistry() (*tuiRegistry, *fakeClock, *[]string) {
	clk := &fakeClock{t: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
	var logged []string
	r := newTUIRegistry(clk.now, func(event string, kv ...string) {
		logged = append(logged, event+" "+strings.Join(kv, " "))
	})
	return r, clk, &logged
}

func wantTUI(t *testing.T, r *tuiRegistry, name string) {
	t.Helper()
	got, ok := r.lookup()
	if name == "" {
		if ok {
			t.Errorf("lookup() = %+v, want no TUI", got)
		}
		return
	}
	if !ok || got.Name != name {
		t.Errorf("lookup() = %+v, %v, want %s", got, ok, name)
	}
}

func TestTUIRegistryLookup(t *testing.T) {
	r, _, _ := newTestTUIRegistry()
	wantTUI(t, r, "")
	env := map[string]string{"KITTY_LISTEN_ON": "unix:/tmp/kitty"}
	r.register("a", terminal.Reported{Name: "kitty", Env: env}, "bearer")
	got, ok := r.lookup()
	if !ok || got.Name != "kitty" || got.Env["KITTY_LISTEN_ON"] != "unix:/tmp/kitty" {
		t.Fatalf("lookup() = %+v, %v", got, ok)
	}
	// The registry keeps its own copy: neither the caller's map nor the
	// returned one aliases it.
	env["KITTY_LISTEN_ON"] = "changed"
	got.Env["KITTY_LISTEN_ON"] = "changed too"
	if again, _ := r.lookup(); again.Env["KITTY_LISTEN_ON"] != "unix:/tmp/kitty" {
		t.Errorf("env aliased: %+v", again)
	}
}

func TestTUIRegistryMostRecentWins(t *testing.T) {
	r, clk, _ := newTestTUIRegistry()
	r.register("a", terminal.Reported{Name: "kitty"}, "bearer")
	r.register("b", terminal.Reported{Name: "ghostty"}, "bearer")
	wantTUI(t, r, "ghostty")
	// A heartbeat keeps a lease, not the order.
	if _, _, ok := r.renew("a"); !ok {
		t.Fatal("renew(a) found no lease")
	}
	wantTUI(t, r, "ghostty")
	// Registering again is attaching again: a moves to the front.
	clk.advance(time.Second)
	r.register("a", terminal.Reported{Name: "wezterm"}, "bearer")
	wantTUI(t, r, "wezterm")
}

func TestTUIRegistryUnregisterFallsBack(t *testing.T) {
	r, _, _ := newTestTUIRegistry()
	r.register("a", terminal.Reported{Name: "kitty"}, "bearer")
	r.register("b", terminal.Reported{Name: "ghostty"}, "bearer")
	if !r.unregister("b") {
		t.Fatal("unregister(b) found nothing")
	}
	wantTUI(t, r, "kitty")
	if r.unregister("b") {
		t.Error("unregister(b) twice found it again")
	}
	r.unregister("a")
	wantTUI(t, r, "")
}

func TestTUIRegistryExpiryFallsBack(t *testing.T) {
	r, clk, logged := newTestTUIRegistry()
	r.register("a", terminal.Reported{Name: "kitty"}, "bearer")
	r.register("b", terminal.Reported{Name: "ghostty"}, "bearer")
	// a keeps renewing, b goes quiet.
	for elapsed := time.Duration(0); elapsed <= api.TUILeaseTTL; elapsed += api.TUIHeartbeatInterval {
		clk.advance(api.TUIHeartbeatInterval)
		if _, _, ok := r.renew("a"); !ok {
			t.Fatalf("renew(a) at %s found no lease", elapsed)
		}
	}
	wantTUI(t, r, "kitty")
	if _, _, ok := r.renew("b"); ok {
		t.Error("renew(b) after its lease expired succeeded")
	}
	if len(*logged) != 1 || !strings.Contains((*logged)[0], "tui_expired id b terminal ghostty") {
		t.Errorf("audit = %q", *logged)
	}
	clk.advance(api.TUILeaseTTL)
	wantTUI(t, r, "")
}

func TestDaemonTUITerminalWithoutRegistry(t *testing.T) {
	var d Daemon
	if r, ok := d.TUITerminal(); ok {
		t.Errorf("TUITerminal() = %+v on a daemon with no registry", r)
	}
	var _ func() (terminal.Reported, bool) = d.TUITerminal
}

func TestAPITUIClients(t *testing.T) {
	f := newAPIFixture(t)
	clk := &fakeClock{t: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
	f.d.clock = clk.now
	h := f.writeServer(t)
	p := api.Prefix + "/tui-clients"

	if _, ok := f.d.TUITerminal(); ok {
		t.Fatal("a TUI is registered before any registered")
	}
	rec := send(t, h, f.tok, "POST", p, `{"id":"tui-1","terminal":{"name":"rex","env":{"REX_BLOCK":"block:01a1"}}}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var lease api.TUILease
	if err := json.Unmarshal(rec.Body.Bytes(), &lease); err != nil {
		t.Fatal(err)
	}
	if lease.ID != "tui-1" || lease.Terminal != "rex" || lease.LeaseSeconds != 45 || !lease.ExpiresAt.Equal(clk.now().Add(api.TUILeaseTTL)) {
		t.Errorf("lease = %+v", lease)
	}
	if got, ok := f.d.TUITerminal(); !ok || got.Name != "rex" || got.Env["REX_BLOCK"] != "block:01a1" {
		t.Errorf("TUITerminal() = %+v, %v", got, ok)
	}
	if l := lastAudit(f, "api_write"); !strings.Contains(l, "action=tui_register") || !strings.Contains(l, "client=bearer") {
		t.Errorf("audit: %q", l)
	}

	rec = send(t, h, f.tok, "POST", p, `{"id":"tui-2","terminal":{"name":"ghostty"}}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("register tui-2: %d %s", rec.Code, rec.Body)
	}
	if got, _ := f.d.TUITerminal(); got.Name != "ghostty" {
		t.Errorf("TUITerminal() = %+v, want the newer ghostty", got)
	}

	// tui-1 heartbeats, tui-2 does not: once tui-2's lease runs out, tui-1
	// is the TUI again.
	for range 3 {
		clk.advance(api.TUIHeartbeatInterval)
		if rec := send(t, h, f.tok, "POST", p+"/tui-1/heartbeat", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body)
		}
	}
	if got, ok := f.d.TUITerminal(); !ok || got.Name != "rex" {
		t.Errorf("TUITerminal() after tui-2 expired = %+v, %v, want rex", got, ok)
	}
	if l := lastAudit(f, "tui_expired"); !strings.Contains(l, "id=tui-2") {
		t.Errorf("tui_expired audit: %q", l)
	}
	if rec := send(t, h, f.tok, "POST", p+"/tui-2/heartbeat", "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("heartbeat of the expired tui-2: %d %s", rec.Code, rec.Body)
	}

	if rec := send(t, h, f.tok, "DELETE", p+"/tui-1", "", nil); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"detached": true`) {
		t.Errorf("unregister: %d %s", rec.Code, rec.Body)
	}
	if _, ok := f.d.TUITerminal(); ok {
		t.Error("a TUI is still registered after the last one detached")
	}
	if rec := send(t, h, f.tok, "DELETE", p+"/tui-1", "", nil); rec.Code != http.StatusOK {
		t.Errorf("unregister again: %d %s, want a 200 no-op", rec.Code, rec.Body)
	}
}

func TestAPITUIClientsValidation(t *testing.T) {
	f := newAPIFixture(t)
	h := f.writeServer(t)
	p := api.Prefix + "/tui-clients"
	for name, body := range map[string]string{
		"unknown terminal":       `{"id":"x","terminal":{"name":"alacritty"}}`,
		"env with no name":       `{"id":"x","terminal":{"name":"","env":{"TERM_PROGRAM":"Apple_Terminal"}}}`,
		"bad id":                 `{"id":"../x","terminal":{"name":"kitty"}}`,
		"terminal not an object": `{"id":"x","terminal":"kitty"}`,
	} {
		rec := send(t, h, f.tok, "POST", p, body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
	if l := lastAudit(f, "api_write_refused"); !strings.Contains(l, "action=tui_register") {
		t.Errorf("audit: %q", l)
	}
	if _, ok := f.d.TUITerminal(); ok {
		t.Error("a refused registration was recorded")
	}
	// A TUI in a terminal orch cannot open tabs in is registered, so the
	// resolver can say why it fell back.
	if rec := send(t, h, f.tok, "POST", p, `{"id":"x","terminal":{"name":""}}`, nil); rec.Code != http.StatusAccepted {
		t.Errorf("unsupported terminal: %d %s", rec.Code, rec.Body)
	}
	if got, ok := f.d.TUITerminal(); !ok || got.Name != "" {
		t.Errorf("TUITerminal() = %+v, %v, want the nameless report", got, ok)
	}
	if rec := send(t, h, "wrong-token", "POST", p, `{"id":"y","terminal":{"name":"kitty"}}`, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", rec.Code)
	}
	if rec := send(t, h, f.tok, "POST", p, `{"id":"y","terminal":{"name":"kitty"}}`, map[string]string{"Content-Type": "text/plain"}); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: %d", rec.Code)
	}
	if got, _ := f.d.TUITerminal(); got.Name != "" {
		t.Errorf("a refused registration replaced the TUI: %+v", got)
	}
}
