package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/slimslenderslacks/work/internal/prompts"
)

// output is the generated file, relative to the module root.
const output = "docs/reference/prompt-data.md"

// regenerate is the command the header and the staleness test name.
const regenerate = "go generate ./internal/prompts"

// field is one struct field and its comment.
type field struct {
	Name string
	Type string
	Doc  string // the field's doc and line comments, one paragraph per blank line
}

// source is what promptdoc reads from internal/prompts' Go files.
type source struct {
	types map[string][]field // struct types by name
	docs  map[string]string  // doc comments of types, vars and consts by name
}

func main() {
	out := flag.String("o", "", "output file, or - for stdout (default <module root>/"+output+")")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "promptdoc:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	root, err := moduleRoot()
	if err != nil {
		return err
	}
	src, err := parseSource(filepath.Join(root, "internal", "prompts"))
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	render(&buf, src)
	if out == "-" {
		_, err = os.Stdout.Write(buf.Bytes())
		return err
	}
	if out == "" {
		out = filepath.Join(root, output)
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}

// moduleRoot is the nearest directory at or above the working directory that
// holds a go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod at or above the working directory")
		}
		dir = parent
	}
}

// parseSource reads the struct types and doc comments of the package in dir.
func parseSource(dir string) (*source, error) {
	fset := token.NewFileSet()
	notTest := func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }
	pkgs, err := parser.ParseDir(fset, dir, notTest, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	pkg := pkgs["prompts"]
	if pkg == nil {
		return nil, fmt.Errorf("no package prompts in %s", dir)
	}
	src := &source{types: map[string][]field{}, docs: map[string]string{}}
	// Walk the files in name order so the output does not depend on map order.
	names := make([]string, 0, len(pkg.Files))
	for name := range pkg.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, decl := range pkg.Files[name].Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					src.docs[spec.Name.Name] = docText(gd.Doc, spec.Doc)
					st, ok := spec.Type.(*ast.StructType)
					if !ok {
						continue
					}
					src.types[spec.Name.Name] = structFields(fset, st)
				case *ast.ValueSpec:
					for _, n := range spec.Names {
						src.docs[n.Name] = docText(gd.Doc, spec.Doc)
					}
				}
			}
		}
	}
	if src.types["Data"] == nil {
		return nil, fmt.Errorf("no struct Data in %s", dir)
	}
	return src, nil
}

// structFields lists st's exported fields. A field with no comment of its own
// that directly follows one with a doc comment, with no blank line between,
// shares that comment ("Touches and Areas, for the TaskAgent, ..."), so it
// points there.
func structFields(fset *token.FileSet, st *ast.StructType) []field {
	var out []field
	var head string // the field whose doc comment covers this run of lines
	prevEnd := -1
	for _, f := range st.Fields.List {
		doc := docText(f.Doc, f.Comment)
		start := fset.Position(f.Pos()).Line
		switch {
		case f.Doc != nil:
			head = ""
		case doc == "" && head != "" && start == prevEnd+1:
			doc = "See `." + head + "`."
		default:
			head = ""
		}
		prevEnd = fset.Position(f.End()).Line
		for _, n := range f.Names {
			if !n.IsExported() {
				continue
			}
			if f.Doc != nil && head == "" {
				head = n.Name
			}
			out = append(out, field{Name: n.Name, Type: types.ExprString(f.Type), Doc: doc})
		}
	}
	return out
}

// docText joins comment groups' text into paragraphs, each on one line.
func docText(groups ...*ast.CommentGroup) string {
	var paras []string
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, p := range strings.Split(strings.TrimSpace(g.Text()), "\n\n") {
			if p = strings.Join(strings.Fields(p), " "); p != "" {
				paras = append(paras, p)
			}
		}
	}
	return strings.Join(paras, "\n\n")
}

// nestedTypes lists the package's struct types that the fields of name use,
// directly or through them, in first-use order.
func (s *source) nestedTypes(name string) []string {
	var out []string
	seen := map[string]bool{name: true}
	var visit func(string)
	visit = func(t string) {
		for _, f := range s.types[t] {
			base := strings.TrimLeft(f.Type, "[]*")
			if _, ok := s.types[base]; !ok || seen[base] {
				continue
			}
			seen[base] = true
			out = append(out, base)
			visit(base)
		}
	}
	visit(name)
	return out
}

func render(w io.Writer, s *source) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format, args...) }
	p("<!-- Code generated by internal/tools/promptdoc; DO NOT EDIT. -->\n\n")
	p("# Prompt template data\n\n")
	p("The data contract of the prompt templates in `prompts/` and of any override\n")
	p("of them (docs/proposals/agent-extensibility.md X.5): the fields of\n")
	p("`prompts.Data`, the helpers a template can call, and the `{{block}}` hooks a\n")
	p("partial can define. An override can read any field and call any helper; it\n")
	p("cannot add helpers. What each agent is asked to do is in\n")
	p("[agents.md](agents.md).\n\n")
	p("Generated from the comments in `internal/prompts` by\n")
	p("`internal/tools/promptdoc`. Do not edit by hand: change the comments and run\n")
	p("`%s`. `TestPromptDataUpToDate` fails if this file is out of date.\n\n", regenerate)

	p("## Data version\n\n")
	p("`prompts.DataVersion` is **%d**.\n\n", prompts.DataVersion)
	if d := s.docs["DataVersion"]; d != "" {
		p("%s\n\n", prose(d))
	}

	p("## Data\n\n")
	if d := s.docs["Data"]; d != "" {
		p("%s\n\n", prose(d))
	}
	p("**Read by** lists the kinds whose default template reads the field, directly\n")
	p("or through a template it calls (`prompts.DataFields`). An override may read\n")
	p("any field; one the daemon does not fill for that kind is its zero value.\n\n")
	readers := map[string][]string{}
	for _, k := range prompts.Kinds() {
		for _, f := range prompts.DataFields(k) {
			readers[f] = append(readers[f], "`"+k.String()+"`")
		}
	}
	p("| Field | Type | Read by | Description |\n|---|---|---|---|\n")
	for _, f := range s.types["Data"] {
		by := "—"
		if r := readers[f.Name]; len(r) > 0 {
			by = strings.Join(r, ", ")
		}
		p("| `.%s` | `%s` | %s | %s |\n", f.Name, f.Type, by, cell(f.Doc))
	}
	p("\n")

	nested := s.nestedTypes("Data")
	if len(nested) > 0 {
		p("## Types used by Data\n\n")
		for _, t := range nested {
			p("### %s\n\n", t)
			if d := s.docs[t]; d != "" {
				p("%s\n\n", prose(d))
			}
			fieldTable(p, s.types[t])
		}
	}

	p("## Helpers\n\n")
	p("| Helper | Signature |\n|---|---|\n")
	for _, h := range prompts.Helpers() {
		p("| `%s` | `%s` |\n", h.Name, h.Signature)
	}
	p("\n")
	if d := s.docs["tmplFuncs"]; d != "" {
		p("%s\n\n", prose(strings.TrimPrefix(d, "tmplFuncs are the helpers available to every template.\n\n")))
	}

	p("## Hook blocks\n\n")
	if d := s.docs["HookName"]; d != "" {
		p("%s\n\n", prose(d))
	}
	p("| Kind | Hook | Template |\n|---|---|---|\n")
	for _, k := range prompts.HookKinds() {
		p("| `%s` | `%s` | `prompts/%s.tmpl` |\n", k, prompts.HookName(k), k)
	}
	p("\n")

	p("## Required fields\n\n")
	p("The contract lint warns (`prompt_contract_warning`) when a kind's template\n")
	p("cannot reach one of its required fields; `prompts.yaml` can make the warning\n")
	p("an error or silence it.\n\n")
	p("| Kind | Required fields |\n|---|---|\n")
	for _, k := range prompts.Kinds() {
		if req := prompts.RequiredFields(k); len(req) > 0 {
			p("| `%s` | `%s` |\n", k, strings.Join(req, "`, `"))
		}
	}
	p("\n")

	p("## Schedulable prompt data\n\n")
	p("`prompts/schedulable.tmpl` is not a kind's instructions and is rendered with\n")
	p("its own data, `prompts.SchedulableData`.\n\n")
	if d := s.docs["SchedulableData"]; d != "" {
		p("%s\n\n", prose(d))
	}
	fieldTable(p, s.types["SchedulableData"])
}

func fieldTable(p func(string, ...any), fields []field) {
	p("| Field | Type | Description |\n|---|---|---|\n")
	for _, f := range fields {
		p("| `.%s` | `%s` | %s |\n", f.Name, f.Type, cell(f.Doc))
	}
	p("\n")
}

// prose makes comment text safe for markdown: a placeholder like <task> is
// not an HTML tag.
func prose(s string) string {
	return strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(s)
}

// cell makes comment text safe for one markdown table cell.
func cell(s string) string {
	if s == "" {
		return "—"
	}
	s = strings.ReplaceAll(prose(s), "|", `\|`)
	return strings.ReplaceAll(s, "\n\n", "<br><br>")
}
