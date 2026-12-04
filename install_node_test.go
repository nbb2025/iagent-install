package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestInstallNodeEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		windows bool
		nodeDir string
		env     []string
		want    []string
	}{
		{"unix", false, "/portable node/bin",
			[]string{"PATH=/old", "Path=/case-sensitive", "USER=test", "PATH=/usr/bin", "PATH_EXTRA=keep"},
			[]string{"Path=/case-sensitive", "USER=test", "PATH_EXTRA=keep", "PATH=/portable node/bin:/usr/bin"}},
		{"windows", true, `C:\Portable Node`,
			[]string{`Path=C:\Old`, "USER=test", `pAtH=C:\Windows\System32`, "PATH_EXTRA=keep"},
			[]string{"USER=test", "PATH_EXTRA=keep", `PATH=C:\Portable Node;C:\Windows\System32`}},
		{"missing", false, "/portable/bin", []string{"USER=test"}, []string{"USER=test", "PATH=/portable/bin"}},
		{"empty", false, "/portable/bin", []string{"PATH="}, []string{"PATH=/portable/bin"}},
		{"already prepended", false, "/portable/bin", []string{"PATH=/portable/bin:/usr/bin"}, []string{"PATH=/portable/bin:/usr/bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := installNodeEnv(tc.env, tc.nodeDir, tc.windows); !slices.Equal(got, tc.want) {
				t.Fatalf("environment = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckInstallNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses /bin/sh")
	}
	for _, tc := range []struct {
		version string
		valid   bool
	}{{"v22.14.0", false}, {"v22.19.0", true}, {"v24.21.0", true}} {
		t.Run(tc.version, func(t *testing.T) {
			node := filepath.Join(t.TempDir(), "custom node")
			script := "#!/bin/sh\ntest \"$1\" = --version || exit 1\nprintf '%s\\n' '" + tc.version + "'\n"
			if err := os.WriteFile(node, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			err := checkInstallNode(t.Context(), node)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.version) || !strings.Contains(err.Error(), "22.19.0") {
				t.Fatalf("missing installed and required Node.js versions in error: %v", err)
			}
		})
	}
}
