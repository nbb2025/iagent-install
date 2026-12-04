package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeUninstallFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
}

func assertUninstalled(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s remains after uninstall: %v", path, err)
		}
	}
}

func uninstallProfile(t *testing.T) (i installation, home, project string) {
	t.Helper()
	home = t.TempDir()
	apps, config := filepath.Join(home, "应用 & apps"), filepath.Join(home, "configuration")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", apps)
	t.Setenv("LOCALAPPDATA", apps)
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("APPDATA", config)
	if runtime.GOOS == "darwin" {
		config = filepath.Join(home, "Library", "Application Support")
	}
	i = installation{
		root: filepath.Join(apps, "iagent-browser"), data: filepath.Join(config, "iAgent Browser"),
		location: filepath.Join(home, ".iagent-browser", "installation"),
	}
	if runtime.GOOS == "windows" {
		i.root = filepath.Join(apps, "iAgent")
	}
	if err := i.saveLocation(); err != nil {
		t.Fatal(err)
	}
	project = filepath.Join(home, "iAgent Projects", "repo", "untouched")
	writeUninstallFixture(t, filepath.Join(filepath.Dir(project), ".git", "HEAD"), "ref: refs/heads/main\n")
	writeUninstallFixture(t, project, "keep project")
	writeUninstallFixture(t, filepath.Join(i.data, "sessions", "session.jsonl"), "keep history")
	writeUninstallFixture(t, filepath.Join(i.root, "node-v24-fixture", "node"), "portable runtime")
	writeUninstallFixture(t, filepath.Join(i.root, ".install.interrupted", "download"), "staging")
	writeUninstallFixture(t, filepath.Join(i.root, ".stage-2147483647-interrupted", "download"), "staging")
	writeUninstallFixture(t, filepath.Join(i.root, ".install-lock", "owner"), "old lock")
	release := installRelease{Path: filepath.Join(i.root, "releases", "fixture"), Node: filepath.Join(home, "node")}
	writeUninstallFixture(t, release.executable(), "installed agent")
	writeUninstallFixture(t, release.entry(), "installed runtime")
	if err := i.commit(release, 1); err != nil {
		t.Fatal(err)
	}
	return i, home, project
}

func uninstallTestAddresses(t *testing.T) {
	t.Helper()
	originalInstance, originalSetup := agentInstanceAddress, agentSetupAddress
	t.Cleanup(func() { agentInstanceAddress, agentSetupAddress = originalInstance, originalSetup })
	if runtime.GOOS == "windows" {
		suffix := "-" + randomID(8)
		agentInstanceAddress += suffix
		agentSetupAddress += suffix
		return
	}
	for _, address := range []*string{&agentInstanceAddress, &agentSetupAddress} {
		socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer socket.Close()
		*address = socket.LocalAddr().String()
	}
}

func TestUninstallStopsAgentAndRetainsData(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires an isolated Windows login startup folder")
	}
	i, home, project := uninstallProfile(t)
	uninstallTestAddresses(t)
	noService := filepath.Join(home, "no-system-bus")
	writeUninstallFixture(t, filepath.Join(noService, "systemctl"), "#!/bin/sh\nexit 1\n")
	writeUninstallFixture(t, filepath.Join(noService, "launchctl"), "#!/bin/sh\nexit 1\n")
	t.Setenv("PATH", noService+string(os.PathListSeparator)+os.Getenv("PATH"))
	var serviceFiles []string
	switch runtime.GOOS {
	case "darwin":
		serviceFiles = []string{filepath.Join(home, "Library", "LaunchAgents", "dev.iagent.agent.plist")}
	case "linux":
		units := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user")
		serviceFiles = []string{
			filepath.Join(units, "iagent-agent.service"), filepath.Join(units, "default.target.wants", "iagent-agent.service"),
			filepath.Join(home, ".iagent-browser", "service-linux"),
		}
	}
	for _, file := range serviceFiles {
		writeUninstallFixture(t, file, "service fixture")
	}

	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	s, err := openStore(i.data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.lock.Unlock()
	cfg, _ := json.Marshal(agentSettings{Web: "https://workbench.example.test", Port: port})
	if err := s.putAll(map[string]string{"owner": "1", "connection": string(cfg)}); err != nil {
		t.Fatal(err)
	}
	device := b64.EncodeToString(s.identity.PublicKey().Bytes())
	lock, err := acquireAgentLock(agentInstanceAddress)
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = s.lock.Unlock()
			_ = lock.Close()
			close(exited)
		})
	}
	defer stop()
	release := i.uninstallCurrent()
	token := randomID(32)
	writeUninstallFixture(t, instanceTokenPath(i.data), token)
	a := &agent{control: &agentControl{
		token: token, stop: stop,
		status: instanceStatus{PID: os.Getpid(), Device: device, Executable: release.executable(), Runtime: release.entry()},
	}}
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/presence" {
			select {
			case <-exited:
				http.NotFound(w, r)
			default:
				jsonReply(w, 200, map[string]any{"id": device})
			}
			return
		}
		a.controlRequest(w, r)
	})
	server.Start()

	unknown := filepath.Join(i.root, "keep.txt")
	writeUninstallFixture(t, unknown, "unrelated file")
	if err := runUninstallCLI(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	default:
		t.Fatal("Agent did not receive the authenticated stop request")
	}
	assertUninstalled(t, i.location, i.currentPath(), filepath.Join(i.root, "releases"),
		filepath.Join(i.root, "start"), filepath.Join(i.root, "node-v24-fixture"), filepath.Join(i.root, "agent.pid"),
		filepath.Join(i.root, ".install.interrupted"), filepath.Join(i.root, ".stage-2147483647-interrupted"),
		filepath.Join(i.root, ".install-lock"), filepath.Join(i.data, "device.lock"), instanceTokenPath(i.data))
	assertUninstalled(t, serviceFiles...)
	assertInstallDirectoryEntries(t, i.root, filepath.Base(unknown))
	for path, want := range map[string]string{
		filepath.Join(i.data, "device.key"):                string(s.identity.Bytes()),
		filepath.Join(i.data, "sessions", "session.jsonl"): "keep history",
		project: "keep project",
	} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s changed: %v", path, err)
		}
	}

	// A second invocation can purge the standard data path after the pointer
	// has been removed. It remains safe to repeat.
	for range 2 {
		if err := runUninstallCLI([]string{"-install-root", i.root, "-purge"}); err != nil {
			t.Fatal(err)
		}
		assertUninstalled(t, i.data)
	}
	if got, err := os.ReadFile(project); err != nil || string(got) != "keep project" {
		t.Fatalf("project changed: %v", err)
	}
}

func TestUninstallWaitsForInstallLockAndStaging(t *testing.T) {
	i, _, _ := uninstallProfile(t)
	uninstallTestAddresses(t)
	setupLock, err := acquireAgentLock(agentSetupAddress)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(i.root, ".install."+strconv.Itoa(os.Getpid())+"-fixture")
	if err := os.Mkdir(stage, 0700); err != nil {
		_ = setupLock.Close()
		t.Fatal(err)
	}

	lockReady := make(chan error, 1)
	go func() {
		resolved, _, lock, err := lockUninstallation(t.Context(), "", false)
		if err == nil {
			_ = lock.Close()
			if resolved != i {
				err = fmt.Errorf("resolved a different installation: %+v", resolved)
			}
		}
		lockReady <- err
	}()
	assertWaiting := func() {
		t.Helper()
		select {
		case err := <-lockReady:
			t.Fatalf("uninstall acquired lock while installation was in progress: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
	}
	assertWaiting()
	if err := setupLock.Close(); err != nil {
		t.Fatal(err)
	}
	assertWaiting()
	if err := os.Remove(stage); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-lockReady:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("uninstall did not acquire the available lock")
	}
}

func TestUninstallRejectsUnsafePaths(t *testing.T) {
	i, home, project := uninstallProfile(t)
	if _, _, err := resolveUninstallation(filepath.Dir(project), true); err == nil {
		t.Fatal("a different installation root was accepted")
	}
	root := i.root
	for _, path := range []string{home, i.root, filepath.Dir(project)} {
		i.data = path
		if err := i.saveLocation(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := resolveUninstallation("", true); err == nil {
			t.Fatalf("accepted unsafe data path %s", path)
		}
	}
	i.root, i.data = filepath.Dir(project), filepath.Join(home, "extra-data")
	if err := i.saveLocation(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveUninstallation("", false); err == nil {
		t.Fatal("accepted a Git repository as the installation root")
	}
	if _, err := os.Stat(filepath.Join(root, "releases")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(project); err != nil || string(got) != "keep project" {
		t.Fatalf("project changed: %v", err)
	}
}

func TestUninstallArtifactsDoNotFollowSymlinks(t *testing.T) {
	i, _, project := uninstallProfile(t)
	if err := os.Symlink(filepath.Dir(project), filepath.Join(i.root, "node-v22.0.0-linked")); err != nil {
		t.Skipf("unable to create symbolic link: %v", err)
	}
	if err := i.removeInstalledFiles(); err != nil {
		t.Fatal(err)
	}
	assertUninstalled(t, i.root)
	if got, err := os.ReadFile(project); err != nil || string(got) != "keep project" {
		t.Fatalf("project changed: %v", err)
	}
}

func TestUninstallCustomPurgeKeepsSharedDirectory(t *testing.T) {
	i, home, _ := uninstallProfile(t)
	i.data = filepath.Join(home, "Custom settings")
	writeUninstallFixture(t, filepath.Join(i.data, "device.key"), strings.Repeat("0", 32))
	writeUninstallFixture(t, filepath.Join(i.data, "sessions", "history.jsonl"), "fixture")
	other := filepath.Join(i.data, "unrelated.txt")
	writeUninstallFixture(t, other, "keep")
	if err := i.saveLocation(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveUninstallation("", true); err == nil {
		t.Fatal("accepted a custom data directory containing unrelated files")
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if resolved, _, err := resolveUninstallation("", true); err != nil || resolved != i {
		t.Fatalf("did not resolve dedicated custom data: %+v (%v)", resolved, err)
	}
}

func TestUninstallDownloads(t *testing.T) {
	h := &hub{installSite: "http://127.0.0.1:12345", installPin: "sha256//fixture"}
	handler := h.handler()
	for path, script := range map[string]string{"/uninstall.sh": uninstaller, "/uninstall.ps1": uninstallerWindows} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
				response.Header().Get("Content-Type") != "text/plain; charset=utf-8" || response.Body.String() != script {
				t.Fatalf("script response = %d %v", response.Code, response.Header())
			}
		})
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	var config struct {
		AgentUpdate       map[string]string
		UninstallCommands map[string]string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(config.AgentUpdate["command"], "/update.sh") {
		t.Fatal("upgrade command missing")
	}
	for command, file := range map[string]string{"command": "uninstall.sh", "windowsCommand": "uninstall.ps1"} {
		value := config.UninstallCommands[command]
		if !strings.Contains(value, h.installSite+"/"+file) || !strings.Contains(value, "--pinnedpubkey") {
			t.Errorf("invalid uninstall command: %s", value)
		}
	}
}

func TestUninstallScriptSyntax(t *testing.T) {
	t.Run("POSIX shell", func(t *testing.T) {
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("no POSIX shell")
		}
		cmd := exec.CommandContext(t.Context(), sh, "-n")
		cmd.Stdin = strings.NewReader(uninstaller)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s", err, out)
		}
	})
	t.Run("PowerShell", func(t *testing.T) {
		shell := os.Getenv("IAGENT_TEST_POWERSHELL")
		if shell == "" {
			shell, _ = exec.LookPath("pwsh")
		}
		if shell == "" && runtime.GOOS == "windows" {
			shell, _ = exec.LookPath("powershell.exe")
		}
		if shell == "" {
			t.Skip("no PowerShell parser")
		}
		for _, file := range []string{"install/uninstall.ps1", filepath.Join(t.TempDir(), "bootstrap.ps1")} {
			if filepath.IsAbs(file) {
				writeUninstallFixture(t, file, "\uFEFF"+(&hub{installSite: "https://workbench.example.test"}).uninstallCommands()["windowsCommand"]+" -Purge")
			} else {
				var err error
				file, err = filepath.Abs(file)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("IAGENT_TEST_UNINSTALL_SCRIPT", file)
			const parse = `$tokens=$null; $errors=$null
[void][System.Management.Automation.Language.Parser]::ParseFile($env:IAGENT_TEST_UNINSTALL_SCRIPT, [ref]$tokens, [ref]$errors)
if ($errors.Count) { $errors | Out-String | Write-Error; exit 1 }`
			cmd := exec.CommandContext(t.Context(), shell, "-NoProfile", "-NonInteractive", "-Command", parse)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("PowerShell parse %s: %v\n%s", file, err, out)
			}
		}
	})
}

func TestUninstallArtifactIgnoresUnrelatedNodePrefixedUserDirs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantOwned bool
		wantTree  bool
	}{
		{"node-v22.19.0-darwin-arm64", true, true},
		{"node-v24.1.0", true, true},
		{"node-scripts", false, false},
		{"node-vnext-custom", false, false},
	} {
		owned, tree := uninstallArtifact(tc.name)
		if owned != tc.wantOwned || tree != tc.wantTree {
			t.Errorf("uninstallArtifact(%q) = (%v, %v), want (%v, %v)", tc.name, owned, tree, tc.wantOwned, tree)
		}
	}
}
