package runner

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// The `:session` sandbox follows sbx-create.sh step for step, so a session
// opened from the TUI and one made by hand are the same thing:
//
//  1. mint a per-sandbox MCP gateway (dynamic, over SessionMCPServers — none
//     by default, so the agent attaches what it needs with mcp-add);
//  2. `sbx create claude [--kit <Kit>] -t <Image> --pull missing -e MCP_URL=…
//     -e <claude env> <workspaces…>`, then allow the gateway's port, install
//     the extra CA when Runner.ExtraCACerts is set (also on reuse), and
//     record the gateway;
//  3. attach the tab with `sbx run --name <sandbox> -e …`, so the pty runs the
//     sandbox's own interactive claude. With the ACP image that `claude` is
//     its shim, which registers MCP_URL as the `okta-gateway` MCP server.
//
// An existing sandbox with the same mounts is reused (its gateway reused or
// replaced); one with different mounts is removed and recreated.

// sessionGateway is the gateway manager for a `:session` sandbox: dynamic
// unless MCPGatewayStatic, over SessionMCPServers.
func (r *Runner) sessionGateway() (mcpgateway.Manager, error) {
	return r.sessionGatewayFor(InteractiveSpec{})
}

// sessionGatewayFor is sessionGateway for a spec that may override the server
// set (StaticMCPs) and the dynamic flag (DynamicMCPs). The zero spec is the
// `:session` gateway. MCPGatewayStatic still forces dynamic off.
func (r *Runner) sessionGatewayFor(spec InteractiveSpec) (mcpgateway.Manager, error) {
	servers := r.SessionMCPServers
	if spec.StaticMCPs != nil {
		servers = spec.StaticMCPs
	}
	dynamic := !r.MCPGatewayStatic
	if spec.DynamicMCPs != nil {
		dynamic = dynamic && *spec.DynamicMCPs
	}
	return r.mcpGateway(nonBlank(servers), dynamic)
}

// SandboxConflictError reports that a sandbox of the requested name exists
// with different mounts and the spec forbade recreating it (NoRecreate).
type SandboxConflictError struct {
	Name     string
	Existing []string
	Wanted   []string
}

func (e *SandboxConflictError) Error() string {
	return fmt.Sprintf("sandbox %q exists with different mounts (existing %v, wanted %v)", e.Name, e.Existing, e.Wanted)
}

func (r *Runner) sbxBin() string {
	if r.SbxPath != "" {
		return r.SbxPath
	}
	return "sbx"
}

func (r *Runner) sbxRunner() sbx.RunFunc {
	if r.sbxRun != nil {
		return r.sbxRun
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
}

// RemoveSandbox deletes an interactive sandbox with `sbx rm --force` and
// releases its MCP gateway, for the TUI's delete of an exited agent. The
// caller has checked that no tab is attached to it.
func (r *Runner) RemoveSandbox(ctx context.Context, name string) error {
	if err := r.sbxClient().Remove(ctx, name); err != nil {
		return err
	}
	if gw, err := r.mcpGateway(nil, false); err == nil {
		gw.Release(ctx, name)
	}
	return nil
}

// sbxClient is the sbx.Client for the JSON-parsed sbx calls of a `:session`
// launch (`sbx ls`, `sbx secret ls`): retried and serialized under the same
// lock file as acp-wrapper's (sbx.LockPath beside the sessions root, else
// sbx.DefaultLockPath). With an sbxRun test seam the seam's (combined)
// output is decoded and the backoff is skipped.
func (r *Runner) sbxClient() sbx.Client {
	q := sbx.Client{Run: sbx.ExecOutput, SbxPath: r.sbxBin(), LockPath: sbx.DefaultLockPath()}
	if r.sbxRun != nil {
		q.Run = sbx.Combined(r.sbxRun)
		q.Sleep = func(context.Context, time.Duration) error { return nil }
	}
	if root, err := r.sessionsRoot(); err == nil {
		q.LockPath = sbx.LockPath(root)
	}
	return q
}

// sessionEnv is the `-e` flags shared by `sbx create` and `sbx run`: MCP_URL
// (when there is a gateway), the claude env, and ANTHROPIC_BASE_URL when sbx
// can authenticate to the LLM gateway.
func sessionEnv(mcpURL string, useGateway bool) []string {
	var args []string
	if mcpURL != "" {
		args = append(args, "-e", mcpgateway.EnvVar+"="+mcpURL)
	}
	for _, kv := range sbx.ClaudeEnv {
		args = append(args, "-e", kv)
	}
	if useGateway {
		args = append(args, "-e", sbx.GatewayBaseURLEnv)
	}
	return args
}

// ensureSessionSandbox makes the `:session` sandbox exist with exactly
// workspaces mounted and returns the env (`-e` flags) to attach with.
func (r *Runner) ensureSessionSandbox(ctx context.Context, name string, workspaces []string, gw mcpgateway.Manager, h Harness, noRecreate bool, step func(string)) ([]string, error) {
	tr := lifecycle.From(ctx)
	run, bin := r.tracedSbxRun(ctx), r.sbxBin()
	if step == nil {
		step = func(string) {}
	}
	span := tr.Begin("extra_ca_load")
	ca, err := loadSpecExtraCA(r.ExtraCACerts)
	span.End(err)
	if err != nil {
		return nil, err
	}
	// As acp-wrapper does: a gateway that is still starting must not leave the
	// session without MCP_URL baked into a brand-new sandbox.
	if gw.Enabled() {
		step("Waiting for the MCP gateway…")
	}
	if err := tr.Phase("gateway_wait", func() error {
		return gw.WaitReady(ctx, name, r.MCPGatewayReadyTimeout)
	}); err != nil {
		return nil, fmt.Errorf("MCP gateway (okta-gateway) unavailable: %w", err)
	}
	// Unlike acp-wrapper this goes on without the gateway when sbx can't say
	// (audited), so a flaky `sbx secret ls` doesn't block opening a sandbox.
	span = tr.Begin("llm_secret_check")
	global, scoped, err := r.tracedSbxClient(ctx).GatewayScopes(ctx, name)
	span.End(err)
	if err != nil {
		r.audit("session_llm_gateway_unknown", "sandbox", name, "err", err.Error())
	}
	useGateway := global || scoped
	gwRules, err := gw.PolicyRules()
	if err != nil {
		return nil, fmt.Errorf("mcp gateway policy: %w", err)
	}

	span = tr.Begin("sandbox_list")
	list, err := r.tracedSbxClient(ctx).List(ctx)
	span.End(err)
	if err != nil {
		return nil, err
	}
	var existing []string
	found := false
	for _, s := range list {
		if s.Name == name {
			existing, found = s.Workspaces, true
		}
	}
	if found && !sameWorkspaceSet(existing, workspaces) {
		if noRecreate {
			return nil, &SandboxConflictError{Name: name, Existing: existing, Wanted: workspaces}
		}
		step("Removing sandbox " + name + ": its mounts changed…")
		span := tr.Begin("sandbox_remove")
		if out, err := run(ctx, bin, "rm", "--force", name); err != nil {
			err = fmt.Errorf("sbx rm %s: %w: %s", name, err, strings.TrimSpace(string(out)))
			span.End(err)
			return nil, err
		}
		gw.Release(ctx, name)
		span.End(nil)
		found = false
		// sbx deletes a sandbox-scoped secret with the sandbox, so one that
		// was the only reason for the gateway no longer applies.
		useGateway = global
		if scoped && !global {
			r.audit("session_llm_gateway_scoped_secret_lost", "sandbox", name)
		}
	}

	if !found {
		// Mint before the sandbox exists so MCP_URL is baked into it; record
		// once the sandbox and its policies are in place, DELETE on failure.
		step("Creating sandbox " + name + " (the first launch can pull an image)…")
		span := tr.Begin("gateway_prepare")
		rec := gw.Prepare(ctx, name)
		span.End(nil)
		span = tr.Begin("sandbox_create")
		fail := func(err error) ([]string, error) {
			span.End(err)
			gw.Discard(ctx, rec)
			return nil, err
		}
		args := []string{"create", "claude", "--name", name}
		args = append(args, sessionEnv(rec.SandboxURL, useGateway)...)
		if kit := strings.TrimSpace(h.Kit); kit != "" {
			args = append(args, "--kit", kit)
		}
		if img := strings.TrimSpace(h.Image); img != "" {
			args = append(args, "-t", img, "--pull", "missing")
		}
		args = append(args, workspaces...)
		if out, err := run(ctx, bin, args...); err != nil {
			return fail(fmt.Errorf("sbx create %s: %w: %s", name, err, strings.TrimSpace(string(out))))
		}
		span.End(nil)
		span = tr.Begin("policy_apply")
		for _, rule := range gwRules {
			if out, err := run(ctx, bin, rule.CLIArgs(name)...); err != nil {
				return fail(fmt.Errorf("sbx policy %s %s %s %s: %w: %s",
					rule.Action, rule.Kind, name, rule.Resource, err, strings.TrimSpace(string(out))))
			}
		}
		span.End(nil)
		span = tr.Begin("extra_ca_install")
		if _, err := sbx.EnsureExtraCA(ctx, run, bin, name, ca); err != nil {
			return fail(err)
		}
		span.End(nil)
		span = tr.Begin("gateway_save")
		err := gw.Save(rec)
		span.End(err)
		if err != nil {
			gw.Discard(ctx, rec)
		}
	} else {
		step("Reusing sandbox " + name + "…")
		// Best effort, as acp-wrapper does: a sandbox created before the gateway
		// was configured can still reach it.
		span := tr.Begin("policy_reapply")
		for _, rule := range gwRules {
			_, _ = run(ctx, bin, rule.CLIArgs(name)...)
		}
		span.End(nil)
		// A reused sandbox may predate the extra CA setting.
		span = tr.Begin("extra_ca_install")
		_, err := sbx.EnsureExtraCA(ctx, run, bin, name, ca)
		span.End(err)
		if err != nil {
			return nil, err
		}
	}

	// Reuse the recorded gateway, or replace a gone one. MCP_URL is passed on
	// every attach, and also written to the sandbox's persistent env file so a
	// shell opened in it sees the gateway the shim registers.
	mcpURL := ""
	if gw.Enabled() {
		span := tr.Begin("gateway_ensure")
		rec, err := gw.Ensure(ctx, name)
		span.End(err)
		if err != nil {
			r.audit("mcp_gateway_failed", "sandbox", name, "error", err.Error())
		} else {
			mcpURL = rec.SandboxURL
			span := tr.Begin("gateway_persist_env")
			out, err := run(ctx, bin, mcpgateway.PersistEnvArgs(name, mcpURL)...)
			span.End(err)
			if err != nil {
				r.audit("mcp_gateway_persist_failed", "sandbox", name, "error", strings.TrimSpace(err.Error()+": "+string(out)))
			}
		}
	}
	return sessionEnv(mcpURL, useGateway), nil
}

// sessionAgentArgs are the claude arguments that open (or resume) the stable
// conversation id. `claude --session-id <id>` only CREATES a conversation and
// fails if one exists, so the transcript is probed first: the sandbox's
// ~/.claude/projects is a persistent volume, so an existing transcript means
// --resume. The id is a v5 UUID (hex and hyphens), safe to interpolate.
// A model other than ""/"default" is appended as `--model <model>`; it is one
// argv element, never interpolated into a shell.
func (r *Runner) sessionAgentArgs(ctx context.Context, name, id, model string) []string {
	var args []string
	if id != "" {
		args = r.sessionIDArgs(ctx, name, id)
	}
	if m := strings.TrimSpace(model); m != "" && m != "default" {
		args = append(args, "--model", m)
	}
	return args
}

func (r *Runner) sessionIDArgs(ctx context.Context, name, id string) []string {
	probe := fmt.Sprintf(`ls ~/.claude/projects/*/%s.jsonl >/dev/null 2>&1`, id)
	if _, err := r.tracedSbxRun(ctx)(ctx, r.sbxBin(), "exec", name, "--", "sh", "-c", probe); err == nil {
		return []string{"--resume", id}
	}
	return []string{"--session-id", id}
}

func (r *Runner) audit(event string, kv ...string) {
	if r.Audit != nil {
		r.Audit.Log(event, kv...)
	}
}
