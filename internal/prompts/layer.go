package prompts

import (
	"io/fs"
	"os"
	"path/filepath"

	defaults "github.com/slimslenderslacks/work/prompts"
)

// partialsGlob matches the partials of a layer: extra {{define}} blocks parsed
// after every layer's top-level templates, so they reach every template
// (docs/proposals/agent-extensibility.md X.1, X.2).
const partialsGlob = "partials/*.tmpl"

// ConfigFile is the optional settings file of a prompt directory: per-kind
// reload policy and contract-lint severity (see [Config]).
const ConfigFile = "prompts.yaml"

// Layer is one source of template files: the embedded defaults, or a host
// prompt directory laid out like the top-level prompts/ package.
type Layer struct {
	// Name labels the layer in logs and errors: "embedded", or the directory.
	Name string
	// Dir is the host directory the layer reads; empty for the embedded layer.
	Dir    string
	fsys   fs.FS
	source func(file string) string
	// git detects the git work tree holding Dir; nil for the embedded layer.
	git *gitTree
}

// EmbeddedLayer is the shipped defaults, defaults.FS. Its templates' source is
// embedded@<OrchVersion>.
func EmbeddedLayer() Layer {
	return Layer{
		Name:   "embedded",
		fsys:   defaults.FS,
		source: func(string) string { return "embedded@" + OrchVersion },
	}
}

// DirLayer reads templates from the host directory dir. A template's source
// is its path, <dir>/<file>, followed by " git:<commit>" and "+dirty" when dir
// is in a git work tree (docs/proposals/agent-extensibility.md X.4). A missing
// directory is an empty layer.
func DirLayer(dir string) Layer {
	g := &gitTree{dir: dir}
	return Layer{
		Name: dir,
		Dir:  dir,
		fsys: os.DirFS(dir),
		source: func(file string) string {
			return filepath.Join(dir, filepath.FromSlash(file)) + g.source(file)
		},
		git: g,
	}
}

// state is the part of the stat key that is not a template file: the git
// state of a directory layer, so a commit or checkout that leaves the files
// alone still refreshes their sources.
func (l Layer) state() string {
	if l.git == nil {
		return ""
	}
	return l.git.state()
}
