package task

import "testing"

func TestToolchainLoaderValidation(t *testing.T) {
	for _, c := range []struct {
		val  string
		want ToolchainMode
		bad  bool
	}{
		{"", ToolchainDefault, false},
		{"toolchain: static\n", ToolchainStatic, false},
		{"toolchain: dynamic\n", ToolchainDynamic, false},
		{"toolchain: bogus\n", "", true},
		{"toolchain: Dynamic\n", "", true},
	} {
		tk, err := Parse("t.yaml", []byte("name: x\nstatus: ready\n"+c.val))
		if c.bad {
			if err == nil {
				t.Errorf("%q: want error", c.val)
			}
			continue
		}
		if err != nil || tk.Toolchain != c.want {
			t.Errorf("%q: got %q, %v", c.val, tk.Toolchain, err)
		}
	}
}
