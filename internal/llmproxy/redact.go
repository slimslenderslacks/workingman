package llmproxy

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/capsule"
)

// keepTail is how many of the latest messages elision always keeps.
const keepTail = 8

// maxErrorMessage caps errorMessage.
const maxErrorMessage = 1 << 10

// shaper applies content mode, secret masking and truncation, in that
// order (docs/capsule-llm-proxy.md §9.3).
type shaper struct {
	content    ContentMode
	redact     RedactMode
	maxContent int
	maxEvent   int
}

// text shapes one content or answer string.
func (sh shaper) text(s string) string {
	if sh.content == ContentMetadata {
		return ""
	}
	if sh.redact != RedactOff {
		s = audit.Redact(s)
	}
	return truncate(s, sh.maxContent)
}

// errMessage shapes errorMessage: masked and capped at 1 KiB in every
// content mode.
func (sh shaper) errMessage(s string) string {
	if sh.redact != RedactOff {
		s = audit.Redact(s)
	}
	return truncate(s, maxErrorMessage)
}

// args shapes a tool call's arguments: every string value is masked and
// capped; in metadata mode the arguments are dropped.
func (sh shaper) args(v any) any {
	if sh.content == ContentMetadata {
		return map[string]any{}
	}
	return sh.walk(v)
}

func (sh shaper) walk(v any) any {
	switch t := v.(type) {
	case string:
		if sh.redact != RedactOff {
			t = audit.Redact(t)
		}
		return truncate(t, sh.maxContent)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = sh.walk(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = sh.walk(x)
		}
		return out
	}
	return v
}

// messages shapes every message, then elides from the middle until the
// event fits maxEvent.
func (sh shaper) messages(in []capsule.Message) []capsule.Message {
	out := make([]capsule.Message, len(in))
	for i, m := range in {
		m.Content = sh.text(m.Content)
		if len(m.ToolCalls) > 0 {
			calls := make([]capsule.ToolCall, len(m.ToolCalls))
			for j, c := range m.ToolCalls {
				c.Arguments = sh.args(c.Arguments)
				calls[j] = c
			}
			m.ToolCalls = calls
		}
		out[i] = m
	}
	return elide(out, sh.maxEvent)
}

// truncate caps s at max bytes (on a rune boundary) and appends a marker
// saying how much was cut. max <= 0 means no cap.
func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("…[truncated %d bytes]", len(s)-cut)
}

// elide drops whole messages from the middle of the conversation until the
// encoded messages fit budget bytes. The system prompt (a leading system
// message), the first user message and the last keepTail messages are
// always kept; one system message saying how many were elided takes the
// place of the first one dropped. If the kept messages alone are still too
// large, each kept content is truncated to an equal share of the budget.
func elide(msgs []capsule.Message, budget int) []capsule.Message {
	if budget <= 0 {
		return msgs
	}
	sizes := make([]int, len(msgs))
	total := 2
	for i, m := range msgs {
		sizes[i] = encodedSize(m) + 1
		total += sizes[i]
	}
	if total <= budget {
		return msgs
	}
	keep := make([]bool, len(msgs))
	if len(msgs) > 0 && msgs[0].Role == "system" {
		keep[0] = true
	}
	for i, m := range msgs {
		if m.Role == "user" {
			keep[i] = true
			break
		}
	}
	for i := max(0, len(msgs)-keepTail); i < len(msgs); i++ {
		keep[i] = true
	}
	const markerSize = 64
	drop := make([]bool, len(msgs))
	n, first := 0, -1
	for i := range msgs {
		if total+markerSize <= budget {
			break
		}
		if keep[i] {
			continue
		}
		drop[i] = true
		total -= sizes[i]
		n++
		if first < 0 {
			first = i
		}
	}
	out := make([]capsule.Message, 0, len(msgs)-n+1)
	for i, m := range msgs {
		if i == first {
			out = append(out, capsule.Message{Role: "system", Content: fmt.Sprintf("[workingman: %d messages elided]", n)})
		}
		if !drop[i] {
			out = append(out, m)
		}
	}
	if total+markerSize > budget {
		share := budget / (len(out) + 1)
		for i := range out {
			out[i].Content = truncate(out[i].Content, share/2)
			for j := range out[i].ToolCalls {
				if encodedSize(out[i].ToolCalls[j]) > share/2 {
					out[i].ToolCalls[j].Arguments = "[workingman: arguments elided]"
				}
			}
		}
	}
	return out
}

func encodedSize(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}
