package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
)

// prewarmSbx scripts `sbx template ls`, create and rm for PrewarmImage.
type prewarmSbx struct {
	templates  string
	failLs     bool
	failCreate bool
	mu         sync.Mutex
	cmds       [][]string
}

func (f *prewarmSbx) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, args)
	f.mu.Unlock()
	switch args[0] {
	case "template":
		if f.failLs {
			return []byte("sbx: daemon not running"), errors.New("exit status 1")
		}
		return []byte(f.templates), nil
	case "create":
		if _, err := os.Stat(args[len(args)-1]); err != nil {
			return []byte("no such workspace"), err
		}
		if f.failCreate {
			return []byte("PREPARE IMAGE: 403"), errors.New("exit status 1")
		}
	}
	return nil, nil
}

func (f *prewarmSbx) subcommands() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.cmds {
		s = append(s, c[0])
	}
	return strings.Join(s, ",")
}

// A cached image is left alone; a missing one is pulled with a throwaway
// sandbox (`--pull missing`) that is removed again; a failure is reported.
func TestPrewarmImage(t *testing.T) {
	const img = "slimslenderslacks/claude-code-acp:0.90.0"
	for _, tc := range []struct {
		name   string
		sbx    *prewarmSbx
		result string
		cmds   string
		err    string
	}{
		{"cached", &prewarmSbx{templates: "REPOSITORY                          TAG      IMAGE ID\nslimslenderslacks/claude-code-acp   0.90.0   abc\n"}, "cached", "template", ""},
		{"cached ref", &prewarmSbx{templates: "docker.io/slimslenderslacks/claude-code-acp:0.90.0\n"}, "cached", "template", ""},
		{"other tag", &prewarmSbx{templates: "slimslenderslacks/claude-code-acp   0.88.0   abc\n"}, "pulled", "template,rm,create,rm", ""},
		{"empty", &prewarmSbx{}, "pulled", "template,rm,create,rm", ""},
		{"create fails", &prewarmSbx{failCreate: true}, "", "template,rm,create,rm", "PREPARE IMAGE"},
		{"sbx down", &prewarmSbx{failLs: true}, "", "template", "daemon not running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.sbx
			r := &Runner{SbxPath: "/bin/sbx", Image: img, sbxRun: f.run}
			l := recordLifecycle(r)
			got, err := r.PrewarmImage(context.Background())
			if got != tc.result || (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("PrewarmImage = %q, %v; want %q, %q", got, err, tc.result, tc.err)
			}
			if s := f.subcommands(); s != tc.cmds {
				t.Errorf("sbx calls = %s, want %s", s, tc.cmds)
			}
			for _, c := range f.cmds {
				if c[0] == "create" {
					want := []string{"create", "claude", "--name", prewarmSandboxName(img), "-t", img, "--pull", "missing"}
					if strings.Join(c[:len(want)], " ") != strings.Join(want, " ") {
						t.Errorf("create = %v", c)
					}
				}
			}
			if l.with("kind=prewarm", "event=phase", "phase=template_check") == "" || l.with("kind=prewarm", "event=end") == "" {
				t.Errorf("no prewarm trace:\n%s", strings.Join(l.all(), "\n"))
			}
		})
	}
}

// No image, or Prewarm off, does nothing.
func TestPrewarmImagesOff(t *testing.T) {
	f := &prewarmSbx{}
	if got, err := (&Runner{sbxRun: f.run}).PrewarmImage(context.Background()); got != "" || err != nil {
		t.Errorf("no image: %q, %v", got, err)
	}
	(&Runner{Image: "img:1", sbxRun: f.run}).PrewarmImages(context.Background())
	if s := f.subcommands(); s != "" {
		t.Errorf("sbx ran: %s", s)
	}
}

func TestTemplateListed(t *testing.T) {
	for _, tc := range []struct {
		out, img string
		want     bool
	}{
		{"acp:1\n", "acp:1", true},
		{"acp   1   sha\n", "acp:1", true},
		{"acp   10   sha\n", "acp:1", false},
		{"acp-old:1\n", "acp:1", false},
		{"docker.io/library/ubuntu:latest\n", "ubuntu", true},
		{"registry.example:5000/team/acp:2\n", "registry.example:5000/team/acp:2", true},
		{"registry.example:5000/team/acp:2\n", "team/acp:2", false},
		{"", "acp:1", false},
	} {
		if got := templateListed(tc.out, tc.img); got != tc.want {
			t.Errorf("templateListed(%q, %q) = %v, want %v", tc.out, tc.img, got, tc.want)
		}
	}
}
