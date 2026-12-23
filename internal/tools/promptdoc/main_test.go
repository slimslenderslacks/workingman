package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPromptDataUpToDate fails when docs/reference/prompt-data.md is not what
// the generator writes from the current internal/prompts.
func TestPromptDataUpToDate(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	src, err := parseSource(filepath.Join(root, "internal", "prompts"))
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	render(&want, src)
	got, err := os.ReadFile(filepath.Join(root, output))
	if err != nil {
		t.Fatalf("%v; run `%s`", err, regenerate)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Errorf("%s is stale; run `%s` and commit the result", output, regenerate)
	}
}

func TestRenderData(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	src, err := parseSource(filepath.Join(root, "internal", "prompts"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	render(&buf, src)
	out := buf.String()
	for _, want := range []string{
		"`prompts.DataVersion` is **",
		"| `.TaskPath` | `string` | `task`, `commit` |",
		"| `.Touches` | `[]string` | `task` | See `.HasTouches`. |",
		"### IntegrationReport",
		"| `nameBudget` | `nameBudget(string) int` |",
		"| `task` | `task-extra` | `prompts/task.tmpl` |",
		"| `commit` | `.TaskPath`, `.TaskBranch` |",
		"| `.Sandbox` | `string` |",
		"wm/&lt;Branch&gt;/&lt;task&gt;",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q", want)
		}
	}
}

func TestCell(t *testing.T) {
	if got, want := cell("a | b <c>\n\nd"), `a \| b &lt;c&gt;<br><br>d`; got != want {
		t.Errorf("cell = %q, want %q", got, want)
	}
	if got := cell(""); got != "—" {
		t.Errorf("cell(\"\") = %q", got)
	}
}
