package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
)

func TestAuthorizeCanActivateOnlyItsOwnSocket(t *testing.T) {
	accounts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "owner" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"id":7}}`)
	}))
	defer accounts.Close()
	a := &agent{api: newUpstream(accounts.URL), owner: 7}
	for _, route := range []string{"relay", "loopback"} {
		p := &peer{a: a, ctx: t.Context(), local: route == "loopback"}
		authorize := rpc{Op: "authorize", ActivateSocket: true, Token: "owner"}
		for _, wrong := range []string{"rtc", "relay", "loopback"} {
			if wrong != route {
				if _, err := p.call(authorize, wrong); err == nil || p.active != "" || p.user != 0 {
					t.Fatal("activated or authorized through wrong socket", wrong)
				}
			}
		}
		if _, err := p.call(rpc{Op: "authorize", ActivateSocket: true, Token: "other"}, route); err == nil || p.active != "" {
			t.Fatal("unauthenticated socket activated")
		}
		reply, err := p.call(authorize, route)
		requireNATResult(t, err)
		if reply.(map[string]any)["route"] != route || p.active != route || p.relayActivated != (route == "relay") {
			t.Fatal("authorized socket not ready", reply)
		}
		_, err = p.call(rpc{Op: "diagnostics.ping"}, route)
		requireNATResult(t, err)
		p.active = "rtc"
		if _, err = p.call(authorize, route); err == nil || p.active != "rtc" {
			t.Fatal("late authorize downgraded live direct route")
		}
	}
	legacy := &peer{a: a, ctx: t.Context()}
	reply, err := legacy.call(rpc{Op: "authorize", Token: "owner"}, "relay")
	requireNATResult(t, err)
	if legacy.active != "" || reply.(map[string]any)["route"] != nil {
		t.Fatal("legacy authorize implicitly activated transport")
	}
}

func handoverKeys(t *testing.T) (channelKeys, channelKeys) {
	t.Helper()
	deviceKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	requireNATResult(t, err)
	browserKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	requireNATResult(t, err)
	deviceKeys, err := keysFor(deviceKey, b64.EncodeToString(browserKey.PublicKey().Bytes()), "workspace", false)
	requireNATResult(t, err)
	browserKeys, err := keysFor(browserKey, b64.EncodeToString(deviceKey.PublicKey().Bytes()), "workspace", true)
	requireNATResult(t, err)
	return deviceKeys, browserKeys
}

func TestRTCReplySurvivesFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sockets := make(chan *socket, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			sockets <- wrap(conn)
		}
	}))
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	requireNATResult(t, err)
	browser := wrap(conn)
	defer browser.close()
	signal := <-sockets
	defer signal.close()
	deviceKeys, browserKeys := handoverKeys(t)

	// A formerly activated direct link whose data channel is no longer usable.
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	requireNATResult(t, err)
	link := &rtcLink{pc: pc, stage: "auto", negotiation: "current"}
	view := &historyWatch{chat: "chat", subscription: "existing"}
	p := &peer{a: &agent{}, id: "peer", ctx: ctx, cancel: cancel, user: 1, validated: time.Now(),
		keys: deviceKeys, signal: signal, active: "rtc", relayActivated: true, rtc: link, history: view}
	p.rtcGone(&rtcLink{negotiation: "obsolete"})
	if p.active != "rtc" || p.rtc != link {
		t.Fatal("stale disconnect changed active transport")
	}
	if _, err := p.call(rpc{Op: "diagnostics.ping"}, "relay"); err == nil {
		t.Fatal("accepted a new workspace request from the inactive relay")
	}
	requireNATResult(t, p.send("rtc", map[string]string{"id": "in-flight", "value": "decided"}))
	msg, err := browser.read(ctx)
	requireNATResult(t, err)
	ciphertext, err := b64.DecodeString(msg.Body)
	requireNATResult(t, err)
	plain, err := browserKeys.open(ciphertext)
	requireNATResult(t, err)
	var reply map[string]string
	requireNATResult(t, unpack(plain, &reply))
	if msg.Kind != "box" || msg.Peer != p.id || reply["id"] != "in-flight" || reply["value"] != "decided" {
		t.Fatalf("incorrect fallback reply: %v", reply)
	}
	if p.active != "relay" || p.history != view || p.rtc != nil || ctx.Err() != nil {
		t.Fatal("fallback did not preserve logical session")
	}
	_, err = p.call(rpc{Op: "diagnostics.ping"}, "relay")
	requireNATResult(t, err)
	if err := p.sendValue("rtc", map[string]string{"id": "activate"}, false); err == nil {
		t.Fatal("acknowledged a failed direct activation through the relay")
	}
}

func TestRouteBarrierAdmitsOldSocketWorkBeforeSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	deviceKeys, browserKeys := handoverKeys(t)
	p := &peer{a: &agent{}, ctx: ctx, cancel: cancel, validated: time.Now(), user: 1,
		active: "relay", keys: deviceKeys, incoming: make(chan incoming, 2),
		ops: make(chan queuedRPC, 1), transportOps: make(chan queuedRPC, 1)}
	go p.process()
	work := rpc{ID: "work", Op: "history.check", Chat: strings.Repeat("a", 36), Subscription: "sub"}
	for _, request := range []rpc{work, {ID: "handoff", Op: "route.barrier"}} {
		plain, err := pack(request)
		requireNATResult(t, err)
		if !p.fromSocket(b64.EncodeToString(browserKeys.seal(plain))) {
			t.Fatal("signal input queue rejected request")
		}
	}
	select {
	case request := <-p.transportOps:
		value, err := p.call(request.request, request.route)
		requireNATResult(t, err)
		if value != true {
			t.Fatal("relay barrier was not acknowledged")
		}
	case <-ctx.Done():
		t.Fatal("barrier waited for unfinished workspace operation")
	}
	p.mu.Lock()
	p.active = "rtc"
	p.mu.Unlock()
	request := <-p.ops
	_, err := p.call(request.request, request.route)
	requireNATResult(t, err)
	if _, err := p.call(work, "relay"); err == nil {
		t.Fatal("new request bypassed route activation")
	}
	if _, err := p.call(rpc{Op: "route.barrier"}, "relay"); err == nil {
		t.Fatal("inactive relay acknowledged a barrier")
	}
}

func TestTrickleNegotiationIsScopedToPeerAndGeneration(t *testing.T) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	requireNATResult(t, err)
	defer pc.Close()
	link := &rtcLink{pc: pc, stage: "auto", negotiation: "generation"}
	p := &peer{rtc: link, a: &agent{}, ctx: t.Context(), active: "relay", user: 1, validated: time.Now()}
	candidate := &webrtc.ICECandidateInit{Candidate: "candidate:1 1 udp 2122260223 192.0.2.1 3000 typ host"}
	for _, entry := range []struct {
		generation string
		route      string
	}{
		{"old", "relay"}, {"", "relay"}, {"generation", "loopback"}, {"generation", "rtc"},
	} {
		_, err := p.call(rpc{Op: "ice.candidate", Negotiation: entry.generation, Candidate: candidate}, entry.route)
		if err == nil {
			t.Fatalf("accepted unrelated candidate on %s, generation %q", entry.route, entry.generation)
		}
	}
	if _, err := p.offer("auto", "", ""); err == nil {
		t.Fatal("accepted a parallel offer without a generation")
	}
	p.active = "rtc"
	if _, err := p.offer("auto", "", "replacement"); err == nil || p.rtc != link {
		t.Fatal("replaced a working data channel during a new offer")
	}
}
