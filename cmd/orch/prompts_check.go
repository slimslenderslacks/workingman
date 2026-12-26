package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/slimslenderslacks/work/internal/prompts"
)

func runPromptsCheck(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts check", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprint(stderr, `usage: orch prompts check [--dir d]...

Validates prompt dirs offline as the daemon does on every rebuild
(docs/proposals/agent-extensibility.md X.5): every file parses, every kind
template executes against every fixture of its kind, the contract lint
(prompts.yaml can make a warning an error), the rendered size limit, and the
data version in each export header. Exits 1 on errors; warnings alone exit 0.
Usable in a prompts repo's own CI: orch prompts check --dir .

flags:
`)
		fset.PrintDefaults()
	}
	var dirs stringList
	fset.Var(&dirs, "dir", "prompt dir to check, above the embedded defaults (repeatable, first wins; default: the dirs orch daemon would use)")
	if pos, err := parseInterspersed(fset, args); err != nil {
		return 2
	} else if len(pos) > 0 {
		fmt.Fprintf(stderr, "orch prompts check: unexpected argument %q\n", pos[0])
		return 2
	}
	if len(dirs) > 0 {
		// The dirs given, alone: not the ones $WORKINGMAN_PROMPTS_DIR adds.
		getenv = withoutPromptsDirEnv(getenv)
	}
	resolved, err := promptsDirs(dirs, getenv, isDir)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts check: %v\n", err)
		return 2
	}
	warnings, errs := checkPromptDirs(resolved)
	for _, w := range warnings {
		fmt.Fprintf(stdout, "warning: %s\n", w)
	}
	for _, e := range errs {
		fmt.Fprintf(stdout, "error: %s\n", e)
	}
	layers := append(append([]string(nil), resolved...), "embedded@"+prompts.OrchVersion)
	if len(errs) > 0 {
		fmt.Fprintf(stdout, "FAIL %s: %d error(s), %d warning(s)\n", strings.Join(layers, ", "), len(errs), len(warnings))
		return 1
	}
	fmt.Fprintf(stdout, "ok %s: %d warning(s)\n", strings.Join(layers, ", "), len(warnings))
	return 0
}

// checkPromptDirs validates the set over dirs and the embedded defaults:
// what the store's build reports (errors and its warning lines), plus checks
// of the dirs themselves: one that is missing, a file no layer below defines
// a template for, and an export header for another data version.
func checkPromptDirs(dirs []string) (warnings, errs []string) {
	embedded := embeddedTemplates()
	for _, dir := range dirs {
		fi, err := os.Stat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			warnings = append(warnings, fmt.Sprintf("%s does not exist (an empty layer)", dir))
			continue
		case err != nil:
			errs = append(errs, err.Error())
			continue
		case !fi.IsDir():
			errs = append(errs, fmt.Sprintf("%s is not a directory", dir))
			continue
		}
		tmpls, _ := fs.Glob(os.DirFS(dir), "*.tmpl")
		for _, f := range tmpls {
			p := filepath.Join(dir, f)
			if !slices.Contains(embedded, f) {
				warnings = append(warnings, fmt.Sprintf("%s: not an embedded template name; no kind renders it unless a template calls it", p))
			}
			b, err := os.ReadFile(p)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			if h, _, ok := parseExportHeader(b); ok && h.DataVersion != prompts.DataVersion {
				warnings = append(warnings, fmt.Sprintf("%s: written for data version %d, this orch has data version %d (see docs/reference/prompt-data.md)", p, h.DataVersion, prompts.DataVersion))
			}
		}
	}
	if len(errs) > 0 {
		return warnings, errs
	}
	_, err := prompts.NewStoreWithOptions(prompts.Options{
		Strict: true,
		Logf: func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			event, detail, _ := strings.Cut(line, " ")
			switch event {
			case "prompt_set_warning", "prompt_contract_warning":
				warnings = append(warnings, event+": "+detail)
			}
		},
	}, promptLayers(dirs)...)
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				errs = append(errs, line)
			}
		}
	}
	return warnings, errs
}
