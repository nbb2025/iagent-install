//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	if os.Getenv("IAGENT_TEST_UPGRADE_CHILD") == "1" {
		// Run the real CLI in the subprocess with locks isolated from the user's Agent.
		agentInstanceAddress = os.Getenv("IAGENT_TEST_UPGRADE_INSTANCE")
		agentSetupAddress = os.Getenv("IAGENT_TEST_UPGRADE_SETUP")
		main()
		return
	}
	os.Exit(m.Run())
}

type upgradeWireReply struct {
	ID       string            `json:"id"`
	Error    string            `json:"error"`
	Value    agentUpgradeReply `json:"value"`
	Progress []upgradeProgress `json:"-"`
}

func connectUpgradeBrowser(t *testing.T, ctx context.Context, site, device string) func(rpc) upgradeWireReply {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(site, "http")+"/wire", nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := wrap(conn)
	t.Cleanup(browser.close)
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := keysFor(private, device, "workspace", true)
	if err != nil {
		t.Fatal(err)
	}
	hello := packet{Kind: "client", Device: device, Pub: b64.EncodeToString(private.PublicKey().Bytes()), Token: "test-owner"}
	if err := browser.send(hello); err != nil {
		t.Fatal(err)
	}
	if ready, err := browser.read(ctx); err != nil || ready.Kind != "ready" {
		t.Fatalf("browser registration = %+v, %v", ready, err)
	}
	call := func(q rpc) upgradeWireReply {
		t.Helper()
		q.ID = randomID(8)
		data, err := pack(q)
		if err != nil {
			t.Fatal(err)
		}
		if err := browser.sendBox("", keys.seal(data)); err != nil {
			t.Fatalf("%s send: %v", q.Op, err)
		}
		var progress []upgradeProgress
		for {
			frame, err := browser.read(ctx)
			if err != nil || frame.Kind != "box" {
				t.Fatalf("%s receive: %s, %v", q.Op, frame.Kind, err)
			}
			ciphertext, err := b64.DecodeString(frame.Body)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := keys.open(ciphertext)
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				ID        string `json:"id"`
				Event     string `json:"event"`
				RequestID string `json:"requestId"`
			}
			if err := unpack(plain, &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Event == "agent.upgrade.progress" {
				if envelope.ID != "" {
					t.Fatal("progress events must not look like replies to older clients")
				}
				if envelope.RequestID != q.ID {
					continue
				}
				var event struct {
					Value upgradeProgress `json:"value"`
				}
				if err := unpack(plain, &event); err != nil {
					t.Fatal(err)
				}
				progress = append(progress, event.Value)
				continue
			}
			if envelope.ID != q.ID {
				continue
			}
			var reply upgradeWireReply
			if err := unpack(plain, &reply); err != nil {
				t.Fatal(err)
			}
			reply.Progress = progress
			return reply
		}
	}
	if auth := call(rpc{Op: "authorize", Token: hello.Token, ActivateSocket: true}); auth.Error != "" {
		t.Fatal(auth.Error)
	}
	return call
}

func upgradeInstanceStatus(ctx context.Context, i installation, port int) (instanceStatus, error) {
	var status instanceStatus
	raw, err := os.ReadFile(instanceTokenPath(i.data))
	if err != nil {
		return status, err
	}
	response, err := instanceRequest(ctx, port, string(raw), http.MethodGet, "/_iagent/instance")
	if err != nil {
		return status, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return status, fmt.Errorf("instance HTTP %d", response.StatusCode)
	}
	err = json.NewDecoder(response.Body).Decode(&status)
	return status, err
}

func TestAgentUpgradeHandoffReconnectsAndRollsBack(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node.js")
	}
	i := testUpgradeInstallation(t)
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()

	agentSocket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer agentSocket.Close()
	setupSocket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer setupSocket.Close()
	agentAddress, setupAddress := agentSocket.LocalAddr().String(), setupSocket.LocalAddr().String()
	t.Setenv("IAGENT_TEST_UPGRADE_CHILD", "1")
	t.Setenv("IAGENT_TEST_UPGRADE_INSTANCE", agentAddress)
	t.Setenv("IAGENT_TEST_UPGRADE_SETUP", setupAddress)
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	localSocket, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer localSocket.Close()
	port := localSocket.Addr().(*net.TCPAddr).Port
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "test-owner" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"id":7}}`)
	}))
	t.Cleanup(account.Close)
	base := filepath.Dir(i.root)
	registry, err := openRegistry(filepath.Join(base, "registry"))
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{api: newUpstream(account.URL), registry: registry, devices: map[string]*onlineDevice{},
		downloads: filepath.Join(base, "downloads")}
	site := httptest.NewServer(h.handler())
	t.Cleanup(site.Close)
	s, binding := testUpgradeBinding(t, i, agentSettings{Web: site.URL, API: account.URL, Port: port})
	if err := s.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	device := binding.device()
	registry.mu.Lock()
	err = registry.saveDevice(device, deviceRecord{Owner: binding.owner})
	registry.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(i.data, "device.json")
	beforeBinding, err := os.ReadFile(bindingPath)
	if err != nil {
		t.Fatal(err)
	}

	binary, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	binarySHA := digest(binary)
	const readyScript = "process.stdout.write(JSON.stringify({event:'ready'})+'\\n'); process.stdin.resume();\n"
	initial := testUpgradeRelease(i, binarySHA, strings.Repeat("a", 64), node)
	writeUpgradeFixture(t, initial.executable(), binary, 0700)
	writeUpgradeFixture(t, initial.entry(), []byte(readyScript), 0600)
	if err := i.commit(initial, os.Getpid()); err != nil {
		t.Fatal(err)
	}

	_ = agentSocket.Close()
	_ = setupSocket.Close()
	_ = localSocket.Close()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := waitFor(ctx, func() (bool, error) { return lockAvailable(setupAddress) }); err != nil {
			t.Errorf("installer did not finish: %v", err)
		}
		raw, err := os.ReadFile(instanceTokenPath(i.data))
		if err == nil {
			res, err := instanceRequest(ctx, port, string(raw), http.MethodPost, "/_iagent/stop")
			if err == nil {
				res.Body.Close()
			}
		}
		if err := waitFor(ctx, func() (bool, error) { return lockAvailable(agentAddress) }); err != nil {
			t.Errorf("Agent did not stop: %v", err)
		}
	})
	start := exec.CommandContext(ctx, initial.executable(), "installed-start", "-install-root", i.root, "-data", i.data)
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("start initial release: %v\n%s", err, out)
	}

	publish := func(script string) installRelease {
		t.Helper()
		archive := testUpgradeArchive(t, upgradeArchiveEntry{name: "runtime/pi.mjs", body: script})
		runtimeSHA := digest(archive)
		writeUpgradeFixture(t, filepath.Join(h.downloads, testUpgradePlatform.binaryFilename()), binary, 0600)
		writeUpgradeFixture(t, filepath.Join(h.downloads, runtimeArchive), archive, 0600)
		writeUpgradeFixture(t, filepath.Join(h.downloads, "sha256.txt"), testUpgradeManifest(binarySHA, runtimeSHA), 0600)
		return testUpgradeRelease(i, binarySHA, runtimeSHA, node)
	}
	waitForRelease := func(want installRelease, previousPID int, available string) instanceStatus {
		t.Helper()
		var status instanceStatus
		var current installRelease
		var listed []listedDevice
		var setupFree bool
		var statusErr, currentErr error
		var pid []byte
		wait, done := context.WithTimeout(ctx, 18*time.Second)
		defer done()
		err := waitFor(wait, func() (bool, error) {
			free, err := lockAvailable(setupAddress)
			setupFree = free
			if err != nil || !free {
				return false, err
			}
			current, currentErr = i.currentRelease()
			status, statusErr = upgradeInstanceStatus(wait, i, port)
			pid, _ = os.ReadFile(filepath.Join(i.root, "agent.pid"))
			if current != want || !status.Online || status.Device != device || status.PID == previousPID ||
				string(pid) != strconv.Itoa(status.PID)+"\n" || !samePath(status.Executable, want.executable()) {
				return false, nil
			}
			req, err := http.NewRequestWithContext(wait, http.MethodGet, site.URL+"/api/devices", nil)
			if err != nil {
				return false, err
			}
			req.Header.Set("Authorization", "Bearer test-owner")
			res, err := site.Client().Do(req)
			if err != nil {
				return false, err
			}
			defer res.Body.Close()
			listed = nil
			err = json.NewDecoder(res.Body).Decode(&listed)
			return res.StatusCode == http.StatusOK && err == nil && len(listed) == 1 && listed[0].Online &&
				listed[0].Installation != nil && listed[0].Installation.Release == want.id() &&
				listed[0].AvailableRelease == available, err
		})
		if err != nil {
			raw, _ := os.ReadFile(filepath.Join(i.root, "agent.log"))
			t.Fatalf("release %s did not reconnect: %v\nsetup free=%t current=%v (%v) instance=%+v (%v) pid=%q listed=%+v\n%s",
				want.id(), err, setupFree, current, currentErr, status, statusErr, pid, listed, raw)
		}
		return status
	}

	old := waitForRelease(initial, 0, "")
	target := publish(readyScript + "// upgraded runtime\n")
	call := connectUpgradeBrowser(t, ctx, site.URL, device)
	query := rpc{Op: "agent.upgrade"}
	artifact := filepath.Join(h.downloads, testUpgradePlatform.binaryFilename())
	writeUpgradeFixture(t, artifact, []byte("bad checksum"), 0600)
	if reply := call(query); !strings.Contains(reply.Error, "SHA-256 校验失败") ||
		len(reply.Progress) < 2 || reply.Progress[len(reply.Progress)-1].Stage != "binary" {
		t.Fatalf("checksum failure did not stop progress at the binary: %+v", reply)
	}
	if oldAfterFailure, err := upgradeInstanceStatus(ctx, i, port); err != nil || oldAfterFailure != old {
		t.Fatalf("failed download changed the Agent: %+v, %v", oldAfterFailure, err)
	}
	writeUpgradeFixture(t, artifact, binary, 0600)
	reply := call(query)
	if reply.Error != "" || reply.Value.Status != "restarting" || reply.Value.Release != target.id() {
		t.Fatalf("missing restarting reply: %+v", reply)
	}
	wantStages := []string{"manifest", "binary", "runtime", "extract", "verify", "install", "restart"}
	var step int
	var sawBinaryBytes, sawRuntimeBytes bool
	for _, progress := range reply.Progress {
		if progress.Step < step || progress.Step > step+1 || progress.Step < 1 || progress.Step > len(wantStages) ||
			progress.Stage != wantStages[progress.Step-1] || (progress.Step > 1 && progress.TotalSteps != len(wantStages)) {
			t.Fatalf("unexpected progress sequence: %+v", reply.Progress)
		}
		step = progress.Step
		if progress.Stage == "binary" && progress.DownloadedBytes == int64(len(binary)) && progress.TotalBytes == progress.DownloadedBytes {
			sawBinaryBytes = true
		}
		if progress.Stage == "runtime" && progress.DownloadedBytes > 0 && progress.TotalBytes == progress.DownloadedBytes {
			sawRuntimeBytes = true
		}
	}
	if step != len(wantStages) || !sawBinaryBytes || !sawRuntimeBytes {
		t.Fatalf("upgrade did not report all stages and byte counts: %+v", reply.Progress)
	}
	upgraded := waitForRelease(target, old.PID, target.id())
	call = connectUpgradeBrowser(t, ctx, site.URL, device)
	if reply := call(query); reply.Error != "" || reply.Value.Status != "up_to_date" || reply.Value.Release != target.id() {
		t.Fatalf("upgraded Agent did not report current release: %+v", reply)
	}
	broken := publish("process.exit(1);\n")
	if reply := call(query); reply.Error != "" || reply.Value.Status != "restarting" || reply.Value.Release != broken.id() {
		t.Fatalf("missing restarting reply before failed startup: %+v", reply)
	}
	waitForRelease(target, upgraded.PID, broken.id())
	if raw, err := os.ReadFile(bindingPath); err != nil || !bytes.Equal(raw, beforeBinding) {
		t.Fatalf("takeover or rollback changed the saved binding: %v", err)
	}
}
