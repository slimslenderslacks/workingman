package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeManager is an InteractiveLauncher that is also an InteractiveManager.
type fakeManager struct {
	fakeInteractive
	restarts, deletes []string
	restartTarget     string
	restartErr        error
	deleteErr         error
}

func (f *fakeManager) RestartSession(_ context.Context, name string) (string, error) {
	f.restarts = append(f.restarts, name)
	return f.restartTarget, f.restartErr
}

func (f *fakeManager) DeleteSession(_ context.Context, name string) error {
	f.deletes = append(f.deletes, name)
	return f.deleteErr
}

func managedModel(t *testing.T, mgr *fakeManager, status string) model {
	t.Helper()
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.width, m.height = 140, 40
	m.interactive = mgr
	m.sessions = []SessionView{
		{ID: "interactive:ix-other", AgentName: "interactive", TabName: "ix-other", Status: "running", SandboxName: "ix-other", Terminal: true},
		terminalView(status),
	}
	m.sessSel = "interactive:ix-demo"
	return focusSessionsPane(t, m)
}

func press(t *testing.T, m model, key string) (model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
	return next.(model), cmd
}

func TestRestartExitedAgent(t *testing.T) {
	mgr := &fakeManager{restartTarget: "ix-demo"}
	m := managedModel(t, mgr, "exited")
	m, cmd := press(t, m, "r")
	if cmd == nil {
		t.Fatalf("no restart command; status = %q", m.statusMsg)
	}
	msg, ok := cmd().(interactiveLaunchedMsg)
	if !ok || msg.target != "ix-demo" || msg.err != nil {
		t.Fatalf("msg = %+v", msg)
	}
	if len(mgr.restarts) != 1 || mgr.restarts[0] != "ix-demo" {
		t.Errorf("restarts = %v", mgr.restarts)
	}
	next, _ := m.Update(msg)
	if got := next.(model).statusMsg; !strings.Contains(got, "opened") || !strings.Contains(got, "ix-demo") {
		t.Errorf("status = %q", got)
	}
}

func TestRestartReportsErrorsAndAlreadyOpen(t *testing.T) {
	mgr := &fakeManager{restartErr: errors.New("sandbox gone")}
	m := managedModel(t, mgr, "exited")
	_, cmd := press(t, m, "r")
	next, _ := m.Update(cmd())
	if got := next.(model).statusMsg; !strings.Contains(got, "sandbox gone") {
		t.Errorf("status = %q", got)
	}

	mgr.restartErr = &terminal.AlreadyOpenError{Title: "ix-demo"}
	_, cmd = press(t, m, "r")
	next, _ = m.Update(cmd())
	if got := next.(model).statusMsg; !strings.Contains(got, "already open") {
		t.Errorf("status = %q", got)
	}
}

func TestRestartAndDeleteRefusedUnlessExitedAgent(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(m *model)
		want string
	}{
		{"running", func(m *model) { m.sessions[1].Status = "running" }, "still running"},
		{"acp session", func(m *model) { m.sessions[1].Terminal = false }, "only interactive agents"},
		{"no selection", func(m *model) { m.sessSel = "" }, "no agent selected"},
		{"wrong pane", func(m *model) { m.focus = paneProjects }, "focus the agents pane"},
	} {
		for _, key := range []string{"r", "d"} {
			t.Run(tc.name+"/"+key, func(t *testing.T) {
				mgr := &fakeManager{}
				m := managedModel(t, mgr, "exited")
				tc.mod(&m)
				m, cmd := press(t, m, key)
				if cmd != nil || m.mode != modeNormal || len(mgr.restarts)+len(mgr.deletes) != 0 {
					t.Errorf("acted: cmd=%v mode=%v mgr=%+v", cmd != nil, m.mode, mgr)
				}
				if tc.name != "wrong pane" && !strings.Contains(m.statusMsg, tc.want) {
					t.Errorf("status = %q, want %q", m.statusMsg, tc.want)
				}
			})
		}
	}
}

func TestManageKeysUnavailableWithoutManager(t *testing.T) {
	m := managedModel(t, &fakeManager{}, "exited")
	m.interactive = &fakeInteractive{}
	for _, key := range []string{"r", "d"} {
		m2, cmd := press(t, m, key)
		if cmd != nil || m2.mode != modeNormal || !strings.Contains(m2.statusMsg, "unavailable") {
			t.Errorf("%s: cmd=%v mode=%v status=%q", key, cmd != nil, m2.mode, m2.statusMsg)
		}
	}
}

func TestDeleteNeedsConfirmation(t *testing.T) {
	mgr := &fakeManager{}
	m := managedModel(t, mgr, "exited")
	m, cmd := press(t, m, "d")
	if m.mode != modeConfirmDeleteAgent || cmd != nil || len(mgr.deletes) != 0 {
		t.Fatalf("mode = %v, cmd = %v, deletes = %v; want a confirmation and no delete yet", m.mode, cmd != nil, mgr.deletes)
	}
	view := m.View()
	for _, want := range []string{"Delete agent", "ix-demo", "sbx rm", "y: delete", "esc: cancel"} {
		if !strings.Contains(view, want) {
			t.Errorf("modal lacks %q:\n%s", want, view)
		}
	}

	// Stray keys do nothing.
	m, cmd = press(t, m, "x")
	if m.mode != modeConfirmDeleteAgent || cmd != nil {
		t.Fatalf("stray key left the modal: mode %v", m.mode)
	}

	// Cancel.
	for _, key := range []tea.KeyMsg{{Type: tea.KeyEsc}, {Type: tea.KeyRunes, Runes: []rune("n")}} {
		next, cmd := m.Update(key)
		if got := next.(model); got.mode != modeNormal || cmd != nil || len(mgr.deletes) != 0 {
			t.Errorf("%v: mode %v, deletes %v", key, got.mode, mgr.deletes)
		}
	}

	// Confirm.
	m, cmd = press(t, m, "y")
	if m.mode != modeNormal || cmd == nil {
		t.Fatalf("after y: mode %v, cmd nil %v", m.mode, cmd == nil)
	}
	done, ok := cmd().(interactiveDeletedMsg)
	if !ok || done.name != "ix-demo" || done.err != nil || len(mgr.deletes) != 1 || mgr.deletes[0] != "ix-demo" {
		t.Fatalf("done = %+v, deletes = %v", done, mgr.deletes)
	}
	next, _ := m.Update(done)
	got := next.(model)
	if len(got.sessions) != 1 || got.sessions[0].TabName != "ix-other" || got.sessSel != "interactive:ix-other" {
		t.Errorf("sessions = %+v, sel = %q", got.sessions, got.sessSel)
	}
	if !strings.Contains(got.statusMsg, "deleted ix-demo") {
		t.Errorf("status = %q", got.statusMsg)
	}
}

func TestDeleteFailureKeepsRow(t *testing.T) {
	m := managedModel(t, &fakeManager{}, "exited")
	next, _ := m.Update(interactiveDeletedMsg{name: "ix-demo", err: errors.New("sbx rm: boom")})
	got := next.(model)
	if len(got.sessions) != 2 || !strings.Contains(got.statusMsg, "boom") {
		t.Errorf("sessions = %d, status = %q", len(got.sessions), got.statusMsg)
	}
}

func TestFooterHintsManageKeysOnlyForExitedAgent(t *testing.T) {
	m := managedModel(t, &fakeManager{}, "exited")
	if got := m.renderFooter(); !strings.Contains(got, "r: restart") || !strings.Contains(got, "d: delete") {
		t.Errorf("footer lacks the manage keys: %q", got)
	}
	m = managedModel(t, &fakeManager{}, "running")
	if got := m.renderFooter(); strings.Contains(got, "r: restart") {
		t.Errorf("footer offers restart for a running agent: %q", got)
	}
}
