package sbx

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/slimslenderslacks/work/internal/policy"
)

// LLM routes: where a sandboxed agent's ANTHROPIC_BASE_URL points.
const (
	// LLMRouteProxy is the daemon's LLM proxy (docs/capsule-llm-proxy.md).
	LLMRouteProxy = "proxy"
	// LLMRouteGateway is LLMGatewayHost, authenticated by the sbx secret.
	LLMRouteGateway = "gateway"
	// LLMRouteDirect leaves ANTHROPIC_BASE_URL unset (api.anthropic.com).
	LLMRouteDirect = "direct"
)

// --llm-proxy-fallback values: what a launch does when the proxy is
// configured but its /healthz does not answer from inside the sandbox.
const (
	// LLMProxyFallbackGateway falls back to the gateway route when sbx holds
	// its secret (the default).
	LLMProxyFallbackGateway = "gateway"
	// LLMProxyFallbackFail fails the launch.
	LLMProxyFallbackFail = "fail"
)

// ParseLLMProxyFallback parses --llm-proxy-fallback ("" means
// LLMProxyFallbackGateway).
func ParseLLMProxyFallback(s string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "", LLMProxyFallbackGateway:
		return LLMProxyFallbackGateway, nil
	case LLMProxyFallbackFail:
		return v, nil
	}
	return "", fmt.Errorf("--llm-proxy-fallback %q: want gateway or fail", s)
}

// LLMProxyPolicyRules are the sbx allow rules a sandbox needs to reach the
// LLM proxy at baseURL (a per-sandbox http://host.docker.internal:<port>/…
// URL, or the host-side listen URL): host.docker.internal:<port> and
// localhost:<port>, the same pair the MCP gateway gets, because sbx's proxy
// reaches the host's loopback under both names.
func LLMProxyPolicyRules(baseURL string) ([]policy.Rule, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("sbx: llm proxy url: %w", err)
	}
	port := u.Port()
	if u.Hostname() == "" || port == "" {
		return nil, fmt.Errorf("sbx: llm proxy url %q needs a host and a port", RedactLLMProxyURL(baseURL))
	}
	allow := func(host string) policy.Rule {
		return policy.Rule{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: net.JoinHostPort(host, port)}
	}
	return []policy.Rule{allow("host.docker.internal"), allow("localhost")}, nil
}

// RedactLLMProxyURL replaces the token of a per-sandbox proxy URL
// (…/s/<sandbox>/<token>) with "…", for logs: the token lets whoever holds
// it use the proxy's credential as that sandbox.
func RedactLLMProxyURL(u string) string {
	i := strings.Index(u, "/s/")
	if i < 0 {
		return u
	}
	rest := u[i+3:]
	j := strings.IndexByte(rest, '/')
	if j < 0 {
		return u
	}
	return u[:i+3] + rest[:j] + "/…"
}

// LLMProxyProbeScript checks, from inside a sandbox, that the LLM proxy
// answers $1/healthz. It prints the response body, then the HTTP status on
// its own line, then curl=<exit status> (curl=missing without curl).
const LLMProxyProbeScript = `command -v curl >/dev/null 2>&1 || { echo "curl=missing"; exit 0; }; ` +
	`curl -sS --max-time 10 -w '\n%{http_code}' "$1/healthz" 2>&1; s=$?; echo; echo "curl=$s"`

// LLMProxyProbe is the outcome of [ProbeLLMProxy].
type LLMProxyProbe struct {
	// OK is true when the proxy answered 200: use the proxy route.
	OK bool
	// Skipped is true when the probe could not run (no curl in the
	// sandbox, or `sbx exec` failed); OK is then true as well, since the
	// proxy is configured and nothing says it is unreachable.
	Skipped bool
	// Reason says why the probe failed (or was skipped), for logs and
	// llm_proxy_bypassed.
	Reason string
}

// ProbeLLMProxy runs LLMProxyProbeScript in sandbox against baseURL, the
// per-sandbox proxy URL. The proxy answers /s/<sandbox>/<token>/healthz only
// after checking the token, so a 200 proves the URL, the policy rule and the
// token together (docs/capsule-llm-proxy.md §11.1).
func ProbeLLMProxy(ctx context.Context, run RunFunc, sbxPath, sandbox, baseURL string) LLMProxyProbe {
	out, err := run(ctx, sbxPath, "exec", sandbox, "--", "sh", "-c", LLMProxyProbeScript, "sh", baseURL)
	text := strings.TrimSpace(string(out))
	if err != nil {
		return LLMProxyProbe{OK: true, Skipped: true, Reason: fmt.Sprintf("could not run the probe: %v: %s", err, text)}
	}
	return parseLLMProxyProbe(text)
}

func parseLLMProxyProbe(text string) LLMProxyProbe {
	lines := strings.Split(text, "\n")
	status, idx := "", -1
	for i := len(lines) - 1; i >= 0; i-- {
		if s, ok := strings.CutPrefix(strings.TrimSpace(lines[i]), "curl="); ok {
			status, idx = s, i
			break
		}
	}
	if status == "missing" {
		return LLMProxyProbe{OK: true, Skipped: true, Reason: "no curl in the sandbox"}
	}
	if idx < 0 {
		return LLMProxyProbe{Reason: "unexpected probe output: " + text}
	}
	// Before curl=: the body (and curl's own error), then the status code,
	// then the probe's empty echo.
	body := lines[:idx]
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	code := ""
	if len(body) > 0 {
		code = strings.TrimSpace(body[len(body)-1])
		body = body[:len(body)-1]
	}
	detail := strings.TrimSpace(strings.Join(body, " "))
	switch {
	case status == "0" && code == "200":
		return LLMProxyProbe{OK: true}
	case status == "0" && code == "403" && strings.Contains(detail, "llm-proxy"):
		return LLMProxyProbe{Reason: "llm proxy token rejected (HTTP 403: " + detail + "); the key file changed since this URL was made"}
	case status == "0":
		return LLMProxyProbe{Reason: fmt.Sprintf("HTTP %s from the proxy URL: %s (an sbx 403 means the sandbox's network policy does not allow the proxy's port)", code, detail)}
	case status == "28":
		return LLMProxyProbe{Reason: "timed out: " + detail}
	default:
		return LLMProxyProbe{Reason: fmt.Sprintf("curl exit %s: %s (is the orch daemon running with --llm-proxy, and does the sandbox's policy allow host.docker.internal:<port>?)", status, detail)}
	}
}
