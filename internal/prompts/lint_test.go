package prompts

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// The embedded templates reach every required field.
func TestEmbeddedContract(t *testing.T) {
	if w := DefaultStore().ContractWarnings(); len(w) != 0 {
		t.Errorf("embedded set has contract warnings: %v", w)
	}
	if len(RequiredFields(agent.TaskAgent)) == 0 || len(RequiredFields(agent.CommitAgent)) == 0 {
		t.Fatalf("the contract table lost task or commit")
	}
}

func TestContractLint(t *testing.T) {
	const taskWithout = "no path here {{.TaskName}}"
	cases := []struct {
		name  string
		files map[string]string
		// warn is the expected warnings as kind/field; err is a substring of
		// the build error, if it must fail.
		warn []string
		err  string
	}{
		{name: "missing field warns",
			files: map[string]string{"task.tmpl": taskWithout},
			warn:  []string{"task/.TaskPath"}},
		{name: "reached through a called template",
			files: map[string]string{"task.tmpl": `{{template "where" .}}`, "partials/where.tmpl": `{{define "where"}}{{.TaskPath}}{{end}}`}},
		{name: "reached through $ in a range",
			files: map[string]string{"task.tmpl": `{{range .Touches}}{{$.TaskPath}}{{end}}`}},
		{name: "reached in a pipeline and a branch",
			files: map[string]string{"commit.tmpl": `{{if .TaskWorktree}}{{printf "%s" .TaskBranch}}{{else}}{{.TaskPath | printf "%s"}}{{end}}`}},
		{name: "one of two commit fields",
			files: map[string]string{"commit.tmpl": `{{.TaskPath}}`},
			warn:  []string{"commit/.TaskBranch"}},
		{name: "off silences",
			files: map[string]string{"task.tmpl": taskWithout, ConfigFile: "lint:\n  task:\n    .TaskPath: off\n"}},
		{name: "kind-wide off silences",
			files: map[string]string{"commit.tmpl": "nothing", ConfigFile: "lint:\n  commit:\n    \"*\": off\n"}},
		{name: "error fails the set",
			files: map[string]string{"task.tmpl": taskWithout, ConfigFile: "lint:\n  task:\n    .TaskPath: error\n"},
			err:   "field=.TaskPath"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			WriteTestFiles(t, dir, tc.files)
			layers := []Layer{DirLayer(dir), EmbeddedLayer()}
			in, _, err := load(layers)
			if err != nil {
				t.Fatal(err)
			}
			set, err := build(layers, in)
			if tc.err != "" {
				var fe *fileError
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("build error = %v, want %q", err, tc.err)
				} else if !asFileError(err, &fe) || !strings.HasPrefix(fe.file, dir) {
					t.Errorf("error does not name the override file: %#v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			var got []string
			for _, w := range set.contract {
				got = append(got, w.Kind.String()+"/"+w.Field)
				if !strings.HasPrefix(w.Source, dir) {
					t.Errorf("warning %v does not name the override", w)
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.warn, ",") {
				t.Errorf("warnings %v, want %v", got, tc.warn)
			}
		})
	}
}

// A warning is logged as prompt_contract_warning when the set is adopted.
func TestContractWarningLogged(t *testing.T) {
	l := &logs{}
	s, _ := newLayers(t, Options{Logf: l.logf}, map[string]string{"task.tmpl": "no path"})
	if l.count("prompt_contract_warning") != 1 || l.count("field=.TaskPath") != 1 {
		t.Errorf("logs %v", l.lines)
	}
	if w := s.ContractWarnings(); len(w) != 1 || w[0].Kind != agent.TaskAgent {
		t.Errorf("ContractWarnings = %v", w)
	}
}
