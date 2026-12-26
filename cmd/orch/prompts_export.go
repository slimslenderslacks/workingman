package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/slimslenderslacks/work/internal/prompts"
	defaults "github.com/slimslenderslacks/work/prompts"
)

// exportHeader is the header comment `orch prompts export` writes at the top
// of each file (docs/proposals/agent-extensibility.md X.6): the embedded
// version it was exported from, which `orch prompts diff` compares with the
// current one, and the data contract version (prompts.DataVersion) it was
// written for, which `orch prompts check` compares. The trailing "-}}" trims
// the newline after it, so an unedited export renders exactly as the
// embedded default does.
type exportHeader struct {
	BasedOn     string // short template_version of the embedded template
	DataVersion int    // 0 when absent or not a number
}

func (h exportHeader) String() string {
	return fmt.Sprintf("{{/* workingman-prompt based-on=%s data-version=%d */ -}}\n", h.BasedOn, h.DataVersion)
}

var exportHeaderRE = regexp.MustCompile(`^\{\{-?\s*/\*\s*workingman-prompt\b([^*]*)\*/\s*-?\}\}\n?`)

// parseExportHeader reads the export header at the top of content, and
// returns content without it. ok is false when there is none.
func parseExportHeader(content []byte) (h exportHeader, body []byte, ok bool) {
	m := exportHeaderRE.FindSubmatchIndex(content)
	if m == nil {
		return exportHeader{}, content, false
	}
	for _, field := range strings.Fields(string(content[m[2]:m[3]])) {
		k, v, _ := strings.Cut(field, "=")
		switch k {
		case "based-on":
			h.BasedOn = v
		case "data-version":
			h.DataVersion, _ = strconv.Atoi(v)
		}
	}
	return h, content[m[1]:], true
}

func runPromptsExport(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts export", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprint(stderr, `usage: orch prompts export [--dir d] [name...]

Writes the embedded templates (all, or the named ones: "task" or "task.tmpl")
into the prompt dir as a starting point, each with a header naming the
embedded version it is based on and the data version it is written for. It
refuses to overwrite: if any target file exists, nothing is written.

flags:
`)
		fset.PrintDefaults()
	}
	dir := fset.String("dir", "", "the prompt dir to write into, created if missing (default ~/.config/workingman/prompts, honouring $XDG_CONFIG_HOME)")
	names, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if *dir == "" {
		if *dir, err = defaultPromptsDir(getenv); err != nil {
			fmt.Fprintf(stderr, "orch prompts export: %v\n", err)
			return 1
		}
	}
	embedded := embeddedTemplates()
	files := embedded
	if len(names) > 0 {
		files = nil
		for _, n := range names {
			f := templateFile(n)
			if !slices.Contains(embedded, f) {
				fmt.Fprintf(stderr, "orch prompts export: no embedded template %s (there are: %s)\n", f, strings.Join(embedded, ", "))
				return 2
			}
			if !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	var exists []string
	for _, f := range files {
		if _, err := os.Lstat(filepath.Join(*dir, f)); err == nil {
			exists = append(exists, f)
		} else if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "orch prompts export: %v\n", err)
			return 1
		}
	}
	if len(exists) > 0 {
		fmt.Fprintf(stderr, "orch prompts export: %s already holds %s; refusing to overwrite (nothing written). Move them aside, or name the templates to export\n", *dir, strings.Join(exists, ", "))
		return 1
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		fmt.Fprintf(stderr, "orch prompts export: %v\n", err)
		return 1
	}
	versions := embeddedVersions()
	for _, f := range files {
		content, err := fs.ReadFile(defaults.FS, f)
		if err != nil {
			fmt.Fprintf(stderr, "orch prompts export: %v\n", err)
			return 1
		}
		h := exportHeader{BasedOn: prompts.ShortVersion(versions[f]), DataVersion: prompts.DataVersion}
		var buf bytes.Buffer
		buf.WriteString(h.String())
		buf.Write(content)
		// O_EXCL: a file that appeared since the check is not overwritten.
		out, err := os.OpenFile(filepath.Join(*dir, f), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			_, err = out.Write(buf.Bytes())
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "orch prompts export: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s (based-on %s)\n", filepath.Join(*dir, f), h.BasedOn)
	}
	return 0
}
