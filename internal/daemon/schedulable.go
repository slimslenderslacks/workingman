package daemon

import (
	"slices"

	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// Schedulable concierge sandboxes (docs/explanation/schedulable-sandboxes.md
// §5): an ordinary ix- sandbox, under any harness, with post-office on its
// gateway and role instructions that tell its agent how to propose a
// scheduled project to the concierge.

// conciergeRecipient is the concierge's post-office recipient name
// (mcpserver.DefaultRecipients maps it to runner.ConciergeSandbox).
const conciergeRecipient = "concierge"

// schedulableGatewayNote is why a schedulable sandbox needs the MCP gateway.
const schedulableGatewayNote = "schedulable sandboxes need the MCP gateway (--mcp-gateway-url): post-office reaches them through it"

// schedulableRoleInstructions is the harness-neutral text a schedulable
// sandbox's agent gets as runner.InteractiveSpec.RoleInstructions (or, for a
// harness without a role hook, in the concierge's first notification):
// sandbox is its own post-office recipient name, ix-<name>.
func schedulableRoleInstructions(sandbox string) (string, error) {
	return prompts.Schedulable(prompts.SchedulableData{Sandbox: sandbox, Concierge: conciergeRecipient})
}

// harnessRoleHook reports whether harness (empty for the default) passes
// role instructions on attach (runner.Harness.RoleHook). A harness the
// runner cannot resolve has none. A variable so tests can fake a harness
// without a hook.
var harnessRoleHook = func(r *runner.Runner, harness string) bool {
	if r == nil {
		return false
	}
	h, err := r.InteractiveHarness(harness)
	return err == nil && h.RoleHook
}

// noRoleHookWarning is a launch result's warning when the harness has no
// role hook, so the concierge must send result.role_instructions itself.
func noRoleHookWarning(harness, sandbox string) string {
	if harness == "" {
		harness = task.HarnessDefault
	}
	return harness + " has no role hook: send role_instructions to " + sandbox + " as your first notification"
}

// gatewayHasPostOffice reports whether sandbox's recorded gateway was minted
// with post-office. Manager.Mint drops catalog-unknown servers rather than
// failing, so this is how a launch notices post-office is missing.
func (d *Daemon) gatewayHasPostOffice(sandbox string) bool {
	gw := d.stateDirs().gateway(sandbox)
	return gw != nil && slices.Contains(gw.Servers, runner.PostOfficeMCP)
}
