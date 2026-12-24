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
	defaults "github.com/slimslenderslacks/work/prompts"
)

func runPromptsDiff(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts diff", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprint(stderr, `usage: orch prompts diff [flags] [name]

Diffs each override template in the prompt dirs (or the named one) against the
embedded default, as a unified diff without the export header. When the file
has the header orch prompts export writes and the embedded template has
changed since, it says so and, if the prompt history holds the version the
file is based on, also shows the upstream changes you have not taken.

flags:
`)
		fset.PrintDefaults()
	}
	dirs := definePromptsDirs(fset)
	historyDir := fset.String("history-dir", "", "the prompt history to look the based-on version up in (default ~/.workingman/prompt-history)")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "orch prompts diff: unexpected argument %q\n", pos[1])
		return 2
	}
	resolved, err := promptsDirs(*dirs, getenv, isDir)
	if err != nil {
		fmt.Fprintf(stderr, "orch prompts diff: %v\n", err)
		return 2
	}
	if *historyDir == "" {
		*historyDir, _ = prompts.DefaultHistoryRoot()
	}
	name := ""
	if len(pos) == 1 {
		name = templateFile(pos[0])
	}
	embedded := embeddedTemplates()
	versions := embeddedVersions()
	found := false
	for _, dir := range resolved {
		files, _ := fs.Glob(os.DirFS(dir), "*.tmpl")
		for _, f := range files {
			if name != "" && f != name {
				continue
			}
			found = true
			if err := diffOverride(stdout, dir, f, slices.Contains(embedded, f), versions[f], *historyDir); err != nil {
				fmt.Fprintf(stderr, "orch prompts diff: %v\n", err)
				return 1
			}
		}
	}
	if !found {
		what := "no override templates"
		if name != "" {
			what = "no override of " + name
		}
		if len(resolved) == 0 {
			fmt.Fprintf(stdout, "%s: no prompt dirs (pass --prompts-dir, or set $%s)\n", what, promptsDirEnv)
		} else {
			fmt.Fprintf(stdout, "%s in %s\n", what, strings.Join(resolved, ", "))
		}
	}
	return 0
}

// diffOverride writes the diff of dir/file against its embedded default, and
// what changed upstream since the version its header is based on.
func diffOverride(w io.Writer, dir, file string, hasDefault bool, embeddedVersion, historyDir string) error {
	path := filepath.Join(dir, file)
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !hasDefault {
		fmt.Fprintf(w, "%s: no embedded default (a template of its own)\n", path)
		return nil
	}
	def, err := fs.ReadFile(defaults.FS, file)
	if err != nil {
		return err
	}
	h, body, hasHeader := parseExportHeader(content)
	if string(body) == string(def) {
		fmt.Fprintf(w, "%s: same as the embedded default\n", path)
	} else {
		writeUnifiedDiff(w, "embedded/"+file, path, string(def), string(body))
	}
	short := prompts.ShortVersion(embeddedVersion)
	switch {
	case !hasHeader:
		fmt.Fprintf(w, "%s: no export header, so whether the embedded default changed since it was copied is unknown\n", path)
	case h.BasedOn == "" || strings.HasPrefix(embeddedVersion, h.BasedOn):
		fmt.Fprintf(w, "%s: based on the current embedded version %s\n", path, short)
	default:
		fmt.Fprintf(w, "%s: embedded changed since you exported (based-on %s, now %s)\n", path, h.BasedOn, short)
		entry, err := prompts.ReadHistory(historyDir, h.BasedOn)
		if err != nil {
			if errors.Is(err, prompts.ErrHistoryNotFound) {
				fmt.Fprintf(w, "  version %s is not in the prompt history %s, so the upstream changes cannot be shown\n", h.BasedOn, historyDir)
				return nil
			}
			fmt.Fprintf(w, "  the upstream changes cannot be shown: %v\n", err)
			return nil
		}
		// The based-on version covers every template file it could reach
		// (escalation.tmpl, say): show each one that changed.
		fmt.Fprintf(w, "  upstream changes since %s you have not taken:\n", h.BasedOn)
		for _, f := range entry.Files {
			old, _ := entry.Text(f.Template)
			cur, err := fs.ReadFile(defaults.FS, f.Template)
			if err != nil {
				fmt.Fprintf(w, "  %s: no longer embedded\n", f.Template)
				continue
			}
			if string(old) != string(cur) {
				writeUnifiedDiff(w, "embedded@"+h.BasedOn+"/"+f.Template, "embedded/"+f.Template, string(old), string(cur))
			}
		}
	}
	return nil
}

// diffContext is the number of unchanged lines a hunk shows around a change.
const diffContext = 3

// writeUnifiedDiff writes a unified diff of a and b, labelled from and to.
// It writes nothing when they are equal.
func writeUnifiedDiff(w io.Writer, from, to, a, b string) {
	al, bl := splitLines(a), splitLines(b)
	ops := diffLines(al, bl)
	if !slices.ContainsFunc(ops, func(o diffOp) bool { return o.kind != ' ' }) {
		return
	}
	fmt.Fprintf(w, "--- %s\n+++ %s\n", from, to)
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		// A hunk: the change at i, diffContext lines either side, merged
		// with the next change when the context between them overlaps.
		start := max(i-diffContext, 0)
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			next := end
			for next < len(ops) && ops[next].kind == ' ' {
				next++
			}
			if next == len(ops) || next-end > 2*diffContext {
				end = min(end+diffContext, len(ops))
				break
			}
			end = next
		}
		aStart, bStart := ops[start].a, ops[start].b
		var aN, bN int
		for _, o := range ops[start:end] {
			if o.kind != '+' {
				aN++
			}
			if o.kind != '-' {
				bN++
			}
		}
		fmt.Fprintf(w, "@@ -%s +%s @@\n", hunkRange(aStart, aN), hunkRange(bStart, bN))
		for _, o := range ops[start:end] {
			line := o.text
			nl := strings.HasSuffix(line, "\n")
			fmt.Fprintf(w, "%c%s", o.kind, line)
			if !nl {
				fmt.Fprint(w, "\n\\ No newline at end of file\n")
			}
		}
		i = end
	}
}

// hunkRange is a hunk header's start,count; start is 1-based, and the line
// before the hunk when it is empty.
func hunkRange(start, n int) string {
	if n == 0 {
		return fmt.Sprintf("%d,0", start)
	}
	if n == 1 {
		return fmt.Sprintf("%d", start+1)
	}
	return fmt.Sprintf("%d,%d", start+1, n)
}

// diffOp is one line of a diff: kind ' ', '-' or '+', and the 0-based index
// of the line in a and in b it sits at.
type diffOp struct {
	kind byte
	text string
	a, b int
}

// diffLines is a minimal line diff of a and b by longest common subsequence.
// Templates are a few hundred lines, so the quadratic table is small.
func diffLines(a, b []string) []diffOp {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			ops = append(ops, diffOp{' ', a[i], i, j})
			i++
			j++
		case j < m && (i == n || lcs[i][j+1] > lcs[i+1][j]):
			ops = append(ops, diffOp{'+', b[j], i, j})
			j++
		default:
			ops = append(ops, diffOp{'-', a[i], i, j})
			i++
		}
	}
	return ops
}

// splitLines splits s into lines, each keeping its "\n".
func splitLines(s string) []string {
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
