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
	a := &agent{web: control.URL, webClient: client}
	for _, tc := range []struct{ previous, wantFirst, wantSecond string }{
		{"", "near", "far"},
		{"near", "far", "near"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		got, err := a.relayCandidates(ctx, tc.previous)
		cancel()
		for _, c := range got {
			c.client.CloseIdleConnections()
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].id != tc.wantFirst || got[1].id != tc.wantSecond {
			t.Fatalf("previous %q: got %+v, want %s then %s", tc.previous, got, tc.wantFirst, tc.wantSecond)
		}
	}
}
