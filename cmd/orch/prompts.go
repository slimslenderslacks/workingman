package main

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/slimslenderslacks/work/internal/prompts"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// promptsUsage is what `orch prompts` and `orch prompts -h` print.
const promptsUsage = `usage: orch prompts export [--dir d] [name...]    write the embedded templates (all, or the named ones) into a prompt dir as a starting point; never overwrites
       orch prompts check [--dir d]...           validate prompt dirs offline (parse, every fixture, contract lint, data version); exit 1 on errors
       orch prompts which [name]                 the layer and version each template resolves to, from the running daemon (else offline)
       orch prompts diff [name]                  each override against the embedded default, and what changed in the default since it was exported
       orch prompts render <kind> [--fixture f | --task path]   render a kind's prompt without launching anything
       orch prompts show <version>               print a version from the prompt history (~/.workingman/prompt-history)
       orch prompts reload [--kind k] [--session id] [--policy p]   apply the live sessions' reload policy now, through the running daemon

Prompt dirs are resolved as orch daemon resolves them: the --prompts-dir flags
(repeatable, first wins), then $` + promptsDirEnv + ` (colon-separated), else
~/.config/workingman/prompts when it exists (honouring $XDG_CONFIG_HOME). The
embedded defaults sit below them. See docs/proposals/agent-extensibility.md X.6.

Run "orch prompts <subcommand> -h" for its flags.
`

// runPrompts implements `orch prompts <subcommand>`. Returns the exit code.
func runPrompts(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, promptsUsage)
		return 2
	}
	switch args[0] {
	case "export":
		return runPromptsExport(args[1:], os.Getenv, stdout, stderr)
	case "check":
		return runPromptsCheck(args[1:], os.Getenv, stdout, stderr)
	case "which":
		return runPromptsWhich(args[1:], os.Getenv, stdout, stderr)
	case "diff":
		return runPromptsDiff(args[1:], os.Getenv, stdout, stderr)
	case "render":
		return runPromptsRender(args[1:], os.Getenv, stdout, stderr)
	case "show":
		return runPromptsShow(args[1:], stdout, stderr)
	case "reload":
		return runPromptsReload(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, promptsUsage)
		return 0
	}
	fmt.Fprintf(stderr, "orch prompts: unknown subcommand %q\n\n%s", args[0], promptsUsage)
	return 2
}

// definePromptsDirs adds the --prompts-dir flag orch daemon has.
func definePromptsDirs(fs *flag.FlagSet) *stringList {
	var dirs stringList
	fs.Var(&dirs, "prompts-dir", "prompt directory above the embedded defaults, as orch daemon --prompts-dir (repeatable; default $"+promptsDirEnv+", else ~/.config/workingman/prompts when it exists)")
	return &dirs
}

// withoutPromptsDirEnv is getenv with $WORKINGMAN_PROMPTS_DIR unset.
func withoutPromptsDirEnv(getenv func(string) string) func(string) string {
	return func(k string) string {
		if k == promptsDirEnv {
			return ""
		}
		return getenv(k)
	}
}

// parseInterspersed parses args with fs, allowing flags after the
// positional arguments (`orch prompts render task --fixture retry`), and
// returns the positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// promptLayers are the store layers over dirs, highest priority first, the
// embedded defaults last.
func promptLayers(dirs []string) []prompts.Layer {
	layers := make([]prompts.Layer, 0, len(dirs)+1)
	for _, d := range dirs {
		layers = append(layers, prompts.DirLayer(d))
	}
	return append(layers, prompts.EmbeddedLayer())
}

// templateFile is the file a template name on the command line means:
// "task" and "task.tmpl" are both task.tmpl.
func templateFile(name string) string {
	name = strings.TrimSpace(name)
	if strings.HasSuffix(name, ".tmpl") {
		return name
	}
	return name + ".tmpl"
}

// embeddedTemplates lists the embedded template files, sorted.
func embeddedTemplates() []string {
	names, _ := fs.Glob(defaults.FS, "*.tmpl")
	sort.Strings(names)
	return names
}

// embeddedVersions maps each embedded template file to the template_version
// a render of it from the embedded defaults alone records.
func embeddedVersions() map[string]string {
	out := map[string]string{}
	for _, t := range prompts.DefaultStore().Resolve().Templates {
		if t.Version != "" {
			out[t.Template] = t.Version
		}
	}
	return out
}
