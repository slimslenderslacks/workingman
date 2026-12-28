package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestGroupOf(t *testing.T) {
	cases := map[string]string{
		"internal/daemon":                     "core daemon",
		"internal/setup":                      "core daemon",
		"internal/channels":                   "channels",
		"internal/channels/slack/setup":       "channels",
		"internal/router":                     "channels",
		"internal/postoffice/tokensync":       "post-office",
		"internal/api":                        "api",
		"internal/gui":                        "tui/gui",
		"internal/session":                    "shared foundation",
		"internal/sessionx":                   todo,
		"internal/brand-new":                  todo,
		"internal/channels/whatsapp/bridge/x": "channels",
	}
	for rel, want := range cases {
		if got := groupOf(rel); got != want {
			t.Errorf("groupOf(%q) = %q, want %q", rel, got, want)
		}
	}
}

func TestGroupsTable(t *testing.T) {
	seen := map[string]string{}
	ids := map[string]bool{}
	for _, g := range Groups {
		if ids[g.ID] {
			t.Errorf("group ID %q used twice", g.ID)
		}
		ids[g.ID] = true
		if _, ok := groupStyles[g.Name]; !ok {
			t.Errorf("group %q has no style in groupStyles", g.Name)
		}
		for _, p := range g.Packages {
			if other, ok := seen[p]; ok {
				t.Errorf("%s is in both %q and %q", p, other, g.Name)
			}
			seen[p] = g.Name
		}
	}
	if groupID(coreGroup) == "g_todo" {
		t.Errorf("coreGroup %q is not in Groups", coreGroup)
	}
}

// TestGroupsCoverModule fails when a package under internal/ is in no group,
// so a new top-level package gets a group in the same change.
func TestGroupsCoverModule(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list over the module")
	}
	t.Chdir("../../..")
	listed, err := goList()
	if err != nil {
		t.Fatal(err)
	}
	for _, lp := range listed {
		if lp.Module == nil {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(lp.ImportPath, lp.Module.Path), "/")
		if strings.HasPrefix(rel, "internal/") && !strings.HasPrefix(rel, "internal/tools/") && groupOf(rel) == todo {
			t.Errorf("%s is in no group: add it to Groups in groups.go", rel)
		}
	}
}

// testModule is a small module: two binaries, a core daemon with one
// package of its own, a channel attached from outside the closure, the
// foundation and the TUI.
func testModule() []*Package {
	pkgs := []*Package{
		{Rel: "cmd/orch", Entry: true, Imports: []string{"internal/daemon", "internal/gui", "internal/router", "internal/tui"}},
		{Rel: "cmd/acp-wrapper", Entry: true, Imports: []string{"internal/acpwrapper"}},
		{Rel: "internal/daemon", Imports: []string{"internal/api", "internal/channels", "internal/runner", "internal/session", "internal/task"}},
		{Rel: "internal/runner", Imports: []string{"internal/session"}},
		{Rel: "internal/control", Imports: []string{"internal/task"}},
		{Rel: "internal/channels", Imports: []string{"internal/notify"}},
		{Rel: "internal/router", Imports: []string{"internal/channels", "internal/runner"}},
		{Rel: "internal/api"},
		{Rel: "internal/gui"},
		{Rel: "internal/tui", Imports: []string{"internal/api", "internal/runner"}},
		{Rel: "internal/acpwrapper", Imports: []string{"internal/session"}},
		{Rel: "internal/notify"},
		{Rel: "internal/session"},
		{Rel: "internal/task", Imports: []string{"internal/session"}},
	}
	for _, p := range pkgs {
		if !p.Entry {
			p.Group = groupOf(p.Rel)
			p.Role, p.Synopsis = todo, todo
		}
	}
	return pkgs
}

func TestComponentEdges(t *testing.T) {
	got := map[string]int{}
	var order []string
	for _, e := range componentEdges(testModule()) {
		key := e.From + " -> " + e.To
		got[key] = len(e.Pairs)
		order = append(order, key)
	}
	want := map[string]int{
		"cmd/acp-wrapper -> acp-wrapper":   1,
		"cmd/orch -> core daemon":          1,
		"cmd/orch -> channels":             1,
		"cmd/orch -> tui/gui":              2,
		"core daemon -> channels":          1,
		"core daemon -> api":               1,
		"core daemon -> shared foundation": 4,
		"channels -> core daemon":          1,
		"channels -> shared foundation":    1,
		"tui/gui -> core daemon":           1,
		"tui/gui -> api":                   1,
		"acp-wrapper -> shared foundation": 1,
	}
	if len(got) != len(want) {
		t.Errorf("got edges %v, want %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("edge %s carries %d imports, want %d", k, got[k], n)
		}
	}
	// Entries come first, then groups in Groups order.
	if order[0] != "cmd/acp-wrapper -> acp-wrapper" || order[len(order)-1] != "acp-wrapper -> shared foundation" {
		t.Errorf("edge order = %v", order)
	}
}

func TestRenderViews(t *testing.T) {
	var buf bytes.Buffer
	render(&buf, testModule())
	out := buf.String()
	for _, want := range []string{
		// component graph
		`g_core["core daemon<br/>3 packages"]`,
		`g_foundation["shared foundation<br/>3 packages"]`,
		"g_core -->|4| g_foundation",
		"linkStyle",
		"| core daemon | shared foundation | 4 | `daemon → session`, `daemon → task`, `runner → session`, `control → task` |",
		// core daemon view: control is a core package outside the closure
		"The transitive closure of `internal/daemon` (7 packages)",
		"internal_daemon --> internal_runner",
		`g_channels{{"channels (collapsed)<br/>in closure: channels<br/>attaches: router"}}`,
		`g_api{{"api (collapsed)<br/>in closure: api"}}`,
		`g_ui{{"tui/gui (collapsed)<br/>attaches: tui"}}`,
		"internal_daemon -->|api| g_api",
		"internal_daemon -->|channels| g_channels",
		"g_channels -->|router| internal_runner",
		"g_ui -->|tui| internal_runner",
		"internal_daemon -->|session, task| g_foundation",
		// reach matrix: columns in package order (orch, then acp-wrapper)
		"| Package | Group | orch | acp-wrapper |",
		"| `daemon` | core daemon | ● |   |",
		"| `session` | shared foundation | ○ | ○ |",
		"| `control` | core daemon |   |   |",
		"| `gui` | tui/gui | ● |   |",
		"| **total** | | 10 | 2 |",
		// the full graph is collapsible
		"<summary>The full package graph</summary>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n%s", want, out)
		}
	}
	core, _, _ := strings.Cut(out[strings.Index(out, "## Core daemon"):], "## Reach matrix")
	for _, notWant := range []string{"internal_control", "internal_acpwrapper", "cmd_orch"} {
		if strings.Contains(core, notWant) {
			t.Errorf("core daemon view should not draw %s", notWant)
		}
	}
	if strings.Index(out, "## Component graph") > strings.Index(out, "## Dependency graph") {
		t.Errorf("high-level views should come before the full dependency graph")
	}
}
