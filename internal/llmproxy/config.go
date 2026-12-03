package llmproxy

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/sbx"
)

// Defaults for [Config].
const (
	DefaultListen         = "127.0.0.1:7079"
	DefaultUpstream       = "https://" + sbx.LLMGatewayHost
	DefaultCaptureMax     = 32 << 20  // per request body; the response cap is a quarter
	DefaultCaptureBudget  = 256 << 20 // across every in-flight call
	DefaultMaxContent     = 256 << 10 // per message content string
	DefaultMaxEvent       = 4 << 20   // per Capsule event
	DefaultDrain          = 20 * time.Second
	DefaultHealthInterval = 60 * time.Second
	// SandboxHost is how a sandbox reaches the host's loopback through sbx.
	SandboxHost = "host.docker.internal"
	// KeyAlias is caller.keyAlias on every event: it names the proxy's
	// credential, it is never the credential.
	KeyAlias = "workingman"
)

// AuthHeader is how the proxy presents the gateway credential upstream.
type AuthHeader string

const (
	// AuthBearer sends `Authorization: Bearer <key>` (the default).
	AuthBearer AuthHeader = "authorization"
	// AuthXAPIKey sends `x-api-key: <key>`.
	AuthXAPIKey AuthHeader = "x-api-key"
)

// ContentMode is --capsule-content.
type ContentMode string

const (
	// ContentFull sends message text (the default).
	ContentFull ContentMode = "full"
	// ContentMetadata blanks every content, answer and tool argument, and
	// keeps roles, tool names, toolCallIds, tokens and timings.
	ContentMetadata ContentMode = "metadata"
)

// RedactMode is --capsule-redact.
type RedactMode string

const (
	// RedactOn masks secret-looking strings with audit.Redact (the default).
	RedactOn RedactMode = "on"
	// RedactOff sends text as it is.
	RedactOff RedactMode = "off"
)

// Auditor is the audit log. *audit.Logger satisfies it.
type Auditor interface {
	Log(event string, kv ...string)
}

// Config configures a [Server]. Only Key and one of Credential or
// Passthrough are required; everything else has a default.
type Config struct {
	// Listen is the loopback host:port to listen on. Default DefaultListen.
	Listen string
	// Upstream is the gateway base URL. Default DefaultUpstream.
	Upstream string
	// Key is the HMAC key the per-sandbox tokens are made with
	// ([LoadOrCreateKey]).
	Key []byte

	// Credential loads the gateway credential. It is called by [New] and
	// again by [Server.ReloadCredential]. Required unless Passthrough.
	Credential CredentialLoader
	// Passthrough keeps the client's credential headers instead of setting
	// one (variant A′).
	Passthrough bool
	// AuthHeader is AuthBearer (default) or AuthXAPIKey.
	AuthHeader AuthHeader
	// CredentialRef is the --llm-proxy-credential-ref value, for the audit
	// log only. Never the credential.
	CredentialRef string

	// Transport overrides the upstream transport (tests). When nil, a
	// transport with HTTP/2, a keep-alive pool and RootCAs = system pool
	// plus ExtraCAPEM is built.
	Transport http.RoundTripper
	// ExtraCAPEM is the --extra-ca-certs bundle (sbx.ExtraCA.PEM).
	ExtraCAPEM []byte

	// Publisher receives Capsule events. Nil means forward only: nothing is
	// captured or parsed.
	Publisher EventPublisher
	// CapsuleEndpointHost is the Capsule endpoint's host, for the audit log.
	CapsuleEndpointHost string
	// Resolver maps a sandbox name to an orch session. Nil means every
	// sandbox resolves to just its name.
	Resolver Resolver
	// UserEmail is the host user (the runner's GitEmail): user and
	// caller.userEmail.
	UserEmail string
	// GatewayName is request.gatewayName. Default workingman@<hostname>.
	GatewayName string
	// Content and Redact are --capsule-content and --capsule-redact.
	// Defaults ContentFull and RedactOn.
	Content ContentMode
	Redact  RedactMode
	// MaxContent caps each content string. Default DefaultMaxContent.
	MaxContent int
	// MaxEvent caps a whole event. Default DefaultMaxEvent.
	MaxEvent int

	// CaptureMax caps the captured request body; the response cap is a
	// quarter of it. Default DefaultCaptureMax.
	CaptureMax int64
	// CaptureBudget caps capture across all in-flight calls. Default
	// DefaultCaptureBudget.
	CaptureBudget int64

	// Drain is how long Shutdown lets in-flight requests finish. Default
	// DefaultDrain.
	Drain time.Duration
	// HealthInterval is how often Serve checks upstream readiness. Default
	// DefaultHealthInterval; negative disables the loop.
	HealthInterval time.Duration

	// Audit receives llm_proxy_started and llm_proxy_upstream_tls. Optional.
	Audit Auditor
	// Logf is the daemon log. Default: discard.
	Logf func(format string, args ...any)

	now func() time.Time
}

// CheckListen accepts host:port only when host is a loopback IP or
// "localhost": the proxy holds a credential and must never listen on a
// routable address.
func CheckListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--llm-proxy-listen %q: %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("--llm-proxy-listen %q: missing port", addr)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("--llm-proxy-listen %q: the LLM proxy only listens on loopback (127.0.0.1, [::1] or localhost)", addr)
}

// ParseAuthHeader parses --llm-proxy-auth-header ("" means AuthBearer).
func ParseAuthHeader(s string) (AuthHeader, error) {
	switch AuthHeader(strings.ToLower(strings.TrimSpace(s))) {
	case "", AuthBearer:
		return AuthBearer, nil
	case AuthXAPIKey:
		return AuthXAPIKey, nil
	}
	return "", fmt.Errorf("--llm-proxy-auth-header %q: want authorization or x-api-key", s)
}

// ParseContentMode parses --capsule-content ("" means ContentFull).
func ParseContentMode(s string) (ContentMode, error) {
	switch ContentMode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ContentFull:
		return ContentFull, nil
	case ContentMetadata:
		return ContentMetadata, nil
	}
	return "", fmt.Errorf("--capsule-content %q: want full or metadata", s)
}

// ParseRedactMode parses --capsule-redact ("" means RedactOn).
func ParseRedactMode(s string) (RedactMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "on", "true", "1":
		return RedactOn, nil
	case "off", "false", "0":
		return RedactOff, nil
	}
	return "", fmt.Errorf("--capsule-redact %q: want on or off", s)
}

// ParseSize parses a byte size such as "32MiB", "256KiB", "8MB", "1024"
// (bytes). Units are binary: KB and KiB both mean 1024.
func ParseSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	mult := int64(1)
	lower := strings.ToLower(t)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10}, {"gb", 1 << 30}, {"mb", 1 << 20}, {"kb", 1 << 10}, {"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}, {"b", 1}} {
		if strings.HasSuffix(lower, u.suffix) {
			mult = u.mult
			t = strings.TrimSpace(t[:len(t)-len(u.suffix)])
			break
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("size %q: want a non-negative number with an optional KiB/MiB/GiB unit", s)
	}
	return n * mult, nil
}
