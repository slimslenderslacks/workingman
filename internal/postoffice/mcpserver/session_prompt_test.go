package mcpserver

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/session"
)

// kindAgent registers a gateway for sandbox with a running session of the
// given agent kind, and returns the gateway id.
func (e *env) kindAgent(sandbox, kind string) string {
	e.t.Helper()
	id := "gw-" + sandbox
	if err := e.gateways.Save(mcpgateway.Record{Sandbox: sandbox, ID: id, Servers: []string{"post-office"}, CreatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.sessions.Write(session.Session{
		ID: kind + "-" + sandbox, SandboxName: sandbox, Status: session.StatusRunning,
		CreatedAt: time.Now(), Kind: kind, ProjectPath: filepath.Join(filepath.Dir(e.tasks), "project.yaml"),
	}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestSessionPromptAllowedSenders(t *testing.T) {
	e := newEnv(t)
	for name, gw := range map[string]string{
		"wolf":       e.kindAgent("wm-p-wolf", "wolf"),
		"workingman": e.workingmanAgent(),
	} {
		t.Run(name, func(t *testing.T) {
			c := e.connect(gw)
			text, _ := c.call("prompt_session", map[string]any{
				"session_id": "task-build-gdoc-sync-tool", "text": "Please continue.", "wait_seconds": 0,
			})
			wantStatus(t, text, "pending")
			m, err := e.store.Get(field(text, "request_id"))
			if err != nil {
				t.Fatal(err)
			}
			if m.Recipient != "session:task-build-gdoc-sync-tool" || m.Kind != postoffice.SessionPromptKind || m.InReplyTo != "" {
				t.Fatalf("message = %+v", m)
			}
			if got := m.ExpiresAt.Sub(m.CreatedAt); got != postoffice.DefaultSessionPromptExpiry {
				t.Errorf("expiry = %s", got)
			}
		})
	}
}

func TestSessionPromptViaSendRequest(t *testing.T) {
	e := newEnv(t)
	c := e.connect(e.kindAgent("wm-p-wolf", "wolf"))
	text, _ := c.call("send_request", map[string]any{
		"recipient": "Session:task-Mixed-Case", "body": "continue", "wait_seconds": 0,
	})
	wantStatus(t, text, "pending")
	m, err := e.store.Get(field(text, "request_id"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Recipient != "session:task-Mixed-Case" {
		t.Fatalf("recipient = %q, want the id kept intact", m.Recipient)
	}
}

func TestSessionPromptOutcomes(t *testing.T) {
	e := newEnv(t)
	c := e.connect(e.kindAgent("wm-p-wolf", "wolf"))

	text, _ := c.call("prompt_session", map[string]any{"session_id": "task-a", "text": "continue", "wait_seconds": 0})
	id := field(text, "request_id")
	if _, err := e.store.Claim(postoffice.DeliveredResolution(id)); err != nil {
		t.Fatal(err)
	}
	text, _ = c.call("wait_for_response", map[string]any{"request_id": id, "timeout_seconds": 2})
	wantStatus(t, text, "delivered")
	if field(text, "delivered_at") == "" {
		t.Errorf("no delivered_at:\n%s", text)
	}

	text, _ = c.call("prompt_session", map[string]any{"session_id": "task-b", "text": "continue", "wait_seconds": 0})
	id = field(text, "request_id")
	if _, err := e.store.Claim(postoffice.RejectedResolution(id, "session task-b is not live")); err != nil {
		t.Fatal(err)
	}
	text, _ = c.call("wait_for_response", map[string]any{"request_id": id, "timeout_seconds": 2})
	wantStatus(t, text, "rejected")
	if field(text, "reason") != "session task-b is not live" || field(text, "request_id") != id {
		t.Errorf("rejected result:\n%s", text)
	}

	// Nobody answers a session prompt.
	text, _ = c.call("prompt_session", map[string]any{"session_id": "task-c", "text": "continue", "wait_seconds": 0})
	if _, err := e.store.Claim(postoffice.Resolution{ID: field(text, "request_id"), Outcome: postoffice.OutcomeAnswered, Response: "x"}); err == nil {
		t.Error("answered a session prompt")
	}
}

func TestSessionPromptRejections(t *testing.T) {
	e := newEnv(t)
	task := e.connect(e.agent("wm-p-a", "a", "post-office"))
	stepUp := e.connect(e.stepUp())
	wolf := e.connect(e.kindAgent("wm-p-wolf", "wolf"))

	for _, tc := range []struct {
		name   string
		c      *client
		tool   string
		args   map[string]any
		reason string
	}{
		{"task agent", task, "prompt_session", map[string]any{"session_id": "task-b", "text": "hi"}, "only the operator, the wolf and the workingman agent"},
		{"task agent via send_request", task, "send_request", map[string]any{"recipient": "session:task-b", "body": "hi"}, "only the operator"},
		{"step-up", stepUp, "prompt_session", map[string]any{"session_id": "task-b", "text": "hi"}, "only the operator"},
		{"notification", wolf, "send_notification", map[string]any{"recipient": "session:task-b", "subject": "s", "body": "hi"}, "not send_notification"},
		{"malformed recipient", wolf, "send_request", map[string]any{"recipient": "session:../x", "body": "hi"}, "malformed session recipient"},
		{"empty recipient id", wolf, "send_request", map[string]any{"recipient": "session:", "body": "hi"}, "malformed session recipient"},
		{"malformed session_id", wolf, "prompt_session", map[string]any{"session_id": "a/b", "text": "hi"}, "single path segment"},
		{"whitespace session_id", wolf, "prompt_session", map[string]any{"session_id": "a b", "text": "hi"}, "whitespace"},
		{"own session", wolf, "prompt_session", map[string]any{"session_id": "wolf-wm-p-wolf", "text": "hi"}, "your own session"},
		{"options", wolf, "send_request", map[string]any{"recipient": "session:task-b", "body": "hi", "options": []string{"a"}}, "no options"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, _ := tc.c.call(tc.tool, tc.args)
			wantStatus(t, text, "rejected")
			if !strings.Contains(field(text, "reason"), tc.reason) {
				t.Fatalf("reason %q, want it to mention %q", field(text, "reason"), tc.reason)
			}
		})
	}
	open, err := e.store.ListOpen()
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("rejected sends stored %d messages", len(open))
	}
}

func TestSessionPromptExplicitlyAllowedSender(t *testing.T) {
	for name, extra := range map[string]string{"by kind": "task", "by sandbox": "wm-p-a"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(c *Config) { c.SessionPromptSenders = []string{extra} })
			c := e.connect(e.agent("wm-p-a", "a", "post-office"))
			text, _ := c.call("prompt_session", map[string]any{"session_id": "task-b", "text": "hi", "wait_seconds": 0})
			wantStatus(t, text, "pending")
		})
	}
}

func TestUnknownRecipientMentionsSessionForm(t *testing.T) {
	e := newEnv(t)
	c := e.connect(e.agent("wm-p-a", "a", "post-office"))
	text, _ := c.call("send_notification", map[string]any{"recipient": "nobody", "subject": "s", "body": "b"})
	wantStatus(t, text, "rejected")
	if !strings.Contains(field(text, "reason"), "session:<session-id>") {
		t.Fatalf("reason = %q", field(text, "reason"))
	}
}

func TestPromptSessionListedForAllowedSenders(t *testing.T) {
	e := newEnv(t)
	for gw, want := range map[string]bool{
		e.agent("wm-p-a", "a", "post-office"): false,
		e.stepUp():                            false,
		e.kindAgent("wm-p-wolf", "wolf"):      true,
		e.workingmanAgent():                   true,
	} {
		names, _ := toolNames(t, e.connect(gw))
		if got := slices.Contains(names, "prompt_session"); got != want {
			t.Errorf("%s lists prompt_session = %v, want %v (%v)", gw, got, want, names)
		}
	}
	// A caller post-office cannot identify yet sees every tool.
	names, _ := toolNames(t, e.connect("gw-unknown"))
	if !slices.Contains(names, "prompt_session") {
		t.Errorf("unidentified caller tools = %v", names)
	}
}
