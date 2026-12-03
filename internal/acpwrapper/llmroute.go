package acpwrapper

import (
	"context"
	"fmt"
	"os"

	"github.com/slimslenderslacks/work/internal/sbx"
)

// probeLLMProxy is sbx.ProbeLLMProxy; a variable so tests can stub it.
var probeLLMProxy = sbx.ProbeLLMProxy

// resolveLLMRoute decides where the agent's ANTHROPIC_BASE_URL points and
// sets c.useProxy, c.useGateway, c.llmRoute and c.llmProxyBypassed
// (docs/capsule-llm-proxy.md §5.4):
//
//	proxy configured?
//	 ├─ no  → today's logic: gateway secret ? gateway : direct
//	 └─ yes → probe <url>/healthz from inside the sandbox
//	          ├─ 200 (or the probe could not run) → proxy
//	          ├─ fails, gateway secret and fallback=gateway → gateway (WARN, bypassed)
//	          └─ fails, otherwise → launch error
//
// Without a proxy, the sbx calls and the outcome are exactly what Run did
// before: one `sbx secret ls`, whose failure fails the launch, because
// falling back to the default API on a TLS-inspecting network only fails
// later, less clearly.
func (c *Config) resolveLLMRoute(ctx context.Context, run commandFunc, out sbx.OutputFunc) error {
	c.useProxy, c.useGateway, c.llmProxyBypassed = false, false, ""
	if c.LLMProxyURL != "" {
		p := probeLLMProxy(ctx, sbx.RunFunc(run), c.SbxPath, c.SandboxName, c.LLMProxyURL)
		if p.OK {
			if p.Skipped {
				fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING LLM proxy probe skipped (%s); using the proxy anyway\n", c.SessionID, p.Reason)
			}
			c.useProxy, c.llmRoute = true, sbx.LLMRouteProxy
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: LLM route: proxy (%s)\n", c.SessionID, sbx.RedactLLMProxyURL(c.LLMProxyURL))
			return nil
		}
		c.llmProxyBypassed = p.Reason
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING LLM proxy %s unreachable from sandbox %q: %s\n",
			c.SessionID, sbx.RedactLLMProxyURL(c.LLMProxyURL), c.SandboxName, p.Reason)
		if c.LLMProxyFallback == sbx.LLMProxyFallbackFail {
			return fmt.Errorf("acpwrapper: LLM proxy %s unreachable from sandbox %q (%s) and --llm-proxy-fallback=fail; check that the orch daemon runs with --llm-proxy (daemon.log, llm_proxy_started in the audit log) and that `sbx policy ls` allows host.docker.internal on its port",
				sbx.RedactLLMProxyURL(c.LLMProxyURL), c.SandboxName, p.Reason)
		}
	}
	useGateway, err := gatewaySecretConfigured(ctx, out, *c)
	if err != nil {
		return fmt.Errorf("acpwrapper: cannot tell whether sbx holds the %s secret, not starting the agent without knowing whether to set ANTHROPIC_BASE_URL: %w", gatewayHost, err)
	}
	if c.LLMProxyURL != "" && !useGateway {
		return fmt.Errorf("acpwrapper: LLM proxy %s unreachable from sandbox %q (%s), and no sbx secret targeting %s applies to it to fall back to; check that the orch daemon runs with --llm-proxy (daemon.log, llm_proxy_started in the audit log) and that `sbx policy ls` allows host.docker.internal on its port",
			sbx.RedactLLMProxyURL(c.LLMProxyURL), c.SandboxName, c.llmProxyBypassed, gatewayHost)
	}
	c.useGateway = useGateway
	c.llmRoute = sbx.LLMRouteDirect
	if useGateway {
		c.llmRoute = sbx.LLMRouteGateway
	}
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: LLM route: %s (%s)\n", c.SessionID, c.llmRoute, c.llmURL())
	return nil
}
