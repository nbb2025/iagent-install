package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const officialOrigin = "https://ai.iagent.dev"
const whoCacheTTL = 2 * time.Minute

type whoCacheEntry struct {
	user  identity
	until time.Time
}

type whoFlight struct {
	done chan struct{}
	user identity
	err  error
}

type upstream struct {
	base       string
	client     *http.Client
	keyFlights sync.Map
	whoMu      sync.Mutex
	whoCache   map[[32]byte]whoCacheEntry
	whoFlights map[[32]byte]*whoFlight
}

func newUpstream(base string) *upstream {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 16
	return &upstream{
		base: strings.TrimRight(base, "/"),
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		whoCache:   map[[32]byte]whoCacheEntry{},
		whoFlights: map[[32]byte]*whoFlight{},
	}
}
func (u *upstream) request(ctx context.Context, path, token string, body any, headers map[string]string) (*http.Response, error) {
	var reader io.Reader
	method := http.MethodGet
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, u.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return u.client.Do(req)
}
func (u *upstream) data(ctx context.Context, path, token string, body any, headers map[string]string, out any) error {
	ctx, done := context.WithTimeout(ctx, 20*time.Second)
	defer done()
	r, err := u.request(ctx, path, token, body, headers)
	if err != nil {
		return fmt.Errorf("无法连接 iAgent 服务: %w", err)
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return fmt.Errorf("iAgent 接口返回 HTTP %d", r.StatusCode)
	}
	var env struct {
		Code    int
		Data    json.RawMessage
		Message string
	}
	if err = json.NewDecoder(io.LimitReader(r.Body, 12<<20)).Decode(&env); err != nil {
		return err
	}
	if env.Code != 0 || len(env.Data) == 0 {
		return errors.New("iAgent 未接受此请求")
	}
	return json.Unmarshal(env.Data, out)
}

type identity struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`

	// Preserve the upstream validation time across reconnects.
	checked time.Time
}

func (u *upstream) who(ctx context.Context, token string) (identity, error) {
	var user identity
	if len(token) == 0 || len(token) > 16<<10 {
		return user, errors.New("请先登录 iAgent")
	}
	key := sha256.Sum256([]byte(token))
	now := time.Now()
	u.whoMu.Lock()
	if u.whoCache == nil {
		u.whoCache = map[[32]byte]whoCacheEntry{}
	}
	if u.whoFlights == nil {
		u.whoFlights = map[[32]byte]*whoFlight{}
	}
	if entry, ok := u.whoCache[key]; ok && now.Before(entry.until) {
		u.whoMu.Unlock()
		return entry.user, nil
	}
	flight := u.whoFlights[key]
	if flight == nil {
		flight = &whoFlight{done: make(chan struct{})}
		u.whoFlights[key] = flight
		go func() {
			var fetched identity
			reqCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := u.data(reqCtx, "/api/v1/auth/me", token, nil, nil, &fetched)
			cancel()
			if err == nil && fetched.ID <= 0 {
				err = errors.New("无效的 iAgent 登录状态")
			}
			u.whoMu.Lock()
			if err == nil {
				if len(u.whoCache) > 256 {
					cutoff := time.Now()
					for k, v := range u.whoCache {
						if !cutoff.Before(v.until) {
							delete(u.whoCache, k)
						}
					}
				}
				fetched.checked = time.Now()
				u.whoCache[key] = whoCacheEntry{user: fetched, until: fetched.checked.Add(whoCacheTTL)}
			} else {
				delete(u.whoCache, key)
			}
			delete(u.whoFlights, key)
			flight.user = fetched
			flight.err = err
			close(flight.done)
			u.whoMu.Unlock()
		}()
	}
	u.whoMu.Unlock()
	select {
	case <-ctx.Done():
		return identity{}, ctx.Err()
	case <-flight.done:
		return flight.user, flight.err
	}
}

type modelPrice struct {
	Found                      bool               `json:"found"`
	Input                      *float64           `json:"input_price"`
	Output                     *float64           `json:"output_price"`
	CacheRead                  *float64           `json:"cache_read_price"`
	CacheWrite                 *float64           `json:"cache_write_price"`
	ImageInput                 *float64           `json:"image_input_price,omitempty"`
	ImageOutput                *float64           `json:"image_output_price,omitempty"`
	FetchedAt                  string             `json:"fetched_at,omitempty"`
	CacheWrite1h               *float64           `json:"cache_write_1h_price,omitempty"`
	ReasoningEffortMultipliers map[string]float64 `json:"reasoning_effort_multipliers,omitempty"`
}

type model struct {
	Description      string             `json:"description,omitempty"`
	ContextSource    string             `json:"context_source,omitempty"`
	OutputSource     string             `json:"output_source,omitempty"`
	MaxInput         int                `json:"max_input_tokens,omitempty"`
	Rate             *float64           `json:"rate_multiplier,omitempty"`
	GroupRate        *float64           `json:"group_rate_multiplier,omitempty"`
	UserRate         *float64           `json:"user_rate_multiplier,omitempty"`
	RateSource       string             `json:"rate_source,omitempty"`
	Price            *modelPrice        `json:"default_pricing,omitempty"`
	Thinking         []string           `json:"thinking_levels,omitempty"`
	Input            []string           `json:"input,omitempty"`
	API              string             `json:"api,omitempty"`
	APISource        string             `json:"api_source,omitempty"`
	Provider         string             `json:"provider,omitempty"`
	Reasoning        *bool              `json:"reasoning,omitempty"`
	ThinkingLevelMap map[string]*string `json:"thinking_level_map,omitempty"`
	MaxThinking      string             `json:"max_reasoning_effort,omitempty"`
	ThinkingProtocol string             `json:"thinking_protocol,omitempty"`
	Interleaved      json.RawMessage    `json:"interleaved,omitempty"`
	PromptCache      json.RawMessage    `json:"prompt_cache,omitempty"`
	InputLimits      json.RawMessage    `json:"input_limits,omitempty"`
	Compat           json.RawMessage    `json:"compat,omitempty"`
	ModelPlatform    string             `json:"model_platform,omitempty"`

	Context   int    `json:"context_length,omitempty"`
	MaxOutput int    `json:"max_output_tokens,omitempty"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Group     int64  `json:"group_id"`
	GroupName string `json:"group_name"`
	Platform  string `json:"platform,omitempty"`
}

var nonChat = regexp.MustCompile(`(?i)(^|[^a-z0-9])(image|imagen[0-9]*|dall[-_. ]?e|nano[-_. ]?banana|embedding[a-z0-9]*|embed|moderation|transcrib[a-z]*|whisper|realtime|audio|music|lyria|sora[0-9]*|veo[0-9]*|seedance|video|tts|stt|rerank[a-z0-9]*|deep[-_. ]research)([^a-z0-9]|$)`)

type availableGroup struct {
	ID                     int64
	Name, Platform, Status string
	ClaudeOnly             bool     `json:"claude_code_only"`
	Rate                   *float64 `json:"rate_multiplier"`
	UserRate               *float64 `json:"user_rate_multiplier"`
	MaxThinking            string   `json:"max_reasoning_effort"`
	AllowImageGeneration   *bool    `json:"allow_image_generation"`
}

type publicModelResult struct {
	models []model
	err    error
}

func (u *upstream) startPublicModels(ctx context.Context) <-chan publicModelResult {
	ready := make(chan publicModelResult, 1)
	go func() {
		models, err := u.publicModels(ctx)
		ready <- publicModelResult{models, err}
	}()
	return ready
}

func (u *upstream) models(ctx context.Context, token string, withUserRates bool) ([]model, error) {
	ctx, done := context.WithTimeout(ctx, 20*time.Second)
	defer done()
	publicReady := u.startPublicModels(ctx)
	var ratesReady chan map[int64]*float64
	if withUserRates {
		ratesReady = make(chan map[int64]*float64, 1)
		go func() {
			// Prices are optional. Fetch alongside the public catalog and keep a
			// slow pricing service from holding up model selection and first send.
			priceCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			var rates map[int64]*float64
			if err := u.data(priceCtx, "/api/v1/groups/rates", token, nil, nil, &rates); err != nil {
				ratesReady <- nil
				return
			}
			if rates == nil {
				// Sub2API returns null when no per-user rates are configured.
				rates = map[int64]*float64{}
			}
			ratesReady <- rates
		}()
	}
	var groups []availableGroup
	if err := u.data(ctx, "/api/v1/groups/available", token, nil, nil, &groups); err != nil {
		return nil, err
	}
	permitted := map[int64]availableGroup{}
	for _, g := range groups {
		if g.Status == "active" && !g.ClaudeOnly && !videoOnlyPlatform(g.Platform) {
			permitted[g.ID] = g
		}
	}
	if len(permitted) == 0 {
		return []model{}, nil
	}
	catalogue := <-publicReady
	if catalogue.err != nil {
		return nil, catalogue.err
	}
	var userRates map[int64]*float64
	if ratesReady != nil {
		userRates = <-ratesReady
	}
	result := []model{}
	for _, m := range catalogue.models {
		group, yes := permitted[m.Group]
		if yes && m.ID != "" && !videoOnlyPlatform(m.Platform) && !nonChat.MatchString(m.ID+" "+m.Name) {
			m.GroupName = group.Name
			if group.MaxThinking != "" {
				m.MaxThinking = group.MaxThinking
			}
			if group.Platform != "" && group.Platform != m.Platform {
				if m.ModelPlatform == "" {
					m.ModelPlatform = m.Platform
				}
				m.Platform = group.Platform
			}
			m.RateSource = ""
			if group.Rate != nil {
				m.Rate = group.Rate
			}
			m.GroupRate = m.Rate
			override := userRates[m.Group]
			if override == nil || *override < 0 {
				override = group.UserRate
			}
			if override != nil && *override >= 0 {
				m.UserRate, m.Rate, m.RateSource = override, override, "account"
			} else if withUserRates && userRates == nil {
				m.RateSource = "reference"
			}
			if m.Context <= 0 {
				m.Context = m.MaxInput
			}
			result = append(result, m)
		}
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].GroupName < result[j].GroupName })
	return result, nil
}

func (u *upstream) publicModels(ctx context.Context) ([]model, error) {
	r, err := u.request(ctx, "/site-api/models", "", nil, nil)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("读取模型目录失败 (HTTP %d)", r.StatusCode)
	}
	var catalogue struct{ Models []model }
	err = json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&catalogue)
	return catalogue.Models, err
}

func videoOnlyPlatform(platform string) bool {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "video-lt", "bailian":
		return true
	default:
		return false
	}
}

const (
	openAIImages       = "openai-images"
	geminiGenerate     = "gemini-generate"
	grokImages         = "grok-images"
	grokChat           = "grok-chat"
	imageSelectionHelp = "请在「工作台设置 → 设备能力」重新选择生图分组和模型"
)

var (
	imageModelName  = regexp.MustCompile(`(?i)(gpt[-_. ]?image|dall[-_. ]?e|imagegen|imagen|image[-_ ]generation|image[-_ ]preview|flash[-_ ]image|pro[-_ ]image|nano[-_. ]?banana|stable[-_. ]?diffusion|midjourney|flux([-_. ]|$)|seedream|ideogram|qwen[-_. ]?image|grok[-_. ]?imagine)`)
	videoModelName  = regexp.MustCompile(`(?i)(grok[-_. ]?imag(ine|en)[-_. ]?video|seedance|(^|[\s/])wan3[._-]0-video(-prime)?($|\s)|video[-_ ]generation|(^|[\s/_-])(sora|veo)([\s/_.-]|$))`)
	imageModelID    = regexp.MustCompile(`^[!-~]{1,200}$`)
	openAIImageName = regexp.MustCompile(`(?i)(gpt[-_. ]?image|dall[-_. ]?e)`)
	geminiImageName = regexp.MustCompile(`(?i)(gemini|imagen|nano[-_. ]?banana)`)
	grokImageName   = regexp.MustCompile(`(?i)grok[-_. ]?imagine`)
	grokChatImageID = regexp.MustCompile(`^grok-imagine-1\.0(-fast)?$`)
)

type imageModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Protocol    string `json:"protocol"`
	CanGenerate bool   `json:"canGenerate"`
	CanEdit     bool   `json:"canEdit"`
}

type imageGroup struct {
	ID       int64        `json:"id"`
	Name     string       `json:"name"`
	Platform string       `json:"platform"`
	Models   []imageModel `json:"models"`
}

type imageCatalog struct {
	Groups []imageGroup `json:"groups"`
}

func (a *agent) imageCatalog(ctx context.Context, account modelAccount) (imageCatalog, error) {
	if account.user <= 0 || account.user != a.owner {
		return imageCatalog{}, errors.New("此账号未绑定设备")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	publicReady := a.api.startPublicModels(ctx)
	var groups []availableGroup
	if err := a.api.data(ctx, "/api/v1/groups/available", account.token, nil, nil, &groups); err != nil {
		return imageCatalog{}, err
	}
	catalog := imageCatalog{Groups: []imageGroup{}}
	permitted := make(map[int64]availableGroup)
	for _, group := range groups {
		if group.ID > 0 && group.Status == "active" && !group.ClaudeOnly && !videoOnlyPlatform(group.Platform) {
			permitted[group.ID] = group
		}
	}
	if len(permitted) == 0 {
		return catalog, nil
	}
	public := <-publicReady
	if public.err != nil {
		return imageCatalog{}, public.err
	}
	byGroup := make(map[int64][]imageModel)
	seen := make(map[struct {
		group int64
		model string
	}]int)
	for _, entry := range public.models {
		group, ok := permitted[entry.Group]
		if !ok {
			continue
		}
		item, ok := projectImageModel(group, entry)
		if !ok {
			continue
		}
		models := byGroup[group.ID]
		key := struct {
			group int64
			model string
		}{group.ID, item.ID}
		if i, exists := seen[key]; exists {
			prior := &models[i]
			if prior.Protocol != item.Protocol || prior.CanEdit != item.CanEdit || prior.CanGenerate != item.CanGenerate {
				prior.Protocol = ""
			}
			continue
		}
		seen[key] = len(models)
		byGroup[group.ID] = append(models, item)
	}
	for _, group := range groups {
		models := byGroup[group.ID]
		valid := models[:0]
		for _, item := range models {
			if item.Protocol != "" {
				valid = append(valid, item)
			}
		}
		if len(valid) > 0 {
			catalog.Groups = append(catalog.Groups, imageGroup{group.ID, group.Name, group.Platform, valid})
		}
	}
	return catalog, nil
}

func normalizeImagePlatform(platform string) string {
	switch platform = strings.ToLower(strings.TrimSpace(platform)); platform {
	case "google", "antigravity":
		return "gemini"
	case "xai":
		return "grok"
	default:
		return platform
	}
}

func mixedImagePlatform(platform string) bool {
	return platform == "" || platform == "composite" || platform == "mixed"
}

func compositeImagePlatform(entry model, name string) string {
	var platform string
	for _, candidate := range []string{entry.Platform, entry.ModelPlatform} {
		candidate = normalizeImagePlatform(candidate)
		if !mixedImagePlatform(candidate) {
			if platform != "" && platform != candidate {
				return ""
			}
			platform = candidate
		}
	}
	for _, family := range []struct {
		platform string
		name     *regexp.Regexp
	}{{"openai", openAIImageName}, {"gemini", geminiImageName}, {"grok", grokImageName}} {
		if family.name.MatchString(name) {
			if platform != "" && platform != family.platform {
				return ""
			}
			platform = family.platform
		}
	}
	return platform
}

func projectImageModel(group availableGroup, entry model) (imageModel, bool) {
	label := strings.TrimSpace(entry.Name)
	if label == "" {
		label = entry.ID
	}
	name := entry.ID + " " + label
	if !imageModelID.MatchString(entry.ID) || videoOnlyPlatform(entry.Platform) || videoOnlyPlatform(entry.ModelPlatform) ||
		!imageModelName.MatchString(name) || videoModelName.MatchString(name) {
		return imageModel{}, false
	}
	platform := normalizeImagePlatform(group.Platform)
	if mixedImagePlatform(platform) {
		platform = compositeImagePlatform(entry, name)
	}
	id := strings.TrimRight(entry.ID, "/")
	id = strings.ToLower(id[strings.LastIndexByte(id, '/')+1:])
	item := imageModel{ID: entry.ID, Name: label, CanGenerate: true, CanEdit: true}
	switch platform {
	case "openai":
		item.Protocol = openAIImages
		item.CanEdit = id != "dall-e-3"
	case "gemini":
		if strings.ContainsAny(id, ":?#\\") || id == "" {
			return imageModel{}, false
		}
		item.Protocol = geminiGenerate
	case "grok":
		switch {
		case grokChatImageID.MatchString(id):
			item.Protocol, item.CanEdit = grokChat, false
		case id == "grok-imagine-edit":
			item.Protocol, item.CanGenerate = grokImages, false
		default:
			item.Protocol, item.CanEdit = grokImages, false
		}
	default:
		return imageModel{}, false
	}
	// The Chat Completions route has its own admission rules. The native
	// image routes and Gemini generateContent enforce this group switch.
	if item.Protocol != grokChat && group.AllowImageGeneration != nil && !*group.AllowImageGeneration {
		return imageModel{}, false
	}
	return item, true
}

func (group imageGroup) model(id string) (imageModel, bool) {
	for _, model := range group.Models {
		if model.ID == id {
			return model, true
		}
	}
	return imageModel{}, false
}

func (catalog imageCatalog) resolve(groupID, chatGroup int64, modelID, override string) (int64, imageModel, error) {
	var selected imageGroup
	var resolved imageModel
	matches := 0
	for _, group := range catalog.Groups {
		if groupID != 0 && group.ID != groupID {
			continue
		}
		if model, ok := group.model(modelID); ok {
			selected, resolved = group, model
			matches++
			if group.ID == chatGroup {
				matches = 1
				break
			}
		}
	}
	switch {
	case matches == 0 && groupID != 0:
		return 0, imageModel{}, fmt.Errorf("当前账号的生图分组 %d 无法使用模型 %s，%s", groupID, modelID, imageSelectionHelp)
	case matches == 0:
		return 0, imageModel{}, fmt.Errorf("当前账号没有可用分组支持生图模型 %s，%s", modelID, imageSelectionHelp)
	case matches > 1:
		return 0, imageModel{}, fmt.Errorf("生图模型 %s 属于多个可用分组，%s", modelID, imageSelectionHelp)
	}
	if override != "" && override != modelID {
		var ok bool
		if resolved, ok = selected.model(override); !ok {
			return 0, imageModel{}, fmt.Errorf("生图分组 %d 不支持模型 %s，%s", selected.ID, override, imageSelectionHelp)
		}
	}
	return selected.ID, resolved, nil
}

type workspaceKey struct {
	ID                int64 `json:"id"`
	Name, Key, Status string
	Group             int64   `json:"group_id"`
	Expires           string  `json:"expires_at"`
	Quota             float64 `json:"quota"`
	Used              float64 `json:"quota_used"`
}

// Reuse the first-party workspace's chat key for this account and group.
type keyLookup struct {
	mu      sync.Mutex
	value   string
	version uint64
	until   time.Time
}

type keyGrant struct {
	Key          string `json:"key"`
	CacheVersion uint64 `json:"cacheVersion"`
}

type accountGroup struct{ User, Group int64 }

func (u *upstream) chatKey(ctx context.Context, token string, user, group int64) (string, error) {
	grant, err := u.chatKeyGrant(ctx, token, user, group)
	return grant.Key, err
}

// Coalesce lookups for one account and group; unrelated groups proceed independently.
// Only the agent's memory holds plaintext keys. Revocation errors discard cached keys.
func (u *upstream) chatKeyGrant(ctx context.Context, token string, user, group int64) (keyGrant, error) {
	entry, _ := u.keyFlights.LoadOrStore(accountGroup{user, group}, &keyLookup{})
	cache := entry.(*keyLookup)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.value != "" && time.Now().Before(cache.until) {
		return keyGrant{Key: cache.value, CacheVersion: cache.version}, nil
	}
	key, err := u.lookupChatKey(ctx, token, user, group)
	if err != nil {
		cache.value = ""
		return keyGrant{}, err
	}
	cache.until = time.Now().Add(45 * time.Second)
	if t, e := time.Parse(time.RFC3339, key.Expires); e == nil && t.Before(cache.until) {
		cache.until = t
	}
	cache.value = key.Key
	cache.version++
	return keyGrant{Key: cache.value, CacheVersion: cache.version}, nil
}

func (u *upstream) invalidateChatKey(user, group int64) {
	u.invalidateChatKeyVersion(user, group, 0)
}

func (u *upstream) invalidateChatKeyVersion(user, group int64, version uint64) {
	if e, ok := u.keyFlights.Load(accountGroup{user, group}); ok {
		c := e.(*keyLookup)
		c.mu.Lock()
		if version == 0 || c.version == version {
			c.value = ""
		}
		c.mu.Unlock()
	}
}
func (u *upstream) lookupChatKey(ctx context.Context, token string, user, group int64) (workspaceKey, error) {
	valid := func(k workspaceKey) bool {
		if k.Group != group || k.Name != "聊天" || k.Status != "active" || k.Key == "" || (k.Quota > 0 && k.Used >= k.Quota) {
			return false
		}
		if k.Expires != "" {
			t, e := time.Parse(time.RFC3339, k.Expires)
			return e == nil && time.Now().Before(t)
		}
		return true
	}
	found := false
	for page := 1; page <= 1000; page++ {
		var list struct {
			Items        []workspaceKey
			Pages, Total int
		}
		path := fmt.Sprintf("/api/v1/keys?page=%d&page_size=100&group_id=%d", page, group)
		if e := u.data(ctx, path, token, nil, nil, &list); e != nil {
			return workspaceKey{}, e
		}
		for _, k := range list.Items {
			if valid(k) {
				return k, nil
			}
			if k.Name == "聊天" && k.Group == group {
				found = true
			}
		}
		if page >= list.Pages && page*100 >= list.Total {
			break
		}
		if len(list.Items) == 0 || page == 1000 {
			return workspaceKey{}, errors.New("聊天令牌列表不完整，请重试")
		}
	}
	if found {
		return workspaceKey{}, errors.New("该分组的聊天令牌不可用，请在 iAgent 检查状态和额度")
	}
	var key workspaceKey
	id := fmt.Sprintf("iagent-workspace-v1-%d-%d-chat", user, group)
	err := u.data(ctx, "/api/v1/keys", token, map[string]any{"name": "聊天", "group_id": group}, map[string]string{"Idempotency-Key": id}, &key)
	if err != nil {
		return workspaceKey{}, err
	}
	if !valid(key) {
		return workspaceKey{}, errors.New("未取得该分组的可用聊天令牌")
	}
	return key, nil
}
func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}
