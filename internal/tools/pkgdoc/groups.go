package main

import "strings"

// Group is one component of the module: a set of internal packages that the
// high-level views draw as a single node. The grouping and the rules behind it
// are explained in docs/research/internal-package-deps.md (section 3).
type Group struct {
	Name     string   // display name, e.g. "core daemon"
	ID       string   // Mermaid node ID
	Packages []string // Rel paths; each also covers its sub-packages
}

// Groups is the component grouping (package -> group), in the order the views
// list it. A package belongs to the group with the longest entry that equals
// its path or is a parent of it, so a new sub-package joins its parent's group
// without an edit here. A package matched by no entry is shown in the TODO
// group, and TestGroupsCoverModule fails.
var Groups = []Group{
	{Name: "core daemon", ID: "g_core", Packages: []string{
		"internal/daemon", "internal/runner", "internal/scheduler", "internal/control",
		"internal/taskgraph", "internal/prompts", "internal/workspace", "internal/worktree",
		"internal/power", "internal/setup", "internal/agent", "internal/terminal", "internal/toolchain",
	}},
	{Name: "channels", ID: "g_channels", Packages: []string{"internal/channels", "internal/router"}},
	{Name: "post-office", ID: "g_postoffice", Packages: []string{"internal/postoffice"}},
	{Name: "api", ID: "g_api", Packages: []string{"internal/api"}},
	{Name: "tui/gui", ID: "g_ui", Packages: []string{"internal/tui", "internal/conciergetui", "internal/gui"}},
	{Name: "acp-wrapper", ID: "g_acpwrapper", Packages: []string{"internal/acpwrapper"}},
	{Name: "op-read/onepassword", ID: "g_onepassword", Packages: []string{"internal/onepassword"}},
	{Name: "orch cli", ID: "g_cli", Packages: []string{"internal/launchconfig", "internal/service"}},
	{Name: "shared foundation", ID: "g_foundation", Packages: []string{
		"internal/session", "internal/task", "internal/project", "internal/policy", "internal/sbx",
		"internal/pathlock", "internal/hostgit", "internal/gitsign", "internal/lifecycle",
		"internal/mcpgateway", "internal/acpclient", "internal/audit", "internal/notify",
		"internal/channelapi", "internal/acpchat",
	}},
}

const (
	// coreGroup is the group the core-daemon view draws package by package.
	coreGroup = "core daemon"
	// coreRoot is the package whose transitive closure is "the core daemon".
	coreRoot = "internal/daemon"
)

// groupOf returns the name of the group rel belongs to, or TODO.
func groupOf(rel string) string {
	best, bestLen := todo, -1
	for _, g := range Groups {
		for _, p := range g.Packages {
			if (rel == p || strings.HasPrefix(rel, p+"/")) && len(p) > bestLen {
				best, bestLen = g.Name, len(p)
			}
		}
	}
	return best
}

// groupNames is the names of Groups in order, followed by TODO.
func groupNames() []string {
	names := make([]string, 0, len(Groups)+1)
	for _, g := range Groups {
		names = append(names, g.Name)
	}
	return append(names, todo)
}

// groupID returns the Mermaid node ID of a group name.
func groupID(name string) string {
	for _, g := range Groups {
		if g.Name == name {
			return g.ID
		}
	}
	return "g_todo"
}
