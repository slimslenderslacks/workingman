package acpchat

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/slimslenderslacks/work/internal/acpclient"
)

// promptLine is the bridge's record of a client's session/prompt with
// request id n.
func promptLine(n int) string {
	return string(acpclient.PromptRecordLine([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":"acp-1","prompt":[{"type":"text","text":"go"}]}}`+"\n", n))))
}

func answerLine(n int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"stopReason":"end_turn"}}`, n)
}

func errorLine(n int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"Authentication required"}}`, n)
}

// TestTurnLog: stream.log bookkeeping of open turns.
func TestTurnLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stream.log")
	l := NewTurnLog(path)
	if err := l.Update(); err != nil || l.Ended() != 0 || l.Open() != 0 {
		t.Fatalf("missing log: ended=%d open=%d err=%v", l.Ended(), l.Open(), err)
	}
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(s)
		_ = f.Close()
		if err := l.Update(); err != nil {
			t.Fatal(err)
		}
	}
	write(promptLine(1))
	if l.Open() != 1 || l.Ended() != 0 {
		t.Fatalf("after prompt: open=%d ended=%d", l.Open(), l.Ended())
	}
	// Agent chatter and a session/new answer do not end it; half a line waits.
	write(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp-1"}}` + "\n")
	write(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"acp-1"}}` + "\n")
	write(`{"jsonrpc":"2.0","id":1,"result":{"stopRea`)
	if l.Open() != 1 {
		t.Fatalf("turn ended early: open=%d", l.Open())
	}
	write(`son":"end_turn"}}` + "\n")
	if l.Open() != 0 || l.Ended() != 1 {
		t.Fatalf("after answer: open=%d ended=%d", l.Open(), l.Ended())
	}
	// Two clients reusing id 2: one answer closes one.
	write(promptLine(2) + promptLine(2))
	write(errorLine(2) + "\n")
	if l.Open() != 1 || l.Ended() != 2 {
		t.Fatalf("after one of two: open=%d ended=%d", l.Open(), l.Ended())
	}
	// An error for a request that is no prompt is not a turn end.
	write(errorLine(5) + "\n")
	if l.Ended() != 2 {
		t.Fatalf("unrelated error counted: ended=%d", l.Ended())
	}
	// A truncated log is read again from the start.
	if err := os.WriteFile(path, []byte(answerLine(8)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Update(); err != nil || l.Open() != 0 || l.Ended() != 1 {
		t.Fatalf("after truncation: open=%d ended=%d err=%v", l.Open(), l.Ended(), err)
	}
}

// TestSessionBusy: the busy rule for a stream.log path.
func TestSessionBusy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stream.log")
	if !SessionBusy(path) {
		t.Fatal("missing log: want busy (no turn has ended)")
	}
	put := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(promptLine(1))
	if !SessionBusy(path) {
		t.Fatal("open prompt: want busy")
	}
	put(promptLine(1) + answerLine(1) + "\n")
	if SessionBusy(path) {
		t.Fatal("answered prompt: want idle")
	}
	put(promptLine(1) + answerLine(1) + "\n" + promptLine(2))
	if !SessionBusy(path) {
		t.Fatal("second prompt open: want busy")
	}
	if !SessionBusy(dir) { // a directory cannot be read as a log
		t.Fatal("unreadable log: want busy")
	}
}
