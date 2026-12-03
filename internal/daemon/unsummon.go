package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// Errors UnsummonAgent returns, so the API can pick a status.
var (
	// ErrUnsummonNotFound: no summoned helper agent matches the name.
	ErrUnsummonNotFound = errors.New("no such summoned agent")
	// ErrUnsummonUnsupported: the agent is not one that can be unsummoned:
	// a task agent (the orchestrator owns it), or an always-on helper the
	// daemon supervises and would relaunch (workingman, step-up).
	ErrUnsummonUnsupported = errors.New("agent cannot be unsummoned")
)

// unsummonWait bounds how long UnsummonAgent waits for a closed session to
// leave the session map.
const unsummonWait = 10 * time.Second

// Unsummoned is what UnsummonAgent removed.
type Unsummoned struct {
	// Kind is the agent kind ("concierge", "sleepy-head").
	Kind string `json:"kind"`
	// Session is the ACP session id (the tab id) that was closed.
	Session string `json:"session"`
	// Sandbox is the sandbox that was removed.
	Sandbox string `json:"sandbox"`
}

// unsummonable reports whether kind is a summoned helper agent that may be
// unsummoned: started on demand and not supervised, so once it is gone it
// stays gone until summoned again. The workingman and step-up agents are
// always-on and relaunched by their supervisor, so removing their sandbox
// would only make the daemon build another; task agents belong to the
// orchestrator.
func unsummonable(kind agent.Kind) bool {
	return kind == agent.ConciergeAgent || kind == agent.SleepyHeadAgent
}

// UnsummonAgent kills a summoned helper agent: it closes the agent's ACP
// session, removes its sandbox (`sbx rm --force`, which stops it first) and
// MCP gateway, and clears the host-side state (session directory, harness
// record) so a later summon starts fresh. who is the agent kind ("concierge",
// "sleepy-head") or the ACP session id of its tab. Backs the ACP tab view's
// `u` (after a confirmation) and POST /agents/{kind}/unsummon.
//
// A failed `sbx rm` is returned as an error; the session is closed by then, but
// the host-side state is kept so the sandbox is still named by the record.
func (d *Daemon) UnsummonAgent(ctx context.Context, who string) (Unsummoned, error) {
	if d.runner == nil {
		return Unsummoned{}, fmt.Errorf("unsummon needs a runner (none configured)")
	}
	key, kind, sess, ok := d.findSummoned(who)
	if !ok {
		return Unsummoned{}, fmt.Errorf("%w: %q", ErrUnsummonNotFound, who)
	}
	if !unsummonable(kind) {
		return Unsummoned{}, fmt.Errorf("%w: the %s agent is not a summoned helper (the daemon owns it)", ErrUnsummonUnsupported, kind)
	}
	sandbox := runner.ACPSandboxNameFor(kind, key, "")
	id := sess.Name()
	d.audit.Log("unsummon", "kind", kind.String(), "key", key, "session", id, "sandbox", sandbox)

	// Kill the agent first: its wrapper is attached to the sandbox. Wait for
	// the tracking goroutine to drop the session so a summon right after
	// finds none.
	_ = sess.Close()
	deadline := time.Now().Add(unsummonWait)
	for d.hasSession(key) {
		if time.Now().After(deadline) {
			return Unsummoned{}, fmt.Errorf("%s agent did not stop within %s", kind, unsummonWait)
		}
		select {
		case <-ctx.Done():
			return Unsummoned{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}

	if sandbox != "" {
		d.sandboxLister().Invalidate()
		gone := false
		if live, err := d.liveSandboxes(ctx); err == nil {
			_, ok := live[sandbox]
			gone = !ok
		}
		if !gone {
			if err := d.runner.RemoveSandbox(ctx, sandbox); err != nil {
				d.audit.Log("unsummon_failed", "kind", kind.String(), "sandbox", sandbox, "error", err.Error())
				return Unsummoned{}, fmt.Errorf("remove sandbox %q: %w", sandbox, err)
			}
			d.sandboxLister().Invalidate()
		}
	}

	if root, err := d.runner.ResolveSessionsRoot(); err == nil {
		if err := (session.Store{Root: root}).Remove(id); err != nil {
			d.audit.Log("unsummon_cleanup_error", "kind", kind.String(), "error", err.Error())
		}
	}
	if h := d.stateDirs().harnessDir; h != "" && sandbox != "" && !strings.ContainsAny(sandbox, `/\`) {
		if err := os.Remove(filepath.Join(h, sandbox+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			d.audit.Log("unsummon_cleanup_error", "kind", kind.String(), "error", err.Error())
		}
	}
	d.markSnapshotDirty()
	d.audit.Log("unsummoned", "kind", kind.String(), "session", id, "sandbox", sandbox)
	return Unsummoned{Kind: kind.String(), Session: id, Sandbox: sandbox}, nil
}

// findSummoned looks a tracked session up by agent kind name or ACP session
// id. Task and project agents are found too, so the caller can tell them
// apart from an unknown name and refuse them.
func (d *Daemon) findSummoned(who string) (key string, kind agent.Kind, sess agent.Session, ok bool) {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for k, e := range d.sessions {
		if e.sess.Name() == who || e.kind.String() == who && (e.kind != agent.TaskAgent && e.kind != agent.CommitAgent) {
			return k, e.kind, e.sess, true
		}
	}
	return "", 0, nil, false
}
