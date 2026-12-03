package llmproxy

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/slimslenderslacks/work/internal/capsule"
)

// SessionHeader is the header Claude Code sends on every /v1/messages call.
const SessionHeader = "X-Claude-Code-Session-Id"

// anthropicRequest is the part of a /v1/messages body the proxy reads.
type anthropicRequest struct {
	Model    string             `json:"model"`
	System   json.RawMessage    `json:"system"`
	Messages []anthropicMessage `json:"messages"`
	Metadata struct {
		UserID string `json:"user_id"`
	} `json:"metadata"`
	Stream bool `json:"stream"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// block is one content block. Only the fields the proxy uses are decoded.
type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Title     string          `json:"title"`
	Source    struct {
		MediaType string `json:"media_type"`
	} `json:"source"`
}

// parsedRequest is what the pre event is built from.
type parsedRequest struct {
	Model     string
	Messages  []capsule.Message
	SessionID string // from metadata.user_id, when it has the suffix
	Stream    bool
}

// parseRequest normalizes an Anthropic /v1/messages body into the LiteLLM
// dialect's messages (docs/capsule-llm-proxy.md §9.1).
func parseRequest(body []byte) (parsedRequest, error) {
	var req anthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return parsedRequest{}, err
	}
	out := parsedRequest{Model: req.Model, Stream: req.Stream, SessionID: sessionFromUserID(req.Metadata.UserID)}
	if sys := systemText(req.System); sys != "" {
		out.Messages = append(out.Messages, capsule.Message{Role: "system", Content: sys})
	}
	for _, m := range req.Messages {
		out.Messages = append(out.Messages, normalizeMessage(m)...)
	}
	return out, nil
}

// systemText flattens `system`, a string or a list of text blocks.
func systemText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" || b.Type == "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// normalizeMessage turns one Anthropic message into one or more Capsule
// messages: consecutive text joins into one message of the same role, each
// tool_result becomes its own tool message, and an assistant's tool_use
// blocks become that message's toolCalls.
func normalizeMessage(m anthropicMessage) []capsule.Message {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return []capsule.Message{{Role: m.Role, Content: s}}
	}
	var blocks []block
	if json.Unmarshal(m.Content, &blocks) != nil {
		return []capsule.Message{{Role: m.Role}}
	}
	var out []capsule.Message
	var text []string
	var calls []capsule.ToolCall
	flush := func() {
		if len(text) == 0 && len(calls) == 0 {
			return
		}
		out = append(out, capsule.Message{Role: m.Role, Content: strings.Join(text, "\n"), ToolCalls: calls})
		text, calls = nil, nil
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			text = append(text, b.Text)
		case "image":
			text = append(text, "[image]")
		case "document":
			text = append(text, documentLabel(b))
		case "tool_use", "server_tool_use":
			calls = append(calls, capsule.ToolCall{Name: b.Name, ID: b.ID, Arguments: decodeArgs(b.Input)})
		case "tool_result":
			flush()
			content := toolResultText(b.Content)
			if b.IsError {
				content = "[error] " + content
			}
			out = append(out, capsule.Message{Role: "tool", ToolCallID: b.ToolUseID, Content: content})
		}
		// thinking and redacted_thinking carry opaque signatures and no
		// policy value; other block types are dropped too.
	}
	flush()
	return out
}

func documentLabel(b block) string {
	label := b.Title
	if label == "" {
		label = b.Source.MediaType
	}
	if label == "" {
		return "[document]"
	}
	return "[document: " + label + "]"
}

// toolResultText flattens a tool_result's content: a string, or text and
// image blocks.
func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			parts = append(parts, "[image]")
		case "document":
			parts = append(parts, documentLabel(b))
		}
	}
	return strings.Join(parts, "\n")
}

// decodeArgs decodes a tool input: an object (or other JSON value), or the
// raw text when it is not valid JSON.
func decodeArgs(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return map[string]any{}
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}

// sessionFromUserID is the `__session_<uuid>` suffix of Claude Code's
// metadata.user_id, or "".
func sessionFromUserID(uid string) string {
	i := strings.LastIndex(uid, "__session_")
	if i < 0 {
		// Newer Claude Code sends user_id as a JSON string.
		var obj struct {
			SessionID string `json:"session_id"`
		}
		if strings.HasPrefix(uid, "{") && json.Unmarshal([]byte(uid), &obj) == nil {
			return obj.SessionID
		}
		return ""
	}
	return uid[i+len("__session_"):]
}

var modelRE = regexp.MustCompile(`"model"\s*:\s*"([^"\\]{1,200})"`)

// sniffModel finds the model in a body too large to parse whole.
func sniffModel(prefix []byte) string {
	if m := modelRE.FindSubmatch(prefix); m != nil {
		return string(m[1])
	}
	return ""
}

// usage is Anthropic's token usage.
type usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// merge takes every non-zero field of u2 (message_delta's usage is
// cumulative).
func (u *usage) merge(u2 usage) {
	if u2.InputTokens > 0 {
		u.InputTokens = u2.InputTokens
	}
	if u2.OutputTokens > 0 {
		u.OutputTokens = u2.OutputTokens
	}
	if u2.CacheCreationInputTokens > 0 {
		u.CacheCreationInputTokens = u2.CacheCreationInputTokens
	}
	if u2.CacheReadInputTokens > 0 {
		u.CacheReadInputTokens = u2.CacheReadInputTokens
	}
}

func (u usage) prompt() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

// parsedResponse is what the post event is built from.
type parsedResponse struct {
	Model      string
	Answer     strings.Builder
	ToolCalls  []capsule.ToolCall
	Usage      usage
	StopReason string
	Stopped    bool // message_stop seen, or a complete JSON message parsed
	ErrType    string
	ErrMessage string
	// Truncated means part of the answer was not kept (the answer cap).
	Truncated bool
}

// sseParser follows an Anthropic SSE stream incrementally: Write takes the
// bytes as they arrive, and only the current partial line is buffered.
type sseParser struct {
	max     int // answer cap in bytes
	line    []byte
	data    []byte
	res     *parsedResponse
	toolIdx map[int]int // content block index → index in res.ToolCalls
	toolArg map[int]*strings.Builder
}

func newSSEParser(res *parsedResponse, max int) *sseParser {
	return &sseParser{max: max, res: res, toolIdx: map[int]int{}, toolArg: map[int]*strings.Builder{}}
}

func (p *sseParser) Write(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(p.line)+len(b) <= 1<<20 {
				p.line = append(p.line, b...)
			}
			return
		}
		p.line = append(p.line, b[:i]...)
		b = b[i+1:]
		p.handleLine(bytes.TrimSuffix(p.line, []byte("\r")))
		p.line = p.line[:0]
	}
}

// Close handles a final event with no trailing blank line.
func (p *sseParser) Close() {
	if len(p.line) > 0 {
		p.handleLine(bytes.TrimSuffix(p.line, []byte("\r")))
		p.line = nil
	}
	p.dispatch()
	p.finishTools()
}

func (p *sseParser) handleLine(l []byte) {
	if len(l) == 0 {
		p.dispatch()
		return
	}
	if d, ok := bytes.CutPrefix(l, []byte("data:")); ok {
		d = bytes.TrimPrefix(d, []byte(" "))
		if len(p.data) > 0 {
			p.data = append(p.data, '\n')
		}
		p.data = append(p.data, d...)
	}
	// event:, id:, retry: and comments are not needed: data carries type.
}

type sseEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Model string `json:"model"`
		Usage usage  `json:"usage"`
	} `json:"message"`
	ContentBlock block `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage usage `json:"usage"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (p *sseParser) dispatch() {
	if len(p.data) == 0 {
		return
	}
	var ev sseEvent
	err := json.Unmarshal(p.data, &ev)
	p.data = p.data[:0]
	if err != nil {
		return
	}
	r := p.res
	switch ev.Type {
	case "message_start":
		r.Model = ev.Message.Model
		r.Usage.merge(ev.Message.Usage)
	case "content_block_start":
		switch ev.ContentBlock.Type {
		case "text":
			p.text(ev.ContentBlock.Text)
		case "tool_use", "server_tool_use":
			p.toolIdx[ev.Index] = len(r.ToolCalls)
			r.ToolCalls = append(r.ToolCalls, capsule.ToolCall{Name: ev.ContentBlock.Name, ID: ev.ContentBlock.ID})
			p.toolArg[ev.Index] = &strings.Builder{}
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			p.text(ev.Delta.Text)
		case "input_json_delta":
			if sb, ok := p.toolArg[ev.Index]; ok && sb.Len()+len(ev.Delta.PartialJSON) <= p.max {
				sb.WriteString(ev.Delta.PartialJSON)
			}
		}
	case "content_block_stop":
		p.finishTool(ev.Index)
	case "message_delta":
		if ev.Delta.StopReason != "" {
			r.StopReason = ev.Delta.StopReason
		}
		r.Usage.merge(ev.Usage)
	case "message_stop":
		r.Stopped = true
	case "error":
		r.ErrType = ev.Error.Type
		r.ErrMessage = ev.Error.Message
	}
}

func (p *sseParser) text(s string) {
	r := p.res
	if r.Answer.Len()+len(s) > p.max {
		r.Truncated = true
		if room := p.max - r.Answer.Len(); room > 0 {
			r.Answer.WriteString(s[:room])
		}
		return
	}
	r.Answer.WriteString(s)
}

func (p *sseParser) finishTool(idx int) {
	sb, ok := p.toolArg[idx]
	if !ok {
		return
	}
	p.res.ToolCalls[p.toolIdx[idx]].Arguments = decodeArgs(json.RawMessage(sb.String()))
	delete(p.toolArg, idx)
}

func (p *sseParser) finishTools() {
	for idx := range p.toolArg {
		p.finishTool(idx)
	}
}

// parseJSONResponse reads a non-streaming /v1/messages response, or an
// error body.
func parseJSONResponse(body []byte, res *parsedResponse, max int) {
	var msg struct {
		Type       string  `json:"type"`
		Model      string  `json:"model"`
		Content    []block `json:"content"`
		StopReason string  `json:"stop_reason"`
		Usage      usage   `json:"usage"`
		Error      struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return
	}
	if msg.Type == "error" || msg.Error.Type != "" {
		res.ErrType, res.ErrMessage = msg.Error.Type, msg.Error.Message
		return
	}
	res.Model = msg.Model
	res.Usage = msg.Usage
	res.StopReason = msg.StopReason
	res.Stopped = msg.Type == "message"
	p := newSSEParser(res, max)
	var texts []string
	for _, b := range msg.Content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use", "server_tool_use":
			res.ToolCalls = append(res.ToolCalls, capsule.ToolCall{Name: b.Name, ID: b.ID, Arguments: decodeArgs(b.Input)})
		}
	}
	p.text(strings.Join(texts, ""))
}
