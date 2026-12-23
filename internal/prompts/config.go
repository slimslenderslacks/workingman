package prompts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"

	"gopkg.in/yaml.v3"
)

// ReloadPolicy is what the daemon does when a live session's rendered prompt
// changes (docs/proposals/agent-extensibility.md X.3). The store only parses
// and exposes it; acting on it is P.2's.
type ReloadPolicy string

const (
	ReloadNextLaunch ReloadPolicy = "next-launch"
	ReloadNotify     ReloadPolicy = "notify"
	ReloadRestart    ReloadPolicy = "restart"
	ReloadPin        ReloadPolicy = "pin"
)

func (p ReloadPolicy) valid() bool {
	switch p {
	case ReloadNextLaunch, ReloadNotify, ReloadRestart, ReloadPin:
		return true
	}
	return false
}

// Severity is how the contract lint reports an unreachable required field
// (docs/proposals/agent-extensibility.md X.5 step 3).
type Severity string

const (
	SeverityWarn  Severity = "warn"
	SeverityError Severity = "error"
	SeverityOff   Severity = "off"
)

func (s Severity) valid() bool {
	switch s {
	case SeverityWarn, SeverityError, SeverityOff:
		return true
	}
	return false
}

// Config is the merged prompts.yaml of every directory layer. A higher layer's
// setting wins per kind (reload) and per kind and field (lint):
//
//	reload:
//	  workingman: restart
//	  wolf: pin
//	lint:
//	  task:
//	    .TaskPath: error   # warn (the default), error or off
//	  commit:
//	    "*": off           # every required field of the kind
type Config struct {
	// Reload is the reload policy override by kind name.
	Reload map[string]ReloadPolicy `yaml:"reload"`
	// Lint is the contract-lint severity by kind name and field (".TaskPath",
	// or "*" for every required field of the kind).
	Lint map[string]map[string]Severity `yaml:"lint"`
}

// ReloadPolicy is the configured policy for kind; ok is false when no layer
// sets one (the kind's default applies).
func (c Config) ReloadPolicy(kind string) (p ReloadPolicy, ok bool) {
	p, ok = c.Reload[kind]
	return p, ok
}

// Severity is the contract-lint severity for field (".TaskPath") of kind:
// the field's own setting, else the kind's "*", else warn.
func (c Config) Severity(kind, field string) Severity {
	if s, ok := c.Lint[kind][field]; ok {
		return s
	}
	if s, ok := c.Lint[kind]["*"]; ok {
		return s
	}
	return SeverityWarn
}

// parseConfig parses one prompts.yaml. Unknown keys, policies and severities
// are errors; an unknown kind is a warning, as it may be a declared kind the
// daemon does not know yet.
func parseConfig(content []byte) (Config, []string, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(content))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, nil, err
	}
	known := map[string]bool{}
	for _, k := range Kinds() {
		known[k.String()] = true
	}
	var warnings []string
	for _, kind := range sortedKeys(c.Reload) {
		if !c.Reload[kind].valid() {
			return Config{}, nil, fmt.Errorf("reload.%s: unknown policy %q (want next-launch, notify, restart or pin)", kind, c.Reload[kind])
		}
		if !known[kind] {
			warnings = append(warnings, fmt.Sprintf("reload.%s: unknown kind", kind))
		}
	}
	for _, kind := range sortedKeys(c.Lint) {
		for _, field := range sortedKeys(c.Lint[kind]) {
			if !c.Lint[kind][field].valid() {
				return Config{}, nil, fmt.Errorf("lint.%s.%s: unknown severity %q (want warn, error or off)", kind, field, c.Lint[kind][field])
			}
		}
		if !known[kind] {
			warnings = append(warnings, fmt.Sprintf("lint.%s: unknown kind", kind))
		}
	}
	return c, warnings, nil
}

// merge lays c under higher: higher's settings win.
func (c Config) merge(higher Config) Config {
	out := Config{Reload: map[string]ReloadPolicy{}, Lint: map[string]map[string]Severity{}}
	for _, from := range []Config{c, higher} {
		for k, p := range from.Reload {
			out.Reload[k] = p
		}
		for k, fields := range from.Lint {
			if out.Lint[k] == nil {
				out.Lint[k] = map[string]Severity{}
			}
			for f, s := range fields {
				out.Lint[k][f] = s
			}
		}
	}
	return out
}

// clone copies c so a caller cannot change the store's config.
func (c Config) clone() Config { return Config{}.merge(c) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
