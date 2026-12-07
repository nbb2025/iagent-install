//go:build !pi_desktop_bridge

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCodexResponsesProxy(t *testing.T) {
	const firstToken, nextToken = "fixture-access-first", "fixture-access-next"
	const firstKey, nextKey = "sk-fixture-proxy-first", "sk-fixture-proxy-next"
	release := make(chan struct{})
	requests := make(chan string, 4)
	keys := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/keys":
			group := r.URL.Query().Get("group_id")
			keys <- group + " " + r.Header.Get("Authorization")
			id, _ := strconv.ParseInt(group, 10, 64)
			key := firstKey
			if id == 2 {
				key = nextKey
			}
			jsonReply(w, 200, map[string]any{"code": 0, "data": map[string]any{
				"items": []workspaceKey{{ID: id, Name: "聊天", Key: key, Status: "active", Group: id}},
			}})
		case "/v1/responses":
			body, _ := io.ReadAll(r.Body)
			requests <- r.Header.Get("Authorization") + " " + string(body)
			if strings.Contains(string(body), "upstream failure") {
				w.Header().Set("X-Upstream-Authorization", "Bearer "+nextKey)
				http.Error(w, nextToken+" Bearer "+nextKey, http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(string(body), "first model") {
				half := len(firstKey) / 2
				fmt.Fprint(w, "data: first\n\ndata: Bearer "+firstKey[:half])
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				fmt.Fprint(w, firstKey[half:]+" "+firstToken+"\n\n")
			} else {
				fmt.Fprint(w, "data: switched\n\n")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	api := newUpstream(upstream.URL)
	t.Cleanup(api.client.CloseIdleConnections)
	proxy, err := startCodexResponsesProxy(ctx, api)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.close)
	route := proxy.bind(nil, codexRouteBinding{owner: codexTestOwner, group: 1, token: firstToken, model: "first model"})
	base := proxy.provider(route)["base_url"].(string)
	if !strings.HasPrefix(base, "http://127.0.0.1:") || strings.Contains(base, route.secret) {
		t.Fatal("expected a loopback route URL with no credentials")
	}
	post := func(auth, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	bearer := "Bearer " + route.secret
	for _, test := range []struct {
		auth, body string
		status     int
	}{
		{"", `{"model":"first model"}`, http.StatusUnauthorized},
		{"Bearer wrong-token", `{"model":"first model"}`, http.StatusUnauthorized},
		{bearer, `{"model":"other model"}`, http.StatusForbidden},
		{bearer, `{"Model":"other model","model":"first model"}`, http.StatusBadRequest},
	} {
		resp := post(test.auth, test.body)
		_ = resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Fatalf("route rejection returned HTTP %d, want %d", resp.StatusCode, test.status)
		}
	}
	if len(keys) != 0 || len(requests) != 0 {
		t.Fatal("a rejected route request reached iAgent")
	}

	const first = `{"model":"first model","stream":true}`
	resp := post(bearer, first)
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("first chunk before upstream completion = %q, %v", line, err)
	}
	close(release)
	rest, err := io.ReadAll(reader)
	if err != nil || string(rest) != "\ndata: Bearer [REDACTED] [REDACTED]\n\n" {
		t.Fatalf("stream redaction = %q, %v", rest, err)
	}
	if lookup, forwarded := <-keys, <-requests; lookup != "1 Bearer "+firstToken || forwarded != "Bearer "+firstKey+" "+first {
		t.Fatal("the route did not inject the first group's key")
	}

	proxy.bind(route, codexRouteBinding{owner: codexTestOwner, group: 2, token: nextToken, model: "next model"})
	const next = `{"model":"next model","stream":true}`
	resp = post(bearer, next)
	if body, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != 200 || string(body) != "data: switched\n\n" {
		t.Fatalf("rebound route returned HTTP %d, %q, %v", resp.StatusCode, body, err)
	}
	if lookup, forwarded := <-keys, <-requests; lookup != "2 Bearer "+nextToken || forwarded != "Bearer "+nextKey+" "+next {
		t.Fatal("the same route did not inject the newly selected group's key")
	}
	resp = post(bearer, `{"model":"next model","input":"upstream failure"}`)
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusForbidden || !json.Valid(body) || bytes.Contains(body, []byte(nextToken)) ||
		bytes.Contains(body, []byte(nextKey)) || resp.Header.Get("X-Upstream-Authorization") != "" {
		t.Fatal("upstream errors must return clean JSON with no credential headers or body")
	}
}

type codexIagentRequest struct {
	Authorization string
	Model         string
	Reasoning     struct{ Effort string }
}

func TestCodexIagentLiveIsolationAndResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	parent := codexTestDir(t)
	home, root, data := filepath.Join(parent, "user", ".codex"), filepath.Join(parent, "workspace"), filepath.Join(parent, "device")
	for _, dir := range []string{home, root} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CODEX_SQLITE_HOME", home)
	binary, version, err := installedCodex(ctx, home)
	if err != nil {
		var problem *engineProblem
		if errors.As(err, &problem) && (problem.Code == "CODEX_NOT_FOUND" || problem.Code == "UNSUPPORTED") {
			t.Skipf("compatible Codex CLI unavailable: %s", problem.Error())
		}
		t.Fatal(err)
	}
	t.Logf("live codex-cli %s with disposable native and isolated Codex homes", version)

	platforms := []string{"openai", "anthropic", "gemini", "grok", "deepseek", "kimi", "zhipu", "minimax", "composite", "AntiGravity", "video", "anthropic"}
	ids := []string{"gpt-5.5-codex", "claude-sonnet-4-6", "gemini-3.1-pro", "grok-4", "deepseek-v3", "kimi-k2.5",
		"glm-5", "minimax-m2.5", "composite-chat", "antigravity-chat", "video-only", "claude-code-only"}
	groups := make([]availableGroup, len(platforms))
	models := make([]model, len(platforms))
	for i, platform := range platforms {
		id := int64(i + 1)
		groups[i] = availableGroup{ID: id, Name: "Group " + strconv.FormatInt(id, 10), Platform: platform, Status: "active", ClaudeOnly: i == len(platforms)-1}
		models[i] = model{ID: ids[i], Name: ids[i], Group: id, Platform: platform}
	}
	const login, rotatedLogin = "fixture-codex-access-token", "fixture-codex-access-rotated"
	key := func(group string) string { return "sk-codex-iagent-fixture-" + group }
	stream := make(chan struct{})
	mock := &codexLiveFixture{t: t, ctx: ctx, root: root, parent: parent, stream: stream}
	requests := make(chan codexIagentRequest, 12)
	keys := make(chan string, 12)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		account := auth == "Bearer "+login || auth == "Bearer "+rotatedLogin
		if strings.HasPrefix(r.URL.Path, "/api/v1/") && !account {
			http.Error(w, "fixture login required", http.StatusUnauthorized)
			return
		}
		reply := func(data any) { jsonReply(w, 200, map[string]any{"code": 0, "data": data}) }
		switch r.URL.Path {
		case "/api/v1/auth/me":
			reply(identity{ID: codexTestOwner})
		case "/api/v1/groups/available":
			reply(groups)
		case "/api/v1/groups/rates":
			reply(map[int64]float64{2: 0.75})
		case "/site-api/models":
			jsonReply(w, 200, publicModelCatalog{Models: models})
		case "/api/v1/keys":
			group := r.URL.Query().Get("group_id")
			id, _ := strconv.ParseInt(group, 10, 64)
			keys <- group + " " + auth
			status := "active"
			if id == 1 {
				status = "disabled"
			}
			reply(map[string]any{"items": []workspaceKey{{ID: id, Name: "聊天", Status: status, Group: id, Key: key(group)}}})
		case "/v1/responses":
			raw, err := io.ReadAll(r.Body)
			var request codexIagentRequest
			if err != nil || json.Unmarshal(raw, &request) != nil {
				http.Error(w, "fixture request could not be read", http.StatusBadRequest)
				return
			}
			request.Authorization = auth
			requests <- request
			r.Body = io.NopCloser(bytes.NewReader(raw))
			mock.model(w, r)
		case "/native/responses":
			mock.model(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	config := fmt.Sprintf(`model = "gpt-5.5-codex"
model_provider = "fixture"

[model_providers.fixture]
name = "Disposable native fixture"
base_url = %q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0
`, upstream.URL+"/native")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}

	open := func(create bool) (*codexBackend, *peer, func()) {
		t.Helper()
		storage, err := openCodexStore(data, create)
		if err != nil {
			t.Fatal(err)
		}
		service, stop := context.WithCancel(ctx)
		var once sync.Once
		var native *codexSupervisor
		var backend *codexBackend
		api := newUpstream(upstream.URL)
		closeService := func() {
			once.Do(func() {
				stop()
				if backend != nil {
					<-backend.done
				}
				if native != nil {
					native.close()
				}
				api.client.CloseIdleConnections()
				_ = storage.lock.Close()
			})
		}
		t.Cleanup(closeService)
		if create {
			if err := storage.putAll(map[string]string{"owner": strconv.Itoa(codexTestOwner), codexWorkspaceGrantsKey: string(codexJSON([]string{root}))}); err != nil {
				t.Fatal(err)
			}
		}
		workspaces, err := newCodexWorkspaces(storage, home)
		if err != nil {
			t.Fatal(err)
		}
		native, err = startCodexSupervisor(service, binary, home, true)
		if err != nil {
			t.Fatal(err)
		}
		backend, err = newCodexBackend(service, native, storage, workspaces, upstream.URL, version, nil, api)
		if err != nil {
			t.Fatal(err)
		}
		a := &agent{owner: codexTestOwner, api: api}
		transport := &peer{a: a, ctx: service, id: "fixture-browser", active: "relay"}
		if _, err := transport.dispatch(rpc{Op: "authorize", Token: login}, "relay", backend); err != nil {
			t.Fatal(err)
		}
		return backend, transport, closeService
	}
	backend, transport, stop := open(true)
	call := func(q rpc) any {
		t.Helper()
		if q.Op == "send" {
			q.params = map[string]any{"expectedTurnId": nil}
		}
		reply, err := transport.dispatch(q, "relay", backend)
		if err != nil {
			t.Fatalf("%s: %v", q.Op, err)
		}
		return reply
	}
	wantProblem := func(q rpc, code string) {
		t.Helper()
		if q.Op == "send" {
			q.params = map[string]any{"expectedTurnId": nil}
		}
		_, err := transport.dispatch(q, "relay", backend)
		var problem *engineProblem
		if !errors.As(err, &problem) || problem.Code != code {
			t.Fatalf("%s returned %v, want %s", q.Op, err, code)
		}
	}
	checkRequest := func(model, effort, group string) {
		t.Helper()
		select {
		case request := <-requests:
			if request.Model != model || request.Reasoning.Effort != effort || request.Authorization != "Bearer "+key(group) {
				t.Fatalf("Responses request has model %q, effort %q, correct group key %t", request.Model, request.Reasoning.Effort, request.Authorization == "Bearer "+key(group))
			}
		case <-ctx.Done():
			t.Fatal("iAgent did not receive the Codex Responses request")
		}
	}
	checkKeyLookup := func(group, token string) {
		t.Helper()
		select {
		case got := <-keys:
			if got != group+" Bearer "+token {
				t.Fatalf("the group %s key lookup used the wrong account", group)
			}
		case <-ctx.Done():
			t.Fatal("iAgent did not receive the chat key lookup")
		}
	}
	history := func(chat string) historySnapshot {
		t.Helper()
		h, err := backend.History(ctx, transport.enginePeer("relay"), chat, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	waitIdle := func(action codexAction, isolated bool) {
		t.Helper()
		mock.wait("completed Codex turn", func() bool {
			backend.mu.Lock()
			defer backend.mu.Unlock()
			thread := backend.threads[action.Chat]
			return thread != nil && thread.phase == "idle" && thread.active == "" && (thread.writer != nil) == isolated &&
				backend.ledger.get(action.OperationID).Status == codexResolved
		})
	}
	checkSource := func(chat, turn string, group int64) {
		t.Helper()
		h := history(chat)
		for _, message := range h.Messages {
			if message.Role != "assistant" || message.TurnID != turn {
				continue
			}
			source := message.Source
			if source == nil || source.Model != ids[group-1] || source.GroupID != strconv.FormatInt(group, 10) ||
				source.GroupName != groups[group-1].Name || source.Provider != "iagent" {
				t.Fatalf("turn attribution = %#v", source)
			}
			return
		}
		t.Fatal("assistant reply is missing from Codex history")
	}

	catalog := call(rpc{Op: "models"}).([]model)
	found := make(map[string]model)
	for _, model := range catalog {
		found[model.ID] = model
	}
	if len(found) != 9 {
		t.Fatalf("Codex Responses catalog has %d models, want 9", len(found))
	}
	for i := range 9 {
		if found[ids[i]].Platform != platforms[i] {
			t.Fatalf("the %s platform is missing from the Codex Responses catalog", platforms[i])
		}
	}
	if rate := found[ids[1]].UserRate; rate == nil || *rate != 0.75 {
		t.Fatal("the Codex catalog is missing the account rate")
	}
	initialSync := call(rpc{Op: "models.sync"}).(map[string]any)
	revision := initialSync["revision"].(string)
	if revision == "" || len(initialSync["models"].([]model)) != len(catalog) {
		t.Fatal("the initial catalog sync did not return its revision and models")
	}
	unchanged := call(rpc{Op: "models.sync", Version: revision}).(map[string]any)
	if unchanged["unchanged"] != true || unchanged["revision"] != revision || unchanged["models"] != nil {
		t.Fatalf("unchanged catalog sync = %v", unchanged)
	}
	wantProblem(rpc{Op: "choose", ModelMode: "iagent", Group: 10, Model: ids[9]}, "INVALID_ARGUMENT")
	wantProblem(rpc{Op: "choose", ModelMode: "iagent", Group: 2, Model: ids[1], ThinkingLevel: "extreme"}, "INVALID_ARGUMENT")
	choice := call(rpc{Op: "choose", ModelMode: "iagent", Group: 2, Model: ids[1], ThinkingLevel: "xhigh"})
	if state := call(rpc{Op: "state"}).(map[string]any); state["choice"] != string(codexJSON(choice)) {
		t.Fatal("state did not return the saved iAgent model choice")
	}
	wantProblem(rpc{Op: "send", OperationID: "iagent-no-key", Text: "Missing key", ModelMode: "iagent", Group: 1, Model: ids[0]}, "FORBIDDEN")
	checkKeyLookup("1", login)
	if _, err := os.Stat(backend.iagentHome); !errors.Is(err, os.ErrNotExist) || backend.iagentSupervisor() != nil {
		t.Fatal("the isolated supervisor started without an authorized iAgent send")
	}

	project := codexProjectID(root)
	native := call(rpc{Op: "send", OperationID: "native-seed", Project: project, Text: "Native seed turn", ModelMode: "engine-config"}).(codexAction)
	waitIdle(native, false)
	before := snapshotCodexHome(t, home)
	start := rpc{Op: "send", OperationID: "iagent-first", Project: project, Text: "STREAM_FIXTURE", ModelMode: "iagent",
		Group: 2, Model: ids[1], ThinkingLevel: "xhigh"}
	first := call(start).(codexAction)
	checkRequest(ids[1], "xhigh", "2")
	checkKeyLookup("2", login)
	mock.wait("streaming iAgent history", func() bool {
		h := history(first.Chat)
		return h.Busy && slices.ContainsFunc(h.Messages, func(row historyMessage) bool {
			return row.Role == "assistant" && row.TurnID == first.TurnID && row.Text == "fixture " && row.Status == "streaming"
		})
	})
	activity := call(rpc{Op: "session.activity"}).(sessionActivitySnapshot)
	if !slices.ContainsFunc(activity.Items, func(item sessionActivity) bool { return item.Chat == first.Chat && item.Phase == "running" }) {
		t.Fatal("the isolated turn did not reach the activity event loop")
	}
	close(stream)
	waitIdle(first, true)
	checkSource(first.Chat, first.TurnID, 2)
	backend.mu.Lock()
	warmWriter, route := backend.threads[first.Chat].writer, backend.threads[first.Chat].route
	backend.mu.Unlock()
	if _, err := transport.dispatch(rpc{Op: "authorize", Token: rotatedLogin}, "relay", backend); err != nil {
		t.Fatal(err)
	}
	switched := call(rpc{Op: "send", OperationID: "iagent-switched", Chat: first.Chat, Project: project, Text: "Change model and effort",
		Group: 3, Model: ids[2], ThinkingLevel: "max"}).(codexAction)
	checkRequest(ids[2], "max", "3")
	checkKeyLookup("3", rotatedLogin)
	waitIdle(switched, true)
	backend.mu.Lock()
	stillWarm := backend.threads[first.Chat].writer == warmWriter && backend.threads[first.Chat].route == route
	backend.mu.Unlock()
	if !stillWarm {
		t.Fatal("switching the idle model replaced the warm writer or route")
	}
	checkSource(first.Chat, first.TurnID, 2)
	checkSource(first.Chat, switched.TurnID, 3)
	if after := snapshotCodexHome(t, home); !maps.Equal(before, after) {
		t.Fatal("the disposable native .codex home changed during isolated iAgent work")
	}

	state := call(rpc{Op: "state"}).(map[string]any)
	chats := state["chats"].([]codexSession)
	if len(chats) != 2 || chats[0].Updated < chats[1].Updated {
		t.Fatalf("merged state returned %v", chats)
	}
	for _, chat := range chats {
		switch chat.ID {
		case native.Chat:
			if chat.ModelMode != "engine-config" || chat.Group != 0 {
				t.Fatalf("native chat metadata = %+v", chat)
			}
		case first.Chat:
			if chat.ModelMode != "iagent" || chat.Model != ids[2] || chat.Group != 3 || chat.ThinkingLevel != "max" {
				t.Fatalf("isolated chat metadata = %+v", chat)
			}
		default:
			t.Fatalf("unexpected merged chat %s", chat.ID)
		}
	}
	page1 := call(rpc{Op: "sessions.list", Limit: 1}).(map[string]any)
	page2 := call(rpc{Op: "sessions.list", Limit: 1, Cursor: page1["nextCursor"].(string)}).(map[string]any)
	if firstPage, secondPage := page1["items"].([]codexSession), page2["items"].([]codexSession); len(firstPage) != 1 ||
		len(secondPage) != 1 || firstPage[0] != chats[0] || secondPage[0] != chats[1] || page2["nextCursor"] != "" {
		t.Fatal("paged session listing did not preserve the merged order")
	}
	wantProblem(rpc{Op: "send", OperationID: "native-switch", Chat: native.Chat, Text: "Switch", ModelMode: "iagent", Group: 3, Model: ids[2]}, "CONFLICT")
	wantProblem(rpc{Op: "send", OperationID: "iagent-switch-native", Chat: first.Chat, Text: "Switch", ModelMode: "engine-config"}, "CONFLICT")
	start.ThinkingLevel = "low"
	wantProblem(start, "CONFLICT")
	if len(requests) != 0 {
		t.Fatal("a conflicting send made a model request")
	}
	fork := call(rpc{Op: "sessions.fork", OperationID: "iagent-fork", Chat: first.Chat, LastTurnID: first.TurnID}).(codexAction)
	if fork.Status != codexResolved || fork.Chat == first.Chat {
		t.Fatalf("iAgent fork = %+v", fork)
	}
	checkSource(fork.Chat, first.TurnID, 2)
	question := call(rpc{Op: "send", OperationID: "iagent-fork-question", Chat: fork.Chat, Text: "ASK_FIXTURE"}).(codexAction)
	checkRequest(ids[2], "max", "3")
	var approval sessionAttention
	mock.wait("actionable iAgent question", func() bool {
		for _, item := range backend.activity().Items {
			if item.Chat == fork.Chat && item.Attention != nil && len(*item.Attention) == 1 {
				approval = (*item.Attention)[0]
				return approval.Kind == "question" && approval.Actionable
			}
		}
		return false
	})
	if h := history(fork.Chat); len(h.Approvals) != 1 || h.Approvals[0].ID != approval.ID {
		t.Fatal("the isolated question is missing from the history overlay")
	}
	decision := call(rpc{Op: "ask_user", OperationID: "iagent-fork-answer", Chat: fork.Chat, ExpectedTurnID: question.TurnID, Decision: approval.ID,
		AnswersByID: map[string][]string{"first": {"One"}, "second": {"Four"}}}).(codexAction)
	checkRequest(ids[2], "max", "3")
	waitIdle(question, true)
	if got := call(rpc{Op: "operation.status", OperationID: decision.OperationID}).(codexAction); got.Status != codexResolved || len(history(fork.Chat).Approvals) != 0 {
		t.Fatal("the isolated answer did not resolve the question")
	}
	backend.mu.Lock()
	forkSecret := backend.threads[fork.Chat].route.secret
	backend.mu.Unlock()
	if reset := call(rpc{Op: "choose", ModelMode: "engine-config"}); string(codexJSON(reset)) != `{"modelMode":"engine-config"}` {
		t.Fatalf("local Codex choice = %s", codexJSON(reset))
	}

	oldAddress, oldSecret := strings.TrimPrefix(backend.proxy.base, "http://"), route.secret
	stop()
	// Keep the old port unavailable so the restart has to inject a new URL.
	oldPort, err := net.Listen("tcp4", oldAddress)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldPort.Close() })
	backend, transport, stop = open(false)
	isolated := backend.iagentSupervisor()
	if isolated == nil || backend.proxy.base == "http://"+oldAddress || len(backend.proxy.routes) != 0 {
		t.Fatal("persisted iAgent state should start a fresh supervisor without pre-existing proxy routes")
	}
	backend.mu.Lock()
	delete(backend.threadOwner, first.Chat)
	backend.mu.Unlock()
	checkSource(first.Chat, first.TurnID, 2)
	checkSource(first.Chat, switched.TurnID, 3)
	resumed := call(rpc{Op: "send", OperationID: "iagent-resumed", Chat: first.Chat, Project: project, Text: "Resume the iAgent conversation"}).(codexAction)
	checkRequest(ids[2], "max", "3")
	checkKeyLookup("3", login)
	waitIdle(resumed, true)
	checkSource(first.Chat, resumed.TurnID, 3)
	backend.mu.Lock()
	coldRoute := backend.threads[first.Chat].route
	backend.mu.Unlock()
	if coldRoute.id == route.id || coldRoute.secret == oldSecret {
		t.Fatal("cold resume did not allocate fresh route credentials")
	}
	isolatedHome := backend.iagentHome
	metadata := backend.iagentThreadFile()
	stop()

	if runtime.GOOS != "windows" {
		for path, mode := range map[string]fs.FileMode{isolatedHome: 0700, metadata: 0600} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Fatalf("expected private mode %04o for %s: %v", mode, filepath.Base(path), err)
			}
		}
	}
	assertCodexSecretsAbsent(t, data, login, rotatedLogin, key("1"), key("2"), key("3"), oldSecret, forkSecret, coldRoute.secret)
	t.Log("verified native home isolation, authenticated streaming, warm model and effort switching, merged sessions, and cold route re-injection")
}

type codexFileSnapshot struct {
	Mode     fs.FileMode
	Modified int64
	Hash     [sha256.Size]byte
}

func snapshotCodexHome(t *testing.T, root string) map[string]codexFileSnapshot {
	t.Helper()
	files := make(map[string]codexFileSnapshot)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		snapshot := codexFileSnapshot{Mode: info.Mode(), Modified: info.ModTime().UnixNano()}
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snapshot.Hash = sha256.Sum256(data)
		}
		files[path] = snapshot
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func assertCodexSecretsAbsent(t *testing.T, root string, secrets ...string) {
	t.Helper()
	var rollout, database bool
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rollout = rollout || strings.HasPrefix(entry.Name(), "rollout-") && filepath.Ext(path) == ".jsonl"
		database = database || strings.HasSuffix(entry.Name(), ".sqlite")
		for _, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("credential persisted in %s", filepath.Base(path))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !rollout || !database {
		t.Fatalf("expected a persisted Codex rollout and database, found rollout=%t database=%t", rollout, database)
	}
}
