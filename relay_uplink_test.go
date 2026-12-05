package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestAgentRelaySelectionChecksPinLatencyAndFailover(t *testing.T) {
	probe := func(id string, delay time.Duration) agentRelayAddress {
		t.Helper()
		listener := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/wire" || r.Header.Get("X-Iagent-Relay-Probe") != "1" {
				http.NotFound(w, r)
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
				probeRelayWire(w, r)
			}
		}))
		t.Cleanup(listener.Close)
		host, tcpPort, err := net.SplitHostPort(listener.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(tcpPort)
		if err != nil {
			t.Fatal(err)
		}
		return agentRelayAddress{ID: id, Host: host, Port: port, TLSPin: relayCertificatePin(listener.Certificate())}
	}

	fast := probe("near", 0)
	slow := probe("far", 180*time.Millisecond)
	mismatch := fast
	mismatch.ID = "bad-pin"
	mismatch.TLSPin = "sha256//" + base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != controlCodingPath+"relays" {
			http.NotFound(w, r)
			return
		}
		jsonReply(w, http.StatusOK, []agentRelayAddress{slow, mismatch, fast})
	}))
	defer control.Close()
	client, err := workbenchClient("")
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{ctx: t.Context(), web: control.URL, webClient: client}
	assertOrder := func(previous, wantFirst, wantSecond string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		got, err := a.relayCandidates(ctx, previous)
		cancel()
		for _, c := range got {
			c.client.CloseIdleConnections()
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].id != wantFirst || got[1].id != wantSecond {
			t.Fatalf("previous %q: got %+v, want %s then %s", previous, got, wantFirst, wantSecond)
		}
	}
	assertOrder("", "near", "far")
	assertOrder("near", "far", "near")

	a.recordRelayOutcome(fast.ID, time.Time{}, time.Now())
	assertOrder("far", "far", "near")
	a.recordRelayOutcome(slow.ID, time.Time{}, time.Now())
	assertOrder("far", "near", "far")

	a.mu.Lock()
	near := a.relayCooldown[fast.ID]
	near.until = time.Now().Add(-time.Second)
	a.relayCooldown[fast.ID] = near
	a.mu.Unlock()
	assertOrder("near", "near", "far")
}

func TestRelayCooldownBackoffAndStableReset(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &agent{ctx: ctx}
	const id = "relay"
	now := time.Now()
	var connected time.Time
	for i, delay := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 2 * time.Minute} {
		a.recordRelayOutcome(id, connected, now)
		if got := a.relayCooldown[id]; got.failures != i+1 || !got.until.Equal(now.Add(delay)) {
			t.Fatalf("failure %d: got %+v, want cooldown %v", i+1, got, delay)
		}
		now = now.Add(delay)
		connected = now.Add(-time.Second)
	}
	a.recordRelayOutcome(id, now.Add(-relayStableUptime), now)
	if _, exists := a.relayCooldown[id]; exists {
		t.Fatal("a stable connection must clear prior Relay failures")
	}
	a.recordRelayOutcome(id, time.Time{}, now)
	cancel()
	a.recordRelayOutcome(id, connected, now)
	if got := a.relayCooldown[id]; got.failures != 1 || !got.until.Equal(now.Add(30*time.Second)) {
		t.Fatalf("cancellation changed the cooldown after reset: %+v", got)
	}
}
