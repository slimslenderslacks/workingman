package postoffice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Interactive (ix-) sandboxes as post-office recipients and callers
// (docs/explanation/schedulable-sandboxes.md §4.2, §4.3).
const (
	// InteractivePrefix starts every concierge sandbox name (the daemon's
	// conciergeSandboxPrefix). Such a name is also its post-office
	// recipient.
	InteractivePrefix = "ix-"
	// AgentInteractive is the Sender.Agent of an ix- caller. It is not
	// "concierge": that is the concierge's own agent.Kind.
	AgentInteractive = "interactive"
	// InteractiveKindConcierge is the registry kind of an ix- sandbox
	// (daemon.InteractiveKindConcierge).
	InteractiveKindConcierge = "concierge"
	// MaxInteractiveName is the longest sandbox name (sbx.MaxNameLen).
	MaxInteractiveName = 63
)

// InteractiveRecord is the part of one daemon interactive-session record
// post-office reads (daemon.InteractiveSession). Other fields are ignored.
type InteractiveRecord struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Sandbox     string `json:"sandbox"`
	Schedulable bool   `json:"schedulable,omitempty"`
}

// InteractiveRegistryPath is the daemon's persisted interactive-session
// registry for a sessions root: <sessions-root>/../state/interactive-sessions.json.
// It must match the path the daemon writes (Daemon.interactiveReg).
func InteractiveRegistryPath(sessionsRoot string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(sessionsRoot)), "state", "interactive-sessions.json")
}

// ReadInteractiveRegistry reads the daemon's interactive-session registry
// at path. A missing file is an empty registry.
func ReadInteractiveRegistry(path string) ([]InteractiveRecord, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f struct {
		Sessions []InteractiveRecord `json:"sessions"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("postoffice: %s: %w", path, err)
	}
	return f.Sessions, nil
}

// FindInteractive returns the concierge (ix-) record for sandbox, if the
// registry at path has one.
func FindInteractive(path, sandbox string) (InteractiveRecord, bool, error) {
	recs, err := ReadInteractiveRegistry(path)
	if err != nil {
		return InteractiveRecord{}, false, err
	}
	for _, r := range recs {
		if r.Sandbox == sandbox && r.Kind == InteractiveKindConcierge {
			return r, true, nil
		}
	}
	return InteractiveRecord{}, false, nil
}

// IsInteractiveRecipient reports whether a normalised recipient names an
// ix- sandbox.
func IsInteractiveRecipient(r string) bool { return strings.HasPrefix(r, InteractivePrefix) }

// ValidInteractiveName checks an ix- sandbox name: the prefix, then
// [a-z0-9-], at most MaxInteractiveName characters in all.
func ValidInteractiveName(name string) error {
	rest, ok := strings.CutPrefix(name, InteractivePrefix)
	switch {
	case !ok:
		return fmt.Errorf("%q does not start with %s", name, InteractivePrefix)
	case rest == "":
		return fmt.Errorf("%q has no name after %s", name, InteractivePrefix)
	case len(name) > MaxInteractiveName:
		return fmt.Errorf("%q is longer than %d characters", name, MaxInteractiveName)
	}
	for _, c := range rest {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return fmt.Errorf("%q may contain only a-z, 0-9 and -", name)
		}
	}
	return nil
}
