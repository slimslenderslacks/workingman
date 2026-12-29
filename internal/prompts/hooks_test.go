package prompts

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// TestHookNamesAreDefined: every listed hook is an empty block in its kind's
// template, and every *-extra template in the set is listed.
func TestHookNamesAreDefined(t *testing.T) {
	root := defaultStore.current().root
	listed := map[string]bool{}
	for i, name := range HookNames() {
		listed[name] = true
		if root.Lookup(name) == nil {
			t.Errorf("hook %q is not defined by any template", name)
		}
		src := tmplSource(t, hookKinds[i])
		if want := `{{block "` + name + `" .}}{{end -}}`; strings.Count(src, want) != 1 {
			t.Errorf("%s.tmpl: want exactly one %s", hookKinds[i], want)
		}
	}
	for _, tt := range root.Templates() {
		if strings.HasSuffix(tt.Name(), "-extra") && !listed[tt.Name()] {
			t.Errorf("template %q looks like a hook but is not in HookNames", tt.Name())
		}
	}
}

// TestHookBlockInjectsText: a partial that defines a kind's hook adds its text
// once, as a paragraph of its own at the hook's place; the rest of the prompt
// is unchanged.
func TestHookBlockInjectsText(t *testing.T) {
	// after is the start of the text that follows each hook.
	after := map[agent.Kind]string{
		agent.ProjectAgent:     "\n## If you cannot finish",
		agent.PlanningAgent:    "\n## If you cannot finish",
		agent.TaskAgent:        "When done, edit the task file",
		agent.WolfAgent:        "\n## If you cannot finish",
		agent.CommitAgent:      "\n## If you cannot finish",
		agent.ArchiveAgent:     "\n## If you cannot finish",
		agent.ReviewAgent:      "\n## If you cannot finish",
		agent.WorkingmanAgent:  "When a change is outside what files can do",
		agent.SleepyHeadAgent:  "When you have finished, summarize",
		agent.StepUpAgent:      "## Style",
		agent.ConciergeAgent:   "The conversation stays open afterwards",
		agent.MergeAgent:       "\n## If you cannot finish",
		agent.GithubIssueAgent: "When a change is outside what files and the github MCP",
	}
	data := Data{Workspace: "/ws", TaskWorktree: "/wt", TaskBranch: "wm/b/t", TasksDir: "/ws/tasks"}
	const extra = "SITE GUIDANCE: follow the house style.\n\n"
	for _, k := range hookKinds {
		s, _ := NewTestStore(t, map[string]string{
			"partials/site.tmpl": `{{define "` + HookName(k) + `"}}` + extra + `{{end}}`,
		})
		r, err := s.Render(k, data)
		if err != nil {
			t.Fatalf("render %s: %v", k, err)
		}
		got := r.Text
		base, err := Render(k, data)
		if err != nil {
			t.Fatal(err)
		}
		want, ok := after[k]
		if !ok {
			t.Fatalf("no expected position for %s", k)
		}
		i := strings.Index(base, want)
		if i < 0 {
			t.Fatalf("%s: %q not in the default prompt", k, want)
		}
		if !strings.HasSuffix(base[:i], "\n\n") {
			t.Errorf("%s: hook does not follow a blank line", k)
		}
		if exp := base[:i] + extra + base[i:]; got != exp {
			t.Errorf("%s: injected prompt differs from the default with %q inserted before %q:\n%s", k, extra, want, got)
		}
	}
}

func tmplSource(t *testing.T, k agent.Kind) string {
	t.Helper()
	b, err := defaults.FS.ReadFile(k.String() + ".tmpl")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
