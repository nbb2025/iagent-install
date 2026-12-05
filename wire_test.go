package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestBoxLimitIncludesJSONEnvelope(t *testing.T) {
	s := &socket{}
	// The base64 body alone is exactly 16 MiB.
	if err := s.sendBox("peer", make([]byte, 12<<20)); !errors.Is(err, errWireLimit) {
		t.Fatalf("oversized envelope was accepted: %v", err)
	}
}

func TestOversizedRelayReplyKeepsBothPeersConnected(t *testing.T) {
	pi := startTestPi(t, `
import { createInterface } from 'node:readline';
createInterface({ input: process.stdin }).on('line', line => {
  const q = JSON.parse(line);
  if (q.op === 'chat.generatedImage' && (q.offset !== undefined || q.limit !== undefined)) {
    const { chat, path, offset, limit } = q;
    send({ id: q.id, value: { chat, path, offset, limit } });
    return;
  }
  const value = q.op === 'chat.generatedImage'
    ? { name: 'generated-a.png', data: 'x'.repeat(Math.ceil((16 << 20) / 3) * 4) }
    : 'x'.repeat(13 << 20);
  send({ id: q.id, value });
});
`, nil)
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "owner" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"id":7}}`)
	}))
	defer account.Close()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.lock.Unlock()
	device := b64.EncodeToString(s.identity.PublicKey().Bytes())
	registryDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(registryDir, "devices.json"), []byte(fmt.Sprintf(`{"%s":7}`, device)), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := openRegistry(registryDir)
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{api: newUpstream(account.URL), registry: registry, devices: make(map[string]*onlineDevice)}
	site := httptest.NewServer(h.handler())
	defer site.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	a := &agent{ctx: ctx, store: s, id: device, name: "test", owner: 7, connectURL: site.URL, webClient: site.Client(),
		api: h.api, peers: make(map[string]*peer), pi: pi, engine: "paseo"}
	uplinkDone := make(chan error, 1)
	go func() { uplinkDone <- a.uplink() }()
	defer func() {
		cancel()
		select {
		case <-uplinkDone:
		case <-time.After(3 * time.Second):
			t.Error("relay did not shut down")
		}
	}()
	waitDevice(t, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.link != nil
	})

	type reply struct {
		ID    string `json:"id"`
		Error string `json:"error"`
		Value any    `json:"value"`
	}
	connect := func() func(rpc) reply {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(site.URL, "http")+"/wire", nil)
		if err != nil {
			t.Fatal(err)
		}
		browser := wrap(conn)
		t.Cleanup(browser.close)
		private, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub := b64.EncodeToString(private.PublicKey().Bytes())
		keys, err := keysFor(private, device, "workspace", true)
		if err != nil {
			t.Fatal(err)
		}
		if err := browser.send(packet{Kind: "client", Device: device, Pub: pub, Token: "owner"}); err != nil {
			t.Fatal(err)
		}
		if ready, err := browser.read(ctx); err != nil || ready.Kind != "ready" {
			t.Fatalf("browser registration: %+v, %v", ready, err)
		}
		call := func(q rpc) reply {
			t.Helper()
			q.ID = randomID(8)
			data, err := pack(q)
			if err != nil {
				t.Fatal(err)
			}
			if err := browser.sendBox("", keys.seal(data)); err != nil {
				t.Fatalf("%s send: %v", q.Op, err)
			}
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
				var result reply
				if err := unpack(plain, &result); err != nil {
					t.Fatal(err)
				}
				if result.ID == q.ID {
					return result
				}
			}
		}
		if auth := call(rpc{Op: "authorize", Token: "owner", ActivateSocket: true}); auth.Error != "" {
			t.Fatal(auth.Error)
		}
		return call
	}
	first, second := connect(), connect()
	if got := first(rpc{Op: "chat.attachment"}); got.Error != "设备响应过大，无法通过中继传输" || got.Value != nil {
		t.Fatalf("oversized reply: error %q, value %T", got.Error, got.Value)
	}
	image := first(rpc{Op: "chat.generatedImage"})
	value, _ := image.Value.(map[string]any)
	data, _ := value["data"].(string)
	if image.Error != "" || len(data) != ((16<<20)+2)/3*4 {
		t.Fatalf("maximum generated image failed over relay: error=%q value=%T", image.Error, image.Value)
	}
	for _, tc := range []struct {
		offset int64
		limit  int
		want   any
	}{
		{offset: 0, limit: 512 << 10, want: float64(512 << 10)},
		{offset: 512 << 10},
	} {
		chunk := first(rpc{Op: "chat.generatedImage", Chat: "chat-fixture", Path: "generated-a.png", Offset: tc.offset, Limit: tc.limit})
		args, _ := chunk.Value.(map[string]any)
		if chunk.Error != "" || args["chat"] != "chat-fixture" || args["path"] != "generated-a.png" ||
			args["offset"] != float64(tc.offset) || args["limit"] != tc.want {
			t.Fatalf("image chunk offset %d limit %d: error=%q value=%T, args=%v", tc.offset, tc.limit, chunk.Error, chunk.Value, args)
		}
	}
	for _, call := range []func(rpc) reply{second, first} {
		if ping := call(rpc{Op: "diagnostics.ping"}); ping.Error != "" || ping.Value == nil {
			t.Fatalf("relay ping after oversized reply: %+v", ping)
		}
	}
}

func TestWireClientQueueLimitsSlowPeerWithoutBlocking(t *testing.T) {
	slow := &wireClient{outgoing: make(chan string, 1)}
	fast := &wireClient{outgoing: make(chan string, 1)}
	if !slow.enqueue("first") || slow.enqueue("second") {
		t.Fatal("slow peer should accept only one frame")
	}
	if !fast.enqueue("independent") || <-fast.outgoing != "independent" {
		t.Fatal("a slow peer affected another client's queue")
	}
	if <-slow.outgoing != "first" || slow.queuedBytes.Load() != int64(len("first")) {
		t.Fatal("rejected frame changed the queued data")
	}
	slow.queuedBytes.Store(2 * wireLimit)
	if slow.enqueue("one byte too many") || slow.queuedBytes.Load() != 2*wireLimit {
		t.Fatal("a client exceeded its byte budget")
	}
}
