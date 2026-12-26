package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// regLog records a registry's events.
type regLog struct {
	mu     sync.Mutex
	events []string
}

func (l *regLog) log(event string, kv ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event+" "+strings.Join(kv, " "))
}

func (l *regLog) count(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.events {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

func gateFile(name string) string {
	return fmt.Sprintf("name: %s\nshape: task-gate\nprompt: %s\n", name, name)
}

func writeKind(t *testing.T, dir, file, content string) {
	t.Helper()
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Bump the mtime so a same-size rewrite within the clock's resolution
	// still changes the fingerprint.
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mod := st.ModTime().Add(time.Duration(randSeq()%1000+1) * time.Millisecond)
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryLoadsAndParseKind(t *testing.T) {
	dir := t.TempDir()
	writeKind(t, dir, "security-review.yaml", securityReview)
	writeKind(t, dir, "test-coverage.yaml", gateFile("test-coverage"))
	writeKind(t, dir, "README.md", "not a kind")
	var l regLog
	r := NewRegistry(dir, l.log, nil, nil)
	if got := len(r.Profiles()); got != 2 {
		t.Fatalf("profiles = %d, want 2", got)
	}
	p, ok := r.Lookup("security-review")
	if !ok || p.Source != filepath.Join(dir, "security-review.yaml") {
		t.Fatalf("Lookup = %+v, %v", p, ok)
	}
	if err := r.Check("security-review"); err != nil {
		t.Errorf("Check: %v", err)
	}
	if err := r.Check("nope"); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("Check(nope) = %v, want ErrUnknownKind", err)
	}
	if l.count("agent_registry_loaded") != 1 || l.count("agent_registry_invalid") != 0 {
		t.Errorf("events = %v", l.events)
	}

	// ParseKind falls back to the installed registry.
	if _, ok := ParseKind("security-review"); ok {
		t.Fatal("ParseKind found a declared kind with no registry installed")
	}
	UseRegistry(r)
	t.Cleanup(func() { UseRegistry(nil) })
	k, ok := ParseKind("security-review")
	if !ok {
		t.Fatal("ParseKind(security-review) not found")
	}
	if !k.IsDeclared() || k.String() != "security-review" || k.Interactive() || k.Profile().Shape != ShapeTaskGate {
		t.Errorf("kind = %v declared=%v profile=%+v", k, k.IsDeclared(), k.Profile())
	}
	// Stable: the same name is the same Kind, distinct from every other.
	k2, _ := ParseKind("security-review")
	other, _ := ParseKind("test-coverage")
	if k2 != k || other == k {
		t.Errorf("kinds %v %v %v", k, k2, other)
	}
	for _, b := range Kinds() {
		if b.IsDeclared() || b == k {
			t.Errorf("built-in %v reported declared or equal to %v", b, k)
		}
		if back, ok := ParseKind(b.String()); !ok || back != b {
			t.Errorf("ParseKind(%q) = %v, %v", b, back, ok)
		}
	}
	if _, ok := ParseKind(""); ok {
		t.Error("ParseKind(\"\") ok")
	}

	// A removed file: ParseKind no longer yields it, but a Kind already
	// handed out keeps its profile.
	if err := os.Remove(filepath.Join(dir, "security-review.yaml")); err != nil {
		t.Fatal(err)
	}
	r.Refresh()
	if _, ok := ParseKind("security-review"); ok {
		t.Error("ParseKind found a removed kind")
	}
	if k.String() != "security-review" || k.Profile().Shape != ShapeTaskGate {
		t.Errorf("removed kind lost its profile: %+v", k.Profile())
	}
}

func TestRegistryMissingDir(t *testing.T) {
	var l regLog
	r := NewRegistry(filepath.Join(t.TempDir(), "agents"), l.log, nil, nil)
	if len(r.Profiles()) != 0 || l.count("agent_registry_invalid") != 0 {
		t.Errorf("profiles=%v events=%v", r.Profiles(), l.events)
	}
	var nilReg *Registry
	if _, ok := nilReg.Lookup("x"); ok || nilReg.Profiles() != nil {
		t.Error("nil registry has kinds")
	}
	if _, ok := nilReg.Kind("x"); ok {
		t.Error("nil registry Kind ok")
	}
	if err := nilReg.Check("x"); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("nil Check = %v", err)
	}
}

// An edit that breaks a file keeps its last good kind and is audited once;
// Check reports the breakage; fixing it loads the new version.
func TestRegistryLastKnownGood(t *testing.T) {
	dir := t.TempDir()
	writeKind(t, dir, "gate.yaml", gateFile("gate"))
	var l regLog
	r := NewRegistry(dir, l.log, nil, nil)
	if _, ok := r.Lookup("gate"); !ok {
		t.Fatal("gate not loaded")
	}

	writeKind(t, dir, "gate.yaml", gateFile("gate")+"persistent: true\n")
	r.Refresh()
	r.Refresh()
	if p, ok := r.Lookup("gate"); !ok || p.Name != "gate" {
		t.Fatalf("last good lost: %+v %v", p, ok)
	}
	if err := r.Check("gate"); err == nil || !strings.Contains(err.Error(), "--persistent") {
		t.Errorf("Check = %v", err)
	}
	if n := l.count("agent_registry_invalid"); n != 1 {
		t.Errorf("invalid events = %d, want 1: %v", n, l.events)
	}
	if !strings.Contains(strings.Join(l.events, "\n"), "keeping the last good kind") {
		t.Errorf("outcome missing: %v", l.events)
	}

	writeKind(t, dir, "gate.yaml", gateFile("gate")+"timeout: 5m\n")
	r.Refresh()
	if p, _ := r.Lookup("gate"); p.Timeout != 5*time.Minute {
		t.Errorf("fixed file not loaded: %+v", p)
	}
	if err := r.Check("gate"); err != nil {
		t.Errorf("Check after fix: %v", err)
	}

	// A new file that is bad from the start registers nothing.
	writeKind(t, dir, "bad.yaml", gateFile("task"))
	r.Refresh()
	if _, ok := r.Lookup("task"); ok {
		t.Error("a kind shadowing a built-in was registered")
	}
	if !strings.Contains(strings.Join(l.events, "\n"), "not registered") {
		t.Errorf("outcome missing: %v", l.events)
	}
}

// A name declared by two files: the first file by name wins, the second is
// invalid.
func TestRegistryDuplicateName(t *testing.T) {
	dir := t.TempDir()
	writeKind(t, dir, "a.yaml", gateFile("gate")+"timeout: 1m\n")
	writeKind(t, dir, "b.yaml", gateFile("gate")+"timeout: 2m\n")
	var l regLog
	r := NewRegistry(dir, l.log, nil, nil)
	p, ok := r.Lookup("gate")
	if !ok || p.Timeout != time.Minute {
		t.Fatalf("Lookup = %+v %v", p, ok)
	}
	if err := r.Check("gate"); err != nil {
		t.Errorf("Check = %v", err)
	}
	if !strings.Contains(strings.Join(l.events, "\n"), "already declared in "+filepath.Join(dir, "a.yaml")) {
		t.Errorf("events = %v", l.events)
	}
}

// The harness and prompt checks run on load and again after Recheck, so a
// template added after its kind file registers the kind without an edit.
func TestRegistryChecks(t *testing.T) {
	dir := t.TempDir()
	writeKind(t, dir, "gate.yaml", gateFile("gate")+"harness: scanners\n")
	var mu sync.Mutex
	harnesses := map[string]bool{"scanners": true}
	templates := map[string]bool{}
	checkHarness := func(name string) error {
		mu.Lock()
		defer mu.Unlock()
		if !harnesses[name] {
			return errors.New("not in the harness registry")
		}
		return nil
	}
	checkPrompt := func(p Profile) error {
		mu.Lock()
		defer mu.Unlock()
		if !templates[p.Template()] {
			return fmt.Errorf("no template %s.tmpl", p.Template())
		}
		return nil
	}
	var l regLog
	r := &Registry{Dir: dir, Log: l.log, CheckHarness: checkHarness, CheckPrompt: checkPrompt, Recheck: -1}
	if _, ok := r.Lookup("gate"); ok {
		t.Fatal("gate registered without its template")
	}
	if err := r.Check("gate"); err == nil || !strings.Contains(err.Error(), "no template gate.tmpl") {
		t.Errorf("Check = %v", err)
	}
	mu.Lock()
	templates["gate"] = true
	mu.Unlock()
	if _, ok := r.Lookup("gate"); !ok {
		t.Fatal("gate not registered once its template exists")
	}
	mu.Lock()
	delete(harnesses, "scanners")
	mu.Unlock()
	if err := r.Check("gate"); err == nil || !strings.Contains(err.Error(), `harness "scanners"`) {
		t.Errorf("Check after harness removal = %v", err)
	}
	if _, ok := r.Lookup("gate"); !ok {
		t.Error("last good lost when the harness went away")
	}
}

// Without a file change and inside Recheck, an access does not re-run the
// checks.
func TestRegistryRecheckInterval(t *testing.T) {
	dir := t.TempDir()
	writeKind(t, dir, "gate.yaml", gateFile("gate"))
	var mu sync.Mutex
	calls := 0
	r := &Registry{Dir: dir, Recheck: time.Hour, CheckPrompt: func(Profile) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}}
	for range 5 {
		r.Lookup("gate")
	}
	if calls != 1 {
		t.Errorf("checks = %d, want 1", calls)
	}
	writeKind(t, dir, "gate.yaml", gateFile("gate")+"timeout: 1m\n")
	r.Lookup("gate")
	if calls != 2 {
		t.Errorf("checks after an edit = %d, want 2", calls)
	}
}
