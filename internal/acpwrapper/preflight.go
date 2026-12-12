package acpwrapper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// Steps of sandbox_checks, the one `sbx exec` that runs the in-sandbox
// preflights (see preflight).
const (
	checkLLMTLS  = "llm_tls"
	checkGitTLS  = "git_tls"
	checkSSHKey  = "ssh_agent"
	checkPushSSH = "push"
)

// preflight readies an existing sandbox for its agent: its MCP gateway
// (gateway_ensure, then okta_preflight when required), the sweep of gone
// sandboxes' gateways, whether to use the LLM gateway (`sbx secret ls`), and
// the in-sandbox checks — LLM and git TLS, the forwarded SSH agent for
// signing, the push probe — which run as one `sbx exec` (sandbox_checks)
// instead of one exec each.
//
// The three chains are independent and run at the same time; their outcomes
// are then judged in the order the checks used to run one after another, so
// the error a launch fails with is the same. If the batched exec cannot run
// at all, the checks are run one by one as before, so a transient sbx error
// cannot pass for a missing key or a bad certificate.
//
// run and out are the untraced command seams (execCommand and
// sbx.ExecOutput in production); each concurrent phase traces its own
// commands. The returned Config carries mcpURL, useGateway and the signing
// and push outcomes.
func preflight(ctx context.Context, run commandFunc, out sbx.OutputFunc, c Config) (Config, error) {
	tr := lifecycle.From(ctx)
	var wg sync.WaitGroup

	var mcpURL string
	var oktaErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		span := tr.BeginConcurrent("gateway_ensure")
		mcpURL = ensureMCPGateway(ctx, commandFunc(span.Run(run)), c)
		span.End(nil)
		if c.RequireOktaGateway {
			cg := c
			cg.mcpURL = mcpURL
			span := tr.BeginConcurrent("okta_preflight")
			oktaErr = requireOktaGateway(ctx, commandFunc(span.Run(run)), cg)
			span.End(oktaErr)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		span := tr.BeginConcurrent("gateway_sweep")
		cs := c
		cs.sbxOutput = span.Output(out)
		sweepMCPGateways(ctx, commandFunc(span.Run(run)), cs)
		span.End(nil)
	}()

	var useGateway bool
	var secretErr, llmErr, gitErr, pushErr error
	var signChecked, signOK bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		span := tr.BeginConcurrent("llm_secret_check")
		useGateway, secretErr = gatewaySecretConfigured(ctx, span.Output(out), c)
		span.End(secretErr)
		if secretErr != nil {
			return
		}
		cc := c
		cc.useGateway = useGateway
		llmErr, gitErr, signChecked, signOK, pushErr = sandboxChecks(ctx, run, cc)
	}()
	wg.Wait()

	c.mcpURL = mcpURL
	if oktaErr != nil {
		return c, oktaErr
	}
	// Route the agent through the LLM gateway only when sbx can authenticate
	// it there; otherwise leave ANTHROPIC_BASE_URL unset (the default API).
	// Not knowing is a failure, not "no secret": falling back to the default
	// API on a TLS-inspecting network only fails later, less clearly.
	if secretErr != nil {
		err := fmt.Errorf("acpwrapper: cannot tell whether sbx holds the %s secret, not starting the agent without knowing whether to set ANTHROPIC_BASE_URL: %w", gatewayHost, secretErr)
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
		return c, err
	}
	c.useGateway = useGateway
	fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: LLM gateway %s: %v\n", c.SessionID, gatewayHost, useGateway)
	for _, err := range []error{llmErr, gitErr} {
		if err != nil {
			fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, err)
			return c, err
		}
	}

	// Signing: when signing is configured, the forwarded agent must actually
	// reach a key. This runs fresh on every Run() — every retry of a task is
	// a new acp-wrapper — whether the sandbox was just created or reused: the
	// forwarded agent at /run/ssh-agent.sock is a host-level property proxied
	// live by sandboxd, so a retry after the sandboxd/ssh-agent issue was
	// fixed signs again. A failed check clears c.SigningKey
	// (withSigningPreflightResult) so `git commit` succeeds unsigned instead
	// of hard-failing, and is recorded in session.json (SigningBroken).
	if signChecked && !signOK {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING signing preflight FAILED — the SSH "+
			"agent forwarded into sandbox %q has no key. Commit signing is DISABLED for this session "+
			"so `git commit` still succeeds (UNSIGNED) instead of hard-failing. Likely sandboxd was restarted without "+
			"the private ssh-agent started by workingman-start; run workingman-check-signing to fix.\n",
			c.SessionID, c.SandboxName)
	} else if signChecked {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: signing preflight OK — forwarded agent holds a key\n", c.SessionID)
	}
	c = withSigningPreflightResult(c, signChecked, signOK)

	// Push: the commit agent's last step is `git push` over ssh, which depends
	// on the same forwarded agent but is NOT covered by the signing check.
	// Fail loudly and early rather than at push time.
	if pushErr != nil {
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: ERROR %v\n", c.SessionID, pushErr)
		c.pushPreflightFailed = true
		return c, pushErr
	}
	return c, nil
}

// sandboxChecks runs the in-sandbox preflights as one exec (sandbox_checks)
// and judges each: the LLM and git TLS errors, whether signing was checked
// and the agent holds a key, and the push error. When the exec itself fails
// it runs them one by one (llm_tls_preflight, git_tls_preflight,
// signing_preflight, push_preflight), as Run used to.
func sandboxChecks(ctx context.Context, run commandFunc, c Config) (llmErr, gitErr error, signChecked, signOK bool, pushErr error) {
	tr := lifecycle.From(ctx)
	steps := []sbx.Step{
		{Name: checkLLMTLS, Script: llmTLSProbe, Arg: c.llmURL()},
		{Name: checkGitTLS, Script: gitTLSProbe, Arg: gitProbeURL},
	}
	signChecked = c.SigningKey != ""
	if signChecked {
		steps = append(steps, sbx.Step{Name: checkSSHKey, Script: "ssh-add -l"})
	}
	if c.Push {
		steps = append(steps, sbx.Step{Name: checkPushSSH, Script: gitsign.PushProbeScript})
	}
	span := tr.BeginConcurrent("sandbox_checks")
	res, err := sbx.RunSteps(ctx, sbx.RunFunc(span.Run(run)), c.SbxPath, c.SandboxName, steps)
	if err != nil {
		span.End(err)
		fmt.Fprintf(os.Stderr, "acp-wrapper: session %s: WARNING batched preflight exec failed (%v); running the checks one by one\n", c.SessionID, err)
		phase := func(name string, fn func(commandFunc) error) error {
			s := tr.BeginConcurrent(name)
			err := fn(commandFunc(s.Run(run)))
			s.End(err)
			return err
		}
		llmErr = phase("llm_tls_preflight", func(run commandFunc) error { return llmTLSPreflight(ctx, run, c) })
		gitErr = phase("git_tls_preflight", func(run commandFunc) error { return gitTLSPreflight(ctx, run, c) })
		_ = phase("signing_preflight", func(run commandFunc) error {
			signChecked, signOK = signingPreflight(ctx, run, c)
			if signChecked && !signOK {
				return errNoSigningKey
			}
			return nil
		})
		pushErr = phase("push_preflight", func(run commandFunc) error { return pushPreflightError(ctx, run, c) })
		return
	}
	notRun := errors.New("the check did not run")
	result := func(name string) (string, error) {
		if s := res[name]; s.Ran {
			return s.Output, nil
		}
		return "", notRun
	}
	out, rerr := result(checkLLMTLS)
	llmErr = llmTLSResult(c, out, rerr)
	out, rerr = result(checkGitTLS)
	gitErr = gitTLSResult(c, out, rerr)
	if signChecked {
		s := res[checkSSHKey]
		signOK = s.OK() && strings.Contains(s.Output, "SHA256:")
	}
	if c.Push {
		if r := gitsign.PushProbeResult(res[checkPushSSH].Output); !r.OK {
			pushErr = fmt.Errorf("acpwrapper: push preflight FAILED for sandbox %q: %s", c.SandboxName, r.Reason)
		}
	}
	switch {
	case llmErr != nil:
		span.End(llmErr)
	case gitErr != nil:
		span.End(gitErr)
	case pushErr != nil:
		span.End(pushErr)
	case signChecked && !signOK:
		span.End(errNoSigningKey)
	default:
		span.End(nil)
	}
	return
}

// errNoSigningKey is the lifecycle outcome of a failed signing check.
var errNoSigningKey = errors.New("forwarded SSH agent holds no key; signing off")
