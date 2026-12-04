package main

import (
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
