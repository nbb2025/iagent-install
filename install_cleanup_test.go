package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func makeInstallDirectory(t *testing.T, parent, name string, modified time.Time) string {
	t.Helper()
	path := filepath.Join(parent, name)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "payload"), []byte(name), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertInstallDirectoryEntries(t *testing.T, path string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("%s contains %v, want %v", path, names, want)
	}
}

func TestPruneOldReleasesKeepsActiveAndNewestBackup(t *testing.T) {
	for _, activeName := range []string{"active-oldest", "active-newest"} {
		t.Run(activeName, func(t *testing.T) {
			root := t.TempDir()
			now := time.Now()
			activeTime := now.Add(-4 * time.Hour)
			if activeName == "active-newest" {
				activeTime = now
			}
			active := makeInstallDirectory(t, root, activeName, activeTime)
			makeInstallDirectory(t, root, "older", now.Add(-3*time.Hour))
			makeInstallDirectory(t, root, "previous", now.Add(-2*time.Hour))
			makeInstallDirectory(t, root, "newest-backup", now.Add(-time.Hour))
			makeInstallDirectory(t, root, "unpacked.partial", now.Add(-time.Minute))
			makeInstallDirectory(t, root, ".prune-interrupted", now.Add(-time.Minute))
			makeInstallDirectory(t, root, "new.tmp", now.Add(time.Hour))
			if err := os.WriteFile(filepath.Join(root, "download.tmp"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(root, "download.tmp"), activeTime.Add(-time.Hour), activeTime.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "metadata"), nil, 0600); err != nil {
				t.Fatal(err)
			}

			pruneOldReleases(root, active, 2)
			pruneOldReleases(root, active, 2)
			assertInstallDirectoryEntries(t, root, activeName, "newest-backup", "new.tmp", "metadata")
			assertInstallDirectoryEntries(t, active, "payload")
		})
	}
}

func TestPruneOldReleasesRejectsUnverifiedActivePath(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "releases")
	now := time.Now()
	outside := makeInstallDirectory(t, base, "releases-other", now)
	a := makeInstallDirectory(t, root, "a", now)
	makeInstallDirectory(t, root, "b", now)
	nested := makeInstallDirectory(t, a, "nested", now)
	for _, active := range []string{"", outside, root, nested, filepath.Join(root, "missing")} {
		pruneOldReleases(root, active, 1)
		assertInstallDirectoryEntries(t, root, "a", "b")
	}
	pruneOldReleases(filepath.Join(base, "missing"), a, 2)
	pruneOldReleases(t.TempDir(), a, 2)
	assertInstallDirectoryEntries(t, outside, "payload")
}

func TestPruneOldReleasesDoesNotFollowEscapingSymlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "releases")
	now := time.Now()
	out := makeInstallDirectory(t, base, "outside", now)
	active := makeInstallDirectory(t, root, "active", now)
	older := makeInstallDirectory(t, root, "older", now.Add(-time.Hour))
	link := filepath.Join(root, "escape.tmp")
	if err := os.Symlink(filepath.Join("..", filepath.Base(out)), link); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if _, err := os.Lstat(link); os.IsNotExist(err) {
		t.Skipf("the symlink is unavailable after creation: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(older, "nested-link")); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	pruneOldReleases(root, link, 1)
	pruneOldReleases(alias+string(os.PathSeparator), filepath.Join(alias, "active"), 1)
	assertInstallDirectoryEntries(t, root, "active", "escape.tmp", "older")
	pruneOldReleases(root, active, 1)
	assertInstallDirectoryEntries(t, root, "active", "escape.tmp")
	assertInstallDirectoryEntries(t, out, "payload")
}

func TestPruneInstallStagesKeepsLiveInstallers(t *testing.T) {
	i := installation{root: t.TempDir()}
	old := time.Now().Add(-2 * legacyStageMaxAge)
	live := ".stage-" + strconv.Itoa(os.Getpid()) + "-live"
	makeInstallDirectory(t, i.root, live, old)
	makeInstallDirectory(t, i.root, ".install.legacy", old)
	makeInstallDirectory(t, i.root, ".stage-2147483647-interrupted", time.Now().Add(-time.Minute))
	const resumed = ".install.resumed"
	makeInstallDirectory(t, i.root, resumed, old)
	makeInstallDirectory(t, i.root, "keep", old)
	makeInstallDirectory(t, i.root, ".stage-recent", time.Now())
	i.pruneInstallStages(resumed)
	assertInstallDirectoryEntries(t, i.root, live, resumed, "keep", ".stage-recent")
	i.pruneInstallStages("")
	assertInstallDirectoryEntries(t, i.root, live, "keep", ".stage-recent")
}

func TestInstallCommitKeepsPIDWhenCurrentCannotBeRead(t *testing.T) {
	i := installation{root: t.TempDir()}
	if err := i.savePID(123); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(i.currentPath(), 0700); err != nil {
		t.Fatal(err)
	}
	next := installRelease{Path: filepath.Join(i.root, "releases", "next"), Node: filepath.Join(i.root, "node")}
	if err := i.commit(next, 456); err == nil {
		t.Fatal("commit succeeded with an unreadable current pointer")
	}
	pid, err := os.ReadFile(filepath.Join(i.root, "agent.pid"))
	if err != nil || string(pid) != "123\n" {
		t.Fatalf("failed commit changed the running PID: %q, %v", pid, err)
	}
	assertInstallDirectoryEntries(t, i.root, "agent.pid", filepath.Base(i.currentPath()))
}

func TestWindowsUpdateScriptRunsCleanupBeforeExtraction(t *testing.T) {
	h := &hub{installSite: "http://127.0.0.1:17880"}
	script := h.updateScriptWindows()
	last := -1
	for _, statement := range []string{
		"FetchAsset $binary $installer $agentHash; Verify $installer $agentHash",
		"& $installer setup -install-root $base -prune",
		"StageRuntime 'code' $codeHash",
		"StageRuntime 'deps' $depsHash",
		"FetchAsset 'pi-runtime.tar.gz' $tgz $runtimeHash; Verify $tgz $runtimeHash",
		"& tar.exe -xzf $tgz -C $stage",
		"Invoke-CheckedNative { $BindKey | & $installer @opts }",
	} {
		index := strings.Index(script, statement)
		if index <= last {
			t.Fatalf("generated update script is missing or misorders %q", statement)
		}
		last = index
	}
}
