package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"
)

const bridgeTestOwner = 42
const bridgeTestToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func bridgeTestReceive[T any](t *testing.T, receiver <-chan T) T {
	t.Helper()
	select {
	case value := <-receiver:
		return value
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for bridge test fixture")
		var zero T
		return zero
	}
}

func bridgeTestJSON(t *testing.T, raw []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

func bridgeTestKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func bridgeTestReadFrame(t *testing.T, conn net.Conn, value any) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	raw, err := readBridgeFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	bridgeTestJSON(t, raw, value)
}

func bridgeTestWriteFrame(t *testing.T, conn net.Conn, value any) {
	t.Helper()
	frame, err := bridgeFrame(value)
	if err == nil {
		err = conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
	}
	if err == nil {
		err = bridgeWrite(conn, frame)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func bridgeTestListen(t *testing.T) (net.Listener, string) {
	t.Helper()
	network, address := "tcp", "127.0.0.1:0"
	if runtime.GOOS != "windows" {
		network = "unix"
		dir, err := os.MkdirTemp("", "iab-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		address = filepath.Join(dir, "main.sock")
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, network
}

func bridgeTestAccept(t *testing.T, listener net.Listener) net.Conn {
	t.Helper()
	type deadlines interface{ SetDeadline(time.Time) error }
	if err := listener.(deadlines).SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

type bridgeTestOutput chan []byte

func (out bridgeTestOutput) Write(p []byte) (int, error) {
	out <- bytes.Clone(p)
	return len(p), nil
}

func (out bridgeTestOutput) next(t *testing.T, kind string) map[string]any {
	t.Helper()
	var value map[string]any
	bridgeTestJSON(t, bridgeTestReceive(t, out), &value)
	if value["type"] != kind {
		t.Fatalf("expected stdout %q, got %#v", kind, value)
	}
	return value
}

func TestBridgeFramesAndContract(t *testing.T) {
	raw, err := os.ReadFile("testdata/pi-desktop-bridge-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Version      int
		Capabilities []string
		ErrorCodes   []string
		Framing      struct{ MaxFrameBytes, HelloDeadlineMs int }
		IPC          struct {
			Hello              bridgeHello
			HelloOK            bridgeHelloOK
			HistoryWatchResult bridgeResult
		}
		Web struct {
			HistoryWatch struct {
				Value struct{ Digest string }
			}
		}
	}
	bridgeTestJSON(t, raw, &fixture)
	legacyCapabilities := slices.DeleteFunc(slices.Clone(bridgeV1Capabilities), func(capability string) bool {
		return capability == "terminal.pty" || capability == "subagents.v1"
	})
	if fixture.Version != bridgeProtocol || fixture.Framing.MaxFrameBytes != bridgeFrameMax ||
		fixture.Framing.HelloDeadlineMs != int(bridgeHandshakeTimeout.Milliseconds()) ||
		!slices.Equal(fixture.Capabilities, legacyCapabilities) || !slices.Equal(fixture.IPC.HelloOK.Capabilities, legacyCapabilities) ||
		!slices.Equal(fixture.ErrorCodes, []string{"INVALID_ARGUMENT", "NOT_FOUND", "FORBIDDEN", "CONFLICT", "BUSY",
			"UNSUPPORTED", "STALE", "DESKTOP_UNAVAILABLE", "MODEL_NOT_CONFIGURED"}) {
		t.Fatalf("fixture does not match the v1 protocol: %+v", fixture)
	}
	page, err := bridgeHistoryPage(fixture.IPC.HistoryWatchResult.Value)
	if err != nil || page.digest() != fixture.Web.HistoryWatch.Value.Digest {
		t.Fatalf("history digest mismatch: %s, %v", page.digest(), err)
	}
	for _, value := range []any{fixture.IPC.Hello, map[string]string{"text": "项目"}} {
		framed, err := bridgeFrame(value)
		if err != nil || int(binary.BigEndian.Uint32(framed[:4])) != len(framed)-4 {
			t.Fatalf("incorrect length prefix: %v", err)
		}
		read, err := readBridgeFrame(iotest.OneByteReader(bytes.NewReader(framed)))
		if err != nil || !bytes.Equal(read, framed[4:]) {
			t.Fatalf("could not read a fragmented frame: %v", err)
		}
	}
	var header [4]byte
	for _, length := range []uint32{0, bridgeFrameMax + 1, ^uint32(0)} {
		binary.BigEndian.PutUint32(header[:], length)
		if _, err := readBridgeFrame(bytes.NewReader(header[:])); !errors.Is(err, errBridgeFrameSize) {
			t.Fatalf("length %d returned %v without rejecting the header", length, err)
		}
	}
	if _, err := bridgeFrame(strings.Repeat("x", bridgeFrameMax)); !errors.Is(err, errBridgeFrameSize) {
		t.Fatalf("oversized output: %v", err)
	}
	frame, err := bridgeFrame(strings.Repeat("x", bridgeFrameMax-2))
	if err != nil || len(frame) != bridgeFrameMax+4 {
		t.Fatalf("maximum valid frame: %d bytes, %v", len(frame), err)
	}
	var decode map[string]any
	if err := decodeBridgeObject([]byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}'}, &decode); err == nil {
		t.Fatal("invalid frame UTF-8 accepted")
	}
}

func TestBridgeHandshakeAuthenticationAndTimeout(t *testing.T) {
	for _, test := range []struct {
		name string
		body any
		code string
	}{
		{"ready", bridgeHelloOK{Type: "hello.ok", IPCVersion: 1, Capabilities: []string{"history.v2"}}, ""},
		{"denied", map[string]string{"type": "hello.error"}, "DESKTOP_UNAVAILABLE"},
		{"version", bridgeHelloOK{Type: "hello.ok", IPCVersion: 2, Capabilities: []string{}}, "UNSUPPORTED"},
		{"timeout", nil, "DESKTOP_UNAVAILABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, network := bridgeTestListen(t)
			config := bridgeBootstrap{Transport: network, Address: listener.Addr().String(), Token: bridgeTestToken,
				Generation: "current", OwnerID: bridgeTestOwner, DeviceID: "bound-device"}
			if err := config.validate(); err != nil {
				t.Fatal(err)
			}
			type result struct {
				client *bridgeIPC
				caps   []string
				err    error
			}
			finished := make(chan result, 1)
			go func() {
				client, caps, err := connectBridgeIPC(t.Context(), config, 200*time.Millisecond)
				finished <- result{client, caps, err}
			}()
			conn := bridgeTestAccept(t, listener)
			var hello bridgeHello
			bridgeTestReadFrame(t, conn, &hello)
			expected := bridgeHello{Type: "hello", IPCMin: 1, IPCMax: 1, Authorization: "Bearer " + config.Token,
				Generation: config.Generation, OwnerID: config.OwnerID, DeviceID: config.DeviceID, BridgeVersion: companionVersion()}
			if hello != expected {
				t.Fatalf("unexpected hello: %+v", hello)
			}
			if test.body != nil {
				bridgeTestWriteFrame(t, conn, test.body)
			}
			value := bridgeTestReceive(t, finished)
			if test.code == "" {
				if value.err != nil || !slices.Equal(value.caps, []string{"history.v2"}) {
					t.Fatalf("handshake result: %+v", value)
				}
				_ = value.client.conn.Close()
			} else if value.err == nil || bridgeError(value.err).Code != test.code {
				t.Fatalf("expected %s, got %+v", test.code, value)
			}
		})
	}
	for _, token := range []string{bridgeTestToken, base64.RawURLEncoding.EncodeToString(make([]byte, 32)), base64.StdEncoding.EncodeToString(make([]byte, 32))} {
		if !bridgeToken(token) {
			t.Errorf("rejected 32-byte token in valid encoding")
		}
	}
	for _, token := range []string{"secret", strings.Repeat("z", 64), bridgeTestToken + "\n", base64.RawURLEncoding.EncodeToString(make([]byte, 32)) + "\n"} {
		if bridgeToken(token) {
			t.Errorf("accepted invalid token")
		}
	}
	network := bridgeBootstrap{Transport: "tcp", Address: "127.0.0.2:4000", Token: bridgeTestToken, OwnerID: bridgeTestOwner, DeviceID: "id", Generation: "current"}
	if err := network.validate(); err == nil {
		t.Fatal("non-loopback TCP address accepted")
	}
}

func TestBridgeEnrollmentStdinAndLock(t *testing.T) {
	dir := t.TempDir()
	ticket := bridgeTestKey(t)
	key := "iac_" + b64.EncodeToString(ticket.PublicKey().Bytes()) + "." + strings.Repeat("s", 32)
	requests := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Device string
			Owner  int64
			Proof  string
		}
		if r.Method != "POST" || r.URL.Path != "/site-api/coding/device-key/redeem" ||
			r.Header.Get("Authorization") != "Bearer "+key || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "invalid redemption", http.StatusBadRequest)
			return
		}
		channel, err := keysFor(ticket, body.Device, "enrollment", true)
		if err != nil {
			http.Error(w, "invalid enrollment proof key", http.StatusBadRequest)
			return
		}
		proof, err := b64.DecodeString(body.Proof)
		if err != nil {
			http.Error(w, "invalid proof encoding", http.StatusBadRequest)
			return
		}
		answer, err := channel.open(proof)
		if err != nil || string(answer) != key {
			http.Error(w, "invalid proof", http.StatusForbidden)
			return
		}
		requests <- map[string]any{"device": body.Device, "owner": body.Owner}
		jsonReply(w, 200, map[string]any{"owner": bridgeTestOwner, "settings": map[string]any{"multiRelay": true}})
	}))
	defer server.Close()
	input, writer := io.Pipe()
	defer writer.Close()
	out := make(bridgeTestOutput, 4)
	finished := make(chan error, 1)
	go func() {
		finished <- bridgeCLI(t.Context(), "enroll", []string{"--data", dir, "--pi-desktop", "--server", server.URL}, input, out)
	}()
	identity := out.next(t, "identity")
	if identity["deviceId"] == "" || identity["bridgeVersion"] != companionVersion() || len(identity) != 3 {
		t.Fatalf("invalid identity: %#v", identity)
	}
	if locked, err := bridgeStore(dir); !errors.Is(err, errDeviceStoreBusy) {
		if locked != nil {
			_ = locked.lock.Close()
		}
		t.Fatalf("enrollment did not hold the data lock: %v", err)
	}
	if err := json.NewEncoder(writer).Encode(map[string]string{"key": key, "owner": "42"}); err != nil {
		t.Fatal(err)
	}
	request := bridgeTestReceive(t, requests)
	if request["device"] != identity["deviceId"] || request["owner"] != int64(bridgeTestOwner) {
		t.Fatalf("incorrect redemption payload: %#v", request)
	}
	enrolled := out.next(t, "enrolled")
	if enrolled["deviceId"] != identity["deviceId"] || enrolled["owner"] != float64(bridgeTestOwner) {
		t.Fatalf("incorrect enrollment result: %#v", enrolled)
	}
	if err := bridgeTestReceive(t, finished); err != nil {
		t.Fatal(err)
	}
	storage, err := bridgeStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if storage.get("bridgeServer") != server.URL || storage.get("deviceKind") != desktopKind || storage.deviceID() != identity["deviceId"] {
		t.Fatal("binding was not persisted with the announced identity")
	}
	_ = storage.lock.Close()
	body, _ := json.Marshal(map[string]any{"key": key, "owner": 99, "server": server.URL})
	var rejected bytes.Buffer
	if err := bridgeCLI(t.Context(), "enroll", []string{"--data", dir}, bytes.NewReader(body), &rejected); err == nil ||
		!strings.Contains(rejected.String(), "FORBIDDEN") || strings.Contains(rejected.String(), key) {
		t.Fatalf("cross-owner enrollment result: %q, %v", rejected.String(), err)
	}
	select {
	case <-requests:
		t.Fatal("another owner was sent to the control plane")
	default:
	}
	standalone := t.TempDir()
	s, err := openStore(standalone)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.putAll(map[string]string{"owner": "42", "connection": "{}"}); err != nil {
		t.Fatal(err)
	}
	_ = s.lock.Close()
	if _, err := bridgeStore(standalone); err == nil || bridgeError(err).Code != "FORBIDDEN" {
		t.Fatalf("allowed standalone device storage: %v", err)
	}
}

type bridgeTestRegistration struct {
	link *socket
	data map[string]any
}

type bridgeHarness struct {
	t             *testing.T
	dir           string
	device        string
	main          net.Conn
	input         *io.PipeWriter
	out           bridgeTestOutput
	finished      chan error
	registrations chan bridgeTestRegistration
	relay         *socket
}

func startBridgeHarness(t *testing.T, capabilities []string) *bridgeHarness {
	t.Helper()
	h := &bridgeHarness{t: t, dir: t.TempDir(), out: make(bridgeTestOutput, 32),
		finished: make(chan error, 1), registrations: make(chan bridgeTestRegistration, 4)}
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		link := wrap(conn)
		if r.Header.Get("X-Iagent-Relay-Probe") == "1" {
			defer link.close()
			_ = link.send(packet{Kind: "probe"})
			return
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, raw, err := conn.Read(ctx)
		var registration map[string]any
		if err != nil || json.Unmarshal(raw, &registration) != nil {
			link.close()
			return
		}
		dev, _ := registration["device"].(string)
		if err := proveWireDevice(ctx, link, dev); err != nil || link.send(packet{Kind: "ready"}) != nil {
			link.close()
			return
		}
		h.registrations <- bridgeTestRegistration{link, registration}
	}))
	t.Cleanup(relay.Close)
	host, rawPort, err := net.SplitHostPort(relay.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	pin := sha256.Sum256(relay.Certificate().RawSubjectPublicKeyInfo)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/site-api/coding/relays":
			jsonReply(w, 200, []agentRelayAddress{{ID: "fixture-relay", Host: host, Port: port, TLSPin: "sha256//" + base64.StdEncoding.EncodeToString(pin[:])}})
		case "/api/v1/auth/me":
			owner := bridgeTestOwner
			if r.Header.Get("Authorization") != "Bearer owner" {
				owner++
			}
			jsonReply(w, 200, map[string]any{"code": 0, "data": map[string]int{"id": owner}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(control.Close)
	storage, err := bridgeStore(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.putAll(map[string]string{"owner": "42", "bridgeServer": control.URL, "deviceKind": desktopKind}); err != nil {
		t.Fatal(err)
	}
	h.device = storage.deviceID()
	_ = storage.lock.Close()
	listener, network := bridgeTestListen(t)
	input, writer := io.Pipe()
	h.input = writer
	t.Cleanup(func() { _ = writer.Close() })
	go func() { h.finished <- bridgeCLI(t.Context(), "bridge", []string{"--data", h.dir}, input, h.out) }()
	bootstrap := bridgeBootstrap{Transport: network, Address: listener.Addr().String(), Token: bridgeTestToken,
		OwnerID: bridgeTestOwner, DeviceID: h.device, Generation: "current"}
	if err := json.NewEncoder(writer).Encode(bootstrap); err != nil {
		t.Fatal(err)
	}
	h.main = bridgeTestAccept(t, listener)
	var hello bridgeHello
	bridgeTestReadFrame(t, h.main, &hello)
	if hello.DeviceID != h.device || hello.Generation != "current" || hello.Authorization != "Bearer "+bridgeTestToken {
		t.Fatalf("invalid companion IPC hello: %+v", hello)
	}
	bridgeTestWriteFrame(t, h.main, bridgeHelloOK{Type: "hello.ok", IPCVersion: 1, Capabilities: capabilities})
	if got := h.out.next(t, "status"); got["state"] != "connecting" {
		t.Fatalf("unexpected initial status: %#v", got)
	}
	registration := bridgeTestReceive(t, h.registrations)
	if installation, present := registration.data["installation"]; !present || installation != nil ||
		registration.data["kind"] != "agent" || registration.data["device"] != h.device ||
		registration.data["owner"] != float64(bridgeTestOwner) || registration.data["remoteRevoke"] != true {
		t.Fatalf("unexpected relay registration: %#v", registration.data)
	}
	h.relay = registration.link
	t.Cleanup(h.relay.close)
	if ready := h.out.next(t, "ready"); ready["relay"] != "fixture-relay" || ready["deviceId"] != h.device {
		t.Fatalf("invalid ready: %#v", ready)
	}
	if got := h.out.next(t, "status"); got["state"] != "ready" {
		t.Fatalf("unexpected status: %#v", got)
	}
	return h
}

func (h *bridgeHarness) request(op string) bridgeRequest {
	h.t.Helper()
	var req bridgeRequest
	bridgeTestReadFrame(h.t, h.main, &req)
	if req.Type != "request" || (op != "" && req.Op != op) || req.Generation != "current" || req.ID == "" ||
		req.Peer.OwnerID != bridgeTestOwner || req.Peer.PeerID != "browser-1" {
		h.t.Fatalf("unexpected Main request: %#v", req)
	}
	return req
}

func (h *bridgeHarness) result(req bridgeRequest, value any) {
	h.t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		h.t.Fatal(err)
	}
	bridgeTestWriteFrame(h.t, h.main, bridgeResult{Type: "result", ID: req.ID, Value: raw})
}

func (h *bridgeHarness) event(generation string, seq int64, event string, value any) {
	h.t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		h.t.Fatal(err)
	}
	bridgeTestWriteFrame(h.t, h.main, bridgeEvent{Type: "event", Generation: generation, Stream: "peer:browser-1",
		Seq: seq, Event: event, Value: raw})
}

type bridgeTestPeer struct {
	harness *bridgeHarness
	id      string
	keys    channelKeys
}

func (h *bridgeHarness) join(id string) bridgeTestPeer {
	h.t.Helper()
	private := bridgeTestKey(h.t)
	keys, err := keysFor(private, h.device, "workspace", true)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.relay.send(packet{Kind: "join", Peer: id, Pub: b64.EncodeToString(private.PublicKey().Bytes())}); err != nil {
		h.t.Fatal(err)
	}
	return bridgeTestPeer{h, id, keys}
}

func (p bridgeTestPeer) send(value map[string]any) {
	p.harness.t.Helper()
	raw, err := pack(value)
	if err == nil {
		err = p.harness.relay.sendBox(p.id, p.keys.seal(raw))
	}
	if err != nil {
		p.harness.t.Fatal(err)
	}
}

func (p bridgeTestPeer) next() map[string]any {
	t := p.harness.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	frame, err := p.harness.relay.read(ctx)
	if err != nil || frame.Kind != "box" || frame.Peer != p.id {
		t.Fatalf("invalid Web RPC response %s/%s: %v", frame.Kind, frame.Peer, err)
	}
	sealed, err := b64.DecodeString(frame.Body)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := p.keys.open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := unpack(raw, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func (p bridgeTestPeer) reply(id string) map[string]any {
	p.harness.t.Helper()
	for {
		reply := p.next()
		if reply["id"] == id {
			return reply
		}
		if reply["id"] != nil {
			p.harness.t.Fatalf("waiting for %s, received %#v", id, reply)
		}
	}
}

func (p bridgeTestPeer) expectCode(id, code string) {
	p.harness.t.Helper()
	reply := p.reply(id)
	problem, _ := reply["error"].(map[string]any)
	if problem["code"] != code {
		p.harness.t.Fatalf("want %s for %s, got %#v", code, id, reply)
	}
}

func (p bridgeTestPeer) authorize(client []string) map[string]any {
	p.harness.t.Helper()
	args := map[string]any{"id": "auth", "op": "authorize", "token": "owner", "activateSocket": true, "bridgeProtocol": 1}
	if client != nil {
		args["clientCapabilities"] = client
	}
	p.send(args)
	reply := p.reply("auth")
	value, ok := reply["value"].(map[string]any)
	if !ok || value["deviceKind"] != "pi-desktop" || value["engine"] != "pi-desktop" || value["modelMode"] != "desktop-config" ||
		value["bridgeVersion"] != companionVersion() || value["route"] != "relay" {
		p.harness.t.Fatalf("invalid authorize response: %#v", reply)
	}
	return value
}

func (h *bridgeHarness) stopped() {
	h.t.Helper()
	if got := h.out.next(h.t, "status"); got["state"] != "stopped" {
		h.t.Fatalf("expected stopped status, got %#v", got)
	}
	if err := bridgeTestReceive(h.t, h.finished); err != nil {
		h.t.Fatal(err)
	}
	s, err := bridgeStore(h.dir)
	if err != nil {
		h.t.Fatalf("bridge did not release device lock: %v", err)
	}
	_ = s.lock.Close()
}

func (h *bridgeHarness) shutdown() {
	h.t.Helper()
	bridgeTestWriteFrame(h.t, h.main, map[string]any{"type": "request", "id": "shutdown", "op": "shutdown", "generation": "current"})
	var reply bridgeResult
	bridgeTestReadFrame(h.t, h.main, &reply)
	if reply.ID != "shutdown" || reply.Type != "result" || string(reply.Value) != "null" || reply.Error != nil {
		h.t.Fatalf("invalid shutdown response: %+v", reply)
	}
	h.stopped()
}

func TestBridgeRPCNegotiationAndForwarding(t *testing.T) {
	mainCaps := append(slices.Clone(bridgeV1Capabilities), "unused.capability", "sessions.list")
	h := startBridgeHarness(t, mainCaps)
	p := h.join("browser-1")
	p.send(map[string]any{"id": "forbidden", "op": "authorize", "token": "other", "activateSocket": true})
	p.expectCode("forbidden", "FORBIDDEN")
	p.send(map[string]any{"id": "incompatible", "op": "authorize", "token": "owner", "bridgeProtocol": 9})
	p.expectCode("incompatible", "UNSUPPORTED")
	value := p.authorize([]string{"sessions.list", "turn.send", "model.desktop-config", "unused.capability",
		"approval.tool", "approval.ask", "media.upload", "turn.steer", "turn.stop"})
	want := []string{"sessions.list", "turn.send", "turn.steer", "turn.stop", "approval.tool", "approval.ask",
		"media.upload", "model.desktop-config"}
	if !reflect.DeepEqual(value["capabilities"], bridgeTestValues(want)) ||
		len(bridgeIntersection(mainCaps, []string{})) != 0 ||
		len(bridgeIntersection([]string{"sessions.list"}, []string{"terminal.pty", "subagents.v1"})) != 0 ||
		!slices.Equal(bridgeIntersection(mainCaps, nil), bridgeV1Capabilities) {
		t.Fatalf("incorrect negotiated capabilities: %#v", value["capabilities"])
	}

	p.send(map[string]any{"id": "state", "op": "state", "peer": map[string]int{"ownerId": 99},
		"generation": "forged", "token": "do-not-forward", "rootPath": "/private/root", "ownerId": 99})
	p.send(map[string]any{"id": "list", "op": "sessions.list", "project": "current"})
	first, second := h.request(""), h.request("")
	requests := map[string]bridgeRequest{first.Op: first, second.Op: second}
	if len(requests["state"].Params.(map[string]any)) != 0 || requests["sessions.list"].Params.(map[string]any)["project"] != "current" {
		t.Fatalf("unsafe or missing IPC params: %#v", requests)
	}
	h.result(second, bridgeTestRPCValue(second.Op))
	if got := p.next(); got["id"] != bridgeTestReplyID(second.Op) {
		t.Fatalf("responses did not multiplex independently: %#v", got)
	}
	h.result(first, bridgeTestRPCValue(first.Op))
	reply := p.reply(bridgeTestReplyID(first.Op))
	if first.Op == "state" {
		state := reply["value"].(map[string]any)
		if !reflect.DeepEqual(state["capabilities"], bridgeTestValues(want)) || state["rootPath"] != nil ||
			state["terminalList"] != nil || state["terminalCommands"] != nil ||
			state["deviceKind"] != desktopKind || state["modelMode"] != "desktop-config" {
			t.Fatalf("bad bridge state: %#v", state)
		}
	}
	for _, op := range []string{"projects", "send", "choose", "session.steer", "chat.stop",
		"command.decide", "ask_user", "media.upload.begin", "media.upload.chunk", "media.upload.finish", "media.upload.abort"} {
		args := map[string]any{"id": op, "op": op, "chat": "chat-1", "text": "answer", "decision": "d1", "allow": true,
			"name": "other", "expectedTurnId": "turn-1", "data": "YQ==", "offset": 42}
		if op == "choose" {
			args["providerId"], args["modelId"] = "desktop-provider", "desktop-model"
		}
		if op == "ask_user" {
			args["answers"] = [][]string{{"yes", "alternative"}, nil, {}}
		}
		p.send(args)
		req := h.request(op)
		params := req.Params.(map[string]any)
		if params["chat"] != "chat-1" || params["expectedTurnId"] != "turn-1" || params["offset"] != float64(42) {
			t.Fatalf("incomplete %s parameters: %+v", op, params)
		}
		if (op == "choose" || op == "send") && params["modelMode"] != "desktop-config" {
			t.Fatalf("missing desktop model mode: %+v", params)
		}
		if op == "ask_user" && !reflect.DeepEqual(params["answers"], []any{[]any{"yes", "alternative"}, nil, []any{}}) {
			t.Fatalf("multi-question answers changed: %#v", params["answers"])
		}
		if op == "command.decide" && (params["allow"] != true || params["decision"] != "d1" || params["name"] != "other" || params["text"] != "answer") {
			t.Fatalf("legacy approval fields changed: %+v", params)
		}
		if op == "choose" {
			if params["providerId"] != "desktop-provider" || params["model"] != "desktop-model" || params["modelId"] != "desktop-model" {
				t.Fatalf("desktop model selection was not passed through: %+v", params)
			}
			bridgeTestWriteFrame(t, h.main, bridgeResult{Type: "result", ID: req.ID,
				Error: newBridgeError("MODEL_NOT_CONFIGURED", "Configure a desktop model")})
			p.expectCode(op, "MODEL_NOT_CONFIGURED")
		} else {
			h.result(req, map[string]bool{"ok": true})
			if got := p.reply(op); got["error"] != nil {
				t.Fatalf("forwarding %s failed: %+v", op, got)
			}
		}
	}
	for _, op := range []string{"terminal.open", "subagents.snapshot", "agent.upgrade", "git.checkout", "git.prStatus",
		"worktree.create", "scripts.list", "extensions.list", "sessions.create", "workspace.resolveRoot", "shutdown"} {
		p.send(map[string]any{"id": op, "op": op})
		p.expectCode(op, "UNSUPPORTED")
	}
	p.send(map[string]any{"id": "bad-steer", "op": "session.steer"})
	p.expectCode("bad-steer", "INVALID_ARGUMENT")
	h.shutdown()
}

func TestBridgeSubagents(t *testing.T) {
	h := startBridgeHarness(t, []string{"sessions.list", "subagents.v1"})
	p := h.join("browser-1")
	negotiated := p.authorize([]string{"sessions.list", "subagents.v1", "terminal.pty"})
	if want := []any{"sessions.list", "subagents.v1"}; !reflect.DeepEqual(negotiated["capabilities"], want) {
		t.Fatalf("unexpected negotiated capabilities: %#v", negotiated)
	}

	const chat, child, generation = "chat-1", "child-1", "subagents-generation"
	for _, test := range []struct {
		id, op string
		args   map[string]any
		result map[string]any
	}{
		{"snapshot", "subagents.snapshot", nil, map[string]any{
			"chat": chat, "generation": generation, "revision": int64(7),
			"items": []any{map[string]any{"childId": child, "role": "reviewer", "status": "running"}},
		}},
		{"trace", "subagents.trace", map[string]any{"childId": child, "cursor": 4, "limit": 2}, map[string]any{
			"chat": chat, "childId": child, "nextCursor": int64(5), "hasMore": true,
			"entries": []any{map[string]any{"seq": int64(5), "kind": "text", "text": "Reviewed"}},
		}},
		{"stop-one", "subagents.stop", map[string]any{"childId": child, "rootTurnId": "turn-1"}, map[string]any{
			"ok": true, "stoppedIds": []any{child},
		}},
		{"stop-all", "subagents.stop", nil, map[string]any{
			"ok": true, "stoppedIds": []any{child, "child-2"},
		}},
	} {
		args := map[string]any{"id": test.id, "op": test.op, "chat": chat}
		want := map[string]any{"chat": chat}
		for key, value := range test.args {
			args[key] = value
			if number, ok := value.(int); ok {
				value = float64(number)
			}
			want[key] = value
		}
		p.send(args)
		req := h.request(test.op)
		if !reflect.DeepEqual(req.Params, want) {
			t.Fatalf("%s forwarded %#v, want %#v", test.id, req.Params, want)
		}
		h.result(req, test.result)
		if reply := p.reply(test.id); !reflect.DeepEqual(reply["value"], test.result) {
			t.Fatalf("%s returned %#v, want %#v", test.id, reply, test.result)
		}
	}

	for _, test := range []struct {
		id, op string
		args   map[string]any
	}{
		{"snapshot-no-chat", "subagents.snapshot", nil},
		{"trace-no-chat", "subagents.trace", map[string]any{"childId": child}},
		{"stop-bad-chat", "subagents.stop", map[string]any{"chat": "bad\nchat"}},
		{"trace-no-child", "subagents.trace", map[string]any{"chat": chat}},
		{"trace-bad-child", "subagents.trace", map[string]any{"chat": chat, "childId": 1}},
		{"stop-empty-child", "subagents.stop", map[string]any{"chat": chat, "childId": ""}},
		{"stop-null-child", "subagents.stop", map[string]any{"chat": chat, "childId": nil}},
	} {
		args := map[string]any{"id": test.id, "op": test.op}
		for key, value := range test.args {
			args[key] = value
		}
		p.send(args)
		p.expectCode(test.id, "INVALID_ARGUMENT")
	}

	value := map[string]any{"chat": chat, "generation": generation, "revision": int64(8)}
	h.event("current", 1, "subagents.changed", value)
	want := map[string]any{"event": "subagents.changed", "chat": chat, "generation": generation, "revision": int64(8)}
	if got := p.next(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected subagent event: %#v", got)
	}

	p.authorize([]string{"sessions.list"})
	h.event("current", 2, "subagents.changed", value)
	h.event("current", 3, "state.changed", map[string]string{"marker": "legacy"})
	if got := p.next(); got["event"] != "state.changed" || got["marker"] != "legacy" {
		t.Fatalf("unnegotiated subagent event reached the peer: %#v", got)
	}
	h.shutdown()
}

func bridgeTestValues(values []string) []any {
	result := make([]any, len(values))
	for i, value := range values {
		result[i] = value
	}
	return result
}

func bridgeTestRPCValue(op string) any {
	if op == "state" {
		return map[string]any{"chats": []any{}, "rootPath": "/private/root", "engine": "forged"}
	}
	return []any{}
}

func bridgeTestReplyID(op string) string {
	if op == "state" {
		return "state"
	}
	return "list"
}

func TestBridgeHistoryV2AndImageChunks(t *testing.T) {
	h := startBridgeHarness(t, []string{"history.v2", "media.generated", "sessions.list", "files.read"})
	p := h.join("browser-1")
	p.authorize(nil)
	chat, subscription := "chat-1", "subscription-1"
	request := func(op, id string, before int) {
		p.send(map[string]any{"id": id, "op": op, "chat": chat, "subscription": subscription, "before": before, "digestVersion": 2})
	}
	snapshot := func(text string, approvals []any) map[string]any {
		return map[string]any{"digestVersion": 2, "project": "p", "busy": false, "more": false, "approvals": approvals,
			"messages": []any{map[string]any{"seq": 1, "role": "assistant", "id": "a", "text": text,
				"source": map[string]any{"model": "desktop-model", "groupId": "42", "outputTokens": 1}}}}
	}
	check := func(req bridgeRequest) map[string]any {
		t.Helper()
		params := req.Params.(map[string]any)
		if params["digestVersion"] != float64(2) || params["chat"] != chat {
			t.Fatalf("bad history params: %#v", params)
		}
		return params
	}
	request("history.watch", "watch", 0)
	watch := h.request("history.watch")
	if check(watch)["subscription"] != subscription {
		t.Fatal("watch subscription was lost")
	}
	base := snapshot("hello", []any{})
	h.result(watch, map[string]any{"history": base})
	watched := p.reply("watch")["value"].(map[string]any)
	raw, _ := json.Marshal(base)
	page, err := bridgeHistoryPage(raw)
	if err != nil || watched["digest"] != page.digest() {
		t.Fatalf("history watch checksum: %#v, %v", watched, err)
	}
	refresh := h.request("history.page")
	if check(refresh)["before"] != float64(0) {
		t.Fatal("initial refresh must use before=0")
	}
	h.result(refresh, base)
	request("history.page", "page", 1)
	paged := h.request("history.page")
	if check(paged)["before"] != float64(1) {
		t.Fatal("page cursor was lost")
	}
	h.result(paged, base)
	if got := p.reply("page")["value"].(map[string]any); got["digest"] != page.digest() {
		t.Fatalf("page checksum mismatch: %#v", got)
	}

	// Stale events cannot replace a live watch or affect sequence tracking.
	h.event("previous", 100, "history.reset", map[string]string{"chat": chat})
	h.event("current", 1, "session.activity", map[string]any{"activity": map[string]string{"chat": chat, "phase": "running"}})
	if event := p.next(); event["event"] != "session.activity" {
		t.Fatalf("incorrect activity: %#v", event)
	}
	h.event("current", 2, "fs", map[string]string{"project": "p", "path": "main.go", "rootPath": "/private/root"})
	if event := p.next(); event["event"] != "fs" || event["rootPath"] != nil {
		t.Fatalf("incorrect file event: %#v", event)
	}
	h.event("current", 3, "history.changed", map[string]string{"chat": chat})
	updated := snapshot("hello world", []any{map[string]any{"id": "approval-1", "kind": "question",
		"command": "Choose", "directory": "project", "options": []any{"one", "two"}}})
	refresh = h.request("history.page")
	check(refresh)
	h.result(refresh, updated)
	event := p.next()
	changes := event["messages"].([]any)
	approvals := event["approvals"].([]any)
	if event["event"] != "history.update" || changes[0].(map[string]any)["append"] != " world" ||
		!reflect.DeepEqual(approvals[0].(map[string]any)["options"], []any{"one", "two"}) {
		t.Fatalf("incremental history or approval details changed: %#v", event)
	}

	request("history.check", "check", 0)
	verify := h.request("history.check")
	check(verify)
	h.result(verify, map[string]bool{"reset": false})
	if got := p.reply("check")["value"].(map[string]any); got["digest"] != event["digest"] || got["reset"] != nil {
		t.Fatalf("history check did not verify sent revision: %#v", got)
	}
	refresh = h.request("history.page")
	h.result(refresh, updated)
	h.event("current", 4, "history.reset", map[string]string{"chat": chat, "subscription": subscription})
	if got := p.next(); got["event"] != "history.reset" || got["subscription"] != subscription {
		t.Fatalf("invalid reset: %#v", got)
	}

	p.send(map[string]any{"id": "image", "op": "chat.generatedImage", "chat": chat, "path": "media-1", "offset": 0, "limit": 1 << 20})
	image := h.request("chat.generatedImage")
	if params := image.Params.(map[string]any); params["path"] != "media-1" || params["limit"] != float64(bridgeImageChunk) || params["offset"] != float64(0) {
		t.Fatalf("image chunk size was not enforced: %#v", params)
	}
	chunk := base64.StdEncoding.EncodeToString(make([]byte, bridgeImageChunk))
	h.result(image, bridgeImage{Name: "preview.png", MIMEType: "image/png", Data: chunk,
		ChunkBytes: bridgeImageChunk, Bytes: bridgeImageChunk + 3, PreviewURL: "desktop://preview/media-1"})
	if value := p.reply("image")["value"].(map[string]any); value["data"] != chunk || value["eof"] != false ||
		value["previewUrl"] != "desktop://preview/media-1" {
		t.Fatal("generated image data or metadata changed")
	}
	p.send(map[string]any{"id": "tail", "op": "chat.generatedImage", "chat": chat, "path": "media-1", "offset": bridgeImageChunk})
	h.result(h.request("chat.generatedImage"), bridgeImage{Name: "preview.png", MIMEType: "image/png", Data: "AQID", Offset: bridgeImageChunk,
		ChunkBytes: 3, Bytes: bridgeImageChunk + 3, EOF: true})
	if value := p.reply("tail")["value"].(map[string]any); value["eof"] != true || value["data"] != "AQID" {
		t.Fatalf("final chunk: %#v", value)
	}
	p.send(map[string]any{"id": "oversized", "op": "chat.generatedImage", "chat": chat, "path": "media-1"})
	h.result(h.request("chat.generatedImage"), bridgeImage{Name: "big.png", MIMEType: "image/png", Bytes: bridgeImageMax + 1})
	p.expectCode("oversized", "DESKTOP_UNAVAILABLE")
	h.shutdown()
}

func TestBridgeHistoryV2SubagentApproval(t *testing.T) {
	parsePage := func(approval map[string]any) historySnapshot {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"digestVersion": 2, "project": "workspace",
			"messages": []any{}, "approvals": []any{approval}})
		if err != nil {
			t.Fatal(err)
		}
		page, err := bridgeHistoryPage(raw)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	approval := map[string]any{"id": "approval-1", "command": "Review", "directory": "workspace"}
	plain := parsePage(approval)
	approval["subagent"] = map[string]any{"childId": "child-1", "role": "reviewer", "title": "Review changes", "model": "desktop-model"}
	attributed := parsePage(approval)
	if attributed.DigestVersion != 2 || attributed.digest() != plain.digest() {
		t.Fatalf("subagent attribution changed the v2 digest: %s, want %s", attributed.digest(), plain.digest())
	}
	wire, err := pack(attributed)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := unpack(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded["approvals"], []any{approval}) {
		t.Fatalf("subagent approval changed on the wire: %#v", decoded["approvals"])
	}
}

func bridgeTestRoot(t *testing.T) string {
	t.Helper()
	root, err := canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func (h *bridgeHarness) grant(q string, path, generation string) {
	h.t.Helper()
	req := h.request("workspace.resolveRoot")
	params := req.Params.(map[string]any)
	if params["project"] != "workspace" || params["rootId"] != "root" || params["access"] != bridgeOperations[q].rootAccess {
		h.t.Fatalf("unexpected workspace authorization request: %#v", params)
	}
	h.result(req, bridgeRoot{Path: path, ID: "root", Revision: json.RawMessage("7"), Generation: generation})
}

func TestBridgeTerminalPTY(t *testing.T) {
	t.Setenv("ZDOTDIR", t.TempDir())
	capabilities := []string{"workspace.roots", "terminal.pty", "subagents.v1"}
	h := startBridgeHarness(t, capabilities)
	p := h.join("browser-1")
	if got := p.authorize(capabilities)["capabilities"]; !reflect.DeepEqual(got, bridgeTestValues(capabilities)) {
		t.Fatalf("unexpected negotiated capabilities: %#v", got)
	}
	p.send(map[string]any{"id": "state", "op": "state"})
	h.result(h.request("state"), map[string]any{"device": "Desktop fixture"})
	if state := p.reply("state")["value"].(map[string]any); state["terminalList"] != true || state["terminalCommands"] != true ||
		state["device"] != "Desktop fixture" {
		t.Fatalf("unexpected terminal state: %#v", state)
	}
	const marker = "bridge-pty-fixture-output"
	root := bridgeTestRoot(t)
	if err := os.WriteFile(filepath.Join(root, "fixture.txt"), []byte(marker+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	terminal := randomID(27)
	send := func(op, rootID string, extra map[string]any) bridgeRequest {
		t.Helper()
		args := map[string]any{"id": op, "op": op, "project": "workspace", "terminal": terminal}
		want := map[string]any{"project": "workspace", "access": "write"}
		if rootID != "" {
			args["rootId"], want["rootId"] = rootID, rootID
		}
		for key, value := range extra {
			args[key] = value
		}
		p.send(args)
		req := h.request("workspace.resolveRoot")
		if !reflect.DeepEqual(req.Params, want) {
			t.Fatalf("%s requested workspace authorization with %#v, want %#v", op, req.Params, want)
		}
		return req
	}
	grant := bridgeRoot{ID: "root", Name: "Writable workspace", Path: root, Revision: json.RawMessage("7"), Generation: "current"}
	call := func(op, rootID string, extra map[string]any) any {
		t.Helper()
		h.result(send(op, rootID, extra), grant)
		reply := p.reply(op)
		if reply["error"] != nil {
			t.Fatalf("%s failed: %#v", op, reply)
		}
		return reply["value"]
	}
	list := func() []any {
		t.Helper()
		p.send(map[string]any{"id": "list", "op": "terminal.list"})
		reply := p.reply("list")
		value, ok := reply["value"].([]any)
		if !ok {
			t.Fatalf("terminal.list failed: %#v", reply)
		}
		return value
	}
	denied := send("terminal.open", "readonly", nil)
	bridgeTestWriteFrame(t, h.main, bridgeResult{Type: "result", ID: denied.ID,
		Error: newBridgeError("FORBIDDEN", "The workspace root is read-only")})
	p.expectCode("terminal.open", "FORBIDDEN")
	readOnly := false
	readOnlyGrant := grant
	readOnlyGrant.ID, readOnlyGrant.Writable = "readonly", &readOnly
	h.result(send("terminal.open", "readonly", nil), readOnlyGrant)
	p.expectCode("terminal.open", "FORBIDDEN")

	call("terminal.open", "", map[string]any{"cols": 80, "rows": 24})
	call("terminal.attach", "root", nil)
	call("terminal.resize", "root", map[string]any{"cols": 90, "rows": 28})
	command := "cat fixture.txt\r"
	if runtime.GOOS == "windows" {
		command = "[Console]::WriteLine((Get-Content -Raw fixture.txt))\r"
	}
	call("terminal.input", "root", map[string]any{"text": command, "turn": randomID(27)})
	waitDevice(t, func() bool {
		output := call("terminal.read", "", nil).(map[string]any)
		data, err := base64.StdEncoding.DecodeString(output["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(data, []byte(marker))
	})
	otherRoot := grant
	otherRoot.ID, otherRoot.Path = "other-root", bridgeTestRoot(t)
	h.result(send("terminal.read", otherRoot.ID, nil), otherRoot)
	p.expectCode("terminal.read", "FORBIDDEN")
	if got := list(); len(got) != 1 {
		t.Fatalf("unexpected terminal list: %#v", got)
	} else if listed := got[0].(map[string]any); listed["id"] != terminal || listed["project"] != "workspace" ||
		listed["projectName"] != grant.Name || listed["running"] != true {
		t.Fatalf("unexpected terminal summary: %#v", listed)
	}
	call("terminal.close", "root", nil)
	if value := call("terminal.read", "root", nil).(map[string]any); value["exited"] != true {
		t.Fatalf("scoped close left the PTY running: %#v", value)
	}
	p.send(map[string]any{"id": "close-by-id", "op": "terminal.close", "terminal": terminal})
	if reply := p.reply("close-by-id"); reply["error"] != nil {
		t.Fatalf("terminal close by ID failed: %#v", reply)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("close by ID left a terminal behind: %#v", got)
	}
	h.shutdown()
}

func TestBridgeDetachTerminals(t *testing.T) {
	a := &agent{ctx: t.Context()}
	p := &peer{a: a}
	terminal, _, _ := terminalForTest(t, project{ID: "workspace"})
	terminal.peers = map[*peer]struct{}{p: {}}
	a.terminals = map[string]*workTerminal{terminal.id: terminal}
	t.Cleanup(a.closeTerminals)
	backend := newBridgeBackend(a, nil, nil)
	backend.Detach(EnginePeer{transport: p})
	if got := a.listTerminals(); len(got) != 1 || got[0].AttachedPeers != 0 {
		t.Fatalf("bridge detach left a terminal subscription: %+v", got)
	}
}

func TestBridgeOneShotWorkspaceFilesAndGit(t *testing.T) {
	h := startBridgeHarness(t, []string{"files.read", "files.write", "git.review", "git.write", "workspace.roots"})
	p := h.join("browser-1")
	p.authorize(nil)
	root := bridgeTestRoot(t)
	base := map[string]any{"project": "workspace", "rootId": "root"}
	send := func(id, op, path string, fields map[string]any, root, gen string) {
		t.Helper()
		params := map[string]any{"id": id, "op": op, "path": path}
		for key, value := range base {
			params[key] = value
		}
		for key, value := range fields {
			params[key] = value
		}
		p.send(params)
		h.grant(op, root, gen)
	}
	send("mkdir", "files.mkdir", "folder", nil, root, "current")
	if reply := p.reply("mkdir"); reply["error"] != nil {
		t.Fatal(reply)
	}
	file := "folder/file.txt"
	send("write", "files.write", file, map[string]any{"version": "new", "text": "文本"}, root, "current")
	reply := p.reply("write")
	value, ok := reply["value"].(map[string]any)
	if !ok || value["version"] != digest([]byte("文本")) {
		t.Fatalf("failed file creation: %#v", reply)
	}
	send("conflict", "files.write", file, map[string]any{"version": "old", "text": "replacement"}, root, "current")
	p.expectCode("conflict", "CONFLICT")
	send("stale", "files.read", file, nil, root, "old")
	p.expectCode("stale", "STALE")
	send("read", "files.read", file, nil, root, "current")
	if got := p.reply("read")["value"].(map[string]any)["text"]; got != "文本" {
		t.Fatalf("unexpected file text: %v", got)
	}
	send("read-other", "files.read", file, nil, bridgeTestRoot(t), "current")
	p.expectCode("read-other", "NOT_FOUND")
	send("list", "files.list", "folder", nil, root, "current")
	if got := p.reply("list")["value"].([]any); len(got) != 1 || got[0].(map[string]any)["name"] != "file.txt" {
		t.Fatalf("unexpected directory: %#v", got)
	}
	for _, bad := range []string{"../outside", ".GIT/config", "C:/global", "//server/share", "file.txt:stream"} {
		send(bad, "files.read", bad, nil, root, "current")
		code := "INVALID_ARGUMENT"
		if strings.HasPrefix(bad, ".GIT") {
			code = "FORBIDDEN"
		}
		p.expectCode(bad, code)
	}
	outside := bridgeTestRoot(t)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err == nil {
		send("escape", "files.write", "link/escape", map[string]any{"text": "x", "version": "new"}, root, "current")
		p.expectCode("escape", "FORBIDDEN")
		if _, err := os.Stat(filepath.Join(outside, "escape")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("escaped workspace through symlink: %v", err)
		}
		if err := os.Remove(filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("folder", filepath.Join(root, "in-root")); err == nil {
		send("safe-link", "files.read", "in-root/file.txt", nil, root, "current")
		if got := p.reply("safe-link")["value"].(map[string]any)["text"]; got != "文本" {
			t.Fatalf("unexpected in-root link text: %v", got)
		}
		_ = os.Remove(filepath.Join(root, "in-root"))
	}
	send("rename", "files.rename", file, map[string]any{"target": "folder/new.txt"}, root, "current")
	if got := p.reply("rename"); got["error"] != nil {
		t.Fatal(got)
	}
	send("remove-directory", "files.remove", "folder", nil, root, "current")
	p.expectCode("remove-directory", "CONFLICT")
	send("remove", "files.remove", "folder/new.txt", nil, root, "current")
	if got := p.reply("remove"); got["error"] != nil {
		t.Fatal(got)
	}
	bridgeTestGitRepo(t, root)
	send("status", "git.status", "", nil, root, "current")
	if value := p.reply("status")["value"].(map[string]any); value["repository"] != true {
		t.Fatalf("git.status: %#v", value)
	}
	send("stage", "git.stage", "initial.txt", nil, root, "current")
	staged := p.reply("stage")
	status, ok := staged["value"].(map[string]any)
	if !ok || status["canCommit"] != true {
		t.Fatalf("git.stage: %#v", staged)
	}
	version := ":" + status["indexHash"].(string)
	send("diff", "git.diff", "initial.txt", map[string]any{"stage": "staged"}, root, "current")
	if diff := p.reply("diff")["value"].(map[string]any)["patch"].(string); !strings.Contains(diff, "+initial") {
		t.Fatalf("unexpected staged diff: %s", diff)
	}
	send("unstage", "git.unstage", "initial.txt", nil, root, "current")
	if reply := p.reply("unstage"); reply["error"] != nil {
		t.Fatal(reply)
	}
	send("commit-stale", "git.commit", "", map[string]any{"text": "Bridge commit", "version": version}, root, "current")
	p.expectCode("commit-stale", "CONFLICT")
	send("restage", "git.stage", "initial.txt", nil, root, "current")
	if reply := p.reply("restage"); reply["error"] != nil {
		t.Fatal(reply)
	}
	send("commit", "git.commit", "", map[string]any{"text": "Bridge commit", "version": version}, root, "current")
	if got := p.reply("commit"); got["error"] != nil || got["value"].(map[string]any)["subject"] != "Bridge commit" {
		t.Fatalf("git.commit: %#v", got)
	}
	send("branches", "git.branches", "", nil, root, "current")
	if got := p.reply("branches")["value"].(map[string]any); got["current"] != "main" || len(got["branches"].([]any)) != 1 {
		t.Fatalf("git.branches: %#v", got)
	}
	h.shutdown()
}

func bridgeTestGit(t *testing.T, root string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = root
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
}

func bridgeTestGitRepo(t *testing.T, root string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	bridgeTestGit(t, root, "init", "-q", "-b", "main")
	bridgeTestGit(t, root, "config", "user.name", "Bridge Test")
	bridgeTestGit(t, root, "config", "user.email", "bridge@example.invalid")
	if err := os.WriteFile(filepath.Join(root, "initial.txt"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBridgeGitRejectsExternalMetadata(t *testing.T) {
	outside := bridgeTestRoot(t)
	bridgeTestGitRepo(t, outside)
	for _, scenario := range []string{"gitfile", "worktree", "commondir", "cfg-link", "include", "filter", "alternates", "nested"} {
		t.Run(scenario, func(t *testing.T) {
			authorized := bridgeTestRoot(t)
			gitDir := filepath.Join(authorized, ".git")
			write := func(name, value string) {
				t.Helper()
				file := filepath.Join(authorized, name)
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "gitfile" {
				bridgeTestGitRepo(t, authorized)
			}
			switch scenario {
			case "gitfile":
				write(".git", "gitdir: "+filepath.ToSlash(filepath.Join(outside, ".git"))+"\n")
			case "worktree":
				bridgeTestGit(t, authorized, "config", "core.worktree", filepath.ToSlash(outside))
			case "commondir":
				write(".git/commondir", filepath.ToSlash(filepath.Join(outside, ".git"))+"\n")
			case "cfg-link":
				if err := os.Remove(filepath.Join(gitDir, "config")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, ".git", "config"), filepath.Join(gitDir, "config")); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "include":
				bridgeTestGit(t, authorized, "config", "include.path", filepath.ToSlash(filepath.Join(outside, ".git", "config")))
			case "filter":
				bridgeTestGit(t, authorized, "config", "filter.external.clean", "external-filter")
			case "alternates":
				write(".git/objects/info/alternates", filepath.ToSlash(filepath.Join(outside, ".git", "objects"))+"\n")
			case "nested":
				write("nested/.git", "gitdir: "+filepath.ToSlash(filepath.Join(outside, ".git"))+"\n")
			}
			root, err := os.OpenRoot(authorized)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			_, err = bridgeGit(t.Context(), root, project{Path: authorized}, rpc{Op: "git.status"})
			if err == nil || bridgeError(err).Code != "FORBIDDEN" || strings.Contains(err.Error(), outside) {
				t.Fatalf("git authorization returned %v", err)
			}
		})
	}
	t.Run("parent repository", func(t *testing.T) {
		child := filepath.Join(outside, "project")
		if err := os.Mkdir(child, 0700); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(child)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		value, err := bridgeGit(t.Context(), root, project{Path: child}, rpc{Op: "git.status"})
		if err != nil || value.(gitReviewStatus).Repository {
			t.Fatalf("parent repository discovered outside root: %#v, %v", value, err)
		}
	})
}

func TestBridgeLifecycle(t *testing.T) {
	t.Run("parent EOF", func(t *testing.T) {
		h := startBridgeHarness(t, []string{})
		_ = h.input.Close()
		h.stopped()
	})
	t.Run("IPC disconnect", func(t *testing.T) {
		h := startBridgeHarness(t, []string{})
		_ = h.main.Close()
		h.stopped()
	})
	t.Run("stale shutdown", func(t *testing.T) {
		h := startBridgeHarness(t, []string{})
		bridgeTestWriteFrame(t, h.main, map[string]any{"type": "request", "id": "old-shutdown", "op": "shutdown", "generation": "old"})
		var reply bridgeResult
		bridgeTestReadFrame(t, h.main, &reply)
		if reply.ID != "old-shutdown" || reply.Error == nil || reply.Error.Code != "STALE" {
			t.Fatalf("old generation was accepted: %+v", reply)
		}
		h.shutdown()
	})
	t.Run("oversized IPC frame", func(t *testing.T) {
		h := startBridgeHarness(t, []string{})
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], bridgeFrameMax+1)
		if err := bridgeWrite(h.main, header[:]); err != nil {
			t.Fatal(err)
		}
		if status := h.out.next(t, "status"); status["state"] != "stopped" {
			t.Fatalf("unexpected oversized-frame status: %#v", status)
		}
		if failure := h.out.next(t, "error"); failure["code"] != "INVALID_ARGUMENT" {
			t.Fatalf("unexpected framing error: %#v", failure)
		}
		if err := bridgeTestReceive(t, h.finished); err == nil {
			t.Fatal("oversized IPC frame did not fail the bridge")
		}
	})
	t.Run("reconnect then revoke", func(t *testing.T) {
		h := startBridgeHarness(t, []string{})
		h.relay.close()
		if status := h.out.next(t, "status"); status["state"] != "reconnecting" {
			t.Fatalf("unexpected disconnect state: %#v", status)
		}
		next := bridgeTestReceive(t, h.registrations)
		t.Cleanup(next.link.close)
		if status := h.out.next(t, "status"); status["state"] != "ready" {
			t.Fatalf("unexpected reconnect state: %#v", status)
		}
		if err := next.link.send(packet{Kind: "revoked"}); err != nil {
			t.Fatal(err)
		}
		if got := h.out.next(t, "revoked"); got["deviceId"] != h.device || got["generation"] != "current" {
			t.Fatalf("unexpected revocation: %#v", got)
		}
		h.stopped()
	})
}

func TestBridgeCancelsGitOnParentEOF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-based Git child fixture")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	root := bridgeTestRoot(t)
	bridgeTestGitRepo(t, root)
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "started")
	script := "#!/bin/sh\n" +
		"for arg do\n  if [ \"$arg\" = status ]; then\n    printf '%s' \"$$\" > \"$IAB_TEST_STARTED\"\n    exec sleep 120\n  fi\ndone\n" +
		"exec \"$IAB_TEST_REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IAB_TEST_REAL_GIT", git)
	t.Setenv("IAB_TEST_STARTED", pidFile)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	h := startBridgeHarness(t, []string{"git.review"})
	p := h.join("browser-1")
	p.authorize(nil)
	p.send(map[string]any{"id": "status", "op": "git.status", "project": "workspace", "rootId": "root"})
	h.grant("git.status", root, "current")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var pid int
	if err := waitFor(ctx, func() (bool, error) {
		value, err := os.ReadFile(pidFile)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		pid, err = strconv.Atoi(string(value))
		return err == nil, nil
	}); err != nil {
		t.Fatal("Git child did not start")
	}
	_ = h.input.Close()
	h.stopped()
	if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err == nil {
		t.Fatal("Git child survived companion shutdown")
	}
}

func TestBridgeOutputFlushAndEnrollmentDispatch(t *testing.T) {
	if !bridgeEnrollmentRequested([]string{"--data", "isolated", "--bridge"}) ||
		!bridgeEnrollmentRequested([]string{"--pi-desktop", "--data", "isolated"}) ||
		bridgeEnrollmentRequested([]string{"--data", "standalone"}) {
		t.Fatal("standalone and bridge enroll flags route incorrectly")
	}
	in, writer := io.Pipe()
	defer writer.Close()
	out, reader := io.Pipe()
	defer out.Close()
	defer reader.Close()
	finished := make(chan error, 1)
	dir := t.TempDir()
	go func() {
		defer reader.Close()
		finished <- bridgeCLI(t.Context(), "enroll", []string{"--data", dir}, in, bufio.NewWriter(reader))
	}()
	lines := make(chan string, 2)
	go func() {
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	var identity map[string]any
	bridgeTestJSON(t, []byte(bridgeTestReceive(t, lines)), &identity)
	if identity["type"] != "identity" {
		t.Fatalf("identity was not flushed before reading stdin: %#v", identity)
	}
	_ = writer.Close()
	var failure map[string]any
	bridgeTestJSON(t, []byte(bridgeTestReceive(t, lines)), &failure)
	if failure["type"] != "error" || bridgeTestReceive(t, finished) == nil {
		t.Fatalf("missing stdin did not result in an enrollment error: %#v", failure)
	}
}

func TestBridgeGitProtectsContainedMetadata(t *testing.T) {
	workspace := bridgeTestRoot(t)
	bridgeTestGitRepo(t, workspace)
	if err := os.Rename(filepath.Join(workspace, ".git"), filepath.Join(workspace, ".metadata")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("gitdir: .metadata\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := bridgeWorkspacePath(root, ".metadata/config", false); err == nil || bridgeError(err).Code != "FORBIDDEN" {
		t.Fatalf("custom metadata exposed through the workspace: %v", err)
	}
	result, err := bridgeGit(t.Context(), root, project{Path: workspace}, rpc{Op: "git.stage", Stage: "all"})
	status, ok := result.(gitReviewStatus)
	if err != nil || !ok || !status.CanCommit || len(status.Changes) != 1 || status.Changes[0].Path != "initial.txt" {
		t.Fatalf("unexpected staged changes for contained gitdir: %#v, %v", result, err)
	}
}

func TestBridgeLegacyToolApprovalScope(t *testing.T) {
	h := startBridgeHarness(t, []string{"approval.tool", "approval.ask"})
	p := h.join("browser-1")
	p.authorize([]string{"approval.tool"})
	p.send(map[string]any{"id": "scope", "op": "command.decide", "decision": "d1", "chat": "chat-1",
		"allow": true, "name": "session"})
	request := h.request("command.decide")
	if request.Params.(map[string]any)["name"] != "session" {
		t.Fatalf("tool approval lost its scope: %#v", request.Params)
	}
	h.result(request, nil)
	if got := p.reply("scope"); got["error"] != nil {
		t.Fatal(got)
	}
	h.shutdown()
}
