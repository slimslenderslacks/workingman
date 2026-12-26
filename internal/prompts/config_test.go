package prompts

import (
	"strings"
	"testing"
)

// prompts.yaml settings merge across layers, the higher layer winning per
// key, and an edit to the file is picked up like a template edit.
func TestConfigMergeAndReload(t *testing.T) {
	s, dirs := newLayers(t, Options{},
		map[string]string{ConfigFile: "reload:\n  workingman: restart\nlint:\n  task:\n    .TaskPath: off\n"},
		map[string]string{ConfigFile: "reload:\n  workingman: notify\n  wolf: pin\nlint:\n  task:\n    \"*\": error\n  commit:\n    .TaskBranch: error\n"},
	)
	c := s.Config()
	if p, ok := c.ReloadPolicy("workingman"); !ok || p != ReloadRestart {
		t.Errorf("workingman policy = %q, %v", p, ok)
	}
	if p, ok := c.ReloadPolicy("wolf"); !ok || p != ReloadPin {
		t.Errorf("wolf policy = %q, %v", p, ok)
	}
	if _, ok := c.ReloadPolicy("task"); ok {
		t.Errorf("task has a policy nobody set")
	}
	for _, tc := range []struct {
		kind, field string
		want        Severity
	}{
		{"task", ".TaskPath", SeverityOff},
		{"task", ".Other", SeverityError},
		{"commit", ".TaskBranch", SeverityError},
		{"commit", ".TaskPath", SeverityWarn},
		{"planning", ".TasksDir", SeverityWarn},
	} {
		if got := c.Severity(tc.kind, tc.field); got != tc.want {
			t.Errorf("Severity(%s, %s) = %q, want %q", tc.kind, tc.field, got, tc.want)
		}
	}
	// The returned config is a copy.
	c.Reload["workingman"] = ReloadPin
	if p, _ := s.Config().ReloadPolicy("workingman"); p != ReloadRestart {
		t.Errorf("caller changed the store's config")
	}

	writeLater(t, dirs[0], ConfigFile, "reload:\n  workingman: pin\n", 1)
	if p, _ := s.Config().ReloadPolicy("workingman"); p != ReloadPin {
		t.Errorf("edit not picked up: %q", p)
	}
}

// A bad prompts.yaml is a bad set: the last good set (and config) stays.
func TestConfigInvalid(t *testing.T) {
	for _, bad := range []string{
		"reload:\n  workingman: sometimes\n",
		"lint:\n  task:\n    .TaskPath: loud\n",
		"relaod:\n  workingman: pin\n",
		"reload: [",
	} {
		t.Run(bad, func(t *testing.T) {
			var got []InvalidSet
			s, dirs := newLayers(t, Options{OnInvalid: func(ev InvalidSet) { got = append(got, ev) }},
				map[string]string{ConfigFile: "reload:\n  workingman: pin\n"})
			writeLater(t, dirs[0], ConfigFile, bad, 1)
			if p, _ := s.Config().ReloadPolicy("workingman"); p != ReloadPin {
				t.Errorf("lost the last good config: %q", p)
			}
			if len(got) != 1 || !strings.HasSuffix(got[0].File, ConfigFile) {
				t.Errorf("reports %+v", got)
			}
		})
	}
}

// An unknown kind is a warning (it may be a declared kind), an empty file is
// no settings.
func TestConfigUnknownKindAndEmpty(t *testing.T) {
	c, warnings, err := parseConfig([]byte("reload:\n  security-review: notify\n"))
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "security-review") {
		t.Errorf("unknown kind: %v %v", warnings, err)
	}
	if p, _ := c.ReloadPolicy("security-review"); p != ReloadNotify {
		t.Errorf("unknown kind's policy dropped")
	}
	if _, warnings, err := parseConfig(nil); err != nil || len(warnings) != 0 {
		t.Errorf("empty file: %v %v", warnings, err)
	}
	l := &logs{}
	newLayers(t, Options{Logf: l.logf}, map[string]string{ConfigFile: "lint:\n  security-review:\n    .X: off\n"})
	if l.count("prompt_set_warning") != 1 {
		t.Errorf("no unknown-kind warning in %v", l.lines)
	}
}
