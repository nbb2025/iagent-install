//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const codexTestOwner = 71

type codexLiveFixture struct {
	t                  *testing.T
	ctx                context.Context
	home, root, binary string
	parent             string
	backend            *codexBackend
	supervisor         *codexSupervisor
	gateway            *codexGateway
	path               string
	upstream           *httptest.Server
	requests           chan string
	stream             chan struct{}
	calls              atomic.Int64
}

func newCodexLiveFixture(t *testing.T, rules ...string) *codexLiveFixture {
	t.Helper()
	parent := codexTestDir(t)
	home, root := filepath.Join(parent, "codex-home"), filepath.Join(parent, "workspace")
	for _, dir := range []string{home, root} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	binary, version, err := installedCodex(ctx, home)
	if err != nil {
		var problem *engineProblem
		if errors.As(err, &problem) && (problem.Code == "CODEX_NOT_FOUND" || problem.Code == "UNSUPPORTED") {
			t.Skipf("compatible Codex CLI unavailable: %s", problem.Error())
		}
		t.Fatal(err)
	}
	t.Logf("live codex-cli %s with a disposable Codex home", version)
	f := &codexLiveFixture{t: t, ctx: ctx, home: home, root: root, binary: binary, parent: parent, requests: make(chan string, 32), stream: make(chan struct{})}
	f.upstream = httptest.NewServer(http.HandlerFunc(f.model))
	t.Cleanup(f.upstream.Close)
	config := fmt.Sprintf(`model = "gpt-5.5-codex"
model_provider = "fixture"

[model_providers.fixture]
name = "Disposable model fixture"
base_url = %[1]q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0

[model_providers.fixture-other]
name = "Second disposable model fixture"
base_url = %[1]q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0

[features]
default_mode_request_user_input = true
`, f.upstream.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if len(rules) > 0 {
		dir := filepath.Join(home, "rules")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fixture.rules"), []byte(strings.Join(rules, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	data := filepath.Join(parent, "data")
	storage, err := openCodexStore(data, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.lock.Close() })
	if err := storage.putAll(map[string]string{"owner": strconv.Itoa(codexTestOwner), codexWorkspaceGrantsKey: string(codexJSON([]string{root}))}); err != nil {
		t.Fatal(err)
	}
	workspaces, err := newCodexWorkspaces(storage, home)
	if err != nil {
		t.Fatal(err)
	}
	service, stopService := context.WithCancel(ctx)
	f.supervisor, err = startCodexSupervisor(service, binary, home, true)
	if err != nil {
		stopService()
		t.Fatal(err)
	}
	t.Cleanup(f.supervisor.close)
	t.Cleanup(stopService)
	f.backend, err = newCodexBackend(service, f.supervisor, storage, workspaces, f.upstream.URL, version, nil, newUpstream(f.upstream.URL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopService(); <-f.backend.done })
	f.path = filepath.Join(f.supervisor.dir, "remote.sock")
	f.gateway = &codexGateway{ctx: service, supervisor: f.supervisor, status: func() codexCLIStatus {
		return codexCLIStatus{Type: "status", State: "ready"}
	}}
	if err := f.gateway.listen(f.path, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.gateway.close)
	return f
}

func codexTestDir(t *testing.T) string {
	t.Helper()
	base := ""
	switch runtime.GOOS {
	case "darwin":
		base = "/tmp" // The default macOS temp directory is inside protected /private/var.
	case "windows":
		var err error
		base, err = os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent, err := os.MkdirTemp(base, "iagent-codex-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	parent, err = canonical(parent)
	if err != nil {
		t.Fatal(err)
	}
	return parent
}

func (f *codexLiveFixture) model(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Model string
		Input []json.RawMessage
		Tools []struct{ Name string }
	}
	var raw bytes.Buffer
	if _, err := raw.ReadFrom(http.MaxBytesReader(w, r.Body, 2<<20)); err != nil || json.Unmarshal(raw.Bytes(), &body) != nil {
		http.Error(w, "invalid input", http.StatusBadRequest)
		return
	}
	select {
	case f.requests <- raw.String():
	default:
	}
	n := f.calls.Add(1)
	var user string
	var answered bool
	for _, input := range body.Input {
		var value struct{ Role, Type string }
		_ = json.Unmarshal(input, &value)
		if value.Role == "user" {
			user, answered = string(input), false
		} else if value.Type == "function_call_output" {
			answered = true
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	event := func(typ string, data map[string]any) {
		data["type"] = typ
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, codexJSON(data))
	}
	id := "resp_" + strconv.FormatInt(n, 10)
	itemID := "msg_" + strconv.FormatInt(n, 10)
	event("response.created", map[string]any{"response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}})
	finish := func(item map[string]any) {
		item["status"] = "completed"
		event("response.output_item.done", map[string]any{"item": item, "output_index": 0})
		event("response.completed", map[string]any{"response": map[string]any{"id": id, "model": body.Model, "status": "completed", "output": []any{item},
			"usage": map[string]int{"input_tokens": 9, "output_tokens": 5, "total_tokens": 14}}})
	}
	escape := strings.Contains(user, "ESCAPE_FIXTURE")
	crossRoot := strings.Contains(user, "CROSS_ROOT_FIXTURE")
	tool := strings.Contains(user, "TOOL_FIXTURE")
	if !answered && (strings.Contains(user, "ASK_FIXTURE") || escape || crossRoot || tool) {
		name := "request_user_input"
		var args any = map[string]any{"questions": []any{
			map[string]any{"id": "first", "header": "First", "question": "Choose the first fixture answer", "options": []any{
				map[string]string{"label": "One", "description": "First choice"}, map[string]string{"label": "Two", "description": "Second choice"}}},
			map[string]any{"id": "second", "header": "Second", "question": "Choose the second fixture answer", "options": []any{
				map[string]string{"label": "Three", "description": "Third choice"}, map[string]string{"label": "Four", "description": "Fourth choice"}}},
		}}
		if escape || crossRoot || tool {
			name = "exec_command"
			target := filepath.Join(f.parent, "escape.txt")
			if crossRoot {
				target = filepath.Join(f.parent, "second", "workspace", "escape.txt")
			}
			command := "/usr/bin/touch " + shellArg(target)
			if tool {
				command = "/bin/echo fixture-approval"
			}
			if slices.ContainsFunc(body.Tools, func(tool struct{ Name string }) bool { return tool.Name == "shell_command" }) {
				name = "shell_command"
			}
			commandKey := "cmd"
			if name == "shell_command" {
				commandKey = "command"
			}
			args = map[string]any{commandKey: command, "workdir": f.root}
		}
		arguments := string(codexJSON(args))
		item := map[string]any{"id": "fc_" + id, "type": "function_call", "call_id": "call_" + id, "name": name, "arguments": "", "status": "in_progress"}
		event("response.output_item.added", map[string]any{"item": item, "output_index": 0})
		item["arguments"] = arguments
		finish(item)
		return
	}
	item := map[string]any{"type": "message", "id": itemID, "role": "assistant", "content": []any{}, "status": "in_progress"}
	event("response.output_item.added", map[string]any{"item": item, "output_index": 0})
	event("response.content_part.added", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	event("response.output_text.delta", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "delta": "fixture "})
	w.(http.Flusher).Flush()
	if strings.Contains(user, "STREAM_FIXTURE") {
		select {
		case <-r.Context().Done():
			return
		case <-f.stream:
		}
	}
	if strings.Contains(user, "BLOCK_FIXTURE") {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(12 * time.Second):
		}
	}
	event("response.output_text.delta", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "delta": "回复"})
	item["content"] = []any{map[string]any{"type": "output_text", "text": "fixture 回复", "annotations": []any{}}}
	finish(item)
}

func (f *codexLiveFixture) peer() EnginePeer {
	return EnginePeer{OwnerID: codexTestOwner, PeerID: "fixture-browser", Capabilities: codexCapabilities}
}

func (f *codexLiveFixture) client() *codexRPC {
	f.t.Helper()
	conn, err := dialCodexSocket(f.ctx, f.path, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	c := newCodexRPC(f.ctx, conn, func(codexFrame) {})
	go c.read()
	f.t.Cleanup(func() { c.close(); <-c.done })
	if err := c.initialize(f.ctx, f.home); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *codexLiveFixture) call(c *codexRPC, method string, params, result any) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 6*time.Second)
	defer cancel()
	if err := c.call(ctx, method, params, result); err != nil {
		f.t.Fatalf("%s: %v", method, err)
	}
}

func (f *codexLiveFixture) wait(description string, condition func() bool) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 9*time.Second)
	defer cancel()
	for !condition() {
		select {
		case <-ctx.Done():
			f.t.Fatalf("timed out waiting for %s", description)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func (f *codexLiveFixture) readyTurn(chat string) string {
	f.t.Helper()
	var active string
	f.wait("active native turn", func() bool {
		f.backend.mu.Lock()
		defer f.backend.mu.Unlock()
		active = f.backend.thread(chat).active
		return active != ""
	})
	return active
}

func (f *codexLiveFixture) seed(c *codexRPC) (string, string) {
	f.t.Helper()
	return f.seedAt(c, f.root, "fixture")
}

func (f *codexLiveFixture) seedAt(c *codexRPC, root, provider string) (string, string) {
	f.t.Helper()
	var started struct{ Thread codexThread }
	params := f.backend.hostPolicy(root, root)
	params["historyMode"] = "paginated"
	params["modelProvider"] = provider
	f.call(c, "thread/start", params, &started)
	var reply struct{ Turn codexTurn }
	f.call(c, "turn/start", map[string]any{"threadId": started.Thread.ID, "input": []codexInput{codexTextInput("seed fixture")}}, &reply)
	f.wait("seeded native turn to finish", func() bool {
		var replyThread struct{ Thread codexThread }
		err := c.call(f.ctx, "thread/read", map[string]any{"threadId": started.Thread.ID, "includeTurns": false}, &replyThread)
		if err != nil || replyThread.Thread.Status.Type != "idle" {
			return false
		}
		turns, err := codexReadTurns(f.ctx, c, replyThread.Thread)
		return err == nil && slices.ContainsFunc(turns, func(turn codexTurn) bool {
			return turn.ID == reply.Turn.ID && turn.Status == "completed" && len(turn.Items) >= 2
		})
	})
	return started.Thread.ID, reply.Turn.ID
}

func (f *codexLiveFixture) action(q rpc) codexAction {
	f.t.Helper()
	result, err := f.backend.Call(f.ctx, f.peer(), q)
	if err != nil {
		f.t.Fatalf("%s: %v", q.Op, err)
	}
	action, ok := result.(codexAction)
	if !ok {
		f.t.Fatalf("%s returned %#v", q.Op, result)
	}
	return action
}

func TestCodexNativeWriterConflictAndFork(t *testing.T) {
	f := newCodexLiveFixture(t)
	a, b := f.client(), f.client()
	chat, turn := f.seed(a)
	params := map[string]any{"threadId": chat, "excludeTurns": true, "cwd": f.root}
	var threads struct{ Data []codexThread }
	f.call(b, "thread/list", map[string]int{"limit": 10}, &threads)
	history, err := f.backend.History(f.ctx, f.peer(), chat, 0)
	if err != nil || len(history.Messages) < 2 || history.DigestVersion != 2 || history.Messages[0].TurnID != turn {
		t.Fatalf("read-only history through a foreign writer: %#v, %v", history, err)
	}
	err = b.call(f.ctx, "thread/resume", params, nil)
	var native *codexNativeError
	if !errors.As(err, &native) || native.Code != -32600 || !strings.Contains(native.Message, "active writer") {
		t.Fatalf("native writer conflict = %v", err)
	}
	_, err = f.backend.Call(f.ctx, f.peer(), rpc{Op: "send", Chat: chat, OperationID: "foreign-send", Text: "blocked fixture"})
	var conflict *engineProblem
	if !errors.As(err, &conflict) || conflict.Code != "CONFLICT" || conflict.Reason != "thread_writer" || !conflict.CanRead || !conflict.CanFork {
		t.Fatalf("workbench writer conflict = %#v", err)
	}
	fork := f.action(rpc{Op: "sessions.fork", Chat: chat, LastTurnID: turn, OperationID: "fork-fixture"})
	if fork.Status != codexResolved || fork.Chat == chat || fork.Chat == "" {
		t.Fatalf("fork result = %#v", fork)
	}
	var status struct{ Status string }
	f.call(a, "thread/unsubscribe", params, &status)
	if status.Status != "unsubscribed" {
		t.Fatalf("unsubscribe returned %q", status.Status)
	}
	f.wait("the original thread to finish closing after unsubscribe", func() bool {
		return b.call(f.ctx, "thread/resume", params, nil) == nil
	})
	f.call(b, "thread/unsubscribe", params, nil)
	f.wait("the idle fork to finish closing after unsubscribe", func() bool {
		return b.call(f.ctx, "thread/resume", map[string]any{"threadId": fork.Chat, "excludeTurns": true}, nil) == nil
	})
	t.Log("native -32600, read-only thread views, explicit fork, and writer release verified through separate WebSocket clients")
}

func TestCodexNativeLocalClientRace(t *testing.T) {
	f := newCodexLiveFixture(t)
	local, racer := f.client(), f.client()
	chat, _ := f.seed(local)
	f.call(local, "thread/unsubscribe", map[string]string{"threadId": chat}, nil)
	start := make(chan struct{})
	nativeResult, workbenchResult := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		nativeResult <- racer.call(f.ctx, "thread/resume", map[string]any{"threadId": chat, "excludeTurns": true}, nil)
	}()
	go func() {
		<-start
		_, err := f.backend.Call(f.ctx, f.peer(), rpc{Op: "send", Chat: chat, OperationID: "racing-send", Text: "BLOCK_FIXTURE"})
		workbenchResult <- err
	}()
	close(start)
	nativeErr, workbenchErr := <-nativeResult, <-workbenchResult
	if (nativeErr == nil) == (workbenchErr == nil) {
		t.Fatalf("writer race returned native=%v workbench=%v", nativeErr, workbenchErr)
	}
	if nativeErr != nil {
		var err *codexNativeError
		if !errors.As(nativeErr, &err) || err.Code != -32600 {
			t.Fatalf("native race error = %v", nativeErr)
		}
		turn := f.readyTurn(chat)
		f.action(rpc{Op: "chat.stop", Chat: chat, ExpectedTurnID: turn, OperationID: "race-cleanup"})
	} else {
		var conflict *engineProblem
		if !errors.As(workbenchErr, &conflict) || conflict.Reason != "thread_writer" {
			t.Fatalf("workbench race error = %v", workbenchErr)
		}
	}
	t.Log("native and workbench admissions raced against one shared writer")
}

func TestCodexNativeQueueSteerAndInterrupt(t *testing.T) {
	f := newCodexLiveFixture(t)
	a := f.action(rpc{Op: "send", OperationID: "first-send", Text: "BLOCK_FIXTURE", params: map[string]any{"expectedTurnId": nil}})
	turn := f.readyTurn(a.Chat)
	_, err := f.backend.Call(f.ctx, f.peer(), rpc{Op: "send", Chat: a.Chat, OperationID: "busy-send", Text: "must not steer"})
	var busy *engineProblem
	if !errors.As(err, &busy) || busy.Code != "BUSY" {
		t.Fatalf("busy send = %v", err)
	}
	q := f.action(rpc{Op: "session.queue", Chat: a.Chat, ExpectedTurnID: turn, OperationID: "queued-input", Text: "queue fixture"})
	if q.Status != codexAccepted || q.QueueID == "" {
		t.Fatalf("queue returned %#v", q)
	}
	if _, err := f.backend.unknownAction(q); err != nil {
		t.Fatal(err)
	}
	if status, err := f.backend.operationStatus(f.ctx, q.OperationID); err != nil || status.Status != codexAccepted || status.QueueID != q.QueueID {
		t.Fatalf("lost queue reply did not reconcile natively: %#v, %v", status, err)
	}
	steer := f.action(rpc{Op: "session.steer", Chat: a.Chat, ExpectedTurnID: turn, OperationID: "explicit-steer", Text: "BLOCK_FIXTURE steer"})
	if steer.Status != codexAccepted || steer.TurnID != turn {
		t.Fatalf("steer returned %#v", steer)
	}
	h, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0)
	if err != nil || !h.Busy || len(h.Messages) == 0 {
		t.Fatalf("active history = %#v, %v", h, err)
	}
	stopped := f.action(rpc{Op: "chat.stop", Chat: a.Chat, ExpectedTurnID: turn, OperationID: "explicit-stop"})
	if stopped.Status != codexResolved {
		t.Fatalf("interrupt returned before turn completed: %#v", stopped)
	}
	f.wait("Codex to persist the queued input or leave it natively queued after interrupt", func() bool {
		action, _ := f.backend.operationStatus(f.ctx, q.OperationID)
		return action.Status == codexResolved || action.Status == codexAccepted
	})
	t.Log("idle admission, native queue, separate steer, and interrupt-to-completion verified")
}

func TestCodexNativeIdleSendAndTurnModels(t *testing.T) {
	f := newCodexLiveFixture(t)
	request := rpc{Op: "send", OperationID: "direct-idle-send", Text: "STREAM_FIXTURE"}
	a := f.action(request)
	if a.Status != codexAccepted || !codexID(a.TurnID) || a.QueueID != "" || !codexID(a.Chat) {
		t.Fatalf("idle turn/start receipt = %+v", a)
	}
	if turn := f.readyTurn(a.Chat); turn != a.TurnID {
		t.Fatalf("turn/start recorded %s, active turn is %s", a.TurnID, turn)
	}
	child, err := f.supervisor.child()
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := f.backend.nativeQueue(f.ctx, child.rpc, a.Chat); err != nil || len(queued) != 0 {
		t.Fatalf("idle send native queue = %+v, %v", queued, err)
	}
	if retry := f.action(request); retry.Chat != a.Chat || retry.TurnID != a.TurnID || retry.QueueID != "" {
		t.Fatalf("idle send replay = %+v", retry)
	}
	var streaming historySnapshot
	f.wait("live assistant text and configured model", func() bool {
		streaming, err = f.backend.History(f.ctx, f.peer(), a.Chat, 0)
		return err == nil && streaming.Busy && slices.ContainsFunc(streaming.Messages, func(m historyMessage) bool {
			return m.TurnID == a.TurnID && m.Role == "assistant" && m.Text == "fixture " && m.Source != nil && m.Source.Model == "gpt-5.5-codex"
		})
	})
	f.supervisor.publish(codexNativeEvent{generation: child.generation, rpc: child.rpc, frame: codexFrame{Method: "model/rerouted",
		Params: codexJSON(map[string]string{"threadId": a.Chat, "turnId": a.TurnID, "toModel": "fixture-reroute"})}})
	f.wait("model reroute in the live transcript", func() bool {
		page, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0)
		return err == nil && slices.ContainsFunc(page.Messages, func(m historyMessage) bool {
			return m.TurnID == a.TurnID && m.Source != nil && m.Source.Model == "fixture-reroute"
		})
	})
	close(f.stream)
	var complete historySnapshot
	f.wait("persisted turn text and durable resolution", func() bool {
		complete, err = f.backend.History(f.ctx, f.peer(), a.Chat, 0)
		status, statusErr := f.backend.operationStatus(f.ctx, a.OperationID)
		return err == nil && statusErr == nil && status.Status == codexResolved && !complete.Busy && slices.ContainsFunc(complete.Messages, func(m historyMessage) bool {
			return m.TurnID == a.TurnID && m.Text == "fixture 回复" && m.Source != nil && m.Source.Model == "fixture-reroute"
		})
	})
	watch := newHistoryWatch(a.Chat, "stream-fixture", 0, streaming, streaming.digest())
	update, changed := watch.update(complete)
	if complete.generation != streaming.generation || !changed || update.Event != "history.update" || update.Digest != complete.digest() {
		t.Fatalf("stream completion did not produce an incremental v2 history update: %+v", update)
	}

	local := f.client()
	f.wait("idle writer handoff for the second model", func() bool {
		return local.call(f.ctx, "thread/resume", map[string]any{"threadId": a.Chat, "excludeTurns": true}, nil) == nil
	})
	var second struct{ Turn codexTurn }
	f.call(local, "turn/start", map[string]any{"threadId": a.Chat, "model": "gpt-5.4", "input": []codexInput{codexTextInput("second model fixture")}}, &second)
	f.wait("two assistant turns to retain their individual models", func() bool {
		page, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0)
		if err != nil || page.Busy {
			return false
		}
		models := map[string]string{}
		for _, m := range page.Messages {
			if m.Role == "assistant" && m.Source != nil {
				models[m.TurnID] = m.Source.Model
			}
		}
		return models[a.TurnID] == "fixture-reroute" && models[second.Turn.ID] == "gpt-5.4"
	})
	t.Log("direct turn/start receipt, idempotent replay, streaming history updates, model reroute, and per-turn model attribution verified")
}

func TestCodexNativeApprovalConvergence(t *testing.T) {
	f := newCodexLiveFixture(t)
	watcher := f.client()
	a := f.action(rpc{Op: "send", OperationID: "question-send", Text: "ASK_FIXTURE"})
	turn := f.readyTurn(a.Chat)
	var approval sessionAttention
	f.wait("blocking native user input to appear on the attention bar", func() bool {
		for _, item := range f.backend.activity().Items {
			if item.Chat == a.Chat && item.Attention != nil && len(*item.Attention) == 1 {
				approval = (*item.Attention)[0]
				return approval.Kind == "question" && approval.Actionable
			}
		}
		return false
	})
	history, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0)
	if err != nil || len(history.Approvals) != 1 || !strings.Contains(history.Approvals[0].bridgeFields, "first") {
		t.Fatalf("approval overlay = %+v, %v", history.Approvals, err)
	}
	decision := f.action(rpc{Op: "ask_user", Chat: a.Chat, ExpectedTurnID: turn, Decision: approval.ID, OperationID: "answer-question",
		AnswersByID: map[string][]string{"first": {"One"}, "second": {"Four"}}})
	if decision.Status != codexAccepted && decision.Status != codexResolved {
		t.Fatalf("answer status = %#v", decision)
	}
	f.wait("native serverRequest/resolved convergence", func() bool {
		status, _ := f.backend.operationStatus(f.ctx, decision.OperationID)
		history, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0)
		return err == nil && status.Status == codexResolved && len(history.Approvals) == 0
	})
	// A separate native connection can read and acquire the thread after the request settles.
	f.wait("approval turn and writer release", func() bool {
		return watcher.call(f.ctx, "thread/resume", map[string]any{"threadId": a.Chat, "excludeTurns": true}, nil) == nil
	})
	t.Log("named multi-question answers and serverRequest/resolved cleared the shared approval card and released the writer")
}

func TestCodexNativePermissionCeilingAndLocalImage(t *testing.T) {
	f := newCodexLiveFixture(t)
	outside := filepath.Join(f.parent, "outside.txt")
	if err := os.WriteFile(outside, []byte("private fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(f.root, "linked.txt")); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"../outside.txt", "linked.txt"} {
			if value, err := f.backend.Call(f.ctx, f.peer(), rpc{Op: "files.read", Project: codexProjectID(f.root), Path: path}); err == nil {
				t.Fatalf("workspace escape %q returned %#v", path, value)
			}
		}
	}
	if _, err := f.backend.Call(f.ctx, f.peer(), rpc{Op: "send", OperationID: "outside-cwd", Text: "fixture",
		params: map[string]any{"expectedTurnId": nil, "cwd": f.parent}}); err == nil {
		t.Fatal("browser-supplied CWD escaped the grant")
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	call := func(q rpc) any {
		t.Helper()
		value, err := f.backend.Call(f.ctx, f.peer(), q)
		if err != nil {
			t.Fatalf("%s: %v", q.Op, err)
		}
		return value
	}
	begin := call(rpc{Op: "media.upload.begin", Name: "fixture.png", MIME: "image/png", Size: int64(img.Len())})
	id := begin.(map[string]any)["uploadId"].(string)
	call(rpc{Op: "media.upload.chunk", UploadID: id, Data: base64.StdEncoding.EncodeToString(img.Bytes())})
	call(rpc{Op: "media.upload.finish", UploadID: id, SHA256: digest(img.Bytes())})
	a := f.action(rpc{Op: "send", OperationID: "send-image", Text: "image fixture", AttachmentIDs: []string{id}})
	select {
	case raw := <-f.requests:
		if !strings.Contains(raw, "data:image/png;base64,") {
			t.Fatal("Codex did not pass the staged localImage to the local model")
		}
	case <-f.ctx.Done():
		t.Fatal("local model did not receive the staged image")
	}
	f.wait("staging cleanup after native consumption", func() bool {
		_, err := os.Stat(filepath.Join(f.backend.media.dir, id+".image"))
		action, _ := f.backend.operationStatus(f.ctx, a.OperationID)
		return errors.Is(err, os.ErrNotExist) && action.Status == codexResolved
	})
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		attempt := f.action(rpc{Op: "send", OperationID: "native-escape", Text: "ESCAPE_FIXTURE",
			params: map[string]any{"expectedTurnId": nil, "sandbox": "danger-full-access", "approvalPolicy": "never"}})
		f.wait("native sandbox to report the denied command to the model", func() bool {
			for len(f.requests) > 0 {
				raw := <-f.requests
				if strings.Contains(raw, "function_call_output") && strings.Contains(raw, "escape.txt") &&
					(strings.Contains(raw, "Operation not permitted") || strings.Contains(raw, "Permission denied")) {
					return true
				}
			}
			return false
		})
		f.wait("sandbox test turn to finish", func() bool {
			h, err := f.backend.History(f.ctx, f.peer(), attempt.Chat, 0)
			return err == nil && !h.Busy && len(h.Messages) >= 2
		})
		if _, err := os.Stat(filepath.Join(f.parent, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("native command escaped the workspace ceiling: %v", err)
		}
	}
	t.Log("native localImage delivery, upload cleanup, canonical filesystem limits, and a denied out-of-root write verified")
}

func TestCodexNativeMultiWorkspaceDiscovery(t *testing.T) {
	f := newCodexLiveFixture(t)
	local := f.client()
	second := filepath.Join(f.parent, "second", "workspace")
	configured := filepath.Join(f.parent, "configured [project]")
	registered := filepath.Join(f.parent, "native-project")
	checkout := filepath.Join(f.home, "worktrees", "fixture-id", "checkout")
	private := filepath.Join(f.home, "private")
	for _, path := range []string{second, configured, registered, filepath.Dir(checkout), private} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config, err := os.OpenFile(filepath.Join(f.home, "config.toml"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(config, "\n[projects.%q]\ntrust_level = \"trusted\"\n", configured)
	closeErr := config.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("cannot save project config: %v, %v", err, closeErr)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "git", args...)
		cmd.Dir = registered
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(registered, "fixture.txt"), []byte("linked worktree fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", "fixture.txt")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false", "commit", "-qm", "Fixture")
	git("worktree", "add", "--detach", checkout, "HEAD")
	f.call(local, "project/create", map[string]any{"idempotencyKey": "native-project-fixture", "name": "Native projects",
		"roots": []map[string]string{{"path": registered}, {"path": checkout}, {"path": private}}}, nil)
	archivedChat, _ := f.seedAt(local, second, "fixture-other")
	f.call(local, "thread/archive", map[string]string{"threadId": archivedChat}, nil)
	activeChat, _ := f.seed(local)
	outsideChat, _ := f.seedAt(local, private, "fixture")

	call := func(q rpc) any {
		t.Helper()
		value, err := f.backend.Call(f.ctx, f.peer(), q)
		if err != nil {
			t.Fatalf("%s: %v", q.Op, err)
		}
		return value
	}
	id := func(path string) string { return "codex-" + digest([]byte(pathKey(path)))[:24] }
	projectIDs := map[string]string{
		id(f.root): filepath.Base(f.parent) + "/workspace", id(second): "second/workspace", id(configured): filepath.Base(configured),
		id(registered): "native-project", id(checkout): "checkout",
	}
	projects := call(rpc{Op: "projects"}).([]map[string]any)
	if len(projects) != len(projectIDs) {
		t.Fatalf("discovered projects = %+v", projects)
	}
	for _, project := range projects {
		if len(project) != 3 || project["rootId"] != project["id"] || project["name"] != projectIDs[project["id"].(string)] {
			t.Fatalf("invalid project descriptor %+v", project)
		}
	}
	state := call(rpc{Op: "state"}).(map[string]any)
	if sessions := state["chats"].([]codexSession); len(sessions) != 1 || sessions[0].ID != activeChat || sessions[0].Project != id(f.root) {
		t.Fatalf("active sessions = %+v, private thread = %s", sessions, outsideChat)
	}
	archived := call(rpc{Op: "sessions.list", params: map[string]any{"archived": true}}).([]codexSession)
	if len(archived) != 1 || archived[0].ID != archivedChat || archived[0].Project != id(second) || archived[0].ProviderID != "fixture-other" || archived[0].Model != "gpt-5.5-codex" {
		t.Fatalf("archived sessions across model providers = %+v", archived)
	}
	roots := call(rpc{Op: "workspace-roots", Project: id(second)}).([]map[string]any)
	if len(roots) != 1 || roots[0]["project"] != id(second) || roots[0]["revision"] != id(second) {
		t.Fatalf("selected workspace roots = %+v", roots)
	}
	for _, q := range []rpc{
		{Op: "files.list", Project: id(f.root), RootID: id(second)},
		{Op: "workspace-roots", Project: id(private)},
		{Op: "session.queueState", Chat: activeChat, Project: id(second)},
		{Op: "projects.open", Path: private},
	} {
		var problem *engineProblem
		if _, err := f.backend.Call(f.ctx, f.peer(), q); !errors.As(err, &problem) || problem.Code != "FORBIDDEN" {
			t.Fatalf("cross-root or private %s = %v", q.Op, err)
		}
	}
	if _, err := f.backend.History(f.ctx, f.peer(), outsideChat, 0); err == nil {
		t.Fatal("private thread history was exposed")
	}
	file := call(rpc{Op: "files.read", RootID: id(checkout), Path: "fixture.txt"}).(fileText)
	if file.Text != "linked worktree fixture" {
		t.Fatalf("linked worktree file = %+v", file)
	}
	for _, op := range []string{"git.status", "git.diff", "git.branches"} {
		var problem *engineProblem
		if _, err := f.backend.Call(f.ctx, f.peer(), rpc{Op: op, Project: id(checkout), Path: "fixture.txt"}); !errors.As(err, &problem) || problem.Code != "UNSUPPORTED" {
			t.Fatalf("linked worktree %s = %v", op, err)
		}
	}
	added := filepath.Join(f.parent, "explicit-project")
	if err := os.Mkdir(added, 0700); err != nil {
		t.Fatal(err)
	}
	if project := call(rpc{Op: "projects.open", Path: added}).(map[string]any); project["id"] != id(added) {
		t.Fatalf("open project = %+v", project)
	}
	if paths := codexWorkspaceGrants(f.backend.workspaces.storage); !slices.Equal(paths, []string{f.root, added}) {
		t.Fatalf("persisted grants = %v", paths)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		a := f.action(rpc{Op: "send", Project: id(f.root), OperationID: "cross-root-send", Text: "CROSS_ROOT_FIXTURE"})
		f.wait("single-root sandbox to deny a write to the other authorized project", func() bool {
			for len(f.requests) > 0 {
				raw := <-f.requests
				if strings.Contains(raw, "function_call_output") && strings.Contains(raw, "escape.txt") &&
					(strings.Contains(raw, "Operation not permitted") || strings.Contains(raw, "Permission denied")) {
					return true
				}
			}
			return false
		})
		if history, err := f.backend.History(f.ctx, f.peer(), a.Chat, 0); err != nil || history.Project != id(f.root) {
			t.Fatalf("new send history project = %q, %v", history.Project, err)
		}
		if _, err := os.Stat(filepath.Join(second, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sibling workspace was writable: %v", err)
		}
	}
	t.Log("active and archived provider discovery, config and native project roots, explicit grants, linked files, and single-root access verified")
}

func TestCodexNativeDesktopVersionProbe(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS canonical Desktop socket probe")
	}
	f := newCodexLiveFixture(t)
	dir := filepath.Join(f.home, "app-server-control")
	if err := codexPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "app-server-control.sock")
	bind := path
	if len(path) >= 100 {
		bind = filepath.Join(f.supervisor.dir, "desktop.sock")
		if err := os.Symlink(bind, path); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.gateway.listen(bind, false); err != nil {
		t.Fatal(err)
	}
	probeBinary := f.binary
	if bundle, bundled, err := findCodexDesktop(f.ctx); err == nil {
		probeBinary = bundled
		t.Logf("verified official Desktop signature at %s", bundle)
	}
	cmd := exec.CommandContext(f.ctx, probeBinary, "app-server", "daemon", "version")
	cmd.Env, cmd.Dir = codexProcessEnv(f.home), f.root
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var version struct{ AppServerVersion, Status string }
	if json.Unmarshal(output, &version) != nil || version.Status != "running" || version.AppServerVersion != f.backend.version {
		t.Fatalf("disposable daemon probe = %s", output)
	}
	if err := f.gateway.listen(bind, false); err == nil {
		t.Fatal("a second listener replaced the occupied Desktop socket")
	}
	t.Logf("daemon version verified the canonical gateway socket: %s", strings.TrimSpace(string(output)))
}

func TestCodexNativeProcessWriterLock(t *testing.T) {
	f := newCodexLiveFixture(t)
	local := f.client()
	chat, turn := f.seed(local)
	other, err := startCodexSupervisor(f.ctx, f.binary, f.home, true)
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	child, err := other.child()
	if err != nil {
		t.Fatal(err)
	}
	params := f.backend.hostPolicy(f.root, f.root)
	params["threadId"], params["excludeTurns"] = chat, true
	err = child.rpc.call(f.ctx, "thread/resume", params, nil)
	var native *codexNativeError
	if !errors.As(err, &native) || native.Code != -32600 || !strings.Contains(native.Message, "already has an active writer") {
		t.Fatalf("separate native process returned %v", err)
	}
	plain, err := f.backend.readThread(f.ctx, child.rpc, chat)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := codexReadTurns(f.ctx, child.rpc, plain)
	if err != nil || len(turns) != 1 || turns[0].ID != turn || len(turns[0].Items) < 2 {
		t.Fatalf("separate native process could not read the held thread: %#v, %v", turns, err)
	}
	params["lastTurnId"], params["deferGoalContinuation"] = turn, true
	var fork codexWriterReply
	f.call(child.rpc, "thread/fork", params, &fork)
	if fork.Thread.ID == chat || !f.backend.writerPolicy(fork, f.root, f.root) {
		t.Fatalf("separate native process could not fork under the host policy: %#v", fork)
	}
	delete(params, "lastTurnId")
	delete(params, "deferGoalContinuation")
	f.call(local, "thread/unsubscribe", map[string]string{"threadId": chat}, nil)
	f.wait("the native file writer lock to release", func() bool {
		return child.rpc.call(f.ctx, "thread/resume", params, nil) == nil
	})
	t.Log("a second native app-server returned -32600, read and forked the held thread, and acquired the writer after unsubscribe")
}

func TestCodexNativeEnroll(t *testing.T) {
	f := newCodexLiveFixture(t)
	t.Setenv("CODEX_HOME", f.home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", f.parent)
	} else {
		t.Setenv("HOME", f.parent)
	}
	authority, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key := "iac_" + b64.EncodeToString(authority.PublicKey().Bytes()) + "." + randomID(24)
	registered := make(chan string, 3)
	var registrations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/site-api/coding/device-key/redeem" || r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "invalid enrollment", http.StatusForbidden)
			return
		}
		var data struct {
			Device, Proof string
			Owner         int64
		}
		var owner int64
		if registrations.Load() != 0 {
			owner = codexTestOwner
		}
		if json.NewDecoder(r.Body).Decode(&data) != nil || data.Owner != owner {
			http.Error(w, "invalid device identity", http.StatusBadRequest)
			return
		}
		channel, err := keysFor(authority, data.Device, "enrollment", true)
		if err != nil {
			http.Error(w, "invalid channel", http.StatusBadRequest)
			return
		}
		raw, _ := b64.DecodeString(data.Proof)
		opened, err := channel.open(raw)
		if err != nil || string(opened) != key {
			http.Error(w, "invalid proof", http.StatusForbidden)
			return
		}
		registered <- data.Device
		registrations.Add(1)
		jsonReply(w, 200, deviceKeyResponse{Owner: codexTestOwner, Settings: agentSettings{MultiRelay: true}})
	}))
	defer server.Close()
	dir := filepath.Join(f.parent, "enrolled")
	enroll := func(workspace ...string) codexCLIStatus {
		t.Helper()
		var output bytes.Buffer
		args := append([]string{"enroll", "--data", dir, "--server", server.URL, "--key-stdin"}, workspace...)
		if err := codexCLI(f.ctx, args, strings.NewReader(key+"\n"), &codexStatusOutput{w: &output}); err != nil {
			t.Fatal(err)
		}
		var status codexCLIStatus
		if json.Unmarshal(output.Bytes(), &status) != nil || status.Type != "enrolled" || status.Owner != codexTestOwner || status.DeviceKind != codexKind || strings.Contains(output.String(), key) {
			t.Fatalf("invalid enrollment status %s", output.String())
		}
		if id := <-registered; id != status.DeviceID {
			t.Fatal("persisted identity and the enrolled device do not match")
		}
		return status
	}
	first := enroll()
	meta, err := readDeviceMetadata(dir)
	if err != nil || meta[codexWorkspaceGrantsKey] != "[]" || meta["codexServer"] != server.URL || meta["connection"] != "" {
		t.Fatalf("invalid zero-workspace enrollment metadata: %v, %v", meta, err)
	}
	file := filepath.Join(dir, "device.json")
	delete(meta, codexWorkspaceGrantsKey)
	meta["codexWorkspace"] = f.root
	if err := savePrivateFile(file, codexJSON(meta)); err != nil {
		t.Fatal(err)
	}
	if s := enroll(); s.DeviceID != first.DeviceID {
		t.Fatal("re-enrollment changed the device identity")
	}
	additional := filepath.Join(f.parent, "project with spaces")
	if err := os.Mkdir(additional, 0700); err != nil {
		t.Fatal(err)
	}
	enroll("--workspace", "~/project with spaces")
	var persisted struct {
		CodexWorkspaces []string
		CodexWorkspace  *string
	}
	raw, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(raw, &persisted) != nil || persisted.CodexWorkspace != nil || !slices.Equal(persisted.CodexWorkspaces, []string{f.root, additional}) {
		t.Fatalf("workspace grant migration = %+v, %v", persisted, err)
	}
	t.Log("authenticated enrollment without a workspace, same-account re-enrollment, legacy grant migration, and tilde expansion verified")
}

func TestCodexNativeGracefulHandoff(t *testing.T) {
	f := newCodexLiveFixture(t)
	t.Setenv("CODEX_HOME", f.home)
	dir := filepath.Join(f.parent, "handoff")
	storage, err := openCodexStore(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.putAll(map[string]string{"owner": strconv.Itoa(codexTestOwner), "codexServer": f.upstream.URL}); err != nil {
		t.Fatal(err)
	}
	if err := storage.lock.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ctx, cancel := context.WithCancel(f.ctx)
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			done <- runCodexDevice(ctx, dir, f.home, f.binary, f.backend.version, &codexStatusOutput{w: io.Discard})
		}()
		var status codexCLIStatus
		f.wait("zero-workspace daemon gateway", func() bool {
			status, err = codexServiceRequest(ctx, dir, "status", 0)
			return err == nil && status.Socket != ""
		})
		client := codexUnixClient(status.Socket, 0)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/_iagent/stop", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Origin", "http://localhost")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		client.CloseIdleConnections()
		if response.StatusCode != http.StatusForbidden {
			t.Fatalf("browser-origin stop returned HTTP %d", response.StatusCode)
		}
		var output bytes.Buffer
		if err := codexCLI(ctx, []string{"stop", "--data", dir}, strings.NewReader(""), &codexStatusOutput{w: &output}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("daemon remained live after stop")
		}
		for _, path := range []string{status.Socket, filepath.Join(dir, "gateway.json")} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("daemon did not remove %s: %v", path, err)
			}
		}
		if !strings.Contains(output.String(), `"state":"stopped"`) {
			t.Fatalf("unexpected stop status %s", output.String())
		}
		cancel()
	}
	if err := stopCodexDevice(f.ctx, dir); err != nil {
		t.Fatalf("idempotent stop: %v", err)
	}
	t.Log("private stop released the device lock and remote socket, then the same zero-workspace device started again")
}

func TestCodexNativeToolApproval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell approval fixture")
	}
	f := newCodexLiveFixture(t, `prefix_rule(pattern = ["/bin/echo"], decision = "prompt")`)
	a := f.action(rpc{Op: "send", OperationID: "tool-approval-send", Text: "TOOL_FIXTURE"})
	var approval sessionAttention
	f.wait("the native commandExecution approval", func() bool {
		for _, item := range f.backend.activity().Items {
			if item.Chat == a.Chat && item.Attention != nil && len(*item.Attention) == 1 {
				approval = (*item.Attention)[0]
				return approval.Kind == "approval" && approval.Actionable
			}
		}
		return false
	})
	decision := f.action(rpc{Op: "command.decide", OperationID: "tool-approval-response", Chat: a.Chat,
		ExpectedTurnID: approval.TurnID, Decision: approval.ID, Action: "decline"})
	f.wait("the native tool approval to settle", func() bool {
		status, _ := f.backend.operationStatus(f.ctx, decision.OperationID)
		return status.Status == codexResolved
	})
	t.Log("a native commandExecution approval was declined and resolved through the workbench")
}

func TestCodexNativeLocalApprovalConvergence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell approval fixture")
	}
	f := newCodexLiveFixture(t, `prefix_rule(pattern = ["/bin/echo"], decision = "prompt")`)
	conn, err := dialCodexSocket(f.ctx, f.path, 0)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan codexFrame, 1)
	local := newCodexRPC(f.ctx, conn, func(frame codexFrame) {
		if frame.Method == "item/commandExecution/requestApproval" {
			requests <- frame
		}
	})
	go local.read()
	defer func() { local.close(); <-local.done }()
	if err := local.initialize(f.ctx, f.home); err != nil {
		t.Fatal(err)
	}
	chat, _ := f.seed(local)
	f.call(local, "turn/start", map[string]any{"threadId": chat, "input": []codexInput{codexTextInput("TOOL_FIXTURE")}}, nil)
	var request codexFrame
	select {
	case request = <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("the local Codex client did not receive a command approval")
	}
	var params struct{ Kind string }
	if json.Unmarshal(request.Params, &params) != nil || params.Kind != "command" {
		t.Fatalf("expected a native command request, got %s", params.Kind)
	}
	f.wait("a native approval to appear in the workbench", func() bool {
		b := f.backend
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, a := range b.thread(chat).approvals {
			if a.kind == "approval" && !a.pending().Actionable {
				return true
			}
		}
		return false
	})
	if err := local.write(f.ctx, codexFrame{ID: request.ID, Result: codexJSON(map[string]string{"decision": "decline"})}); err != nil {
		t.Fatal(err)
	}
	f.wait("the local resolution to clear the workbench approval", func() bool {
		b := f.backend
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.thread(chat).approvals) == 0
	})
	t.Log("a real local Codex reply cleared the workbench approval through serverRequest/resolved")
}
