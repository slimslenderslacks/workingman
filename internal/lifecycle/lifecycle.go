// Package lifecycle times how a sandbox session comes up, phase by phase, as
// one grep/awk-friendly daemon.log line per phase (see
// docs/explanation/sandbox-lifecycle-log.md):
//
//	sandbox lifecycle: id=lc-3f9a01c2 kind=concierge sandbox=ix-foo event=phase phase=sandbox_create offset_ms=812 duration_ms=4210 outcome=ok
//
// A Trace is started where the request is picked up (a concierge request, a
// `:session`, a task dispatch) and carried down in the context, so the
// runner, the session setup and the acp-wrapper add their phases to it
// without new parameters. Every method is a no-op on a nil *Trace, so code
// on the path can call From(ctx).Begin(...) whether or not a trace is
// running. Logging never changes what the traced code does.
package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prefix starts every lifecycle line.
const Prefix = "sandbox lifecycle:"

// Events, the event= field.
const (
	EventBegin = "begin" // the request was picked up
	EventPhase = "phase" // one step, timed
	EventCmd   = "cmd"   // one external command (sbx, docker), timed
	EventMark  = "mark"  // a milestone (tab_visible, agent_ready): duration_ms is since the request
	EventEnd   = "end"   // the whole creation: duration_ms is the total
)

// Options configure a Trace. Zero fields get defaults.
type Options struct {
	// ID correlates every line of one creation; default NewID().
	ID string
	// Kind is what is being created (concierge, session, task, planning, …).
	Kind string
	// Sandbox is the sandbox name, when known; see SetSandbox.
	Sandbox string
	// Start is when the request was picked up; default Now().
	Start time.Time
	// Now is the clock; default time.Now.
	Now func() time.Time
	// Logf writes one line; default log.Printf (daemon.log).
	Logf func(format string, args ...any)
}

// Trace is one sandbox creation being timed.
type Trace struct {
	id, kind string
	start    time.Time
	now      func() time.Time
	logf     func(format string, args ...any)

	mu      sync.Mutex
	sandbox string
	cur     string // innermost open phase, the in= of a cmd line
	marks   map[string]bool
	ended   bool
}

// New starts a trace and logs its begin line.
func New(o Options) *Trace {
	t := Resume(o)
	t.line(EventBegin, "request", 0, time.Time{}, nil)
	return t
}

// Resume continues a trace begun elsewhere (another process) under the same
// id and start, without a second begin line.
func Resume(o Options) *Trace {
	if o.ID == "" {
		o.ID = NewID()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logf == nil {
		o.Logf = log.Printf
	}
	if o.Start.IsZero() {
		o.Start = o.Now()
	}
	return &Trace{id: o.ID, kind: o.Kind, sandbox: o.Sandbox, start: o.Start, now: o.Now, logf: o.Logf, marks: map[string]bool{}}
}

// NewID is a fresh correlation id, "lc-" and 8 hex digits.
func NewID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("lc-%08x", uint32(time.Now().UnixNano()))
	}
	return "lc-" + hex.EncodeToString(b[:])
}

// ID is the correlation id, "" for a nil trace.
func (t *Trace) ID() string {
	if t == nil {
		return ""
	}
	return t.id
}

// Started is when the request was picked up.
func (t *Trace) Started() time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.start
}

// SetSandbox names the sandbox once it is known.
func (t *Trace) SetSandbox(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.sandbox = name
	t.mu.Unlock()
}

// Span is an open phase; End logs it.
type Span struct {
	t      *Trace
	name   string
	prev   string
	begun  time.Time
	closed bool
	// concurrent spans run beside other phases and leave t.cur alone.
	concurrent bool
}

// Begin opens a phase. External commands run before its End are logged
// with in=<phase>.
func (t *Trace) Begin(phase string) *Span {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	prev := t.cur
	t.cur = phase
	t.mu.Unlock()
	return &Span{t: t, name: phase, prev: prev, begun: t.now()}
}

// BeginConcurrent opens a phase that runs beside others (in a goroutine).
// It does not become the in= of commands run through the trace; commands
// run through its own Run or Output are logged with in=<phase>.
func (t *Trace) BeginConcurrent(phase string) *Span {
	if t == nil {
		return nil
	}
	return &Span{t: t, name: phase, begun: t.now(), concurrent: true}
}

// End logs the phase with err's outcome. Only the first End counts.
func (s *Span) End(err error) {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	t := s.t
	if !s.concurrent {
		t.mu.Lock()
		if t.cur == s.name {
			t.cur = s.prev
		}
		t.mu.Unlock()
	}
	t.line(EventPhase, s.name, t.now().Sub(s.begun), s.begun, err)
}

// Run is Trace.Run with the commands logged in=<this phase>, for a
// concurrent span. A nil span returns run as is.
func (s *Span) Run(run RunFunc) RunFunc {
	if s == nil || run == nil {
		return run
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		begun := s.t.now()
		out, err := run(ctx, name, args...)
		s.t.cmdIn(s.name, name, args, begun, err)
		return out, err
	}
}

// Output is Span.Run for an OutputFunc.
func (s *Span) Output(run OutputFunc) OutputFunc {
	if s == nil || run == nil {
		return run
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		begun := s.t.now()
		out, serr, err := run(ctx, name, args...)
		s.t.cmdIn(s.name, name, args, begun, err)
		return out, serr, err
	}
}

// Phase times fn as one phase and returns its error.
func (t *Trace) Phase(phase string, fn func() error) error {
	s := t.Begin(phase)
	err := fn()
	s.End(err)
	return err
}

// Mark logs a milestone once, its duration_ms the time since the request.
func (t *Trace) Mark(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	seen := t.marks[name]
	t.marks[name] = true
	t.mu.Unlock()
	if !seen {
		t.line(EventMark, name, t.now().Sub(t.start), time.Time{}, nil)
	}
}

// End logs the total, once, with err's outcome.
func (t *Trace) End(err error) {
	if t == nil {
		return
	}
	t.mu.Lock()
	ended := t.ended
	t.ended = true
	t.mu.Unlock()
	if !ended {
		t.line(EventEnd, "total", t.now().Sub(t.start), time.Time{}, err)
	}
}

// RunFunc is the shape of the command seams (sbx.RunFunc, gitsign.RunFunc,
// acpwrapper's commandFunc): combined output.
type RunFunc = func(ctx context.Context, name string, args ...string) ([]byte, error)

// OutputFunc is the shape of sbx.OutputFunc: stdout and stderr apart.
type OutputFunc = func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// Run wraps run so every command it runs is logged as a cmd line. A nil
// trace returns run as is.
func (t *Trace) Run(run RunFunc) RunFunc {
	if t == nil || run == nil {
		return run
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		begun := t.now()
		out, err := run(ctx, name, args...)
		t.cmd(name, args, begun, err)
		return out, err
	}
}

// Output is Run for an OutputFunc.
func (t *Trace) Output(run OutputFunc) OutputFunc {
	if t == nil || run == nil {
		return run
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		begun := t.now()
		out, serr, err := run(ctx, name, args...)
		t.cmd(name, args, begun, err)
		return out, serr, err
	}
}

// Command times one command run outside a seam (exec.Cmd.Start, say).
func (t *Trace) Command(name string, args []string, begun time.Time, err error) {
	if t == nil {
		return
	}
	t.cmd(name, args, begun, err)
}

func (t *Trace) cmd(name string, args []string, begun time.Time, err error) {
	t.mu.Lock()
	in := t.cur
	t.mu.Unlock()
	t.cmdIn(in, name, args, begun, err)
}

func (t *Trace) cmdIn(in, name string, args []string, begun time.Time, err error) {
	extra := []string{"in", orDash(in)}
	t.line(EventCmd, CommandName(name, args), t.now().Sub(begun), begun, err, extra...)
}

// CommandName is a command's name for the log: the program's base name and
// its subcommand words, colon-joined (sbx:create, sbx:policy:allow,
// sbx:secret:ls, docker:inspect). Flags, sandbox names, paths and every other
// argument are left out, so no -e value or secret ever reaches the log.
func CommandName(name string, args []string) string {
	parts := []string{filepath.Base(name)}
	want := 1
	if len(args) > 0 {
		switch args[0] {
		case "policy", "secret", "template", "ports":
			want = 2
		}
	}
	for _, a := range args {
		if len(parts) > want || !isWord(a) {
			break
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, ":")
}

var wordRE = regexp.MustCompile(`^[a-z][a-z-]*$`)

func isWord(s string) bool { return wordRE.MatchString(s) }

// line writes one lifecycle line: the fixed fields, then extra key/values,
// then the outcome, the error (quoted, last) if any.
func (t *Trace) line(event, phase string, d time.Duration, begun time.Time, err error, extra ...string) {
	t.mu.Lock()
	sandbox := t.sandbox
	t.mu.Unlock()
	var b strings.Builder
	b.WriteString(Prefix)
	kv := func(k, v string) { b.WriteString(" " + k + "=" + v) }
	kv("id", t.id)
	kv("kind", orDash(t.kind))
	kv("sandbox", orDash(sandbox))
	kv("event", event)
	kv("phase", phase)
	if !begun.IsZero() {
		kv("offset_ms", ms(begun.Sub(t.start)))
	}
	if event != EventBegin {
		kv("duration_ms", ms(d))
	} else {
		kv("start", t.start.UTC().Format(time.RFC3339Nano))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		kv(extra[i], extra[i+1])
	}
	switch {
	case event == EventBegin || event == EventMark:
	case err != nil:
		kv("outcome", "error")
		kv("error", strconv.Quote(Scrub(err.Error())))
	default:
		kv("outcome", "ok")
	}
	t.logf("%s", b.String())
}

func ms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

func orDash(s string) string {
	s = strings.Join(strings.Fields(s), "_")
	if s == "" {
		return "-"
	}
	return s
}

// maxError caps the logged error text.
const maxError = 200

var secretREs = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(authorization\s*[=:]\s*(?:(?:bearer|basic)\s+)?)\S+`),
	regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api[_-]?key)\s*[=:]\s*)\S+`),
	regexp.MustCompile(`(?i)(bearer\s+)\S+`),
}

// Scrub shortens an error for the log and masks anything that looks like a
// credential (token=…, Authorization: …, Bearer …).
func Scrub(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for _, re := range secretREs {
		s = re.ReplaceAllString(s, "${1}REDACTED")
	}
	if len(s) > maxError {
		s = s[:maxError] + "…"
	}
	return s
}

type ctxKey struct{}

// With returns ctx carrying t. A nil ctx (some tests' daemons) is returned
// as is: it can carry nothing.
func With(ctx context.Context, t *Trace) context.Context {
	if t == nil || ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, t)
}

// From is the trace ctx carries, nil when none.
func From(ctx context.Context) *Trace {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(ctxKey{}).(*Trace)
	return t
}
