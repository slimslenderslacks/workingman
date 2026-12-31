package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeInteractive records the calls the model makes and returns canned results.
type fakeInteractive struct {
	sessionCalls []string
	orchCalls    []string
	intakeCalls  []string
	wsCalls      []string
	wtCalls      []string
	tsCalls      []string
	target       string
	err          error
}

func (f *fakeInteractive) OpenSession(_ context.Context, projectPath string) (string, error) {
	f.sessionCalls = append(f.sessionCalls, projectPath)
	return f.target, f.err
}

func (f *fakeInteractive) OpenOrchDir(_ context.Context, projectPath string) (string, error) {
	f.orchCalls = append(f.orchCalls, projectPath)
	return f.target, f.err
}

func (f *fakeInteractive) OpenIntake(_ context.Context, projectPath string) (string, error) {
	f.intakeCalls = append(f.intakeCalls, projectPath)
	return f.target, f.err
}

func (f *fakeInteractive) OpenWorkspaceDir(_ context.Context, projectPath string) (string, error) {
	f.wsCalls = append(f.wsCalls, projectPath)
	return f.target, f.err
}

func (f *fakeInteractive) OpenTaskSession(_ context.Context, projectPath, taskPath string) (string, error) {
	f.tsCalls = append(f.tsCalls, projectPath+"|"+taskPath)
	return f.target, f.err
}

func (f *fakeInteractive) OpenTaskWorktreeDir(_ context.Context, projectPath, taskPath string) (string, error) {
	f.wtCalls = append(f.wtCalls, projectPath+"|"+taskPath)
	return f.target, f.err
}

// dirCommandCase drives `:orch` / `:workspace`, which differ only in the
// launcher method they reach.
func dirCommandCases(f *fakeInteractive) map[string]*[]string {
	return map[string]*[]string{"orch": &f.orchCalls, "workspace": &f.wsCalls, "intake": &f.intakeCalls}
}

// runDirCommand picks :orch / :workspace from the `:` menu by highlight + enter.
func runDirCommand(t *testing.T, m model, key string) (model, tea.Cmd) {
	t.Helper()
	return runProjectCommand(t, m, key)
}

func TestOrchAndWorkspaceCommandsLaunch(t *testing.T) {
	for _, key := range []string{"orch", "workspace"} {
		t.Run(key, func(t *testing.T) {
			fake := &fakeInteractive{target: key + "-widget"}
			m, projPath := selectProject(t, t.TempDir(), "widget")
			m.interactive = fake
			m, cmd := runDirCommand(t, m, key)
			if m.mode != modeNormal || cmd == nil {
				t.Fatalf("mode = %v, cmd nil = %v; want launch command", m.mode, cmd == nil)
			}
			launched, ok := cmd().(interactiveLaunchedMsg)
			if !ok || launched.kind != key || launched.target != key+"-widget" {
				t.Fatalf("launched = %+v", launched)
			}
			calls := *dirCommandCases(fake)[key]
			if len(calls) != 1 || calls[0] != projPath {
				t.Errorf("calls = %v, want [%q]", calls, projPath)
			}
			if len(fake.sessionCalls) != 0 {
				t.Errorf("unexpected session calls")
			}
			next, _ := m.handleInteractiveLaunched(launched)
			if got := next.(model).statusMsg; !strings.Contains(got, "new tab") || !strings.Contains(got, key) {
				t.Errorf("statusMsg = %q", got)
			}
		})
	}
}

func TestOrchAndWorkspaceCommandsNoSelection(t *testing.T) {
	for _, key := range []string{"orch", "workspace"} {
		t.Run(key, func(t *testing.T) {
			fake := &fakeInteractive{}
			m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
			m.interactive = fake
			m = focusProjectsPane(t, m)
			m, cmd := runDirCommand(t, m, key)
			if cmd != nil || !strings.Contains(m.statusMsg, "no work stream") {
				t.Errorf("cmd nil = %v, statusMsg = %q", cmd == nil, m.statusMsg)
			}
			if len(*dirCommandCases(fake)[key]) != 0 {
				t.Errorf("launcher must not be called")
			}
		})
	}
}

func TestOrchAndWorkspaceCommandsMissingDir(t *testing.T) {
	for _, key := range []string{"orch", "workspace"} {
		t.Run(key, func(t *testing.T) {
			fake := &fakeInteractive{err: errors.New(key + " directory /nope does not exist")}
			m, _ := selectProject(t, t.TempDir(), "widget")
			m.interactive = fake
			m, cmd := runDirCommand(t, m, key)
			if cmd == nil {
				t.Fatal("expected launch command")
			}
			next, _ := m.handleInteractiveLaunched(cmd().(interactiveLaunchedMsg))
			got := next.(model).statusMsg
			if !strings.Contains(got, "open "+key+":") || !strings.Contains(got, "does not exist") {
				t.Errorf("statusMsg = %q, want the missing-directory error", got)
			}
		})
	}
}

// :dir was removed (it duplicated :workspace); it is now just an unknown
// command and must not reach the launcher.
func TestDirCommandIsUnknown(t *testing.T) {
	fake := &fakeInteractive{}
	m, _ := selectProject(t, t.TempDir(), "widget")
	m.interactive = fake
	m = openCommandPicker(t, m)
	next, cmd := m.dispatchProjectCommand("dir")
	m = next.(model)
	if cmd != nil {
		t.Errorf("expected no launch command for :dir")
	}
	if m.statusMsg != "unknown command: dir" {
		t.Errorf("statusMsg = %q, want unknown command", m.statusMsg)
	}
	if len(fake.sessionCalls)+len(fake.orchCalls)+len(fake.wsCalls) != 0 {
		t.Errorf("launcher must not be called for :dir")
	}
	for _, c := range projectCommands {
		if c.key == "dir" {
			t.Errorf("dir must not be listed in the command picker")
		}
	}
}

func TestSessionCommandLaunchesSession(t *testing.T) {
	fake := &fakeInteractive{target: "session-widget"}
	m, projPath := selectProject(t, t.TempDir(), "widget")
	m.interactive = fake

	m, cmd := runProjectCommand(t, m, "session")
	if cmd == nil {
		t.Fatal("expected a launch command, got nil")
	}
	launched := cmd().(interactiveLaunchedMsg)
	if launched.kind != "session" || launched.target != "session-widget" {
		t.Errorf("launched = %+v, want session → session-widget", launched)
	}
	if len(fake.sessionCalls) != 1 || fake.sessionCalls[0] != projPath {
		t.Errorf("OpenSession calls = %v, want [%q]", fake.sessionCalls, projPath)
	}
}

func TestInteractiveCommandsRequireLauncher(t *testing.T) {
	// With no launcher wired (standalone tui), :workspace reports unavailable.
	m, _ := selectProject(t, t.TempDir(), "widget")
	m.interactive = nil
	m, cmd := runDirCommand(t, m, "workspace")
	if cmd != nil {
		t.Errorf("expected no launch command without a launcher")
	}
	if !strings.Contains(m.statusMsg, "not available") {
		t.Errorf("statusMsg = %q, want an unavailability message", m.statusMsg)
	}
}

func TestInteractiveCommandsRequireSelection(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.interactive = &fakeInteractive{}
	m = focusProjectsPane(t, m)
	m, cmd := runProjectCommand(t, m, "session")
	if cmd != nil {
		t.Errorf("expected no launch command with no work stream selected")
	}
	if !strings.Contains(m.statusMsg, "no work stream") {
		t.Errorf("statusMsg = %q, want a no-work-stream message", m.statusMsg)
	}
}

func TestInteractiveLaunchedReportsNewTab(t *testing.T) {
	attacher := &fakeAttacher{}
	m := newModel(nil, make(<-chan []SessionView), attacher)
	next, cmd := m.handleInteractiveLaunched(interactiveLaunchedMsg{kind: "session", target: "session-widget"})
	m = next.(model)
	// The launcher already opened (and the terminal focused) the new tab, so
	// there is nothing left to attach.
	if cmd != nil || len(attacher.targets) != 0 {
		t.Errorf("expected no attach after opening a new tab; targets=%v", attacher.targets)
	}
	if !strings.Contains(m.statusMsg, "new tab") || !strings.Contains(m.statusMsg, "session-widget") {
		t.Errorf("statusMsg = %q, want it to mention the new tab", m.statusMsg)
	}
}

// When the work stream's tab is already open the launcher focuses it instead
// of opening a second one; the TUI must say so with a warning.
func TestInteractiveLaunchedWarnsWhenTabAlreadyOpen(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	next, _ := m.handleInteractiveLaunched(interactiveLaunchedMsg{
		kind:   "session",
		target: "session-widget",
		err:    &terminal.AlreadyOpenError{Name: "session-widget", Title: "widget"},
	})
	m = next.(model)
	for _, want := range []string{"⚠", "widget", "already open", "switched to it"} {
		if !strings.Contains(m.statusMsg, want) {
			t.Errorf("statusMsg = %q, want it to contain %q", m.statusMsg, want)
		}
	}
	if strings.HasPrefix(m.statusMsg, "open session:") {
		t.Errorf("already-open must be a warning, not a launch failure: %q", m.statusMsg)
	}
}

func TestInteractiveLaunchedWarnsWhenAlreadyOpenTabCannotBeFocused(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	next, _ := m.handleInteractiveLaunched(interactiveLaunchedMsg{
		kind: "workspace",
		err: &terminal.AlreadyOpenError{Name: "workspace-widget", Title: "widget",
			FocusErr: fmt.Errorf("ghostty on linux: %w", terminal.ErrFocusUnsupported)},
	})
	m = next.(model)
	for _, want := range []string{"already open", "switch to it yourself", "cannot switch tabs"} {
		if !strings.Contains(m.statusMsg, want) {
			t.Errorf("statusMsg = %q, want it to contain %q", m.statusMsg, want)
		}
	}
}

func TestInteractiveLaunchedSurfacesError(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	next, cmd := m.handleInteractiveLaunched(interactiveLaunchedMsg{kind: "workspace", err: errors.New("boom")})
	m = next.(model)
	if cmd != nil {
		t.Errorf("expected no attach command on error")
	}
	if !strings.Contains(m.statusMsg, "boom") {
		t.Errorf("statusMsg = %q, want it to carry the error", m.statusMsg)
	}
}

func TestCommandPickerNavigation(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m = focusProjectsPane(t, m)
	m = openCommandPicker(t, m)
	// j moves down, k moves back up; clamped at the ends.
	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = step.(model)
	if m.cmdPickerIdx != 1 {
		t.Errorf("after j, idx = %d, want 1", m.cmdPickerIdx)
	}
	step, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = step.(model)
	if m.cmdPickerIdx != 0 {
		t.Errorf("after k, idx = %d, want 0", m.cmdPickerIdx)
	}
	// k at the top stays at 0.
	step, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = step.(model)
	if m.cmdPickerIdx != 0 {
		t.Errorf("k at top should clamp; idx = %d, want 0", m.cmdPickerIdx)
	}
}

func TestCommandPickerModalRenders(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	sized, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = sized.(model)
	m = focusProjectsPane(t, m)
	m = openCommandPicker(t, m)
	view := m.View()
	for _, want := range []string{"Commands", "session", "wolf", "workspace"} {
		if !strings.Contains(view, want) {
			t.Errorf("picker view missing %q; got:\n%s", want, view)
		}
	}
}

// fakeSummoner is an InteractiveLauncher that can also summon the concierge.
type fakeSummoner struct {
	fakeInteractive
	calls    int
	id       string
	existing bool
	err      error
}

func (f *fakeSummoner) SummonConcierge(context.Context) (string, bool, error) {
	f.calls++
	return f.id, f.existing, f.err
}

func runConciergeCommand(t *testing.T, m model) (model, tea.Msg) {
	t.Helper()
	m, cmd := runProjectCommand(t, m, "concierge")
	if cmd == nil {
		return m, nil
	}
	return m, cmd()
}

func TestConciergeCommandInPicker(t *testing.T) {
	if projectCommands[projectCommandIndex("concierge")].key != "concierge" {
		t.Fatal(":concierge missing from the command picker")
	}
}

func TestConciergeUnavailableWithoutSummoner(t *testing.T) {
	root := t.TempDir()
	m, _ := selectProject(t, root, "alpha")
	m.interactive = &fakeInteractive{}
	m, msg := runConciergeCommand(t, m)
	if msg != nil || !strings.Contains(m.statusMsg, "concierge unavailable") {
		t.Errorf("status = %q, msg = %v", m.statusMsg, msg)
	}
	m.interactive = nil
	m, _ = runConciergeCommand(t, m)
	if !strings.Contains(m.statusMsg, "concierge unavailable") {
		t.Errorf("nil launcher: status = %q", m.statusMsg)
	}
}

func TestConciergeSummonFocusesACPTab(t *testing.T) {
	root := t.TempDir()
	m, _ := selectProject(t, root, "alpha")
	m.projSel = "" // not tied to a work stream
	m.acpCh = make(chan acpTabEvent)
	f := &fakeSummoner{id: "sandbox-concierge"}
	m.interactive = f
	m.acp.upsert("other", "other")
	m.acp.upsert("sandbox-concierge", "concierge")
	m.acp.selectID("other")

	m, msg := runConciergeCommand(t, m)
	if f.calls != 1 || msg == nil {
		t.Fatalf("calls = %d, msg = %v", f.calls, msg)
	}
	next, _ := m.Update(msg)
	m = next.(model)
	if !m.showACP {
		t.Error("ACP view not opened")
	}
	if tab, ok := m.acp.selected(); !ok || tab.id != "sandbox-concierge" {
		t.Errorf("selected = %+v, want the concierge tab", tab)
	}

	// Already running: still focuses, and says so.
	f.existing = true
	m.showACP = false
	m, msg = runConciergeCommand(t, m)
	next, _ = m.Update(msg)
	m = next.(model)
	if !m.showACP || !strings.Contains(m.statusMsg, "already running") {
		t.Errorf("existing: showACP=%v status=%q", m.showACP, m.statusMsg)
	}
}

func TestConciergeSummonSelectsTabWhenItAppears(t *testing.T) {
	root := t.TempDir()
	m, _ := selectProject(t, root, "alpha")
	m.acpCh = make(chan acpTabEvent)
	m.interactive = &fakeSummoner{id: "sandbox-concierge"}
	m.acp.upsert("other", "other")
	m, msg := runConciergeCommand(t, m)
	next, _ := m.Update(msg)
	m = next.(model)
	if tab, _ := m.acp.selected(); tab.id != "other" {
		t.Fatalf("selected %q before the tab exists", tab.id)
	}
	next, _ = m.Update(acpTabEvent{kind: acpTabAdded, id: "sandbox-concierge", title: "concierge"})
	m = next.(model)
	if tab, _ := m.acp.selected(); tab.id != "sandbox-concierge" || m.acpFocusID != "" {
		t.Errorf("selected %q, pending %q", tab.id, m.acpFocusID)
	}
}

func TestConciergeSummonErrorReported(t *testing.T) {
	root := t.TempDir()
	m, _ := selectProject(t, root, "alpha")
	m.interactive = &fakeSummoner{err: errors.New("boom")}
	m, msg := runConciergeCommand(t, m)
	next, _ := m.Update(msg)
	m = next.(model)
	if !strings.Contains(m.statusMsg, "concierge: boom") || m.showACP {
		t.Errorf("status = %q showACP = %v", m.statusMsg, m.showACP)
	}
}

func TestIntakeCommandListedInMenu(t *testing.T) {
	found := false
	for _, c := range projectCommands {
		if c.key == "intake" {
			found = true
		}
	}
	if !found {
		t.Error("intake must be listed in the command picker")
	}
}

func TestIntakeCommandRequiresLauncher(t *testing.T) {
	m, _ := selectProject(t, t.TempDir(), "widget")
	m.interactive = nil
	m, cmd := runProjectCommand(t, m, "intake")
	if cmd != nil || !strings.Contains(m.statusMsg, "not available") {
		t.Errorf("cmd nil = %v, statusMsg = %q", cmd == nil, m.statusMsg)
	}
}

func TestIntakeCommandNoSelectionAndDispatch(t *testing.T) {
	fake := &fakeInteractive{target: "intake-widget"}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.interactive = fake
	m = focusProjectsPane(t, m)
	m, cmd := runProjectCommand(t, m, "intake")
	if cmd != nil || !strings.Contains(m.statusMsg, "no work stream") || len(fake.intakeCalls) != 0 {
		t.Errorf("cmd nil = %v, statusMsg = %q, calls = %v", cmd == nil, m.statusMsg, fake.intakeCalls)
	}

	m, projPath := selectProject(t, t.TempDir(), "widget")
	m.interactive = fake
	m, cmd = runProjectCommand(t, m, "intake")
	if cmd == nil {
		t.Fatal("expected launch command")
	}
	launched := cmd().(interactiveLaunchedMsg)
	if launched.kind != "intake" || launched.target != "intake-widget" {
		t.Fatalf("launched = %+v", launched)
	}
	if len(fake.intakeCalls) != 1 || fake.intakeCalls[0] != projPath {
		t.Errorf("calls = %v, want [%q]", fake.intakeCalls, projPath)
	}
	next, _ := m.handleInteractiveLaunched(launched)
	if got := next.(model).statusMsg; strings.Contains(got, "tab") || !strings.Contains(got, "panel") {
		t.Errorf("statusMsg = %q", got)
	}
}
