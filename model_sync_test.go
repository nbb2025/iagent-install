package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCatalogPollingHasSeparateBoundedQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	keys := channelKeys{send: gcm, receive: gcm}
	p := &peer{ctx: ctx, keys: keys, incoming: make(chan incoming, 5), ops: make(chan queuedRPC, 2), catalogOps: make(chan queuedRPC, 2), controls: make(chan queuedRPC, 2)}
	go p.process()
	for _, op := range []string{"models.sync", "models", "send", "command.decide"} {
		raw, err := pack(map[string]string{"id": "req", "op": op})
		if err != nil {
			t.Fatal(err)
		}
		p.incoming <- incoming{data: keys.seal(raw), route: "relay"}
	}
	for _, expected := range []struct {
		ch <-chan queuedRPC
		op string
	}{{p.ops, "send"}, {p.controls, "command.decide"}, {p.catalogOps, "models.sync"}, {p.catalogOps, "models"}} {
		select {
		case got := <-expected.ch:
			if got.request.Op != expected.op {
				t.Fatalf("expected %s, got %s", expected.op, got.request.Op)
			}
		case <-time.After(time.Second):
			t.Fatalf("route stalled dispatching %s", expected.op)
		}
	}
}

func TestPendingCatalogRefreshDoesNotBlockWarmSend(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/groups/available":
			if hits.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, `{"code":0,"data":[{"id":3,"platform":"openai","status":"active","name":"api"}]}`)
		case "/site-api/models":
			io.WriteString(w, `{"models":[{"id":"new","group_id":3,"platform":"openai"}]}`)
		case "/api/v1/groups/rates":
			io.WriteString(w, `{"code":0,"data":{}}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	in, out := io.Pipe()
	defer in.Close()
	defer out.Close()
	pi := newPiBridge(out, func() { _ = out.Close() })
	defer close(pi.done)
	go func() {
		scanner := bufio.NewScanner(in)
		if !scanner.Scan() {
			return
		}
		var request struct {
			ID, Op         string
			GrantCheckedAt int64
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			t.Error(err)
			return
		}
		if request.Op != "send" || time.Since(time.UnixMilli(request.GrantCheckedAt)) < time.Minute {
			t.Error("send lost its original grant validation timestamp")
		}
		pi.mu.Lock()
		ch := pi.wait[request.ID]
		pi.mu.Unlock()
		ch <- piResult{ID: request.ID, Value: true}
	}()
	a := &agent{ctx: t.Context(), owner: 7, api: newUpstream(api.URL), pi: pi}
	a.catalog.snapshot = catalogSnapshot{models: []model{{ID: "original", Group: 3}}, checked: time.Now().Add(-70 * time.Second), version: "original-revision"}
	a.api.keyFlights.Store(accountGroup{7, 3}, &keyLookup{value: "test-key", until: time.Now().Add(time.Minute)})
	actor := modelAccount{user: 7, token: "owner"}
	p := &peer{a: a, ctx: t.Context(), user: 7, token: "owner", validated: time.Now(), active: "relay"}
	assertCachedModelSync(t, p, "original")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("stale sync did not start a background refresh")
	}
	assertCachedModelSync(t, p, "original")
	send := make(chan error, 1)
	go func() {
		_, err := p.call(rpc{Op: "send", Chat: "abcd0000-0000-4000-8000-000000000001", Turn: "abcd0000-0000-4000-8000-000000000002", Text: "hi", Model: "original", Group: 3}, "relay")
		send <- err
	}()
	select {
	case err := <-send:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("ordinary send queued behind a slow catalog refresh")
	}
	a.catalog.mu.Lock()
	a.catalog.snapshot.checked = time.Now().Add(-3 * time.Minute)
	a.catalog.mu.Unlock()
	const n = 10
	results := make(chan catalogSnapshot, n)
	for range n {
		go func() { snapshot, _ := a.modelCatalog(t.Context(), actor, false); results <- snapshot }()
	}
	select {
	case <-results:
		t.Fatal("expired authorization reused")
	case <-time.After(25 * time.Millisecond):
	}
	unblock()
	for range n {
		snap := <-results
		if len(snap.models) != 1 || snap.models[0].ID != "new" {
			t.Fatalf("expected updated entitlement, got %+v", snap)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("started %d refreshes", hits.Load())
	}
}

func TestSyncPersonalizedModelRates(t *testing.T) {
	var rateResponse atomic.Value
	rateResponse.Store(`{"code":0,"data":{"3":0.25,"9":0}}`)
	var pricingCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/site-api/models" && r.Header.Get("Authorization") != "Bearer fixture-account" {
			t.Error("account endpoint missing its login token")
		}
		switch r.URL.Path {
		case "/api/v1/groups/available":
			io.WriteString(w, `{"code":0,"data":[{"id":3,"name":"Coding","platform":"openai","status":"active","rate_multiplier":1.5}]}`)
		case "/api/v1/groups/rates":
			pricingCalls.Add(1)
			if raw := rateResponse.Load().(string); raw != "" {
				io.WriteString(w, raw)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/site-api/models":
			if r.Header.Get("Authorization") != "" {
				t.Error("account token sent with public catalog request")
			}
			io.WriteString(w, `{"models":[{"id":"gpt-fixture","platform":"openai","group_id":3},{"id":"unavailable","platform":"openai","group_id":9}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer api.Close()
	upstream := newUpstream(api.URL)
	account := modelAccount{user: 11, token: "fixture-account"}
	var version string
	for _, check := range []struct {
		name, rates, source string
		rate                float64
	}{
		{"discount", `{"code":0,"data":{"3":0.25,"9":0}}`, "account", 0.25},
		{"free", `{"code":0,"data":{"3":0}}`, "account", 0},
		{"removed", `{"code":0,"data":null}`, "", 1.5},
		{"rate endpoint offline", "", "reference", 1.5},
	} {
		t.Run(check.name, func(t *testing.T) {
			rateResponse.Store(check.rates)
			a := &agent{ctx: t.Context(), owner: account.user, api: upstream, store: &store{dir: t.TempDir()}}
			p := &peer{a: a, ctx: t.Context()}
			value, err := p.syncModelCatalog(account, version)
			if err != nil {
				t.Fatal(err)
			}
			result := value.(map[string]any)
			rows, ok := result["models"].([]model)
			if !ok || len(rows) != 1 || rows[0].Group != 3 || rows[0].Rate == nil || *rows[0].Rate != check.rate || rows[0].RateSource != check.source {
				t.Fatalf("wrong synchronized price or group access: %+v", result)
			}
			if result["offline"] != false || result["version"] == version {
				t.Fatalf("unexpected catalog status or revision: %+v", result)
			}
			version = result["version"].(string)
		})
	}
	calls := pricingCalls.Load()
	if _, err := upstream.models(t.Context(), account.token, false); err != nil || pricingCalls.Load() != calls {
		t.Fatalf("credential refresh requested optional pricing: %v", err)
	}
}

func assertCachedModelSync(t *testing.T, p *peer, want string) string {
	t.Helper()
	type response struct {
		value any
		err   error
	}
	done := make(chan response, 1)
	go func() {
		value, err := p.call(rpc{Op: "models.sync"}, "relay")
		done <- response{value, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		result := got.value.(map[string]any)
		models := result["models"].([]model)
		if result["offline"] != false || len(models) != 1 || models[0].ID != want {
			t.Fatalf("unexpected cached catalog: %v", result)
		}
		return result["version"].(string)
	case <-time.After(time.Second):
		t.Fatal("models.sync blocked on the upstream refresh")
		return ""
	}
}

func TestFailedRefreshInvalidatesGrantEvenWhenDiskCatalogAvailable(t *testing.T) {
	release := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/groups/available" {
			hits.Add(1)
			<-release
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer api.Close()
	defer unblock()
	a := &agent{ctx: t.Context(), owner: 7, api: newUpstream(api.URL), store: &store{meta: map[string]string{"modelCatalog.7": `[{"id":"old","group_id":3}]`}}}
	a.catalog.snapshot = catalogSnapshot{checked: time.Now().Add(-75 * time.Second), models: []model{{ID: "old", Group: 3}}, version: "old-revision"}
	p := &peer{a: a, ctx: t.Context(), active: "relay", user: 7, token: "owner", validated: time.Now()}
	version := assertCachedModelSync(t, p, "old")
	a.catalog.mu.Lock()
	flight := a.catalog.flight
	a.catalog.mu.Unlock()
	unblock()
	if flight == nil {
		t.Fatal("refresh was not scheduled")
	}
	select {
	case <-flight.done:
	case <-time.After(time.Second):
		t.Fatal("refresh did not finish")
	}
	value, err := p.call(rpc{Op: "models.sync", Version: version}, "relay")
	if err != nil {
		t.Fatal(err)
	}
	result := value.(map[string]any)
	if result["offline"] != true || result["version"] != version || result["models"] != nil {
		t.Fatalf("display fallback failed: %v", result)
	}
	if _, err = p.call(rpc{Op: "send", Model: "old", Group: 3}, "relay"); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("failed verification did not revoke the warm grant: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("failed lookups caused a retry stampede: %d", hits.Load())
	}
	if _, err = a.modelCatalog(t.Context(), modelAccount{user: 9}, false); err == nil {
		t.Fatal("different account accessed device catalog")
	}
}

func TestColdSyncUsesStoredCatalogWhileSendWaitsForLiveGrant(t *testing.T) {
	release := make(chan struct{})
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(release) }) }
	var groupCalls, keyCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/groups/available":
			groupCalls.Add(1)
			<-release
			io.WriteString(w, `{"code":0,"data":[]}`)
		case "/site-api/models", "/api/v1/groups/rates":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			keyCalls.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	defer unblock()
	s := &store{dir: t.TempDir(), meta: map[string]string{"modelCatalog.7": `[{"id":"old","group_id":3}]`}}
	a := &agent{ctx: t.Context(), owner: 7, api: newUpstream(api.URL), store: s}
	p := &peer{a: a, ctx: t.Context(), active: "relay", user: 7, token: "owner", validated: time.Now()}
	version := assertCachedModelSync(t, p, "old")
	if version != catalogRevision([]byte(s.get("modelCatalog.7"))) {
		t.Fatalf("stored revision changed during refresh: %v", version)
	}
	send := make(chan error, 1)
	go func() {
		_, err := p.call(rpc{Op: "send", Chat: "abcd0000-0000-4000-8000-000000000001", Turn: "abcd0000-0000-4000-8000-000000000002", Text: "hi", Model: "old", Group: 3}, "relay")
		send <- err
	}()
	select {
	case err := <-send:
		t.Fatalf("send bypassed the pending grant lookup: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-send:
		if err == nil || !strings.Contains(err.Error(), "账号可用") {
			t.Fatalf("send did not enforce the refreshed grant: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("send did not finish after refreshing groups")
	}
	value, err := p.call(rpc{Op: "models.sync", Version: version}, "relay")
	if err != nil {
		t.Fatal(err)
	}
	result := value.(map[string]any)
	if fresh := result["models"].([]model); fresh == nil || len(fresh) != 0 || result["version"] == version || result["offline"] != false {
		t.Fatalf("live empty catalog did not replace stored models: %v", result)
	}
	if groupCalls.Load() != 1 || keyCalls.Load() != 0 || s.get("modelCatalog.7") != "[]" {
		t.Fatalf("group calls = %d, key calls = %d, persisted = %q", groupCalls.Load(), keyCalls.Load(), s.get("modelCatalog.7"))
	}
}

func TestCatalogPreservesPlatformsAndCapabilities(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/groups/available":
			io.WriteString(w, `{"code":0,"data":[
				{"id":1,"name":"Claude","status":"active","platform":"anthropic","rate_multiplier":2,"user_rate_multiplier":0.5,"max_reasoning_effort":"high"},
				{"id":2,"name":"Mixed","status":"active","platform":"composite"},
				{"id":3,"name":"Google","status":"active","platform":"gemini"},
				{"id":4,"status":"active","platform":"anthropic","claude_code_only":true},
				{"id":5,"status":"inactive","platform":"openai"},
				{"id":6,"status":"active","platform":"video-lt"},
				{"id":7,"status":"active","platform":"bailian"}]}`)
		case "/api/v1/groups/rates":
			io.WriteString(w, `{"code":0,"data":{"2":0}}`)
		case "/site-api/models":
			io.WriteString(w, `{"models":[
				{"id":"claude-example","group_id":1,"api":"anthropic-messages","provider":"anthropic","reasoning":false,
				 "thinking_protocol":"legacy","thinking_level_map":{"off":null,"high":"high"},
				 "interleaved":{"field":"reasoning_content"},"input_limits":{"maxRequestBytes":10},"prompt_cache":{"short":300},
				 "compat":{"allowEmptySignature":true},"default_pricing":{"found":true,"cache_write_1h_price":0.01,"reasoning_effort_multipliers":{"high":1.5}}},
				{"id":"deepseek-v4-pro","group_id":2,"platform":"deepseek"},
				{"id":"custom-sonnet","group_id":2,"platform":"openai","model_platform":"anthropic"},
				{"id":"gemini-2.5-flash","group_id":3,"platform":"google"},
				{"id":"gemini-2.5-flash-image","group_id":3},{"id":"deep-research-preview","group_id":3},
				{"id":"nano-banana-pro","group_id":3},
				{"id":"text-embedding-ada","group_id":2},{"id":"gpt-audio","group_id":2},{"id":"omni-moderation","group_id":2},
				{"id":"sd-2-fast-480","group_id":6},{"id":"wan","group_id":7},{"id":"veo-3","group_id":3},
				{"id":"claude-private","group_id":4},{"id":"gpt-inactive","group_id":5}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	models, err := newUpstream(api.URL).models(t.Context(), "fixture", true)
	if err != nil || len(models) != 4 {
		t.Fatalf("catalog = %+v, %v", models, err)
	}
	claude, google, mixed := models[0], models[1], models[2]
	if claude.Platform != "anthropic" || claude.API != "anthropic-messages" || claude.Provider != "anthropic" ||
		claude.Reasoning == nil || *claude.Reasoning || claude.ThinkingProtocol != "legacy" || claude.MaxThinking != "high" || claude.ThinkingLevelMap["off"] != nil ||
		claude.Rate == nil || *claude.Rate != 0.5 || *claude.GroupRate != 2 || *claude.UserRate != 0.5 ||
		len(claude.Interleaved) == 0 || len(claude.PromptCache) == 0 || len(claude.InputLimits) == 0 || len(claude.Compat) == 0 ||
		claude.Price == nil || *claude.Price.CacheWrite1h != 0.01 || claude.Price.ReasoningEffortMultipliers["high"] != 1.5 {
		t.Fatalf("lost Claude metadata: %+v", claude)
	}
	if google.Platform != "gemini" || google.ModelPlatform != "google" ||
		mixed.Platform != "composite" || mixed.ModelPlatform != "deepseek" || mixed.UserRate == nil || *mixed.UserRate != 0 {
		t.Fatalf("group platform or override lost: %+v %+v", google, mixed)
	}
	if alias := models[3]; alias.Platform != "composite" || alias.ModelPlatform != "anthropic" {
		t.Fatalf("lost explicit platform for a model alias: %+v", alias)
	}
}

func TestSyncCatalogKeepsLiveGroupsWhenEnrichmentOrCacheWriteFails(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/groups/available":
			io.WriteString(w, `{"code":0,"data":[
				{"id":3,"name":"ChatGPT","status":"active","platform":"openai"},
				{"id":4,"name":"Gemini","status":"active","platform":"gemini"}]}`)
		case "/api/v1/groups/rates":
			io.WriteString(w, `{"code":0,"data":null}`)
		case "/site-api/models":
			io.WriteString(w, `{"models":[{"id":"gpt-example","group_id":3},{"id":"gemini-example","group_id":4}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	for _, tc := range []struct {
		name   string
		result piResult
	}{
		{"legacy runtime", piResult{Error: `未知操作 "catalog.enrich"`}},
		{"partial reply", piResult{Value: []model{{ID: "gpt-example", Group: 3}}}},
		{"changed group", piResult{Value: []model{{ID: "gpt-example", Group: 3}, {ID: "gemini-example", Group: 3}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			bridge := newPiBridge(writer, func() { _ = writer.Close() })
			defer close(bridge.done)
			go func() {
				scanner := bufio.NewScanner(reader)
				if !scanner.Scan() {
					return
				}
				var request rpc
				if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
					t.Error(err)
					return
				}
				bridge.mu.Lock()
				reply := bridge.wait[request.ID]
				bridge.mu.Unlock()
				reply <- tc.result
			}()
			// The missing directory also makes refreshing the disk cache fail.
			a := &agent{ctx: t.Context(), engine: "pi", pi: bridge, owner: 7, api: newUpstream(api.URL),
				store: &store{dir: t.TempDir() + "/absent", meta: map[string]string{}}}
			p := &peer{a: a, ctx: t.Context()}
			value, err := p.syncModelCatalog(modelAccount{user: 7, token: "fixture"}, "")
			if err != nil {
				t.Fatal(err)
			}
			result := value.(map[string]any)
			models := result["models"].([]model)
			if result["offline"] != false || len(models) != 2 || models[1].ID != "gemini-example" || models[1].Group != 4 {
				t.Fatalf("did not return the live authorized catalog: %+v", value)
			}
		})
	}
}
