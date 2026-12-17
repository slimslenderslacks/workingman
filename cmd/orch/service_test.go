package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/service"
)

// fakeLaunchctl records calls; `print` succeeds only for the loaded labels.
func fakeLaunchctl(calls *[]string, loaded ...string) launchctlFn {
	return func(args ...string) ([]byte, error) {
		*calls = append(*calls, strings.Join(args, " "))
		if args[0] == "print" {
			for _, l := range loaded {
				if strings.HasSuffix(args[1], "/"+l) {
					return nil, nil
				}
			}
			return nil, errors.New("not loaded")
		}
		return nil, nil
	}
}

func TestServiceInstallRetired(t *testing.T) {
	var out, errb bytes.Buffer
	if code := serviceMain([]string{"install", "--root", "/r"}, &out, &errb, "darwin", nil, 0, nil); code != 2 {
		t.Fatalf("install = %d", code)
	}
	if !strings.Contains(errb.String(), "brew services start workingman") {
		t.Errorf("install does not point at brew services:\n%s", errb.String())
	}
}

func TestServiceStatusAndUninstallLegacy(t *testing.T) {
	home := t.TempDir()
	homeFn := func() (string, error) { return home, nil }
	plist := service.PlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls []string
	lctl := fakeLaunchctl(&calls, service.BrewLabels[0], service.Label)
	var out, errb bytes.Buffer

	if code := serviceMain([]string{"status"}, &out, &errb, "darwin", homeFn, 501, lctl); code != 3 {
		t.Errorf("status with a legacy agent = %d, want 3:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "orch service uninstall") {
		t.Errorf("status does not say how to remove the legacy agent:\n%s", out.String())
	}

	if code := serviceMain([]string{"uninstall"}, &out, &errb, "darwin", homeFn, 501, lctl); code != 0 {
		t.Errorf("uninstall = %d: %s", code, errb.String())
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Error("plist not removed")
	}
	if !slices.Contains(calls, "bootout gui/501/"+service.Label) {
		t.Errorf("uninstall did not boot out %s: %v", service.Label, calls)
	}

	// Only the brew service: healthy.
	out.Reset()
	if code := serviceMain([]string{"status"}, &out, &errb, "darwin", homeFn, 501, fakeLaunchctl(&calls, service.BrewLabels[1])); code != 0 {
		t.Errorf("status with only the brew service = %d:\n%s", code, out.String())
	}
	// Neither: not running.
	if code := serviceMain([]string{"status"}, &out, &errb, "darwin", homeFn, 501, fakeLaunchctl(&calls)); code != 3 {
		t.Errorf("status with nothing loaded = %d", code)
	}
}

func TestServiceNonDarwinAndUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := serviceMain([]string{"status"}, &out, &errb, "linux", nil, 0, nil); code != 1 {
		t.Errorf("linux = %d", code)
	}
	if code := serviceMain(nil, &out, &errb, "darwin", nil, 0, nil); code != 2 {
		t.Errorf("no args = %d", code)
	}
}
