package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// researchDoc is where the grouping, the core-daemon definition and the
// per-orch-sub-command attribution (which go list can't compute) live.
const researchDoc = "../research/internal-package-deps.md"

// groupStyles are the Mermaid styles of the component groups, by name.
var groupStyles = map[string]string{
	"entry":               "fill:#e8e8e8,stroke:#555,stroke-width:2px,color:#000",
	"core daemon":         "fill:#dbe9ff,stroke:#2f6fd6,color:#000",
	"channels":            "fill:#ffe3d6,stroke:#d35400,color:#000",
	"post-office":         "fill:#fde2ef,stroke:#c2185b,color:#000",
	"api":                 "fill:#e6e6fa,stroke:#5b5bd6,color:#000",
	"tui/gui":             "fill:#e4f6df,stroke:#3c9a2c,color:#000",
	"acp-wrapper":         "fill:#f3e2fb,stroke:#8e44ad,color:#000",
	"op-read/onepassword": "fill:#e0f4f4,stroke:#16a085,color:#000",
	"orch cli":            "fill:#f0f0f0,stroke:#7f8c8d,color:#000",
	"shared foundation":   "fill:#fff1cc,stroke:#c99a06,color:#000",
	todo:                  "fill:#fff,stroke:#c0392b,stroke-dasharray:4 3,color:#000",
}

// compEdge is the set of package imports from one component (a group, or a
// cmd/ binary) to another group.
type compEdge struct {
	From, To string   // group names, or an entry's Rel path for From
	Pairs    []string // "importer → imported", without the internal/ prefix
}

// componentEdges collects the imports that cross from one group to another,
// and from each cmd/ binary into each group, sorted by From then To in
// group order.
func componentEdges(pkgs []*Package) []compEdge {
	byKey := map[[2]string]*compEdge{}
	var edges []*compEdge
	for _, p := range pkgs {
		from := p.Group
		if p.Entry {
			from = p.Rel
		}
		for _, dep := range p.Imports {
			to := groupOfPkg(pkgs, dep)
			if to == from {
				continue
			}
			key := [2]string{from, to}
			e := byKey[key]
			if e == nil {
				e = &compEdge{From: from, To: to}
				byKey[key] = e
				edges = append(edges, e)
			}
			e.Pairs = append(e.Pairs, trimOne(p.Rel)+" → "+trimOne(dep))
		}
	}
	rank := map[string]int{}
	for i, g := range groupNames() {
		rank[g] = i
	}
	fromRank := func(s string) int {
		if r, ok := rank[s]; ok {
			return r
		}
		return -1 // entries first
	}
	sort.SliceStable(edges, func(i, j int) bool {
		a, b := edges[i], edges[j]
		if fromRank(a.From) != fromRank(b.From) {
			return fromRank(a.From) < fromRank(b.From)
		}
		if a.From != b.From {
			return a.From < b.From
		}
		return rank[a.To] < rank[b.To]
	})
	out := make([]compEdge, len(edges))
	for i, e := range edges {
		out[i] = *e
	}
	return out
}

func renderComponents(w io.Writer, pkgs []*Package) {
	members := map[string]int{}
	for _, p := range pkgs {
		if !p.Entry {
			members[p.Group]++
		}
	}
	edges := componentEdges(pkgs)

	fmt.Fprintln(w, "## Component graph")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "The packages grouped into components, with the `cmd/` binaries as entry")
	fmt.Fprintln(w, "points. An arrow points from importer to imported, and its label is the number")
	fmt.Fprintln(w, "of package imports that cross it; thicker arrows carry more. The grouping is")
	fmt.Fprintf(w, "the `Groups` table in `internal/tools/pkgdoc/groups.go`; the reasons behind it\n")
	fmt.Fprintf(w, "are in [internal-package-deps.md](%s#component-grouping-package--group).\n", researchDoc)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "```mermaid")
	fmt.Fprintln(w, "graph TB")
	entryIDs := []string{}
	for _, p := range pkgs {
		if p.Entry {
			fmt.Fprintf(w, "  %s([\"%s\"])\n", nodeID(p.Rel), p.Rel)
			entryIDs = append(entryIDs, nodeID(p.Rel))
		}
	}
	for _, g := range groupNames() {
		if members[g] == 0 {
			continue
		}
		fmt.Fprintf(w, "  %s[\"%s<br/>%s\"]\n", groupID(g), g, plural(members[g], "package"))
	}
	fmt.Fprintln(w)
	for _, e := range edges {
		fmt.Fprintf(w, "  %s -->|%d| %s\n", compNodeID(e.From), len(e.Pairs), groupID(e.To))
	}
	for i, e := range edges {
		if width := edgeWidth(len(e.Pairs)); width > 1 {
			fmt.Fprintf(w, "  linkStyle %d stroke-width:%dpx\n", i, width)
		}
	}
	fmt.Fprintln(w)
	if len(entryIDs) > 0 {
		fmt.Fprintf(w, "  classDef entry %s\n", groupStyles["entry"])
		fmt.Fprintf(w, "  class %s entry\n", strings.Join(entryIDs, ","))
	}
	for i, g := range groupNames() {
		if members[g] == 0 {
			continue
		}
		fmt.Fprintf(w, "  classDef c%d %s\n", i, groupStyles[g])
		fmt.Fprintf(w, "  class %s c%d\n", groupID(g), i)
	}
	fmt.Fprintln(w, "```")
	fmt.Fprintln(w)

	fmt.Fprintln(w, "The same edges as text:")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| From | To | Imports | Package imports |")
	fmt.Fprintln(w, "|---|---|--:|---|")
	for _, e := range edges {
		fmt.Fprintf(w, "| %s | %s | %d | %s |\n", compLabel(e.From), e.To, len(e.Pairs), codeList(e.Pairs))
	}
	fmt.Fprintln(w)
}

// renderCoreDaemon draws the transitive closure of coreRoot: the core daemon
// packages one by one, every other group as a single boundary node, so the
// view shows where those groups attach.
func renderCoreDaemon(w io.Writer, pkgs []*Package) {
	byRel := map[string]*Package{}
	for _, p := range pkgs {
		byRel[p.Rel] = p
	}
	root, ok := byRel[coreRoot]
	if !ok {
		return
	}
	closure := reach(byRel, root.Imports)
	closure[coreRoot] = true
	detailed := func(p *Package) bool {
		return closure[p.Rel] && p.Group == coreGroup
	}

	// boundary edges, keyed by (node, node), labelled with the packages on
	// the boundary side.
	type bEdge struct {
		from, to string
		names    []string
	}
	var bEdges []*bEdge
	bIndex := map[[2]string]*bEdge{}
	addB := func(from, to, name string) {
		key := [2]string{from, to}
		e := bIndex[key]
		if e == nil {
			e = &bEdge{from: from, to: to}
			bIndex[key] = e
			bEdges = append(bEdges, e)
		}
		e.names = append(e.names, name)
	}
	inClosure := map[string][]string{} // boundary group -> its packages in the closure
	attached := map[string][]string{}  // boundary group -> its packages outside the closure that import core packages
	var detailEdges [][2]string
	for _, p := range pkgs {
		switch {
		case p.Entry:
			// the reach matrix shows what the binaries import
		case detailed(p):
			for _, dep := range p.Imports {
				d := byRel[dep]
				if d == nil {
					continue
				}
				if detailed(d) {
					detailEdges = append(detailEdges, [2]string{p.Rel, dep})
				} else {
					addB(nodeID(p.Rel), groupID(d.Group), trimOne(dep))
				}
			}
		case p.Group == coreGroup:
			// outside the closure, so not part of this view
		default:
			attaches := false
			for _, dep := range p.Imports {
				if d := byRel[dep]; d != nil && d.Group == coreGroup {
					addB(groupID(p.Group), nodeID(dep), trimOne(p.Rel))
					attaches = true
				}
			}
			if closure[p.Rel] {
				inClosure[p.Group] = append(inClosure[p.Group], trimOne(p.Rel))
			} else if attaches {
				attached[p.Group] = append(attached[p.Group], trimOne(p.Rel))
			}
		}
	}
	for _, e := range bEdges {
		e.names = dedupe(e.names)
	}
	edgeLabel := func(names []string) string {
		if len(names) > 3 {
			return plural(len(names), "package")
		}
		return strings.Join(names, ", ")
	}

	fmt.Fprintln(w, "## Core daemon")
	fmt.Fprintln(w)
	fmt.Fprintf(w, "The transitive closure of `%s` (%s), the core daemon as\n", coreRoot, plural(len(closure), "package"))
	fmt.Fprintf(w, "[internal-package-deps.md](%s#the-core-daemon-closure) defines it.\n", researchDoc)
	fmt.Fprintln(w, "Core daemon packages are drawn one by one. Every other group, the shared")
	fmt.Fprintln(w, "foundation included, is one collapsed boundary node: it lists its packages that")
	fmt.Fprintln(w, "are in the closure, and the packages outside the closure that import a core")
	fmt.Fprintln(w, "daemon package. Arrows into and out of a boundary node are labelled with the")
	fmt.Fprintln(w, "boundary packages they stand for (or their number, past three). A boundary")
	fmt.Fprintln(w, "node's own imports are drawn only where they reach a core daemon package.")
	fmt.Fprintln(w, "The `cmd/` binaries are left out; the reach matrix below shows what they import.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "```mermaid")
	fmt.Fprintln(w, "graph LR")
	fmt.Fprintf(w, "  subgraph %s[\"%s\"]\n", groupID(coreGroup), coreGroup)
	for _, p := range pkgs {
		if detailed(p) {
			fmt.Fprintf(w, "    %s[\"%s\"]\n", nodeID(p.Rel), label(p))
		}
	}
	fmt.Fprintln(w, "  end")
	var boundary []string
	for _, g := range groupNames() {
		if g == coreGroup || len(inClosure[g])+len(attached[g]) == 0 {
			continue
		}
		boundary = append(boundary, g)
		text := g + " (collapsed)"
		if len(inClosure[g]) > 0 {
			text += "<br/>in closure: " + wrapNames(inClosure[g])
		}
		if len(attached[g]) > 0 {
			text += "<br/>attaches: " + wrapNames(attached[g])
		}
		fmt.Fprintf(w, "  %s{{\"%s\"}}\n", groupID(g), text)
	}
	fmt.Fprintln(w)
	for _, e := range detailEdges {
		fmt.Fprintf(w, "  %s --> %s\n", nodeID(e[0]), nodeID(e[1]))
	}
	for _, e := range bEdges {
		fmt.Fprintf(w, "  %s -->|%s| %s\n", e.from, edgeLabel(e.names), e.to)
	}
	fmt.Fprintln(w)
	for i, g := range groupNames() {
		var ids []string
		for _, p := range pkgs {
			if detailed(p) && p.Group == g {
				ids = append(ids, nodeID(p.Rel))
			}
		}
		for _, b := range boundary {
			if b == g {
				ids = append(ids, groupID(g))
			}
		}
		if len(ids) == 0 {
			continue
		}
		fmt.Fprintf(w, "  classDef c%d %s\n", i, groupStyles[g])
		fmt.Fprintf(w, "  class %s c%d\n", strings.Join(ids, ","), i)
	}
	fmt.Fprintln(w, "```")
	fmt.Fprintln(w)
}

// renderReach writes which internal packages each cmd/ binary pulls in.
func renderReach(w io.Writer, pkgs []*Package) {
	byRel := map[string]*Package{}
	var entries, internal []*Package
	for _, p := range pkgs {
		byRel[p.Rel] = p
		if p.Entry {
			entries = append(entries, p)
		} else {
			internal = append(internal, p)
		}
	}
	rank := map[string]int{}
	for i, g := range groupNames() {
		rank[g] = i
	}
	sort.SliceStable(internal, func(i, j int) bool { return rank[internal[i].Group] < rank[internal[j].Group] })

	closures := make([]map[string]bool, len(entries))
	direct := make([]map[string]bool, len(entries))
	for i, e := range entries {
		closures[i] = reach(byRel, e.Imports)
		direct[i] = map[string]bool{}
		for _, dep := range e.Imports {
			direct[i][dep] = true
		}
	}

	fmt.Fprintln(w, "## Reach matrix")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Which internal packages each `cmd/` binary pulls in: ● imported directly by")
	fmt.Fprintln(w, "the binary's `cmd/` package, ○ reached only transitively, blank not linked.")
	fmt.Fprintln(w, "Rows are in group order. `orch` is one `package main`, so `go list` can't")
	fmt.Fprintln(w, "split it by sub-command; that breakdown (`orch daemon`, `orch tui`, the channel")
	fmt.Fprintf(w, "sub-commands, ...) is in [internal-package-deps.md](%s#1-reach-matrix).\n", researchDoc)
	fmt.Fprintln(w)
	header := "| Package | Group |"
	align := "|---|---|"
	for _, e := range entries {
		header += " " + strings.TrimPrefix(e.Rel, "cmd/") + " |"
		align += ":-:|"
	}
	fmt.Fprintln(w, header)
	fmt.Fprintln(w, align)
	for _, p := range internal {
		fmt.Fprintf(w, "| `%s` | %s |", trimOne(p.Rel), p.Group)
		for i := range entries {
			mark := " "
			switch {
			case direct[i][p.Rel]:
				mark = "●"
			case closures[i][p.Rel]:
				mark = "○"
			}
			fmt.Fprintf(w, " %s |", mark)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprint(w, "| **total** | |")
	for i := range entries {
		fmt.Fprintf(w, " %d |", len(closures[i]))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w)
}

// reach returns the transitive closure of the internal packages in roots.
func reach(byRel map[string]*Package, roots []string) map[string]bool {
	seen := map[string]bool{}
	stack := append([]string{}, roots...)
	for len(stack) > 0 {
		rel := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[rel] {
			continue
		}
		seen[rel] = true
		if p := byRel[rel]; p != nil {
			stack = append(stack, p.Imports...)
		}
	}
	return seen
}

func groupOfPkg(pkgs []*Package, rel string) string {
	for _, p := range pkgs {
		if p.Rel == rel {
			return p.Group
		}
	}
	return todo
}

// compNodeID is the component graph node ID of an edge's From: a group name
// or an entry's Rel path.
func compNodeID(from string) string {
	if strings.HasPrefix(from, "cmd/") {
		return nodeID(from)
	}
	return groupID(from)
}

func compLabel(from string) string {
	if strings.HasPrefix(from, "cmd/") {
		return "`" + from + "`"
	}
	return from
}

// edgeWidth is the stroke width, in px, of a component edge carrying n
// imports.
func edgeWidth(n int) int {
	switch {
	case n >= 12:
		return 4
	case n >= 6:
		return 3
	case n >= 3:
		return 2
	}
	return 1
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func trimOne(rel string) string {
	return strings.TrimPrefix(rel, "internal/")
}

// wrapNames joins names for a node label, four to a line.
func wrapNames(names []string) string {
	var b strings.Builder
	for i, n := range names {
		switch {
		case i == 0:
		case i%4 == 0:
			b.WriteString(",<br/>")
		default:
			b.WriteString(", ")
		}
		b.WriteString(n)
	}
	return b.String()
}

func dedupe(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}
