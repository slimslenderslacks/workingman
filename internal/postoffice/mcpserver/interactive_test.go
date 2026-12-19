package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/session"
)

// concierge registers the concierge's gateway (sandbox sandbox-concierge,
// minted with post-office) and its live concierge session, and returns the
// gateway id.
func (e *env) concierge() string {
	e.t.Helper()
	if err := e.gateways.Save(mcpgateway.Record{Sandbox: "sandbox-concierge", ID: "gw-concierge", Servers: []string{"post-office"}, CreatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.sessions.Write(session.Session{
		ID: "concierge-1", SandboxName: "sandbox-concierge", Status: session.StatusRunning,
		CreatedAt: time.Now(), Kind: "concierge",
	}); err != nil {
		e.t.Fatal(err)
	}
	return "gw-concierge"
}

// ixGateway saves a gateway record for an ix- sandbox and returns its id.
func (e *env) ixGateway(sandbox string, servers ...string) string {
	e.t.Helper()
	id := "gw-" + sandbox
	if err := e.gateways.Save(mcpgateway.Record{Sandbox: sandbox, ID: id, Servers: servers, CreatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// record writes the daemon's interactive registry with these records, in
// the daemon's format (extra fields included, which post-office ignores).
func (e *env) record(recs ...postoffice.InteractiveRecord) {
	e.t.Helper()
	var list []map[string]any
	for _, r := range recs {
		list = append(list, map[string]any{
			"name": r.Name, "kind": r.Kind, "sandbox": r.Sandbox, "schedulable": r.Schedulable,
			"harness": "default", "model": "default", "cwd": "/w", "mounts": []string{"/w"}, "mcps": nil,
			"started_at": time.Now(), "status": "",
		})
	}
	data, err := json.Marshal(map[string]any{"sessions": list})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(e.registry), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.registry, data, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func ixRecord(sandbox string) postoffice.InteractiveRecord {
	return postoffice.InteractiveRecord{Name: "tab-" + sandbox, Kind: postoffice.InteractiveKindConcierge, Sandbox: sandbox, Schedulable: true}
}

func TestConciergeIsAKnownRecipient(t *testing.T) {
	e := newEnv(t)
	task := e.connect(e.agent("wm-p-a", "a", "post-office"))
	con := e.connect(e.concierge())

	names, _ := toolNames(t, con)
	for _, want := range []string{"next_message", "reply", "list_inbox"} {
		if !slices.Contains(names, want) {
			t.Fatalf("concierge tools = %v, want %s", names, want)
		}
	}
	text, _ := task.call("send_request", map[string]any{"body": "schedule me", "recipient": "Concierge", "wait_seconds": 0})
	wantStatus(t, text, "pending")
	id := field(text, "request_id")

	text, _ = con.call("next_message", map[string]any{"timeout_seconds": 0})
	wantStatus(t, text, "message")
	if field(text, "request_id") != id || field(text, "from_sandbox") != "wm-p-a" {
		t.Fatalf("next_message:\n%s", text)
	}
	text, _ = con.call("reply", map[string]any{"request_id": id, "response": "ok"})
	wantStatus(t, text, "answered")

	// The concierge cannot write to itself.
	text, _ = con.call("send_notification", map[string]any{"subject": "s", "body": "b", "recipient": "concierge"})
	wantStatus(t, text, "rejected")
	if !strings.Contains(field(text, "reason"), "cannot send to yourself") {
		t.Fatalf("self-send: %s", text)
	}
}

func TestInteractiveRecipientChecks(t *testing.T) {
	e := newEnv(t)
	con := e.connect(e.concierge())
	e.ixGateway("ix-ok", "post-office")
	e.ixGateway("ix-nopo", "github")
	e.ixGateway("ix-unrecorded", "post-office")
	e.ixGateway("ix-session", "post-office")
	e.record(ixRecord("ix-ok"), ixRecord("ix-nopo"),
		postoffice.InteractiveRecord{Name: "s", Kind: "session", Sandbox: "ix-session"})

	send := func(rcpt string) string {
		text, _ := con.call("send_notification", map[string]any{"subject": "s", "body": "b", "recipient": rcpt})
		return text
	}
	text := send("IX-OK")
	wantStatus(t, text, "sent")
	if m, _ := e.store.Get(field(text, "message_id")); m.Recipient != "ix-ok" {
		t.Fatalf("recipient = %q", m.Recipient)
	}
	for _, tc := range []struct{ rcpt, want string }{
		{"ix-gone", "no sandbox ix-gone: it has no gateway record"},
		{"ix-nopo", "sandbox ix-nopo does not have post-office"},
		{"ix-unrecorded", "sandbox ix-unrecorded is not a concierge sandbox the daemon has recorded"},
		{"ix-session", "sandbox ix-session is not a concierge sandbox the daemon has recorded"},
		{"ix-", "has no name after ix-"},
		{"ix-a_b", "may contain only a-z, 0-9 and -"},
		{"ix-" + strings.Repeat("a", 61), "longer than 63 characters"},
	} {
		text := send(tc.rcpt)
		wantStatus(t, text, "rejected")
		if !strings.Contains(field(text, "reason"), tc.want) {
			t.Fatalf("%s: reason = %q, want %q", tc.rcpt, field(text, "reason"), tc.want)
		}
	}
}

func TestOnlyTheConciergeSendsToInteractive(t *testing.T) {
	e := newEnv(t)
	task := e.connect(e.agent("wm-p-a", "a", "post-office"))
	foo := e.connect(e.ixGateway("ix-foo", "post-office"))
	bar := e.connect(e.ixGateway("ix-bar", "post-office"))
	e.record(ixRecord("ix-foo"), ixRecord("ix-bar"))

	for name, c := range map[string]*client{"task": task, "ix-bar": bar, "ix-foo": foo} {
		text, _ := c.call("send_request", map[string]any{"body": "hi", "recipient": "ix-foo", "wait_seconds": 0})
		wantStatus(t, text, "rejected")
		reason := field(text, "reason")
		if name == "ix-foo" {
			if !strings.Contains(reason, "cannot send to yourself") {
				t.Fatalf("%s: %s", name, reason)
			}
			continue
		}
		if !strings.HasPrefix(reason, "only the concierge may message ix- sandboxes; you are ") {
			t.Fatalf("%s: %s", name, reason)
		}
	}
	if open, _ := e.store.ListOpen(); len(open) != 0 {
		t.Fatalf("rejected sends stored %d messages", len(open))
	}
	// An ix- sandbox may write to the concierge and the operator.
	for _, rcpt := range []string{"concierge", ""} {
		text, _ := foo.call("send_notification", map[string]any{"subject": "s", "body": "b", "recipient": rcpt})
		wantStatus(t, text, "sent")
	}
}

func TestInteractiveCallerRoundTrip(t *testing.T) {
	e := newEnv(t)
	con := e.connect(e.concierge())
	foo := e.connect(e.ixGateway("ix-foo", "post-office"))
	bar := e.connect(e.ixGateway("ix-bar", "post-office"))
	e.record(ixRecord("ix-foo"), ixRecord("ix-bar"))

	names, byName := toolNames(t, foo)
	for _, want := range []string{"next_message", "reply", "list_inbox"} {
		if !slices.Contains(names, want) {
			t.Fatalf("ix- tools = %v, want %s", names, want)
		}
	}
	if !hasProperty(t, byName["send_request"], "in_reply_to") {
		t.Fatal("ix- send_request has no in_reply_to")
	}

	// The ix- agent proposes; the concierge sees who it is.
	text, _ := foo.call("send_request", map[string]any{"body": "PROPOSAL", "recipient": "concierge", "wait_seconds": 0})
	wantStatus(t, text, "pending")
	proposal := field(text, "request_id")
	m, err := e.store.Get(proposal)
	if err != nil {
		t.Fatal(err)
	}
	want := postoffice.Sender{Agent: postoffice.AgentInteractive, Sandbox: "ix-foo"}
	if m.From != want || m.From.Display() != "interactive ix-foo" {
		t.Fatalf("from = %+v (%s)", m.From, m.From.Display())
	}
	text, _ = con.call("next_message", map[string]any{"timeout_seconds": 0})
	if field(text, "request_id") != proposal || field(text, "from") != "interactive ix-foo" {
		t.Fatalf("concierge next_message:\n%s", text)
	}

	// The concierge asks back; ix-foo receives and replies.
	text, _ = con.call("send_request", map[string]any{"body": "QUESTION", "recipient": "ix-foo", "wait_seconds": 0})
	wantStatus(t, text, "pending")
	question := field(text, "request_id")

	// ix-bar sees nothing of ix-foo's mail, neither by tool nor by resource.
	text, _ = bar.call("next_message", map[string]any{"timeout_seconds": 0})
	wantStatus(t, text, "empty")
	text, _ = bar.call("reply", map[string]any{"request_id": question, "response": "x"})
	wantStatus(t, text, "rejected")
	if _, err := bar.cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: ResourceScheme + question}); err == nil {
		t.Fatal("ix-bar read ix-foo's message")
	}

	text, _ = foo.call("next_message", map[string]any{"timeout_seconds": 0})
	wantStatus(t, text, "message")
	if field(text, "request_id") != question || field(text, "from_sandbox") != "sandbox-concierge" {
		t.Fatalf("ix-foo next_message:\n%s", text)
	}
	if text, _ := foo.call("list_inbox", nil); !strings.Contains(text, question) {
		t.Fatalf("list_inbox:\n%s", text)
	}
	if _, err := foo.cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: ResourceScheme + question}); err != nil {
		t.Fatalf("ix-foo reads its message: %v", err)
	}
	text, _ = foo.call("reply", map[string]any{"request_id": question, "response": "ANSWER"})
	wantStatus(t, text, "answered")
	text, _ = con.call("check_response", map[string]any{"request_id": question})
	wantStatus(t, text, "answered")
	if field(text, "via") != "ix-foo" || !strings.HasSuffix(text, "response:\nANSWER") {
		t.Fatalf("concierge sees:\n%s", text)
	}
}

func TestInteractiveCallerIdentity(t *testing.T) {
	e := newEnv(t)
	gw := e.ixGateway("ix-foo", "post-office")
	args := map[string]any{"subject": "s", "body": "b"}

	// No registry record yet: no session, so not identified.
	if _, _, err := e.connect(gw).tryCall(context.Background(), "send_notification", args, nil); err == nil || !strings.Contains(err.Error(), "no live session") {
		t.Fatalf("unrecorded ix- caller: err = %v", err)
	}
	// A record of another kind does not identify it either.
	e.record(postoffice.InteractiveRecord{Name: "s", Kind: "session", Sandbox: "ix-foo"})
	if _, _, err := e.connect(gw).tryCall(context.Background(), "send_notification", args, nil); err == nil || !strings.Contains(err.Error(), "no live session") {
		t.Fatalf("ix- caller with a session record: err = %v", err)
	}
	e.record(ixRecord("ix-foo"))
	text, _ := e.connect(gw).call("send_notification", args)
	wantStatus(t, text, "sent")

	// The capability check still applies.
	nopo := e.ixGateway("ix-nopo", "github")
	e.record(ixRecord("ix-foo"), ixRecord("ix-nopo"))
	if _, _, err := e.connect(nopo).tryCall(context.Background(), "send_notification", args, nil); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("ix- caller without post-office: err = %v", err)
	}
}
