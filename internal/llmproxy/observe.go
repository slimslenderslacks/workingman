package llmproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slimslenderslacks/work/internal/capsule"
)

// respChunks is how many response chunks may wait for the parser before
// capture stops for that response.
const respChunks = 256

// sniffPrefix is how much of an over-cap request body is kept so the model
// can still be found. It is kept even when the capture budget is spent, so
// at most sniffPrefix per in-flight call sits outside the budget.
const sniffPrefix = 4 << 10

// observer watches one /v1/messages exchange. The forwarding path only
// copies bytes into it (never waiting); its goroutine parses them and
// publishes pre, then post, so the pair is queued in order.
type observer struct {
	s        *Server
	sandbox  string
	start    time.Time
	reqID    string
	header   http.Header
	host     string
	clientRQ string
	identity Identity // set by run before either event is built

	// Request capture. The transport may still be reading the body when
	// the exchange ends, so reqMu guards it.
	reqMu        sync.Mutex
	reqClosed    bool
	reqBuf       []byte
	reqReserved  int64
	reqTruncated bool
	reqOnce      sync.Once
	reqDone      chan struct{}

	// Response, set by response() before any chunk is sent.
	respMu        sync.Mutex
	status        int
	contentType   string
	encoding      string
	respCh        chan []byte
	respClosed    bool
	respBytes     int64
	respTruncated atomic.Bool
	readErr       atomic.Pointer[string]
	gotResp       chan struct{}
	gotRespOnce   sync.Once

	// Set by finish or failed.
	endMu     sync.Mutex
	end       time.Time
	cancelled bool
	failType  string
	failMsg   string
	endDone   chan struct{}
	endOnce   sync.Once
}

func (s *Server) newObserver(r *http.Request, sandbox string) *observer {
	o := &observer{
		s:        s,
		sandbox:  sandbox,
		start:    s.now(),
		reqID:    newRequestID(),
		header:   r.Header.Clone(),
		host:     r.Host,
		clientRQ: r.Header.Get("X-Request-Id"),
		reqDone:  make(chan struct{}),
		gotResp:  make(chan struct{}),
		endDone:  make(chan struct{}),
		respCh:   make(chan []byte, s.respChunks),
	}
	s.obsWG.Add(1)
	go o.run()
	return o
}

// reserve takes n bytes of the global capture budget.
func (s *Server) reserve(n int64) bool {
	for {
		used := s.captureUsed.Load()
		if used+n > s.cfg.CaptureBudget {
			return false
		}
		if s.captureUsed.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

func (s *Server) release(n int64) { s.captureUsed.Add(-n) }

// --- forwarding side: copy only, never block ---

type teeRequest struct {
	rc io.ReadCloser
	o  *observer
}

func (o *observer) wrapRequest(rc io.ReadCloser) io.ReadCloser {
	return &teeRequest{rc: rc, o: o}
}

func (t *teeRequest) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 {
		t.o.captureRequest(p[:n])
	}
	if err != nil {
		t.o.requestDone()
	}
	return n, err
}

func (t *teeRequest) Close() error {
	t.o.requestDone()
	return t.rc.Close()
}

func (o *observer) captureRequest(b []byte) {
	o.reqMu.Lock()
	defer o.reqMu.Unlock()
	if o.reqClosed {
		return
	}
	n := int64(len(b))
	if !o.reqTruncated && (int64(len(o.reqBuf))+n > o.s.cfg.CaptureMax || !o.s.reserve(n)) {
		o.reqTruncated = true
		o.s.truncated.Add(1)
		// Keep only a prefix to find the model in; free the rest now.
		if len(o.reqBuf) > sniffPrefix {
			o.reqBuf = append([]byte(nil), o.reqBuf[:sniffPrefix]...)
		}
		o.s.release(o.reqReserved)
		o.reqReserved = 0
	}
	if o.reqTruncated {
		if room := sniffPrefix - len(o.reqBuf); room > 0 {
			o.reqBuf = append(o.reqBuf, b[:min(len(b), room)]...)
		}
		return
	}
	o.reqReserved += n
	o.reqBuf = append(o.reqBuf, b...)
}

func (o *observer) requestDone() { o.reqOnce.Do(func() { close(o.reqDone) }) }

type teeResponse struct {
	rc io.ReadCloser
	o  *observer
}

// response is ModifyResponse's hook: it records the status and wraps the
// body.
func (o *observer) response(resp *http.Response) {
	o.respMu.Lock()
	o.status = resp.StatusCode
	o.contentType = resp.Header.Get("Content-Type")
	o.encoding = strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	o.respMu.Unlock()
	o.gotRespOnce.Do(func() { close(o.gotResp) })
	resp.Body = &teeResponse{rc: resp.Body, o: o}
}

func (t *teeResponse) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 {
		t.o.captureResponse(p[:n])
	}
	if err != nil && !errors.Is(err, io.EOF) {
		msg := err.Error()
		t.o.readErr.Store(&msg)
	}
	return n, err
}

func (t *teeResponse) Close() error { return t.rc.Close() }

// captureResponse hands a copy of b to the parser with a non-blocking send.
// When the parser is behind or a cap is hit, capture stops for this
// response; forwarding is unaffected.
func (o *observer) captureResponse(b []byte) {
	if o.respTruncated.Load() {
		return
	}
	n := int64(len(b))
	o.respMu.Lock()
	defer o.respMu.Unlock()
	if o.respClosed {
		return
	}
	if o.respBytes+n > o.s.cfg.CaptureMax/4 || !o.s.reserve(n) {
		o.truncateResponse()
		return
	}
	select {
	case o.respCh <- append([]byte(nil), b...):
		o.respBytes += n
	default:
		o.s.release(n)
		o.truncateResponse()
	}
}

func (o *observer) truncateResponse() {
	if !o.respTruncated.Swap(true) {
		o.s.truncated.Add(1)
	}
}

// failed records a failure the proxy saw itself (no upstream response, or
// the client went away).
func (o *observer) failed(typ, msg string) {
	o.endMu.Lock()
	defer o.endMu.Unlock()
	if typ == "client_cancelled" {
		o.cancelled = true
		return
	}
	o.failType, o.failMsg = typ, msg
}

// finish runs when ServeHTTP returns: the exchange is over.
func (o *observer) finish(ctx context.Context) {
	o.endMu.Lock()
	o.end = o.s.now()
	if ctx.Err() != nil {
		o.cancelled = true
	}
	o.endMu.Unlock()
	o.requestDone()
	o.gotRespOnce.Do(func() { close(o.gotResp) })
	o.respMu.Lock()
	if !o.respClosed {
		o.respClosed = true
		close(o.respCh)
	}
	o.respMu.Unlock()
	o.endOnce.Do(func() { close(o.endDone) })
}

// --- parser side ---

func (o *observer) run() {
	defer o.s.obsWG.Done()
	<-o.reqDone
	pre, sessionID, model := o.buildPre()
	o.publish(capsule.KindPre, sessionID, pre)

	<-o.gotResp
	res := o.consumeResponse()
	<-o.endDone
	o.publish(capsule.KindPost, sessionID, o.buildPost(res, sessionID, model))
}

func (o *observer) publish(kind capsule.Kind, sessionID string, body any) {
	o.s.cfg.Publisher.Publish(capsule.Event{Kind: kind, RequestID: o.reqID, SessionID: sessionID, Sandbox: o.sandbox, Body: body})
}

// buildPre parses the captured request. It returns the event, the session
// id the pair is keyed on, and the request's model.
func (o *observer) buildPre() (*capsule.PreEvent, string, string) {
	o.reqMu.Lock()
	o.reqClosed = true
	body, truncated, reserved := o.reqBuf, o.reqTruncated, o.reqReserved
	o.reqBuf = nil
	o.reqMu.Unlock()
	defer o.s.release(reserved)

	var req parsedRequest
	var model string
	if !truncated {
		if r, err := parseRequest(body); err == nil {
			req, model = r, r.Model
		} else {
			model = sniffModel(body)
		}
	} else {
		model = sniffModel(body)
	}
	sessionID := strings.TrimSpace(o.header.Get(SessionHeader))
	if sessionID == "" {
		sessionID = req.SessionID
	}
	if sessionID == "" {
		sessionID = "wm:" + o.sandbox
	}
	id := fromName(o.sandbox)
	if o.s.cfg.Resolver != nil {
		id = o.s.cfg.Resolver.Resolve(o.sandbox)
		id.Sandbox = o.sandbox
	}
	o.identity = id
	msgs := o.s.shaper.messages(req.Messages)
	if msgs == nil {
		msgs = []capsule.Message{}
	}
	return &capsule.PreEvent{
		RequestID: o.reqID,
		Model:     model,
		Messages:  msgs,
		User:      o.s.cfg.UserEmail,
		SessionID: sessionID,
		Caller:    o.caller(),
		Request:   o.requestContext(),
	}, sessionID, model
}

// consumeResponse feeds the captured response to the right parser until
// the exchange ends.
func (o *observer) consumeResponse() *parsedResponse {
	res := &parsedResponse{}
	o.respMu.Lock()
	ct, enc := o.contentType, o.encoding
	o.respMu.Unlock()
	mt, _, _ := mime.ParseMediaType(ct)
	max := int(o.s.cfg.CaptureMax / 4)
	switch {
	case mt == "text/event-stream" && (enc == "" || enc == "identity"):
		p := newSSEParser(res, max)
		for b := range o.respCh {
			p.Write(b)
			o.s.release(int64(len(b)))
		}
		p.Close()
	case enc == "" || enc == "identity" || enc == "gzip":
		var buf bytes.Buffer
		var reserved int64
		for b := range o.respCh {
			buf.Write(b)
			reserved += int64(len(b))
		}
		defer o.s.release(reserved)
		if o.respTruncated.Load() {
			break
		}
		data := buf.Bytes()
		if enc == "gzip" {
			zr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				break
			}
			data, err = io.ReadAll(io.LimitReader(zr, int64(max)+1))
			if err != nil || len(data) > max {
				o.truncateResponse()
				break
			}
		}
		parseJSONResponse(data, res, max)
	default:
		// Another encoding: metadata only.
		for b := range o.respCh {
			o.s.release(int64(len(b)))
		}
	}
	return res
}

func (o *observer) buildPost(res *parsedResponse, sessionID, reqModel string) *capsule.PostEvent {
	o.endMu.Lock()
	end, cancelled := o.end, o.cancelled
	failType, failMsg := o.failType, o.failMsg
	o.endMu.Unlock()
	o.respMu.Lock()
	status := o.status
	o.respMu.Unlock()

	model := reqModel
	if model == "" {
		model = res.Model
	}
	ev := &capsule.PostEvent{
		RequestID:     o.reqID,
		Model:         model,
		DurationMs:    end.Sub(o.start).Milliseconds(),
		Provider:      "anthropic",
		ProviderModel: res.Model,
		SessionID:     sessionID,
		Caller:        o.caller(),
		Request:       o.requestContext(),
	}
	if p := res.Usage.prompt(); p > 0 || res.Usage.OutputTokens > 0 {
		ev.PromptTokens = p
		ev.CompletionTokens = res.Usage.OutputTokens
		ev.TotalTokens = p + res.Usage.OutputTokens
	}
	truncated := o.respTruncated.Load()
	readErr := o.readErr.Load()
	switch {
	case failType != "":
		ev.ErrorCode, ev.ErrorMessage = failType, failMsg
	case status != 0 && (status < 200 || status > 299):
		ev.ErrorCode = res.ErrType
		if ev.ErrorCode == "" {
			ev.ErrorCode = fmt.Sprintf("http_%d", status)
		}
		ev.ErrorMessage = res.ErrMessage
	case res.ErrType != "":
		ev.ErrorCode, ev.ErrorMessage = res.ErrType, res.ErrMessage
	case cancelled && !res.Stopped:
		ev.ErrorCode = "client_cancelled"
	case readErr != nil && !res.Stopped:
		ev.ErrorCode, ev.ErrorMessage = "upstream_reset", *readErr
	case status == 0:
		ev.ErrorCode = "upstream_reset"
	case !res.Stopped && !truncated:
		ev.ErrorCode = "upstream_reset"
	default:
		ev.Success = true
	}
	if ev.Success {
		ev.Answer = o.s.shaper.text(res.Answer.String())
	}
	if ev.ErrorMessage != "" {
		ev.ErrorMessage = o.s.shaper.errMessage(ev.ErrorMessage)
	}
	return ev
}

func (o *observer) caller() *capsule.Caller {
	return &capsule.Caller{
		KeyAlias:     KeyAlias,
		UserEmail:    o.s.cfg.UserEmail,
		UserAgent:    o.header.Get("User-Agent"),
		EndUserID:    o.sandbox,
		ProjectAlias: o.identity.Project,
	}
}

func (o *observer) requestContext() *capsule.RequestContext {
	h := map[string]string{}
	for k, v := range map[string]string{
		"x-workingman-sandbox": o.sandbox,
		"x-workingman-session": o.identity.Session,
		"x-workingman-kind":    o.identity.Kind,
		"x-workingman-project": o.identity.Project,
		"x-workingman-task":    o.identity.Task,
	} {
		if v != "" && capsule.SafeHeaderName(k) {
			h[k] = v
		}
	}
	return &capsule.RequestContext{
		GatewayName: o.s.cfg.GatewayName,
		Host:        o.host,
		RequestID:   o.clientRQ,
		Headers:     h,
	}
}
