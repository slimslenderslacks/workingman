package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// HistoryManifest is the manifest file of one stored version.
const HistoryManifest = "manifest.json"

// historyFilesDir holds a stored version's template files, by template path.
const historyFilesDir = "files"

// DefaultHistoryRoot is the prompt history directory the daemon stores
// versions under, ~/.workingman/prompt-history.
func DefaultHistoryRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".workingman", "prompt-history"), nil
}

// History is the prompt history store (docs/proposals/agent-extensibility.md
// X.4): each template_version's sources stored once under
// <Root>/<version>/, a manifest plus the files, content-addressed by the
// version, written atomically and never rewritten. Every version is kept.
// A History is safe for concurrent use.
type History struct {
	root string

	mu sync.Mutex
	// seen holds the versions known to be stored, so a render of a version
	// already recorded costs no disk access.
	seen map[string]bool
}

// NewHistory is the prompt history stored under root.
func NewHistory(root string) *History {
	return &History{root: root, seen: map[string]bool{}}
}

// Root is the directory the history stores versions under.
func (h *History) Root() string { return h.root }

// HistoryEntry is one stored version.
type HistoryEntry struct {
	// Version is the full template_version.
	Version string `json:"version"`
	// Kind is the kind whose template the version is of.
	Kind string `json:"kind"`
	// OrchVersion is the orch version that stored it.
	OrchVersion string `json:"orch_version,omitempty"`
	// StoredAt is when the version was first stored.
	StoredAt time.Time `json:"stored_at"`
	// Files are the version's templates, sorted as the version hashes them.
	Files []HistoryFile `json:"files"`
}

// HistoryFile is one template of a stored version.
type HistoryFile struct {
	// Template is the file, e.g. "task.tmpl" or "partials/house-style.tmpl".
	Template string `json:"template"`
	// Source is where it came from: embedded@<orch version>, or <dir>/<file>
	// with its git suffix.
	Source string `json:"source"`
	// SHA256 is the sha256 (hex) of Content.
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
	// Content is the template text; it is stored beside the manifest, not
	// in it.
	Content []byte `json:"-"`
}

// historyFile is one reachable template of a render, as the history stores
// it.
type historyFile struct {
	name    string
	source  string
	content []byte
}

// Record stores r's version unless it is stored already; stored reports
// whether this call wrote it. A render without sources (one not made by a
// [Store]) is not recorded.
func (h *History) Record(r Rendered) (stored bool, err error) {
	if r.TemplateVersion == "" || len(r.files) == 0 {
		return false, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen[r.TemplateVersion] {
		return false, nil
	}
	if err := checkTestHistory(h.root); err != nil {
		return false, err
	}
	entry := HistoryEntry{
		Version:     r.TemplateVersion,
		Kind:        r.Kind.String(),
		OrchVersion: OrchVersion,
		StoredAt:    time.Now().UTC(),
	}
	for _, f := range r.files {
		entry.Files = append(entry.Files, newHistoryFile(f.name, f.source, f.content))
	}
	stored, err = h.write(entry)
	if err != nil {
		return false, err
	}
	h.seen[r.TemplateVersion] = true
	return stored, nil
}

func newHistoryFile(name, source string, content []byte) HistoryFile {
	sum := sha256.Sum256(content)
	return HistoryFile{Template: name, Source: source, SHA256: hex.EncodeToString(sum[:]), Size: len(content), Content: content}
}

// write stores entry under its version: into a temp dir beside it, renamed
// into place, so a reader never sees a partial version. A version already
// stored, by this or another process, is left as it is.
func (h *History) write(entry HistoryEntry) (bool, error) {
	if v := historyVersion(entry.Files); v != entry.Version {
		return false, fmt.Errorf("prompts: history: sources hash to %s, not version %s", ShortVersion(v), ShortVersion(entry.Version))
	}
	if !validVersion(entry.Version) {
		return false, fmt.Errorf("prompts: history: bad version %q", entry.Version)
	}
	final := filepath.Join(h.root, entry.Version)
	if _, err := os.Stat(filepath.Join(final, HistoryManifest)); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(h.root, 0o755); err != nil {
		return false, fmt.Errorf("prompts: history: %w", err)
	}
	tmp, err := os.MkdirTemp(h.root, ".tmp-"+ShortVersion(entry.Version)+"-")
	if err != nil {
		return false, fmt.Errorf("prompts: history: %w", err)
	}
	defer os.RemoveAll(tmp)
	for _, f := range entry.Files {
		p, err := historyFilePath(tmp, f.Template)
		if err != nil {
			return false, err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return false, fmt.Errorf("prompts: history: %w", err)
		}
		if err := writeSynced(p, f.Content); err != nil {
			return false, fmt.Errorf("prompts: history: %w", err)
		}
	}
	manifest, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return false, fmt.Errorf("prompts: history: %w", err)
	}
	if err := writeSynced(filepath.Join(tmp, HistoryManifest), append(manifest, '\n')); err != nil {
		return false, fmt.Errorf("prompts: history: %w", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		// Another writer got there first: the version is stored, and since
		// it is content-addressed, with the same files.
		if _, serr := os.Stat(filepath.Join(final, HistoryManifest)); serr == nil {
			return false, nil
		}
		return false, fmt.Errorf("prompts: history: %w", err)
	}
	return true, nil
}

func writeSynced(p string, b []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// historyFilePath is where template is stored under dir, refusing a path
// that would leave it.
func historyFilePath(dir, template string) (string, error) {
	clean := path.Clean(template)
	if template == "" || clean != template || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("prompts: history: bad template path %q", template)
	}
	return filepath.Join(dir, historyFilesDir, filepath.FromSlash(clean)), nil
}

// historyVersion is the template_version of files, hashed as
// [reachableVersion] hashes them.
func historyVersion(files []HistoryFile) string {
	list := append([]HistoryFile(nil), files...)
	sort.Slice(list, func(i, j int) bool {
		if list[i].Template != list[j].Template {
			return list[i].Template < list[j].Template
		}
		return list[i].SHA256 < list[j].SHA256
	})
	h := sha256.New()
	for _, f := range list {
		fmt.Fprintf(h, "%s\x00%d\x00", f.Template, len(f.Content))
		h.Write(f.Content)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// validVersion is whether v is a full or short version: lower-case hex.
func validVersion(v string) bool {
	if v == "" || len(v) > sha256.Size*2 {
		return false
	}
	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ErrHistoryNotFound is returned by [ReadHistory] when no stored version
// matches.
var ErrHistoryNotFound = errors.New("prompts: version not in the prompt history")

// ReadHistory reads the stored version named by version, the full
// template_version or a unique prefix of it such as the short form, from the
// history under root, and checks its files still hash to it.
func ReadHistory(root, version string) (HistoryEntry, error) {
	version = strings.ToLower(strings.TrimSpace(version))
	if !validVersion(version) {
		return HistoryEntry{}, fmt.Errorf("prompts: history: bad version %q", version)
	}
	full, err := resolveHistoryVersion(root, version)
	if err != nil {
		return HistoryEntry{}, err
	}
	dir := filepath.Join(root, full)
	b, err := os.ReadFile(filepath.Join(dir, HistoryManifest))
	if err != nil {
		return HistoryEntry{}, fmt.Errorf("prompts: history: %w", err)
	}
	var entry HistoryEntry
	if err := json.Unmarshal(b, &entry); err != nil {
		return HistoryEntry{}, fmt.Errorf("prompts: history: %s: %w", ShortVersion(full), err)
	}
	if entry.Version != full {
		return HistoryEntry{}, fmt.Errorf("prompts: history: %s: manifest names version %s", ShortVersion(full), ShortVersion(entry.Version))
	}
	for i, f := range entry.Files {
		p, err := historyFilePath(dir, f.Template)
		if err != nil {
			return HistoryEntry{}, err
		}
		content, err := os.ReadFile(p)
		if err != nil {
			return HistoryEntry{}, fmt.Errorf("prompts: history: %w", err)
		}
		sum := sha256.Sum256(content)
		if hex.EncodeToString(sum[:]) != f.SHA256 {
			return HistoryEntry{}, fmt.Errorf("prompts: history: %s: %s does not match its sha256", ShortVersion(full), f.Template)
		}
		entry.Files[i].Content = content
	}
	if v := historyVersion(entry.Files); v != full {
		return HistoryEntry{}, fmt.Errorf("prompts: history: %s: files hash to %s", ShortVersion(full), ShortVersion(v))
	}
	return entry, nil
}

// resolveHistoryVersion is the stored full version that prefix names.
func resolveHistoryVersion(root, prefix string) (string, error) {
	if len(prefix) == sha256.Size*2 {
		if _, err := os.Stat(filepath.Join(root, prefix, HistoryManifest)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", fmt.Errorf("%w: %s", ErrHistoryNotFound, ShortVersion(prefix))
			}
			return "", fmt.Errorf("prompts: history: %w", err)
		}
		return prefix, nil
	}
	versions, err := ListHistory(root)
	if err != nil {
		return "", err
	}
	var match []string
	for _, v := range versions {
		if strings.HasPrefix(v, prefix) {
			match = append(match, v)
		}
	}
	switch len(match) {
	case 0:
		return "", fmt.Errorf("%w: %s", ErrHistoryNotFound, prefix)
	case 1:
		return match[0], nil
	default:
		return "", fmt.Errorf("prompts: history: version %s is ambiguous (%d stored versions match)", prefix, len(match))
	}
}

// ListHistory lists the full versions stored under root, sorted. A missing
// root is an empty history.
func ListHistory(root string) ([]string, error) {
	des, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("prompts: history: %w", err)
	}
	var out []string
	for _, de := range des {
		name := de.Name()
		if !de.IsDir() || len(name) != sha256.Size*2 || !validVersion(name) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, name, HistoryManifest)); err == nil {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Text is the stored template named template, or false.
func (e HistoryEntry) Text(template string) ([]byte, bool) {
	for _, f := range e.Files {
		if f.Template == template {
			return bytes.Clone(f.Content), true
		}
	}
	return nil, false
}

// checkTestHistory refuses, under go test, a history root outside the temp
// dir, so no test writes to the real ~/.workingman/prompt-history.
func checkTestHistory(root string) error {
	if !testing.Testing() {
		return nil
	}
	within := func(dir, tmp string) bool {
		return dir == tmp || strings.HasPrefix(dir, tmp+string(filepath.Separator))
	}
	abs, _ := filepath.Abs(root)
	tmp, _ := filepath.Abs(os.TempDir())
	if within(filepath.Clean(abs), filepath.Clean(tmp)) || within(realPath(root), realPath(os.TempDir())) {
		return nil
	}
	return fmt.Errorf("prompts: test recorded prompt history under %s, outside the temp dir %s", root, tmp)
}
