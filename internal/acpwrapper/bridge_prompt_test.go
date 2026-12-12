package acpwrapper

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
)

const promptFrame = `{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[{"type":"text","text":"please continue"},{"type":"text","text":"and report back"}],"_meta":{"workingman/sender":"wolf","workingman/injected":true}}}` + "\n"

// lockedBuffer is a bytes.Buffer safe to read while the hub writes it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestHubLogsClientPrompts asserts the hub records a client's session/prompt
// requests in the stream log — as an acpclient.PromptRecord, ahead of the agent seeing
// them — and nothing else the client sends, while still forwarding every frame
// to the agent unchanged.
func TestHubLogsClientPrompts(t *testing.T) {
	var log lockedBuffer
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	h := newHub(stdinW, &log)
	runDone := make(chan struct{})
	go func() { h.run(stdoutR); close(runDone) }()

	tui, wrapper := net.Pipe()
	defer tui.Close()
	h.add(wrapper)

	frames := []string{
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}` + "\n",
		`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n",
		promptFrame,
		`{"jsonrpc":"2.0","id":9,"result":{"outcome":{"outcome":"cancelled"}}}` + "\n",
	}
	go func() {
		for _, f := range frames {
			if _, err := tui.Write([]byte(f)); err != nil {
				return
			}
		}
	}()
	agentIn := bufio.NewReader(stdinR)
	for _, want := range frames {
		got, err := agentIn.ReadString('\n')
		if err != nil || got != want {
			t.Fatalf("agent stdin got %q (%v), want %q", got, err, want)
		}
	}

	// An agent frame after the prompt lands after its record.
	go stdoutW.Write([]byte(`{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}` + "\n"))
	if _, err := bufio.NewReader(tui).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	stdoutW.Close()
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("hub.run did not return after stdout closed")
	}

	lines := strings.SplitAfter(strings.TrimSuffix(log.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("stream log has %d lines, want 2 (prompt record, agent response):\n%s", len(lines), log.String())
	}
	rec, ok := acpclient.ParsePromptRecord([]byte(lines[0]))
	if !ok || rec.Text != "please continue\nand report back" || rec.Sender != "wolf" || !rec.Injected {
		t.Errorf("first log line = %q, parsed %+v %v; want the prompt record", lines[0], rec, ok)
	}
	if !strings.Contains(lines[1], "end_turn") {
		t.Errorf("second log line = %q, want the agent's response", lines[1])
	}
}
