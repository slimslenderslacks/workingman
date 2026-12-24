package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/daemon"
	"github.com/slimslenderslacks/work/internal/prompts"
)

func runPromptsRender(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts render", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprintf(stderr, `usage: orch prompts render [flags] <kind> [--fixture f | --task path]

Renders kind's instructions.md from the prompt set (the prompt dirs above the
embedded defaults) without launching anything, to stdout; its template version
and sources go to stderr. The data is one of the fixtures validation renders
(--fixture; default the kind's first), or, for task and commit, the data a
launch for a real task file would get (--task).

kinds: %s

flags:
`, strings.Join(kindNames(), ", "))
		fset.PrintDefaults()
	}
	dirs := definePromptsDirs(fset)
	fixture := fset.String("fixture", "", "the fixture to render with (see the error for a kind's fixtures)")
	taskPath := fset.String("task", "", "render with the data a launch for this task file would get (task and commit kinds)")
	workspace := fset.String("workspace", "", "with --task: the project's shared workspace dir, which only the daemon's workspace manager knows; the task's worktree on record is used when it has one")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		fset.Usage()
		return 2
	}
	kind, ok := agent.ParseKind(pos[0])
	if !ok {
		fmt.Fprintf(stderr, "orch prompts render: unknown kind %q (kinds: %s)\n", pos[0], strings.Join(kindNames(), ", "))
		return 2
	}
	if *fixture != "" && *taskPath != "" {
		fmt.Fprintln(stderr, "orch prompts render: --fixture and --task are exclusive")
		return 2
	}

	var data prompts.Data
	label := ""
	switch {
	case *taskPath != "":
		data, err = daemon.TaskLaunchData(kind, *taskPath, *workspace)
		if err != nil {
			fmt.Fprintf(stderr, "orch prompts render: %v\n", err)
			return 1
		}
		label = "task " + *taskPath
		if data.Workspace == "" {
			fmt.Fprintln(stderr, "orch prompts render: note: the workspace is unknown offline; pass --workspace to fill it in")
		}
	default:
		fixtures := prompts.Fixtures(kind)
		if len(fixtures) == 0 {
			fixtures = []prompts.Fixture{{Name: "zero"}}
		}
		f := fixtures[0]
		if *fixture != "" {
			found := false
			for _, c := range fixtures {
				if c.Name == *fixture {
					f, found = c, true
				}
			}
			if !found {
				var names []string
				for _, c := range fixtures {
					names = append(names, c.Name)
				}
				fmt.Fprintf(stderr, "orch prompts render: %s has no fixture %q (fixtures: %s)\n", kind, *fixture, strings.Join(names, ", "))
				return 2
			}
		}
		data = f.Data
		label = "fixture " + kind.String() + "/" + f.Name
	}

	resolved, err := promptsDirs(*dirs, getenv, isDir)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts render: %v\n", err)
		return 2
	}
	store, err := prompts.NewStoreWithOptions(prompts.Options{Logf: func(format string, args ...any) {
		fmt.Fprintf(stderr, "orch prompts render: "+format+"\n", args...)
	}}, promptLayers(resolved)...)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts render: %v\n", err)
		return 1
	}
	r, err := store.Render(kind, data)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts render: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, r.Text)
	var sources []string
	for _, s := range r.Sources {
		sources = append(sources, s.Template+":"+s.Source)
	}
	fmt.Fprintf(stderr, "orch prompts render: kind=%s %s template_version=%s rendered_sha=%s sources=%s\n",
		kind, label, r.ShortVersion(), prompts.ShortVersion(r.RenderedSHA), strings.Join(sources, ","))
	return 0
}

// kindNames lists the agent kinds by name.
func kindNames() []string {
	var out []string
	for _, k := range prompts.Kinds() {
		out = append(out, k.String())
	}
	return out
}
