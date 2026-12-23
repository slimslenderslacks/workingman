package prompts

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/slimslenderslacks/work/internal/agent"
)

// TestDataFieldsTracksDot: a field read inside range or with belongs to the
// element, $ always reads Data, and a {{template}} call is followed only when
// it passes Data.
func TestDataFieldsTracksDot(t *testing.T) {
	root := template.Must(template.New("k.tmpl").Funcs(tmplFuncs).Parse(
		`{{.Workspace}}{{range .InFlightTasks}}{{.Name}}{{$.Branch}}{{else}}{{.TasksDir}}{{end}}` +
			`{{with .Integration}}{{.Result}}{{end}}{{with $}}{{.TaskPath}}{{end}}` +
			`{{template "data" .}}{{range .Repos}}{{template "elem" .}}{{end}}` +
			`{{define "data"}}{{.TaskName}}{{end}}{{define "elem"}}{{.DirName}}{{end}}`))
	refs := map[string]bool{}
	dataFields(root, "k.tmpl", refs)
	var got []string
	for f := range refs {
		got = append(got, f)
	}
	slices.Sort(got)
	want := []string{"Branch", "InFlightTasks", "Integration", "Repos", "TaskName", "TaskPath", "TasksDir", "Workspace"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dataFields = %v, want %v", got, want)
	}
}

// TestDataFieldsAreDataFields: every field a default template reads is a Data
// field, and the contract fields are among them.
func TestDataFieldsAreDataFields(t *testing.T) {
	typ := reflect.TypeOf(Data{})
	for _, k := range Kinds() {
		fields := DataFields(k)
		for _, f := range fields {
			if _, ok := typ.FieldByName(f); !ok {
				t.Errorf("%s: %q is not a Data field", k, f)
			}
		}
		for _, req := range RequiredFields(k) {
			if !slices.Contains(fields, strings.TrimPrefix(req, ".")) {
				t.Errorf("%s: required field %s not in DataFields", k, req)
			}
		}
	}
	if !slices.Contains(DataFields(agent.TaskAgent), "TaskPath") {
		t.Error("task does not read TaskPath")
	}
}

func TestHelpersMatchFuncMap(t *testing.T) {
	h := Helpers()
	if len(h) != len(tmplFuncs) {
		t.Fatalf("Helpers lists %d, tmplFuncs has %d", len(h), len(tmplFuncs))
	}
	for _, x := range h {
		if _, ok := tmplFuncs[x.Name]; !ok || !strings.HasPrefix(x.Signature, x.Name+"(") {
			t.Errorf("helper %+v", x)
		}
	}
}
