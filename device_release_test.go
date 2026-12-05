package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectoryReleaseUsesBothInstallerDigests(t *testing.T) {
	dir := t.TempDir()
	binary, engine := strings.Repeat("a", 64), strings.Repeat("b", 64)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sha256.txt"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	win := &deviceInstallation{OS: "windows", Arch: "arm64", Release: releaseID(binary[:16], engine[:16])}
	write(binary + "  agent-windows-arm64.exe\n" + engine + "  pi-runtime.tar.gz\n")
	hashes := releaseManifest(dir)
	if !win.validReport() || win.Release == "" || win.Release != win.available(hashes) {
		t.Fatal("Windows and full-length manifest IDs must agree", win, hashes)
	}
	if (&deviceInstallation{OS: "linux", Arch: "arm64"}).available(hashes) != "" {
		t.Fatal("another platform cannot supply the target version")
	}
	write(binary + "  agent-windows-arm64.exe\n" + strings.Repeat("c", 64) + "  pi-runtime.tar.gz\n")
	if release := win.available(releaseManifest(dir)); release == "" || release == win.Release {
		t.Fatal("runtime-only update must produce a new release")
	}
	write(binary + "  agent-windows-arm64.exe\n" + binary + "  agent-windows-arm64.exe\n")
	if len(releaseManifest(dir)) != 0 {
		t.Fatal("accepted ambiguous manifest")
	}
	win.Release = "/data/private"
	if win.validReport() {
		t.Fatal("invalid reported release")
	}
	var legacy *deviceInstallation
	if !legacy.validReport() || legacy.available(hashes) != "" {
		t.Fatal("legacy compatibility")
	}
}

func TestDeviceInstallationVersionReport(t *testing.T) {
	var legacy deviceInstallation
	if err := json.Unmarshal([]byte(`{"os":"darwin","arch":"arm64"}`), &legacy); err != nil || !legacy.validReport() {
		t.Fatalf("legacy report rejected: %+v, %v", legacy, err)
	}
	raw, err := json.Marshal(legacy)
	if err != nil || strings.Contains(string(raw), `"version"`) {
		t.Fatalf("legacy version should be omitted: %s, %v", raw, err)
	}
	for _, version := range []string{"v0.2.0", "0.2.0", "v0.2.0-rc.1", "v0.2.0-" + strings.Repeat("a", 25)} {
		legacy.Version = version
		if !legacy.validReport() {
			t.Errorf("rejected valid version %q", version)
		}
	}
	for _, version := range []string{"v0.2", "v0.2.0/path", "v0.2.0\n", "v0.2.0--rc", "v0.2.0-" + strings.Repeat("a", 26)} {
		legacy.Version = version
		if legacy.validReport() {
			t.Errorf("accepted invalid version %q", version)
		}
	}
	previous := agentVersion
	t.Cleanup(func() { agentVersion = previous })
	agentVersion = "v0.2.0"
	if info := runningInstallation(); info.Version != agentVersion || !info.validReport() {
		t.Fatalf("running version not reported: %+v", info)
	}
}

func TestInstallServesReleaseMetadataAndScripts(t *testing.T) {
	dir := t.TempDir()
	handler := (&hub{downloads: dir}).handler()
	const release = `{"version":"v0.2.0","notes":["更新"]}` + "\n"
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest("GET", "/install/release.json", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing release.json status = %d", missing.Code)
	}
	writeUpgradeFixture(t, filepath.Join(dir, "release.json"), []byte(release), 0600)
	for file, body := range map[string]string{
		"release.json": release, "install.sh": installer, "install.ps1": installerWindows,
		"uninstall.sh": uninstaller, "uninstall.ps1": uninstallerWindows,
		"relay-install.sh": relayInstaller, "relay-uninstall.sh": relayUninstaller,
		"relay-update.sh": relayUpdater,
	} {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest("GET", "/install/"+file, nil))
		contentType := "text/plain; charset=utf-8"
		if file == "release.json" {
			contentType = "application/json"
		}
		if res.Code != http.StatusOK || res.Body.String() != body ||
			res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Content-Type") != contentType {
			t.Errorf("GET %s = %d, headers %v, body matches = %t", file, res.Code, res.Header(), res.Body.String() == body)
		}
	}
}

func TestInstallServesSplitRuntimeArtifacts(t *testing.T) {
	dir := t.TempDir()
	h := &hub{downloads: dir}
	for _, archive := range []string{runtimeCodeArchive, runtimeDepsArchive} {
		writeUpgradeFixture(t, filepath.Join(dir, archive), []byte(archive), 0600)
		res := httptest.NewRecorder()
		h.handler().ServeHTTP(res, httptest.NewRequest("GET", "/install/"+archive, nil))
		if res.Code != 200 || res.Body.String() != archive {
			t.Fatalf("GET %s = %d, %q", archive, res.Code, res.Body.String())
		}
	}
}

func TestSplitOnlyManifestHasStableReleaseID(t *testing.T) {
	binary := testUpgradePlatform.binaryFilename()
	hashes := map[string]string{
		binary: strings.Repeat("a", 64), runtimeCodeArchive: strings.Repeat("b", 64), runtimeDepsArchive: strings.Repeat("c", 64),
	}
	if id := testUpgradePlatform.available(hashes); id != releaseID(hashes[binary], digest([]byte(hashes[runtimeCodeArchive]+" "+hashes[runtimeDepsArchive]))) {
		t.Fatalf("split-only runtime release ID = %q", id)
	}
	delete(hashes, runtimeCodeArchive)
	if id := testUpgradePlatform.available(hashes); id != "" {
		t.Fatalf("partial manifest incorrectly publishes %q", id)
	}
}
