package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"testing"
	"time"
)

func TestReplacingPeerDetachesItsTerminals(t *testing.T) {
	w, pr := projectForTest(t)
	device, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{
		ctx: t.Context(), store: &store{identity: device}, projects: w,
		link: &socket{}, peers: make(map[string]*peer), terminalGrace: time.Minute,
	}
	first, _, _ := terminalForTest(t, pr)
	second, _, _ := terminalForTest(t, pr)
	a.terminals = map[string]*workTerminal{first.id: first, second.id: second}
	t.Cleanup(a.closeTerminals)

	key := b64.EncodeToString(browser.PublicKey().Bytes())
	previous, err := a.newPeer("browser-peer", key, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(previous.close)
	for _, term := range []*workTerminal{first, second} {
		if _, err := previous.attachTerminal(rpc{Op: "terminal.attach", Terminal: term.id}, pr); err != nil {
			t.Fatal(err)
		}
	}
	current, err := a.newPeer(previous.id, key, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(current.close)
	if previous.ctx.Err() == nil || current.ctx.Err() != nil {
		t.Fatal("replacing a peer left the old session running or stopped the new one")
	}
	a.mu.Lock()
	registered := a.peers[current.id]
	a.mu.Unlock()
	if registered != current {
		t.Fatal("closing the old peer unregistered its replacement")
	}
	a.workMu.Lock()
	firstDetached := len(first.peers) == 0 && first.expiry != nil
	secondDetached := len(second.peers) == 0 && second.expiry != nil
	a.workMu.Unlock()
	if !firstDetached || !secondDetached {
		t.Fatal("replacing a peer did not detach all of its terminals")
	}
	if _, err := current.attachTerminal(rpc{Op: "terminal.attach", Terminal: first.id}, pr); err != nil {
		t.Fatalf("replacement peer could not reattach: %v", err)
	}
}
