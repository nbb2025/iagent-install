package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestBoundDeviceDirectoryAndRevocation(t *testing.T) {
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := map[string]int{"owner": 7, "other": 8}[bearer(r)]
		if id == 0 {
			w.WriteHeader(401)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"id":%d}}`, id)
	}))
	defer account.Close()
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.lock.Unlock()
	device := b64.EncodeToString(s.identity.PublicKey().Bytes())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "devices.json"), []byte(fmt.Sprintf(`{"%s":7}`, device)), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := openRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{api: newUpstream(account.URL), registry: registry, devices: map[string]*onlineDevice{}}
	handler := h.handler()
	serve := func(method, path, token, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body.String())
		}
		return res.Body.Bytes()
	}
	list := func(token string) []listedDevice {
		t.Helper()
		var d []listedDevice
		if err := json.Unmarshal(serve("GET", "/api/devices", token, "", 200), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if got := list("owner"); len(got) != 1 || got[0].Online || got[0].ID != device {
		t.Fatal(got)
	}
	if got := list("other"); len(got) != 0 {
		t.Fatal(got)
	}
	change := fmt.Sprintf(`{"id":"%s","name":"我的电脑"}`, device)
	serve("POST", "/api/devices/rename", "other", change, 404)
	serve("POST", "/api/devices/remove", "other", change, 404)
	serve("POST", "/api/devices/rename", "owner", change, 200)
	registry, err = openRegistry(dir)
	if err != nil || registry.devices[device].Alias != "我的电脑" {
		t.Fatal("name lost on restart", err)
	}
	site := httptest.NewServer(handler)
	defer site.Close()
	a := &agent{ctx: t.Context(), store: s, id: device, name: "hostname", owner: 7, connectURL: site.URL, webClient: site.Client(), api: h.api, peers: map[string]*peer{}, origins: map[string]bool{"https://iagent.test": true}}
	connect := func() chan error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- a.uplink() }()
		waitDevice(t, func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.link != nil })
		return done
	}
	end := connect()
	if got := list("owner"); len(got) != 1 || !got[0].Online || !got[0].RemoteRevoke || got[0].Name != "我的电脑" ||
		got[0].Installation == nil || got[0].Installation.OS != runtime.GOOS || got[0].Installation.Arch != runtime.GOARCH {
		t.Fatal(got)
	}
	a.mu.Lock()
	link := a.link
	a.mu.Unlock()
	link.close()
	<-end
	waitDevice(t, func() bool { d := list("owner"); return len(d) == 1 && !d[0].Online && d[0].LastSeen > 0 })
	reloaded, err := openRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info := reloaded.devices[device].Installation; info == nil || info.OS != runtime.GOOS || info.Arch != runtime.GOARCH {
		t.Fatal("last reported platform lost after disconnect and directory restart")
	}

	end = connect()
	local := httptest.NewServer(http.HandlerFunc(a.local))
	defer local.Close()
	browser, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(local.URL, "http")+"/local", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{"https://iagent.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.CloseNow()
	client := wrap(browser)
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.send(packet{Kind: "client", Device: device, Pub: b64.EncodeToString(private.PublicKey().Bytes())}); err != nil {
		t.Fatal(err)
	}
	if reply, err := client.first(t.Context()); err != nil || reply.Kind != "ready" {
		t.Fatal(reply.Kind, err)
	}
	serve("POST", "/api/devices/remove", "owner", change, 200)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := client.read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("existing direct socket not closed", err)
	}
	<-end
	if got := list("owner"); len(got) != 0 {
		t.Fatal(got)
	}
	if err := a.uplink(); err == nil {
		t.Fatal("removed device reconnected")
	}
	if _, err := a.newPeer("new", b64.EncodeToString(private.PublicKey().Bytes()), nil, true); err == nil {
		t.Fatal("removed device accepted a direct connection")
	}
}

func waitDevice(t *testing.T, ok func() bool) {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(limit) {
			t.Fatal("device state did not converge")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
