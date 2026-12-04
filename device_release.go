package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// agentVersion is set by the release build.
var agentVersion = ""

var versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*$`)

// Both installers name the running release after the verified binary and runtime.
// Windows shortens each digest to 16 characters to keep installation paths short.
type deviceInstallation struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Release string `json:"release,omitempty"`
	Version string `json:"version,omitempty"`
}

const (
	runtimeArchive     = "pi-runtime.tar.gz"
	runtimeCodeArchive = "runtime-code.tar.gz"
	runtimeDepsArchive = "runtime-deps.tar.gz"
)

func hasSplitRuntime(hashes map[string]string) bool {
	return hashes[runtimeCodeArchive] != "" && hashes[runtimeDepsArchive] != ""
}

func runtimeReleaseDigest(hashes map[string]string) string {
	if hash := hashes[runtimeArchive]; hash != "" {
		return hash
	}
	if !hasSplitRuntime(hashes) {
		return ""
	}
	sum := sha256.Sum256([]byte(hashes[runtimeCodeArchive] + " " + hashes[runtimeDepsArchive]))
	return hex.EncodeToString(sum[:])
}

var releaseDigest = regexp.MustCompile(`^[a-f0-9]{16}([a-f0-9]{48})?$`)

func releaseID(binary, engine string) string {
	if len(binary) != len(engine) || !releaseDigest.MatchString(binary) || !releaseDigest.MatchString(engine) {
		return ""
	}
	return binary[:16] + "-" + engine[:16]
}

func (r installRelease) id() string {
	binary, engine, _ := strings.Cut(filepath.Base(r.Path), "-")
	return releaseID(binary, engine)
}

func runningInstallation() *deviceInstallation {
	info := &deviceInstallation{OS: runtime.GOOS, Arch: runtime.GOARCH, Version: agentVersion}
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		if filepath.Base(filepath.Dir(dir)) == "releases" {
			info.Release = (installRelease{Path: dir}).id()
		}
	}
	return info
}

func (d *deviceInstallation) supported() bool {
	return d != nil && (d.OS == "darwin" || d.OS == "linux" || d.OS == "windows") && (d.Arch == "arm64" || d.Arch == "amd64")
}

func (d *deviceInstallation) validReport() bool {
	if d == nil {
		return true // A previous device version can still register.
	}
	binary, engine, _ := strings.Cut(d.Release, "-")
	return d.supported() && (d.Release == "" || d.Release == releaseID(binary, engine)) &&
		(d.Version == "" || len(d.Version) <= 32 && versionPattern.MatchString(d.Version))
}

func releaseManifest(downloads string) map[string]string {
	if downloads == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(downloads, "sha256.txt"))
	if err != nil {
		return nil
	}
	return parseReleaseManifest(raw)
}

func parseReleaseManifest(raw []byte) map[string]string {
	hashes := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 || !releaseDigest.MatchString(fields[0]) || hashes[fields[1]] != "" {
			return nil
		}
		hashes[fields[1]] = fields[0]
	}
	return hashes
}

func (d *deviceInstallation) binaryFilename() string {
	filename := "agent-" + d.OS + "-" + d.Arch
	if d.OS == "windows" {
		filename += ".exe"
	}
	return filename
}

func (d *deviceInstallation) computerBinaryFilename() string {
	switch d.OS {
	case "darwin":
		return "computer-darwin-" + d.Arch
	case "windows":
		return "computer-windows-" + d.Arch + ".exe"
	default:
		return ""
	}
}

func (r installRelease) computerExecutable() string {
	name := "iagent-computer"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(r.Path, name)
}

func (d *deviceInstallation) runtimeDigest(hashes map[string]string) string {
	digest := runtimeReleaseDigest(hashes)
	name := d.computerBinaryFilename()
	if digest != "" && name != "" && hashes[name] != "" {
		sum := sha256.Sum256([]byte(digest + " " + hashes[name]))
		return hex.EncodeToString(sum[:])
	}
	return digest
}

func (d *deviceInstallation) available(hashes map[string]string) string {
	if !d.supported() {
		return ""
	}
	return releaseID(hashes[d.binaryFilename()], d.runtimeDigest(hashes))
}
