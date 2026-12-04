package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

const catalogGrantLifetime = 2 * time.Minute
const catalogRefreshAge = time.Minute

type catalogSnapshot struct {
	models  []model
	checked time.Time
}
type catalogFlight struct {
	done     chan struct{}
	snapshot catalogSnapshot
	err      error
}
type catalogCache struct {
	mu         sync.Mutex
	snapshot   catalogSnapshot
	flight     *catalogFlight
	retryAfter time.Time
	lastError  error
}

// A device has one owner. Each peer authenticates independently before using this
// shared account-level group snapshot. Disk copies are only used for display.
func (a *agent) modelCatalog(ctx context.Context, account modelAccount, background bool) (catalogSnapshot, error) {
	if account.user == 0 || account.user != a.owner {
		return catalogSnapshot{}, errors.New("此账号未绑定设备")
	}
	lifetime := catalogGrantLifetime
	if background {
		lifetime = catalogRefreshAge
	}
	cache := &a.catalog
	cache.mu.Lock()
	snapshot := cache.snapshot
	if !snapshot.checked.IsZero() && time.Since(snapshot.checked) < lifetime {
		cache.mu.Unlock()
		return snapshot, nil
	}
	if time.Now().Before(cache.retryAfter) {
		err := cache.lastError
		cache.mu.Unlock()
		return catalogSnapshot{}, err
	}
	flight := cache.flight
	if flight == nil {
		flight = &catalogFlight{done: make(chan struct{})}
		cache.flight = flight
		go a.refreshCatalog(account, flight)
	}
	cache.mu.Unlock()
	select {
	case <-ctx.Done():
		return catalogSnapshot{}, ctx.Err()
	case <-flight.done:
		return flight.snapshot, flight.err
	}
}

func (a *agent) refreshCatalog(account modelAccount, flight *catalogFlight) {
	// Coalesce the device's catalog refresh across all tabs.
	ctx, cancel := context.WithTimeout(a.ctx, 35*time.Second)
	defer cancel()
	started := time.Now()
	models, err := a.api.models(ctx, account.token, true)
	if err == nil && (a.engine == "paseo" || a.engine == "pi") && len(models) > 0 {
		if enriched, enrichErr := a.enrichCatalog(ctx, models); enrichErr == nil {
			models = enriched
		} else {
			log.Printf("模型目录元数据补全失败: %v", enrichErr)
		}
	}
	cache := &a.catalog
	cache.mu.Lock()
	if err != nil {
		cache.snapshot = catalogSnapshot{}
		cache.retryAfter = time.Now().Add(time.Second)
		cache.lastError = err
	} else {
		cache.snapshot = catalogSnapshot{models: models, checked: started}
		cache.retryAfter = time.Time{}
		cache.lastError = nil
	}
	flight.snapshot = cache.snapshot
	flight.err = err
	cache.flight = nil
	close(flight.done)
	cache.mu.Unlock()
}

func (a *agent) enrichCatalog(ctx context.Context, models []model) ([]model, error) {
	data, err := a.pi.call(ctx, "catalog.enrich", map[string]any{"models": models})
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var enriched []model
	if err = json.Unmarshal(body, &enriched); err != nil {
		return nil, err
	}
	if len(enriched) != len(models) {
		return nil, errors.New("模型目录补全前后的条目数量不一致")
	}
	for i, entry := range enriched {
		if entry.ID != models[i].ID || entry.Group != models[i].Group {
			return nil, errors.New("模型目录补全前后的条目标识不一致")
		}
	}
	return enriched, nil
}

// Catalog cache contains public descriptions and account-visible group IDs only.
// An offline copy never grants access to send.
func (p *peer) syncModelCatalog(account modelAccount, version string) (any, error) {
	snapshot, err := p.a.modelCatalog(p.ctx, account, true)
	models := snapshot.models
	cacheKey := fmt.Sprintf("modelCatalog.%d", account.user)
	var body []byte
	offline := err != nil
	if offline {
		body = []byte(p.a.store.get(cacheKey))
		if len(body) == 0 {
			return nil, err
		}
		if err = json.Unmarshal(body, &models); err != nil {
			return nil, err
		}
	} else {
		body, err = json.Marshal(models)
		if err != nil {
			return nil, err
		}
		if p.a.store.get(cacheKey) != string(body) {
			if writeErr := p.a.store.put(cacheKey, string(body)); writeErr != nil {
				log.Printf("保存模型目录缓存失败: %v", writeErr)
			}
		}
	}
	digest := sha256.Sum256(body)
	revision := hex.EncodeToString(digest[:])
	result := map[string]any{"version": revision, "offline": offline}
	if version != revision {
		result["models"] = models
	}
	return result, nil
}
