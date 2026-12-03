package llmproxy

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/capsule"
)

// EventPublisher queues Capsule events without blocking.
// *capsule.Publisher satisfies it.
type EventPublisher interface {
	Publish(ev capsule.Event) bool
}

// Upstream readiness, as reported by [Server.Stats] and /healthz.
const (
	UpstreamUnknown  = "unknown"
	UpstreamOK       = "ok"
	UpstreamDegraded = "degraded"
)

// credentialReloadEvery limits reloads triggered by upstream 401s.
const credentialReloadEvery = time.Minute

// tlsHint is the remediation logged with llm_proxy_upstream_tls.
const tlsHint = "the network re-signs the gateway with a CA this host does not trust (VPN TLS inspection). Export the current corporate root (docs/sandbox-custom-ca.md §1.4) and set --extra-ca-certs / WORKINGMAN_EXTRA_CA_CERTS"

// Stats is a snapshot of the proxy's counters.
type Stats struct {
	Listen           string
	Upstream         string
	UpstreamStatus   string
	RequestsTotal    uint64
	RequestsByStatus map[int]uint64
	CaptureTruncated uint64
	TokenRejected    uint64
}

// Server is the LLM proxy: an http.Handler that checks the per-sandbox
// token, forwards to the upstream gateway with the proxy's credential, and
// hands a copy of each /v1/messages exchange to an off-path observer that
// publishes Capsule events. Build it with [New].
type Server struct {
	cfg      Config
	upstream *url.URL
	proxy    *httputil.ReverseProxy
	rt       http.RoundTripper
	shaper   shaper
	logf     func(string, ...any)
	now      func() time.Time

	cred       atomic.Pointer[string]
	reloadMu   sync.Mutex
	lastReload time.Time

	captureUsed atomic.Int64

	requests, truncated, rejected atomic.Uint64
	statusMu                      sync.Mutex
	byStatus                      map[int]uint64
	upstreamStatus                atomic.Pointer[string]

	obsWG      sync.WaitGroup
	respChunks int // parser channel depth; respChunks, smaller in tests

	srvMu   sync.Mutex
	srv     *http.Server
	stopHC  context.CancelFunc
	hcDone  chan struct{}
	started bool
}

// New validates cfg, loads the credential and returns a Server. It does not
// listen; use [Server.ListenAndServe] or mount [Server] as a handler.
func New(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Listen == "" {
		cfg.Listen = DefaultListen
	}
	if err := CheckListen(cfg.Listen); err != nil {
		return nil, err
	}
	if cfg.Upstream == "" {
		cfg.Upstream = DefaultUpstream
	}
	up, err := url.Parse(cfg.Upstream)
	if err != nil || (up.Scheme != "https" && up.Scheme != "http") || up.Host == "" {
		return nil, fmt.Errorf("llmproxy: upstream %q must be an http(s) URL", cfg.Upstream)
	}
	if len(cfg.Key) == 0 {
		return nil, errors.New("llmproxy: no HMAC key")
	}
	if !cfg.Passthrough && cfg.Credential == nil {
		return nil, errors.New("llmproxy: no credential loader (and not passthrough)")
	}
	if cfg.AuthHeader == "" {
		cfg.AuthHeader = AuthBearer
	}
	if cfg.Content == "" {
		cfg.Content = ContentFull
	}
	if cfg.Redact == "" {
		cfg.Redact = RedactOn
	}
	if cfg.MaxContent <= 0 {
		cfg.MaxContent = DefaultMaxContent
	}
	if cfg.MaxEvent <= 0 {
		cfg.MaxEvent = DefaultMaxEvent
	}
	if cfg.CaptureMax <= 0 {
		cfg.CaptureMax = DefaultCaptureMax
	}
	if cfg.CaptureBudget <= 0 {
		cfg.CaptureBudget = DefaultCaptureBudget
	}
	if cfg.Drain <= 0 {
		cfg.Drain = DefaultDrain
	}
	if cfg.HealthInterval == 0 {
		cfg.HealthInterval = DefaultHealthInterval
	}
	if cfg.GatewayName == "" {
		host, _ := os.Hostname()
		cfg.GatewayName = "workingman@" + host
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	s := &Server{
		cfg:      cfg,
		upstream: up,
		shaper:   shaper{content: cfg.Content, redact: cfg.Redact, maxContent: cfg.MaxContent, maxEvent: cfg.MaxEvent},
		logf:     cfg.Logf,
		now:      cfg.now,
		byStatus: map[int]uint64{},

		respChunks: respChunks,
	}
	st := UpstreamUnknown
	s.upstreamStatus.Store(&st)
	if !cfg.Passthrough {
		c, err := cfg.Credential(ctx)
		if err != nil {
			return nil, err
		}
		s.cred.Store(&c)
	}
	s.rt = cfg.Transport
	if s.rt == nil {
		s.rt, err = newTransport(cfg.ExtraCAPEM)
		if err != nil {
			return nil, err
		}
	}
	s.proxy = &httputil.ReverseProxy{
		Rewrite:        s.rewrite,
		Transport:      s.rt,
		FlushInterval:  -1,
		ModifyResponse: s.modifyResponse,
		ErrorHandler:   s.errorHandler,
		ErrorLog:       log.New(logfWriter(s.logf), "llmproxy: ", 0),
	}
	return s, nil
}

// newTransport is the upstream transport: HTTP/2, a keep-alive pool, no
// response-header timeout (a long completion's first byte can take
// minutes), and the system roots plus the extra-CA bundle.
func newTransport(extraCA []byte) (*http.Transport, error) {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if len(extraCA) > 0 && !roots.AppendCertsFromPEM(extraCA) {
		return nil, errors.New("llmproxy: extra CA bundle holds no usable certificate")
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}, nil
}

type logfWriter func(string, ...any)

func (f logfWriter) Write(p []byte) (int, error) {
	f("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// ctxKey carries the per-call state from ServeHTTP to the proxy hooks.
type ctxKey struct{}

// call is the per-request state the hooks share.
type call struct {
	sandbox string
	rest    string // path after the /s/<sandbox>/<token> prefix
	obs     *observer
}

func callFrom(r *http.Request) *call {
	c, _ := r.Context().Value(ctxKey{}).(*call)
	return c
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		// Unauthenticated liveness for host-side probes (sbx-create.sh).
		s.writeHealth(w)
		return
	}
	sandbox, token, rest, ok := splitPrefix(r.URL.Path)
	if !ok || !VerifyToken(s.cfg.Key, sandbox, token) {
		s.rejected.Add(1)
		writeError(w, http.StatusForbidden, "permission_error", "workingman llm-proxy: missing or invalid sandbox token")
		return
	}
	if rest == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.writeHealth(w)
		return
	}
	if !s.cfg.Passthrough && s.credential() == "" {
		writeError(w, http.StatusServiceUnavailable, "api_error", "workingman llm-proxy: no gateway credential loaded")
		return
	}
	s.requests.Add(1)
	c := &call{sandbox: sandbox, rest: rest}
	if s.cfg.Publisher != nil && r.Method == http.MethodPost && (rest == "/v1/messages" || rest == "/v1/messages/") {
		c.obs = s.newObserver(r, sandbox)
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = c.obs.wrapRequest(r.Body)
		}
		defer c.obs.finish(r.Context())
	}
	s.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, c)))
}

// splitPrefix splits /s/<sandbox>/<token>/<rest>.
func splitPrefix(p string) (sandbox, token, rest string, ok bool) {
	after, found := strings.CutPrefix(p, "/s/")
	if !found {
		return "", "", "", false
	}
	parts := strings.SplitN(after, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}
	rest = "/"
	if len(parts) == 3 {
		rest += parts[2]
	}
	return parts[0], parts[1], rest, true
}

func (s *Server) credential() string {
	if p := s.cred.Load(); p != nil {
		return *p
	}
	return ""
}

// rewrite strips the prefix, points the request at upstream and swaps the
// credential. X-Forwarded-* are not added.
func (s *Server) rewrite(pr *httputil.ProxyRequest) {
	c := callFrom(pr.In)
	if c != nil {
		pr.Out.URL.Path = c.rest
		pr.Out.URL.RawPath = ""
	}
	pr.SetURL(s.upstream)
	if s.cfg.Passthrough {
		pr.Out.Header.Del("Proxy-Authorization")
		return
	}
	pr.Out.Header.Del("Authorization")
	pr.Out.Header.Del("X-Api-Key")
	pr.Out.Header.Del("Proxy-Authorization")
	cred := s.credential()
	if s.cfg.AuthHeader == AuthXAPIKey {
		pr.Out.Header.Set("X-Api-Key", cred)
	} else {
		pr.Out.Header.Set("Authorization", "Bearer "+cred)
	}
}

func (s *Server) modifyResponse(resp *http.Response) error {
	s.countStatus(resp.StatusCode)
	if resp.StatusCode == http.StatusUnauthorized && !s.cfg.Passthrough {
		go s.maybeReload()
	}
	if c := callFrom(resp.Request); c != nil && c.obs != nil {
		c.obs.response(resp)
	}
	return nil
}

func (s *Server) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	c := callFrom(r)
	if r.Context().Err() != nil {
		// The client went away; nobody reads an answer.
		if c != nil && c.obs != nil {
			c.obs.failed("client_cancelled", "")
		}
		return
	}
	msg := audit.Redact(fmt.Sprintf("workingman llm-proxy: upstream %s: %v", s.upstream.Host, err))
	s.countStatus(http.StatusBadGateway)
	if c != nil && c.obs != nil {
		c.obs.failed("api_error", msg)
	}
	writeError(w, http.StatusBadGateway, "api_error", msg)
}

func (s *Server) countStatus(code int) {
	s.statusMu.Lock()
	s.byStatus[code]++
	s.statusMu.Unlock()
}

// maybeReload reloads the credential after an upstream 401, at most once
// per credentialReloadEvery.
func (s *Server) maybeReload() {
	s.reloadMu.Lock()
	if s.now().Sub(s.lastReload) < credentialReloadEvery {
		s.reloadMu.Unlock()
		return
	}
	s.lastReload = s.now()
	s.reloadMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.ReloadCredential(ctx); err != nil {
		s.logf("llmproxy: reloading credential after upstream 401: %v", err)
	}
}

// ReloadCredential reads the credential again (the daemon calls it on
// SIGHUP). On error the old credential stays in use.
func (s *Server) ReloadCredential(ctx context.Context) error {
	if s.cfg.Passthrough {
		return nil
	}
	c, err := s.cfg.Credential(ctx)
	if err != nil {
		return err
	}
	s.cred.Store(&c)
	return nil
}

// writeError writes Anthropic's error envelope.
func writeError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": typ, "message": msg},
	})
}

func (s *Server) writeHealth(w http.ResponseWriter) {
	up := UpstreamOK
	if *s.upstreamStatus.Load() == UpstreamDegraded {
		up = UpstreamDegraded
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "upstream": up})
}

// CheckUpstream sends GET <upstream>/health/readiness (no credential:
// LiteLLM answers it without auth) and updates the upstream status. A
// certificate error is audited as llm_proxy_upstream_tls with a hint.
func (s *Server) CheckUpstream(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	u := *s.upstream
	u.Path = strings.TrimRight(u.Path, "/") + "/health/readiness"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := s.rt.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("readiness: HTTP %d", resp.StatusCode)
		}
	}
	st := UpstreamOK
	if err != nil {
		st = UpstreamDegraded
		if isCertError(err) {
			s.logf("llmproxy: upstream TLS: %v; %s", err, tlsHint)
			if s.cfg.Audit != nil {
				s.cfg.Audit.Log("llm_proxy_upstream_tls", "error", audit.Redact(err.Error()), "hint", tlsHint)
			}
		}
	}
	s.upstreamStatus.Store(&st)
	return err
}

func isCertError(err error) bool {
	var ua x509.UnknownAuthorityError
	var ci x509.CertificateInvalidError
	var he x509.HostnameError
	var cv *tls.CertificateVerificationError
	return errors.As(err, &ua) || errors.As(err, &ci) || errors.As(err, &he) || errors.As(err, &cv)
}

// ListenAndServe binds cfg.Listen and serves until Shutdown. It returns
// once the listener is bound or failed; serving continues in the
// background. It also starts the upstream health loop and writes
// llm_proxy_started.
func (s *Server) ListenAndServe() error {
	l, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("llmproxy: listen: %w", err)
	}
	s.Serve(l)
	return nil
}

// Serve serves on l in the background (see ListenAndServe).
func (s *Server) Serve(l net.Listener) {
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(logfWriter(s.logf), "llmproxy: ", 0),
	}
	hcCtx, stop := context.WithCancel(context.Background())
	s.srvMu.Lock()
	s.srv, s.stopHC, s.hcDone, s.started = srv, stop, make(chan struct{}), true
	done := s.hcDone
	s.srvMu.Unlock()
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("llmproxy: serve: %v", err)
		}
	}()
	go s.healthLoop(hcCtx, done)
	if s.cfg.Audit != nil {
		s.cfg.Audit.Log("llm_proxy_started",
			"listen", l.Addr().String(),
			"upstream", s.upstream.String(),
			"credential_ref", audit.Redact(s.cfg.CredentialRef),
			"capsule_endpoint_host", s.cfg.CapsuleEndpointHost,
			"content", string(s.cfg.Content),
			"redact", string(s.cfg.Redact))
	}
}

func (s *Server) healthLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	if s.cfg.HealthInterval < 0 {
		return
	}
	_ = s.CheckUpstream(ctx)
	t := time.NewTicker(s.cfg.HealthInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = s.CheckUpstream(ctx)
		}
	}
}

// Shutdown stops accepting, gives in-flight requests up to cfg.Drain (or
// until ctx ends) to finish, closes whatever is left, and waits for the
// observers to hand their last events to the publisher. The caller closes
// the publisher afterwards.
func (s *Server) Shutdown(ctx context.Context) error {
	s.srvMu.Lock()
	srv, stop, done, started := s.srv, s.stopHC, s.hcDone, s.started
	s.srvMu.Unlock()
	var err error
	if started {
		stop()
		dctx, cancel := context.WithTimeout(ctx, s.cfg.Drain)
		err = srv.Shutdown(dctx)
		cancel()
		if err != nil {
			_ = srv.Close()
		}
		<-done
	}
	obsDone := make(chan struct{})
	go func() { s.obsWG.Wait(); close(obsDone) }()
	select {
	case <-obsDone:
	case <-ctx.Done():
		if err == nil {
			err = ctx.Err()
		}
	}
	return err
}

// Stats returns the current counters.
func (s *Server) Stats() Stats {
	st := Stats{
		Listen:           s.cfg.Listen,
		Upstream:         s.upstream.String(),
		UpstreamStatus:   *s.upstreamStatus.Load(),
		RequestsTotal:    s.requests.Load(),
		CaptureTruncated: s.truncated.Load(),
		TokenRejected:    s.rejected.Load(),
		RequestsByStatus: map[int]uint64{},
	}
	s.statusMu.Lock()
	for k, v := range s.byStatus {
		st.RequestsByStatus[k] = v
	}
	s.statusMu.Unlock()
	return st
}

// newRequestID is a random UUIDv4.
func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
