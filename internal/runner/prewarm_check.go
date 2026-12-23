package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/mcpgateway"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// `orch harness check <name>` (docs/proposals/agent-extensibility.md I.4)
// creates a throwaway sandbox from a registry entry, runs in it the
// preflights acp-wrapper runs before an agent starts, reports, and removes
// the sandbox again, also when a check or the create fails. The result is
// stored (SaveHarnessCheck) so `orch harness ls` can show the last one.

// harnessCheckTimeout bounds one check, a pull of the image included.
const harnessCheckTimeout = 20 * time.Minute

// harnessCheckPrefix starts the throwaway sandbox's name.
const harnessCheckPrefix = "orch-check-"

// Check names of a HarnessCheck, in the order they are reported.
const (
	CheckCreate      = "create"
	CheckExtraCA     = "extra_ca"
	CheckEntrypoint  = "entrypoint"
	CheckOktaGateway = "okta_gateway"
	checkToolPrefix  = "tool:"
)

// Outcomes of a HarnessCheckStep.
const (
	CheckOK      = "ok"
	CheckFailed  = "failed"
	CheckSkipped = "skipped"
)

// HarnessCheck is the outcome of one `orch harness check`.
type HarnessCheck struct {
	Harness   string             `json:"harness"`
	Agent     string             `json:"agent"`
	Template  string             `json:"template"`
	Kit       string             `json:"kit,omitempty"`
	Sandbox   string             `json:"sandbox"`
	CheckedAt time.Time          `json:"checked_at"`
	Took      string             `json:"took"`
	OK        bool               `json:"ok"`
	Steps     []HarnessCheckStep `json:"steps"`
	// Cleanup is set when removing the throwaway sandbox failed.
	Cleanup string `json:"cleanup_error,omitempty"`
}

// HarnessCheckStep is one preflight's outcome: CheckOK, CheckFailed or
// CheckSkipped, with what was found.
type HarnessCheckStep struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Failed lists the names of the failed steps.
func (c HarnessCheck) Failed() []string {
	var out []string
	for _, s := range c.Steps {
		if s.Status == CheckFailed {
			out = append(out, s.Name)
		}
	}
	return out
}

func (c *HarnessCheck) add(name, status, detail string) {
	c.Steps = append(c.Steps, HarnessCheckStep{Name: name, Status: status, Detail: strings.TrimSpace(detail)})
}

// checkAgent is what the preflights need of an agent; it mirrors
// acpwrapper's agentSpec (entrypoint, registerOnlyEnv, cli,
// projectMCPConfig) for claude and codex.
type checkAgent struct {
	entrypoint, registerOnlyEnv, cli, projectMCPConfig string
}

var checkAgents = map[string]checkAgent{
	AgentClaude: {"claude-acp-client", "CLAUDE_ACP_REGISTER_ONLY", "claude", ".mcp.json"},
	AgentCodex:  {"codex-acp-client", "CODEX_ACP_REGISTER_ONLY", "codex", ".codex/config.toml"},
}

// Exit statuses of oktaCheckScript, one per problem oktaGatewayPreflight
// (internal/acpwrapper/harness.go) reports.
const (
	oktaExitStale        = 3
	oktaExitRegister     = 4
	oktaExitNotAtURL     = 5
	oktaExitStockGateway = 6
)

// oktaCheckScript is acpwrapper's okta-gateway preflight as one step: the
// entrypoint is new enough to register okta-gateway (its register-only
// variable is in it), its register-only mode with MCP_URL=$1 succeeds, the
// agent CLI then lists okta-gateway at $1, and the stock mcp-gateway is gone.
func oktaCheckScript(a checkAgent) string {
	return fmt.Sprintf(`grep -q %[2]s "$(command -v %[1]s)" 2>/dev/null || exit %[4]d
MCP_URL="$1" %[2]s=1 %[1]s || exit %[5]d
out=$(%[3]s mcp get okta-gateway 2>&1) || { printf '%%s\n' "$out"; exit %[6]d; }
case "$out" in *"$1"*) ;; *) printf '%%s\n' "$out"; exit %[6]d;; esac
if %[3]s mcp get mcp-gateway >/dev/null 2>&1; then exit %[7]d; fi`,
		a.entrypoint, a.registerOnlyEnv, a.cli,
		oktaExitStale, oktaExitRegister, oktaExitNotAtURL, oktaExitStockGateway)
}

// toolProbe exits 0 when the command $1 resolves on the sandbox's PATH and
// prints where.
const toolProbe = `command -v "$1"`

// CheckHarnessImage runs `orch harness check` for the registry entry name
// (empty for the default): it creates a throwaway sandbox from the entry
// (its image with `--pull missing`, and its kit), installs the extra CA when
// Runner.ExtraCACerts is set, then in one `sbx exec` checks that the agent's
// entrypoint exists, that the extra CA is trusted, that each declared tool
// resolves on PATH and, when Runner.MCPGatewayURL is set, that okta-gateway
// registers at a gateway minted for the sandbox (acp-wrapper's
// --require-okta-gateway logic). The sandbox and its gateway are removed
// before it returns, whatever happened. An unknown name is an error; a
// failed check is not (see HarnessCheck.OK).
func (r *Runner) CheckHarnessImage(ctx context.Context, name string) (res HarnessCheck, err error) {
	h, err := r.Registry().Lookup(name)
	if err != nil {
		return HarnessCheck{}, err
	}
	agent := h.sbxAgent()
	res = HarnessCheck{
		Harness:   h.Name,
		Agent:     agent,
		Template:  h.Template(),
		Kit:       strings.TrimSpace(h.Kit),
		Sandbox:   harnessCheckSandboxName(h.Name),
		CheckedAt: time.Now().UTC(),
	}
	start := time.Now()
	defer func() { res.Took = time.Since(start).Round(time.Second).String() }()
	ctx, cancel := context.WithTimeout(ctx, harnessCheckTimeout)
	defer cancel()
	run, bin := r.sbxRunner(), r.sbxBin()
	sandbox := res.Sandbox

	ca, err := loadSpecExtraCA(r.ExtraCACerts)
	if err != nil {
		res.add(CheckExtraCA, CheckFailed, err.Error())
		return res, nil
	}

	// The gateway the okta-gateway check registers, minted before the
	// sandbox so its port can be allowed at create, as a launch does.
	var gw mcpgateway.Manager
	var rec mcpgateway.Record
	var gwErr error
	if strings.TrimSpace(r.MCPGatewayURL) != "" {
		gw, gwErr = r.mcpGateway(nil, true)
		if gwErr == nil {
			rec, gwErr = gw.Mint(ctx, sandbox)
		}
		if gwErr == nil {
			defer gw.Discard(context.WithoutCancel(ctx), rec)
		}
	}

	dir, err := os.MkdirTemp("", harnessCheckPrefix)
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)
	// A throwaway left by an interrupted earlier check would make create fail.
	_, _ = run(ctx, bin, "rm", "--force", sandbox)
	defer func() {
		if out, err := run(context.WithoutCancel(ctx), bin, "rm", "--force", sandbox); err != nil {
			res.Cleanup = strings.TrimSpace(fmt.Sprintf("sbx rm --force %s: %v: %s", sandbox, err, out))
			res.OK = false
		}
	}()

	args := []string{"create", agent, "--name", sandbox}
	if res.Kit != "" {
		args = append(args, "--kit", res.Kit)
	}
	if img := strings.TrimSpace(h.Image); img != "" {
		args = append(args, "-t", img, "--pull", "missing")
	}
	args = append(args, dir)
	if out, err := run(ctx, bin, args...); err != nil {
		res.add(CheckCreate, CheckFailed, fmt.Sprintf("sbx create %s: %v: %s", sandbox, err, out))
		return res, nil
	}
	res.add(CheckCreate, CheckOK, "")
	if gwErr == nil && rec.ID != "" {
		rules, err := gw.PolicyRules()
		if err == nil {
			for _, b := range policy.Batches(rules) {
				if out, perr := run(ctx, bin, b.CLIArgs(sandbox)...); perr != nil {
					err = fmt.Errorf("sbx policy %s: %w: %s", b.Resources(), perr, strings.TrimSpace(string(out)))
					break
				}
			}
		}
		if err != nil {
			gwErr = err
		}
	}

	a := checkAgents[agent]
	var steps []sbx.Step
	if len(ca.PEM) > 0 {
		inst := sbx.ExtraCAInstallArgs(sandbox, ca.PEM)
		steps = append(steps, sbx.Step{Name: CheckExtraCA, Script: sbx.ExtraCAScript, Arg: inst[len(inst)-1]})
	}
	steps = append(steps, sbx.Step{Name: CheckEntrypoint, Script: toolProbe, Arg: a.entrypoint})
	toolSteps := map[string]string{}
	for i, t := range h.Tools {
		step := fmt.Sprintf("tool_%d_%s", i, stepNameUnsafe.ReplaceAllString(t, "_"))
		toolSteps[t] = step
		steps = append(steps, sbx.Step{Name: step, Script: toolProbe, Arg: t})
	}
	okta := gwErr == nil && rec.SandboxURL != ""
	if okta {
		steps = append(steps, sbx.Step{Name: CheckOktaGateway, Script: oktaCheckScript(a), Arg: rec.SandboxURL})
	}
	out, execErr := sbx.RunSteps(ctx, run, bin, sandbox, steps)
	result := func(step string) (sbx.StepResult, string) {
		s := out[step]
		if s.Ran {
			return s, s.Output
		}
		if execErr != nil {
			return s, "the check did not run: " + execErr.Error()
		}
		return s, "the check did not run"
	}

	if len(ca.PEM) > 0 {
		s, msg := result(CheckExtraCA)
		if s.OK() {
			res.add(CheckExtraCA, CheckOK, ca.Path+" trusted ("+strings.Join(ca.Subjects(), "; ")+")")
		} else {
			res.add(CheckExtraCA, CheckFailed, fmt.Sprintf("install %s into the system trust store: exit %d: %s", ca.Path, s.Exit, msg))
		}
	} else {
		res.add(CheckExtraCA, CheckSkipped, "no extra CA configured (--extra-ca-certs)")
	}
	if s, msg := result(CheckEntrypoint); s.OK() {
		res.add(CheckEntrypoint, CheckOK, msg)
	} else {
		res.add(CheckEntrypoint, CheckFailed, a.entrypoint+" is not on PATH: "+msg)
	}
	for _, t := range h.Tools {
		if s, msg := result(toolSteps[t]); s.OK() {
			res.add(checkToolPrefix+t, CheckOK, msg)
		} else {
			res.add(checkToolPrefix+t, CheckFailed, "not on PATH"+orColon(msg))
		}
	}
	switch {
	case strings.TrimSpace(r.MCPGatewayURL) == "":
		res.add(CheckOktaGateway, CheckSkipped, "no MCP gateway configured (--mcp-gateway-url)")
	case gwErr != nil:
		res.add(CheckOktaGateway, CheckFailed, "no MCP gateway for the sandbox: "+gwErr.Error())
	case !okta:
		res.add(CheckOktaGateway, CheckFailed, "the gateway has no sandbox URL")
	default:
		s, msg := result(CheckOktaGateway)
		if s.OK() {
			res.add(CheckOktaGateway, CheckOK, "registered at "+rec.SandboxURL)
		} else {
			res.add(CheckOktaGateway, CheckFailed, oktaProblem(a, s, msg, rec.SandboxURL))
		}
	}
	res.OK = len(res.Failed()) == 0
	return res, nil
}

// oktaProblem words a failed okta-gateway step as acpwrapper's
// oktaGatewayPreflight does.
func oktaProblem(a checkAgent, s sbx.StepResult, msg, url string) string {
	if !s.Ran {
		return msg
	}
	switch s.Exit {
	case oktaExitStale:
		return "the sandbox's " + a.entrypoint + " is from a kit too old to register okta-gateway and remove mcp-gateway"
	case oktaExitRegister:
		return a.entrypoint + " register-only failed" + orColon(msg)
	case oktaExitNotAtURL:
		return "okta-gateway is not registered at " + url + orColon(msg)
	case oktaExitStockGateway:
		return "the stock mcp-gateway MCP server is still configured next to okta-gateway (a project-scope " + a.projectMCPConfig + "?)"
	}
	return fmt.Sprintf("exit %d%s", s.Exit, orColon(msg))
}

func orColon(msg string) string {
	if msg = strings.TrimSpace(msg); msg == "" {
		return ""
	}
	return ": " + msg
}

// stepNameUnsafe matches what may not appear in an sbx.Step name.
var stepNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// harnessCheckSandboxName is the throwaway sandbox's name for a harness:
// stable, so a leftover is found and removed, and distinct per harness.
func harnessCheckSandboxName(harness string) string {
	sum := sha256.Sum256([]byte(harness))
	return harnessCheckPrefix + hex.EncodeToString(sum[:4])
}

// HarnessCheckDir is where the last check of each harness is stored:
// harness-checks beside the sessions root (~/.workingman/harness-checks by
// default).
func (r *Runner) HarnessCheckDir() (string, error) {
	root, err := r.sessionsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), "harness-checks"), nil
}

// SaveHarnessCheck stores c as its harness's last check, atomically.
func (r *Runner) SaveHarnessCheck(c HarnessCheck) error {
	dir, err := r.HarnessCheckDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".check-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, c.Harness+".json"))
}

// LastHarnessCheck is the stored last check of harness; ok is false when it
// was never checked.
func (r *Runner) LastHarnessCheck(harness string) (c HarnessCheck, ok bool, err error) {
	dir, err := r.HarnessCheckDir()
	if err != nil {
		return HarnessCheck{}, false, err
	}
	data, err := os.ReadFile(filepath.Join(dir, harness+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return HarnessCheck{}, false, nil
	}
	if err != nil {
		return HarnessCheck{}, false, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return HarnessCheck{}, false, fmt.Errorf("harness check %s: %w", harness, err)
	}
	return c, true, nil
}

// SetSbxRun replaces the runner's sbx commands with run, for the tests of a
// command (orch harness) that drives a Runner outside this package. Nil
// restores a real exec.
func (r *Runner) SetSbxRun(run sbx.RunFunc) { r.sbxRun = run }
