package conciergetui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/slimslenderslacks/work/internal/acpclient"
)

// entryKind is what a transcript entry shows.
type entryKind int

const (
	entryUser   entryKind = iota // a prompt: typed here, or recorded in the stream
	entryAgent                   // the agent's streamed message text
	entryTool                    // one tool call, one line
	entryStatus                  // a short note: summoned, turn cancelled, sandbox opened
	entryError                   // a failure
)

// entry is one block of the transcript.
type entry struct {
	kind entryKind
	text string
	// Tool-call fields (entryTool).
	toolKind, toolStatus string
	// echo marks a prompt typed here whose stream record has not come back
	// yet; the record clears it instead of adding the prompt twice.
	echo bool
}

// transcript is the chat's scrollback.
type transcript struct {
	entries []entry
	// cur is the agent entry streamed text appends to; -1 when the next
	// chunk opens a new one.
	cur int
	// tools maps a tool call id to its entry.
	tools map[string]int
}

func newTranscript() transcript { return transcript{cur: -1, tools: map[string]int{}} }

func (t *transcript) add(e entry) {
	t.entries = append(t.entries, e)
	t.cur = -1
}

func (t *transcript) status(text string) { t.add(entry{kind: entryStatus, text: text}) }
func (t *transcript) fail(text string)   { t.add(entry{kind: entryError, text: text}) }

// typed records a prompt sent from this TUI, to be matched by its record.
func (t *transcript) typed(text string) { t.add(entry{kind: entryUser, text: text, echo: true}) }

// recorded records a prompt from the stream log: the echo of one typed here
// (the newest still waiting with the same text), or one another client or
// the daemon sent.
func (t *transcript) recorded(text string) {
	for i := len(t.entries) - 1; i >= 0; i-- {
		if e := &t.entries[i]; e.kind == entryUser && e.echo && e.text == text {
			e.echo = false
			return
		}
	}
	t.add(entry{kind: entryUser, text: text})
}

// apply folds one decoded stream event into the transcript: message chunks
// accrete into the open agent entry, a tool call opens (or updates in
// place) its one line, and a turn's end closes the agent entry. Thoughts
// and plans are left out to keep the chat short.
func (t *transcript) apply(ev acpclient.Event) {
	switch ev.Kind {
	case acpclient.EventToolCall:
		t.cur = -1
		if i, ok := t.tools[ev.ToolCallID]; ok && ev.ToolCallID != "" {
			e := &t.entries[i]
			if ev.ToolTitle != "" {
				e.text = ev.ToolTitle
			}
			if ev.ToolKind != "" {
				e.toolKind = ev.ToolKind
			}
			if ev.ToolStatus != "" {
				e.toolStatus = ev.ToolStatus
			}
			return
		}
		t.add(entry{kind: entryTool, text: ev.ToolTitle, toolKind: ev.ToolKind, toolStatus: ev.ToolStatus})
		if ev.ToolCallID != "" {
			t.tools[ev.ToolCallID] = len(t.entries) - 1
		}
		return
	case acpclient.EventStream:
	default:
		return
	}
	switch ev.State {
	case acpclient.StateStreaming:
		if ev.Text == "" {
			t.cur = -1
			return
		}
		if t.cur < 0 {
			t.entries = append(t.entries, entry{kind: entryAgent, text: ev.Text})
			t.cur = len(t.entries) - 1
			return
		}
		t.entries[t.cur].text += ev.Text
	case acpclient.StateCompleted:
		t.cur = -1
	}
}

var (
	userStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true)
	toolStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	statusStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	errorStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	dimStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	headStyle   = lipgloss.NewStyle().Bold(true)
)

// spinnerFrames are the spin-up spinner's frames, a braille dot cycle.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// toolGlyph is a tool kind's leading glyph, as internal/tui's ACP tabs draw
// it.
func toolGlyph(kind string) string {
	switch kind {
	case "read":
		return "◎"
	case "edit", "write":
		return "✎"
	case "delete":
		return "␡"
	case "move":
		return "↦"
	case "search":
		return "⌕"
	case "execute":
		return "❯"
	case "fetch":
		return "↓"
	case "think":
		return "◌"
	}
	return "⚙"
}

// lines renders the transcript at width: prompts, agent text, status notes
// and errors wrapped, with a blank line around prompts and agent text, and
// tool calls one truncated line each.
func (t transcript) lines(width int) []string {
	width = max(width, 10)
	wrap := lipgloss.NewStyle().Width(width)
	var out []string
	prev := entryKind(-1)
	for _, e := range t.entries {
		switch e.kind {
		case entryUser, entryAgent:
			if len(out) > 0 {
				out = append(out, "")
			}
		default:
			if prev == entryUser || prev == entryAgent {
				out = append(out, "")
			}
		}
		prev = e.kind
		switch e.kind {
		case entryUser:
			for _, l := range strings.Split(wrap.Width(width-2).Render(e.text), "\n") {
				out = append(out, userStyle.Render("› ")+l)
			}
		case entryAgent:
			out = append(out, strings.Split(wrap.Render(strings.TrimSpace(e.text)), "\n")...)
		case entryTool:
			title := e.text
			if title == "" {
				title = e.toolKind
			}
			if title == "" {
				title = "tool"
			}
			head := toolGlyph(e.toolKind) + " " + oneLine(title)
			if e.toolStatus != "" {
				head += " · " + e.toolStatus
			}
			out = append(out, toolStyle.Render(truncate(head, width)))
		case entryStatus:
			for i, l := range strings.Split(wrap.Width(width-2).Render(oneLine(e.text)), "\n") {
				lead := "  "
				if i == 0 {
					lead = "· "
				}
				out = append(out, statusStyle.Render(lead+l))
			}
		case entryError:
			for _, l := range strings.Split(wrap.Width(width-2).Render(e.text), "\n") {
				out = append(out, errorStyle.Render("✗ "+l))
			}
		}
	}
	return out
}

// oneLine folds s's line breaks into spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// truncate cuts s to width runes, ending in an ellipsis when cut.
func truncate(s string, width int) string {
	r := []rune(s)
	if width < 1 || len(r) <= width {
		return s
	}
	return string(r[:width-1]) + "…"
}
