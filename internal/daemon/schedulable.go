package daemon

import (
	"slices"

	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
)

// Schedulable concierge sandboxes (docs/explanation/schedulable-sandboxes.md
// §5): an ordinary ix- sandbox with post-office on its gateway and a system
// prompt that tells its agent how to propose a scheduled project to the
// concierge.

// conciergeRecipient is the concierge's post-office recipient name
// (mcpserver.DefaultRecipients maps it to runner.ConciergeSandbox).
const conciergeRecipient = "concierge"

// schedulableHarnessNote is why a schedulable sandbox needs claude.
const schedulableHarnessNote = "schedulable sandboxes need the claude-acp harness (codex has no --append-system-prompt)"

// schedulableGatewayNote is why a schedulable sandbox needs the MCP gateway.
const schedulableGatewayNote = "schedulable sandboxes need the MCP gateway (--mcp-gateway-url): post-office reaches them through it"

// schedulableSystemPrompt is the text a schedulable sandbox's claude is
// started with (`--append-system-prompt`): sandbox is its own post-office
// recipient name, ix-<name>.
func schedulableSystemPrompt(sandbox string) (string, error) {
	return prompts.Schedulable(prompts.SchedulableData{Sandbox: sandbox, Concierge: conciergeRecipient})
}

// gatewayHasPostOffice reports whether sandbox's recorded gateway was minted
// with post-office. Manager.Mint drops catalog-unknown servers rather than
// failing, so this is how a launch notices post-office is missing.
func (d *Daemon) gatewayHasPostOffice(sandbox string) bool {
	gw := d.stateDirs().gateway(sandbox)
	return gw != nil && slices.Contains(gw.Servers, runner.PostOfficeMCP)
}
