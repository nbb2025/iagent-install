package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAgentCLISubagentsWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	accepted := make(chan *socket, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]int{"id": 17}})
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- wrap(conn)
		}
	}))
	defer server.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := wrap(conn)
	defer browser.close()
	transport := awaitPiTest(t, ctx, accepted, "local websocket")
	defer transport.close()

	pi := startTestPi(t, `
import { createInterface } from 'node:readline';
createInterface({ input: process.stdin }).on('line', line => {
  const { id, op, ...params } = JSON.parse(line);
  if (op === 'subagents.stop') send({ event: 'subagents.changed', value: { chat: params.chat, generation: 'fixture-generation', revision: 27 } });
  send({ id, value: op === 'list' ? [] : { op, params } });
});`, nil)
	w, _ := projectForTest(t)
	a := &agent{ctx: ctx, engine: "paseo", owner: 17, api: newUpstream(server.URL), projects: w, store: &store{}, pi: pi}
	port := standaloneEngine{name: a.engine}
	p := &peer{a: a, ctx: ctx, port: port, descriptor: port.Descriptor(), id: "browser", active: "relay", signal: transport, engineEvents: make(chan EngineEvent, 2)}
	a.peers = map[string]*peer{p.id: p}
	go a.forwardEngineEvents(pi.events)
	deviceKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	browserKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p.keys, err = keysFor(deviceKey, b64.EncodeToString(browserKey.PublicKey().Bytes()), "workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	browserKeys, err := keysFor(browserKey, b64.EncodeToString(deviceKey.PublicKey().Bytes()), "workspace", true)
	if err != nil {
		t.Fatal(err)
	}

	call := func(fields map[string]any) (any, error) {
		t.Helper()
		fields["id"] = "request"
		raw, err := pack(fields)
		if err != nil {
			t.Fatal(err)
		}
		var q rpc
		if err := p.decodeRPC(raw, &q); err != nil {
			t.Fatal(err)
		}
		return p.dispatch(q, "relay", port)
	}
	chat, child, turn := "9496b365-3684-43e1-b5c6-c5836eddddad", "8ea38b20-3f42-46cc-8745-89e1c89acdf7", "1cc49e70-1c48-49f9-8a96-cc3063fee542"
	value, err := call(map[string]any{"op": "authorize", "token": "fixture", "clientCapabilities": []string{"history.v2"}})
	if err != nil || len(value.(map[string]any)["capabilities"].([]string)) != 0 {
		t.Fatalf("authorization without subagents: %v, %v", value, err)
	}
	if _, err := call(map[string]any{"op": "subagents.snapshot", "chat": chat}); err == nil {
		t.Fatal("snapshot succeeded without the negotiated capability")
	}
	value, err = call(map[string]any{"op": "authorize", "token": "fixture"})
	if err != nil || !slices.Equal(value.(map[string]any)["capabilities"].([]string), []string{subagentsCapability}) {
		t.Fatalf("default Agent CLI negotiation: %v, %v", value, err)
	}
	value, err = call(map[string]any{"op": "state"})
	if err != nil {
		t.Fatal(err)
	}
	state := value.(map[string]any)
	if state["deviceKind"] != "agent" || state["engine"] != "paseo" || state["historyUpdates"] != true || state["historyIntegrity"] != 1 ||
		!slices.Equal(state["capabilities"].([]string), []string{subagentsCapability}) {
		t.Fatalf("unexpected Agent CLI state: %#v", state)
	}
	if slices.Contains((standaloneEngine{name: "pi"}).Descriptor().Capabilities, subagentsCapability) {
		t.Fatal("legacy Pi advertised subagents")
	}

	for op, args := range map[string]map[string]any{
		"subagents.snapshot": {"chat": chat},
		"subagents.trace":    {"chat": chat, "childId": child, "cursor": uint64(0), "limit": float64(7)},
		"subagents.stop":     {"chat": chat, "childId": child, "rootTurnId": turn},
	} {
		request := map[string]any{"op": op}
		for key, value := range args {
			request[key] = value
		}
		value, err := call(request)
		if err != nil {
			t.Fatal(err)
		}
		if op == "subagents.trace" {
			args["cursor"] = float64(0) // JSON transport decodes all numbers as float64 on the way back.
		}
		if want := map[string]any{"op": op, "params": args}; !reflect.DeepEqual(value, want) {
			t.Fatalf("forwarded %s = %#v, want %#v", op, value, want)
		}
	}
	event := awaitPiTest(t, ctx, p.engineEvents, "subagents changed event")
	if event.Capability != subagentsCapability {
		t.Fatalf("uncapped event: %#v", event)
	}
	p.deliverEngineEvent(event)
	frame, err := browser.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := b64.DecodeString(frame.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := browserKeys.open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	var pushed map[string]any
	if err := unpack(plain, &pushed); err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"event": "subagents.changed", "chat": chat, "generation": "fixture-generation", "revision": uint64(27)}); !reflect.DeepEqual(pushed, want) {
		t.Fatalf("peer event = %#v, want %#v", pushed, want)
	}
}

func TestSubagentToolApprovalIsAttributedToTheParent(t *testing.T) {
	w, pr := projectForTest(t)
	a := &agent{ctx: t.Context(), projects: w}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	changes := make(chan bool, 2)
	child := &subagentAttribution{ChildID: "8ea38b20-3f42-46cc-8745-89e1c89acdf7", Role: "fixer", Title: "Update fixture", Model: "fixture"}
	q := toolInput{ID: "fixture-approval", Chat: "parent-chat", TurnID: "parent-turn", Project: pr.ID,
		Mode: "agent", Permission: "ask", Tool: "write_file", Path: "pending.txt", Version: "new", Text: "candidate",
		Subagent: child, approval: &toolApprovalObserver{changed: func(pending bool) { changes <- pending }}}
	done := make(chan error, 1)
	go func() { _, err := a.tool(ctx, q); done <- err }()
	if !awaitPiTest(t, ctx, changes, "approval enqueue") {
		t.Fatal("expected pending approval")
	}
	items := a.pendingCommands(q.Chat)
	if len(items) != 1 || len(a.pendingCommands(child.ChildID)) != 0 {
		t.Fatalf("approval did not stay on the parent chat: %#v", items)
	}
	raw, err := pack(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := unpack(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"childId": child.ChildID, "role": child.Role, "title": child.Title, "model": child.Model}); !reflect.DeepEqual(wire["subagent"], want) || wire["turnId"] != q.TurnID {
		t.Fatalf("approval attribution = %#v", wire)
	}
	if _, err := a.decide(q.ID, child.ChildID, "allowed"); err == nil {
		t.Fatal("decided a parent approval under the child ID")
	}
	if _, err := a.decide(q.ID, q.Chat, "allowed"); err != nil {
		t.Fatal(err)
	}
	if awaitPiTest(t, ctx, changes, "approval resolution") {
		t.Fatal("approval remained pending after it was decided")
	}
	if err := awaitPiTest(t, ctx, done, "approved edit"); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"explorer", "code-reviewer"} {
		q.Subagent = &subagentAttribution{Role: role}
		q.Permission = "auto"
		for _, tool := range []string{"write_file", "edit_file", "make_directory", "run_command", "mcp.invoke", "credentials.refresh"} {
			q.Tool = tool
			if _, err := a.tool(ctx, q); err == nil || !strings.Contains(err.Error(), "permission scope") {
				t.Fatalf("%s used %s with auto permissions: %v", role, tool, err)
			}
		}
		q.Tool = "read_file"
		if _, err := a.tool(ctx, q); err != nil {
			t.Fatalf("%s could not read a project file: %v", role, err)
		}
	}
}
