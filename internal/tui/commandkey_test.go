package tui

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// inputMsgs runs raw terminal input through a real bubbletea v1 input reader
// and returns the messages it produced, so the ⌘-key tests exercise the
// message bubbletea really sends for a CSI u sequence (an unexported type)
// rather than a stand-in.
func inputMsgs(t *testing.T, raw string) []tea.Msg {
	t.Helper()
	var (
		mu   sync.Mutex
		msgs []tea.Msg
	)
	p := tea.NewProgram(nopModel{},
		tea.WithInput(bytes.NewBufferString(raw)),
		tea.WithOutput(io.Discard),
		tea.WithoutSignalHandler(),
		tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
			switch msg.(type) {
			case tea.QuitMsg, tea.WindowSizeMsg:
			default:
				mu.Lock()
				msgs = append(msgs, msg)
				mu.Unlock()
			}
			return msg
		}))
	go func() {
		time.Sleep(200 * time.Millisecond)
		p.Quit()
	}()
	if _, err := p.Run(); err != nil {
		t.Fatalf("program: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return msgs
}

type nopModel struct{}

func (nopModel) Init() tea.Cmd                       { return nil }
func (nopModel) Update(tea.Msg) (tea.Model, tea.Cmd) { return nopModel{}, nil }
func (nopModel) View() string                        { return "" }

func TestDecodeCommandKey(t *testing.T) {
	cases := []struct {
		seq  string
		want rune // 0: not a pane-movement key
	}{
		{"\x1b[104;9u", 'h'},
		{"\x1b[106;9u", 'j'},
		{"\x1b[107;9u", 'k'},
		{"\x1b[108;9u", 'l'},
		{"\x1b[106;9:1u", 'j'},  // explicit press event
		{"\x1b[106;9:2u", 'j'},  // repeat
		{"\x1b[106;9:3u", 0},    // release
		{"\x1b[106:74;9u", 'j'}, // with alternates
		{"\x1b[106;73u", 'j'},   // super + caps lock
		{"\x1b[106;137u", 'j'},  // super + num lock
		{"\x1b[27;9;106~", 'j'}, // xterm modifyOtherKeys
		{"\x1b[106;10u", 0},     // shift+super
		{"\x1b[106;13u", 0},     // ctrl+super
		{"\x1b[106;11u", 0},     // alt+super
		{"\x1b[106;3u", 0},      // alt only
		{"\x1b[106u", 0},        // no modifier
		{"\x1b[97;9u", 0},       // super+a
		{"\x1b[27;5;106~", 0},   // ctrl+j via modifyOtherKeys
		{"\x1b[1;9A", 0},        // super+up
		{"\x1b[xyz;9u", 0},      // garbage
		{"j", 0},
	}
	for _, c := range cases {
		got, ok := decodeCommandKey([]byte(c.seq))
		if c.want == 0 {
			if ok {
				t.Errorf("decodeCommandKey(%q) = %q, want no match", c.seq, got)
			}
			continue
		}
		if !ok || got != c.want {
			t.Errorf("decodeCommandKey(%q) = %q, %v; want %q", c.seq, got, ok, c.want)
		}
	}
}

// TestCommandKeyFromRealInput checks that the bytes a terminal sends for ⌘j
// (kitty CSI u) come out of bubbletea as a message commandKeyFromMsg turns
// into alt+j, and that ordinary keys pass through untouched.
func TestCommandKeyFromRealInput(t *testing.T) {
	msgs := inputMsgs(t, "\x1b[106;9ux\x1b[27;9;108~")
	if len(msgs) != 3 {
		t.Fatalf("got %d messages %v, want 3", len(msgs), msgs)
	}
	if k, ok := commandKeyFromMsg(msgs[0]); !ok || k.String() != "alt+j" {
		t.Errorf("⌘j (CSI u): got %v, %v; want alt+j", k, ok)
	}
	if _, ok := commandKeyFromMsg(msgs[1]); ok {
		t.Errorf("plain x was taken for a ⌘ key")
	}
	if k, ok := commandKeyFromMsg(msgs[2]); !ok || k.String() != "alt+l" {
		t.Errorf("⌘l (modifyOtherKeys): got %v, %v; want alt+l", k, ok)
	}
}

// TestCommandKeysMoveFocus drives the model with what the terminal really
// sends for ⌘h/⌘j/⌘k/⌘l and checks they move pane focus the way the Option
// keys always did.
func TestCommandKeysMoveFocus(t *testing.T) {
	msgs := inputMsgs(t, "\x1b[104;9u\x1b[106;9u\x1b[107;9u\x1b[108;9u")
	if len(msgs) != 4 {
		t.Fatalf("got %d messages, want 4", len(msgs))
	}
	cmd := map[byte]tea.Msg{'h': msgs[0], 'j': msgs[1], 'k': msgs[2], 'l': msgs[3]}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.rightVisible = true
	m.focus = paneProjects
	m.lastCenterFocus = paneProjects

	step := func(letter byte) {
		t.Helper()
		next, _ := m.Update(cmd[letter])
		m = next.(model)
	}
	step('j')
	if m.focus != paneTasks {
		t.Fatalf("⌘j from projects: focus = %v, want paneTasks", m.focus)
	}
	step('k')
	if m.focus != paneProjects {
		t.Fatalf("⌘k from tasks: focus = %v, want paneProjects", m.focus)
	}
	step('h')
	if m.focus != paneSessions {
		t.Fatalf("⌘h from projects: focus = %v, want paneSessions", m.focus)
	}
	step('l')
	step('l')
	if m.focus != paneProjectDetail {
		t.Fatalf("⌘l ⌘l from sessions: focus = %v, want paneProjectDetail", m.focus)
	}
}

// TestCommandKeysSwitchACPTabs covers ⌘j/⌘k in the ACP view, both browsing
// and while composing a message (where they also stop typing).
func TestCommandKeysSwitchACPTabs(t *testing.T) {
	msgs := inputMsgs(t, "\x1b[106;9u\x1b[107;9u")
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	cmdJ, cmdK := msgs[0], msgs[1]

	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m.showACP = true
	m.acp.upsert("one", "one")
	m.acp.upsert("two", "two")
	m.acp.sel = 0

	next, _ := m.Update(cmdJ)
	m = next.(model)
	if m.acp.sel != 1 {
		t.Fatalf("⌘j: selected tab = %d, want 1", m.acp.sel)
	}
	next, _ = m.Update(cmdK)
	m = next.(model)
	if m.acp.sel != 0 {
		t.Fatalf("⌘k: selected tab = %d, want 0", m.acp.sel)
	}

	m.acp.setInteractive("one", true)
	m.acpComposing = true
	next, _ = m.Update(cmdJ)
	m = next.(model)
	if m.acp.sel != 1 || m.acpComposing {
		t.Fatalf("⌘j while composing: sel = %d composing = %v; want 1, false", m.acp.sel, m.acpComposing)
	}
	if t0, _ := m.acp.selected(); t0.id != "two" {
		t.Fatalf("selected tab = %q, want two", t0.id)
	}
}
