package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/policy"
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
// A codex harness (Harness.IsCodex) differs only in the agent: `sbx create
// codex` from the codex-acp image with sbx.CodexEnv instead of the claude
// env, and a tab running the image's `codex` shim, which registers MCP_URL
// (and the LLM gateway's model provider) the same way.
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
// with different mounts, or (ExistingAgent set) runs a different agent than
// the requested harness, and the spec forbade recreating it (NoRecreate).
type SandboxConflictError struct {
	Name     string
	Existing []string
	Wanted   []string
	// ExistingAgent and WantedAgent are the sandbox's agent (AgentClaude,
	// AgentCodex) and the harness's, set only for an agent conflict.
	ExistingAgent string
	WantedAgent   string
}

func (e *SandboxConflictError) Error() string {
	if e.ExistingAgent != "" {
		return fmt.Sprintf("sandbox %q exists running %s, not the requested harness's %s", e.Name, e.ExistingAgent, e.WantedAgent)
	}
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
// (when there is a gateway), the agent's env (sbx.ClaudeEnv, or sbx.CodexEnv
// for codex), and ANTHROPIC_BASE_URL when sbx can authenticate to the LLM
// gateway.
func sessionEnv(mcpURL string, useGateway, codex bool) []string {
	var args []string
	if mcpURL != "" {
		args = append(args, "-e", mcpgateway.EnvVar+"="+mcpURL)
	}
	env := sbx.ClaudeEnv
	if codex {
		env = sbx.CodexEnv
	}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	if useGateway {
		args = append(args, "-e", sbx.GatewayBaseURLEnv)
	}
	return args
}

// sessionSandbox is what ensureSessionSandbox set up.
type sessionSandbox struct {
	// env is the `-e` flags to attach with.
	env []string
	// created is true when the sandbox was just created: it holds no
	// transcript yet, so there is nothing to probe for --resume.
	created bool
	// mcpURL is the gateway URL the attach passes, "" without one; it is
	// still to be written into the sandbox's env file (sandbox_prepare).
	mcpURL string
	// ca is the extra CA bundle still to be installed (sandbox_prepare).
	ca sbx.ExtraCA
	// codex is true for a codex harness's sandbox: its conversations are
	// Codex's, so sandbox_prepare probes for those instead.
	codex bool
}

// ensureSessionSandbox makes the `:session` sandbox exist with exactly
// workspaces mounted, with its gateway and policies, and returns what the
// attach needs. listed, when non-nil, is a `sbx ls` taken just before (the
// conflict check's) and is used instead of listing again. The in-sandbox
// steps (extra CA, MCP_URL env file) are left to setupInteractive, which
// runs them in one `sbx exec` with the signing and transcript probes.
//
// The independent calls overlap: `sbx ls` and `sbx secret ls` run while the
// MCP gateway's health is checked, and a new sandbox's gateway is minted
// while `sbx secret ls` may still be running. (Both sbx calls take the sbx
// lock, so they do not run at the same time as each other.)
func (r *Runner) ensureSessionSandbox(ctx context.Context, name string, workspaces []string, gw mcpgateway.Manager, h Harness, noRecreate bool, listed []sbx.Sandbox, step func(string)) (sessionSandbox, error) {
	tr := lifecycle.From(ctx)
	run, bin := r.tracedSbxRun(ctx), r.sbxBin()
	if err := r.checkPromptMounts(workspaces); err != nil {
		return sessionSandbox{}, err
	}
	if step == nil {
		step = func(string) {}
	}
	span := tr.Begin("extra_ca_load")
	ca, err := loadSpecExtraCA(r.ExtraCACerts)
	span.End(err)
	if err != nil {
		return sessionSandbox{}, err
	}

	type scopes struct {
		global, scoped bool
		err            error
	}
	secrets := make(chan scopes, 1)
	go func() {
		span := tr.BeginConcurrent("llm_secret_check")
		q := r.sbxClient()
		q.Run = span.Output(q.Run)
		var s scopes
		s.global, s.scoped, s.err = q.GatewayScopes(ctx, name)
		span.End(s.err)
		secrets <- s
	}()
	type listing struct {
		list []sbx.Sandbox
		err  error
	}
	lists := make(chan listing, 1)
	if listed != nil {
		lists <- listing{list: listed}
	} else {
		go func() {
			span := tr.BeginConcurrent("sandbox_list")
			q := r.sbxClient()
			q.Run = span.Output(q.Run)
			var l listing
			l.list, l.err = q.List(ctx)
			span.End(l.err)
			lists <- l
		}()
	}
	var sec *scopes
	waitSecrets := func() scopes {
		if sec == nil {
			s := <-secrets
			sec = &s
			// Unlike acp-wrapper this goes on without the gateway when sbx
			// can't say (audited), so a flaky `sbx secret ls` doesn't block
			// opening a sandbox.
			if s.err != nil {
				r.audit("session_llm_gateway_unknown", "sandbox", name, "err", s.err.Error())
			}
		}
		return *sec
	}

	// As acp-wrapper does: a gateway that is still starting must not leave the
	// session without MCP_URL baked into a brand-new sandbox.
	if gw.Enabled() {
		step("Waiting for the MCP gateway…")
	}
	if err := tr.Phase("gateway_wait", func() error {
		return gw.WaitReady(ctx, name, r.MCPGatewayReadyTimeout)
	}); err != nil {
		return sessionSandbox{}, fmt.Errorf("MCP gateway (okta-gateway) unavailable: %w", err)
	}
	gwRules, err := gw.PolicyRules()
	if err != nil {
		return sessionSandbox{}, fmt.Errorf("mcp gateway policy: %w", err)
	}

	l := <-lists
	if l.err != nil {
		return sessionSandbox{}, l.err
	}
	var existing []string
	found := false
	for _, s := range l.list {
		if s.Name == name {
			existing, found = s.Workspaces, true
		}
	}
	useGatewayOverride := (*bool)(nil)
	if found && !sameWorkspaceSet(existing, workspaces) {
		if noRecreate {
			return sessionSandbox{}, &SandboxConflictError{Name: name, Existing: existing, Wanted: workspaces}
		}
		sc := waitSecrets()
		step("Removing sandbox " + name + ": its mounts changed…")
		span := tr.Begin("sandbox_remove")
		if out, err := run(ctx, bin, "rm", "--force", name); err != nil {
			err = fmt.Errorf("sbx rm %s: %w: %s", name, err, strings.TrimSpace(string(out)))
			span.End(err)
			return sessionSandbox{}, err
		}
		gw.Release(ctx, name)
		span.End(nil)
		found = false
		// sbx deletes a sandbox-scoped secret with the sandbox, so one that
		// was the only reason for the gateway no longer applies.
		useGatewayOverride = &sc.global
		if sc.scoped && !sc.global {
			r.audit("session_llm_gateway_scoped_secret_lost", "sandbox", name)
		}
	}
	useGateway := func() bool {
		if useGatewayOverride != nil {
			return *useGatewayOverride
		}
		sc := waitSecrets()
		return sc.global || sc.scoped
	}

	sb := sessionSandbox{ca: ca, created: !found, codex: h.IsCodex()}
	if !found {
		// Mint before the sandbox exists so MCP_URL is baked into it; record
		// once the sandbox and its policies are in place, DELETE on failure.
		step("Creating sandbox " + name + " (the first launch can pull an image)…")
		span := tr.Begin("gateway_prepare")
		rec := gw.Prepare(ctx, name)
		span.End(nil)
		args := []string{"create", h.sbxAgent(), "--name", name}
		args = append(args, sessionEnv(rec.SandboxURL, useGateway(), sb.codex)...)
		span = tr.Begin("sandbox_create")
		fail := func(err error) (sessionSandbox, error) {
			span.End(err)
			gw.Discard(ctx, rec)
			return sessionSandbox{}, err
		}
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
		// The gateway's rules (host.docker.internal:<port>, localhost:<port>)
		// go in one call, as sbx-create.sh does.
		span = tr.Begin("policy_apply")
		for _, b := range policy.Batches(gwRules) {
			if out, err := run(ctx, bin, b.CLIArgs(name)...); err != nil {
				r0 := b.Rules[0]
				return fail(fmt.Errorf("sbx policy %s %s %s %s: %w: %s",
					r0.Action, r0.Kind, name, b.Resources(), err, strings.TrimSpace(string(out))))
			}
		}
		span.End(nil)
		span = tr.Begin("gateway_save")
		err := gw.Save(rec)
		span.End(err)
		if err != nil {
			gw.Discard(ctx, rec)
		} else if rec.ID != "" {
			// Just minted and recorded: no need for Ensure to load it back
			// and ask the gateway whether it is alive.
			sb.mcpURL = rec.SandboxURL
		}
	} else {
		step("Reusing sandbox " + name + "…")
		// Best effort, as acp-wrapper does: a sandbox created before the gateway
		// was configured can still reach it.
		span := tr.Begin("policy_reapply")
		for _, b := range policy.Batches(gwRules) {
			_, _ = run(ctx, bin, b.CLIArgs(name)...)
		}
		span.End(nil)
	}

	// Reuse the recorded gateway, or replace a gone one (or mint the one
	// Prepare could not). MCP_URL is passed on every attach, and also written
	// to the sandbox's persistent env file (sandbox_prepare) so a shell
	// opened in it sees the gateway the shim registers.
	if gw.Enabled() && sb.mcpURL == "" {
		span := tr.Begin("gateway_ensure")
		rec, err := gw.Ensure(ctx, name)
		span.End(err)
		if err != nil {
			r.audit("mcp_gateway_failed", "sandbox", name, "error", err.Error())
		} else {
			sb.mcpURL = rec.SandboxURL
		}
	}
	sb.env = sessionEnv(sb.mcpURL, useGateway(), sb.codex)
	return sb, nil
}

// Steps of sandbox_prepare, the one `sbx exec` that does a launch's
// in-sandbox work (see prepareSandbox).
const (
	stepExtraCA    = "extra_ca"
	stepPersistEnv = "persist_env"
	stepSSHAgent   = "ssh_agent"
	stepTranscript = "transcript"
	stepAgent      = "agent"
)

// agentProbe prints the sandbox's agent, AgentCodex or AgentClaude: only the
// codex-acp image has codex-acp-client (the claude image and the stock
// claude template have claude-acp-client or nothing). sbx ls does not say
// which agent a sandbox runs, so a reused sandbox is probed for it.
const agentProbe = `if command -v codex-acp-client >/dev/null 2>&1; then echo ` + AgentCodex + `; else echo ` + AgentClaude + `; fi`

// transcriptProbe exits 0 when the conversation $1 has a transcript.
// `claude --session-id <id>` only CREATES a conversation and fails if one
// exists, so the transcript is probed first: the sandbox's ~/.claude/projects
// is a persistent volume, so an existing transcript means --resume. The id is
// passed as an argument, never interpolated.
const transcriptProbe = `ls ~/.claude/projects/*/"$1".jsonl >/dev/null 2>&1`

// codexTranscriptProbe exits 0 when the sandbox holds a Codex session. Codex
// picks its own session ids, so a codex tab does not open a stable id: it
// resumes the sandbox's latest session (`codex resume --last`) when there is
// one.
const codexTranscriptProbe = `find ~/.codex/sessions -name 'rollout-*.jsonl' 2>/dev/null | grep -q .`

// preparedSandbox is what sandbox_prepare found.
type preparedSandbox struct {
	// signingMissing are the signing keys the forwarded SSH agent does not
	// hold (only meaningful when signing was checked).
	signingMissing []string
	// resume is true when the conversation already has a transcript.
	resume bool
	// agent is the reused sandbox's agent (AgentClaude or AgentCodex), ""
	// for a new sandbox or when the probe did not run or gave no answer.
	agent string
}

// prepareSandbox does a launch's in-sandbox work in one `sbx exec`
// (sbx.RunSteps) instead of one each: install the extra CA, write MCP_URL
// into the sandbox's env file, check the forwarded SSH agent holds the keys
// signing uses (signing enabled) and probe for the conversation's transcript (a reused
// sandbox and a conversation id). A failed CA install fails the launch; a
// failed env file write is audited; the other two only decide signing and
// --resume. When the exec itself fails, every check counts as failed.
func (r *Runner) prepareSandbox(ctx context.Context, name string, sb sessionSandbox, signing gitsign.Signing, convo string) (preparedSandbox, error) {
	var steps []sbx.Step
	if len(sb.ca.PEM) > 0 {
		a := sbx.ExtraCAInstallArgs(name, sb.ca.PEM)
		steps = append(steps, sbx.Step{Name: stepExtraCA, Script: sbx.ExtraCAScript, Arg: a[len(a)-1]})
	}
	if sb.mcpURL != "" {
		a := mcpgateway.PersistEnvArgs(name, sb.mcpURL)
		steps = append(steps, sbx.Step{Name: stepPersistEnv, Script: a[len(a)-3], Arg: sb.mcpURL})
	}
	if signing.Enabled() {
		steps = append(steps, sbx.Step{Name: stepSSHAgent, Script: "ssh-add -L"})
	}
	if !sb.created {
		steps = append(steps, sbx.Step{Name: stepAgent, Script: agentProbe})
	}
	switch {
	case sb.created:
	case sb.codex:
		steps = append(steps, sbx.Step{Name: stepTranscript, Script: codexTranscriptProbe})
	case convo != "":
		steps = append(steps, sbx.Step{Name: stepTranscript, Script: transcriptProbe, Arg: convo})
	}
	if len(steps) == 0 {
		return preparedSandbox{}, nil
	}
	tr := lifecycle.From(ctx)
	span := tr.Begin("sandbox_prepare")
	res, execErr := sbx.RunSteps(ctx, r.tracedSbxRun(ctx), r.sbxBin(), name, steps)
	var p preparedSandbox
	var err error
	if len(sb.ca.PEM) > 0 {
		if s := res[stepExtraCA]; !s.OK() {
			cause := execErr
			if cause == nil {
				cause = fmt.Errorf("exit status %d", s.Exit)
			}
			err = fmt.Errorf("install extra CA (%s) into sandbox %q: %w: %s", sb.ca.Path, name, cause, s.Output)
		}
	}
	if sb.mcpURL != "" {
		if s := res[stepPersistEnv]; !s.OK() {
			msg := s.Output
			if execErr != nil {
				msg = execErr.Error()
			}
			r.audit("mcp_gateway_persist_failed", "sandbox", name, "error", strings.TrimSpace(fmt.Sprintf("exit status %d: %s", s.Exit, msg)))
		}
	}
	if signing.Enabled() {
		p.signingMissing = signing.Keys()
		if s := res[stepSSHAgent]; s.OK() {
			p.signingMissing = gitsign.MissingKeys(s.Output, p.signingMissing)
		}
	}
	p.resume = res[stepTranscript].OK()
	if s := res[stepAgent]; s.OK() && (s.Output == AgentClaude || s.Output == AgentCodex) {
		p.agent = s.Output
	}
	switch {
	case err != nil:
		span.End(err)
	case len(p.signingMissing) > 0:
		span.End(errors.New("forwarded SSH agent lacks a signing key; signing off for it"))
	default:
		span.End(execErr)
	}
	return p, err
}

// sessionAgentArgs are the claude arguments that open (resume, when the
// transcript exists) the stable conversation id. The id is a v5 UUID (hex
// and hyphens). A model other than ""/"default" is appended as `--model
// <model>`; it is one argv element, never interpolated into a shell. A
// non-empty appendPrompt comes last, as `--append-system-prompt <text>`, also
// one element.
func sessionAgentArgs(id string, resume bool, model, appendPrompt string) []string {
	var args []string
	switch {
	case id != "" && resume:
		args = []string{"--resume", id}
	case id != "":
		args = []string{"--session-id", id}
	}
	if m := strings.TrimSpace(model); m != "" && m != "default" {
		args = append(args, "--model", m)
	}
	if appendPrompt != "" {
		args = append(args, "--append-system-prompt", appendPrompt)
	}
	return args
}

// codexSessionArgs are sessionAgentArgs for a codex tab: `resume --last`
// when the sandbox already holds a Codex session (resume), and the model
// other than ""/"default" as `--model <model>`. A non-empty role comes
// first, as the top-level option `-c developer_instructions=<text>` with the
// text a TOML basic string (JSON's string encoding is one), so Codex never
// reads it as another TOML value; the pair is two argv elements.
func codexSessionArgs(resume bool, model, role string) []string {
	var args []string
	if role != "" {
		args = append(args, "-c", "developer_instructions="+tomlString(role))
	}
	if resume {
		args = append(args, "resume", "--last")
	}
	if m := strings.TrimSpace(model); m != "" && m != "default" {
		args = append(args, "--model", m)
	}
	return args
}

// tomlString encodes s as a TOML basic string: JSON's string encoding is
// one, bar DEL, which TOML wants escaped too.
func tomlString(s string) string {
	quoted, _ := json.Marshal(s) // a string always marshals
	return strings.ReplaceAll(string(quoted), "\x7f", `\u007f`)
}

func (r *Runner) audit(event string, kv ...string) {
	if r.Audit != nil {
		r.Audit.Log(event, kv...)
	}
}
