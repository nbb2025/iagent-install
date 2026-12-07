//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func codexTestRPC(t *testing.T, handle func(codexFrame) codexFrame) *codexRPC {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var frame codexFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Error(err)
				return
			}
			reply := handle(frame)
			reply.ID = frame.ID
			if err := conn.Write(ctx, websocket.MessageText, codexJSON(reply)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := newCodexRPC(ctx, conn, func(codexFrame) {})
	go c.read()
	t.Cleanup(func() { c.close(); <-c.done })
	return c
}

func TestCodexLedgerDurabilityAndIsolation(t *testing.T) {
	root := t.TempDir()
	l, err := openCodexLedger(root, "binding-A")
	if err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"chat": "thread", "text": "private prompt fixture", "attachmentSHA": "image-hash", "expectedTurn": "turn-A"}
	hash, err := l.fingerprint(payload, false)
	if err != nil {
		t.Fatal(err)
	}
	a := codexAction{OperationID: "same-operation", Op: "send", Chat: "thread", Fingerprint: hash}
	first, created, err := l.begin(a)
	if err != nil || !created || first.Status != codexQueued {
		t.Fatalf("begin = %+v, %v, %v", first, created, err)
	}
	if _, created, err := l.begin(a); created || err != nil {
		t.Fatalf("identical retry = %v, %v", created, err)
	}
	for _, key := range []string{"chat", "text", "attachmentSHA", "expectedTurn"} {
		mutated := make(map[string]any)
		for k, v := range payload {
			mutated[k] = v
		}
		mutated[key] = "changed"
		b := a
		b.Fingerprint, _ = l.fingerprint(mutated, false)
		if _, _, err := l.begin(b); err == nil {
			t.Fatalf("operation ID accepted a different %s", key)
		}
	}
	if _, err := l.update(a.OperationID, func(a *codexAction) { a.Status = codexDispatching }); err != nil {
		t.Fatal(err)
	}
	secret, err := l.fingerprint(map[string]string{"answer": "PIN fixture 2121"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.begin(codexAction{OperationID: "secret-answer", Op: "ask_user", Chat: "thread", Fingerprint: secret}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.OperationID, "secret-answer"} {
		raw, err := os.ReadFile(filepath.Join(l.dir, codexActionFilename(id)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "private prompt") || strings.Contains(string(raw), "2121") {
			t.Fatalf("sensitive payload was persisted for %s", id)
		}
	}
	reopened, err := openCodexLedger(root, "binding-A")
	if err != nil {
		t.Fatal(err)
	}
	retry, created, err := reopened.begin(a)
	if err != nil || created || retry.Status != codexUnknown {
		t.Fatalf("lost-reply retry = %+v, %v, %v", retry, created, err)
	}
	if answer := reopened.get("secret-answer"); answer.Status != codexFailed {
		t.Fatalf("undispatched answer after restart = %+v", answer)
	}
	nextSecret, _ := reopened.fingerprint(map[string]string{"answer": "PIN fixture 2121"}, true)
	if nextSecret == secret {
		t.Fatal("a secret fingerprint remained usable after restart")
	}
	other, err := openCodexLedger(root, "binding-B")
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := other.begin(a); err != nil || !created {
		t.Fatalf("another binding reused this operation's record: %v, %v", created, err)
	}
	t.Log("durable per-binding idempotency, input fingerprint conflicts, volatile secret fingerprints, and no mutation replay verified")
}

func TestCodexLedgerNativeLostReply(t *testing.T) {
	f := newCodexLiveFixture(t)
	native := f.client()
	chat, _ := f.seed(native)
	job := codexAction{OperationID: "lost-native-reply", Op: "send", Chat: chat, Fingerprint: "fixture-fingerprint"}
	if _, _, err := f.backend.ledger.begin(job); err != nil {
		t.Fatal(err)
	}
	if err := f.backend.markDispatch(job.OperationID); err != nil {
		t.Fatal(err)
	}
	// Native processes the request while there is no waiter for its response.
	if err := native.write(f.ctx, codexFrame{ID: codexJSON("discard-reply"), Method: "thread/queue/add",
		Params: codexJSON(map[string]any{"threadId": chat, "clientUserMessageId": job.OperationID, "input": []codexInput{codexTextInput("lost reply fixture")}})}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backend.unknownAction(job); err != nil {
		t.Fatal(err)
	}
	f.wait("persisted userMessage.clientId to reconcile a lost reply", func() bool {
		action, _ := f.backend.operationStatus(f.ctx, job.OperationID)
		return action.Status == codexResolved && action.TurnID != ""
	})
	thread, err := f.backend.readThread(f.ctx, native, chat)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := codexReadTurns(f.ctx, native, thread)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, turn := range turns {
		for _, item := range turn.Items {
			if item.ClientID == job.OperationID {
				found++
			}
		}
	}
	if found != 1 {
		t.Fatalf("native operation appears %d times", found)
	}
	job.OperationID = "never-seen-native-id"
	if _, _, err := f.backend.ledger.begin(job); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backend.unknownAction(job); err != nil {
		t.Fatal(err)
	}
	if status, err := f.backend.operationStatus(f.ctx, job.OperationID); err != nil || status.Status != codexUnknown {
		t.Fatalf("unprovable operation = %+v, %v", status, err)
	}
	t.Log("lost native reply reconciled by persisted client ID, and an operation without evidence remained unknown")
}

func TestCodexLedgerDeviceLocks(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "codex-home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "work")
	agentDir, piDir, codexDir := filepath.Join(parent, "agent"), filepath.Join(parent, "desktop"), filepath.Join(parent, "codex-data")
	a, err := openStore(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.lock.Close()
	if err := a.put("owner", "71"); err != nil {
		t.Fatal(err)
	}
	p, err := bridgeStore(piDir)
	if err != nil {
		t.Fatal(err)
	}
	defer p.lock.Close()
	if err := p.putAll(map[string]string{"owner": "71", "deviceKind": desktopKind}); err != nil {
		t.Fatal(err)
	}
	c, err := openCodexStore(codexDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.lock.Close()
	if a.deviceID() == p.deviceID() || a.deviceID() == c.deviceID() || p.deviceID() == c.deviceID() {
		t.Fatal("Agent, PI-Desktop, and Codex share an identity")
	}
	if _, err := openStore(agentDir); !errors.Is(err, errDeviceStoreBusy) {
		t.Fatalf("duplicate Agent lock = %v", err)
	}
	if _, err := bridgeStore(piDir); !errors.Is(err, errDeviceStoreBusy) {
		t.Fatalf("duplicate PI-Desktop lock = %v", err)
	}
	if _, err := openCodexStore(codexDir, false); err == nil {
		t.Fatal("duplicate Codex lock was accepted")
	}
	for _, data := range []string{home, filepath.Join(home, "child"), parent, filepath.Join(agentDir, "child"), filepath.Join(piDir, "child")} {
		if _, err := codexDataDir(data, home); err == nil {
			t.Fatalf("Codex accepted overlapping data dir %s", data)
		}
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := codexDataDir(root, home); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func(string) (*store, error){openStore, bridgeStore} {
		if _, err := open(codexDir); err == nil {
			t.Fatal("another engine accepted the Codex device directory")
		}
	}
	t.Log("Agent, PI-Desktop, and Codex held distinct device identities and locks concurrently")
}

func TestCodexWorkspaceValidation(t *testing.T) {
	parent := codexTestDir(t)
	user := filepath.Join(parent, "user")
	home, data := filepath.Join(user, ".codex"), filepath.Join(user, "device")
	worktrees := filepath.Join(home, "worktrees")
	checkout := filepath.Join(worktrees, "1234", "repo")
	outer := filepath.Join(user, "projects")
	nested := filepath.Join(outer, "nested")
	private := filepath.Join(home, "auth")
	ssh := filepath.Join(user, ".ssh")
	for _, path := range []string{checkout, nested, private, ssh} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	storage, err := openCodexStore(data, true)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.lock.Close()
	root := filepath.VolumeName(parent) + string(filepath.Separator)
	blocked := []string{root, user, parent, home, data, private, ssh, worktrees, filepath.Dir(checkout)}
	if runtime.GOOS != "windows" {
		blocked = append(blocked, "/etc", "/usr/bin", "/var", "/tmp")
		alias := filepath.Join(filepath.Dir(checkout), "private-alias")
		if err := os.Symlink(private, alias); err != nil {
			t.Fatal(err)
		}
		blocked = append(blocked, alias)
	}
	for _, path := range blocked {
		var problem *engineProblem
		if _, err := validateCodexRoot(path, data, home, user); !errors.As(err, &problem) || problem.Code != "FORBIDDEN" {
			t.Errorf("unsafe root %q = %v", path, err)
		}
	}
	if root, err := validateCodexRoot(checkout, data, home, user); err != nil || root.project.Path != checkout {
		t.Fatalf("Codex checkout = %+v, %v", root, err)
	}
	w := &codexWorkspaces{storage: storage, home: home, userHome: user, roots: map[string]codexWorkspace{}}
	w.discover([]string{outer, nested, nested, private})
	selected, actual, err := w.resolveThread(nested)
	if err != nil || selected.project.Path != nested || actual != nested || len(w.snapshot()) != 2 {
		t.Fatalf("most specific of two grants = %+v, %q, %v", selected.project, actual, err)
	}
	if err := os.Rename(nested, filepath.Join(outer, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	w.discover([]string{nested})
	if _, _, err := w.resolveThread(nested); err == nil {
		t.Fatal("replaced project directory was reauthorized by discovery or its parent grant")
	}
	if _, err := w.checkTarget(rpc{RootID: selected.project.ID}); err == nil {
		t.Fatal("replaced project directory was accessible by root ID")
	}
	if runtime.GOOS != "windows" {
		if err := os.Rename(nested, filepath.Join(outer, "replacement")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(checkout, nested); err != nil {
			t.Fatal(err)
		}
		w.discover([]string{nested})
		if len(w.snapshot()) != 1 {
			t.Fatal("rediscovery turned the replaced grant into a new project")
		}
		w.discover([]string{checkout})
		if _, _, err := w.resolveThread(nested); err == nil {
			t.Fatal("the replaced grant was accessible through an authorized symlink target")
		}
	}
}

func TestCodexWorkspaceDiscoveryPagesAndAcceptedReceipt(t *testing.T) {
	parent := codexTestDir(t)
	storage, err := openCodexStore(filepath.Join(parent, "data"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.lock.Close()
	home := filepath.Join(parent, "codex-home")
	paths := []string{home, filepath.Join(parent, "active-one"), filepath.Join(parent, "active-two"), filepath.Join(parent, "archived-one"), filepath.Join(parent, "archived-two")}
	for _, path := range paths {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := codexTestRPC(t, func(frame codexFrame) codexFrame {
		switch frame.Method {
		case "thread/list":
			var params struct {
				ModelProviders []string
				Cursor         string
				Archived       bool
			}
			if json.Unmarshal(frame.Params, &params) != nil || params.ModelProviders == nil || len(params.ModelProviders) != 0 {
				t.Errorf("thread list must request all model providers: %s", frame.Params)
			}
			next, index := "next-page", 1
			if params.Archived {
				index += 2
			}
			if params.Cursor != "" {
				next, index = "", index+1
			}
			return codexFrame{Result: codexJSON(map[string]any{"data": []codexThread{{ID: "thread-" + strconv.Itoa(index), Cwd: paths[index]}}, "nextCursor": next})}
		case "thread/read":
			return codexFrame{Result: codexJSON(map[string]any{"thread": map[string]any{"id": "thread-1", "cwd": paths[1], "status": map[string]string{"type": "active"}}})}
		case "thread/turns/list":
			return codexFrame{Error: &codexNativeError{Code: -32600, Message: "not materialized yet"}}
		case "thread/queue/list":
			return codexFrame{Result: codexJSON(map[string]any{"data": []any{}})}
		default:
			return codexFrame{Error: &codexNativeError{Code: -32601, Message: "method unavailable"}}
		}
	})
	w, err := newCodexWorkspaces(storage, home)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := openCodexLedger(storage.dir, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &codexBackend{workspaces: w, ledger: ledger, actionChange: make(chan struct{})}
	active, archived := b.refreshWorkspaces(c.ctx, c)
	if active.err != nil || archived.err != nil || len(active.threads) != 2 || len(archived.threads) != 2 || len(w.snapshot()) != 4 {
		t.Fatalf("workspace discovery with older project/list = %+v, %+v, %v", active, archived, w.snapshot())
	}
	for _, receipt := range []codexAction{
		{OperationID: "direct-receipt", Op: "send", Chat: "thread-1", TurnID: "known-turn"},
		{OperationID: "queue-receipt", Op: "session.queue", Chat: "thread-1", QueueID: "known-queue"},
		{OperationID: "unconfirmed-steer", Op: "session.steer", Chat: "thread-1", TurnID: "expected-turn"},
	} {
		receipt.Fingerprint = "fixture"
		if _, _, err := ledger.begin(receipt); err != nil {
			t.Fatal(err)
		}
		unknown, err := b.unknownAction(receipt)
		if err != nil {
			t.Fatal(err)
		}
		status := b.reconcile(c.ctx, c, unknown)
		want := codexAccepted
		if receipt.Op == "session.steer" {
			want = codexUnknown
		}
		if status.Status != want || status.QueueID != receipt.QueueID || status.TurnID != receipt.TurnID {
			t.Fatalf("unmaterialized action receipt = %+v, want %s", status, want)
		}
	}
	reopened, err := openCodexLedger(storage.dir, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"direct-receipt", "queue-receipt"} {
		if got := reopened.get(action); got.Status != codexAccepted {
			t.Fatalf("acknowledged input became %s after opening the ledger again", got.Status)
		}
	}
}

func TestCodexLedgerPushAuthentication(t *testing.T) {
	device, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dh, err := serverKey.ECDH(device.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	extract := hmac.New(sha256.New, []byte("iagent.coding.push.v1"))
	_, _ = extract.Write(dh)
	expand := hmac.New(sha256.New, extract.Sum(nil))
	_, _ = expand.Write(device.PublicKey().Bytes())
	_, _ = expand.Write(serverKey.PublicKey().Bytes())
	_, _ = expand.Write([]byte{1})
	key := expand.Sum(nil)
	seen := make(chan map[string]any, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/site-api/coding/config" && req.Method == "GET" {
			jsonReply(w, 200, map[string]string{"pushServerPublicKey": b64.EncodeToString(serverKey.PublicKey().Bytes())})
			return
		}
		if req.URL.Path != "/site-api/coding/push/dispatch" || req.Method != "POST" {
			http.NotFound(w, req)
			return
		}
		raw, _ := io.ReadAll(req.Body)
		prefix := "IAgentDeviceV1 " + b64.EncodeToString(device.PublicKey().Bytes()) + "."
		value, ok := strings.CutPrefix(req.Header.Get("Authorization"), prefix)
		unix, mac, cut := strings.Cut(value, ".")
		n, err := strconv.ParseInt(unix, 10, 64)
		if !ok || !cut || err != nil || time.Since(time.Unix(n, 0)) > 20*time.Second {
			http.Error(w, "invalid timestamp", 401)
			return
		}
		verify := hmac.New(sha256.New, key)
		_, _ = verify.Write([]byte("POST\n/site-api/coding/push/dispatch\n" + b64.EncodeToString(device.PublicKey().Bytes()) + "\n" + unix + "\n" + digest(raw)))
		if !hmac.Equal([]byte(mac), []byte(b64.EncodeToString(verify.Sum(nil)))) {
			http.Error(w, "invalid signature", 401)
			return
		}
		var data map[string]any
		if json.Unmarshal(raw, &data) != nil {
			http.Error(w, "invalid body", 400)
			return
		}
		seen <- data
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newCodingPushClient(server.URL, server.Client(), device, 71)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	go client.run(ctx)
	for _, kind := range []string{"approval_required", "ask_user", "turn_completed", "turn_failed"} {
		client.publish(kind, "chat", "turn", "approval")
	}
	var kinds []string
	for range 4 {
		select {
		case data := <-seen:
			kind := data["kind"].(string)
			kinds = append(kinds, kind)
			n := 5
			if kind == "approval_required" || kind == "ask_user" {
				n++
				if data["approvalId"] != "approval" {
					t.Fatalf("missing approval ID: %#v", data)
				}
			}
			if len(data) != n || data["chat"] != "chat" || data["turnId"] != "turn" || data["ownerId"] != float64(71) || data["eventId"] == "" {
				t.Fatalf("unexpected push payload: %#v", data)
			}
		case <-ctx.Done():
			t.Fatalf("received push event types %v", kinds)
		}
	}
	if !slices.Equal(kinds, []string{"approval_required", "ask_user", "turn_completed", "turn_failed"}) {
		t.Fatalf("push event types = %v", kinds)
	}
	t.Log("all four push payloads verified with an independent X25519/HKDF/HMAC calculation")
}

func TestCodexLedgerHistoryProjection(t *testing.T) {
	var h codexHistoryState
	turns := []codexTurn{{ID: "turn-1", Status: "completed"}, {ID: "turn-2", Status: "inProgress"}}
	for i := range codexHistoryPageSize + 4 {
		turns[0].Items = append(turns[0].Items, codexItem{Type: "agentMessage", ID: "i" + strconv.Itoa(i), Text: "history fixture"})
	}
	if !h.record("turn-2", codexItem{ID: "live", Type: "agentMessage", Text: "with "}, false) || !h.delta("turn-2", "live", "字") {
		t.Fatal("could not project native agent message delta")
	}
	latest, cursor, more := h.page(turns, 0, nil)
	previous, _, previousMore := h.page(turns, cursor, nil)
	if len(latest) != codexHistoryPageSize || !more || previousMore || len(previous) != 5 {
		t.Fatalf("history page sizes latest=%d previous=%d more=%v cursor=%d", len(latest), len(previous), more, cursor)
	}
	final := latest[len(latest)-1]
	if final.ID != "live" || final.TurnID != "turn-2" || final.Text != "with 字" || previous[len(previous)-1].Seq+1 != latest[0].Seq {
		t.Fatalf("bad projection or cursor: %+v", final)
	}
	page := historySnapshot{Messages: []historyMessage{final}, DigestVersion: 2}
	same := page
	same.Messages = append([]historyMessage{}, page.Messages...)
	same.Messages[0].TurnID = "wire-only"
	if !bytes.Equal([]byte(same.digest()), []byte(page.digest())) {
		t.Fatal("the Codex turn ID changed the existing history.v2 digest")
	}
	before := h.generation
	turns[0].Items[0], turns[0].Items[1] = turns[0].Items[1], turns[0].Items[0]
	h.page(turns, 0, nil)
	if h.generation <= before {
		t.Fatal("native history reordering did not invalidate the watch")
	}
	before = h.generation
	if !h.delta("turn-2", "never-started", "gap") || h.generation != before {
		t.Fatal("a delta before item/started invalidated the history watch")
	}
}

func TestCodexHistoryIncrementalMergeAndDigest(t *testing.T) {
	var h codexHistoryState
	turn := codexTurn{ID: "stream", Status: "inProgress"}
	models := map[string]string{turn.ID: "fixture-reroute"}
	if !h.delta(turn.ID, "reply", "fixture ") {
		t.Fatal("delta before item/started was discarded")
	}
	messages, _, _ := h.page(nil, 0, models)
	initial := historySnapshot{DigestVersion: 2, Project: "codex-fixture", Busy: true, Messages: messages, generation: h.generation}
	if len(messages) != 1 || messages[0].Text != "fixture " || messages[0].Source == nil || messages[0].Source.Model != models[turn.ID] {
		t.Fatalf("early live assistant delta = %+v", messages)
	}
	h.record(turn.ID, codexItem{ID: "reply", Type: "agentMessage"}, false)
	turn.Items = append(turn.Items, codexItem{ID: "prompt", Type: "userMessage", Content: codexJSON([]codexInput{codexTextInput("你好")})})
	messages, _, _ = h.page([]codexTurn{turn}, 0, models)
	between := historySnapshot{DigestVersion: 2, Project: initial.Project, Busy: true, Messages: messages, generation: h.generation}
	if between.generation != initial.generation || len(messages) != 2 || messages[0].ID != "prompt" || messages[1].ID != "reply" || messages[1].Text != "fixture " {
		t.Fatalf("user item materialization disturbed the live reply: %+v", between)
	}
	watch := newHistoryWatch("thread", "fixture", 0, initial, initial.digest())
	update, changed := watch.update(between)
	if !changed || update.Event != "history.update" || len(update.Messages) != 2 || update.Messages[0].Seq != 1 || update.Messages[1].Seq != 2 || len(update.Removed) != 0 {
		t.Fatalf("incremental insertion = %+v", update)
	}
	turn.Status = "completed"
	turn.Items = append(turn.Items, codexItem{ID: "reply", Type: "agentMessage", Text: "fixture 回复"})
	h.record(turn.ID, turn.Items[1], true)
	messages, _, _ = h.page([]codexTurn{turn}, 0, models)
	final := historySnapshot{DigestVersion: 2, Project: initial.Project, Messages: messages, generation: h.generation}
	watch = newHistoryWatch("thread", "fixture", 1, between, between.digest())
	update, changed = watch.update(final)
	// Golden digest from the browser's codingHistoryDigest for this UTF-8 page.
	const browserDigest = "edad87547130d5a2b28c7a0eb1f169237dfac7a4f90ad7ce9dd6e9cb5aae70b8"
	if final.generation != initial.generation || len(h.live) != 0 || !changed || update.Digest != browserDigest {
		t.Fatalf("persisted delta or browser digest mismatch: %+v, live=%v", update, h.live)
	}
}

func TestCodexStopRejectsUnrelatedLegacyPeer(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Unix peer PID verification")
	}
	parent := codexTestDir(t)
	dir := filepath.Join(parent, "data")
	storage, err := openCodexStore(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.lock.Close()
	path := filepath.Join(dir, "remote.sock")
	gateway := &codexGateway{ctx: t.Context()}
	if err := gateway.listen(path, false); err != nil {
		t.Fatal(err)
	}
	defer gateway.close()
	if err := savePrivateFile(filepath.Join(dir, "gateway.json"), codexJSON(map[string]string{"socket": path})); err != nil {
		t.Fatal(err)
	}
	var problem *engineProblem
	if err := stopCodexDevice(t.Context(), dir); !errors.As(err, &problem) || problem.Code != "FORBIDDEN" {
		t.Fatalf("stop targeted a same-UID listener without a Codex daemon command line: %v", err)
	}
}
