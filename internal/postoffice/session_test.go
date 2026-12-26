package postoffice

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseSessionRecipient(t *testing.T) {
	for _, tc := range []struct {
		in, id string
		ok     bool
	}{
		{"session:task-build-gdoc-sync-tool", "task-build-gdoc-sync-tool", true},
		{"  SESSION: task-a ", "task-a", true},
		{"session:task-Mixed_Case.1", "task-Mixed_Case.1", true},
		{"session:", "", false},
		{"session:.", "", false},
		{"session:..", "", false},
		{"session:a/b", "", false},
		{`session:a\b`, "", false},
		{"session:a b", "", false},
		{"session:a\x00", "", false},
		{"session:" + strings.Repeat("x", MaxSessionID+1), "", false},
		{"task-a", "", false},
		{"operator", "", false},
		{"sessions:x", "", false},
	} {
		id, ok := ParseSessionRecipient(tc.in)
		if id != tc.id || ok != tc.ok {
			t.Errorf("ParseSessionRecipient(%q) = %q, %v; want %q, %v", tc.in, id, ok, tc.id, tc.ok)
		}
	}
	if r := SessionRecipient(" task-a "); r != "session:task-a" {
		t.Errorf("SessionRecipient = %q", r)
	}
	if !IsSessionRecipient("Session:../x") {
		t.Error("IsSessionRecipient should match a malformed id")
	}
	if !errors.Is(ValidSessionID(".."), ErrInvalidSessionID) {
		t.Error("ValidSessionID(..) should wrap ErrInvalidSessionID")
	}
}

func TestNormalizeSessionRecipient(t *testing.T) {
	for in, want := range map[string]string{
		"session:task-a":       "session:task-a",
		" Session:Task-Mixed ": "session:Task-Mixed",
		"SESSION: task-a":      "session:task-a",
		"Step-Up":              "step-up",
		"":                     RecipientOperator,
	} {
		if got := NormalizeRecipient(in); got != want {
			t.Errorf("NormalizeRecipient(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionPromptMessage(t *testing.T) {
	now := time.Now()
	from := Sender{Agent: AgentWolf, Sandbox: "wm-p-wolf"}
	m, err := NewMessage(Draft{Kind: SessionPromptKind, From: from, Recipient: "session:task-a", Body: "continue"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := m.ToSession(); !ok || id != "task-a" {
		t.Errorf("ToSession = %q, %v", id, ok)
	}
	if got := m.ExpiresAt.Sub(m.CreatedAt); got != DefaultSessionPromptExpiry {
		t.Errorf("expiry = %s", got)
	}
	for o, want := range map[Outcome]bool{
		OutcomeDelivered: true, OutcomeRejected: true, OutcomeCancelled: true, OutcomeExpired: true,
		OutcomeAnswered: false, OutcomeDismissed: false,
	} {
		if m.Allows(o) != want {
			t.Errorf("session prompt Allows(%s) = %v", o, !want)
		}
	}
	plain, err := NewMessage(Draft{Kind: KindRequest, From: from, Recipient: "operator", Body: "q"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Allows(OutcomeDelivered) || plain.Allows(OutcomeRejected) || !plain.Allows(OutcomeAnswered) {
		t.Error("an ordinary request takes the request outcomes only")
	}

	for name, d := range map[string]Draft{
		"notification": {Kind: KindNotification, From: from, Recipient: "session:task-a", Body: "b"},
		"options":      {Kind: SessionPromptKind, From: from, Recipient: "session:task-a", Body: "b", Options: []string{"x"}},
		"malformed":    {Kind: SessionPromptKind, From: from, Recipient: "session:a/b", Body: "b"},
	} {
		if _, err := NewMessage(d, now); err == nil {
			t.Errorf("%s: NewMessage accepted %+v", name, d)
		}
	}
}

func TestSessionPromptClaims(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMessage(Draft{Kind: SessionPromptKind, From: Sender{Agent: AgentWolf, Sandbox: "w"}, Recipient: "session:task-a", Body: "continue"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(Resolution{ID: m.ID, Outcome: OutcomeAnswered, Response: "x"}); err == nil {
		t.Fatal("answered a session prompt")
	}
	res, err := s.Claim(RejectedResolution(m.ID, " not live "))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeRejected || res.Reason != "not live" || res.Via() != ViaACP {
		t.Fatalf("resolution = %+v", res)
	}
}

func TestMaySendSessionPrompt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sender Sender
		extra  []string
		want   bool
	}{
		{"operator", OperatorSender, nil, true},
		{"wolf", Sender{Agent: AgentWolf, Sandbox: "wm-proj-wolf"}, nil, true},
		{"workingman agent", Sender{Agent: AgentWorkingman, Sandbox: SandboxWorkingmanAgent}, nil, true},
		{"workingman kind elsewhere", Sender{Agent: AgentWorkingman, Sandbox: "other"}, nil, false},
		{"task agent", Sender{Agent: "task", Sandbox: "wm-p-a", Task: "a"}, nil, false},
		{"step-up", Sender{Agent: "step-up", Sandbox: "step-up"}, nil, false},
		{"orch", Sender{Agent: "orch", Sandbox: "review"}, nil, false},
		{"operator lookalike", Sender{Agent: RecipientOperator, Sandbox: "wm-p-a", Task: "a"}, nil, false},
		{"empty", Sender{}, []string{""}, false},
		{"allowed kind", Sender{Agent: "task", Sandbox: "wm-p-a"}, []string{"task"}, true},
		{"allowed sandbox", Sender{Agent: "task", Sandbox: "wm-p-a"}, []string{" wm-p-a "}, true},
		{"other allowed", Sender{Agent: "task", Sandbox: "wm-p-a"}, []string{"planning", "wm-p-b"}, false},
		// A declared kind sends as agent <name> and gets no rights unless the
		// allowlist names it (docs/proposals/agent-extensibility.md K.3).
		{"declared kind", Sender{Agent: "security-review", Sandbox: "wm-p-a-security-review", Task: "a"}, nil, false},
		{"allowed declared kind", Sender{Agent: "security-review", Sandbox: "wm-p-a-security-review"}, []string{"security-review"}, true},
	} {
		if got := MaySendSessionPrompt(tc.sender, tc.extra); got != tc.want {
			t.Errorf("%s: MaySendSessionPrompt = %v, want %v", tc.name, got, tc.want)
		}
	}
}
