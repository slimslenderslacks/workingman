package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/session"
)

// promptRecordLine is the stream-log record the acp-wrapper bridge writes for a
// session/prompt a client sent, with meta as the request's _meta ("" for none).
func promptRecordLine(t *testing.T, sessionID, text, meta string) string {
	t.Helper()
	params := `"sessionId":"` + sessionID + `","prompt":[{"type":"text","text":"` + text + `"}]`
	if meta != "" {
		params += `,"_meta":` + meta
	}
	line := acpclient.PromptRecordLine([]byte(`{"jsonrpc":"2.0","id":5,"method":"session/prompt","params":{` + params + `}}`))
	if line == nil {
		t.Fatal("PromptRecordLine returned nil for a session/prompt request")
	}
	return string(line)
}

func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stream.log")
	var all string
	for _, l := range lines {
		all += l
	}
	if err := os.WriteFile(path, []byte(all), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// replayAll runs replayPriorContext into a buffered channel and returns what it
// emitted.
func replayAll(t *testing.T, s session.Session, prompt string) ([]acpTabEvent, bool) {
	t.Helper()
	out := make(chan acpTabEvent, 64)
	replayed := replayPriorContext(context.Background(), out, s, prompt)
	close(out)
	var evs []acpTabEvent
	for ev := range out {
		evs = append(evs, ev)
	}
	return evs, replayed
}

// A recorded prompt replays as a prompt block in log order — not as agent
// output — and stands in for the opening prompt, which is not shown twice.
func TestReplayRendersRecordedPromptsAsTurns(t *testing.T) {
	path := writeLog(t,
		promptRecordLine(t, "s", "go read it", ""),
		agentMessageFrame("first answer"),
		promptRecordLine(t, "s", "please continue", `{"workingman/sender":"wolf","workingman/injected":true}`),
		agentMessageFrame("second answer"),
	)
	s := session.Session{ID: "task-x", LogPath: path, PromptCount: 1}
	evs, replayed := replayAll(t, s, "go read it")
	if !replayed {
		t.Error("replayPriorContext reported no recorded prompt")
	}
	type got struct {
		kind acpEventKind
		text string
	}
	want := []got{
		{acpTabPrompt, "go read it"},
		{acpTabStream, "first answer"},
		{acpTabPrompt, "[from wolf] please continue"},
		{acpTabStream, "second answer"},
	}
	if len(evs) != len(want) {
		t.Fatalf("replayed %d events, want %d: %+v", len(evs), len(want), evs)
	}
	for i, ev := range evs {
		text := ev.text
		if ev.kind == acpTabStream {
			text = ev.ev.Text
		}
		if (got{ev.kind, text}) != want[i] {
			t.Errorf("event %d = {%v %q}, want %+v", i, ev.kind, text, want[i])
		}
	}
}

// A log written before prompts were recorded still gets the opening prompt
// block, from the session's prompt, ahead of its output.
func TestReplayLegacyLogEmitsOpeningPrompt(t *testing.T) {
	path := writeLog(t, agentMessageFrame("prior output"))
	evs, replayed := replayAll(t, session.Session{ID: "task-x", LogPath: path, PromptCount: 1}, "go read it")
	if replayed {
		t.Error("legacy log reported a recorded prompt")
	}
	if len(evs) != 2 || evs[0].kind != acpTabPrompt || evs[0].text != "go read it" ||
		evs[1].kind != acpTabStream || evs[1].ev.Text != "prior output" {
		t.Errorf("replay = %+v, want opening prompt then output", evs)
	}
}

func TestRecordedPromptText(t *testing.T) {
	for _, tt := range []struct {
		rec  acpclient.PromptRecord
		want string
	}{
		{acpclient.PromptRecord{Text: "hi"}, "hi"},
		{acpclient.PromptRecord{Text: "hi", Sender: "operator", Injected: true}, "[from operator] hi"},
		{acpclient.PromptRecord{Text: "hi", Injected: true}, "[injected] hi"},
	} {
		if got := recordedPromptText(tt.rec); got != tt.want {
			t.Errorf("recordedPromptText(%+v) = %q, want %q", tt.rec, got, tt.want)
		}
	}
}

// A prompt record names the session it was sent to only inside the wrapped
// request, so scanStreamLog's "newest session id" still comes from the agent's
// frames, and a record is not mistaken for a turn-ending response.
func TestScanStreamLogIgnoresPromptRecords(t *testing.T) {
	path := writeLog(t,
		`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"real"}}`+"\n",
		promptRecordLine(t, "stale", "hello", ""),
	)
	id, ended := scanStreamLog(path)
	if id != "real" {
		t.Errorf("session id = %q, want %q", id, "real")
	}
	if ended {
		t.Error("a prompt record ended the turn")
	}
}
