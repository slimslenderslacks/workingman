package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock advances by step on every read, so each timed span is step long.
type fakeClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now
	c.now = c.now.Add(c.step)
	return t
}

func newTestTrace(t *testing.T) (*Trace, *[]string, *fakeClock) {
	t.Helper()
	clk := &fakeClock{now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), step: 10 * time.Millisecond}
	var lines []string
	tr := New(Options{ID: "lc-test", Kind: "concierge", Now: clk.Now, Logf: func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}})
	return tr, &lines, clk
}

func TestTraceLines(t *testing.T) {
	tr, lines, _ := newTestTrace(t)
	tr.SetSandbox("ix-foo")
	s := tr.Begin("sandbox_create")
	run := tr.Run(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("exit status 1: token=abc123 denied")
	})
	_, _ = run(context.Background(), "/usr/local/bin/sbx", "create", "claude", "--name", "ix-foo", "-e", "MCP_URL=http://secret")
	s.End(nil)
	tr.Mark("tab_visible")
	tr.Mark("tab_visible") // once only
	tr.End(nil)
	tr.End(errors.New("late")) // once only

	want := []string{
		"sandbox lifecycle: id=lc-test kind=concierge sandbox=- event=begin phase=request start=2026-12-10T12:00:00Z",
		`sandbox lifecycle: id=lc-test kind=concierge sandbox=ix-foo event=cmd phase=sbx:create offset_ms=20 duration_ms=10 in=sandbox_create outcome=error error="exit status 1: token=REDACTED denied"`,
		"sandbox lifecycle: id=lc-test kind=concierge sandbox=ix-foo event=phase phase=sandbox_create offset_ms=10 duration_ms=30 outcome=ok",
		"sandbox lifecycle: id=lc-test kind=concierge sandbox=ix-foo event=mark phase=tab_visible duration_ms=50",
		"sandbox lifecycle: id=lc-test kind=concierge sandbox=ix-foo event=end phase=total duration_ms=60 outcome=ok",
	}
	if strings.Join(*lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}
	for _, l := range *lines {
		if strings.Contains(l, "MCP_URL") || strings.Contains(l, "abc123") {
			t.Fatalf("secret leaked: %s", l)
		}
	}
}

func TestPhaseError(t *testing.T) {
	tr, lines, _ := newTestTrace(t)
	err := tr.Phase("gateway_wait", func() error { return errors.New("gateway down\nretry later") })
	if err == nil || err.Error() != "gateway down\nretry later" {
		t.Fatalf("Phase returned %v", err)
	}
	got := (*lines)[1]
	if !strings.Contains(got, "phase=gateway_wait") || !strings.HasSuffix(got, `outcome=error error="gateway down retry later"`) {
		t.Fatalf("line = %s", got)
	}
}

func TestOutputAndCommand(t *testing.T) {
	tr, lines, _ := newTestTrace(t)
	out := tr.Output(func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		return []byte("[]"), nil, nil
	})
	if b, _, err := out(context.Background(), "sbx", "secret", "ls", "--json"); err != nil || string(b) != "[]" {
		t.Fatalf("Output changed the result: %q %v", b, err)
	}
	tr.Command("sbx", []string{"exec", "-i", "acp-x", "claude-acp-client"}, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), nil)
	if !strings.Contains((*lines)[1], "event=cmd phase=sbx:secret:ls ") || !strings.Contains((*lines)[1], "in=-") {
		t.Fatalf("line = %s", (*lines)[1])
	}
	if !strings.Contains((*lines)[2], "phase=sbx:exec ") {
		t.Fatalf("line = %s", (*lines)[2])
	}
}

func TestNilTraceIsNoOp(t *testing.T) {
	var tr *Trace
	tr.SetSandbox("x")
	tr.Begin("p").End(nil)
	tr.Mark("m")
	tr.End(nil)
	tr.Command("sbx", nil, time.Now(), nil)
	called := false
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) { called = true; return nil, nil }
	_, _ = tr.Run(run)(context.Background(), "sbx")
	if !called || tr.ID() != "" {
		t.Fatal("nil trace must pass commands through")
	}
	if From(context.Background()) != nil {
		t.Fatal("From on a bare context")
	}
}

func TestContextCarriesTrace(t *testing.T) {
	tr, _, _ := newTestTrace(t)
	if From(With(context.Background(), tr)) != tr {
		t.Fatal("With/From lost the trace")
	}
}

func TestResumeLogsNoBegin(t *testing.T) {
	var lines []string
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tr := Resume(Options{ID: "lc-x", Kind: "task", Start: start, Now: func() time.Time { return start.Add(3 * time.Second) },
		Logf: func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }})
	tr.Mark("agent_ready")
	if len(lines) != 1 || !strings.Contains(lines[0], "id=lc-x") || !strings.Contains(lines[0], "duration_ms=3000") {
		t.Fatalf("lines = %v", lines)
	}
}

func TestCommandName(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"sbx", []string{"create", "claude", "--name", "x"}, "sbx:create"},
		{"/opt/bin/sbx", []string{"policy", "allow", "network", "--sandbox", "x"}, "sbx:policy:allow"},
		{"sbx", []string{"ls", "--json"}, "sbx:ls"},
		{"sbx", []string{"run", "--name", "x"}, "sbx:run"},
		{"docker", []string{"inspect", "abc"}, "docker:inspect"},
		{"sbx", nil, "sbx"},
	} {
		if got := CommandName(c.name, c.args); got != c.want {
			t.Errorf("CommandName(%s %v) = %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

func TestScrub(t *testing.T) {
	got := Scrub("auth failed: Authorization: Bearer xyz password=hunter2 " + strings.Repeat("a", 300))
	if strings.Contains(got, "xyz") || strings.Contains(got, "hunter2") {
		t.Fatalf("Scrub leaked: %s", got)
	}
	if got := Scrub("sbx secret ls --json failed: token: abc"); got != "sbx secret ls --json failed: token: REDACTED" {
		t.Fatalf("Scrub = %q", got)
	}
	if len(got) > maxError+len("…") {
		t.Fatalf("Scrub did not cap: %d", len(got))
	}
}

// A concurrent span leaves the trace's open phase alone: its own commands
// are logged in=<it>, the others' in=<their phase>.
func TestConcurrentSpan(t *testing.T) {
	tr, lines, _ := newTestTrace(t)
	noop := func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
	outer := tr.Begin("sandbox_ensure")
	side := tr.BeginConcurrent("llm_secret_check")
	_, _ = side.Run(noop)(context.Background(), "sbx", "secret", "ls", "--json")
	_, _ = tr.Run(noop)(context.Background(), "sbx", "ls", "--json")
	_, _, _ = side.Output(func(context.Context, string, ...string) ([]byte, []byte, error) { return nil, nil, nil })(context.Background(), "sbx", "secret", "ls")
	side.End(nil)
	_, _ = tr.Run(noop)(context.Background(), "sbx", "create")
	outer.End(nil)

	var got []string
	for _, l := range *lines {
		f := strings.Fields(l)
		var phase, in string
		for _, kv := range f {
			if v, ok := strings.CutPrefix(kv, "phase="); ok {
				phase = v
			}
			if v, ok := strings.CutPrefix(kv, "in="); ok {
				in = v
			}
		}
		got = append(got, phase+"@"+in)
	}
	want := []string{"request@", "sbx:secret:ls@llm_secret_check", "sbx:ls@sandbox_ensure", "sbx:secret:ls@llm_secret_check",
		"llm_secret_check@", "sbx:create@sandbox_ensure", "sandbox_ensure@"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}
