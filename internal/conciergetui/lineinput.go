package conciergetui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// lineInput is the single-line message field, a copy of internal/tui's
// lineInput (unexported there). It holds only the draft; the model handles
// esc, ctrl+c and the scroll keys before handing the rest to update.
type lineInput struct {
	draft string
}

// update applies one keystroke to the draft and reports whether it was
// enter, which the caller treats as submit. Printable keys are text,
// backspace (or ctrl+h) deletes a rune, ctrl+u clears the draft, a paste's
// newlines fold to spaces, and alt-modified runes are ignored.
func (l *lineInput) update(msg tea.KeyMsg) (submit bool) {
	if msg.String() == "ctrl+u" {
		l.draft = ""
		return false
	}
	switch msg.Type {
	case tea.KeyEnter:
		return true
	case tea.KeyBackspace, tea.KeyCtrlH:
		if r := []rune(l.draft); len(r) > 0 {
			l.draft = string(r[:len(r)-1])
		}
	case tea.KeySpace:
		l.draft += " "
	case tea.KeyRunes:
		if msg.Alt {
			return false
		}
		l.draft += strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(string(msg.Runes))
	}
	return false
}

// value is the draft trimmed: an all-space draft submits nothing.
func (l lineInput) value() string { return strings.TrimSpace(l.draft) }

func (l *lineInput) reset() { l.draft = "" }

// view draws the field truncated to width, keeping its tail (where the
// cursor is) in view.
func (l lineInput) view(width int) string {
	line := "› " + l.draft
	if r := []rune(line); width > 2 && len(r) > width-1 {
		line = "…" + string(r[len(r)-(width-2):])
	}
	return line + "▏"
}
