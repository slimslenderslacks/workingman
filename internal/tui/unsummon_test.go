package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeUnsummoner struct {
	fakeInteractive
	calls []string
	err   error
}

func (f *fakeUnsummoner) UnsummonAgent(_ context.Context, who string) error {
	f.calls = append(f.calls, who)
	return f.err
}

func unsummonModel(t *testing.T, un *fakeUnsummoner) model {
	t.Helper()
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.width, m.height = 140, 40
	m.interactive = un
	m.sessions = []SessionView{
		{ID: "k-concierge", AgentName: "concierge", TabName: "sandbox-concierge", Status: "running", SandboxName: "sandbox-concierge"},
		{ID: "k-task", AgentName: "task", TabName: "task-1", Status: "running", SandboxName: "task-1"},
		{ID: "k-wm", AgentName: "workingman", TabName: "wm", Status: "running", SandboxName: "wm"},
	}
	m.acp.upsert("sandbox-concierge", "concierge")
	m.acp.upsert("task-1", "task")
	m.acp.upsert("wm", "workingman")
	m.showACP = true
	m.acp.selectID("sandbox-concierge")
	return m
}

func TestUnsummonConfirmThenKill(t *testing.T) {
	un := &fakeUnsummoner{}
	m := unsummonModel(t, un)
	m, cmd := press(t, m, "u")
	if cmd != nil || m.unsummonID != "sandbox-concierge" {
		t.Fatalf("u: id = %q, cmd = %v, err = %q", m.unsummonID, cmd, m.acpInputErr)
	}
	if !strings.Contains(m.View(), "Un-summon concierge") {
		t.Errorf("no confirmation in view:\n%s", m.View())
	}
	// A stray key neither confirms nor cancels.
	m, cmd = press(t, m, "x")
	if cmd != nil || m.unsummonID == "" || len(un.calls) != 0 {
		t.Fatal("stray key acted on the confirmation")
	}
	m, cmd = press(t, m, "y")
	if cmd == nil || m.unsummonID != "" {
		t.Fatalf("y: cmd = %v, id = %q", cmd, m.unsummonID)
	}
	msg := cmd().(agentUnsummonedMsg)
	if len(un.calls) != 1 || un.calls[0] != "sandbox-concierge" || msg.err != nil {
		t.Fatalf("calls = %v, msg = %+v", un.calls, msg)
	}
	next, _ := m.Update(msg)
	m = next.(model)
	if _, ok := m.acp.selected(); !ok || m.acp.indexOf("sandbox-concierge") >= 0 {
		t.Error("concierge tab still open")
	}
	for _, v := range m.sessions {
		if v.TabName == "sandbox-concierge" {
			t.Error("concierge row still listed")
		}
	}
}

func TestUnsummonCancel(t *testing.T) {
	un := &fakeUnsummoner{}
	m := unsummonModel(t, un)
	m, _ = press(t, m, "u")
	m, cmd := press(t, m, "n")
	if cmd != nil || m.unsummonID != "" || len(un.calls) != 0 {
		t.Fatal("n did not cancel")
	}
}

func TestUnsummonRefusesNonHelpers(t *testing.T) {
	un := &fakeUnsummoner{}
	m := unsummonModel(t, un)
	for _, id := range []string{"task-1", "wm"} {
		m.acp.selectID(id)
		m2, _ := press(t, m, "u")
		if m2.unsummonID != "" || m2.acpInputErr == "" {
			t.Errorf("%s: id = %q, err = %q", id, m2.unsummonID, m2.acpInputErr)
		}
	}
}

func TestUnsummonUnavailableAndFailure(t *testing.T) {
	m := unsummonModel(t, &fakeUnsummoner{})
	m.interactive = &fakeInteractive{}
	m, _ = press(t, m, "u")
	if m.unsummonID != "" || !strings.Contains(m.acpInputErr, "unavailable") {
		t.Errorf("err = %q", m.acpInputErr)
	}

	m = unsummonModel(t, &fakeUnsummoner{err: errors.New("boom")})
	m, _ = press(t, m, "u")
	m, cmd := press(t, m, "y")
	next, _ := m.Update(cmd())
	m = next.(model)
	if m.acp.indexOf("sandbox-concierge") < 0 || !strings.Contains(m.acpInputErr, "boom") {
		t.Errorf("failed un-summon removed the tab or hid the error: %q", m.acpInputErr)
	}
}
