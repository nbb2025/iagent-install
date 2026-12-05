package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const sunburst = "gpt-image-2.6-sunburst"

type imageAccountFixture struct {
	revoked atomic.Bool
	mu      sync.Mutex
	loads   map[int64]int
}

func (f *imageAccountFixture) keyLoads(group int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads[group]
}

func newImageAccountFixture(t *testing.T) (*agent, *peer, *imageAccountFixture) {
	t.Helper()
	fixture := &imageAccountFixture{loads: make(map[int64]int)}
	disabled := false
	groups := []availableGroup{
		{ID: 3, Name: "Chat", Platform: "openai", Status: "active"},
		{ID: 4, Name: "GPT Image", Platform: "openai", Status: "active"},
		{ID: 5, Name: "Gemini", Platform: "gemini", Status: "active"},
		{ID: 6, Name: "Grok", Platform: "grok", Status: "active"},
		{ID: 7, Name: "Mixed", Platform: "composite", Status: "active"},
		{ID: 8, Platform: "openai", Status: "inactive"},
		{ID: 9, Platform: "openai", Status: "active", AllowImageGeneration: &disabled},
		{ID: 10, Platform: "grok", Status: "active", AllowImageGeneration: &disabled},
		{ID: 11, Platform: "bailian", Status: "active"},
		{ID: 12, Platform: "gemini", Status: "active", AllowImageGeneration: &disabled},
		{ID: 13, Platform: "anthropic", Status: "active"},
		{ID: 14, Platform: "openai", Status: "active", ClaudeOnly: true},
		{ID: 15, Platform: "x-ai", Status: "active"},
	}
	models := []model{
		{Group: 3, ID: "chat-model"},
		{Group: 3, ID: "gpt-image-1"},
		{Group: 4, ID: sunburst},
		{Group: 4, ID: "gpt-image-1"},
		{Group: 4, ID: "dall-e-3"},
		{Group: 4, ID: "named-image", Name: "Qwen Image"},
		{Group: 4, ID: "named-image", Name: "Qwen Image"},
		{Group: 4, ID: "named-video", Name: "Grok Imagine Video"},
		{Group: 4, ID: "gpt-image-invalid-sora", Name: "Sora Video Generation"},
		{Group: 4, ID: "gpt-image-auto-review"},
		{Group: 4, ID: "seedream", Platform: "deepwl"},
		{Group: 5, ID: "models/gemini-3.1-flash-image-preview"},
		{Group: 6, ID: "grok-imagine-image"},
		{Group: 6, ID: "grok-imagine-edit"},
		{Group: 6, ID: "grok-imagine-1.0"},
		{Group: 7, ID: "gpt-image-2"},
		{Group: 7, ID: "nano-banana-2"},
		{Group: 7, ID: "grok-imagine-1.0-fast"},
		{Group: 7, ID: "ambiguous-image", Name: "GPT Image / Grok Imagine"},
		{Group: 7, ID: "conflicting-image", Name: "GPT Image", ModelPlatform: "grok"},
		{Group: 7, ID: "duplicated-image", Name: "GPT Image"},
		{Group: 7, ID: "duplicated-image", Name: "Gemini Flash Image"},
		{Group: 7, ID: "imagegen"},
		{Group: 7, ID: "invalid-native", Name: "Gemini Flash Image", Platform: "video-lt"},
		{Group: 8, ID: sunburst},
		{Group: 9, ID: sunburst},
		{Group: 10, ID: "grok-imagine-image"},
		{Group: 10, ID: "grok-imagine-1.0"},
		{Group: 11, ID: sunburst},
		{Group: 12, ID: "gemini-3-pro-image"},
		{Group: 13, ID: "openai/gpt-image-cross-platform"},
		{Group: 14, ID: "gpt-image-claude-group"},
		{Group: 15, ID: "xai/grok-imagine-image"},
		{Group: 15, ID: "grok-imagine-unknown"},
		{Group: 99, ID: sunburst},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond := func(value any) { json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": value}) }
		switch r.URL.Path {
		case "/api/v1/auth/me":
			switch bearer(r) {
			case "owner-token":
				respond(identity{ID: 7})
			case "other-token":
				respond(identity{ID: 8})
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/site-api/models":
			if bearer(r) != "" {
				t.Error("public image catalog request carried a credential")
			}
			json.NewEncoder(w).Encode(map[string]any{"models": models})
		case "/api/v1/groups/available":
			if bearer(r) != "owner-token" {
				t.Error("available image groups requested with an unexpected credential")
			}
			allowed := make([]availableGroup, 0, len(groups))
			for _, group := range groups {
				if group.ID != 4 || !fixture.revoked.Load() {
					allowed = append(allowed, group)
				}
			}
			respond(allowed)
		case "/api/v1/keys":
			group, _ := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64)
			if bearer(r) != "owner-token" || r.Method != http.MethodGet || group <= 0 {
				t.Errorf("unexpected key lookup: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fixture.mu.Lock()
			fixture.loads[group]++
			version := fixture.loads[group]
			fixture.mu.Unlock()
			respond(map[string]any{"items": []workspaceKey{
				{Group: 99, Name: "聊天", Key: "other-group-key", Status: "active"},
				{Group: group, Name: "聊天", Key: "expired-key", Status: "active", Expires: "2000-01-01T00:00:00Z"},
				{Group: group, Name: "聊天", Key: fmt.Sprintf("group-%d-chat-%d", group, version), Status: "active"},
				{ID: 100 + group, Group: group, Name: "创意工坊", Key: fmt.Sprintf("group-%d-media-%d", group, version), Status: "active"},
			}})
		default:
			if id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/v1/keys/"), 10, 64); err == nil && id > 100 {
				group := id - 100
				fixture.mu.Lock()
				fixture.loads[group]++
				version := fixture.loads[group]
				fixture.mu.Unlock()
				respond(workspaceKey{ID: id, Group: group, Name: "创意工坊", Key: fmt.Sprintf("group-%d-media-%d", group, version), Status: "active"})
				return
			}
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	a := &agent{owner: 7, api: newUpstream(server.URL), engine: "paseo"}
	p := &peer{a: a, ctx: t.Context(), user: 7, token: "owner-token", active: "relay", validated: time.Now()}
	return a, p, fixture
}

func TestImageModelsRPCProjectsAuthorizedGroupsAndRoutes(t *testing.T) {
	_, p, _ := newImageAccountFixture(t)
	result, err := p.call(rpc{Op: "image.models"}, "relay")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"groups":[` +
		`{"id":3,"name":"Chat","platform":"openai","models":[{"id":"gpt-image-1","name":"gpt-image-1","protocol":"openai-images","canGenerate":true,"canEdit":true}]},` +
		`{"id":4,"name":"GPT Image","platform":"openai","models":[` +
		`{"id":"gpt-image-2.6-sunburst","name":"gpt-image-2.6-sunburst","protocol":"openai-images","canGenerate":true,"canEdit":true},` +
		`{"id":"gpt-image-1","name":"gpt-image-1","protocol":"openai-images","canGenerate":true,"canEdit":true},` +
		`{"id":"dall-e-3","name":"dall-e-3","protocol":"openai-images","canGenerate":true,"canEdit":false},` +
		`{"id":"named-image","name":"Qwen Image","protocol":"openai-images","canGenerate":true,"canEdit":true}]},` +
		`{"id":5,"name":"Gemini","platform":"gemini","models":[{"id":"models/gemini-3.1-flash-image-preview","name":"models/gemini-3.1-flash-image-preview","protocol":"gemini-generate","canGenerate":true,"canEdit":true}]},` +
		`{"id":6,"name":"Grok","platform":"grok","models":[` +
		`{"id":"grok-imagine-image","name":"grok-imagine-image","protocol":"grok-images","canGenerate":true,"canEdit":false},` +
		`{"id":"grok-imagine-edit","name":"grok-imagine-edit","protocol":"grok-images","canGenerate":false,"canEdit":true},` +
		`{"id":"grok-imagine-1.0","name":"grok-imagine-1.0","protocol":"grok-chat","canGenerate":true,"canEdit":false}]},` +
		`{"id":7,"name":"Mixed","platform":"composite","models":[` +
		`{"id":"gpt-image-2","name":"gpt-image-2","protocol":"openai-images","canGenerate":true,"canEdit":true},` +
		`{"id":"nano-banana-2","name":"nano-banana-2","protocol":"gemini-generate","canGenerate":true,"canEdit":true},` +
		`{"id":"grok-imagine-1.0-fast","name":"grok-imagine-1.0-fast","protocol":"grok-chat","canGenerate":true,"canEdit":false}]},` +
		`{"id":10,"name":"","platform":"grok","models":[{"id":"grok-imagine-1.0","name":"grok-imagine-1.0","protocol":"grok-chat","canGenerate":true,"canEdit":false}]},` +
		`{"id":13,"name":"","platform":"anthropic","models":[{"id":"openai/gpt-image-cross-platform","name":"openai/gpt-image-cross-platform","protocol":"openai-images","canGenerate":true,"canEdit":true}]},` +
		`{"id":14,"name":"","platform":"openai","models":[{"id":"gpt-image-claude-group","name":"gpt-image-claude-group","protocol":"openai-images","canGenerate":true,"canEdit":true}]},` +
		`{"id":15,"name":"","platform":"x-ai","models":[{"id":"xai/grok-imagine-image","name":"xai/grok-imagine-image","protocol":"grok-images","canGenerate":true,"canEdit":false}]}` +
		`]}`
	if string(body) != want {
		t.Fatalf("image.models = %s\nwant %s", body, want)
	}
	p.user = 8
	if _, err = p.call(rpc{Op: "image.models"}, "relay"); err == nil {
		t.Fatal("image catalog leaked to an account that does not own the device")
	}
}

func TestImageCapabilitiesRPCValidatesBeforeSavingThePair(t *testing.T) {
	a, p, fixture := newImageAccountFixture(t)
	a.pi = startTestPi(t, `
import { createInterface } from 'node:readline';
let selection = { groupId: null, model: '' };
createInterface({input:process.stdin}).on('line', line => {
  const request = JSON.parse(line);
  if (request.op === 'capabilities.set') selection = request.capabilities.imageGeneration;
  send({id:request.id, value:{imageGeneration:{...selection, defaultModel:'gpt-image-1', selectionVersion:1}}});
});`, nil)
	check := func(op string, patch any, wantGroup any, wantModel string) {
		t.Helper()
		q := rpc{Op: op, Capabilities: map[string]any{"imageGeneration": patch}}
		wire, err := pack(q)
		if err != nil {
			t.Fatal(err)
		}
		var decoded rpc
		if err = unpack(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		value, err := p.call(decoded, "relay")
		if err != nil {
			t.Fatal(err)
		}
		selection := value.(map[string]any)["imageGeneration"].(map[string]any)
		if selection["groupId"] != wantGroup || selection["model"] != wantModel || selection["selectionVersion"] != float64(1) || selection["defaultModel"] != "gpt-image-1" {
			t.Fatalf("%s returned %+v", op, selection)
		}
	}
	check("capabilities.get", nil, nil, "")
	check("capabilities.set", map[string]any{"groupId": uint8(4), "model": sunburst}, float64(4), sunburst)
	for _, invalid := range []map[string]any{
		{"groupId": 3, "model": sunburst}, {"groupId": 99, "model": sunburst}, {"groupId": 9, "model": sunburst},
		{"groupId": 0, "model": sunburst}, {"groupId": 4.5, "model": sunburst}, {"groupId": "4", "model": sunburst},
		{"groupId": nil, "model": sunburst}, {"groupId": 4, "model": ""}, {"groupId": 4},
		{"model": "gpt-image-1"}, {"model": "not-in-catalog"},
	} {
		q := rpc{Op: "capabilities.set", Capabilities: map[string]any{"imageGeneration": invalid}}
		if _, err := p.call(q, "relay"); err == nil || !strings.Contains(err.Error(), "设备能力") {
			t.Fatalf("capabilities.set(%v) = %v", invalid, err)
		}
	}
	check("capabilities.get", nil, float64(4), sunburst)
	check("capabilities.set", map[string]any{"groupId": nil, "model": ""}, nil, "")
	check("capabilities.set", map[string]any{"model": " " + sunburst + " "}, float64(4), sunburst)
	fixture.revoked.Store(true)
	check("capabilities.set", map[string]any{"model": ""}, nil, "")
}

func TestResolveImageCredentialScopesAuthorizationAndCacheVersions(t *testing.T) {
	a, _, fixture := newImageAccountFixture(t)
	ctx := t.Context()
	chatKey, err := a.api.chatKeyGrant(ctx, "owner-token", 7, 3)
	if err != nil {
		t.Fatal(err)
	}
	q := toolInput{Tool: "credentials.image.resolve", Group: 3, Model: sunburst, SessionToken: "owner-token", User: 7}
	resolve := func(input toolInput) imageCredential {
		t.Helper()
		value, err := a.tool(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		return value.(imageCredential)
	}
	value := resolve(q)
	if value.Model != sunburst || value.GroupID != 4 || value.Protocol != openAIImages || !value.CanGenerate || !value.CanEdit || value.Key != "group-4-media-1" || value.CacheVersion == 0 {
		t.Fatalf("wrong image grant: %+v", value)
	}
	for _, change := range []func(*toolInput){
		func(input *toolInput) { input.ImageGroupID = 3 },
		func(input *toolInput) { input.ImageGroupID, input.ImageAutomatic = 4, true },
		func(input *toolInput) { input.Model = "" },
		func(input *toolInput) { input.OverrideModel = "grok-imagine-image" },
		func(input *toolInput) { input.SessionToken = "other-token" },
		func(input *toolInput) { input.SessionToken = "invalid-token" },
		func(input *toolInput) { input.User = 8 },
		func(input *toolInput) { input.Model, input.Group = "gpt-image-1", 99 },
	} {
		bad := q
		change(&bad)
		if _, err := a.tool(ctx, bad); err == nil {
			t.Fatalf("unauthorized or ambiguous image request accepted: %+v", bad)
		}
	}
	if fixture.keyLoads(4) != 1 || fixture.keyLoads(3) != 1 || fixture.keyLoads(6) != 0 {
		t.Fatal("denied image requests performed key lookups")
	}
	legacy := q
	legacy.Model = "gpt-image-1"
	legacyImage := resolve(legacy)
	if legacyImage.GroupID != 3 || legacyImage.Key != "group-3-media-2" || legacyImage.Key == chatKey.Key {
		t.Fatalf("legacy selection did not use the media key for its eligible chat group: %+v", legacyImage)
	}
	override := q
	override.ImageGroupID, override.OverrideModel = 4, "dall-e-3"
	if grant := resolve(override); grant.GroupID != 4 || grant.Model != "dall-e-3" || grant.CanEdit || grant.keyGrant != value.keyGrant {
		t.Fatalf("valid same-group override did not reuse its key: %+v", grant)
	}
	invalid := toolInput{Tool: "credentials.image.invalidate", User: 7, Group: 3, ImageGroupID: value.GroupID, CacheVersion: value.CacheVersion}
	if _, err := a.tool(ctx, invalid); err != nil {
		t.Fatal(err)
	}
	const concurrent = 6
	grants := make(chan imageCredential, concurrent)
	var wg sync.WaitGroup
	for range concurrent {
		wg.Go(func() {
			result, err := a.tool(ctx, q)
			if err != nil {
				t.Error(err)
				return
			}
			grants <- result.(imageCredential)
		})
	}
	wg.Wait()
	close(grants)
	for grant := range grants {
		if grant.Key != "group-4-media-2" || grant.CacheVersion != value.CacheVersion+1 {
			t.Fatalf("image key lookups did not share the new generation: %+v", grant)
		}
	}
	if _, err := a.tool(ctx, invalid); err != nil {
		t.Fatal(err)
	}
	if grant := resolve(q); grant.Key != "group-4-media-2" || fixture.keyLoads(4) != 2 {
		t.Fatal("a late rejection evicted the fresh image key")
	}
	if grant := resolve(legacy); grant.keyGrant != legacyImage.keyGrant || fixture.keyLoads(3) != 2 {
		t.Fatal("image invalidation affected a different group's image key")
	}
	a.api.invalidateImageKey(7, 3, legacyImage.CacheVersion)
	if grant, err := a.api.chatKeyGrant(ctx, "owner-token", 7, 3); err != nil || grant != chatKey || fixture.keyLoads(3) != 2 {
		t.Fatal("image invalidation affected the chat key in the same group")
	}
	paired := q
	paired.Model, paired.ImageGroupID = "grok-imagine-image", 6
	if grant := resolve(paired); grant.EditModel != "grok-imagine-edit" || grant.GroupID != 6 || grant.CanEdit {
		t.Fatalf("wrong Grok edit companion: %+v", grant)
	}
	paired.Model, paired.ImageGroupID = "xai/grok-imagine-image", 15
	if grant := resolve(paired); grant.EditModel != "" {
		t.Fatalf("an edit companion crossed groups: %+v", grant)
	}
	fixture.revoked.Store(true)
	q.ImageGroupID = 4
	if _, err := a.tool(ctx, q); err == nil || !strings.Contains(err.Error(), "重新选择") {
		t.Fatalf("revoked group could still use a cached key: %v", err)
	}
	if fixture.keyLoads(4) != 2 {
		t.Fatal("revoked group performed a key lookup")
	}
}

func TestAutomaticImageSelectionUsesPublishedGroupAndModelOrder(t *testing.T) {
	models := []model{
		{ID: "models/gemini-3.1-flash-image-preview", Group: 2},
		{ID: "gpt-image-2.5-sunburst", Group: 3},
		{ID: "gpt-image-2.10-terra", Group: 3},
		{ID: "gpt-image-2.10-sol-flare", Group: 3},
		{ID: "gpt-image-2.10-sol-sunburst", Group: 3},
		{ID: "gpt-image-3", Group: 4},
		{ID: "grok-imagine-edit", Group: 5},
		{ID: "ordinary-chat", Group: 2},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any
		switch r.URL.Path {
		case "/site-api/models":
			response = publicModelCatalog{Models: models, GroupOrder: []int64{2, 3, 4, 5},
				SortRules: []modelSortRule{{Pattern: "gpt-*", Strategy: "version-tier", Keywords: []string{"sol", "terra"}}}}
		case "/api/v1/groups/available":
			response = map[string]any{"code": 0, "data": []availableGroup{
				{ID: 5, Platform: "grok", Status: "active"}, {ID: 4, Platform: "openai", Status: "active"},
				{ID: 3, Platform: "openai", Status: "active"}, {ID: 2, Platform: "gemini", Status: "active"},
			}}
		case "/api/v1/auth/me":
			response = map[string]any{"code": 0, "data": identity{ID: 7}}
		case "/api/v1/keys":
			group, _ := strconv.ParseInt(r.URL.Query().Get("group_id"), 10, 64)
			response = map[string]any{"code": 0, "data": map[string]any{"items": []workspaceKey{
				{ID: 21, Group: group, Name: "创意工坊", Status: "active", Key: "automatic-media-key"},
			}}}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	a := &agent{owner: 7, api: newUpstream(server.URL)}
	catalog, err := a.imageCatalog(t.Context(), modelAccount{user: 7, token: "owner-token"})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Groups) != 4 || catalog.Groups[0].ID != 2 || catalog.Groups[1].ID != 3 {
		t.Fatalf("wrong image group order: %+v", catalog.Groups)
	}
	for _, edit := range []bool{false, true} {
		group, item, err := catalog.automatic(2, edit)
		if err != nil || group != 3 || item.ID != "gpt-image-2.10-sol-sunburst" {
			t.Fatalf("automatic choice for edit=%t: %d %+v %v", edit, group, item, err)
		}
	}
	grant, err := a.resolveImageCredential(t.Context(), toolInput{User: 7, Group: 2, SessionToken: "owner-token", Model: "gpt-image-1", ImageAutomatic: true})
	if err != nil || grant.GroupID != 3 || grant.Model != "gpt-image-2.10-sol-sunburst" {
		t.Fatalf("automatic choice did not resolve credentials: %+v %v", grant, err)
	}
	if group, item, err := (imageCatalog{Groups: catalog.Groups[3:]}).automatic(0, true); err != nil || group != 5 || item.ID != "grok-imagine-edit" {
		t.Fatalf("automatic choice for an edit-only group: %d %+v %v", group, item, err)
	}
	if _, _, err := (imageCatalog{Groups: catalog.Groups[3:]}).automatic(0, false); err == nil {
		t.Fatal("automatic generation selected an edit-only group")
	}
	chat, err := a.api.models(t.Context(), "owner-token", false)
	if err != nil || len(chat) != 1 || chat[0].ID != "ordinary-chat" {
		t.Fatalf("image models leaked into the chat catalog: %+v %v", chat, err)
	}
}

func TestImageWorkspaceKeyRecoversUncertainCreationAndReplacesDeletedBinding(t *testing.T) {
	var mu sync.Mutex
	var posts []string
	var active workspaceKey
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		respond := func(data any) { json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data}) }
		if bearer(r) != "owner-token" {
			t.Error("media key operation lacked the owner credential")
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
			var request workspaceKey
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Group != 21 || request.Name != "创意工坊" {
				t.Errorf("wrong media key creation request: %+v, %v", request, err)
			}
			posts = append(posts, r.Header.Get("Idempotency-Key"))
			active = workspaceKey{ID: int64(90 + len(posts)), Group: 21, Name: "创意工坊", Key: "fixture-media-secret", Status: "active"}
			if len(posts) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			respond(active)
		case r.URL.Path == "/api/v1/keys" && r.URL.Query().Get("group_id") == "21":
			items := []workspaceKey{{ID: 1, Group: 21, Name: "聊天", Key: "fixture-chat-secret", Status: "active"}}
			if active.ID > 0 {
				items = append(items, active)
			}
			respond(map[string]any{"items": items})
		case strings.HasPrefix(r.URL.Path, "/api/v1/keys/"):
			if active.ID > 0 && r.URL.Path == fmt.Sprintf("/api/v1/keys/%d", active.ID) {
				respond(active)
			} else {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			t.Errorf("unexpected key request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	storage, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storage.lock.Unlock() })
	account := modelAccount{user: 7, token: "owner-token"}
	checked := 0
	verify := func() error { checked++; return nil }
	resolve := func() (keyGrant, error) {
		return newUpstream(server.URL).imageKeyGrant(t.Context(), account, 21, storage, verify)
	}
	if _, err := resolve(); err == nil || !strings.Contains(err.Error(), "无法确认") {
		t.Fatalf("ambiguous media key creation: %v", err)
	}
	const ref = "imageWorkspaceKey.7.21"
	if saved := storage.get(ref); saved != `{"creating":true}` {
		t.Fatalf("wrong pending media binding: %s", saved)
	}
	if grant, err := resolve(); err != nil || grant.Key != "fixture-media-secret" || storage.get(ref) != `{"id":91}` {
		t.Fatalf("media binding did not recover: %+v %v", grant, err)
	}
	mu.Lock()
	active = workspaceKey{}
	mu.Unlock()
	if _, err := resolve(); err != nil || storage.get(ref) != `{"id":92}` {
		t.Fatalf("media binding was not replaced: %v", err)
	}
	if _, err := resolve(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "iagent-workspace-v1-7-21-media,iagent-workspace-v1-7-21-media-replace-91"
	if strings.Join(posts, ",") != want || checked != 2 {
		t.Fatalf("unexpected creation or group rechecks: %v (%d group rechecks)", posts, checked)
	}
}

func TestImageWorkspaceKeyReadsEveryPageAndRejectsUnavailableKeys(t *testing.T) {
	for _, usable := range []bool{true, false} {
		t.Run(fmt.Sprintf("usable=%t", usable), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/keys" {
					t.Errorf("unexpected key request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				items := []workspaceKey{{ID: 7, Group: 21, Name: "创意工坊", Key: "quota-exhausted", Status: "active", Quota: 1, Used: 1}}
				if r.URL.Query().Get("page") == "2" {
					items = []workspaceKey{{ID: 1, Group: 20, Name: "创意工坊", Key: "other-group", Status: "active"}}
					if usable {
						items = append(items, workspaceKey{ID: 9, GroupInfo: &struct{ ID int64 }{ID: 21}, Name: "创意工坊", Key: "allowed-media", Status: "active"})
					}
				}
				json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": items, "total": 2, "page_size": 1}})
			}))
			t.Cleanup(server.Close)
			grant, err := newUpstream(server.URL).imageKeyGrant(t.Context(), modelAccount{user: 7, token: "owner-token"}, 21, nil, func() error {
				t.Fatal("existing media keys should prevent creation")
				return nil
			})
			if usable && (err != nil || grant.Key != "allowed-media") || !usable && (err == nil || !strings.Contains(err.Error(), "额度")) {
				t.Fatalf("unexpected media grant: %+v %v", grant, err)
			}
		})
	}
}
