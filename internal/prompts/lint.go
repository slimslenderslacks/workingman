package prompts

import (
	"errors"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/slimslenderslacks/work/internal/agent"
)

// requiredFields lists, per kind, the Data fields its prompt must reference:
// the ones through which the daemon and the agent agree on the protocol
// (docs/proposals/agent-extensibility.md X.5 step 3). A task prompt that never
// names .TaskPath cannot tell the agent where to write status: success; a
// commit prompt without .TaskBranch cannot integrate a worktree task. P.4
// moves this table into the kind profiles.
var requiredFields = map[agent.Kind][]string{
	agent.PlanningAgent: {".TasksDir"},
	agent.TaskAgent:     {".TaskPath"},
	agent.CommitAgent:   {".TaskPath", ".TaskBranch"},
	agent.WolfAgent:     {".BlockedSessionPath"},
}

// RequiredFields is the contract-lint table entry for kind.
func RequiredFields(kind agent.Kind) []string {
	return append([]string(nil), requiredFields[kind]...)
}

// ContractWarning is one required field a kind's template cannot reach.
type ContractWarning struct {
	Kind  agent.Kind
	Field string // e.g. ".TaskPath"
	// Template is the kind's template file and Source the layer it came from.
	Template string
	Source   string
}

func (w ContractWarning) String() string {
	return fmt.Sprintf("kind=%s field=%s template=%s source=%s", w.Kind, w.Field, w.Template, w.Source)
}

// lintContract checks every kind's required fields against the fields its
// template and the templates it calls reference. A field at severity error
// fails the set; at warn it is returned; at off it is skipped.
func lintContract(root *template.Template, sources map[string]string, cfg Config) ([]ContractWarning, error) {
	var warnings []ContractWarning
	var errs []error
	for _, k := range Kinds() {
		required := requiredFields[k]
		if len(required) == 0 {
			continue
		}
		name := k.String() + ".tmpl"
		if root.Lookup(name) == nil {
			continue // validate reports the missing template
		}
		refs := reachableFields(root, name)
		for _, field := range required {
			if refs[strings.TrimPrefix(field, ".")] {
				continue
			}
			w := ContractWarning{Kind: k, Field: field, Template: name, Source: sources[name]}
			switch cfg.Severity(k.String(), field) {
			case SeverityOff:
			case SeverityError:
				errs = append(errs, &fileError{file: w.Source, err: fmt.Errorf("prompt_contract_error %s: required field is unreachable", w)})
			default:
				warnings = append(warnings, w)
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return warnings, nil
}

// reachableFields is the set of field references ("TaskPath",
// "Integration.Result", and each prefix "Integration") in the template name
// and every template it calls. A field read through $ counts too. The walk is
// static: it does not track dot through with and range, so a field there
// counts by its own name.
func reachableFields(root *template.Template, name string) map[string]bool {
	refs := map[string]bool{}
	add := func(ident []string) {
		for i := range ident {
			refs[strings.Join(ident[:i+1], ".")] = true
		}
	}
	seen := map[string]bool{}
	queue := []string{name}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		t := root.Lookup(n)
		if t == nil || t.Tree == nil {
			continue
		}
		walkNodes(t.Tree.Root, func(node parse.Node) {
			switch node := node.(type) {
			case *parse.FieldNode:
				add(node.Ident)
			case *parse.VariableNode:
				if len(node.Ident) > 1 && node.Ident[0] == "$" {
					add(node.Ident[1:])
				}
			case *parse.ChainNode:
				if _, ok := node.Node.(*parse.DotNode); ok {
					add(node.Field)
				}
			case *parse.TemplateNode:
				queue = append(queue, node.Name)
			}
		})
	}
	return refs
}

// walkNodes calls visit on n and every node below it, pipelines included.
func walkNodes(n parse.Node, visit func(parse.Node)) {
	if n == nil {
		return
	}
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			walkNodes(c, visit)
		}
		return
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, c := range n.Cmds {
			walkNodes(c, visit)
		}
		return
	}
	visit(n)
	switch n := n.(type) {
	case *parse.ActionNode:
		walkNodes(n.Pipe, visit)
	case *parse.CommandNode:
		for _, a := range n.Args {
			walkNodes(a, visit)
		}
	case *parse.ChainNode:
		walkNodes(n.Node, visit)
	case *parse.IfNode:
		walkBranch(&n.BranchNode, visit)
	case *parse.RangeNode:
		walkBranch(&n.BranchNode, visit)
	case *parse.WithNode:
		walkBranch(&n.BranchNode, visit)
	case *parse.TemplateNode:
		walkNodes(n.Pipe, visit)
	}
}

func walkBranch(b *parse.BranchNode, visit func(parse.Node)) {
	walkNodes(b.Pipe, visit)
	walkNodes(b.List, visit)
	walkNodes(b.ElseList, visit)
}
