package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/acpclient"
)

// relayClient is a Client for a relayEnv's loopback server.
func (e *relayEnv) client() *Client {
	u, _ := url.Parse(e.ts.URL)
	return &Client{Addr: u.Host, Token: e.tok}
}

func ctx5(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDialRelayReplayAndLive(t *testing.T) {
	f := newFakeRelaySession(t, "task", false, 1)
	f.append(`{"jsonrpc":"2.0","id":1,"result":{}}`+"\n", `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk"}}}`+"\n")
	e := newRelayEnv(t, map[string]*fakeRelaySession{"task-a": f})
	ctx := ctx5(t)

	rc, err := e.client().DialRelay(ctx, "task-a", RelayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if h := rc.Hello(); h.Session != "task-a" || h.Kind != "task" || h.Mode != ModeObserve || h.Replay != "all" {
		t.Errorf("hello = %+v", h)
	}
	var replay []RelayMessage
	for {
		m, err := rc.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if m.T == MsgLive {
			break
		}
		replay = append(replay, m)
	}
	if len(replay) != 2 || replay[0].T != MsgReplay || string(replay[0].Frame) != `{"jsonrpc":"2.0","id":1,"result":{}}` {
		t.Fatalf("replay = %+v", replay)
	}
	if m, _ := rc.Next(ctx); m.T != MsgTurn || m.State != TurnRunning {
		t.Errorf("turn = %+v", m)
	}
	f.append(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}` + "\n")
	if m, _ := rc.Next(ctx); m.T != MsgFrame || m.Offset == 0 {
		t.Errorf("live frame = %+v", m)
	}
	if m, _ := rc.Next(ctx); m.T != MsgTurn || m.State != TurnIdle || m.StopReason != "end_turn" {
		t.Errorf("turn = %+v", m)
	}
	if err := rc.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if m, _ := rc.Next(ctx); m.T != MsgPong {
		t.Errorf("pong = %+v", m)
	}
	f.set(1, "exited")
	if m, _ := rc.Next(ctx); m.T != MsgEnded || m.Reason != "exited" {
		t.Errorf("ended = %+v", m)
	}
	if _, err := rc.Next(ctx); err != io.EOF {
		t.Errorf("after ended: %v, want io.EOF", err)
	}

	// Resuming after the last offset replays nothing.
	rc2, err := e.client().DialRelay(ctx, "task-a", RelayOptions{Replay: ReplayAfter(replay[1].Offset)})
	if err != nil {
		t.Fatal(err)
	}
	defer rc2.Close()
	if h := rc2.Hello(); h.Replay != "after" {
		t.Errorf("hello = %+v", h)
	}
}

func TestDialRelayRefusals(t *testing.T) {
	f := newFakeRelaySession(t, "task", false, 1)
	e := newRelayEnv(t, map[string]*fakeRelaySession{"task-a": f})
	ctx := ctx5(t)
	var se *StatusError
	if _, err := e.client().DialRelay(ctx, "nope", RelayOptions{}); !errors.As(err, &se) || se.Status != http.StatusNotFound {
		t.Errorf("unknown session = %v", err)
	}
	if _, err := e.client().DialRelay(ctx, "task-a", RelayOptions{Mode: ModeInteractive}); !errors.As(err, &se) || se.Code != CodeInvalidState || !strings.Contains(se.Msg, "cannot be typed into") {
		t.Errorf("interactive one-shot = %v", err)
	}
	bad := e.client()
	bad.Token = "wrong"
	if _, err := bad.DialRelay(ctx, "task-a", RelayOptions{}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("wrong token = %v", err)
	}
}

func TestDialRelayOverUnixSocket(t *testing.T) {
	f := newFakeRelaySession(t, "wolf", true, 0)
	f.append(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n")
	dir := filepath.Join(shortTempDir(t), "wm")
	s := New(Config{Mode: ModeUnix, Listen: SocketPath(dir), TokenPath: TokenPath(dir)}, &relaySource{sessions: map[string]*fakeRelaySession{"wolf-x": f}})
	s.relays.poll = 10 * time.Millisecond
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close(context.Background()) })
	tok, err := ResolveToken("", TokenPath(dir), s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctx5(t)
	rc, err := (&Client{Addr: s.Addr(), Token: tok}).DialRelay(ctx, "wolf-x", RelayOptions{Mode: ModeInteractive, Replay: "none"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if h := rc.Hello(); h.Mode != ModeInteractive || !h.InteractiveAllowed {
		t.Errorf("hello = %+v", h)
	}
	if m, _ := rc.Next(ctx); m.T != MsgLive {
		t.Errorf("first = %+v, want live (replay none)", m)
	}
}

// TestRelayStreamDrivesACPClient runs a real acpclient over the relay
// stream: it reads the replayed frames, and its session/prompt becomes a
// relay prompt whose turn end answers it.
func TestRelayStreamDrivesACPClient(t *testing.T) {
	f := newFakeRelaySession(t, "wolf", true, 1)
	f.append(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"earlier"}}}}`+"\n",
		`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`+"\n")
	e := newRelayEnv(t, map[string]*fakeRelaySession{"wolf-x": f})
	ctx := ctx5(t)

	rc, err := e.client().DialRelay(ctx, "wolf-x", RelayOptions{Mode: ModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu       sync.Mutex
		controls []string
	)
	stream := rc.Stream(func(m RelayMessage) {
		mu.Lock()
		controls = append(controls, m.T+":"+m.State)
		mu.Unlock()
	})
	defer stream.Close()

	// acpclient dials a unix socket; bridge one to the stream.
	sock := filepath.Join(shortTempDir(t), "acp.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go io.Copy(stream, conn)
		io.Copy(conn, stream)
		conn.Close()
	}()
	ac, err := acpclient.DialWith(ctx, sock, acpclient.Options{DistinctIDs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	if err := ac.Adopt("s-1"); err != nil {
		t.Fatal(err)
	}
	waitEvent := func(what string, ok func(acpclient.Event) bool) {
		t.Helper()
		for {
			select {
			case ev, open := <-ac.Events():
				if !open {
					t.Fatalf("events closed waiting for %s", what)
				}
				if ok(ev) {
					return
				}
			case <-ctx.Done():
				t.Fatalf("no %s", what)
			}
		}
	}
	waitEvent("the replayed chunk", func(ev acpclient.Event) bool { return strings.Contains(ev.Text, "earlier") })
	eventually(t, "an upstream", func() bool { _, open := f.counts(); return open == 1 })

	type result struct {
		stop string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		stop, err := ac.Prompt(ctx, "hello there")
		done <- result{stop, err}
	}()
	select {
	case got := <-f.upstream(0).prompts:
		if got != "hello there" {
			t.Errorf("prompt = %q", got)
		}
	case <-ctx.Done():
		t.Fatal("the prompt never reached the upstream")
	}
	f.append(`{"jsonrpc":"2.0","id":9,"result":{"stopReason":"end_turn"}}` + "\n")
	select {
	case r := <-done:
		if r.err != nil || r.stop != "end_turn" {
			t.Errorf("Prompt = %q, %v", r.stop, r.err)
		}
	case <-ctx.Done():
		t.Fatal("Prompt never returned")
	}
	mu.Lock()
	got := strings.Join(controls, " ")
	mu.Unlock()
	if !strings.Contains(got, "live:") || !strings.Contains(got, "turn:running") || !strings.Contains(got, "turn:idle") {
		t.Errorf("controls = %s", got)
	}
}

func TestRelayStreamProtocol(t *testing.T) {
	f := newFakeRelaySession(t, "wolf", true, 1)
	f.attachErr = errors.New("not yet")
	e := newRelayEnv(t, map[string]*fakeRelaySession{"wolf-x": f})
	ctx := ctx5(t)
	rc, err := e.client().DialRelay(ctx, "wolf-x", RelayOptions{Mode: ModeInteractive, Replay: "none"})
	if err != nil {
		t.Fatal(err)
	}
	stream := rc.Stream(nil)
	defer stream.Close()
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stream)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func() map[string]any {
		t.Helper()
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream ended")
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("line %q: %v", l, err)
			}
			return m
		case <-ctx.Done():
			t.Fatal("no line")
		}
		return nil
	}

	// The handshake cannot go over the relay.
	if _, err := stream.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")); !errors.Is(err, ErrRelayUnsupported) {
		t.Errorf("initialize = %v", err)
	}
	// Before the upstream connects, a prompt is refused: the stream answers
	// it with an error under the client's id.
	if _, err := stream.Write([]byte(`{"jsonrpc":"2.0","id":"a","method":"session/prompt","params":{"prompt":[{"type":"text","text":"x"}]}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if m := next(); m["id"] != "a" || m["error"] == nil {
		t.Errorf("refused prompt answer = %v", m)
	}

	f.mu.Lock()
	f.attachErr = nil
	f.mu.Unlock()
	eventually(t, "an upstream", func() bool { _, open := f.counts(); return open == 1 })
	up := f.upstream(0)
	// A prompt split over two writes, then a cancel.
	msg := `{"jsonrpc":"2.0","id":7,"method":"session/prompt","params":{"prompt":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}}` + "\n"
	stream.Write([]byte(msg[:20]))
	stream.Write([]byte(msg[20:]))
	select {
	case got := <-up.prompts:
		if got != "one\ntwo" {
			t.Errorf("prompt = %q", got)
		}
	case <-ctx.Done():
		t.Fatal("no prompt")
	}
	if _, err := stream.Write([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the cancel", func() bool { return up.cancels.Load() == 1 })
	f.append(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}` + "\n")
	if m := next(); m["id"] != float64(3) {
		t.Errorf("the log's frame = %v", m)
	}
	m := next()
	if res, _ := m["result"].(map[string]any); m["id"] != float64(7) || res["stopReason"] != "cancelled" {
		t.Errorf("made-up answer = %v", m)
	}

	f.set(1, "exited")
	select {
	case _, ok := <-lines:
		if ok {
			t.Error("a line after ended")
		}
	case <-ctx.Done():
		t.Fatal("the stream did not end")
	}
}
