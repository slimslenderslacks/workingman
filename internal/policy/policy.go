package policy

import (
	"fmt"
	"strings"
)

// Action is the rule's decision: allow access or deny it.
type Action string

const (
	ActionAllow Action = "allow"
	ActionDeny  Action = "deny"
)

// Valid reports whether a is a recognised Action.
func (a Action) Valid() bool {
	return a == ActionAllow || a == ActionDeny
}

// Kind is the resource domain the rule controls.
type Kind string

const (
	KindNetwork    Kind = "network"
	KindFilesystem Kind = "filesystem"
)

// Valid reports whether k is a recognised Kind.
func (k Kind) Valid() bool {
	return k == KindNetwork || k == KindFilesystem
}

// Rule is one sandbox policy entry. Resource is the pattern the sbx CLI
// receives verbatim — "**" means all, otherwise a host glob (for network) or
// a path glob (for filesystem). The YAML key for Kind is "type" because that
// matches the user-facing vocabulary; the Go field name avoids the `type`
// keyword.
type Rule struct {
	Action   Action `yaml:"action"`
	Kind     Kind   `yaml:"type"`
	Resource string `yaml:"resource"`
}

// Validate reports any structural problem with the rule. Empty/unknown fields
// are rejected so a typo doesn't silently translate into an unintended sbx
// command. Resource is required (the rule must target something) but its
// content is not interpreted here.
func (r Rule) Validate() error {
	if !r.Action.Valid() {
		return fmt.Errorf("policy: invalid action %q (want %q or %q)", r.Action, ActionAllow, ActionDeny)
	}
	if !r.Kind.Valid() {
		return fmt.Errorf("policy: invalid type %q (want %q or %q)", r.Kind, KindNetwork, KindFilesystem)
	}
	if strings.TrimSpace(r.Resource) == "" {
		return fmt.Errorf("policy: resource is required")
	}
	return nil
}

// CLIArgs returns the argv (everything after the sbx binary itself) that
// applies this rule to the named sandbox:
//
//	["policy", "<action>", "<kind>", "--sandbox", <sandboxName>, <resource>]
//
// Caller is responsible for prepending the sbx binary path.
func (r Rule) CLIArgs(sandboxName string) []string {
	return []string{
		"policy",
		string(r.Action),
		string(r.Kind),
		"--sandbox", sandboxName,
		r.Resource,
	}
}

// RemoveCLIArgs returns the argv that removes this rule's resource from the
// named sandbox's policy:
//
//	["policy", "rm", "<kind>", "--sandbox", <sandboxName>, "--resource", <resource>]
//
// The action is not part of the command: sbx removes the rule for that
// resource whatever its decision. Caller prepends the sbx binary path.
func (r Rule) RemoveCLIArgs(sandboxName string) []string {
	return []string{
		"policy",
		"rm",
		string(r.Kind),
		"--sandbox", sandboxName,
		"--resource", r.Resource,
	}
}

// Batch is a run of consecutive rules applied with one `sbx policy` call.
type Batch struct {
	Rules []Rule
}

// CLIArgs is the batch's `sbx policy` argv: one rule's CLIArgs, or for
// several network rules their resources comma-joined, which `sbx policy
// allow|deny network` takes as one argument (as sbx-create.sh does).
func (b Batch) CLIArgs(sandboxName string) []string {
	args := b.Rules[0].CLIArgs(sandboxName)
	res := make([]string, len(b.Rules))
	for i, r := range b.Rules {
		res[i] = r.Resource
	}
	args[len(args)-1] = strings.Join(res, ",")
	return args
}

// Resources is the batch's resources, comma-joined, for messages.
func (b Batch) Resources() string {
	res := make([]string, len(b.Rules))
	for i, r := range b.Rules {
		res[i] = r.Resource
	}
	return strings.Join(res, ",")
}

// Batches groups rules for applying with as few `sbx policy` calls as
// possible without changing their order: consecutive network rules with the
// same action share a call. Filesystem rules, and resources holding a comma,
// stay one per call.
func Batches(rules []Rule) []Batch {
	var out []Batch
	for _, r := range rules {
		if n := len(out); n > 0 && batchable(r) {
			last := &out[n-1]
			if prev := last.Rules[0]; batchable(prev) && prev.Action == r.Action {
				last.Rules = append(last.Rules, r)
				continue
			}
		}
		out = append(out, Batch{Rules: []Rule{r}})
	}
	return out
}

func batchable(r Rule) bool {
	return r.Kind == KindNetwork && r.Resource != "" && !strings.Contains(r.Resource, ",")
}

// ListCLIArgs returns the argv that lists the named sandbox's policy rules:
// ["policy", "ls", "--sandbox", <sandboxName>].
func ListCLIArgs(sandboxName string) []string {
	return []string{"policy", "ls", "--sandbox", sandboxName}
}

// encodeSep separates the three fields when a rule is packed into a single
// string for repeatable CLI flags. Colon is chosen because it's already
// reserved inside the action/kind enums (neither contains one) and because
// resources keep theirs after the split — Decode uses SplitN(s, sep, 3) so
// only the first two separators are consumed.
const encodeSep = ":"

// Encode packs the rule into "<action>:<kind>:<resource>" for repeatable
// CLI flags. The resource is passed through verbatim and may itself contain
// colons (e.g. URLs); Decode preserves them.
func (r Rule) Encode() string {
	return string(r.Action) + encodeSep + string(r.Kind) + encodeSep + r.Resource
}

// Decode is the inverse of Encode. It rejects malformed strings and rules
// whose Action or Kind aren't recognised so a misspelled flag value can't
// quietly turn into an unintended sbx policy command.
func Decode(s string) (Rule, error) {
	parts := strings.SplitN(s, encodeSep, 3)
	if len(parts) != 3 {
		return Rule{}, fmt.Errorf("policy: decode %q: want <action>:<kind>:<resource>", s)
	}
	r := Rule{
		Action:   Action(parts[0]),
		Kind:     Kind(parts[1]),
		Resource: parts[2],
	}
	if err := r.Validate(); err != nil {
		return Rule{}, err
	}
	return r, nil
}
