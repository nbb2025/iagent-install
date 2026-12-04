package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func windowsTestDirectory(t *testing.T) string {
	t.Helper()
	root := os.Getenv("IAGENT_WINDOWS_QA_SCRATCH")
	if root == "" {
		return t.TempDir()
	}
	// WinPE's SYSTEM account may ignore TEMP and use a small RAM drive.
	dir, err := os.MkdirTemp(root, "agent-qa-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func TestWindowsUpdateScriptRunsCleanupBeforeExtraction(t *testing.T) {
	h := &hub{installSite: "http://127.0.0.1:17880"}
	script := h.updateScriptWindows()
	last := -1
	for _, statement := range []string{
		"FetchFile $binary $installer; Verify $installer $agentHash",
		"& $installer setup -install-root $base -prune",
		"FetchFile 'pi-runtime.tar.gz' $tgz; Verify $tgz $runtimeHash",
		"& tar.exe -xzf $tgz -C $stage",
		"$BindKey | & $installer @opts",
	} {
		index := strings.Index(script, statement)
		if index <= last {
			t.Fatalf("generated update script is missing or misorders %q", statement)
		}
		last = index
	}
}

func TestWindowsPruningRetriesLockedFiles(t *testing.T) {
	root := windowsTestDirectory(t)
	now := time.Now()
	active := makeInstallDirectory(t, root, "active", now)
	backup := makeInstallDirectory(t, root, "backup", now.Add(-time.Hour))
	old := makeInstallDirectory(t, root, "old", now.Add(-2*time.Hour))
	locked, err := windows.UTF16PtrFromString(filepath.Join(old, "payload"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		handle, err := windows.CreateFile(locked, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(handle)
		pruneOldReleases(root, active, 2)
		pruneOldReleases(root, active, 2)
		assertInstallDirectoryEntries(t, backup, "payload")
	}()
	pruneOldReleases(root, active, 2)
	assertInstallDirectoryEntries(t, root, "active", "backup")
}

// Set IAGENT_WINDOWS_QA_RUNTIME to a built release tarball. Windows tar can
// create NTFS hard links, but symbolic links require extra user privileges.
func TestWindowsPublishedRuntimeUnpacks(t *testing.T) {
	archive := os.Getenv("IAGENT_WINDOWS_QA_RUNTIME")
	if archive == "" {
		t.Skip("provide the packaged Pi or Paseo runtime")
	}
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	reader := tar.NewReader(compressed)
	for {
		h, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeSymlink {
			t.Fatalf("archive requires Windows symlink privileges for %q", h.Name)
		}
	}
	destination := windowsTestDirectory(t)
	unpack := exec.CommandContext(t.Context(), "tar.exe", "-xzf", archive, "-C", destination)
	if output, err := unpack.CombinedOutput(); err != nil {
		t.Fatalf("Windows tar failed: %v (%s)", err, output)
	}
	entries := []string{"runtime/pi.mjs"}
	if engine, err := os.ReadFile(filepath.Join(destination, "runtime", "engine")); err == nil && string(bytes.TrimSpace(engine)) == "paseo" {
		entries = append(entries, "runtime/paseo.mjs", "node_modules/@getpaseo/server/node_modules/.bin/markdown-it")
	}
	for _, entry := range entries {
		info, err := os.Stat(filepath.Join(destination, entry))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatalf("missing or empty release entry %q: %v", entry, err)
		}
	}
}

// Set IAGENT_WINDOWS_QA_AGENT and IAGENT_WINDOWS_QA_NODE on an isolated Windows
// host to exercise the shipped executables. The test owns its loopback hub and
// profile. Set IAGENT_WINDOWS_QA_POWERSHELL and IAGENT_WINDOWS_QA_DOWNLOADS to
// exercise the public PowerShell commands with the actual packaged runtime.
func TestWindowsPublishedAgentLifecycle(t *testing.T) {
	exe, node := os.Getenv("IAGENT_WINDOWS_QA_AGENT"), os.Getenv("IAGENT_WINDOWS_QA_NODE")
	if exe == "" || node == "" {
		t.Skip("provide the Windows Agent and Node executables on an isolated test host")
	}
	if free, err := lockAvailable(agentInstanceAddress); err != nil || !free {
		t.Fatalf("test needs an isolated host with no Agent running: %v", err)
	}
	base := windowsTestDirectory(t)
	appdata := filepath.Join(base, "配置 Agent")
	root, data := filepath.Join(base, "安装 Agent"), filepath.Join(appdata, "iAgent Browser")
	t.Setenv("USERPROFILE", base)
	t.Setenv("APPDATA", appdata)
	t.Setenv("LOCALAPPDATA", filepath.Join(base, "Local"))
	t.Setenv("IAGENT_WORKSPACE_ROOT", filepath.Join(base, "工作区"))
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	makeRelease := func(name string) string {
		t.Helper()
		release := filepath.Join(root, "releases", name)
		if err := os.MkdirAll(filepath.Join(release, "runtime"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(release, "agent.exe"), binary, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(release, "runtime", "pi.mjs"), []byte("console.log(JSON.stringify({event:'ready'})); process.stdin.resume()"), 0600); err != nil {
			t.Fatal(err)
		}
		return release
	}
	registry, err := openRegistry(filepath.Join(base, "registry"))
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := reserved.Addr().(*net.TCPAddr).Port
	h := &hub{registry: registry, devices: map[string]*onlineDevice{}, port: port}
	h.downloads = os.Getenv("IAGENT_WINDOWS_QA_DOWNLOADS")
	service := httptest.NewUnstartedServer(nil)
	site := "http://" + service.Listener.Addr().String()
	h.api = newUpstream(site)
	h.installSite = site
	h.agentConfig = agentSettings{Web: site, API: site, Port: port, Origins: []string{site}}
	service.Config.Handler = h.handler()
	service.Start()
	defer service.Close()
	reserved.Close()
	defer func() {
		token, err := os.ReadFile(instanceTokenPath(data))
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if response, err := instanceRequest(ctx, port, string(token), http.MethodPost, "/_iagent/stop"); err == nil {
			response.Body.Close()
		}
		if err := waitFor(ctx, func() (bool, error) { return lockAvailable(agentInstanceAddress) }); err != nil {
			t.Errorf("test Agent did not stop: %v", err)
		}
	}()
	key, _, err := registry.issue(71)
	if err != nil {
		t.Fatal(err)
	}
	setup := func(release, key string) error {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		args := []string{"setup", "-install-root", root, "-data", data, "-release", release, "-node", node, "-web", site}
		if key == "" {
			args = append(args, "-update")
		}
		cmd := exec.CommandContext(ctx, filepath.Join(release, "agent.exe"), args...)
		cmd.Stdin = bytes.NewBufferString(key + "\n")
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("setup failed: %w (%s)", err, output)
		}
		return nil
	}
	status := func() instanceStatus {
		t.Helper()
		token, err := os.ReadFile(instanceTokenPath(data))
		if err != nil {
			t.Fatal(err)
		}
		response, err := instanceRequest(t.Context(), port, string(token), http.MethodGet, "/_iagent/instance")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var s instanceStatus
		if err := json.NewDecoder(response.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
		if !s.Online || s.PID <= 1 || s.Device == "" {
			t.Fatalf("invalid instance status: %+v", s)
		}
		return s
	}
	if shell := os.Getenv("IAGENT_WINDOWS_QA_POWERSHELL"); shell != "" {
		if h.downloads == "" {
			t.Fatal("provide the directory containing the release manifest and packages")
		}
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
		run := func(command string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", command)
			if out, err := cmd.CombinedOutput(); err != nil {
				out = bytes.ReplaceAll(out, []byte(key), []byte("<binding key>"))
				if len(out) > 16000 {
					out = append(append(out[:8000:8000], []byte("\n…\n")...), out[len(out)-8000:]...)
				}
				t.Fatalf("PowerShell failed: %v (%s)", err, out)
			}
		}
		run(powershellBootstrap(site+"/install.ps1", "", " -Site "+powershellArg(site)+" -BindKey "+powershellArg(key)))
		s := status()
		active := filepath.Dir(s.Executable)
		releases := filepath.Dir(active)
		now := time.Now()
		oldest := now.Add(-4 * time.Hour)
		if err := os.Chtimes(active, oldest, oldest); err != nil {
			t.Fatal(err)
		}
		makeInstallDirectory(t, releases, "older", now.Add(-3*time.Hour))
		makeInstallDirectory(t, releases, "previous", now.Add(-2*time.Hour))
		makeInstallDirectory(t, releases, "newest-backup", now.Add(-time.Hour))
		makeInstallDirectory(t, releases, "extracted.partial", now.Add(-time.Minute))
		run(powershellBootstrap(site+"/update.ps1", "", ""))
		if next := status(); next != s {
			t.Fatalf("PowerShell update of identical release changed instance: %+v", next)
		}
		assertInstallDirectoryEntries(t, releases, filepath.Base(active), "newest-backup")
		t.Logf("PowerShell update kept the online Agent (PID %d) and the newest rollback release", s.PID)
		return
	}
	first := makeRelease("first")
	if err := setup(first, key); err != nil {
		t.Fatal(err)
	}
	s := status()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- setup(first, key) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if next := status(); next != s {
		t.Fatalf("repeat install changed instance: %+v", next)
	}
	second := makeRelease("second")
	if err := setup(second, ""); err != nil {
		t.Fatal(err)
	}
	next := status()
	if next.Device != s.Device || next.PID == s.PID || !samePath(next.Executable, filepath.Join(second, "agent.exe")) {
		t.Fatalf("upgrade did not preserve identity and switch binary: %+v", next)
	}
}
