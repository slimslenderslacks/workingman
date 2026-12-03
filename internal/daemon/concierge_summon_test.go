package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/runner"
)

// recordingACP is an ACP launcher that records each spec and hands back a
// stub session.
type recordingACP struct {
	specs []agent.Spec
	sess  []*stubSession
}

func (l *recordingACP) Launch(_ context.Context, spec agent.Spec) (agent.Session, error) {
	l.specs = append(l.specs, spec)
	s := newStubSession(spec.Name)
	l.sess = append(l.sess, s)
	return s, nil
}

func newSummonDaemon(t *testing.T) (*Daemon, *recordingACP, string) {
	t.Helper()
	d, cancel := newTestDaemon(t)
	_ = cancel
	base := t.TempDir()
	acp := &recordingACP{}
	d.runner = &runner.Runner{
		Launcher:       &dirTabLauncher{},
		AcpLauncher:    acp,
		Kit:            "/kits/acp-kit",
		SessionsRoot:   filepath.Join(base, "sessions"),
		AcpWrapperPath: "/bin/acp-wrapper",
		MCPGatewayURL:  "http://localhost:3333",
	}
	devRoot := filepath.Join(base, "dev")
	d.concierge = &conciergeAgent{cfg: ConciergeConfig{DirRoots: []string{devRoot}}}
	if err := d.resolveConcierge(); err != nil {
		t.Fatal(err)
	}
	return d, acp, base
}

func TestSummonConciergeUnavailable(t *testing.T) {
	d, _ := newTestDaemon(t)
	if _, _, err := d.SummonConcierge(context.Background()); !errors.Is(err, ErrConciergeUnavailable) {
		t.Fatalf("no concierge: err = %v", err)
	}
	d, _, _ = newSummonDaemon(t)
	d.runner.AcpLauncher = nil
	if _, _, err := d.SummonConcierge(context.Background()); !errors.Is(err, ErrConciergeUnavailable) {
		t.Fatalf("no ACP launcher: err = %v", err)
	}
}

func TestSummonConciergeStartsOnceThenFocuses(t *testing.T) {
	d, acp, base := newSummonDaemon(t)
	s, existing, err := d.SummonConcierge(context.Background())
	if err != nil || existing {
		t.Fatalf("first summon: existing=%v err=%v", existing, err)
	}
	if s.ID != runner.ConciergeSession || s.Key != runner.ConciergeSession {
		t.Errorf("session = %+v", s)
	}
	if len(acp.specs) != 1 {
		t.Fatalf("launches = %d", len(acp.specs))
	}
	if got := filepath.Join(base, "concierge-agent"); acp.specs[0].Workspace != got {
		t.Errorf("working dir = %q, want %q", acp.specs[0].Workspace, got)
	}
	again, existing, err := d.SummonConcierge(context.Background())
	if err != nil || !existing || again.ID != s.ID {
		t.Fatalf("second summon: %+v existing=%v err=%v", again, existing, err)
	}
	if len(acp.specs) != 1 {
		t.Errorf("a second summon launched again: %d", len(acp.specs))
	}
	// Not supervised: once it ends it stays ended until summoned again.
	close(acp.sess[0].done)
	deadline := time.Now().Add(2 * time.Second)
	for d.hasSession(conciergeSessionKey) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if d.hasSession(conciergeSessionKey) {
		t.Fatal("ended concierge still tracked")
	}
	if len(acp.specs) != 1 {
		t.Errorf("ended concierge was restarted")
	}
	if _, existing, err := d.SummonConcierge(context.Background()); err != nil || existing || len(acp.specs) != 2 {
		t.Errorf("re-summon: existing=%v err=%v launches=%d", existing, err, len(acp.specs))
	}
}

func TestConciergePlanMounts(t *testing.T) {
	d, _, base := newSummonDaemon(t)
	plan, err := d.conciergePlan()
	if err != nil {
		t.Fatal(err)
	}
	dir := d.ConciergeDir()
	if plan.Kind != agent.ConciergeAgent || !plan.Persistent || plan.SessionName != runner.ConciergeSession {
		t.Errorf("plan = %+v", plan)
	}
	if len(plan.WritableMounts) != 1 || plan.WritableMounts[0] != filepath.Join(dir, ConciergeRequestsDir) {
		t.Errorf("writable = %v", plan.WritableMounts)
	}
	want := []string{filepath.Join(dir, ConciergeResultsDir), filepath.Join(dir, ConciergeInfoDir), filepath.Join(base, "dev")}
	if strings.Join(plan.ReadOnlyMounts, "|") != strings.Join(want, "|") {
		t.Errorf("read-only = %v, want %v", plan.ReadOnlyMounts, want)
	}
	if plan.Observe.ConciergeDir != dir {
		t.Errorf("observe = %+v", plan.Observe)
	}
}

func TestRequestConciergeSummonIsCreateOnly(t *testing.T) {
	dir := t.TempDir()
	if pending, err := RequestConciergeSummon(dir); err != nil || pending {
		t.Fatalf("first: pending=%v err=%v", pending, err)
	}
	if pending, err := RequestConciergeSummon(dir); err != nil || !pending {
		t.Fatalf("second: pending=%v err=%v", pending, err)
	}
	if _, err := RequestConciergeSummon(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing concierge dir: want an error")
	}
}

func TestExecutorConsumesSummonMarker(t *testing.T) {
	d, acp, _ := newSummonDaemon(t)
	e, err := d.newConciergeExecutor()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	e.consumeSummon(context.Background()) // no marker: nothing happens
	if len(acp.specs) != 0 {
		t.Fatal("summoned without a marker")
	}
	if _, err := RequestConciergeSummon(e.dir); err != nil {
		t.Fatal(err)
	}
	e.consumeSummon(context.Background())
	if len(acp.specs) != 1 {
		t.Fatalf("launches = %d, want 1", len(acp.specs))
	}
	if _, err := os.Stat(filepath.Join(e.dir, ConciergeSummonMarker)); err == nil {
		t.Error("marker not consumed")
	}
}
