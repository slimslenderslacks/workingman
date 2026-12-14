package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// maxRelayRead bounds one message read from the relay: a frame carries a
// whole agent line, tool output included.
const maxRelayRead = 16 << 20

// RelayOptions say how [Client.DialRelay] attaches.
type RelayOptions struct {
	// Mode is ModeObserve (the default) or ModeInteractive, which also
	// sends prompts and cancels.
	Mode string
	// Replay is "all" (the default), "none" or [ReplayAfter]'s value.
	Replay string
}

// ReplayAfter is the [RelayOptions.Replay] that resumes after the frame
// whose offset a previous connection last saw.
func ReplayAfter(offset int64) string { return "after:" + strconv.FormatInt(offset, 10) }

// RelayMessage is one message from the relay. T says which it is, and the
// fields of that kind are set: Offset and Frame for replay and frame,
// State and StopReason for turn, Reason for ended, Code and Message for
// error.
type RelayMessage struct {
	T          string          `json:"t"`
	Offset     int64           `json:"offset,omitempty"`
	Frame      json.RawMessage `json:"frame,omitempty"`
	State      string          `json:"state,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Code       string          `json:"code,omitempty"`
	Message    string          `json:"message,omitempty"`
}

// RelayConn is a session relay connection (GET /sessions/{sid}/acp). Read
// it from one goroutine, with [RelayConn.Next] or through
// [RelayConn.Stream], not both; the senders may be called from any.
type RelayConn struct {
	ws    *websocket.Conn
	hello RelayHello
}

// DialRelay attaches to session sid (a session id or session-map key)
// with the bearer token, over the unix socket or loopback, and reads the
// hello. A refusal before the upgrade is a [*StatusError] (404 for no such
// session, 409 for mode=interactive on a session that takes no prompts).
func (c *Client) DialRelay(ctx context.Context, sid string, opts RelayOptions) (*RelayConn, error) {
	q := url.Values{}
	if opts.Mode != "" {
		q.Set("mode", opts.Mode)
	}
	if opts.Replay != "" {
		q.Set("replay", opts.Replay)
	}
	u := c.url(Prefix + "/sessions/" + url.PathEscape(sid) + "/acp")
	u = "ws" + strings.TrimPrefix(u, "http")
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPClient:   c.http(),
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + c.Token}},
		Subprotocols: []string{SubprotocolACP},
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil {
			defer resp.Body.Close()
			return nil, statusError(resp)
		}
		return nil, fmt.Errorf("api: attach %s: %w", sid, err)
	}
	ws.SetReadLimit(maxRelayRead)
	rc := &RelayConn{ws: ws}
	_, data, err := ws.Read(ctx)
	if err == nil {
		err = json.Unmarshal(data, &rc.hello)
	}
	if err == nil && rc.hello.T != MsgHello {
		err = fmt.Errorf("the first message is %q, not hello", rc.hello.T)
	}
	if err != nil {
		ws.CloseNow()
		return nil, fmt.Errorf("api: attach %s: %w", sid, err)
	}
	return rc, nil
}

// Hello is the connection's first message: the session and the mode.
func (r *RelayConn) Hello() RelayHello { return r.hello }

// Next reads the next message. After ended the server closes the
// connection, and Next returns io.EOF. A ctx that ends while Next waits
// closes the connection (the websocket library's rule).
func (r *RelayConn) Next(ctx context.Context) (RelayMessage, error) {
	_, data, err := r.ws.Read(ctx)
	if err != nil {
		switch websocket.CloseStatus(err) {
		case websocket.StatusNormalClosure, websocket.StatusGoingAway:
			return RelayMessage{}, io.EOF
		}
		return RelayMessage{}, err
	}
	var m RelayMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return RelayMessage{}, fmt.Errorf("api: bad relay message: %w", err)
	}
	return m, nil
}

func (r *RelayConn) send(ctx context.Context, m RelayClientMessage) error {
	data, _ := json.Marshal(m)
	return r.ws.Write(ctx, websocket.MessageText, data)
}

// Prompt starts a turn with text (mode interactive). A refusal (a turn is
// running, not connected yet) arrives as an error message.
func (r *RelayConn) Prompt(ctx context.Context, text string) error {
	return r.send(ctx, RelayClientMessage{T: MsgPrompt, Text: text})
}

// Cancel cancels the running turn (mode interactive).
func (r *RelayConn) Cancel(ctx context.Context) error {
	return r.send(ctx, RelayClientMessage{T: MsgCancel})
}

// Ping asks for a pong message.
func (r *RelayConn) Ping(ctx context.Context) error {
	return r.send(ctx, RelayClientMessage{T: MsgPing})
}

// Close detaches. The session carries on.
func (r *RelayConn) Close() error {
	return r.ws.Close(websocket.StatusNormalClosure, "")
}

// ErrRelayUnsupported is what a [RelayConn.Stream] write fails with for an
// ACP message the relay cannot carry: anything but session/prompt and
// session/cancel (the relay's session is already set up, so adopt it
// instead of running the handshake).
var ErrRelayUnsupported = errors.New("api: the session relay carries only session/prompt and session/cancel")

// Stream turns the connection into the newline-delimited JSON-RPC stream
// an ACP client reads and writes (acpclient's connection): reads yield the
// session's frames, replay then live, and end with io.EOF when the session
// ends; a session/prompt written becomes a prompt message and a
// session/cancel a cancel. The relay does not forward the agent's answer to
// a prompt under the client's own id, so the stream makes it up when the
// turn ends: a result with the turn's stopReason, or an error when the
// relay refused the prompt or the turn failed. The client should use
// distinct request ids, since the replayed frames carry the daemon's.
//
// Every other message (hello is already read; live, turn, ended, error,
// pong) goes to onControl when it is set, from the goroutine that reads.
// Deadlines are not supported: the Set*Deadline methods do nothing. Closing
// the stream closes the connection.
func (r *RelayConn) Stream(onControl func(RelayMessage)) net.Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &relayStream{rc: r, ctx: ctx, cancel: cancel, onControl: onControl}
}

type relayStream struct {
	rc        *RelayConn
	ctx       context.Context
	cancel    context.CancelFunc
	onControl func(RelayMessage)

	rbuf []byte // only the reader touches it

	mu      sync.Mutex
	wbuf    []byte
	pending json.RawMessage // the id of the prompt waiting for its turn's end
	started bool            // the pending prompt's turn is running
}

func (s *relayStream) Read(p []byte) (int, error) {
	for len(s.rbuf) == 0 {
		m, err := s.rc.Next(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				return 0, net.ErrClosed
			}
			return 0, err
		}
		switch m.T {
		case MsgReplay, MsgFrame:
			s.rbuf = append(append(s.rbuf, m.Frame...), '\n')
			continue
		case MsgTurn, MsgError:
			s.rbuf = s.resolve(m)
		}
		if s.onControl != nil {
			s.onControl(m)
		}
		if m.T == MsgEnded {
			return 0, io.EOF
		}
	}
	n := copy(p, s.rbuf)
	s.rbuf = s.rbuf[n:]
	return n, nil
}

// resolve makes up the response to the pending prompt that m ends, if it
// ends one: the turn that started after the prompt went idle, or the relay
// refused the prompt before its turn started.
func (s *relayStream) resolve(m RelayMessage) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		return nil
	}
	var resp map[string]any
	switch {
	case m.T == MsgTurn && m.State == TurnRunning:
		s.started = true
	case m.T == MsgTurn && m.State == TurnIdle && s.started && m.StopReason == turnError:
		resp = map[string]any{"error": map[string]any{"code": -32603, "message": "the turn ended in an error"}}
	case m.T == MsgTurn && m.State == TurnIdle && s.started:
		resp = map[string]any{"result": map[string]any{"stopReason": m.StopReason}}
	case m.T == MsgError && !s.started:
		resp = map[string]any{"error": map[string]any{"code": -32603, "message": m.Message}}
	}
	if resp == nil {
		return nil
	}
	resp["jsonrpc"], resp["id"] = "2.0", s.pending
	s.pending, s.started = nil, false
	b, _ := json.Marshal(resp)
	return append(b, '\n')
}

func (s *relayStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wbuf = append(s.wbuf, p...)
	for {
		i := bytes.IndexByte(s.wbuf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := s.wbuf[:i]
		s.wbuf = s.wbuf[i+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := s.send(line); err != nil {
			s.wbuf = nil
			return 0, err
		}
	}
}

// send turns one JSON-RPC line into a relay message. Caller holds s.mu.
func (s *relayStream) send(line []byte) error {
	var f struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Prompt []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &f); err != nil {
		return fmt.Errorf("api: not a JSON-RPC message: %w", err)
	}
	switch f.Method {
	case "session/prompt":
		if s.pending != nil {
			return errors.New("api: a prompt is already running on this relay")
		}
		var text []string
		for _, b := range f.Params.Prompt {
			if b.Type == "text" {
				text = append(text, b.Text)
			}
		}
		if err := s.rc.Prompt(s.ctx, strings.Join(text, "\n")); err != nil {
			return err
		}
		if len(f.ID) > 0 {
			s.pending, s.started = f.ID, false
		}
		return nil
	case "session/cancel":
		return s.rc.Cancel(s.ctx)
	case "":
		return fmt.Errorf("%w (not a response to the agent)", ErrRelayUnsupported)
	}
	return fmt.Errorf("%w (not %s)", ErrRelayUnsupported, f.Method)
}

func (s *relayStream) Close() error {
	s.cancel()
	return s.rc.Close()
}

// relayAddr is a relay stream's address: the session it attaches to.
type relayAddr string

func (a relayAddr) Network() string { return "workingman-acp" }
func (a relayAddr) String() string  { return string(a) }

func (s *relayStream) LocalAddr() net.Addr              { return relayAddr("client") }
func (s *relayStream) RemoteAddr() net.Addr             { return relayAddr(s.rc.hello.Session) }
func (s *relayStream) SetDeadline(time.Time) error      { return nil }
func (s *relayStream) SetReadDeadline(time.Time) error  { return nil }
func (s *relayStream) SetWriteDeadline(time.Time) error { return nil }
