package main

import (
	"encoding/json"
	"testing"
)

func TestSessionActivityRevisionAndPrivacy(t *testing.T) {
	const chat = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	a := agent{proposals: make(map[string]*proposal), peers: make(map[string]*peer)}
	peer := &peer{events: make(chan workEvent, 8)}
	a.peers["client"] = peer
	a.setSessionRun(chat, "running")
	a.setSessionRun(chat, "running")
	test := func(revision uint64, phase string, count int) {
		t.Helper()
		page := a.activitySnapshot()
		want := sessionActivity{Chat: chat, Phase: phase, Pending: count}
		if page.Revision != revision || len(page.Items) != 1 || page.Items[0] != want {
			t.Fatalf("snapshot %+v, want %d %+v", page, revision, want)
		}
		e := <-peer.events
		if e.Event != "session.activity" || e.Revision != revision || e.Activity == nil || *e.Activity != want {
			t.Fatalf("event %+v, want %d %+v", e, revision, want)
		}
		bytes, err := pack(e)
		if err != nil {
			t.Fatal(err)
		}
		var packet map[string]any
		if err = unpack(bytes, &packet); err != nil {
			t.Fatal(err)
		}
		record, _ := json.Marshal(packet)
		var fields struct {
			Activity map[string]any `json:"activity"`
		}
		if err = json.Unmarshal(record, &fields); err != nil {
			t.Fatal(err)
		}
		for key := range fields.Activity {
			if key != "chat" && key != "phase" && key != "pending" {
				t.Fatalf("leaked %q", key)
			}
		}
	}
	test(1, "running", 0)
	a.proposals["question"] = &proposal{Chat: chat, Kind: "question", Command: "private prompt"}
	a.publishActivityLocked(chat)
	test(2, "question", 1)
	a.proposals["command"] = &proposal{Chat: chat, Kind: "run_command", Command: "private command"}
	a.publishActivityLocked(chat)
	test(3, "approval", 2)
	delete(a.proposals, "command")
	a.publishActivityLocked(chat)
	test(4, "question", 1)
	delete(a.proposals, "question")
	a.setSessionRun(chat, "failed")
	test(5, "failed", 0)
	a.setSessionRun(chat, "idle")
	if page := a.activitySnapshot(); page.Revision != 6 || len(page.Items) != 0 {
		t.Fatalf("idle %+v", page)
	}
}
