package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The schedulable prompt is pinned by testdata/schedulable.golden (go test
// -update rewrites it), stays plain text under 4 KiB, and names both
// recipients.
func TestSchedulablePrompt(t *testing.T) {
	out, err := Schedulable(SchedulableData{Sandbox: "ix-foo", Concierge: "concierge"})
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "schedulable.golden")
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test -update to create it)", err)
	}
	if out != string(want) {
		t.Errorf("schedulable prompt differs from %s (go test -update):\n%s", golden, out)
	}
	if len(out) >= 4<<10 {
		t.Errorf("prompt is %d bytes, want under 4 KiB", len(out))
	}
	for _, want := range []string{
		"recipient `ix-foo`", "recipient `concierge`", "next_message", "timeout_seconds: 0",
		"send_request", "reply", "wait_for_response", "SCHEDULE:", "STOP:", "MCPS:", "REPOS:", "NETWORK:",
		"QUESTION:", "CREATED:", "DECLINED:", "orch concierge",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(out, "{{") || strings.HasPrefix(out, "\n") {
		t.Errorf("prompt is not clean text:\n%s", out)
	}
}
