package sbx

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"testing"
)

// The steps script really runs every step, in order, even after one fails,
// with each step's argument as $1 and its output and exit status reported.
func TestRunStepsScript(t *testing.T) {
	// Run the script on the host in place of `sbx exec <sandbox> --`.
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != "/bin/sbx" || args[0] != "exec" || args[1] != "box" || args[2] != "--" {
			t.Fatalf("argv = %s %v", name, args)
		}
		return exec.CommandContext(ctx, args[3], args[4:]...).CombinedOutput()
	}
	res, err := RunSteps(context.Background(), run, "/bin/sbx", "box", []Step{
		{Name: "first", Script: `echo "one $1"; echo warn >&2`, Arg: "it's"},
		{Name: "fails", Script: `printf 'no newline'; exit 3`},
		{Name: "last", Script: `echo "$1"`, Arg: "a\nb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]StepResult{
		"first": {Ran: true, Exit: 0, Output: "one it's\nwarn"},
		"fails": {Ran: true, Exit: 3, Output: "no newline"},
		"last":  {Ran: true, Exit: 0, Output: "a\nb"},
	}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("results = %#v\nwant %#v", res, want)
	}
	if !res["first"].OK() || res["fails"].OK() || (StepResult{}).OK() {
		t.Error("OK is wrong")
	}
}

// A failed exec reports its error; the steps it never reached did not run.
func TestRunStepsExecFails(t *testing.T) {
	run := func(context.Context, string, ...string) ([]byte, error) {
		return []byte("sandbox not running"), errors.New("exit status 1")
	}
	res, err := RunSteps(context.Background(), run, "", "box", []Step{{Name: "a", Script: "true"}})
	if err == nil || res["a"].Ran {
		t.Errorf("res = %v, err = %v", res, err)
	}
	called := false
	res, err = RunSteps(context.Background(), func(context.Context, string, ...string) ([]byte, error) {
		called = true
		return nil, nil
	}, "", "box", nil)
	if called || err != nil || len(res) != 0 {
		t.Errorf("no steps: called=%v res=%v err=%v", called, res, err)
	}
}

func TestFakeSteps(t *testing.T) {
	args := StepsArgs("box", []Step{{Name: "a", Script: "x", Arg: "1"}, {Name: "b", Script: "y"}})
	out, ok := FakeSteps(args, func(name, script, arg string) (string, int) {
		if name == "a" {
			return "out " + arg, 0
		}
		return "", 7
	})
	if !ok {
		t.Fatal("not recognized")
	}
	got := ParseSteps(string(out))
	if got["a"] != (StepResult{Ran: true, Output: "out 1"}) || got["b"] != (StepResult{Ran: true, Exit: 7}) {
		t.Errorf("parsed %v", got)
	}
	if _, ok := FakeSteps([]string{"exec", "box", "--", "ls"}, nil); ok {
		t.Error("a plain exec is not a steps exec")
	}
}
