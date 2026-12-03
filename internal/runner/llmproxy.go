package runner

import (
	"context"
	"fmt"

	"github.com/slimslenderslacks/work/internal/llmproxy"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// LLMProxyConfig is how the runner reaches the daemon's LLM proxy
// (docs/capsule-llm-proxy.md). Its zero value is disabled.
type LLMProxyConfig struct {
	// Listen is the proxy's loopback host:port (orch --llm-proxy-listen).
	Listen string
	// Key is the HMAC key the per-sandbox tokens are made with
	// (llmproxy.LoadOrCreateKey). Empty means disabled.
	Key []byte
	// Fallback is --llm-proxy-fallback: sbx.LLMProxyFallbackGateway (the
	// default) or sbx.LLMProxyFallbackFail.
	Fallback string
	// OnBypass, when set, is called for every launch that bypasses the
	// proxy (after llm_proxy_bypassed is audited); the daemon counts them
	// for the snapshot.
	OnBypass func(sandbox, reason string)
}

// Enabled reports whether sandboxes are routed through the proxy.
func (c LLMProxyConfig) Enabled() bool { return len(c.Key) > 0 }

// URLFor is sandbox's ANTHROPIC_BASE_URL through the proxy
// (llmproxy.SandboxBaseURL), or "" when the proxy is disabled.
func (c LLMProxyConfig) URLFor(sandbox string) (string, error) {
	if !c.Enabled() {
		return "", nil
	}
	return llmproxy.SandboxBaseURL(c.Listen, c.Key, sandbox)
}

// fallback is Fallback with its default.
func (c LLMProxyConfig) fallback() string {
	if c.Fallback == "" {
		return sbx.LLMProxyFallbackGateway
	}
	return c.Fallback
}

// llmProxyURL is URLFor, with a failure (a sandbox name the proxy cannot
// carry) audited and treated as "no proxy for this sandbox": the proxy is
// observability, so it never stops a launch on its own.
func (r *Runner) llmProxyURL(sandbox string) string {
	u, err := r.LLMProxy.URLFor(sandbox)
	if err != nil {
		r.llmProxyBypassed(sandbox, err.Error())
		return ""
	}
	return u
}

// llmProxyBypassed audits llm_proxy_bypassed and tells LLMProxy.OnBypass.
func (r *Runner) llmProxyBypassed(sandbox, reason string) {
	r.audit("llm_proxy_bypassed", "sandbox", sandbox, "reason", reason)
	if r.LLMProxy.OnBypass != nil {
		r.LLMProxy.OnBypass(sandbox, reason)
	}
}

// llmProxyRules are the allow rules for the proxy's port, or none when url
// is empty.
func llmProxyRules(url string) []policy.Rule {
	if url == "" {
		return nil
	}
	rules, _ := sbx.LLMProxyPolicyRules(url)
	return rules
}

// probeLLMProxy checks the proxy answers url/healthz from inside sandbox.
func (r *Runner) probeLLMProxy(ctx context.Context, run sbx.RunFunc, bin, sandbox, url string) sbx.LLMProxyProbe {
	probe := r.llmProxyProbe
	if probe == nil {
		probe = sbx.ProbeLLMProxy
	}
	return probe(ctx, run, bin, sandbox, url)
}

// resolveLLMProxy probes the proxy at url from inside sandbox, after its
// policy allows the port. It returns url when the proxy answers (or the
// probe could not run), and "" when the caller should take its non-proxy
// route instead — audited as llm_proxy_bypassed. canFallBack says whether
// that route exists (the gateway secret, for `:session`); without it, or
// with --llm-proxy-fallback=fail, a proxy that does not answer is an error.
func (r *Runner) resolveLLMProxy(ctx context.Context, run sbx.RunFunc, bin, sandbox, url string, canFallBack bool) (string, error) {
	if url == "" {
		return "", nil
	}
	p := r.probeLLMProxy(ctx, run, bin, sandbox, url)
	if p.OK {
		if p.Skipped {
			r.audit("llm_proxy_probe_skipped", "sandbox", sandbox, "reason", p.Reason)
		}
		return url, nil
	}
	if r.LLMProxy.fallback() == sbx.LLMProxyFallbackFail || !canFallBack {
		return "", fmt.Errorf("LLM proxy %s unreachable from sandbox %q (%s); check that orch runs with --llm-proxy (llm_proxy_started in the audit log) and that the sandbox's policy allows host.docker.internal on its port",
			sbx.RedactLLMProxyURL(url), sandbox, p.Reason)
	}
	r.llmProxyBypassed(sandbox, p.Reason)
	return "", nil
}

// llmEnvArgs is the `-e` flags that point an agent at baseURL, with the
// claude env: nothing when baseURL is empty.
func llmEnvArgs(baseURL string) []string {
	if baseURL == "" {
		return nil
	}
	args := []string{"-e", "ANTHROPIC_BASE_URL=" + baseURL}
	for _, kv := range sbx.ClaudeEnv {
		args = append(args, "-e", kv)
	}
	return args
}
