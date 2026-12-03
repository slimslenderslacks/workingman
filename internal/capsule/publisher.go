package capsule

import (
	"context"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
)

// Defaults for [PublisherConfig].
const (
	DefaultQueue          = 2048
	DefaultWorkers        = 4
	DefaultBreakerFails   = 20
	DefaultBreakerPause   = 30 * time.Second
	droppedPreMemory      = 10 * time.Minute
	droppedPreCompactSize = 4096
)

// Drop reasons, the keys of [Stats.Dropped].
const (
	DropQueueFull   = "queue_full"
	DropBreakerOpen = "breaker_open"
	DropPairDropped = "pair_dropped" // a post whose pre was dropped or failed
	DropShutdown    = "shutdown"
	DropClosed      = "closed" // published after Close
)

// Auditor is the audit log the publisher writes capsule_llm_deny and
// capsule_unavailable to. *audit.Logger satisfies it.
type Auditor interface {
	Log(event string, kv ...string)
}

// PublisherConfig configures a [Publisher].
type PublisherConfig struct {
	// Sender sends one event; normally a *Client. Required.
	Sender Sender
	// Queue is the total queue size, split evenly across the shards.
	// Default DefaultQueue.
	Queue int
	// Workers is the number of shards, one sending goroutine each. Default
	// DefaultWorkers.
	Workers int
	// BreakerFails is how many consecutive failed events open the circuit
	// breaker. Default DefaultBreakerFails.
	BreakerFails int
	// BreakerPause is how long an open breaker drops events before letting
	// one probe through. Default DefaultBreakerPause.
	BreakerPause time.Duration
	// Audit receives capsule_llm_deny and capsule_unavailable. Optional.
	Audit Auditor
	// OnDeny, when set, is called (from a worker) for every deny verdict.
	OnDeny func(ev Event, v Verdict)

	now func() time.Time
}

// Stats is a snapshot of the publisher's counters.
type Stats struct {
	Sent        uint64
	Failed      uint64
	Denied      uint64
	Dropped     map[string]uint64
	QueueDepth  int
	BreakerOpen bool
}

// Publisher queues events and sends them in the background. Publish never
// blocks and never fails the caller. It is safe for concurrent use.
type Publisher struct {
	cfg    PublisherConfig
	shards []chan Event
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc

	closeMu sync.RWMutex
	closed  bool

	sent, failed, denied atomic.Uint64
	dropMu               sync.Mutex
	dropped              map[string]uint64

	// droppedPre remembers the requestIds of pre events that were dropped
	// or failed, so their post is dropped as well.
	preMu      sync.Mutex
	droppedPre map[string]time.Time

	brMu      sync.Mutex
	fails     int
	openUntil time.Time // zero when closed
	probing   bool      // a half-open probe is in flight
	brAudited bool      // capsule_unavailable written for this open
	breakerOn atomic.Bool
}

// NewPublisher starts cfg.Workers sending goroutines. Stop them with
// [Publisher.Close].
func NewPublisher(cfg PublisherConfig) *Publisher {
	if cfg.Workers <= 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.Queue <= 0 {
		cfg.Queue = DefaultQueue
	}
	if cfg.BreakerFails <= 0 {
		cfg.BreakerFails = DefaultBreakerFails
	}
	if cfg.BreakerPause <= 0 {
		cfg.BreakerPause = DefaultBreakerPause
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	per := cfg.Queue / cfg.Workers
	if per < 1 {
		per = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Publisher{
		cfg:        cfg,
		shards:     make([]chan Event, cfg.Workers),
		ctx:        ctx,
		cancel:     cancel,
		dropped:    map[string]uint64{},
		droppedPre: map[string]time.Time{},
	}
	for i := range p.shards {
		p.shards[i] = make(chan Event, per)
		p.wg.Add(1)
		go p.work(p.shards[i])
	}
	return p
}

// shardFor picks the shard for a session, so that session's events stay in
// order. Events without a session are spread by requestId.
func (p *Publisher) shardFor(ev Event) chan Event {
	key := ev.SessionID
	if key == "" {
		key = ev.RequestID
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return p.shards[h.Sum32()%uint32(len(p.shards))]
}

// Publish queues ev without blocking. It reports whether ev was queued; a
// false is already counted in [Stats.Dropped].
func (p *Publisher) Publish(ev Event) bool {
	p.closeMu.RLock()
	defer p.closeMu.RUnlock()
	if p.closed {
		p.drop(ev, DropClosed)
		return false
	}
	if ev.Kind == KindPost && p.preWasDropped(ev.RequestID) {
		p.drop(ev, DropPairDropped)
		return false
	}
	if p.breakerOpen() {
		p.drop(ev, DropBreakerOpen)
		return false
	}
	select {
	case p.shardFor(ev) <- ev:
		return true
	default:
		p.drop(ev, DropQueueFull)
		return false
	}
}

// work sends the events of one shard, in order.
func (p *Publisher) work(ch chan Event) {
	defer p.wg.Done()
	for ev := range ch {
		if p.ctx.Err() != nil {
			p.drop(ev, DropShutdown)
			continue
		}
		if ev.Kind == KindPost && p.preWasDropped(ev.RequestID) {
			p.drop(ev, DropPairDropped)
			continue
		}
		probe, ok := p.admit()
		if !ok {
			p.drop(ev, DropBreakerOpen)
			continue
		}
		v, err := p.cfg.Sender.Send(p.ctx, ev)
		p.record(err, probe)
		if err != nil {
			p.failed.Add(1)
			if ev.Kind == KindPre {
				p.markPreDropped(ev.RequestID)
			}
			continue
		}
		p.sent.Add(1)
		if ev.Kind == KindPre && v.Deny() {
			p.denied.Add(1)
			if p.cfg.Audit != nil {
				p.cfg.Audit.Log("capsule_llm_deny",
					"sandbox", ev.Sandbox,
					"session", ev.SessionID,
					"request_id", ev.RequestID,
					"reason", audit.Redact(v.DenyReason()))
			}
			if p.cfg.OnDeny != nil {
				p.cfg.OnDeny(ev, v)
			}
		}
	}
}

// drop counts ev as dropped for reason, and remembers a dropped pre so its
// post goes too.
func (p *Publisher) drop(ev Event, reason string) {
	p.dropMu.Lock()
	p.dropped[reason]++
	p.dropMu.Unlock()
	if ev.Kind == KindPre {
		p.markPreDropped(ev.RequestID)
	}
}

func (p *Publisher) markPreDropped(id string) {
	if id == "" {
		return
	}
	now := p.cfg.now()
	p.preMu.Lock()
	defer p.preMu.Unlock()
	if len(p.droppedPre) >= droppedPreCompactSize {
		for k, t := range p.droppedPre {
			if now.Sub(t) > droppedPreMemory {
				delete(p.droppedPre, k)
			}
		}
		if len(p.droppedPre) >= droppedPreCompactSize {
			// Still full of recent entries: forget the lot rather than grow
			// without bound. At worst a few orphan posts reach Capsule.
			p.droppedPre = map[string]time.Time{}
		}
	}
	p.droppedPre[id] = now
}

// preWasDropped reports (and forgets) whether id's pre was dropped. Each
// pre has one post, so the entry is not needed afterwards.
func (p *Publisher) preWasDropped(id string) bool {
	if id == "" {
		return false
	}
	p.preMu.Lock()
	defer p.preMu.Unlock()
	if _, ok := p.droppedPre[id]; ok {
		delete(p.droppedPre, id)
		return true
	}
	return false
}

// breakerOpen reports whether the breaker is open and its pause has not
// yet run out; Publish drops events then without queueing them.
func (p *Publisher) breakerOpen() bool {
	p.brMu.Lock()
	defer p.brMu.Unlock()
	return !p.openUntil.IsZero() && p.cfg.now().Before(p.openUntil)
}

// admit decides whether a worker may send now. With the breaker closed it
// may. Open and paused, it may not. Open past its pause, exactly one event
// is let through as the probe.
func (p *Publisher) admit() (probe, ok bool) {
	p.brMu.Lock()
	defer p.brMu.Unlock()
	if p.openUntil.IsZero() {
		return false, true
	}
	if p.cfg.now().Before(p.openUntil) || p.probing {
		return false, false
	}
	p.probing = true
	return true, true
}

// record updates the breaker after one send.
func (p *Publisher) record(err error, probe bool) {
	p.brMu.Lock()
	defer p.brMu.Unlock()
	if probe {
		p.probing = false
	}
	if err == nil {
		p.fails = 0
		p.openUntil = time.Time{}
		p.brAudited = false
		p.breakerOn.Store(false)
		return
	}
	p.fails++
	if probe || p.fails >= p.cfg.BreakerFails {
		p.openUntil = p.cfg.now().Add(p.cfg.BreakerPause)
		p.breakerOn.Store(true)
		if !p.brAudited && p.cfg.Audit != nil {
			p.cfg.Audit.Log("capsule_unavailable", "error", audit.Redact(err.Error()))
		}
		p.brAudited = true
	}
}

// Stats returns the current counters.
func (p *Publisher) Stats() Stats {
	s := Stats{
		Sent:        p.sent.Load(),
		Failed:      p.failed.Load(),
		Denied:      p.denied.Load(),
		Dropped:     map[string]uint64{},
		BreakerOpen: p.breakerOn.Load(),
	}
	p.dropMu.Lock()
	for k, v := range p.dropped {
		s.Dropped[k] = v
	}
	p.dropMu.Unlock()
	for _, ch := range p.shards {
		s.QueueDepth += len(ch)
	}
	return s
}

// Close stops accepting events and sends what is queued until ctx ends.
// Whatever is still queued then is dropped and counted as shutdown; an
// in-flight send is cancelled. Close returns ctx's error when it had to cut
// the drain short, and is safe to call more than once.
func (p *Publisher) Close(ctx context.Context) error {
	p.closeMu.Lock()
	if !p.closed {
		p.closed = true
		for _, ch := range p.shards {
			close(ch)
		}
	}
	p.closeMu.Unlock()
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
		p.cancel()
		return nil
	case <-ctx.Done():
		p.cancel()
		<-done
		return ctx.Err()
	}
}
