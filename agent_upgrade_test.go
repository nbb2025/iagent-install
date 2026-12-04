package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testUpgradePlatform = &deviceInstallation{OS: runtime.GOOS, Arch: runtime.GOARCH}

func testUpgradeInstallation(t *testing.T) installation {
	t.Helper()
	if !testUpgradePlatform.supported() {
		t.Skip("requires a supported installer platform")
	}
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	} else {
		t.Setenv("HOME", home)
	}
	t.Setenv("IAGENT_WORKSPACE_ROOT", "")
	i := installation{
		root:     filepath.Join(home, "安装 Agent"),
		data:     filepath.Join(home, "Agent Data"),
		location: filepath.Join(home, ".iagent-browser", "installation"),
	}
	if err := i.saveLocation(); err != nil {
		t.Fatal(err)
	}
	return i
}

func testUpgradeRelease(i installation, binarySHA, runtimeSHA, node string) installRelease {
	name := binarySHA + "-" + runtimeSHA
	if runtime.GOOS == "windows" {
		name = binarySHA[:16] + "-" + runtimeSHA[:16]
	}
	return installRelease{Path: filepath.Join(i.root, "releases", name), Node: node}
}

func writeUpgradeFixture(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func testUpgradeManifest(binarySHA, runtimeSHA string) []byte {
	return fmt.Appendf(nil, "%s  %s\n%s  %s\n", binarySHA, testUpgradePlatform.binaryFilename(), runtimeSHA, runtimeArchive)
}

type upgradeArchiveEntry struct{ name, body, link string }

func testUpgradeArchive(t *testing.T, entries ...upgradeArchiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tarball := tar.NewWriter(gz)
	for _, entry := range entries {
		h := &tar.Header{Name: entry.name, Mode: 0700, Size: int64(len(entry.body)), Typeflag: tar.TypeReg}
		if entry.link != "" {
			h.Typeflag, h.Linkname = tar.TypeLink, entry.link
		}
		if err := tarball.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tarball, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testUpgradeFiles(t *testing.T, entries ...upgradeArchiveEntry) map[string][]byte {
	t.Helper()
	binary, archive := []byte("new verified Agent binary"), testUpgradeArchive(t, entries...)
	return map[string][]byte{
		testUpgradePlatform.binaryFilename(): binary,
		runtimeArchive:                       archive,
		"sha256.txt":                         testUpgradeManifest(digest(binary), digest(archive)),
	}
}

func testUpgradeDownloadHandler(files map[string][]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[strings.TrimPrefix(r.URL.Path, "/install/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}
}

func testUpgradeBinding(t *testing.T, i installation, settings agentSettings) (*store, *localBinding) {
	t.Helper()
	s, err := openStore(i.data)
	if err != nil {
		t.Fatal(err)
	}
	binding := &localBinding{identity: s.identity, owner: 7, settings: settings}
	if err := writeBinding(s, binding); err != nil {
		_ = s.lock.Unlock()
		t.Fatal(err)
	}
	return s, binding
}

func testUpgradePeer(t *testing.T, site string, client *http.Client, pin string) (*peer, installation, installRelease) {
	t.Helper()
	i := testUpgradeInstallation(t)
	s, binding := testUpgradeBinding(t, i, agentSettings{Web: site, Port: 17890, Certificate: pin})
	t.Cleanup(func() { _ = s.lock.Unlock() })
	current := testUpgradeRelease(i, strings.Repeat("a", 64), strings.Repeat("b", 64), filepath.Join(i.root, "node"))
	writeUpgradeFixture(t, current.Node, []byte("old Node executable"), 0700)
	writeUpgradeFixture(t, current.executable(), []byte("old Agent"), 0700)
	writeUpgradeFixture(t, current.entry(), []byte("old runtime"), 0600)
	if err := i.commit(current, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	a := &agent{
		ctx: ctx, store: s, web: site, webClient: client, id: binding.device(), owner: binding.owner, link: &socket{},
		control: &agentControl{
			stop:   cancel,
			status: instanceStatus{PID: os.Getpid(), Executable: current.executable(), Runtime: current.entry()},
		},
	}
	return &peer{a: a, ctx: ctx, active: "relay", user: binding.owner, validated: time.Now()}, i, current
}

func assertUpgradeKeepsAgent(t *testing.T, p *peer, i installation, current installRelease) {
	t.Helper()
	got, err := i.currentRelease()
	if err != nil || got != current {
		t.Fatalf("current release changed: %+v, %v", got, err)
	}
	pid, err := os.ReadFile(filepath.Join(i.root, "agent.pid"))
	if err != nil || string(pid) != strconv.Itoa(os.Getpid())+"\n" {
		t.Fatalf("Agent PID changed: %q, %v", pid, err)
	}
	if p.a.link == nil || p.a.ctx.Err() != nil {
		t.Fatal("running Agent was disconnected or stopped")
	}
	if _, err := p.call(rpc{Op: "diagnostics.ping"}, "relay"); err != nil {
		t.Fatalf("peer stopped responding: %v", err)
	}
	entries, err := os.ReadDir(i.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, staged := installStageSuffix(entry.Name()); staged {
			t.Fatalf("staging was not cleaned up: %s", entry.Name())
		}
	}
}

func TestAgentUpgradeUnmanagedAndOwnerChecks(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unmanaged or unauthorized Agent attempted a download")
		http.NotFound(w, r)
	}))
	defer h.Close()
	p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
	dev := p.a.control.status
	p.a.control.status.Executable = filepath.Join(t.TempDir(), "dev-agent")
	want := agentUpgradeReply{Status: "unsupported", Message: "当前 Agent 非安装脚本托管，请使用下方升级命令手动更新。"}
	if got, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err != nil || got != want {
		t.Fatalf("manual Agent response = %+v, %v", got, err)
	}
	p.a.control.status = dev
	p.a.control.status.Runtime = filepath.Join(t.TempDir(), "custom.mjs")
	if got, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err != nil || got != want {
		t.Fatalf("custom runtime response = %+v, %v", got, err)
	}
	p.a.control.status = dev
	p.user = 0
	if _, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err == nil {
		t.Fatal("unauthenticated peer could request an upgrade")
	}
	p.user = 8
	if _, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err == nil || !strings.Contains(err.Error(), "设备所属账号") {
		t.Fatalf("non-owner upgrade error = %v", err)
	}
	p.user = p.a.owner
	assertUpgradeKeepsAgent(t, p, i, current)
}

func TestAgentUpgradeUpToDateUsesRunningRelease(t *testing.T) {
	files := map[string][]byte{"sha256.txt": testUpgradeManifest(strings.Repeat("a", 64), strings.Repeat("b", 64))}
	h := httptest.NewServer(testUpgradeDownloadHandler(files))
	defer h.Close()
	p, i, running := testUpgradePeer(t, h.URL, h.Client(), "")
	query := rpc{Op: "agent.upgrade"}
	want := agentUpgradeReply{Status: "up_to_date", Release: running.id()}
	if got, err := p.call(query, "relay"); err != nil || got != want {
		t.Fatalf("up-to-date response = %+v, %v", got, err)
	}
	// An interrupted earlier installer can leave the pointer behind the live process.
	current := testUpgradeRelease(i, strings.Repeat("c", 64), strings.Repeat("d", 64), running.Node)
	writeUpgradeFixture(t, current.executable(), []byte("previous Agent"), 0700)
	if err := i.commit(current, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if got, err := p.call(query, "relay"); err != nil || got != want {
		t.Fatalf("response with stale current pointer = %+v, %v", got, err)
	}
	assertUpgradeKeepsAgent(t, p, i, current)
}

func TestAgentUpgradeRejectsBadDownloadsWithoutStopping(t *testing.T) {
	binary := testUpgradePlatform.binaryFilename()
	for _, tt := range []struct {
		name, badFile, errorText string
		replacement              []byte
		truncated                bool
	}{
		{name: "manifest HTTP error", badFile: "sha256.txt", errorText: "sha256.txt 失败（HTTP 404）"},
		{name: "malformed manifest", badFile: "sha256.txt", replacement: []byte("invalid manifest"), errorText: "sha256.txt 无效"},
		{name: "binary HTTP error", badFile: binary, errorText: binary + " 失败（HTTP 404）"},
		{name: "binary transfer interrupted", badFile: binary, truncated: true, errorText: "unexpected EOF"},
		{name: "binary checksum", badFile: binary, replacement: []byte("unexpected binary"), errorText: binary + " 的 SHA-256 校验失败"},
		{name: "runtime HTTP error", badFile: runtimeArchive, errorText: runtimeArchive + " 失败（HTTP 404）"},
		{name: "runtime checksum", badFile: runtimeArchive, replacement: []byte("unexpected runtime"), errorText: runtimeArchive + " 的 SHA-256 校验失败"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := testUpgradeFiles(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "new runtime"})
			if tt.replacement == nil {
				delete(files, tt.badFile)
			} else {
				files[tt.badFile] = tt.replacement
			}
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.truncated && r.URL.Path == "/install/"+tt.badFile {
					w.Header().Set("Content-Length", "100")
					_, _ = io.WriteString(w, "short body")
					return
				}
				testUpgradeDownloadHandler(files)(w, r)
			}))
			defer h.Close()
			p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
			_, err := p.call(rpc{Op: "agent.upgrade"}, "relay")
			if err == nil || !strings.Contains(err.Error(), tt.errorText) {
				t.Fatalf("upgrade error = %v, want %q", err, tt.errorText)
			}
			assertUpgradeKeepsAgent(t, p, i, current)
		})
	}
}

func TestAgentUpgradeRejectsUnsafeRuntimeAndCachedRelease(t *testing.T) {
	t.Run("archive escape", func(t *testing.T) {
		files := testUpgradeFiles(t, upgradeArchiveEntry{name: "runtime/../../current", body: "unsafe"})
		h := httptest.NewServer(testUpgradeDownloadHandler(files))
		defer h.Close()
		p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
		if _, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err == nil || !strings.Contains(err.Error(), "解包") {
			t.Fatalf("archive escape error = %v", err)
		}
		assertUpgradeKeepsAgent(t, p, i, current)
	})
	t.Run("cached release mismatch", func(t *testing.T) {
		files := testUpgradeFiles(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "new runtime"})
		h := httptest.NewServer(testUpgradeDownloadHandler(files))
		defer h.Close()
		p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
		next := testUpgradeRelease(i, digest(files[testUpgradePlatform.binaryFilename()]), digest(files[runtimeArchive]), current.Node)
		writeUpgradeFixture(t, next.executable(), []byte("wrong binary"), 0700)
		writeUpgradeFixture(t, next.entry(), []byte("new runtime"), 0700)
		if _, err := p.call(rpc{Op: "agent.upgrade"}, "relay"); err == nil || !strings.Contains(err.Error(), "已缓存的 Agent 版本内容") {
			t.Fatalf("cached release error = %v", err)
		}
		assertUpgradeKeepsAgent(t, p, i, current)
	})
}

func TestAgentUpgradeStagesVerifiedReleaseUsingPinnedHub(t *testing.T) {
	files := testUpgradeFiles(t,
		upgradeArchiveEntry{name: "runtime/engine", body: "paseo\n"},
		upgradeArchiveEntry{name: "./runtime/paseo.mjs", body: "new Paseo runtime"},
		upgradeArchiveEntry{name: "node_modules/example/link", link: "runtime/paseo.mjs"},
	)
	h := httptest.NewTLSServer(testUpgradeDownloadHandler(files))
	defer h.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.Certificate().Raw})
	client, err := workbenchClient(string(cert))
	if err != nil {
		t.Fatal(err)
	}
	p, i, current := testUpgradePeer(t, h.URL, client, string(cert))
	binary := files[testUpgradePlatform.binaryFilename()]
	next := testUpgradeRelease(i, digest(binary), digest(files[runtimeArchive]), current.Node)
	got, err := p.call(rpc{Op: "agent.upgrade"}, "relay")
	reply, ok := got.(agentUpgradeReply)
	if err != nil || !ok || reply.Status != "restarting" || reply.Release != next.id() || reply.handoff == nil {
		t.Fatalf("staged response = %+v, %v", got, err)
	}
	stage := reply.handoff.stage
	if filepath.Dir(stage) != i.root || installStagePID(filepath.Base(stage)) != os.Getpid() {
		t.Fatalf("stage is not protected by the running installer PID: %s", stage)
	}
	staged := installRelease{Path: filepath.Join(stage, "release")}
	helper := (installRelease{Path: stage}).executable()
	pemFile := filepath.Join(stage, "workbench.pem")
	for path, contents := range map[string][]byte{helper: binary, staged.executable(): binary, staged.entry(): []byte("new Paseo runtime"), pemFile: cert} {
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, contents) {
			t.Fatalf("invalid staged file %s: %v", path, err)
		}
	}
	entry, err := os.Stat(staged.entry())
	if err != nil {
		t.Fatal(err)
	}
	if link, err := os.Stat(filepath.Join(staged.Path, "node_modules", "example", "link")); err != nil || !os.SameFile(entry, link) {
		t.Fatalf("runtime hard link was not extracted: %v", err)
	}
	wantArgs := []string{helper, "setup", "-update", "-install-root", i.root, "-data", i.data, "-release", next.Path,
		"-staging-dir", stage, "-node", current.Node, "-web", h.URL, "-upgrade-from-pid", strconv.Itoa(os.Getpid()), "-ca", pemFile}
	if !reflect.DeepEqual(reply.handoff.cmd.Args, wantArgs) || reply.handoff.cmd.SysProcAttr == nil || reply.handoff.cmd.Process != nil {
		t.Fatalf("incorrect or prematurely started handoff: %+v", reply.handoff.cmd)
	}
	p.a.finishUpgrade(reply.handoff, io.ErrClosedPipe)
	assertUpgradeKeepsAgent(t, p, i, current)
	if !p.a.upgradeMu.TryLock() {
		t.Fatal("failed response left the upgrade guard locked")
	}
	p.a.upgradeMu.Unlock()
}

func TestAgentUpgradeSingleFlightAcrossPeers(t *testing.T) {
	started := make(chan struct{})
	resume := make(chan struct{})
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/install/sha256.txt" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		close(started)
		select {
		case <-resume:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer h.Close()
	defer close(resume)
	first, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
	second := &peer{a: first.a, ctx: first.ctx, active: "relay", user: first.user, validated: time.Now()}
	done := make(chan error, 1)
	go func() {
		_, err := first.call(rpc{Op: "agent.upgrade"}, "relay")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first peer did not begin staging")
	}
	if _, err := second.call(rpc{Op: "agent.upgrade"}, "relay"); err == nil || !strings.Contains(err.Error(), "正在升级") {
		t.Fatalf("concurrent upgrade did not fail fast: %v", err)
	}
	h.CloseClientConnections()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("interrupted download succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted download did not finish")
	}
	assertUpgradeKeepsAgent(t, first, i, current)
}

func TestAgentUpgradeStagesVerifiedComputerCompanion(t *testing.T) {
	name := testUpgradePlatform.computerBinaryFilename()
	if name == "" {
		t.Skip("companion is packaged on macOS and Windows")
	}
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("local-reuse=%t", reuse), func(t *testing.T) {
			files := testUpgradeFiles(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "verified runtime"})
			contents := []byte("verified companion binary")
			files[name] = contents
			files["sha256.txt"] = fmt.Appendf(files["sha256.txt"], "%s  %s\n", digest(contents), name)
			requested := make(chan bool, 1)
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if filepath.Base(r.URL.Path) == name {
					requested <- true
				}
				testUpgradeDownloadHandler(files)(w, r)
			}))
			defer h.Close()
			p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
			if reuse {
				writeUpgradeFixture(t, current.computerExecutable(), contents, 0700)
			}
			reply, err := p.a.prepareUpgrade(t.Context(), nil)
			if err != nil || reply.handoff == nil {
				t.Fatalf("upgrade did not stage: %+v %v", reply, err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(reply.handoff.stage) })
			build := installRelease{Path: filepath.Join(reply.handoff.stage, "release")}
			if !runtimeFileMatches(build.computerExecutable(), digest(contents)) || (len(requested) == 0) != reuse {
				t.Fatal("companion was not verified and staged using the expected source")
			}
			hashes := parseReleaseManifest(files["sha256.txt"])
			assetVersion := testUpgradePlatform.available(hashes)
			baseVersion := releaseID(hashes[testUpgradePlatform.binaryFilename()], runtimeReleaseDigest(hashes))
			if reply.Release != assetVersion || assetVersion == baseVersion || !strings.HasPrefix(build.computerExecutable(), i.root) {
				t.Fatalf("incorrect companion release identity: %s", reply.Release)
			}
		})
	}
}

func TestAgentUpgradeDownloadsOnlyChangedRuntimeParts(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrupt dependencies=%v", corrupt), func(t *testing.T) {
			files := testUpgradeFiles(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "legacy runtime"})
			binary := testUpgradePlatform.binaryFilename()
			files[binary] = []byte("old Agent")
			files[runtimeCodeArchive] = testUpgradeArchive(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "new code"})
			files[runtimeDepsArchive] = testUpgradeArchive(t, upgradeArchiveEntry{name: "node_modules/fixture/index.js", body: "verified dependency"})
			files["sha256.txt"] = fmt.Appendf(testUpgradeManifest(digest(files[binary]), digest(files[runtimeArchive])),
				"%s  %s\n%s  %s\n", digest(files[runtimeCodeArchive]), runtimeCodeArchive, digest(files[runtimeDepsArchive]), runtimeDepsArchive)
			downloaded := make(chan string, 8)
			h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloaded <- filepath.Base(r.URL.Path)
				testUpgradeDownloadHandler(files)(w, r)
			}))
			defer h.Close()
			p, i, current := testUpgradePeer(t, h.URL, h.Client(), "")
			archive := filepath.Join(i.root, runtimeDepsArchive)
			writeUpgradeFixture(t, archive, files[runtimeDepsArchive], 0600)
			if err := runtimeDeps.extract(t.Context(), archive, current.Path, digest(files[runtimeDepsArchive])); err != nil {
				t.Fatal(err)
			}
			if corrupt {
				writeUpgradeFixture(t, filepath.Join(current.Path, "node_modules", "fixture", "index.js"), []byte("modified"), 0600)
			}
			var progress []upgradeProgress
			reply, err := p.a.prepareUpgrade(t.Context(), func(value upgradeProgress) { progress = append(progress, value) })
			if err != nil {
				t.Fatal(err)
			}
			if reply.Status != "restarting" || reply.handoff == nil {
				t.Fatalf("upgrade did not stage: %+v", reply)
			}
			t.Cleanup(func() { _ = os.RemoveAll(reply.handoff.stage) })
			build := filepath.Join(reply.handoff.stage, "release")
			if !runtimeFileMatches((installRelease{Path: build}).executable(), digest(files[binary])) {
				t.Fatal("staged Agent digest changed")
			}
			dep, err := os.ReadFile(filepath.Join(build, "node_modules", "fixture", "index.js"))
			if err != nil || string(dep) != "verified dependency" {
				t.Fatalf("staged dependency = %q, %v", dep, err)
			}
			for _, marker := range []string{runtimeCode.marker, runtimeDeps.marker} {
				if _, err := os.Stat(filepath.Join(build, marker)); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			for len(downloaded) != 0 {
				calls = append(calls, <-downloaded)
			}
			expected := []string{"sha256.txt", runtimeCodeArchive}
			if corrupt {
				expected = append(expected, runtimeDepsArchive)
			}
			if !reflect.DeepEqual(calls, expected) {
				t.Fatalf("downloads = %v, want %v", calls, expected)
			}
			var got []string
			for _, event := range progress {
				if event.Reused {
					if event.DownloadedBytes != 0 || event.TotalBytes != 0 {
						t.Fatalf("reused component reported download bytes: %+v", event)
					}
					got = append(got, event.Component)
				}
			}
			want := []string{binary}
			if !corrupt {
				want = append(want, runtimeDepsArchive)
			}
			last := progress[len(progress)-1]
			if !reflect.DeepEqual(got, want) || last.Step != 9 || last.TotalSteps != 9 || last.Stage != "restart" {
				t.Fatalf("unexpected split runtime progress: %+v", progress)
			}
		})
	}
}

func TestUpgradeDownloadReportsIncrementalBytesWithoutContentLength(t *testing.T) {
	first, second := []byte("first chunk"), []byte("second chunk")
	intermediate := make(chan struct{})
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush() // Force a chunked response.
		timer := time.NewTimer(upgradeProgressInterval + 20*time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			_, _ = w.Write(first)
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
			return
		}
		select {
		case <-intermediate:
			_, _ = w.Write(second)
		case <-r.Context().Done():
		}
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var updates []upgradeProgress
	progress := upgradeProgressTracker{notify: func(value upgradeProgress) {
		updates = append(updates, value)
		if value.DownloadedBytes == int64(len(first)) {
			close(intermediate)
		}
	}}
	progress.advance("runtime", runtimeDepsArchive)
	a := agent{web: h.URL, webClient: h.Client()}
	if err := a.downloadVerifiedUpgradeFile(ctx, runtimeDepsArchive, filepath.Join(t.TempDir(), "part"),
		digest(append(first, second...)), 0600, &progress); err != nil {
		t.Fatal(err)
	}
	want := []int64{0, int64(len(first)), int64(len(first) + len(second))}
	if len(updates) != len(want) {
		t.Fatalf("unexpected byte updates: %+v", updates)
	}
	for i, count := range want {
		if updates[i].DownloadedBytes != count || updates[i].TotalBytes != 0 {
			t.Fatalf("unexpected chunk size or total: %+v", updates[i])
		}
	}
}

func TestProductionUpgradeUsesCNBAndRejectsChecksumMismatch(t *testing.T) {
	t.Setenv("IAGENT_CNB_BASE", "")
	t.Setenv("IAGENT_INSTALL_SOURCE", "")
	cnbBody := []byte("stale-cnb-payload")
	siteBody := []byte("verified-site-payload")
	var cnbHits, siteHits int
	cnbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent-darwin-arm64" {
			cnbHits++
			http.Redirect(w, r, "/cdn/agent-darwin-arm64", http.StatusFound)
			return
		}
		_, _ = w.Write(cnbBody)
	}))
	defer cnbServer.Close()
	siteServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHits++
		_, _ = w.Write(siteBody)
	}))
	defer siteServer.Close()

	prevBase := cnbInstallDownloadBase
	cnbInstallDownloadBase = cnbServer.URL
	t.Cleanup(func() { cnbInstallDownloadBase = prevBase })

	a := agent{
		web: "https://ai.iagent.dev",
		webClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Hostname() == "ai.iagent.dev" {
					cloned := req.Clone(req.Context())
					cloned.URL.Scheme = "http"
					cloned.URL.Host = strings.TrimPrefix(siteServer.URL, "http://")
					return http.DefaultTransport.RoundTrip(cloned)
				}
				return http.DefaultTransport.RoundTrip(req)
			}),
		},
	}

	dest1 := filepath.Join(t.TempDir(), "cnb-direct")
	if err := a.downloadVerifiedUpgradeFileWithCert(t.Context(), "", "agent-darwin-arm64", dest1, digest(cnbBody), 0600, &upgradeProgressTracker{}); err != nil {
		t.Fatalf("CNB verified download failed: %v", err)
	}
	if got, _ := os.ReadFile(dest1); string(got) != string(cnbBody) || cnbHits != 1 || siteHits != 0 {
		t.Fatalf("expected CNB direct hit: cnbHits=%d siteHits=%d", cnbHits, siteHits)
	}

	dest2 := filepath.Join(t.TempDir(), "cnb-mismatch")
	if err := a.downloadVerifiedUpgradeFileWithCert(t.Context(), "", "agent-darwin-arm64", dest2, digest(siteBody), 0600, &upgradeProgressTracker{}); err == nil {
		t.Fatal("expected CNB checksum mismatch to fail without workbench fallback")
	}
	if _, err := os.Stat(dest2); !os.IsNotExist(err) {
		t.Fatalf("expected mismatched file to be removed, stat err=%v", err)
	}
	if cnbHits != 2 || siteHits != 0 {
		t.Fatalf("expected no fallback to workbench: cnbHits=%d siteHits=%d", cnbHits, siteHits)
	}
}

func TestUpgradeDownloadsFromConfiguredSource(t *testing.T) {
	const binary = "agent-darwin-arm64"
	const production = "https://ai.iagent.dev"
	const custom = "https://workbench.example"
	const mirror = "https://release.example"
	for _, tt := range []struct {
		name, site, source, base, cert string
		wantCNB                        bool
	}{
		{name: "custom", site: custom},
		{name: "localhost", site: "http://127.0.0.1:17880"},
		{name: "lookalike", site: "https://ai.iagent.dev.example"},
		{name: "userinfo", site: "https://ai.iagent.dev:443@workbench.example"},
		{name: "HTTP", site: "http://ai.iagent.dev"},
		{name: "production", site: production, wantCNB: true},
		{name: "explicit CNB", site: custom, source: "cnb", wantCNB: true},
		{name: "custom CNB base", site: custom, base: mirror + "/", wantCNB: true},
		{name: "explicit site", site: production, source: "site", base: mirror},
		{name: "pinned workbench", site: production, cert: "pinned"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("IAGENT_INSTALL_SOURCE", tt.source)
			t.Setenv("IAGENT_CNB_BASE", tt.base)
			want := tt.site + "/install/" + binary
			if tt.wantCNB {
				base := cnbInstallDownloadBase
				if tt.base != "" {
					base = mirror
				}
				want = base + "/" + binary
			}
			var got string
			a := agent{web: tt.site, multiRelay: true, webClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					got = req.URL.String()
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(binary))}, nil
				}),
			}}
			err := a.downloadVerifiedUpgradeFileWithCert(t.Context(), tt.cert, binary, filepath.Join(t.TempDir(), binary),
				digest([]byte(binary)), 0600, &upgradeProgressTracker{})
			if err != nil || got != want {
				t.Fatalf("download from %q, want %q: %v", got, want, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstallerRuntimePartReuseAndArchiveScope(t *testing.T) {
	p, i, current := testUpgradePeer(t, "http://localhost", http.DefaultClient, "")
	stage := filepath.Join(i.root, ".stage-"+strconv.Itoa(p.a.control.status.PID)+"-part")
	build := filepath.Join(stage, "release")
	if err := os.MkdirAll(build, 0700); err != nil {
		t.Fatal(err)
	}
	archive := testUpgradeArchive(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: "new code"})
	hash := digest(archive)
	if err := stageInstallerRuntime(t.Context(), i, stage, "code", hash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(build, runtimeCode.marker)); !os.IsNotExist(err) {
		t.Fatal("cache miss must leave the marker absent")
	}
	cached := filepath.Join(stage, runtimeCodeArchive)
	writeUpgradeFixture(t, cached, archive, 0600)
	if err := runtimeCode.extract(t.Context(), cached, current.Path+"-bad", hash); err == nil {
		t.Fatal("extracting over an absent staging root succeeded")
	}
	if err := stageInstallerRuntime(t.Context(), i, stage, "code", hash); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile((installRelease{Path: build}).entry()); err != nil || string(data) != "new code" {
		t.Fatalf("staged code = %q, %v", data, err)
	}
	wrong := filepath.Join(stage, runtimeDepsArchive)
	writeUpgradeFixture(t, wrong, archive, 0600)
	if err := stageInstallerRuntime(t.Context(), i, stage, "deps", hash); err == nil || !strings.Contains(err.Error(), "无效路径") {
		t.Fatalf("wrong split archive scope error = %v", err)
	}
}

func TestStateUpgradeCapabilityRechecksInstallationAfterExpiry(t *testing.T) {
	p, i, _ := testUpgradePeer(t, "http://localhost", http.DefaultClient, "")
	a := p.a
	if !a.canSelfUpgrade() {
		t.Fatal("managed installation did not advertise upgrades")
	}
	if err := os.Remove(i.currentPath()); err != nil {
		t.Fatal(err)
	}
	if !a.canSelfUpgrade() {
		t.Fatal("state did not reuse the cached capability")
	}
	a.upgradeCapability.until = time.Now().Add(-time.Second)
	if a.canSelfUpgrade() {
		t.Fatal("state reused an expired capability after the installation changed")
	}
}

func TestManagedInstallNormalizesPathsAndRecoversMissingLocation(t *testing.T) {
	p, i, current := testUpgradePeer(t, "http://localhost", http.DefaultClient, "")
	writeUpgradeFixture(t, filepath.Join(current.Path, "runtime", "engine"), []byte(" \tpaseo\r\n"), 0600)
	writeUpgradeFixture(t, current.entry(), []byte("paseo runtime"), 0600)
	if filepath.Base(current.entry()) != "paseo.mjs" {
		t.Fatalf("entry = %s", current.entry())
	}
	status := p.a.control.status
	status.Runtime = current.entry()
	rootAlias, dataAlias := filepath.Join(t.TempDir(), "root"), filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(i.root, rootAlias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("directory symlink privileges unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Symlink(i.data, dataAlias); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(i.root, current.Path)
	if err != nil {
		t.Fatal(err)
	}
	alias := installRelease{Path: filepath.Join(rootAlias, relative)}
	status.Executable, status.Runtime = alias.executable(), alias.entry()
	if _, actual, err := resolveCurrentInstallation(status, dataAlias); err != nil || actual.id() != current.id() || actual.Node != current.Node {
		t.Fatalf("managed path aliases = %+v, %v", actual, err)
	}
	if err := os.Remove(i.location); err != nil {
		t.Fatal(err)
	}
	if _, actual, err := resolveCurrentInstallation(status, dataAlias); err != nil || actual.id() != current.id() {
		t.Fatalf("recoverable installation = %+v, %v", actual, err)
	}
	if err := os.Remove(i.currentPath()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveCurrentInstallation(status, dataAlias); err == nil || !strings.Contains(err.Error(), "installation_and_current_missing") {
		t.Fatalf("missing pointer should have a stable diagnostic, got %v", err)
	}
}
