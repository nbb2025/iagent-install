package main

import (
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestModelRequestsStartInParallel(t *testing.T) {
	responses := map[string]string{
		"/api/v1/groups/available": `{"code":0,"data":[{"id":3,"status":"active","name":"Coding"}]}`,
		"/site-api/models":         `{"models":[{"id":"chat-model","group_id":3},{"id":"restricted","group_id":4}]}`,
		"/api/v1/groups/rates":     `{"code":0,"data":{"3":0.25}}`,
	}
	started := make(chan string, len(responses))
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.URL.Path
		select {
		case <-release:
			io.WriteString(w, responses[r.URL.Path])
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan struct{})
	var models []model
	var err error
	go func() {
		models, err = newUpstream(api.URL).models(ctx, "account", true)
		close(done)
	}()
	seen := map[string]bool{}
	for range responses {
		select {
		case path := <-started:
			seen[path] = true
		case <-ctx.Done():
			t.Fatalf("model requests waited for another response: %v", seen)
		}
	}
	close(release)
	<-done
	if err != nil || len(seen) != len(responses) || len(models) != 1 || models[0].ID != "chat-model" ||
		models[0].Rate == nil || *models[0].Rate != 0.25 || models[0].RateSource != "account" {
		t.Fatalf("parallel catalog = %+v, %v (requests %v)", models, err, seen)
	}
}

func TestUnavailableGroupsTakePrecedenceOverPublicCatalogFailure(t *testing.T) {
	for _, tc := range []struct {
		name, groupResponse string
		wantError           bool
	}{
		{"no permitted groups", `{"code":0,"data":[]}`, false},
		{"upstream rejected lookup", `{"code":1,"data":[]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/groups/available" {
					io.WriteString(w, tc.groupResponse)
					return
				}
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}))
			defer api.Close()
			models, err := newUpstream(api.URL).models(t.Context(), "account", true)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "iAgent 未接受此请求") {
					t.Fatalf("expected group error, got %v", err)
				}
			} else if err != nil || models == nil || len(models) != 0 {
				t.Fatalf("expected an empty catalog, got %#v, %v", models, err)
			}
		})
	}
}

func TestAccountCacheCoversReconnectWithoutExtendingPeerValidation(t *testing.T) {
	var hits atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/me" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		if hits.Add(1) > 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"code":0,"data":{"id":7}}`)
	}))
	defer api.Close()
	a := &agent{owner: 7, api: newUpstream(api.URL)}
	token := "account"
	first := &peer{a: a, ctx: t.Context()}
	if _, err := first.call(rpc{Op: "authorize", Token: token}, "relay"); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(token))
	a.api.whoMu.Lock()
	entry := a.api.whoCache[key]
	if entry.until.Sub(first.validated) != 2*time.Minute {
		a.api.whoMu.Unlock()
		t.Fatalf("unexpected account cache expiry: %v after validation", entry.until.Sub(first.validated))
	}
	entry.user.checked = entry.user.checked.Add(-time.Minute)
	entry.until = entry.until.Add(-time.Minute)
	a.api.whoCache[key] = entry
	a.api.whoMu.Unlock()

	reconnect := &peer{a: a, ctx: t.Context()}
	if _, err := reconnect.call(rpc{Op: "authorize", Token: token}, "relay"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || !reconnect.validated.Equal(entry.user.checked) {
		t.Fatalf("reconnect made %d requests and validated at %v", hits.Load(), reconnect.validated)
	}

	a.api.whoMu.Lock()
	entry.until = time.Now().Add(-time.Second)
	a.api.whoCache[key] = entry
	a.api.whoMu.Unlock()
	reconnect.validated = time.Now().Add(-whoCacheTTL)
	if err := reconnect.revalidate(); err == nil || hits.Load() != 2 {
		t.Fatalf("expired peer did not see upstream rejection: %v (requests %d)", err, hits.Load())
	}
	a.api.whoMu.Lock()
	_, cached := a.api.whoCache[key]
	a.api.whoMu.Unlock()
	if cached {
		t.Fatal("failed validation left the previous identity in cache")
	}
}
