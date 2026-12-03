package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/capsule"
	"github.com/slimslenderslacks/work/internal/daemon"
	"github.com/slimslenderslacks/work/internal/llmproxy"
	"github.com/slimslenderslacks/work/internal/onepassword"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/session"
)

// llmProxyFlags are the daemon's --llm-proxy* and --capsule-* flags
// (docs/capsule-llm-proxy.md §12). Each defaults to its env var.
type llmProxyFlags struct {
	enabled    bool
	listen     string
	upstream   string
	credRef    string
	authHeader string
	fallback   string
	keyPath    string
	drain      time.Duration
	captureMax string

	capsuleEndpoint string
	capsuleTokenRef string
	gatewayName     string
	content         string
	redact          string
	maxContent      string
	queue           int
	workers         int
	timeout         time.Duration
}

// registerLLMProxyFlags adds the LLM proxy flags to fs, defaulting each to
// its env var through getenv.
func registerLLMProxyFlags(fs *flag.FlagSet, getenv func(string) string) *llmProxyFlags {
	f := &llmProxyFlags{}
	or := func(env, def string) string {
		if v := getenv(env); v != "" {
			return v
		}
		return def
	}
	fs.BoolVar(&f.enabled, "llm-proxy", getenv("WORKINGMAN_LLM_PROXY") == "1", "run the LLM proxy in the daemon (default false, or true when $WORKINGMAN_LLM_PROXY=1): every sandbox's ANTHROPIC_BASE_URL becomes its own http://host.docker.internal:<port>/s/<sandbox>/<token>, the proxy forwards to --llm-proxy-upstream with its own credential, and publishes each /v1/messages exchange to Capsule when --capsule-endpoint is set. A credential that can't be read, or a port that is taken, logs llm_proxy_disabled and the daemon runs without it. See docs/capsule-llm-proxy.md")
	fs.StringVar(&f.listen, "llm-proxy-listen", or("WORKINGMAN_LLM_PROXY_LISTEN", llmproxy.DefaultListen), "loopback host:port the LLM proxy listens on (default $WORKINGMAN_LLM_PROXY_LISTEN, else "+llmproxy.DefaultListen+"); non-loopback addresses are refused")
	fs.StringVar(&f.upstream, "llm-proxy-upstream", or("WORKINGMAN_LLM_PROXY_UPSTREAM", llmproxy.DefaultUpstream), "gateway the LLM proxy forwards to (default $WORKINGMAN_LLM_PROXY_UPSTREAM, else "+llmproxy.DefaultUpstream+")")
	fs.StringVar(&f.credRef, "llm-proxy-credential-ref", getenv("WORKINGMAN_LLM_PROXY_CREDENTIAL_REF"), "where the LLM proxy reads the gateway credential at start and on SIGHUP (default $WORKINGMAN_LLM_PROXY_CREDENTIAL_REF; required with --llm-proxy): op://vault/item/field (1Password, through the same service account as op-read), env:NAME, file:PATH (mode 0600), or passthrough (keep the client's)")
	fs.StringVar(&f.authHeader, "llm-proxy-auth-header", or("WORKINGMAN_LLM_PROXY_AUTH_HEADER", string(llmproxy.AuthBearer)), `how the LLM proxy presents the credential upstream: "authorization" (Bearer, default; $WORKINGMAN_LLM_PROXY_AUTH_HEADER) or "x-api-key"`)
	fs.StringVar(&f.fallback, "llm-proxy-fallback", or("WORKINGMAN_LLM_PROXY_FALLBACK", sbx.LLMProxyFallbackGateway), `what a launch does when the LLM proxy does not answer from inside its sandbox: "gateway" (default; $WORKINGMAN_LLM_PROXY_FALLBACK) uses the LLM gateway route and audits llm_proxy_bypassed, "fail" fails the launch`)
	fs.StringVar(&f.keyPath, "llm-proxy-key", "", "HMAC key file for the per-sandbox URL tokens (default ~/.workingman/llm-proxy/key, created 0600 on first start). Deleting it invalidates every URL; each sandbox gets a fresh one on its next launch")
	fs.DurationVar(&f.drain, "llm-proxy-drain", llmproxy.DefaultDrain, "on daemon stop, how long in-flight LLM requests get to finish")
	fs.StringVar(&f.captureMax, "llm-proxy-capture-max", "32MiB", "largest request body the LLM proxy captures for Capsule (the response cap is a quarter of it); larger calls are forwarded in full and their events are metadata only")
	fs.StringVar(&f.capsuleEndpoint, "capsule-endpoint", getenv("WORKINGMAN_CAPSULE_ENDPOINT"), "Capsule integration endpoint the LLM proxy publishes session events to (default $WORKINGMAN_CAPSULE_ENDPOINT); empty forwards without publishing. Ignored without --llm-proxy")
	fs.StringVar(&f.capsuleTokenRef, "capsule-token-ref", getenv("WORKINGMAN_CAPSULE_TOKEN_REF"), "where the Capsule integration token is read (default $WORKINGMAN_CAPSULE_TOKEN_REF): op://…, env:NAME or file:PATH. Unreadable means capsule_disabled; the proxy still forwards")
	fs.StringVar(&f.gatewayName, "capsule-gateway-name", getenv("WORKINGMAN_CAPSULE_GATEWAY_NAME"), "request.gatewayName on Capsule events (default $WORKINGMAN_CAPSULE_GATEWAY_NAME, else workingman@<hostname>)")
	fs.StringVar(&f.content, "capsule-content", or("WORKINGMAN_CAPSULE_CONTENT", string(llmproxy.ContentFull)), `what Capsule events carry: "full" message text (default; $WORKINGMAN_CAPSULE_CONTENT) or "metadata" (roles, tool names, tokens and timings only)`)
	fs.StringVar(&f.redact, "capsule-redact", or("WORKINGMAN_CAPSULE_REDACT", string(llmproxy.RedactOn)), `mask secret-looking strings in Capsule events: "on" (default; $WORKINGMAN_CAPSULE_REDACT) or "off"`)
	fs.StringVar(&f.maxContent, "capsule-max-content", "256KiB", "cap on each message's content in a Capsule event")
	fs.IntVar(&f.queue, "capsule-queue", capsule.DefaultQueue, "Capsule event queue size; a full queue drops events (counted), never blocks an LLM call")
	fs.IntVar(&f.workers, "capsule-workers", capsule.DefaultWorkers, "Capsule publishing workers (events of one session stay in order)")
	fs.DurationVar(&f.timeout, "capsule-timeout", capsule.DefaultTimeout, "timeout for one Capsule POST")
	return f
}

// llmProxyDeps are the daemon pieces the LLM proxy uses; tests replace them.
type llmProxyDeps struct {
	audit        *audit.Logger
	sessionsRoot string
	extraCA      []byte // the --extra-ca-certs bundle's PEM
	userEmail    string
	logf         func(format string, args ...any)
	// opResolver builds the 1Password resolver for op:// refs, on first use.
	opResolver func(ctx context.Context) (onepassword.Resolver, error)
	// transport overrides the upstream transport (tests).
	transport http.RoundTripper
	// healthInterval overrides the upstream readiness loop (tests: -1).
	healthInterval time.Duration
	// bypassScanEvery is how often session.json records are checked for
	// acp-wrapper's llm_proxy_bypassed; 0 means 5s.
	bypassScanEvery time.Duration
}

// llmProxyRuntime is the running LLM proxy, or the record of why it is off.
type llmProxyRuntime struct {
	flags    *llmProxyFlags
	srv      *llmproxy.Server
	pub      *capsule.Publisher
	listen   string // the bound address
	key      []byte
	disabled string // why --llm-proxy is set but the proxy is off
	capsule  daemon.CapsuleSnapshot
	bypassed atomic.Uint64

	stopOnce sync.Once
	stopBg   context.CancelFunc
	bgDone   chan struct{}
}

// startLLMProxy starts the LLM proxy when --llm-proxy is set. It never
// fails the daemon: any problem is audited as llm_proxy_disabled (or
// capsule_disabled) and the daemon runs on with today's routes. It returns
// nil when --llm-proxy is off.
func startLLMProxy(ctx context.Context, f *llmProxyFlags, deps llmProxyDeps) *llmProxyRuntime {
	a := deps.audit
	if !f.enabled {
		if strings.TrimSpace(f.capsuleEndpoint) != "" {
			fmt.Fprintln(os.Stderr, "orch: warning: --capsule-endpoint is set without --llm-proxy; ignoring it")
			a.Log("capsule_disabled", "reason", "--capsule-endpoint set without --llm-proxy")
		}
		return nil
	}
	rt := &llmProxyRuntime{flags: f}
	if deps.logf == nil {
		deps.logf = func(string, ...any) {}
	}
	disable := func(err error) *llmProxyRuntime {
		rt.disabled = audit.Redact(err.Error())
		fmt.Fprintln(os.Stderr, "orch: warning: LLM proxy disabled:", rt.disabled)
		a.Log("llm_proxy_disabled", "reason", rt.disabled)
		return rt
	}

	var opOnce sync.Once
	var op onepassword.Resolver
	var opErr error
	resolver := func() (onepassword.Resolver, error) {
		opOnce.Do(func() {
			if deps.opResolver == nil {
				opErr = errors.New("no 1Password client")
				return
			}
			op, opErr = deps.opResolver(ctx)
		})
		return op, opErr
	}
	parseRef := func(ref string) (llmproxy.CredentialLoader, bool, error) {
		if strings.HasPrefix(strings.TrimSpace(ref), "op://") {
			r, err := resolver()
			if err != nil {
				return nil, false, fmt.Errorf("1Password for %s: %w", ref, err)
			}
			return llmproxy.ParseCredentialRef(ref, r)
		}
		return llmproxy.ParseCredentialRef(ref, nil)
	}

	auth, err := llmproxy.ParseAuthHeader(f.authHeader)
	if err != nil {
		return disable(err)
	}
	content, err := llmproxy.ParseContentMode(f.content)
	if err != nil {
		return disable(err)
	}
	redact, err := llmproxy.ParseRedactMode(f.redact)
	if err != nil {
		return disable(err)
	}
	fallback, err := sbx.ParseLLMProxyFallback(f.fallback)
	if err != nil {
		return disable(err)
	}
	f.fallback = fallback
	captureMax, err := llmproxy.ParseSize(f.captureMax)
	if err != nil {
		return disable(fmt.Errorf("--llm-proxy-capture-max: %w", err))
	}
	maxContent, err := llmproxy.ParseSize(f.maxContent)
	if err != nil {
		return disable(fmt.Errorf("--capsule-max-content: %w", err))
	}
	if err := llmproxy.CheckListen(f.listen); err != nil {
		return disable(err)
	}
	keyPath := f.keyPath
	if keyPath == "" {
		if keyPath, err = llmproxy.DefaultKeyPath(); err != nil {
			return disable(err)
		}
	}
	key, err := llmproxy.LoadOrCreateKey(keyPath)
	if err != nil {
		return disable(err)
	}
	load, passthrough, err := parseRef(f.credRef)
	if err != nil {
		return disable(fmt.Errorf("--llm-proxy-credential-ref %s", err))
	}

	// Capsule publishing is optional: without it the proxy still forwards.
	rt.capsule = daemon.CapsuleSnapshot{Content: string(content), Redact: string(redact)}
	var pub *capsule.Publisher
	endpointHost := ""
	if ep := strings.TrimSpace(f.capsuleEndpoint); ep != "" {
		if u, err := url.Parse(ep); err == nil {
			endpointHost = u.Host
		}
		rt.capsule.EndpointHost = endpointHost
		token := ""
		tload, _, err := parseRef(f.capsuleTokenRef)
		if err == nil && tload == nil {
			err = errors.New("--capsule-token-ref cannot be passthrough")
		}
		if err == nil {
			token, err = tload(ctx)
		}
		var client *capsule.Client
		if err == nil {
			client, err = capsule.NewClient(capsule.ClientConfig{
				Endpoint:   ep,
				Token:      token,
				Timeout:    f.timeout,
				HTTPClient: &http.Client{Transport: capsuleTransport(deps.extraCA)},
				Logf:       deps.logf,
			})
		}
		if err != nil {
			rt.capsule.DisabledReason = audit.Redact(err.Error())
			a.Log("capsule_disabled", "reason", rt.capsule.DisabledReason)
		} else {
			pub = capsule.NewPublisher(capsule.PublisherConfig{
				Sender: client, Queue: f.queue, Workers: f.workers, Audit: a,
			})
			rt.capsule.Enabled = true
		}
	}

	l, err := net.Listen("tcp", f.listen)
	if err != nil {
		closePublisher(pub)
		return disable(fmt.Errorf("listen: %w", err))
	}
	cfg := llmproxy.Config{
		Listen:              l.Addr().String(),
		Upstream:            f.upstream,
		Key:                 key,
		Credential:          load,
		Passthrough:         passthrough,
		AuthHeader:          auth,
		CredentialRef:       f.credRef,
		Transport:           deps.transport,
		ExtraCAPEM:          deps.extraCA,
		CapsuleEndpointHost: endpointHost,
		Resolver:            llmproxy.NewSessionResolver(session.Store{Root: deps.sessionsRoot}),
		UserEmail:           deps.userEmail,
		GatewayName:         f.gatewayName,
		Content:             content,
		Redact:              redact,
		MaxContent:          int(maxContent),
		CaptureMax:          captureMax,
		Drain:               f.drain,
		HealthInterval:      deps.healthInterval,
		Audit:               a,
		Logf:                deps.logf,
	}
	if pub != nil {
		cfg.Publisher = pub
	}
	srv, err := llmproxy.New(ctx, cfg)
	if err != nil {
		l.Close()
		closePublisher(pub)
		return disable(err)
	}
	srv.Serve(l)
	rt.srv, rt.pub, rt.listen, rt.key = srv, pub, l.Addr().String(), key

	bg, stop := context.WithCancel(context.Background())
	rt.stopBg, rt.bgDone = stop, make(chan struct{})
	go rt.background(bg, deps, time.Now())
	return rt
}

func closePublisher(p *capsule.Publisher) {
	if p != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.Close(ctx)
	}
}

// capsuleTransport trusts the system roots plus the extra-CA bundle, like
// the proxy's upstream transport: agents.capsule.security passes through the
// same VPN inspection (docs/capsule-llm-proxy.md §11.2).
func capsuleTransport(extraCA []byte) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if len(extraCA) > 0 {
		roots.AppendCertsFromPEM(extraCA)
	}
	t.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return t
}

// background reloads the credential on SIGHUP and audits the bypasses
// acp-wrapper records in session.json from since on, until ctx ends.
func (rt *llmProxyRuntime) background(ctx context.Context, deps llmProxyDeps, since time.Time) {
	defer close(rt.bgDone)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	every := deps.bypassScanEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	w := bypassWatcher{store: session.Store{Root: deps.sessionsRoot}, since: since, seen: map[string]time.Time{}}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := rt.srv.ReloadCredential(rctx); err != nil {
				deps.audit.Log("llm_proxy_credential_reload_failed", "error", audit.Redact(err.Error()))
			} else {
				deps.audit.Log("llm_proxy_credential_reloaded", "credential_ref", audit.Redact(rt.flags.credRef))
			}
			cancel()
		case <-t.C:
			for _, b := range w.scan() {
				rt.bypassed.Add(1)
				deps.audit.Log("llm_proxy_bypassed", "sandbox", b.SandboxName, "session", b.ID, "reason", b.LLMProxyBypassed)
			}
		}
	}
}

// bypassWatcher finds session.json records acp-wrapper wrote with
// llm_proxy_bypassed since the daemon started, each once.
type bypassWatcher struct {
	store session.Store
	since time.Time
	seen  map[string]time.Time // session id → the CreatedAt already reported
}

func (w *bypassWatcher) scan() []session.Session {
	recs, err := w.store.List()
	if err != nil {
		return nil
	}
	var out []session.Session
	for _, rec := range recs {
		if rec.LLMProxyBypassed == "" || rec.UpdatedAt.Before(w.since) {
			continue
		}
		if at, ok := w.seen[rec.ID]; ok && at.Equal(rec.CreatedAt) {
			continue
		}
		w.seen[rec.ID] = rec.CreatedAt
		out = append(out, rec)
	}
	return out
}

// runnerConfig is the Runner's view of the proxy: the zero value (off)
// unless it is listening.
func (rt *llmProxyRuntime) runnerConfig() runner.LLMProxyConfig {
	if rt == nil || rt.srv == nil {
		return runner.LLMProxyConfig{}
	}
	return runner.LLMProxyConfig{
		Listen:   rt.listen,
		Key:      rt.key,
		Fallback: rt.flags.fallback,
		OnBypass: func(string, string) { rt.bypassed.Add(1) },
	}
}

// snapshot is the state snapshot's llm_proxy object.
func (rt *llmProxyRuntime) snapshot() *daemon.LLMProxySnapshot {
	if rt == nil {
		return nil
	}
	s := &daemon.LLMProxySnapshot{
		Enabled:          rt.srv != nil,
		DisabledReason:   rt.disabled,
		CredentialRef:    rt.flags.credRef,
		Fallback:         rt.flags.fallback,
		Capsule:          rt.capsule,
		RequestsByStatus: map[string]uint64{},
		DroppedTotal:     map[string]uint64{},
		BypassedSessions: rt.bypassed.Load(),
	}
	if rt.srv != nil {
		st := rt.srv.Stats()
		s.Listen, s.Upstream, s.UpstreamStatus = rt.listen, st.Upstream, st.UpstreamStatus
		s.RequestsTotal, s.TokenRejectedTotal, s.CaptureTruncatedTotal = st.RequestsTotal, st.TokenRejected, st.CaptureTruncated
		for code, n := range st.RequestsByStatus {
			s.RequestsByStatus[strconv.Itoa(code)] = n
		}
	}
	if rt.pub != nil {
		ps := rt.pub.Stats()
		s.EventsSentTotal, s.EventsFailedTotal, s.DeniedTotal, s.QueueDepth = ps.Sent, ps.Failed, ps.Denied, ps.QueueDepth
		s.Capsule.BreakerOpen = ps.BreakerOpen
		for k, v := range ps.Dropped {
			s.DroppedTotal[k] = v
		}
	}
	return s
}

// statusLine is the llm_proxy part of daemon_start.
func (rt *llmProxyRuntime) statusLine() string {
	switch {
	case rt == nil:
		return "off"
	case rt.srv == nil:
		return "disabled"
	default:
		return rt.listen
	}
}

// stop shuts the proxy down: in-flight requests get --llm-proxy-drain, then
// the Capsule queue 5s to flush. Safe to call more than once, and on nil.
func (rt *llmProxyRuntime) stop() {
	if rt == nil || rt.srv == nil {
		return
	}
	rt.stopOnce.Do(func() {
		rt.stopBg()
		<-rt.bgDone
		ctx, cancel := context.WithTimeout(context.Background(), rt.flags.drain+5*time.Second)
		_ = rt.srv.Shutdown(ctx)
		cancel()
		if rt.pub != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = rt.pub.Close(ctx)
			cancel()
		}
	})
}

// opSecrets is the production opResolver: a 1Password SDK client through
// the service account token op-read uses.
func opSecrets(ctx context.Context) (onepassword.Resolver, error) {
	c, err := onepassword.New(ctx)
	if err != nil {
		return nil, err
	}
	return c.Secrets(), nil
}
