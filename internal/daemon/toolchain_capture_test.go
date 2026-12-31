package daemon

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/toolchain"
)

type captureBuilder struct{}

func (captureBuilder) Ensure(context.Context, string, toolchain.Spec) (toolchain.Result, error) {
	return toolchain.Result{Ref: "reg/img:x"}, nil
}

type captureLister struct{ out string }

func (c captureLister) ProfileList(context.Context, string) ([]byte, error) { return []byte(c.out), nil }

func TestCaptureToolchainRecordsInstalledPackages(t *testing.T) {
	const profile = `{"elements":{"jq":{"attrPath":"legacyPackages.x86_64-linux.jq"},"nix":{}}}`
	for _, on := range []bool{true, false} {
		d, _ := newTestDaemon(t)
		d.runner = &runner.Runner{
			Image:             "static:1",
			DynamicToolchains: on,
			Toolchains:        captureBuilder{},
			ProfileLister:     captureLister{out: profile},
		}
		wt := t.TempDir()
		repo := filepath.Join(wt, "widgets")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		p := &project.Project{Repos: []project.Repo{{Org: "acme", Name: "widgets"}}}
		tk := &task.Task{Name: "t", Path: filepath.Join(wt, "t.yaml"), Worktree: wt}
		d.captureToolchain("/p/project.yaml", p, tk)

		s, err := toolchain.Load(repo)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		if on {
			want = []string{"jq"}
		}
		if !reflect.DeepEqual(s.Packages, want) {
			t.Fatalf("flag %v: packages %v, want %v", on, s.Packages, want)
		}
	}
}
