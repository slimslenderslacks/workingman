package prompts

import (
	"errors"
	"fmt"
	"text/template"

	"github.com/slimslenderslacks/work/internal/agent"
)

// DataVersion is the version of the template data contract, [Data] plus the
// helpers in tmplFuncs. It is bumped when a field is removed or changes
// meaning; adding a field is not a bump (docs/proposals/agent-extensibility.md X.5).
const DataVersion = 1

// MaxPromptSize is the rendered size above which validation warns: a runaway
// range or a pasted log should be visible.
const MaxPromptSize = 64 << 10

// Kinds lists every agent.Kind, in order.
func Kinds() []agent.Kind {
	var out []agent.Kind
	for k := agent.Kind(0); k.String() != "unknown"; k++ {
		out = append(out, k)
	}
	return out
}

// validate executes every kind template against every fixture of its kind,
// and the schedulable prompt against its fixtures (missingkey=error is set on
// the whole set). It fails on a missing kind template or an execution error,
// and returns a warning for each render above MaxPromptSize.
func validate(s *set) ([]string, error) {
	var errs []error
	var warnings []string
	check := func(name, fixture string, data any) {
		out, err := s.execute(name, data)
		if err != nil {
			// Blame the template the error happened in, which may be one
			// name calls.
			src := s.sources[name]
			var ee template.ExecError
			if errors.As(err, &ee) && s.sources[ee.Name] != "" {
				src = s.sources[ee.Name]
			}
			errs = append(errs, &fileError{file: src, err: fmt.Errorf("fixture %s: %w", fixture, err)})
			return
		}
		if len(out) > MaxPromptSize {
			warnings = append(warnings, fmt.Sprintf("template=%s fixture=%s size=%d limit=%d", name, fixture, len(out), MaxPromptSize))
		}
	}
	for _, k := range Kinds() {
		name := k.String() + ".tmpl"
		if s.root.Lookup(name) == nil {
			errs = append(errs, &fileError{file: name, err: fmt.Errorf("prompts: no template for kind %q (looked for %s)", k, name)})
			continue
		}
		fixtures := Fixtures(k)
		if len(fixtures) == 0 {
			fixtures = []Fixture{{Name: "zero", Data: Data{}}}
		}
		for _, f := range fixtures {
			f.Data.Kind = k
			check(name, k.String()+"/"+f.Name, f.Data)
		}
	}
	for i, d := range SchedulableFixtures() {
		check("schedulable.tmpl", fmt.Sprintf("schedulable/%d", i), d)
	}
	return warnings, errors.Join(errs...)
}
