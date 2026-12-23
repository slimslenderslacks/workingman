package prompts

import (
	"reflect"
	"sort"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/slimslenderslacks/work/internal/agent"
)

// docs/reference/prompt-data.md is generated from this package: the field
// comments of Data, the helpers in tmplFuncs, HookNames, RequiredFields and
// DataVersion (docs/proposals/agent-extensibility.md X.5).
//go:generate go run ../tools/promptdoc

// DataFields lists the top-level [Data] fields that kind's default template,
// and every template it calls with Data as dot, reads: "Integration" for
// {{.Integration.Result}}, and a field read through $ too. Unlike the
// contract lint it tracks dot, so a field read inside {{range}} or {{with}}
// belongs to the element, not to Data. It is for docs and tooling.
func DataFields(kind agent.Kind) []string {
	root := defaultStore.current().root
	refs := map[string]bool{}
	dataFields(root, kind.String()+".tmpl", refs)
	out := make([]string, 0, len(refs))
	for f := range refs {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// Helper is one function templates can call.
type Helper struct {
	Name      string
	Signature string // e.g. "nameBudget(string) int"
}

// Helpers lists the template helpers (tmplFuncs) by name, for docs and
// tooling.
func Helpers() []Helper {
	out := make([]Helper, 0, len(tmplFuncs))
	for name, fn := range tmplFuncs {
		out = append(out, Helper{Name: name, Signature: name + strings.TrimPrefix(reflect.TypeOf(fn).String(), "func")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// HookKinds lists the kinds whose template has a hook block, in the order
// [HookNames] lists them.
func HookKinds() []agent.Kind { return append([]agent.Kind(nil), hookKinds...) }

// dataFields adds to refs the Data fields template name reads with Data as
// dot, following {{template}} calls that pass . or $.
func dataFields(root *template.Template, name string, refs map[string]bool) {
	seen := map[string]bool{}
	var walk func(n parse.Node, dot bool)
	isData := func(p *parse.PipeNode, dot bool) bool {
		if p == nil || len(p.Decl) > 0 || len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
			return false
		}
		switch a := p.Cmds[0].Args[0].(type) {
		case *parse.DotNode:
			return dot
		case *parse.VariableNode:
			return len(a.Ident) == 1 && a.Ident[0] == "$"
		}
		return false
	}
	call := func(n string, dot bool) {
		if !dot || seen[n] {
			return
		}
		seen[n] = true
		if t := root.Lookup(n); t != nil && t.Tree != nil {
			walk(t.Tree.Root, true)
		}
	}
	walk = func(n parse.Node, dot bool) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n == nil {
				return
			}
			for _, c := range n.Nodes {
				walk(c, dot)
			}
		case *parse.PipeNode:
			if n == nil {
				return
			}
			for _, c := range n.Cmds {
				walk(c, dot)
			}
		case *parse.ActionNode:
			walk(n.Pipe, dot)
		case *parse.CommandNode:
			for _, a := range n.Args {
				walk(a, dot)
			}
		case *parse.FieldNode:
			if dot {
				refs[n.Ident[0]] = true
			}
		case *parse.VariableNode:
			if len(n.Ident) > 1 && n.Ident[0] == "$" {
				refs[n.Ident[1]] = true
			}
		case *parse.ChainNode:
			if _, ok := n.Node.(*parse.DotNode); ok && dot && len(n.Field) > 0 {
				refs[n.Field[0]] = true
			}
			walk(n.Node, dot)
		case *parse.IfNode:
			walk(n.Pipe, dot)
			walk(n.List, dot)
			walk(n.ElseList, dot)
		case *parse.RangeNode:
			walk(n.Pipe, dot)
			walk(n.List, false)
			walk(n.ElseList, dot)
		case *parse.WithNode:
			walk(n.Pipe, dot)
			walk(n.List, isData(n.Pipe, dot))
			walk(n.ElseList, dot)
		case *parse.TemplateNode:
			walk(n.Pipe, dot)
			call(n.Name, isData(n.Pipe, dot))
		}
	}
	call(name, true)
}
