package daemon

import (
	"maps"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// tuiRegistry holds the terminals reported by the TUIs attached over the API
// (POST /api/v1/tui-clients), so the daemon can open tabs in the terminal
// its user is looking at instead of the one (often none) it was started
// from. Each registration is a lease (see internal/api's tui_clients.go for
// why a lease and not the /events stream): it lives for ttl after its last
// register or heartbeat, and is dropped when it expires or the TUI
// unregisters. The integrated TUI shares the daemon's environment and never
// registers. State is in memory only: after a daemon restart a TUI's
// heartbeat gets a 404 and it registers again.
type tuiRegistry struct {
	now func() time.Time
	ttl time.Duration
	log func(event string, kv ...string)

	mu sync.Mutex
	// seq orders registrations: a higher attached is a later attach. A
	// counter rather than a time, so two attaches in one clock tick still
	// have an order.
	seq     uint64
	clients map[string]*tuiClient
}

// tuiClient is one attached TUI.
type tuiClient struct {
	report   terminal.Reported
	attached uint64
	expires  time.Time
	// by is the API client that registered it, for the audit log.
	by string
}

func newTUIRegistry(now func() time.Time, log func(event string, kv ...string)) *tuiRegistry {
	return &tuiRegistry{now: now, ttl: api.TUILeaseTTL, log: log, clients: map[string]*tuiClient{}}
}

// register records id's report under a fresh lease and makes it the most
// recently attached TUI, whether or not id was registered already (a TUI
// registers once per attach, and again only after losing its lease). It
// returns when the lease expires.
func (r *tuiRegistry) register(id string, rep terminal.Reported, by string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	r.seq++
	rep.Env = maps.Clone(rep.Env)
	c := &tuiClient{report: rep, attached: r.seq, expires: now.Add(r.ttl), by: by}
	r.clients[id] = c
	return c.expires
}

// renew extends id's lease, returning its report and new expiry; false when
// id is not registered or its lease has already expired.
func (r *tuiRegistry) renew(id string) (terminal.Reported, time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.pruneLocked(now)
	c, ok := r.clients[id]
	if !ok {
		return terminal.Reported{}, time.Time{}, false
	}
	c.expires = now.Add(r.ttl)
	return c.report, c.expires, true
}

// unregister drops id, reporting whether it was registered.
func (r *tuiRegistry) unregister(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(r.now())
	_, ok := r.clients[id]
	delete(r.clients, id)
	return ok
}

// lookup returns the report of the most recently attached TUI whose lease
// is live, or false when none is: the resolver's tui source
// (terminal.ResolveFrom). The report's Name may be "" (the TUI runs in a
// terminal orch cannot open tabs in), which the resolver tells the user.
func (r *tuiRegistry) lookup() (terminal.Reported, bool) {
	if r == nil {
		return terminal.Reported{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(r.now())
	var best *tuiClient
	for _, c := range r.clients {
		if best == nil || c.attached > best.attached {
			best = c
		}
	}
	if best == nil {
		return terminal.Reported{}, false
	}
	rep := best.report
	rep.Env = maps.Clone(rep.Env)
	return rep, true
}

// pruneLocked drops the registrations whose lease ran out by now, logging
// each as tui_expired.
func (r *tuiRegistry) pruneLocked(now time.Time) {
	for id, c := range r.clients {
		if now.Before(c.expires) {
			continue
		}
		delete(r.clients, id)
		if r.log != nil {
			r.log("tui_expired", "id", id, "terminal", c.report.Name, "client", c.by)
		}
	}
}

// TUITerminal returns the terminal reported by the most recently attached
// TUI that is still connected (its lease is live), or false when no TUI is
// attached over the API. Its signature is the tui source
// terminal.ResolveFrom takes.
func (d *Daemon) TUITerminal() (terminal.Reported, bool) {
	return d.tuiClients.lookup()
}
