package acpclient

import (
	"encoding/json"
	"strings"
	"testing"
)

const promptFrame = `{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"please continue"},{"type":"text","text":"and report back"}],"_meta":{"workingman/sender":"wolf","workingman/injected":true}}}` + "\n"

func TestPromptRecordRoundTrip(t *testing.T) {
	line := PromptRecordLine([]byte(promptFrame))
	if line == nil {
		t.Fatal("PromptRecordLine(session/prompt) = nil")
	}
	if !strings.HasSuffix(string(line), "\n") || strings.Count(string(line), "\n") != 1 {
		t.Fatalf("record is not one newline-terminated line: %q", line)
	}
	// The record must not look like a response or carry a top-level session id.
	var top struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params map[string]any  `json:"params"`
	}
	if err := json.Unmarshal(line, &top); err != nil {
		t.Fatal(err)
	}
	if len(top.ID) != 0 || top.Method != PromptRecordMethod {
		t.Errorf("record id=%s method=%q, want no id and %q", top.ID, top.Method, PromptRecordMethod)
	}
	if _, ok := top.Params["sessionId"]; ok {
		t.Errorf("record params carry sessionId: %s", line)
	}
	if top.Params["sender"] != "wolf" || top.Params["injected"] != true {
		t.Errorf("record params = %v, want sender wolf, injected true", top.Params)
	}

	rec, ok := ParsePromptRecord(line)
	if !ok {
		t.Fatalf("ParsePromptRecord(%s) not ok", line)
	}
	want := PromptRecord{SessionID: "sess-1", Text: "please continue\nand report back", Sender: "wolf", Injected: true}
	if rec != want {
		t.Errorf("ParsePromptRecord = %+v, want %+v", rec, want)
	}
}

func TestPromptRecordWithoutMeta(t *testing.T) {
	line := PromptRecordLine([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"s","prompt":[{"type":"text","text":"hi"}]}}`))
	rec, ok := ParsePromptRecord(line)
	if !ok || rec != (PromptRecord{SessionID: "s", Text: "hi"}) {
		t.Errorf("ParsePromptRecord = %+v, %v", rec, ok)
	}
	if strings.Contains(string(line), "sender") || strings.Contains(string(line), "injected") {
		t.Errorf("record without _meta has attribution fields: %s", line)
	}
}

func TestPromptRecordSkipsOtherFrames(t *testing.T) {
	for _, f := range []string{
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}`,
		`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}`,
		`{"jsonrpc":"2.0","id":3,"result":{"outcome":{"outcome":"selected","optionId":"allow"}}}`,
		`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}}`,
		// A notification named session/prompt is not a request.
		`{"jsonrpc":"2.0","method":"session/prompt","params":{"sessionId":"s","prompt":[]}}`,
		// Mentions the method only inside text.
		`{"jsonrpc":"2.0","id":4,"result":{"text":"session/prompt"}}`,
		`not json session/prompt`,
	} {
		if rec := PromptRecordLine([]byte(f)); rec != nil {
			t.Errorf("PromptRecordLine(%s) = %s, want nil", f, rec)
		}
	}
}

func TestParsePromptRecordRejectsOtherLines(t *testing.T) {
	for _, l := range []string{
		promptFrame, // the raw request is not a record
		`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"_workingman/prompt"}}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"_workingman/prompt","params":{"request":{}}}`,
		`{"method":"_workingman/prompt","params":{"request":"nope"}}`,
		`garbage _workingman/prompt`,
	} {
		if rec, ok := ParsePromptRecord([]byte(l)); ok {
			t.Errorf("ParsePromptRecord(%s) = %+v, want not ok", l, rec)
		}
	}
}

// ParseStreamFrame, the replay decoder for agent output, skips records.
func TestParseStreamFrameSkipsPromptRecord(t *testing.T) {
	if ev, ok := ParseStreamFrame(PromptRecordLine([]byte(promptFrame))); ok {
		t.Errorf("ParseStreamFrame(record) = %+v, want skipped", ev)
	}
}
