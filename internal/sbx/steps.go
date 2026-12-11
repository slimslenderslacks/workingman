package sbx

import (
	"context"
	"strconv"
	"strings"
)

// Step is one shell script to run inside a sandbox as part of RunSteps:
// `sh -c <Script> sh <Arg>`, so the script reads its one argument as $1.
type Step struct {
	Name   string // reported back in StepResult; letters, digits, _ and -
	Script string
	Arg    string
}

// StepResult is what one Step did.
type StepResult struct {
	Ran    bool   // the step's end marker was seen
	Exit   int    // its exit status (only when Ran)
	Output string // its stdout and stderr, trimmed
}

// OK reports whether the step ran and exited 0.
func (r StepResult) OK() bool { return r.Ran && r.Exit == 0 }

// stepMarker ends each step's output in RunSteps: "<marker> <name> <exit>".
const stepMarker = "@@workingman-step"

// stepsScript runs its arguments, three at a time (name, script, arg), as
// `sh -c script sh arg` with stderr folded into stdout, each followed by an
// end marker carrying its exit status. A failing step does not stop the
// others, and the script itself always exits 0.
const stepsScript = `while [ "$#" -ge 3 ]; do n=$1; s=$2; a=$3; shift 3; sh -c "$s" sh "$a" 2>&1; ` +
	`printf '\n` + stepMarker + ` %s %s\n' "$n" "$?"; done; exit 0`

// StepsArgs is the argv (after the sbx binary) that runs steps in sandbox
// with one `sbx exec`.
func StepsArgs(sandbox string, steps []Step) []string {
	args := []string{"exec", sandbox, "--", "sh", "-c", stepsScript, "sh"}
	for _, s := range steps {
		args = append(args, s.Name, s.Script, s.Arg)
	}
	return args
}

// RunSteps runs steps inside sandbox in order with a single `sbx exec`,
// instead of one exec (about half a second each) per step, and returns each
// step's result by name. A non-nil error means the exec itself failed (sbx
// could not run it); the steps whose end marker was seen still report.
// No steps runs nothing.
func RunSteps(ctx context.Context, run RunFunc, sbxPath, sandbox string, steps []Step) (map[string]StepResult, error) {
	if len(steps) == 0 {
		return map[string]StepResult{}, nil
	}
	if sbxPath == "" {
		sbxPath = "sbx"
	}
	out, err := run(ctx, sbxPath, StepsArgs(sandbox, steps)...)
	return ParseSteps(string(out)), err
}

// ParseSteps splits RunSteps' output into each step's result.
func ParseSteps(out string) map[string]StepResult {
	res := map[string]StepResult{}
	var buf []string
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, stepMarker+" ")
		if !ok {
			buf = append(buf, line)
			continue
		}
		name, code, _ := strings.Cut(strings.TrimSpace(rest), " ")
		exit, err := strconv.Atoi(code)
		if err != nil {
			exit = -1
		}
		res[name] = StepResult{Ran: true, Exit: exit, Output: strings.TrimSpace(strings.Join(buf, "\n"))}
		buf = nil
	}
	return res
}

// FakeSteps answers a StepsArgs exec in tests: it calls step for each step
// in args (as RunSteps would have run it) and returns the output RunSteps
// parses. ok is false when args is not a StepsArgs exec.
func FakeSteps(args []string, step func(name, script, arg string) (output string, exit int)) (out []byte, ok bool) {
	if len(args) < 7 || args[0] != "exec" || args[4] != "-c" || args[5] != stepsScript {
		return nil, false
	}
	var b strings.Builder
	rest := args[7:]
	for len(rest) >= 3 {
		o, exit := step(rest[0], rest[1], rest[2])
		b.WriteString(o)
		b.WriteString("\n" + stepMarker + " " + rest[0] + " " + strconv.Itoa(exit) + "\n")
		rest = rest[3:]
	}
	return []byte(b.String()), true
}
