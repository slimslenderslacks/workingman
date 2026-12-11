package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/acpchat"
	"github.com/slimslenderslacks/work/internal/acpclient"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/session"
)

// Session prompt delivery.
//
// A post-office message addressed to "session:<session-id>" (see
// postoffice.SessionRecipient) is a prompt for that live ACP session. The
// daemon delivers it into <sessions-root>/<session-id>/agent.sock as a new
// session/prompt turn. The rules:
//
//   - Pickup. The daemon watches the post-office inbox and outbox
//     (Store.Watch) and rescans on every change and every poll. Each open
//     message with a session: recipient and no claim yet is taken once; the
//     ids taken are tracked so a message is never delivered twice by this
//     daemon. Nothing else is persisted: a restarted daemon re-reads the
//     inbox and takes every unclaimed session prompt again. A prompt is
//     claimed delivered before it is sent, so one that was in flight when the
//     daemon stopped is not sent again.
//   - Sender. The sender is re-checked with postoffice.MaySendSessionPrompt
//     (the operator, the wolf, the workingman agent, plus
//     WithSessionPromptSenders), as post-office already did at send time.
//     Otherwise: rejected, reason "sender not allowed". A malformed
//     recipient is rejected with "malformed recipient", and a message that is
//     not a request (postoffice.SessionPromptKind) with "not a request"
//     (see reject for how those are claimed).
//   - Liveness. Only a live session gets a prompt: session.json exists with
//     status running, agent.sock exists, and the session is tracked by this
//     daemon or is one of the persistent kinds (wolf, workingman, step-up,
//     sleepy-head, concierge). A session that is still starting and tracked
//     waits; an unknown, ended or failed one is rejected at once with
//     "session not live", and so is every prompt still queued for a session
//     that ends.
//   - Idle versus mid-turn. A prompt for a session that is mid-turn is
//     queued, not rejected: each session has one FIFO queue and one delivery
//     at a time, and the head is sent when the session is next idle between
//     turns. Idle means prompt_count is at least 1 and the opening turn has
//     ended (the opening prompt is never this path's to send), and no turn is
//     open: the session's stream.log, which records every client's
//     session/prompt (acpclient.PromptRecordMethod) and every agent answer,
//     has no prompt without an answer, and the daemon's own attachment
//     (acpchat, which observes turns any client starts) has not seen another
//     client's turn begin without ending. Observed turn ends wake the queue.
//     A queued prompt expires per its own expiry: post-office's expirer
//     claims it expired, and the daemon drops it (as it drops one the sender
//     cancels).
//   - Delivery. The daemon attaches with acpchat, adopting the existing ACP
//     session (never session/new), claims the message delivered
//     (postoffice.DeliveredResolution), bumps prompt_count in session.json,
//     and sends the body as a session/prompt whose _meta carries the sender
//     attribution (acpclient.MetaSender, acpclient.MetaInjected), so the
//     injected turn shows in the target's stream.log. It stays attached until
//     the queue is empty and disconnects at the end of the last turn; for a
//     one-shot session the wrapper exits when its last client leaves, which
//     is fine once that turn has ended.
//   - Outcome. Every prompt the daemon takes ends with a Store.Claim:
//     delivered, or rejected with the reason, which the sender sees through
//     check_response / wait_for_response. Expired and cancelled ones are
//     claimed by post-office.
//   - Audit. session_prompt_queued when a prompt is accepted for delivery,
//     session_prompt_injected sender=<display> target=<session-id> msg=<id>
//     when it is sent, session_prompt_rejected ... reason=<why>,
//     session_prompt_dropped ... outcome=<expired|cancelled> for one closed
//     while queued, and session_prompt_turn_error ... err=<cause> for an
//     injected turn that failed. The body is never logged.
//
// A turn that starts in the moment between the idle check and the send can
// still overlap the injected one; the bridge serializes the frames, and the
// agent sees two prompts back to back.

// Session prompt reasons, as the sender sees them in Resolution.Reason.
const (
	sessionPromptNotLive      = "session not live"
	sessionPromptNotAllowed   = "sender not allowed"
	sessionPromptMalformed    = "malformed recipient"
	sessionPromptNotARequest  = "not a request"
	defaultSessionPromptPoll  = time.Second
	sessionPromptConnectLimit = 30 * time.Second
)

// SessionPromptConversation is what delivery needs of an attached session;
// *acpchat.Conversation implements it.
type SessionPromptConversation interface {
	Ask(ctx context.Context, text string, opts ...acpchat.AskOption) (string, error)
	Events() <-chan acpchat.Event
	Close() error
}

// sessionPromptAttachFunc joins a session; acpchat.Attach in production.
type sessionPromptAttachFunc func(ctx context.Context, ref string, opts acpchat.Options) (SessionPromptConversation, error)

func acpchatSessionPromptAttach(ctx context.Context, ref string, opts acpchat.Options) (SessionPromptConversation, error) {
	return acpchat.Attach(ctx, ref, opts)
}

// WithSessionPromptSenders names further agent kinds or sandbox names that
// may prompt another session, beyond the operator, the wolf and the
// workingman agent: the daemon's copy of post-office's
// --session-prompt-senders.
func WithSessionPromptSenders(extra []string) Option {
	return func(d *Daemon) { d.sessionPrompts.senders = append([]string(nil), extra...) }
}

// sessionPromptState is the Daemon's session prompt configuration, test
// seams and, once started, the deliverer.
type sessionPromptState struct {
	senders []string
	// dir overrides the post-office directory, attach the acpchat seam and
	// poll the rescan / idle re-check period (<= 0 means the default).
	dir    string
	attach sessionPromptAttachFunc
	poll   time.Duration
	p      *sessionPrompter
}

// persistentPromptKinds are the kinds whose sessions may be prompted without
// the daemon tracking them: long-lived agents a human or the wolf talks to.
var persistentPromptKinds = map[string]bool{
	agent.WolfAgent.String():       true,
	agent.WorkingmanAgent.String(): true,
	agent.StepUpAgent.String():     true,
	agent.SleepyHeadAgent.String(): true,
	agent.ConciergeAgent.String():  true,
}

// sessionPrompter delivers session prompts; see the comment at the top of
// this file.
type sessionPrompter struct {
	d        *Daemon
	store    *postoffice.Store
	sessions session.Store
	attach   sessionPromptAttachFunc
	poll     time.Duration

	mu     sync.Mutex
	taken  map[string]bool                // message ids queued, in flight or rejected
	queues map[string]*sessionPromptQueue // by target session id
}

// sessionPromptQueue is one session's FIFO of accepted prompts, drained by
// its own worker goroutine, which exists while the queue is non-empty.
type sessionPromptQueue struct {
	msgs []postoffice.Message
	wake chan struct{}
}

func (q *sessionPromptQueue) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// beginSessionPrompts starts session prompt delivery. It is a no-op without
// a post-office directory or a sessions root; a store that cannot be opened
// is audit-logged and never fatal.
func (d *Daemon) beginSessionPrompts(ctx context.Context) {
	dir := d.sessionPrompts.dir
	if dir == "" {
		dir = d.postOfficeDir()
	}
	root := d.sessionsRootOrEmpty()
	if dir == "" || root == "" {
		return
	}
	store, err := postoffice.Open(dir)
	if err != nil {
		d.audit.Log("session_prompt_error", "dir", dir, "err", err.Error())
		return
	}
	p := &sessionPrompter{
		d: d, store: store, sessions: session.Store{Root: root},
		attach: d.sessionPrompts.attach,
		poll:   orDefaultDuration(d.sessionPrompts.poll, defaultSessionPromptPoll),
		taken:  map[string]bool{}, queues: map[string]*sessionPromptQueue{},
	}
	if p.attach == nil {
		p.attach = acpchatSessionPromptAttach
	}
	d.sessionPrompts.p = p
	if !d.beginHandler() {
		return
	}
	// The watch starts before the first scan so nothing in between is lost.
	changes := store.Watch(ctx, p.poll, postoffice.DirInbox, postoffice.DirOutbox)
	go func() {
		defer d.handlers.Done()
		p.scan()
		for range changes {
			p.scan()
		}
	}()
}

// scan rescans the inbox: it takes each new session prompt, and wakes every
// queue so a prompt cancelled or expired meanwhile is noticed.
func (p *sessionPrompter) scan() {
	open, err := p.store.ListOpen()
	if err != nil {
		p.d.audit.Log("session_prompt_error", "err", err.Error())
		return
	}
	present := make(map[string]bool, len(open))
	for _, m := range open {
		present[m.ID] = true
		if !postoffice.IsSessionRecipient(m.Recipient) {
			continue
		}
		p.mu.Lock()
		taken := p.taken[m.ID]
		p.taken[m.ID] = true
		p.mu.Unlock()
		if taken {
			continue
		}
		if _, claimed, err := p.store.Claimed(m.ID); err != nil || claimed {
			continue // closed already (cancelled, expired, or by a previous run)
		}
		p.route(m)
	}
	p.mu.Lock()
	for id := range p.taken {
		if !present[id] {
			delete(p.taken, id)
		}
	}
	for _, q := range p.queues {
		q.poke()
	}
	p.mu.Unlock()
}

// route applies the rejection rules to a newly taken prompt and queues it
// for its session.
func (p *sessionPrompter) route(m postoffice.Message) {
	id, ok := m.ToSession()
	switch {
	case !ok:
		p.reject(m, m.Recipient, sessionPromptMalformed)
		return
	case m.Kind != postoffice.SessionPromptKind:
		p.reject(m, id, sessionPromptNotARequest)
		return
	case !postoffice.MaySendSessionPrompt(m.From, p.d.sessionPrompts.senders):
		p.reject(m, id, sessionPromptNotAllowed)
		return
	case m.Expired(time.Now()):
		return // post-office's expirer claims it
	}
	if _, state := p.liveness(id); state == sessionDead {
		p.reject(m, id, sessionPromptNotLive)
		return
	}
	p.mu.Lock()
	q, running := p.queues[id]
	if !running {
		q = &sessionPromptQueue{wake: make(chan struct{}, 1)}
		p.queues[id] = q
	}
	q.msgs = append(q.msgs, m)
	ahead := len(q.msgs) - 1
	p.mu.Unlock()
	p.d.audit.Log("session_prompt_queued", p.fields(m, id, "ahead", strconv.Itoa(ahead))...)
	if running {
		q.poke()
		return
	}
	if !p.d.beginHandler() {
		return
	}
	go func() {
		defer p.d.handlers.Done()
		p.drain(id, q)
	}()
}

func (p *sessionPrompter) fields(m postoffice.Message, target string, kv ...string) []string {
	return append([]string{"sender", m.From.Display(), "target", target, "msg", m.ID}, kv...)
}

// reject claims m rejected with reason and audits it. A message that is not
// a well-formed session prompt cannot be claimed rejected (Message.Allows):
// a request is answered "rejected: <reason>" instead, so its sender still
// learns why, and a notification is left to expire.
func (p *sessionPrompter) reject(m postoffice.Message, target, reason string) {
	p.d.audit.Log("session_prompt_rejected", p.fields(m, target, "reason", reason)...)
	r := postoffice.RejectedResolution(m.ID, reason)
	if !m.Allows(r.Outcome) {
		if m.Kind != postoffice.KindRequest {
			return
		}
		r = postoffice.Resolution{ID: m.ID, Outcome: postoffice.OutcomeAnswered, Response: "rejected: " + reason, Responder: r.Responder}
	}
	if _, err := p.store.Claim(r); err != nil && !errors.Is(err, postoffice.ErrAlreadyClosed) {
		p.d.audit.Log("session_prompt_error", p.fields(m, target, "err", err.Error())...)
	}
}

// Liveness of a target session.
type sessionLiveness int

const (
	sessionDead     sessionLiveness = iota // unknown, ended or failed: reject
	sessionStarting                        // tracked and not running yet: wait
	sessionLive
)

// liveness reads session.json for id and applies the liveness rule.
func (p *sessionPrompter) liveness(id string) (session.Session, sessionLiveness) {
	rec, err := p.sessions.Read(id)
	if err != nil {
		return session.Session{}, sessionDead
	}
	tracked := p.d.tracksSessionID(id)
	if !tracked && !persistentPromptKinds[rec.Kind] {
		return rec, sessionDead
	}
	switch rec.Status {
	case session.StatusRunning:
	case session.StatusStarting:
		if tracked {
			return rec, sessionStarting
		}
		return rec, sessionDead
	default:
		return rec, sessionDead
	}
	if _, err := os.Stat(p.sessions.SocketPath(id)); err != nil {
		return rec, sessionDead
	}
	return rec, sessionLive
}

// tracksSessionID reports whether a session with this id is tracked by the
// daemon, under any key.
func (d *Daemon) tracksSessionID(id string) bool {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for _, e := range d.sessions {
		if e.sess != nil && e.sess.Name() == id {
			return true
		}
	}
	return false
}

// drain is one session's worker: it delivers the queue's prompts in order,
// one at a time, each when the session is idle, and returns once the queue is
// empty (removing it), the session is gone (rejecting what is left) or the
// daemon stops. Its attachment is closed on return: the end-of-turn
// disconnect.
func (p *sessionPrompter) drain(id string, q *sessionPromptQueue) {
	w := &promptWorker{p: p, id: id, q: q}
	defer w.detach()
	ticker := time.NewTicker(p.poll)
	defer ticker.Stop()
	for {
		m, ok := w.head()
		if !ok {
			return
		}
		ready, done := w.step(m)
		if done {
			return
		}
		if ready {
			continue
		}
		select {
		case <-p.d.ctx.Done():
			return
		case <-q.wake:
		case <-ticker.C:
		case ev, ok := <-w.events:
			w.observe(ev, ok)
		}
	}
}

// promptWorker is drain's state for one session.
type promptWorker struct {
	p  *sessionPrompter
	id string
	q  *sessionPromptQueue

	conv   SessionPromptConversation
	events <-chan acpchat.Event // nil until attached
	gone   bool                 // the attachment saw the session end
	// foreign is true between another client's turn text and its end.
	foreign bool
	log     *turnLog
}

// head returns the first queued prompt, or removes the empty queue.
func (w *promptWorker) head() (postoffice.Message, bool) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	if len(w.q.msgs) == 0 {
		delete(w.p.queues, w.id)
		return postoffice.Message{}, false
	}
	return w.q.msgs[0], true
}

func (w *promptWorker) pop() {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	if len(w.q.msgs) > 0 {
		w.q.msgs = w.q.msgs[1:]
	}
}

// step tries to deliver m. ready is true when the worker should look at the
// queue again at once (m was delivered or dropped); done when it should stop.
// Neither means: wait for the session.
func (w *promptWorker) step(m postoffice.Message) (ready, done bool) {
	p := w.p
	if w.closed(m) {
		w.pop()
		return true, false
	}
	rec, state := p.liveness(w.id)
	if w.gone {
		state = sessionDead
	}
	switch state {
	case sessionDead:
		w.rejectAll()
		return false, true
	case sessionStarting:
		return false, false
	}
	if rec.PromptCount == 0 {
		return false, false // not primed yet
	}
	if w.conv == nil && !w.attachTo() {
		if w.gone {
			w.rejectAll()
			return false, true
		}
		return false, false
	}
	if w.busy(rec) {
		return false, false
	}

	if _, err := p.store.Claim(postoffice.DeliveredResolution(m.ID)); err != nil {
		// Cancelled or expired meanwhile: post-office closed it.
		w.pop()
		if !errors.Is(err, postoffice.ErrAlreadyClosed) {
			p.d.audit.Log("session_prompt_error", p.fields(m, w.id, "err", err.Error())...)
		}
		return true, false
	}
	w.pop()
	if err := bumpPromptCount(p.sessions, w.id); err != nil {
		p.d.audit.Log("session_prompt_error", p.fields(m, w.id, "err", err.Error())...)
	}
	p.d.audit.Log("session_prompt_injected", p.fields(m, w.id)...)

	// As in prime: the turn runs under its own context, and a stopping daemon
	// closes the conversation instead of cancelling the turn.
	stop := context.AfterFunc(p.d.ctx, func() { _ = w.conv.Close() })
	defer stop()
	_, err := w.conv.Ask(context.Background(), m.Body, acpchat.WithMeta(sessionPromptMeta(m)))
	switch {
	case err == nil, errors.Is(err, acpchat.ErrRefused):
	case p.d.ctx.Err() != nil:
		return false, true
	default:
		p.d.audit.Log("session_prompt_turn_error", p.fields(m, w.id, "err", err.Error())...)
		if errors.Is(err, acpchat.ErrSessionGone) || errors.Is(err, acpchat.ErrClosed) {
			w.gone = true
		}
	}
	return true, false
}

// closed reports whether m was closed by someone else (the sender cancelled
// it, post-office expired it) while queued, auditing the drop.
func (w *promptWorker) closed(m postoffice.Message) bool {
	var outcome postoffice.Outcome
	if r, ok, err := w.p.store.Claimed(m.ID); err == nil && ok {
		outcome = r.Outcome
	} else if d, ok, err := w.p.store.Done(m.ID); err == nil && ok {
		outcome = d.Resolution.Outcome
	} else if m.Expired(time.Now()) {
		outcome = postoffice.OutcomeExpired // the expirer is about to claim it
	} else {
		return false
	}
	w.p.d.audit.Log("session_prompt_dropped", w.p.fields(m, w.id, "outcome", string(outcome))...)
	return true
}

// rejectAll rejects every queued prompt: the session is not live.
func (w *promptWorker) rejectAll() {
	w.p.mu.Lock()
	msgs := w.q.msgs
	w.q.msgs = nil
	delete(w.p.queues, w.id)
	w.p.mu.Unlock()
	for _, m := range msgs {
		if _, claimed, _ := w.p.store.Claimed(m.ID); claimed {
			continue
		}
		w.p.reject(m, w.id, sessionPromptNotLive)
	}
}

// attachTo joins the session's existing ACP session. It reports false when
// it could not; w.gone is set when the session is over.
func (w *promptWorker) attachTo() bool {
	conv, err := w.p.attach(w.p.d.ctx, w.p.sessions.Dir(w.id), acpchat.Options{
		Root:           w.p.sessions.Root,
		ConnectTimeout: sessionPromptConnectLimit,
		// Adopt the session's own ACP session; never session/new.
		CreateIfMissing: false,
		OnPermission: func(context.Context, acpchat.PermissionRequest) acpchat.PermissionDecision {
			return acpchat.PermissionDecision{}
		},
	})
	if err != nil {
		if errors.Is(err, acpchat.ErrSessionGone) {
			w.gone = true
		} else if w.p.d.ctx.Err() == nil {
			w.p.d.audit.Log("session_prompt_error", "target", w.id, "err", err.Error())
		}
		return false
	}
	w.conv = conv
	// Subscribe at once: Events records only from the first call on.
	w.events = conv.Events()
	return true
}

func (w *promptWorker) detach() {
	if w.conv != nil {
		_ = w.conv.Close()
	}
}

// observe tracks other clients' turns on the attachment.
func (w *promptWorker) observe(ev acpchat.Event, ok bool) {
	switch {
	case !ok || ev.Kind == acpchat.EventGone:
		w.gone = true
		w.events = nil
	case ev.Own:
	case ev.Kind == acpchat.EventText:
		w.foreign = true
	case ev.Kind == acpchat.EventTurnEnd:
		w.foreign = false
	}
}

// busy reports whether the session is mid-turn, or has not finished its
// opening turn: see "Idle versus mid-turn" at the top of this file.
func (w *promptWorker) busy(rec session.Session) bool {
	// Take whatever the attachment has already seen first.
	for drained := false; !drained && w.events != nil; {
		select {
		case ev, ok := <-w.events:
			w.observe(ev, ok)
		default:
			drained = true
		}
	}
	if w.foreign {
		return true
	}
	path := rec.LogPath
	if path == "" {
		path = filepath.Join(w.p.sessions.Dir(w.id), "stream.log") // acpwrapper.LogName
	}
	if w.log == nil || w.log.path != path {
		w.log = &turnLog{path: path, pending: map[string]int{}}
	}
	if err := w.log.update(); err != nil {
		return true
	}
	return w.log.ended == 0 || w.log.open() > 0
}

// sessionPromptMeta is the injected prompt's _meta: who sent it, and that it
// was injected, which the bridge copies onto its stream.log record.
func sessionPromptMeta(m postoffice.Message) map[string]any {
	return map[string]any{acpclient.MetaSender: m.From.Display(), acpclient.MetaInjected: true}
}

// bumpPromptCount adds one to the session's prompt_count.
func bumpPromptCount(store session.Store, id string) error {
	for range 10 {
		rec, err := store.Read(id)
		if err != nil {
			return err
		}
		ok, err := store.CompareAndSwapPromptCount(id, rec.PromptCount, rec.PromptCount+1)
		if err != nil || ok {
			return err
		}
	}
	return fmt.Errorf("prompt_count of %s kept changing", id)
}

// turnLog follows a session's stream.log to tell whether a turn is open: a
// recorded client prompt (acpclient.PromptRecordMethod) is open until the
// agent answers its request id with a stopReason or an error. The bridge
// does not rewrite ids, so two clients can use the same one; pending counts
// per id, and an answer closes one. It reads only what was appended since
// the last update, and starts over if the file shrinks.
type turnLog struct {
	path    string
	off     int64
	partial []byte
	pending map[string]int // open prompts by request id
	ended   int            // prompt answers seen: turns that ended
}

func (l *turnLog) open() int {
	n := 0
	for _, c := range l.pending {
		n += c
	}
	return n
}

func (l *turnLog) update() error {
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < l.off {
		*l = turnLog{path: l.path, pending: map[string]int{}}
	}
	if _, err := f.Seek(l.off, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReader(f)
	for {
		chunk, err := br.ReadBytes('\n')
		l.off += int64(len(chunk))
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] != '\n' {
				l.partial = append(l.partial, chunk...)
			} else {
				line := chunk
				if len(l.partial) > 0 {
					line = append(l.partial, chunk...)
					l.partial = nil
				}
				l.line(line)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// line applies one stream.log line.
func (l *turnLog) line(line []byte) {
	if bytes.Contains(line, []byte(acpclient.PromptRecordMethod)) {
		var rec struct {
			Method string `json:"method"`
			Params struct {
				Request struct {
					ID json.RawMessage `json:"id"`
				} `json:"request"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Method == acpclient.PromptRecordMethod && len(rec.Params.Request.ID) > 0 {
			l.pending[string(rec.Params.Request.ID)]++
			return
		}
	}
	var fr struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result *struct {
			StopReason string `json:"stopReason"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &fr) != nil || len(fr.ID) == 0 || fr.Method != "" {
		return
	}
	id := string(fr.ID)
	switch {
	case fr.Result != nil && fr.Result.StopReason != "":
		// A prompt's answer, recorded or not (logs from before prompts were
		// recorded hold only the answers).
		l.ended++
	case len(fr.Error) > 0 && l.pending[id] > 0:
		l.ended++
	default:
		return
	}
	if l.pending[id] > 0 {
		l.pending[id]--
		if l.pending[id] == 0 {
			delete(l.pending, id)
		}
	}
}
