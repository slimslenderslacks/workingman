package acpclient

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Prompt attribution. A client sending a session/prompt over agent.sock may
// say who it is by setting these keys in the request params' _meta (ACP's
// extension slot, which the agent ignores):
//
//	{"method":"session/prompt","params":{"sessionId":"…","prompt":[…],
//	  "_meta":{"workingman/sender":"wolf","workingman/injected":true}}}
//
// Both are optional. The acp-wrapper bridge copies them onto the prompt's
// stream.log record (PromptRecord) so the log shows who sent a turn and
// whether it was injected into a session rather than typed by the session's
// own client.
const (
	// MetaSender names who sent the prompt (e.g. "operator", "wolf").
	MetaSender = "workingman/sender"
	// MetaInjected is true when the prompt was delivered into a live session
	// by the daemon on someone else's behalf.
	MetaInjected = "workingman/injected"
)

// PromptRecordMethod is the method of the stream.log line that records a
// client→agent session/prompt (see PromptRecordLine). The acp-wrapper bridge
// does not log the raw request: its
// top-level id and params.sessionId would read, to the log's other readers, as
// a response or as the session's newest id. It logs a notification instead,
// under an extension method (ACP reserves the leading underscore for them, and
// clients ignore ones they do not know):
//
//	{"jsonrpc":"2.0","method":"_workingman/prompt","params":{
//	  "sender":"wolf","injected":true,"request":{…the raw request…}}}
const PromptRecordMethod = "_workingman/prompt"

// promptRecordParams is the params object of a PromptRecordMethod line.
type promptRecordParams struct {
	Sender   string          `json:"sender,omitempty"`
	Injected bool            `json:"injected,omitempty"`
	Request  json.RawMessage `json:"request"`
}

// promptRequest is the part of a session/prompt request the log cares about.
type promptRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"prompt"`
		Meta map[string]any `json:"_meta"`
	} `json:"params"`
}

// PromptRecordLine returns the stream.log line (newline-terminated) recording
// one frame a client sent the agent, or nil when the frame is not a
// session/prompt request. Only prompts are recorded: the rest of what clients
// send (initialize, session/new, permission answers) is handshake and
// plumbing, not conversation.
func PromptRecordLine(frame []byte) []byte {
	if !bytes.Contains(frame, []byte(methodPrompt)) {
		return nil
	}
	var req promptRequest
	if json.Unmarshal(frame, &req) != nil || req.Method != methodPrompt || len(req.ID) == 0 {
		return nil
	}
	var raw bytes.Buffer
	if json.Compact(&raw, frame) != nil {
		return nil
	}
	p := promptRecordParams{Request: raw.Bytes()}
	p.Sender, _ = req.Params.Meta[MetaSender].(string)
	p.Injected, _ = req.Params.Meta[MetaInjected].(bool)
	line, err := json.Marshal(struct {
		JSONRPC string             `json:"jsonrpc"`
		Method  string             `json:"method"`
		Params  promptRecordParams `json:"params"`
	}{"2.0", PromptRecordMethod, p})
	if err != nil {
		return nil
	}
	return append(line, '\n')
}

// PromptRecord is a client prompt recorded in stream.log, as decoded by
// ParsePromptRecord.
type PromptRecord struct {
	// SessionID is the ACP session the prompt was sent to.
	SessionID string
	// Text is the prompt's text blocks, joined by newlines.
	Text string
	// Sender and Injected are the request's MetaSender / MetaInjected, if set.
	Sender   string
	Injected bool
}

// ParsePromptRecord decodes one stream.log line written by PromptRecordLine.
// ok is false for every other line (agent frames, malformed lines), which a
// log reader handles as before — ParseStreamFrame skips records.
func ParsePromptRecord(line []byte) (rec PromptRecord, ok bool) {
	if !bytes.Contains(line, []byte(PromptRecordMethod)) {
		return PromptRecord{}, false
	}
	var f struct {
		ID     json.RawMessage    `json:"id"`
		Method string             `json:"method"`
		Params promptRecordParams `json:"params"`
	}
	if json.Unmarshal(line, &f) != nil || f.Method != PromptRecordMethod || len(f.ID) != 0 {
		return PromptRecord{}, false
	}
	var req promptRequest
	if json.Unmarshal(f.Params.Request, &req) != nil {
		return PromptRecord{}, false
	}
	var texts []string
	for _, b := range req.Params.Prompt {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return PromptRecord{
		SessionID: req.Params.SessionID,
		Text:      strings.Join(texts, "\n"),
		Sender:    f.Params.Sender,
		Injected:  f.Params.Injected,
	}, true
}
