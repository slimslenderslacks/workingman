package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/toolchain"
	"github.com/slimslenderslacks/work/internal/workspace"
)

type fakeProfile struct {
	out     string
	err     error
	sandbox string
	calls   int
}

func (f *fakeProfile) ProfileList(_ context.Context, sandbox string) ([]byte, error) {
	f.calls++
	f.sandbox = sandbox
	return []byte(f.out), f.err
}

const profileJSON = `{"version":3,"elements":{
 "nix":{"active":true,"storePaths":["/nix/store/x-nix"]},
 "go_1_23":{"active":true,"attrPath":"legacyPackages.x86_64-linux.go_1_23"},
 "jq":{"active":true,"attrPath":"legacyPackages.x86_64-linux.jq"},
 "ripgrep":{"active":true,"attrPath":"legacyPackages.x86_64-linux.ripgrep"},
 "tool":{"active":true,"attrPath":"packages.x86_64-linux.tool"}}}`

func capturePlan(root string, repos ...string) Plan {
	p := Plan{Kind: agent.TaskAgent, ProjectPath: "/p/project.yaml", TaskName: "t", TaskWorktree: root}
	for _, r := range repos {
		p.Repos = append(p.Repos, workspace.Repo{Shortname: r})
	}
	return p
}

func captureRunner(on bool, fp *fakeProfile) *Runner {
	r := tcRunner(&fakeToolchainBuilder{}, on)
	r.ProfileLister = fp
	return r
}

func readToolchain(t *testing.T, dir string) toolchain.Spec {
	t.Helper()
	s, err := toolchain.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseProfileAttrs(t *testing.T) {
	got, err := ParseProfileAttrs([]byte(profileJSON))
	if err != nil || !reflect.DeepEqual(got, []string{"go_1_23", "jq", "ripgrep"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	old := `{"version":2,"elements":[{"attrPath":"legacyPackages.aarch64-linux.fd"},{"storePaths":["/nix/store/y"]}]}`
	if got, err := ParseProfileAttrs([]byte(old)); err != nil || !reflect.DeepEqual(got, []string{"fd"}) {
		t.Fatalf("old shape: %v, %v", got, err)
	}
	if _, err := ParseProfileAttrs([]byte("nope")); err == nil {
		t.Fatal("want error")
	}
}

func TestCaptureToolchain(t *testing.T) {
	ctx := context.Background()

	t.Run("new packages appended, recorded and image ones skipped", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23]\n")
		b := tcRepo(t, root, "b", "packages: [ripgrep]\n")
		fp := &fakeProfile{out: profileJSON}
		added, dir := captureRunner(true, fp).CaptureToolchain(ctx, capturePlan(root, "a", "b"))
		if !reflect.DeepEqual(added, []string{"jq"}) || dir != a {
			t.Fatalf("added %v in %q", added, dir)
		}
		if got := readToolchain(t, a).Packages; !reflect.DeepEqual(got, []string{"go_1_23", "jq"}) {
			t.Fatalf("a: %v", got)
		}
		if got := readToolchain(t, b).Packages; !reflect.DeepEqual(got, []string{"ripgrep"}) {
			t.Fatalf("b: %v", got)
		}
		if want := SandboxNameFor(agent.TaskAgent, "/p/project.yaml", "t"); fp.sandbox != want || want == "" {
			t.Fatalf("sandbox %q, want %q", fp.sandbox, want)
		}
	})

	t.Run("creates the file", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "")
		added, _ := captureRunner(true, &fakeProfile{out: profileJSON}).CaptureToolchain(ctx, capturePlan(root, "a"))
		if !reflect.DeepEqual(added, []string{"go_1_23", "jq", "ripgrep"}) {
			t.Fatalf("added %v", added)
		}
		if got := readToolchain(t, a).Packages; !reflect.DeepEqual(got, added) {
			t.Fatalf("file: %v", got)
		}
	})

	t.Run("nothing new leaves the file alone", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [go_1_23, jq, ripgrep]\n")
		before, _ := os.ReadFile(filepath.Join(a, toolchain.FileName))
		added, _ := captureRunner(true, &fakeProfile{out: profileJSON}).CaptureToolchain(ctx, capturePlan(root, "a"))
		after, _ := os.ReadFile(filepath.Join(a, toolchain.FileName))
		if len(added) != 0 || string(before) != string(after) {
			t.Fatalf("added %v; file %q -> %q", added, before, after)
		}
	})

	t.Run("exec failure is non-fatal", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "packages: [jq]\n")
		added, _ := captureRunner(true, &fakeProfile{err: errors.New("boom")}).CaptureToolchain(ctx, capturePlan(root, "a"))
		if len(added) != 0 || !reflect.DeepEqual(readToolchain(t, a).Packages, []string{"jq"}) {
			t.Fatalf("added %v", added)
		}
		added, _ = captureRunner(true, &fakeProfile{out: "garbage"}).CaptureToolchain(ctx, capturePlan(root, "a"))
		if len(added) != 0 {
			t.Fatalf("bad json added %v", added)
		}
	})

	t.Run("flag off, static mode and non-task do nothing", func(t *testing.T) {
		root := t.TempDir()
		a := tcRepo(t, root, "a", "")
		fp := &fakeProfile{out: profileJSON}
		p := capturePlan(root, "a")
		if added, _ := captureRunner(false, fp).CaptureToolchain(ctx, p); len(added) != 0 {
			t.Fatalf("flag off added %v", added)
		}
		ps := p
		ps.Toolchain = "static"
		if added, _ := captureRunner(true, fp).CaptureToolchain(ctx, ps); len(added) != 0 {
			t.Fatalf("static added %v", added)
		}
		pc := p
		pc.Kind = agent.CommitAgent
		if added, _ := captureRunner(true, fp).CaptureToolchain(ctx, pc); len(added) != 0 {
			t.Fatalf("commit agent added %v", added)
		}
		if fp.calls != 0 {
			t.Fatalf("lister called %d times", fp.calls)
		}
		if _, err := os.Stat(filepath.Join(a, toolchain.FileName)); err == nil {
			t.Fatal("file created")
		}
	})
}

func TestSbxProfileLister(t *testing.T) {
	var got []string
	l := sbxProfileLister{sbxPath: "sbx", run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		got = append([]string{name}, args...)
		return []byte("{}"), nil, nil
	}}
	if _, err := l.ProfileList(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "sbx exec sb nix profile list --json" {
		t.Fatalf("args %v", got)
	}
}
