package runner

import (
	"fmt"
	"path/filepath"
	"strings"
)

// checkPromptMounts refuses a sandbox whose workspaces would mount one of
// r.PromptDirs, or a directory holding one: a prompt is privilege, and no agent
// may be able to write its own or another agent's prompt
// (docs/proposals/agent-extensibility.md X.8).
func (r *Runner) checkPromptMounts(workspaces []string) error {
	for _, w := range workspaces {
		m := cleanMount(strings.TrimSuffix(w, ReadOnlySuffix))
		if m == "" {
			continue
		}
		for _, d := range r.PromptDirs {
			p := cleanMount(d)
			if p == "" {
				continue
			}
			if mountWithin(p, m) || mountWithin(m, p) {
				return fmt.Errorf("runner: sandbox mount %s overlaps prompt dir %s: prompt dirs are never mounted into a sandbox", w, d)
			}
		}
	}
	return nil
}

// cleanMount is p absolute and cleaned, with symlinks resolved when it exists.
func cleanMount(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return filepath.Clean(p)
}

// mountWithin reports whether p is dir or inside it.
func mountWithin(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
