package capsule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/audit"
)

// HooksPath is the LiteLLM integration's path under the Capsule host.
// [NewClient] appends it to an endpoint that lacks it.
const HooksPath = "/v1/litellm/hooks"

// Defaults for [ClientConfig].
const (
	DefaultTimeout    = 10 * time.Second
	DefaultRetryDelay = time.Second
	// MaxRetryAfter caps a Retry-After the server asks for.
	MaxRetryAfter = 10 * time.Second
)

// ErrDisabled is returned by [NewClient] when no endpoint is configured:
// the caller should forward traffic and publish nothing.
var ErrDisabled = errors.New("capsule: no endpoint configured, publishing disabled")

// Sender sends one event and returns Capsule's verdict. [Client] is the real
// one; tests of [Publisher] substitute fakes.
type Sender interface {
	Send(ctx context.Context, ev Event) (Verdict, error)
}

// StatusError is a non-2xx answer from Capsule.
type StatusError struct {
	Code int
	// Body is the start of the response body (at most 1 KiB), which usually
	// says what the DTO validation disliked.
	Body string
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("capsule: HTTP %d", e.Code)
	}
	return fmt.Sprintf("capsule: HTTP %d: %s", e.Code, e.Body)
}

// Retryable reports whether an error from one attempt is worth the one
// retry: a network error, a 429 or a 5xx.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code == http.StatusTooManyRequests || se.Code >= 500
	}
	return !errors.Is(err, context.Canceled)
}

// ClientConfig configures a [Client].
type ClientConfig struct {
	// Endpoint is the integration's endpoint from the Capsule portal, for
	// example https://agents.capsule.security. Empty means disabled.
	Endpoint string
	// Token is the portal's integration JWT, sent as a bearer token.
	Token string
	// HTTPClient defaults to a client with no overall timeout (Timeout
	// bounds each attempt instead).
	HTTPClient *http.Client
	// Timeout bounds one attempt. Default DefaultTimeout.
	Timeout time.Duration
	// RetryDelay is the pause before the one retry, ±20 %, unless the
	// server sends Retry-After. Default DefaultRetryDelay.
	RetryDelay time.Duration
	// Logf receives the rate-limited log of rejected (non-retryable 4xx)
	// events. Default: discard.
	Logf func(format string, args ...any)

	now func() time.Time
}

// Client POSTs events to one Capsule hooks endpoint. It is safe for
// concurrent use.
type Client struct {
	base    string
	token   string
	hc      *http.Client
	timeout time.Duration
	delay   time.Duration
	logf    func(string, ...any)
	now     func() time.Time

	mu       sync.Mutex
	lastLog4 map[int]time.Time // status → when its body was last logged
}

// NewClient validates cfg and returns a Client. It returns [ErrDisabled]
// when cfg.Endpoint is empty, and an error when the endpoint is not an
// http(s) URL or the token is empty.
func NewClient(cfg ClientConfig) (*Client, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, ErrDisabled
	}
	if !strings.HasPrefix(ep, "https://") && !strings.HasPrefix(ep, "http://") {
		return nil, fmt.Errorf("capsule: endpoint %q must be an http(s) URL", ep)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("capsule: endpoint set but no token")
	}
	ep = strings.TrimRight(ep, "/")
	if !strings.HasSuffix(ep, HooksPath) {
		ep += HooksPath
	}
	c := &Client{
		base:     ep,
		token:    strings.TrimSpace(cfg.Token),
		hc:       cfg.HTTPClient,
		timeout:  cfg.Timeout,
		delay:    cfg.RetryDelay,
		logf:     cfg.Logf,
		now:      cfg.now,
		lastLog4: map[int]time.Time{},
	}
	if c.hc == nil {
		c.hc = &http.Client{}
	}
	if c.timeout <= 0 {
		c.timeout = DefaultTimeout
	}
	if c.delay <= 0 {
		c.delay = DefaultRetryDelay
	}
	if c.logf == nil {
		c.logf = func(string, ...any) {}
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// BaseURL is the hooks base every event path is appended to.
func (c *Client) BaseURL() string { return c.base }

// Send POSTs ev and, for a pre event, decodes the verdict. A retryable
// failure is retried once, with the same requestId and X-Correlation-Id.
func (c *Client) Send(ctx context.Context, ev Event) (Verdict, error) {
	body, err := json.Marshal(ev.Body)
	if err != nil {
		return Verdict{}, fmt.Errorf("capsule: encoding %s event: %w", ev.Kind, err)
	}
	v, retryAfter, err := c.attempt(ctx, ev, body)
	if err == nil || !Retryable(err) {
		c.logRejected(err)
		return v, err
	}
	d := retryAfter
	if d <= 0 {
		d = jitter(c.delay)
	}
	if d > MaxRetryAfter {
		d = MaxRetryAfter
	}
	t := time.NewTimer(d)
	select {
	case <-ctx.Done():
		t.Stop()
		return Verdict{}, err
	case <-t.C:
	}
	v, _, err = c.attempt(ctx, ev, body)
	c.logRejected(err)
	return v, err
}

// attempt makes one POST. retryAfter is the server's Retry-After, if any.
func (c *Client) attempt(ctx context.Context, ev Event, body []byte) (v Verdict, retryAfter time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ev.Kind.path(), bytes.NewReader(body))
	if err != nil {
		return Verdict{}, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	if ev.RequestID != "" {
		req.Header.Set("X-Correlation-Id", ev.RequestID)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// The URL holds no secret, but the transport error might echo
		// something; never let the token through.
		if strings.Contains(err.Error(), c.token) {
			return Verdict{}, 0, errors.New(strings.ReplaceAll(err.Error(), c.token, audit.Redacted))
		}
		return Verdict{}, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return Verdict{}, parseRetryAfter(resp.Header.Get("Retry-After")), &StatusError{Code: resp.StatusCode, Body: clip(strings.TrimSpace(string(data)), 1024)}
	}
	if ev.Kind == KindPre && len(bytes.TrimSpace(data)) > 0 {
		// A body that is not a verdict is an allow, as in every plugin.
		_ = json.Unmarshal(data, &v)
	}
	return v, 0, nil
}

// logRejected logs a non-retryable 4xx with its body, once per status per
// minute: that body is how a schema mismatch (A4) gets noticed.
func (c *Client) logRejected(err error) {
	var se *StatusError
	if !errors.As(err, &se) || Retryable(err) {
		return
	}
	now := c.now()
	c.mu.Lock()
	last, seen := c.lastLog4[se.Code]
	if seen && now.Sub(last) < time.Minute {
		c.mu.Unlock()
		return
	}
	c.lastLog4[se.Code] = now
	c.mu.Unlock()
	c.logf("capsule: event rejected with HTTP %d (not retried): %s", se.Code, audit.Redact(se.Body))
}

// parseRetryAfter reads a delay-seconds Retry-After. Dates are ignored.
func parseRetryAfter(s string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// jitter returns d ± 20 %.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// clip truncates s to n bytes.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// SafeHeaderName reports whether a header name may be sent to Capsule in
// [RequestContext.Headers]: names containing auth, cookie, key, token,
// secret or password never are, mirroring the plugin's filter.
func SafeHeaderName(name string) bool {
	n := strings.ToLower(name)
	for _, bad := range []string{"auth", "cookie", "key", "token", "secret", "password"} {
		if strings.Contains(n, bad) {
			return false
		}
	}
	return true
}
