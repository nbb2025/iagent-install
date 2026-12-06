package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type agentRelayAddress struct {
	ID        string `json:"id"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	PublicURL string `json:"public_url"`
	TLSPin    string `json:"tls_pin"`
}

type relayCandidate struct {
	id, address string
	rtt         time.Duration
	client      *http.Client
	cooling     bool
}

type relayCooldownState struct {
	failures int
	until    time.Time
}

const relayStableUptime = 15 * time.Second

func (r agentRelayAddress) candidate() (relayCandidate, error) {
	c := relayCandidate{id: r.ID}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if r.PublicURL != "" {
		public, err := url.Parse(r.PublicURL)
		if err != nil || public.Scheme != "https" || public.Hostname() == "" || strings.HasSuffix(public.Host, ":") || public.User != nil ||
			(public.Path != "" && public.Path != "/") || public.ForceQuery || public.RawQuery != "" || strings.Contains(r.PublicURL, "#") {
			return c, errors.New("invalid Relay public URL")
		}
		c.address = "wss://" + public.Host + "/wire"
	} else {
		ip := net.ParseIP(r.Host)
		value, ok := strings.CutPrefix(r.TLSPin, "sha256//")
		pin, err := base64.StdEncoding.Strict().DecodeString(value)
		if ip == nil || r.Port < 1 || r.Port > 65535 || !ok || err != nil || len(pin) != sha256.Size {
			return c, errors.New("invalid Relay address or TLS pin")
		}
		c.address = "wss://" + net.JoinHostPort(ip.String(), strconv.Itoa(r.Port)) + "/wire"
		tr.TLSClientConfig.InsecureSkipVerify = true
		tr.TLSClientConfig.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("Relay certificate missing")
			}
			leaf := state.PeerCertificates[0]
			digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
			now := time.Now()
			if subtle.ConstantTimeCompare(pin, digest[:]) != 1 || now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
				return errors.New("Relay certificate pin or validity mismatch")
			}
			return nil
		}
	}
	c.client = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return c, nil
}

func (c *relayCandidate) measure(ctx context.Context) bool {
	ctx, done := context.WithTimeout(ctx, 3*time.Second)
	defer done()
	start := time.Now()
	conn, resp, err := websocket.Dial(ctx, c.address, &websocket.DialOptions{HTTPClient: c.client, HTTPHeader: http.Header{"X-Iagent-Relay-Probe": {"1"}}})
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		return false
	}
	defer conn.CloseNow()
	conn.SetReadLimit(128)
	_, raw, err := conn.Read(ctx)
	var p packet
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Kind != "probe" {
		return false
	}
	c.rtt = time.Since(start)
	return true
}

func (a *agent) relayCandidates(ctx context.Context, previous string) ([]relayCandidate, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.web+controlCodingPath+"relays", nil)
	if err != nil {
		return nil, err
	}
	res, err := a.webClient.Do(req)
	if err != nil {
		return nil, err
	}
	var nodes []agentRelayAddress
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&nodes)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		return nil, errors.New("无法发现 Relay 节点")
	}

	var wg sync.WaitGroup
	probes := make(chan relayCandidate, len(nodes))
	pending := make(chan agentRelayAddress, len(nodes))
	for _, r := range nodes {
		pending <- r
	}
	close(pending)
	for range min(8, len(nodes)) {
		wg.Go(func() {
			for r := range pending {
				if ctx.Err() != nil {
					return
				}
				c, err := r.candidate()
				if err != nil {
					continue
				}
				if c.measure(ctx) {
					probes <- c
				} else {
					c.client.CloseIdleConnections()
				}
			}
		})
	}
	wg.Wait()
	close(probes)
	candidates := make([]relayCandidate, 0, len(probes))
	now := time.Now()
	a.mu.Lock()
	for c := range probes {
		c.cooling = a.relayCooldown[c.id].until.After(now)
		candidates = append(candidates, c)
	}
	a.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		x, y := candidates[i], candidates[j]
		if x.cooling != y.cooling {
			return !x.cooling
		}
		if (x.id == previous) != (y.id == previous) {
			return y.id == previous
		}
		if x.rtt == y.rtt {
			return x.id < y.id
		}
		return x.rtt < y.rtt
	})
	return candidates, nil
}

func (a *agent) recordRelayOutcome(id string, connected, ended time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !connected.IsZero() && ended.Sub(connected) >= relayStableUptime {
		delete(a.relayCooldown, id)
		return
	}
	if a.ctx.Err() != nil {
		return
	}
	if a.relayCooldown == nil {
		a.relayCooldown = make(map[string]relayCooldownState)
	}
	state := a.relayCooldown[id]
	state.failures++
	state.until = ended.Add((30 * time.Second) << min(state.failures-1, 2))
	a.relayCooldown[id] = state
}

func (a *agent) relayUplink(previous *string, port uplinkPort) error {
	ctx, done := context.WithTimeout(a.ctx, 8*time.Second)
	candidates, err := a.relayCandidates(ctx, *previous)
	done()
	if err != nil {
		return err
	}
	for _, c := range candidates {
		defer c.client.CloseIdleConnections()
	}
	var registrationErr error
	for _, c := range candidates {
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		var connected time.Time
		candidatePort := port
		if port.ready != nil {
			candidatePort.ready = func(string) { port.ready(c.id) }
		}
		err = a.uplinkTo(c.address, c.client, candidatePort, func() {
			connected = time.Now()
			*previous = c.id
		})
		a.recordRelayOutcome(c.id, connected, time.Now())
		if !connected.IsZero() {
			return err
		}
		if err != nil {
			registrationErr = fmt.Errorf("Relay %s: %w", c.id, err)
		}
	}
	if registrationErr != nil {
		return registrationErr
	}
	return errors.New("没有可连接的 Relay 节点")
}
