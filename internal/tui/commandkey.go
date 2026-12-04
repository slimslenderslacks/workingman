package tui

import (
	"reflect"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// Command (⌘/super) keys.
//
// Pane movement is bound to ⌘h/⌘j/⌘k/⌘l, but bubbletea v1 has no Super
// modifier and a terminal sends nothing for a ⌘-letter by default: Ghostty
// (and Rex, which is built on libghostty) drop the text of super-modified keys
// on macOS, and both reserve some ⌘ keys for themselves (⌘h hides the app, ⌘k
// clears the screen in Ghostty and changes session in Rex). So the terminal is
// configured to send the key itself (see README "Terminal setup for ⌘ keys"),
// as the kitty keyboard protocol's CSI u encoding of it:
//
//	ESC [ 104 ; 9 u   ⌘h      ESC [ 106 ; 9 u   ⌘j
//	ESC [ 107 ; 9 u   ⌘k      ESC [ 108 ; 9 u   ⌘l
//
// (104/106/107/108 are the codepoints of h/j/k/l; modifier 9 is 1 + super.)
// The xterm modifyOtherKeys form, ESC [ 27 ; 9 ; 106 ~, is accepted too.
// The TUI does not turn the kitty protocol on: with it on, the terminal
// re-encodes esc, ctrl+c and every other modified key as CSI u, which
// bubbletea v1 can't parse. Using the same encoding means a terminal that
// sends it natively works without further changes.
//
// bubbletea v1 reports these sequences as an unexported unknown-CSI message
// (a []byte holding the raw sequence). commandKeyFromMsg decodes them and
// Update replays the result as the matching Option key (alt+h … alt+l), so
// ⌘ and ⌥ share one binding everywhere, modal routing included, and the
// Option fallback keeps working in terminals that send Meta (or the macOS ∆ ˚
// ˙ ¬ glyphs).

// kitty keyboard protocol modifier bits (the encoded value is 1 + their sum).
const (
	kittyModSuper    = 8
	kittyModCapsLock = 64
	kittyModNumLock  = 128
)

// commandKeyFromMsg reports whether msg is bubbletea's unknown-CSI message for
// ⌘h/⌘j/⌘k/⌘l and, if so, the key to handle in its place: the same letter
// with Alt set, which every key handler binds as the Option form of the
// command. A press or repeat counts; a release (kitty event type 3) does not.
func commandKeyFromMsg(msg tea.Msg) (tea.KeyMsg, bool) {
	// The message type is unexported, so match on its shape: a byte slice.
	v := reflect.ValueOf(msg)
	if !v.IsValid() || v.Kind() != reflect.Slice || v.Type().Elem().Kind() != reflect.Uint8 {
		return tea.KeyMsg{}, false
	}
	r, ok := decodeCommandKey(v.Bytes())
	if !ok {
		return tea.KeyMsg{}, false
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}, Alt: true}, true
}

// decodeCommandKey parses one CSI sequence and returns the letter of a
// super-only h/j/k/l press. Both CSI u (`ESC [ code[:alts] ; mods[:event] u`)
// and modifyOtherKeys (`ESC [ 27 ; mods ; code ~`) are understood. Caps Lock
// and Num Lock are ignored; any other modifier besides super (shift, ctrl,
// alt, …) means it isn't a pane-movement key.
func decodeCommandKey(seq []byte) (rune, bool) {
	s := string(seq)
	if !strings.HasPrefix(s, "\x1b[") || len(s) < 4 {
		return 0, false
	}
	final := s[len(s)-1]
	params := strings.Split(s[2:len(s)-1], ";")

	var codeField, modField string
	switch {
	case final == 'u' && len(params) >= 2:
		codeField, modField = params[0], params[1]
	case final == '~' && len(params) == 3 && params[0] == "27":
		codeField, modField = params[2], params[1]
	default:
		return 0, false
	}

	// The key code may carry alternates after a colon (kitty's
	// report-alternates flag); only the unshifted code matters here.
	code, err := strconv.Atoi(strings.SplitN(codeField, ":", 2)[0])
	if err != nil {
		return 0, false
	}
	// The modifier field may carry the event type after a colon:
	// 1 press, 2 repeat, 3 release.
	modParts := strings.SplitN(modField, ":", 2)
	mods, err := strconv.Atoi(modParts[0])
	if err != nil || mods < 1 {
		return 0, false
	}
	if len(modParts) == 2 && modParts[1] == "3" {
		return 0, false
	}
	bits := (mods - 1) &^ (kittyModCapsLock | kittyModNumLock)
	if bits != kittyModSuper {
		return 0, false
	}
	switch r := rune(code); r {
	case 'h', 'j', 'k', 'l':
		return r, true
	}
	return 0, false
}
