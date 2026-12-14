package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

func summonedConcierge(t *testing.T) (*Daemon, *fakeSbxState, string) {
	t.Helper()
	d, _, base := newSummonDaemon(t)
	fs := newFakeSbxState(t, `[{"name":"`+runner.ConciergeSandbox+`","workspaces":[]}]`)
	d.runner.SbxPath = fs.bin
	if _, _, err := d.SummonConcierge(context.Background()); err != nil {
		t.Fatal(err)
	}
	// State the wrapper would have left behind.
	store := session.Store{Root: d.runner.SessionsRoot}
	if err := os.MkdirAll(store.Dir(runner.ConciergeSession), 0o755); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(base, "sandboxes", runner.ConciergeSandbox+".json")
	if err := os.MkdirAll(filepath.Dir(harness), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(harness, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	return d, fs, harness
}

func TestUnsummonConciergeKillsRemovesAndClears(t *testing.T) {
	d, fs, harness := summonedConcierge(t)
	got, err := d.UnsummonAgent(context.Background(), "concierge")
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != "concierge" || got.Sandbox != runner.ConciergeSandbox || got.Session != runner.ConciergeSession {
		t.Errorf("result = %+v", got)
	}
	if _, ok := d.ConciergeSession(); ok {
		t.Error("concierge still tracked")
	}
	if calls := fs.calls(t, "rm"); len(calls) != 1 || calls[0] != "rm --force "+runner.ConciergeSandbox {
		t.Errorf("sbx rm calls = %v", calls)
	}
	if _, err := os.Stat(session.Store{Root: d.runner.SessionsRoot}.Dir(runner.ConciergeSession)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("session dir kept: %v", err)
	}
	if _, err := os.Stat(harness); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("harness record kept: %v", err)
	}
	// A later summon starts a new session.
	if _, existing, err := d.SummonConcierge(context.Background()); err != nil || existing {
		t.Fatalf("re-summon: existing=%v err=%v", existing, err)
	}
	if _, err := d.UnsummonAgent(context.Background(), "nope"); !errors.Is(err, ErrUnsummonNotFound) {
		t.Errorf("unknown: err = %v", err)
	}
}

func TestUnsummonBySessionIDAndSandboxAlreadyGone(t *testing.T) {
	d, fs, _ := summonedConcierge(t)
	fs.setLS(t, `[]`)
	if _, err := d.UnsummonAgent(context.Background(), runner.ConciergeSession); err != nil {
		t.Fatal(err)
	}
	if calls := fs.calls(t, "rm"); len(calls) != 0 {
		t.Errorf("rm of a missing sandbox: %v", calls)
	}
}

func TestUnsummonKeepsHarnessWhenRmFails(t *testing.T) {
	d, fs, harness := summonedConcierge(t)
	fs.failRm(t)
	if _, err := d.UnsummonAgent(context.Background(), "concierge"); err == nil {
		t.Fatal("expected the sbx rm failure")
	}
	if _, err := os.Stat(harness); err != nil {
		t.Errorf("harness record removed although the sandbox is still there: %v", err)
	}
}

func TestUnsummonRefusesTaskAndSupervisedAgents(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.runner = &runner.Runner{}
	for _, kind := range []agent.Kind{agent.WorkingmanAgent, agent.StepUpAgent, agent.TaskAgent} {
		s := newStubSession("tab-" + kind.String())
		if !d.trackSession("key-"+kind.String(), s, kind, "", nil) {
			t.Fatal("not tracked")
		}
		_, err := d.UnsummonAgent(context.Background(), "tab-"+kind.String())
		if !errors.Is(err, ErrUnsummonUnsupported) {
			t.Errorf("%s: err = %v, want ErrUnsummonUnsupported", kind, err)
		}
		if !d.hasSession("key-" + kind.String()) {
			t.Errorf("%s was closed", kind)
		}
	}
}

func TestUnsummonAPIErrors(t *testing.T) {
	d, _, _ := summonedConcierge(t)
	src := apiSource{d: d}
	ctx := context.Background()
	if _, err := src.UnsummonAgent(ctx, api.WriteRequest{}, "nope"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("unknown: err = %v", err)
	}
	res, err := src.UnsummonAgent(ctx, api.WriteRequest{}, "concierge")
	if err != nil {
		t.Fatal(err)
	}
	if body, ok := res.Body.(Unsummoned); !ok || body.Sandbox != runner.ConciergeSandbox {
		t.Errorf("body = %#v", res.Body)
	}
}

func TestSummonAPI(t *testing.T) {
	d, _, _ := newSummonDaemon(t)
	src := apiSource{d: d}
	ctx := context.Background()
	if _, err := src.SummonAgent(ctx, api.WriteRequest{}, "wolf"); !errors.Is(err, api.ErrNotFound) {
		t.Errorf("wolf: err = %v, want not found", err)
	}
	res, err := src.SummonAgent(ctx, api.WriteRequest{}, "concierge")
	if err != nil {
		t.Fatal(err)
	}
	first, ok := res.Body.(Summoned)
	if !ok || first.Session == "" || first.Existing || res.Noop {
		t.Fatalf("first summon = %#v noop=%v", res.Body, res.Noop)
	}
	res, err = src.SummonAgent(ctx, api.WriteRequest{}, "concierge")
	if err != nil {
		t.Fatal(err)
	}
	if again, ok := res.Body.(Summoned); !ok || again.Session != first.Session || !again.Existing || !res.Noop {
		t.Errorf("second summon = %#v noop=%v, want the running one as a no-op", res.Body, res.Noop)
	}

	off, _ := newTestDaemon(t)
	if _, err := (apiSource{d: off}).SummonAgent(ctx, api.WriteRequest{}, "concierge"); !errors.Is(err, api.ErrInvalidState) {
		t.Errorf("no concierge configured: err = %v, want invalid state", err)
	}
}
