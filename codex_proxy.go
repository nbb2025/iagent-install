//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const codexResponsesLimit = 8*4*((codexMediaLimit+2)/3) + (32 << 20)

type codexRequestModel struct {
	id      string
	present bool
}

func (m *codexRequestModel) UnmarshalJSON(data []byte) error {
	if m.present {
		return errors.New("duplicate Responses model")
	}
	m.present = true
	return json.Unmarshal(data, &m.id)
}

type codexRouteBinding struct {
	owner, group int64
	token, model string
}

type codexResponseRoute struct {
	id, secret string
	binding    codexRouteBinding // Protected by codexResponsesProxy.mu.
}

type codexResponsesProxy struct {
	base   string
	api    *upstream
	server *http.Server
	done   chan struct{}

	mu     sync.RWMutex
	routes map[string]*codexResponseRoute
}

func startCodexResponsesProxy(ctx context.Context, api *upstream) (*codexResponsesProxy, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &codexResponsesProxy{base: "http://" + listener.Addr().String(), api: api,
		done: make(chan struct{}), routes: make(map[string]*codexResponseRoute)}
	p.server = &http.Server{
		Handler: p, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() {
		defer close(p.done)
		_ = p.server.Serve(listener)
	}()
	return p, nil
}

func (p *codexResponsesProxy) close() {
	_ = p.server.Close()
	<-p.done
}

func (p *codexResponsesProxy) bind(route *codexResponseRoute, binding codexRouteBinding) *codexResponseRoute {
	p.mu.Lock()
	defer p.mu.Unlock()
	if route == nil {
		route = &codexResponseRoute{id: randomID(18), secret: randomID(32)}
		p.routes[route.id] = route
	}
	route.binding = binding
	return route
}

func (p *codexResponsesProxy) remove(route *codexResponseRoute) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.routes, route.id)
}

func (p *codexResponsesProxy) provider(route *codexResponseRoute) map[string]any {
	return map[string]any{
		"name": "iAgent", "base_url": p.base + "/r/" + route.id + "/v1", "wire_api": "responses",
		"supports_websockets": false, "http_headers": map[string]string{"Authorization": "Bearer " + route.secret},
	}
}

func codexResponsesError(w http.ResponseWriter, status int, message string) {
	jsonReply(w, status, map[string]any{"error": map[string]string{"message": message, "type": "iagent_proxy_error"}})
}

func (p *codexResponsesProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	path, prefix := strings.CutPrefix(r.URL.Path, "/r/")
	id, suffix := strings.CutSuffix(path, "/v1/responses")
	if !prefix || !suffix || strings.Contains(id, "/") {
		codexResponsesError(w, http.StatusNotFound, "Unknown Codex Responses route")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		codexResponsesError(w, http.StatusMethodNotAllowed, "Use POST for Codex Responses")
		return
	}
	p.mu.RLock()
	route := p.routes[id]
	auth := r.Header.Values("Authorization")
	if route == nil || len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+route.secret)) != 1 {
		p.mu.RUnlock()
		codexResponsesError(w, http.StatusUnauthorized, "Invalid Codex route credentials")
		return
	}
	binding := route.binding
	p.mu.RUnlock()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, codexResponsesLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			codexResponsesError(w, http.StatusRequestEntityTooLarge, "Codex Responses request is too large")
		} else {
			codexResponsesError(w, http.StatusBadRequest, "Could not read the Codex Responses request")
		}
		return
	}
	var payload struct{ Model codexRequestModel }
	if json.Unmarshal(body, &payload) != nil || payload.Model.id == "" {
		codexResponsesError(w, http.StatusBadRequest, "The Codex Responses request must specify a model")
		return
	}
	if payload.Model.id != binding.model {
		codexResponsesError(w, http.StatusForbidden, "The model does not match the selected iAgent model")
		return
	}
	ctx := r.Context()
	grant, err := p.api.chatKeyGrant(ctx, binding.token, binding.owner, binding.group)
	if err != nil {
		codexResponsesError(w, http.StatusBadGateway, "Could not obtain an iAgent chat key for this group")
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.api.base+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		codexResponsesError(w, http.StatusBadGateway, "Could not create the iAgent Responses request")
		return
	}
	req.Header.Set("Authorization", "Bearer "+grant.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := p.api.client.Do(req)
	if err != nil {
		codexResponsesError(w, http.StatusBadGateway, "Could not connect to the iAgent Responses service")
		return
	}
	defer resp.Body.Close()

	status := resp.StatusCode
	if status < 200 || status >= 300 {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			invalidateWorkspaceKey(&p.api.keyFlights, binding.owner, binding.group, grant.CacheVersion)
		}
		if status < 400 {
			status = http.StatusBadGateway
		}
		// Error bodies and headers can contain credentials reflected by a gateway.
		codexResponsesError(w, status, "The iAgent Responses service rejected the request")
		return
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType != "text/event-stream" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	streamCodexResponses(w, resp.Body, route.secret, binding.token, grant.Key)
}

func streamCodexResponses(w http.ResponseWriter, upstream io.Reader, secrets ...string) {
	var patterns []string
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		quoted, _ := json.Marshal(secret)
		for _, pattern := range []string{secret, string(quoted[1 : len(quoted)-1])} {
			if !slices.Contains(patterns, pattern) {
				patterns = append(patterns, pattern)
			}
		}
	}
	slices.SortFunc(patterns, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, len(patterns)*2)
	for _, pattern := range patterns {
		pairs = append(pairs, pattern, "[REDACTED]")
	}
	redact := strings.NewReplacer(pairs...)
	controller := http.NewResponseController(w)
	if controller.Flush() != nil {
		return
	}
	var tail string
	buf := make([]byte, 32<<10)
	for {
		n, err := upstream.Read(buf)
		data := redact.Replace(tail + string(buf[:n]))
		end := len(data)
		if err == nil {
			// Keep only a possible partial credential across reads. All
			// other bytes can be flushed immediately, including partial SSE events.
			for _, pattern := range patterns {
				start := max(0, len(data)-len(pattern)+1)
				for start < end {
					offset := strings.IndexByte(data[start:end], pattern[0])
					if offset < 0 {
						break
					}
					start += offset
					if strings.HasPrefix(pattern, data[start:]) {
						end = start
						break
					}
					start++
				}
			}
		}
		tail = data[end:]
		if end != 0 {
			if _, writeErr := io.WriteString(w, data[:end]); writeErr != nil || controller.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
