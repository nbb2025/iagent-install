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
const catalogDisplayGrace = 15 * time.Minute

type catalogSnapshot struct {
	models  []model
	checked time.Time
	version string
	offline bool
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
	age := time.Since(snapshot.checked)
	if cache.lastError == nil && !snapshot.checked.IsZero() && age < lifetime {
		cache.mu.Unlock()
		return snapshot, nil
	}

	backoff := time.Now().Before(cache.retryAfter)
	var display catalogSnapshot
	if background {
		if snapshot.checked.IsZero() {
			display = a.storedCatalog(account.user)
		} else if age < catalogDisplayGrace || backoff {
			display = snapshot
		}
		display.offline = cache.lastError != nil
	}
	if backoff {
		err := cache.lastError
		cache.mu.Unlock()
		if display.models != nil {
			return display, nil
		}
		return catalogSnapshot{}, err
	}

	flight := cache.flight
	if flight == nil {
		flight = &catalogFlight{done: make(chan struct{})}
		cache.flight = flight
		go a.refreshCatalog(account, flight)
	}
	cache.mu.Unlock()
	if display.models != nil {
		return display, nil
	}
	select {
	case <-ctx.Done():
		return catalogSnapshot{}, ctx.Err()
	case <-flight.done:
		if flight.err == nil {
			if !background && time.Since(flight.snapshot.checked) >= catalogGrantLifetime {
				return catalogSnapshot{}, errors.New("模型目录授权已过期，请重试")
			}
			return flight.snapshot, nil
		}
		if background && flight.snapshot.models != nil {
			stale := flight.snapshot
			stale.offline = true
			return stale, nil
		}
		return catalogSnapshot{}, flight.err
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
	var snapshot catalogSnapshot
	if err == nil {
		var body []byte
		body, err = json.Marshal(models)
		if err == nil {
			snapshot = catalogSnapshot{models: models, checked: started, version: catalogRevision(body)}
			a.persistCatalog(account.user, body)
		}
	}
	cache := &a.catalog
	cache.mu.Lock()
	if err != nil {
		// Keep the last success for display. A failed refresh invalidates its grant.
		cache.retryAfter = time.Now().Add(time.Second)
		cache.lastError = err
	} else {
		cache.snapshot = snapshot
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

func catalogRevision(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (a *agent) storedCatalog(user int64) catalogSnapshot {
	var snapshot catalogSnapshot
	if a.store != nil {
		body := []byte(a.store.get(fmt.Sprintf("modelCatalog.%d", user)))
		if len(body) != 0 && json.Unmarshal(body, &snapshot.models) == nil {
			snapshot.version = catalogRevision(body)
			return snapshot
		}
	}
	return catalogSnapshot{}
}

func (a *agent) persistCatalog(user int64, body []byte) {
	if a.store == nil {
		return
	}
	key := fmt.Sprintf("modelCatalog.%d", user)
	if value := string(body); a.store.get(key) != value {
		if err := a.store.put(key, value); err != nil {
			log.Printf("保存模型目录缓存失败: %v", err)
		}
	}
}

func (p *peer) syncModelCatalog(account modelAccount, version string) (any, error) {
	snapshot, err := p.a.modelCatalog(p.ctx, account, true)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"version": snapshot.version, "offline": snapshot.offline}
	if version == "" || version != snapshot.version {
		result["models"] = snapshot.models
	}
	return result, nil
}
