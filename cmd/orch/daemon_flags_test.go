package main

import (
	"io"
	"path/filepath"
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
