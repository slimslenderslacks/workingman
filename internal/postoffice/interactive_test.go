package postoffice

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInteractiveRegistryPath(t *testing.T) {
	if got := InteractiveRegistryPath("/h/.workingman/sessions/"); got != "/h/.workingman/state/interactive-sessions.json" {
		t.Fatalf("path = %q", got)
	}
}

func TestReadInteractiveRegistry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "interactive-sessions.json")
	if recs, err := ReadInteractiveRegistry(path); err != nil || recs != nil {
		t.Fatalf("missing file: %v, %v", recs, err)
	}
	data := `{"sessions": [
  {"name": "a", "kind": "session", "sandbox": "ix-foo", "harness": "default", "mounts": ["/w"]},
  {"name": "b", "kind": "concierge", "sandbox": "ix-foo", "schedulable": true, "started_at": "2026-12-18T00:00:00Z"}
]}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := FindInteractive(path, "ix-foo")
	if err != nil || !ok || rec.Name != "b" || !rec.Schedulable {
		t.Fatalf("FindInteractive = %+v, %v, %v", rec, ok, err)
	}
	if _, ok, _ := FindInteractive(path, "ix-bar"); ok {
		t.Fatal("found ix-bar")
	}
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadInteractiveRegistry(path); err == nil {
		t.Fatal("corrupt registry read without error")
	}
}

func TestValidInteractiveName(t *testing.T) {
	for _, ok := range []string{"ix-a", "ix-foo-2", "ix-" + strings.Repeat("a", 60)} {
		if err := ValidInteractiveName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "foo", "ix-", "ix-Foo", "ix-a.b", "ix-" + strings.Repeat("a", 61)} {
		if ValidInteractiveName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestInteractiveSenderDisplay(t *testing.T) {
	if got := (Sender{Agent: AgentInteractive, Sandbox: "ix-foo"}).Display(); got != "interactive ix-foo" {
		t.Fatalf("display = %q", got)
	}
}
