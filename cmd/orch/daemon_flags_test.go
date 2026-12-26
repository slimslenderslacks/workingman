package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestHarnessesFilePath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		flag string
		env  map[string]string
		want string
	}{
		{"/etc/h.yaml", map[string]string{"HOME": "/home/u"}, "/etc/h.yaml"},
		{"", map[string]string{"HOME": "/home/u"}, filepath.Join("/home/u", ".config", "workingman", "harnesses.yaml")},
		{"", map[string]string{"HOME": "/home/u", "XDG_CONFIG_HOME": "/xdg"}, filepath.Join("/xdg", "workingman", "harnesses.yaml")},
	} {
		if got, err := harnessesFilePath(tc.flag, env(tc.env)); err != nil || got != tc.want {
			t.Errorf("harnessesFilePath(%q, %v) = %q, %v; want %q", tc.flag, tc.env, got, err, tc.want)
		}
	}
	o, err := parseDaemonFlags([]string{"--root", "/r", "--harnesses-file", "/x/h.yaml"}, io.Discard)
	if err != nil || o.harnessesFile != "/x/h.yaml" {
		t.Errorf("--harnesses-file: %+v, %v", o, err)
	}
}

func TestAgentsDirPath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		flag string
		env  map[string]string
		want string
	}{
		{"/etc/agents", map[string]string{"HOME": "/home/u"}, "/etc/agents"},
		{"", map[string]string{"HOME": "/home/u"}, filepath.Join("/home/u", ".config", "workingman", "agents")},
		{"", map[string]string{"HOME": "/home/u", "XDG_CONFIG_HOME": "/xdg"}, filepath.Join("/xdg", "workingman", "agents")},
	} {
		if got, err := agentsDirPath(tc.flag, env(tc.env)); err != nil || got != tc.want {
			t.Errorf("agentsDirPath(%q, %v) = %q, %v; want %q", tc.flag, tc.env, got, err, tc.want)
		}
	}
	o, err := parseDaemonFlags([]string{"--root", "/r", "--agents-dir", "/x/agents"}, io.Discard)
	if err != nil || o.agentsDir != "/x/agents" {
		t.Errorf("--agents-dir: %+v, %v", o, err)
	}
}

// --prompts-dir is repeatable and keeps its order; --prompts-strict defaults
// off.
func TestPromptsFlags(t *testing.T) {
	o, err := parseDaemonFlags([]string{"--root", "/r", "--prompts-dir", "/a", "--prompts-dir", "/b"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.promptsDirs) != 2 || o.promptsDirs[0] != "/a" || o.promptsDirs[1] != "/b" || o.promptsStrict {
		t.Errorf("flags = %v strict=%v", o.promptsDirs, o.promptsStrict)
	}
	o, err = parseDaemonFlags([]string{"--root", "/r", "--prompts-strict"}, io.Discard)
	if err != nil || !o.promptsStrict || len(o.promptsDirs) != 0 {
		t.Errorf("--prompts-strict: %+v, %v", o, err)
	}
	cfg, err := o.promptsConfig(func(string) string { return "" })
	if err != nil || !cfg.Strict {
		t.Errorf("promptsConfig = %+v, %v", cfg, err)
	}
}

// The flags come first, then $WORKINGMAN_PROMPTS_DIR's entries in order,
// absolute and each once; with neither, the default dir when it exists.
func TestPromptsDirsMerging(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	exists := func(dirs ...string) func(string) bool {
		return func(p string) bool {
			for _, d := range dirs {
				if d == p {
					return true
				}
			}
			return false
		}
	}
	home := map[string]string{"HOME": "/home/u"}
	def := filepath.Join("/home/u", ".config", "workingman", "prompts")
	for _, tc := range []struct {
		name  string
		flags []string
		env   map[string]string
		isDir func(string) bool
		want  []string
	}{
		{"none, no default", nil, home, exists(), nil},
		{"none, default exists", nil, home, exists(def), []string{def}},
		{"xdg default", nil, map[string]string{"HOME": "/home/u", "XDG_CONFIG_HOME": "/xdg"}, exists(filepath.Join("/xdg", "workingman", "prompts")), []string{filepath.Join("/xdg", "workingman", "prompts")}},
		{"flags in order, default not added", []string{"/a", "/b"}, home, exists(def), []string{"/a", "/b"}},
		{"env colon-separated", nil, map[string]string{"HOME": "/home/u", "WORKINGMAN_PROMPTS_DIR": "/e1:/e2"}, exists(def), []string{"/e1", "/e2"}},
		{"flags before env, deduped, empties skipped", []string{"/a", "/e2"}, map[string]string{"HOME": "/home/u", "WORKINGMAN_PROMPTS_DIR": "/e1::/e2:/a:"}, exists(), []string{"/a", "/e2", "/e1"}},
		{"relative made absolute", []string{"prompts"}, home, exists(), []string{filepath.Join(cwd, "prompts")}},
		{"env tilde expanded", nil, map[string]string{"HOME": "/home/u", "WORKINGMAN_PROMPTS_DIR": "~/team-prompts"}, exists(), []string{filepath.Join("/home/u", "team-prompts")}},
	} {
		got, err := promptsDirs(tc.flags, env(tc.env), tc.isDir)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: promptsDirs = %v, want %v", tc.name, got, tc.want)
		}
	}
}
