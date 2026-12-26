package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/slimslenderslacks/work/internal/prompts"
)

func runPromptsShow(args []string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts show", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprint(stderr, `usage: orch prompts show [flags] <version>

Prints a template version from the prompt history: its manifest (kind, orch
version, when it was stored, and each file's source), then each template file.
<version> is the full template_version or a unique prefix, such as the short
form a task file's resolved_prompt or a session's prompt_version records.

flags:
`)
		fset.PrintDefaults()
	}
	historyDir := fset.String("history-dir", "", "the prompt history (default ~/.workingman/prompt-history, where orch daemon stores it)")
	template := fset.String("template", "", "print only this template file's text (e.g. task.tmpl)")
	asJSON := fset.Bool("json", false, "print the manifest as JSON")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) != 1 {
		fset.Usage()
		return 2
	}
	if *historyDir == "" {
		if *historyDir, err = prompts.DefaultHistoryRoot(); err != nil {
			fmt.Fprintf(stderr, "orch prompts show: %v\n", err)
			return 1
		}
	}
	entry, err := prompts.ReadHistory(*historyDir, pos[0])
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts show: %v (history: %s)\n", err, *historyDir)
		return 1
	}
	if *template != "" {
		text, ok := entry.Text(templateFile(*template))
		if !ok {
			fmt.Fprintf(stderr, "orch prompts show: version %s has no %s\n", prompts.ShortVersion(entry.Version), templateFile(*template))
			return 1
		}
		_, _ = stdout.Write(text)
		return 0
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(entry); err != nil {
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "version:      %s\n", entry.Version)
	fmt.Fprintf(stdout, "kind:         %s\n", entry.Kind)
	fmt.Fprintf(stdout, "orch version: %s\n", orDash(entry.OrchVersion))
	fmt.Fprintf(stdout, "stored at:    %s\n", entry.StoredAt.Local().Format("2006-01-02 15:04:05"))
	for _, f := range entry.Files {
		fmt.Fprintf(stdout, "\n==> %s (%s) <==\n", f.Template, f.Source)
		_, _ = stdout.Write(f.Content)
	}
	return 0
}
