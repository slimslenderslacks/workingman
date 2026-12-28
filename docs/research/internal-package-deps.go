//go:build ignore

// Command internal-package-deps computes which internal/ packages each
// binary and each orch sub-command reaches. It backs
// docs/research/internal-package-deps.md. Rerun it from the repository root:
//
//	go run docs/research/internal-package-deps.go          # markdown report
//	go run docs/research/internal-package-deps.go -json    # the raw data
//	go run docs/research/internal-package-deps.go -why status   # which cmd/orch declarations pull in which packages
//
// The binaries' closures come straight from `go list -deps`. cmd/orch is one
// package main, so it is split by sub-command: the package is type-checked
// against the export data `go list -export` writes, every package-level
// declaration becomes a node, and a declaration's edges are the package-main
// declarations and internal/ packages its body refers to. A sub-command's
// closure is what its root function reaches (plus every init func, which
// runs for all of them), closed over the internal/ import graph. A
// package-level var counts only where it is referenced: the ones cmd/orch
// has are test seams such as `var slackDial = slack.Dial`. Using a named type pulls in all its methods, so a
// type that only satisfies an interface is not missed. Like pkgdoc, go list
// runs with GOOS=linux GOARCH=amd64 CGO_ENABLED=0; internal/tools/ and
// test-only imports are left out.
//
// It is a throwaway research script (build-ignored, stdlib only), not a tool
// the repo maintains.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const module = "github.com/slimslenderslacks/work"

type listPkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Imports    []string
	Export     string
}

// entry is one column of the matrix: a binary, or an orch sub-command given
// by its root functions in cmd/orch.
type entry struct {
	Name  string
	Bin   string   // binary package, for a whole binary
	Roots []string // root functions in cmd/orch, for a sub-command
	Group string   // "bin", "orch" or "channel" (a channel's sub-sub-command)
}

var entries = []entry{
	{Name: "acp-wrapper", Bin: "cmd/acp-wrapper", Group: "bin"},
	{Name: "op-read", Bin: "cmd/op-read", Group: "bin"},
	{Name: "post-office", Bin: "cmd/post-office", Group: "bin"},
	{Name: "orch (all)", Bin: "cmd/orch", Group: "bin"},

	{Name: "daemon", Roots: []string{"runDaemonCommand"}, Group: "orch"},
	{Name: "tui", Roots: []string{"runTUI"}, Group: "orch"},
	{Name: "gui-login", Roots: []string{"runGUI"}, Group: "orch"},
	{Name: "concierge", Roots: []string{"runConcierge"}, Group: "orch"},
	{Name: "status", Roots: []string{"runStatus"}, Group: "orch"},
	{Name: "setup", Roots: []string{"runSetup"}, Group: "orch"},
	{Name: "api", Roots: []string{"runAPI"}, Group: "orch"},
	{Name: "catchup", Roots: []string{"runCatchup"}, Group: "orch"},
	{Name: "session", Roots: []string{"runSession"}, Group: "orch"},
	{Name: "harness", Roots: []string{"runHarness"}, Group: "orch"},
	{Name: "prompts", Roots: []string{"runPrompts"}, Group: "orch"},
	{Name: "service", Roots: []string{"runService"}, Group: "orch"},
	{Name: "version", Roots: []string{"versionLine"}, Group: "orch"},
	{Name: "slack", Roots: []string{"runSlack"}, Group: "orch"},
	{Name: "signal", Roots: []string{"runSignal"}, Group: "orch"},
	{Name: "whatsapp", Roots: []string{"runWhatsApp"}, Group: "orch"},

	{Name: "slack setup", Roots: []string{"runSlackSetup"}, Group: "channel"},
	{Name: "slack status", Roots: []string{"runSlackStatus"}, Group: "channel"},
	{Name: "slack test", Roots: []string{"runSlackTest"}, Group: "channel"},
	{Name: "signal setup", Roots: []string{"runSignalSetup"}, Group: "channel"},
	{Name: "signal status", Roots: []string{"runSignalStatus"}, Group: "channel"},
	{Name: "signal test", Roots: []string{"runSignalTest"}, Group: "channel"},
	{Name: "whatsapp setup", Roots: []string{"runWhatsAppSetup"}, Group: "channel"},
	{Name: "whatsapp status", Roots: []string{"runWhatsAppStatus"}, Group: "channel"},
	{Name: "whatsapp test", Roots: []string{"runWhatsAppTest"}, Group: "channel"},
	{Name: "whatsapp pair", Roots: []string{"runWhatsAppPair"}, Group: "channel"},
}

// groups is the component grouping docs/research/internal-package-deps.md
// defines (package -> group). Every counted internal package must be in it.
// It mirrors the Groups table in internal/tools/pkgdoc/groups.go, as of the
// decoupling commits (channelapi and acpchat in the foundation, the api
// group, gui in tui/gui).
var groups = map[string]string{
	"internal/daemon": "core daemon", "internal/runner": "core daemon", "internal/scheduler": "core daemon",
	"internal/control": "core daemon", "internal/taskgraph": "core daemon", "internal/prompts": "core daemon",
	"internal/workspace": "core daemon", "internal/worktree": "core daemon", "internal/power": "core daemon",
	"internal/setup": "core daemon", "internal/agent": "core daemon", "internal/terminal": "core daemon",

	"internal/channels": "channels", "internal/channels/signal": "channels", "internal/channels/signal/setup": "channels",
	"internal/channels/slack": "channels", "internal/channels/slack/setup": "channels", "internal/channels/whatsapp": "channels",
	"internal/channels/whatsapp/bridge": "channels", "internal/channels/whatsapp/setup": "channels",
	"internal/channels/yamledit": "channels", "internal/router": "channels",

	"internal/api": "api",

	"internal/tui": "tui/gui", "internal/conciergetui": "tui/gui", "internal/gui": "tui/gui",

	"internal/postoffice": "post-office", "internal/postoffice/mcpserver": "post-office", "internal/postoffice/tokensync": "post-office",

	"internal/onepassword": "op-read/onepassword",

	"internal/acpwrapper": "acp-wrapper",

	"internal/launchconfig": "orch cli", "internal/service": "orch cli",

	"internal/session": "shared foundation", "internal/task": "shared foundation", "internal/project": "shared foundation",
	"internal/policy": "shared foundation", "internal/sbx": "shared foundation", "internal/pathlock": "shared foundation",
	"internal/hostgit": "shared foundation", "internal/gitsign": "shared foundation", "internal/lifecycle": "shared foundation",
	"internal/mcpgateway": "shared foundation", "internal/acpclient": "shared foundation", "internal/audit": "shared foundation",
	"internal/notify": "shared foundation", "internal/channelapi": "shared foundation", "internal/acpchat": "shared foundation",
}

// groupOrder is the order the matrix lists groups in.
var groupOrder = []string{"core daemon", "channels", "post-office", "api", "tui/gui", "acp-wrapper", "op-read/onepassword", "orch cli", "shared foundation"}

func groupRank(p string) int {
	for i, g := range groupOrder {
		if groups[p] == g {
			return i
		}
	}
	return len(groupOrder)
}

type result struct {
	Name    string
	Group   string
	Files   []string `json:",omitempty"` // cmd/orch files whose declarations it reaches
	Direct  []string // internal packages imported directly (by the binary, or by its reached declarations)
	Closure []string // transitive internal closure
}

func main() {
	asJSON := flag.Bool("json", false, "print the raw data as JSON")
	why := flag.String("why", "", "for this orch sub-command, list each reached cmd/orch declaration that imports an internal package")
	flag.Parse()

	pkgs := goList()
	graph := map[string][]string{} // internal and cmd packages -> internal imports
	for _, lp := range pkgs {
		p := short(lp.ImportPath)
		if _, done := graph[p]; done || !keep(p) && !strings.HasPrefix(p, "cmd/") {
			continue
		}
		graph[p] = []string{}
		for _, imp := range lp.Imports {
			if imp = short(imp); keep(imp) {
				graph[p] = append(graph[p], imp)
			}
		}
	}

	orch := analyzeOrch(pkgs)
	if *why != "" {
		for _, e := range entries {
			if e.Name == *why && e.Bin == "" {
				orch.why(os.Stdout, e.Roots)
				return
			}
		}
		log.Fatalf("no orch sub-command %q", *why)
	}

	var results []result
	for _, e := range entries {
		var direct []string
		var files []string
		if e.Bin != "" {
			direct = graph[e.Bin]
		} else {
			direct, files = orch.reach(e.Roots)
		}
		results = append(results, result{
			Name: e.Name, Group: e.Group, Files: files,
			Direct: sorted(direct), Closure: closure(graph, direct),
		})
	}

	all := map[string]bool{}
	for p := range graph {
		if keep(p) {
			all[p] = true
		}
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(map[string]any{"graph": graph, "baseline": orch.baselineDirect, "entries": results})
		return
	}
	rows := sortedKeys(all)
	sort.SliceStable(rows, func(i, j int) bool { return groupRank(rows[i]) < groupRank(rows[j]) })
	report(os.Stdout, rows, results, orch)
	groupEdges(os.Stdout, graph, sortedKeys(all))
}

// groupEdges prints the component-level graph: an edge A -> B for every
// package of group A that imports one of group B, with those package edges.
func groupEdges(w io.Writer, graph map[string][]string, all []string) {
	edges := map[string][]string{}
	for _, p := range all {
		gp, ok := groups[p]
		if !ok {
			log.Fatalf("package %s has no group", p)
		}
		for _, q := range graph[p] {
			if gq := groups[q]; gq != gp {
				k := gp + " -> " + gq
				edges[k] = append(edges[k], strings.TrimPrefix(p, "internal/")+" -> "+strings.TrimPrefix(q, "internal/"))
			}
		}
	}
	fmt.Fprintln(w, "\n## component edges")
	for _, k := range sortedKeys(edges) {
		fmt.Fprintf(w, "\n- %s: %s\n", k, strings.Join(edges[k], ", "))
	}
}

// goList runs go list over every binary with export data, the way pkgdoc
// pins the build context.
func goList() map[string]*listPkg {
	cmd := exec.Command("go", "list", "-deps", "-export", "-json", "./cmd/...")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOFLAGS=")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		log.Fatalf("go list: %v", err)
	}
	pkgs := map[string]*listPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p listPkg
		if err := dec.Decode(&p); err != nil {
			log.Fatal(err)
		}
		pkgs[p.ImportPath] = &p
		pkgs[short(p.ImportPath)] = &p
	}
	return pkgs
}

// short trims the module prefix off p; a package outside the module (the
// standard library's own internal/ ones included) is returned with a "-" in
// front, so keep never matches it.
func short(p string) string {
	if s, ok := strings.CutPrefix(p, module+"/"); ok {
		return s
	}
	return "-" + p
}

// keep reports whether p (short form) is an internal package the analysis counts.
func keep(p string) bool {
	return strings.HasPrefix(p, "internal/") && !strings.HasPrefix(p, "internal/tools/")
}

func closure(graph map[string][]string, roots []string) []string {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		for _, q := range graph[p] {
			walk(q)
		}
	}
	for _, r := range roots {
		walk(r)
	}
	return sortedKeys(seen)
}

// orchGraph is the declaration-level reference graph of cmd/orch.
type orchGraph struct {
	byName         map[string]types.Object
	edges          map[types.Object][]types.Object
	pkgUses        map[types.Object]map[string]bool
	file           map[types.Object]string
	baseline       []types.Object // init funcs: reached by every sub-command
	baselineDirect []string
}

func analyzeOrch(pkgs map[string]*listPkg) *orchGraph {
	lp := pkgs["cmd/orch"]
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range lp.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(lp.Dir, name), nil, 0)
		if err != nil {
			log.Fatal(err)
		}
		files = append(files, f)
	}
	lookup := func(path string) (io.ReadCloser, error) {
		p, ok := pkgs[path]
		if !ok || p.Export == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(p.Export)
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "gc", lookup)}
	pkg, err := conf.Check("main", fset, files, info)
	if err != nil {
		log.Fatal(err)
	}

	g := &orchGraph{
		byName:  map[string]types.Object{},
		edges:   map[types.Object][]types.Object{},
		pkgUses: map[types.Object]map[string]bool{},
		file:    map[types.Object]string{},
	}
	add := func(obj types.Object, node ast.Node, fname string) {
		g.file[obj] = fname
		uses := map[string]bool{}
		ast.Inspect(node, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			u := info.Uses[id]
			if u == nil || u.Pkg() == nil {
				return true
			}
			if u.Pkg() == pkg {
				if isTopLevel(pkg, u) {
					g.edges[obj] = append(g.edges[obj], u)
				}
				return true
			}
			if p := short(u.Pkg().Path()); keep(p) {
				uses[p] = true
			}
			return true
		})
		g.pkgUses[obj] = uses
	}
	for _, f := range files {
		fname := filepath.Base(fset.Position(f.Pos()).Filename)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				obj := info.Defs[d.Name]
				add(obj, d, fname)
				if d.Name.Name == "init" && d.Recv == nil {
					g.baseline = append(g.baseline, obj)
				} else if d.Recv == nil {
					g.byName[d.Name.Name] = obj
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						obj := info.Defs[s.Name]
						add(obj, s, fname)
						// Using a type reaches all its methods.
						if named, ok := obj.Type().(*types.Named); ok {
							for i := 0; i < named.NumMethods(); i++ {
								g.edges[obj] = append(g.edges[obj], named.Method(i))
							}
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.Name == "_" {
								continue
							}
							add(info.Defs[n], s, fname)
						}
					}
				}
			}
		}
	}
	g.baselineDirect, _ = g.walk(g.baseline)
	return g
}

func isTopLevel(pkg *types.Package, o types.Object) bool {
	if f, ok := o.(*types.Func); ok {
		return f.Type().(*types.Signature).Recv() != nil || o.Parent() == pkg.Scope()
	}
	return o.Parent() == pkg.Scope()
}

func (g *orchGraph) walk(roots []types.Object) (direct, files []string) {
	seen := map[types.Object]bool{}
	pkgs := map[string]bool{}
	fs := map[string]bool{}
	var visit func(types.Object)
	visit = func(o types.Object) {
		if seen[o] {
			return
		}
		seen[o] = true
		fs[g.file[o]] = true
		for p := range g.pkgUses[o] {
			pkgs[p] = true
		}
		for _, n := range g.edges[o] {
			visit(n)
		}
	}
	for _, r := range roots {
		visit(r)
	}
	delete(fs, "")
	return sortedKeys(pkgs), sortedKeys(fs)
}

// why prints, for each declaration the roots reach, the internal packages
// it refers to and the package-main declarations it was reached from.
func (g *orchGraph) why(w io.Writer, roots []string) {
	from := map[types.Object]types.Object{}
	seen := map[types.Object]bool{}
	var queue []types.Object
	for _, r := range roots {
		o := g.byName[r]
		seen[o] = true
		queue = append(queue, o)
	}
	queue = append(queue, g.baseline...)
	var lines []string
	for len(queue) > 0 {
		o := queue[0]
		queue = queue[1:]
		if ps := sortedKeys(g.pkgUses[o]); len(ps) > 0 {
			via := ""
			if f := from[o]; f != nil {
				via = " (via " + f.Name() + ")"
			}
			lines = append(lines, fmt.Sprintf("%s:%s%s: %s", g.file[o], o.Name(), via, list(ps)))
		}
		for _, n := range g.edges[o] {
			if !seen[n] {
				seen[n] = true
				from[n] = o
				queue = append(queue, n)
			}
		}
	}
	sort.Strings(lines)
	fmt.Fprintln(w, strings.Join(lines, "\n"))
}

// reach returns the internal packages and files a sub-command reaches: its
// roots plus the baseline.
func (g *orchGraph) reach(roots []string) (direct, files []string) {
	objs := append([]types.Object{}, g.baseline...)
	for _, r := range roots {
		o, ok := g.byName[r]
		if !ok {
			log.Fatalf("cmd/orch has no function %s", r)
		}
		objs = append(objs, o)
	}
	return g.walk(objs)
}

func report(w io.Writer, all []string, results []result, g *orchGraph) {
	fmt.Fprintf(w, "baseline (init funcs of cmd/orch): %s\n\n", list(g.baselineDirect))

	for _, grp := range []string{"bin orch", "channel"} {
		var cols []result
		for _, r := range results {
			if strings.Contains(grp, r.Group) {
				cols = append(cols, r)
			}
		}
		fmt.Fprintf(w, "## matrix: %s\n\n| package | group |", grp)
		for _, c := range cols {
			fmt.Fprintf(w, " %s |", c.Name)
		}
		fmt.Fprint(w, "\n|---|---|")
		for range cols {
			fmt.Fprint(w, ":-:|")
		}
		fmt.Fprintln(w)
		for _, p := range all {
			fmt.Fprintf(w, "| `%s` | %s |", strings.TrimPrefix(p, "internal/"), groups[p])
			for _, c := range cols {
				mark := ""
				if contains(c.Direct, p) {
					mark = "●"
				} else if contains(c.Closure, p) {
					mark = "○"
				}
				fmt.Fprintf(w, " %s |", mark)
			}
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w)
	}

	// Unique vs shared, over the binaries other than orch (all) and the
	// top-level orch sub-commands.
	var peers []result
	for _, r := range results {
		if (r.Group == "bin" && r.Name != "orch (all)") || r.Group == "orch" {
			peers = append(peers, r)
		}
	}
	fmt.Fprintln(w, "## per entry point")
	for _, r := range results {
		var only, shared []string
		for _, p := range r.Closure {
			n := 0
			for _, q := range peers {
				if q.Name != r.Name && contains(q.Closure, p) && !(r.Group == "channel" && strings.HasPrefix(r.Name, q.Name+" ")) {
					n++
				}
			}
			if n == 0 {
				only = append(only, p)
			} else {
				shared = append(shared, p)
			}
		}
		fmt.Fprintf(w, "\n### %s (%d packages)\n\n", r.Name, len(r.Closure))
		if len(r.Files) > 0 {
			fmt.Fprintf(w, "- files: %s\n", strings.Join(r.Files, ", "))
		}
		fmt.Fprintf(w, "- direct: %s\n- only it: %s\n- shared: %s\n", list(r.Direct), list(only), list(shared))
	}
}

func list(ps []string) string {
	if len(ps) == 0 {
		return "(none)"
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = "`" + strings.TrimPrefix(p, "internal/") + "`"
	}
	return strings.Join(out, ", ")
}

func contains(ps []string, p string) bool {
	for _, q := range ps {
		if q == p {
			return true
		}
	}
	return false
}

func sorted(ps []string) []string {
	out := append([]string{}, ps...)
	sort.Strings(out)
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
