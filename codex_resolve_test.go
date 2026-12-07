//go:build !pi_desktop_bridge

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	codexWinX64Vendor = "codex-win32-x64/vendor/x86_64-pc-windows-msvc"
	codexWinARMVendor = "codex-win32-arm64/vendor/aarch64-pc-windows-msvc"
)

func codexResolveFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeCodexResolveFixture(t *testing.T, root, path, contents string, mode os.FileMode) string {
	t.Helper()
	path = filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeCodexResolveBinary(t *testing.T, root, path, goos string) string {
	t.Helper()
	var header string
	switch goos {
	case "windows":
		header = "MZ" + strings.Repeat("\x00", 58) + "\x40\x00\x00\x00PE\x00\x00"
	case "darwin":
		header = "\xcf\xfa\xed\xfe"
	default:
		header = "\x7fELF"
	}
	return writeCodexResolveFixture(t, root, path, header, 0755)
}

func allowCodexResolveDir(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

func allowCodexResolveFile(os.FileInfo) bool { return true }

func requireCodexResolution(t *testing.T, goos, goarch string, pathDirs, extraDirs []string, want string) {
	t.Helper()
	got, err := resolveCodexBinaryFor(goos, goarch, pathDirs, extraDirs, allowCodexResolveDir, allowCodexResolveFile)
	if err != nil || got != want {
		t.Fatalf("resolveCodexBinaryFor(%s, %s) = %q, %v, want %q", goos, goarch, got, err, want)
	}
}

func requireCodexNotFound(t *testing.T, got string, err error) {
	t.Helper()
	var problem *engineProblem
	if got != "" || !errors.As(err, &problem) || problem.Code != "CODEX_NOT_FOUND" {
		t.Fatalf("got %q, %v, want CODEX_NOT_FOUND", got, err)
	}
}

func linkCodexResolveFixture(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink privileges unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

func TestResolveCodexBinaryWindowsPackages(t *testing.T) {
	const npm = "AppData/Roaming/npm"
	const scope = npm + "/node_modules/@openai/"
	const pnpmStore = "global/5/node_modules/.pnpm/@openai+codex@0.174.0/node_modules/@openai/"
	for _, tc := range []struct {
		name, searchDir, shim, contents, launcher, binary string
	}{
		{
			name: "npm nested", searchDir: npm, shim: "codex.cmd",
			contents: "%_prog% \"%dp0%\\node_modules\\@openai\\codex\\bin\\codex.js\" %*\r\n",
			launcher: scope + "codex/bin/codex.js",
			binary:   scope + "codex/node_modules/@openai/" + codexWinX64Vendor + "/codex/codex.exe",
		},
		{name: "npm hoisted without launcher", searchDir: npm, binary: scope + codexWinX64Vendor + "/codex/codex.exe"},
		{name: "npm 0.174 vendor bin", searchDir: npm, binary: scope + codexWinX64Vendor + "/bin/codex.exe"},
		{
			name: "pnpm virtual store", searchDir: "pnpm", shim: "codex.cmd",
			contents: "@node %~dp0\\" + strings.ReplaceAll(pnpmStore, "/", "\\") + "codex\\bin\\codex.js %*\r\n",
			launcher: "pnpm/" + pnpmStore + "codex/bin/codex.js",
			binary:   "pnpm/" + pnpmStore + codexWinX64Vendor + "/codex/codex.exe",
		},
		{
			name: "PowerShell JavaScript", searchDir: "shims", shim: "codex.ps1",
			contents: "& node \"$basedir/../global packages/@openai/codex/bin/codex.mjs\" @args\n",
			launcher: "global packages/@openai/codex/bin/codex.mjs",
			binary:   "global packages/@openai/" + codexWinX64Vendor + "/codex/codex.exe",
		},
		{
			name: "PowerShell native target", searchDir: "shims", shim: "codex.ps1",
			contents: "& \"$PSScriptRoot\\..\\Codex Program\\CODEX.EXE\" @args\n",
			binary:   "Codex Program/CODEX.EXE",
		},
		{
			name: "batch directory with trailing slash", searchDir: "shims", shim: "codex.cmd",
			contents: "@%~dp0..\\native/codex.exe %*\r\n",
			binary:   "native/codex.exe",
		},
		{name: "legacy vendor", searchDir: npm, binary: scope + "codex/vendor/x86_64-pc-windows-msvc/codex/codex.exe"},
		{name: "native package bin", searchDir: npm, binary: scope + "codex/bin/codex.exe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := codexResolveFixtureDir(t)
			want := writeCodexResolveBinary(t, root, tc.binary, "windows")
			if tc.shim != "" {
				writeCodexResolveFixture(t, root, tc.searchDir+"/"+tc.shim, tc.contents, 0600)
			}
			if tc.launcher != "" {
				writeCodexResolveFixture(t, root, tc.launcher, "#!/usr/bin/env node\n", 0700)
			}
			path := filepath.Join(root, filepath.FromSlash(tc.searchDir))
			requireCodexResolution(t, "windows", "amd64", []string{path}, nil, want)
		})
	}
}

func TestResolveCodexBinaryWindowsPnpmPackageSymlink(t *testing.T) {
	root := codexResolveFixtureDir(t)
	const scope = "pnpm/global/5/node_modules/"
	const store = scope + ".pnpm/@openai+codex@0.174.0/node_modules/@openai/"
	launcher := writeCodexResolveFixture(t, root, store+"codex/bin/codex.js", "#!/usr/bin/env node\n", 0700)
	want := writeCodexResolveBinary(t, root, store+codexWinX64Vendor+"/codex/codex.exe", "windows")
	link := filepath.Join(root, filepath.FromSlash(scope+"@openai/codex"))
	linkCodexResolveFixture(t, filepath.Dir(filepath.Dir(launcher)), link)
	requireCodexResolution(t, "windows", "amd64", []string{filepath.Join(root, "pnpm")}, nil, want)
}

func TestResolveCodexBinaryWindowsARM64(t *testing.T) {
	root := codexResolveFixtureDir(t)
	x64 := writeCodexResolveBinary(t, root, "node_modules/@openai/codex/node_modules/@openai/"+codexWinX64Vendor+"/codex/codex.exe", "windows")
	arm := writeCodexResolveBinary(t, root, "node_modules/@openai/"+codexWinARMVendor+"/codex/codex.exe", "windows")
	requireCodexResolution(t, "windows", "arm64", []string{root}, nil, arm)
	requireCodexResolution(t, "windows", "amd64", []string{root}, nil, x64)
	if err := os.Remove(arm); err != nil {
		t.Fatal(err)
	}
	requireCodexResolution(t, "windows", "arm64", []string{root}, nil, x64)
}

func TestResolveCodexBinaryWindowsCompiledShims(t *testing.T) {
	t.Run("Scoop", func(t *testing.T) {
		root := codexResolveFixtureDir(t)
		writeCodexResolveBinary(t, root, "scoop/shims/codex.exe", "windows")
		want := writeCodexResolveBinary(t, root, "scoop/apps/codex/current/bin/codex.exe", "windows")
		writeCodexResolveFixture(t, root, "scoop/shims/codex.shim", "\ufeffpath = \""+want+"\"\r\n", 0600)
		later := writeCodexResolveBinary(t, root, "later/codex.exe", "windows")
		requireCodexResolution(t, "windows", "amd64", []string{filepath.Join(root, "scoop", "shims"), filepath.Dir(later)}, nil, want)
	})
	t.Run("Bun", func(t *testing.T) {
		root := codexResolveFixtureDir(t)
		writeCodexResolveBinary(t, root, ".bun/bin/codex.exe", "windows")
		writeCodexResolveFixture(t, root, ".bun/bin/codex.bunx", "shim metadata", 0600)
		want := writeCodexResolveBinary(t, root, ".bun/install/global/node_modules/@openai/"+codexWinX64Vendor+"/bin/codex.exe", "windows")
		later := writeCodexResolveBinary(t, root, "later/codex.exe", "windows")
		requireCodexResolution(t, "windows", "amd64", []string{filepath.Join(root, ".bun", "bin"), filepath.Dir(later)}, nil, want)
	})
}

func TestResolveCodexBinaryWindowsExtraDirs(t *testing.T) {
	root := codexResolveFixtureDir(t)
	roaming := filepath.Join(root, "AppData", "Roaming")
	env := map[string]string{"APPDATA": roaming, "ProgramFiles": "relative"}
	dirs := codexExtraBinaryDirs("windows", root, func(name string) string { return env[name] })
	if !slices.Contains(dirs, filepath.Join(roaming, "npm")) {
		t.Fatalf("npm root missing from %q", dirs)
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			t.Fatalf("fallback directory %q is relative", dir)
		}
	}
	npm := writeCodexResolveBinary(t, roaming, "npm/node_modules/@openai/"+codexWinX64Vendor+"/bin/codex.exe", "windows")
	requireCodexResolution(t, "windows", "amd64", nil, dirs, npm)
	direct := writeCodexResolveBinary(t, root, "on PATH/codex.exe", "windows")
	requireCodexResolution(t, "windows", "amd64", []string{filepath.Dir(direct)}, dirs, direct)
}

func TestResolveCodexBinaryWindowsEditorExtensions(t *testing.T) {
	root := codexResolveFixtureDir(t)
	writeCodexResolveBinary(t, root, ".vscode/extensions/openai.chatgpt-0.9.9/bin/windows-x86_64/codex.exe", "windows")
	x64 := writeCodexResolveBinary(t, root, ".cursor/extensions/openai.chatgpt-0.10.0-win32-x64/bin/windows-x86_64/codex.exe", "windows")
	arm := writeCodexResolveBinary(t, root, ".vscode/extensions/openai.chatgpt-0.9.9/bin/windows-aarch64/codex.exe", "windows")
	dirs := codexWindowsExtensionDirs(root, "arm64", allowCodexResolveDir)
	requireCodexResolution(t, "windows", "arm64", nil, dirs, arm)
	requireCodexResolution(t, "windows", "amd64", nil, codexWindowsExtensionDirs(root, "amd64", allowCodexResolveDir), x64)
	if err := os.Remove(arm); err != nil {
		t.Fatal(err)
	}
	requireCodexResolution(t, "windows", "arm64", nil, dirs, x64)
}

func TestResolveCodexBinaryUnixNpmSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	for _, tc := range []struct {
		goos, goarch, extension, packagePath string
	}{
		{"darwin", "arm64", "js", "codex-darwin-arm64/vendor/aarch64-apple-darwin/codex/codex"},
		{"darwin", "amd64", "mjs", "codex-darwin-x64/vendor/x86_64-apple-darwin/bin/codex"},
		{"linux", "amd64", "cjs", "codex-linux-x64/vendor/x86_64-unknown-linux-musl/codex/codex"},
		{"linux", "arm64", "js", "codex-linux-arm64/vendor/aarch64-unknown-linux-gnu/codex/codex"},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			root := codexResolveFixtureDir(t)
			shim := writeCodexResolveFixture(t, root, "lib/node_modules/@openai/codex/bin/codex."+tc.extension, "#!/usr/bin/env node\n", 0700)
			dir := filepath.Join(root, "bin")
			linkCodexResolveFixture(t, shim, filepath.Join(dir, "codex"))
			want := writeCodexResolveBinary(t, root, "lib/node_modules/@openai/"+tc.packagePath, tc.goos)
			requireCodexResolution(t, tc.goos, tc.goarch, []string{dir}, nil, want)
			if err := os.Remove(want); err != nil {
				t.Fatal(err)
			}
			got, err := resolveCodexBinaryFor(tc.goos, tc.goarch, []string{dir}, nil, allowCodexResolveDir, allowCodexResolveFile)
			requireCodexNotFound(t, got, err)
		})
	}
}

func TestResolveCodexBinaryUnixPnpmShim(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	root := codexResolveFixtureDir(t)
	const scope = "pnpm/global/5/node_modules/@openai/"
	writeCodexResolveFixture(t, root, scope+"codex/bin/codex.js", "#!/usr/bin/env node\n", 0700)
	writeCodexResolveFixture(t, root, "pnpm/codex", "#!/bin/sh\nexec node \"$basedir/global/5/node_modules/@openai/codex/bin/codex.js\" \"$@\"\n", 0700)
	want := writeCodexResolveBinary(t, root, scope+"codex-linux-x64/vendor/x86_64-unknown-linux-musl/bin/codex", "linux")
	requireCodexResolution(t, "linux", "amd64", []string{filepath.Join(root, "pnpm")}, nil, want)
}

func TestResolveCodexBinaryRejectsUntrustedPaths(t *testing.T) {
	root := codexResolveFixtureDir(t)
	dir := filepath.Join(root, "shims")
	target := writeCodexResolveBinary(t, root, "target/codex.exe", "windows")
	writeCodexResolveFixture(t, root, "shims/codex.cmd", "\"%dp0%\\..\\target\\codex.exe\" %*", 0600)
	for _, rejected := range []string{dir, filepath.Dir(target)} {
		t.Run(filepath.Base(rejected), func(t *testing.T) {
			trusted := func(path string) bool {
				if !filepath.IsAbs(path) {
					t.Fatalf("checked relative directory %q", path)
				}
				return path != rejected
			}
			got, err := resolveCodexBinaryFor("windows", "amd64", []string{"relative", dir}, nil, trusted, allowCodexResolveFile)
			requireCodexNotFound(t, got, err)
		})
	}
	trustedFile := func(info os.FileInfo) bool { return info.Name() != "codex.exe" }
	got, err := resolveCodexBinaryFor("windows", "amd64", []string{dir}, nil, allowCodexResolveDir, trustedFile)
	requireCodexNotFound(t, got, err)

	t.Run("symlink target", func(t *testing.T) {
		path := filepath.Join(root, "links")
		linkCodexResolveFixture(t, target, filepath.Join(path, "codex.exe"))
		trusted := func(dir string) bool { return dir != filepath.Dir(target) }
		got, err := resolveCodexBinaryFor("windows", "amd64", []string{path}, nil, trusted, allowCodexResolveFile)
		requireCodexNotFound(t, got, err)
	})
}

func TestResolveCodexBinaryRejectsWrappers(t *testing.T) {
	for _, tc := range []struct {
		name, path, contents string
	}{
		{"renamed script", "codex.exe", "@node codex.js %*\r\n"},
		{"script in package bin", "node_modules/@openai/codex/bin/codex.exe", "@node codex.js %*\r\n"},
		{"oversized shim", "codex.cmd", strings.Repeat("\n", 16<<10) + "\"%dp0%\\..\\native\\codex.exe\" %*"},
		{"drive-relative shim target", "codex.cmd", "\"C:codex.exe\" %*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := codexResolveFixtureDir(t)
			dir := filepath.Join(root, "shims")
			writeCodexResolveFixture(t, dir, tc.path, tc.contents, 0755)
			writeCodexResolveBinary(t, root, "native/codex.exe", "windows")
			got, err := resolveCodexBinaryFor("windows", "amd64", []string{dir}, nil, allowCodexResolveDir, allowCodexResolveFile)
			requireCodexNotFound(t, got, err)
		})
	}
}

func TestResolveCodexBinaryUnixExecutablePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	dir := codexResolveFixtureDir(t)
	bin := writeCodexResolveBinary(t, dir, "codex", "linux")
	for _, mode := range []os.FileMode{0644, 0775, 0757} {
		if err := os.Chmod(bin, mode); err != nil {
			t.Fatal(err)
		}
		got, err := resolveCodexBinaryFor("linux", "amd64", []string{dir}, nil, allowCodexResolveDir, allowCodexResolveFile)
		requireCodexNotFound(t, got, err)
	}
}

func TestCodexVersionPattern(t *testing.T) {
	for _, version := range []string{"codex-cli 0.174.0", "codex-cli 0.174.0-alpha.1", "codex-cli 0.175.0-alpha.1", "codex-cli 0.175.0+build.4"} {
		if match := codexVersionPattern.FindStringSubmatch(version); len(match) != 4 || match[1] != "0" || match[2] == "" || match[3] != "0" {
			t.Errorf("version %q gave captures %q", version, match)
		}
	}
	for _, version := range []string{"codex-cli 0.175", "codex-cli 0.175.0-", "codex-cli 0.175.0 alpha.1", "not-codex-cli 0.175.0"} {
		if codexVersionPattern.MatchString(version) {
			t.Errorf("unexpected version match for %q", version)
		}
	}
}
