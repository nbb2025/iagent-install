package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/gofrs/flock"
)

const (
	controlCodingPath      = "/site-api/coding/"
	relayHeartbeatInterval = 15 * time.Second
	relayHeartbeatRetry    = 2 * time.Second
	relayControlGrace      = 65 * time.Second
)

type relayNode struct {
	control, version, bridge, token string
	client                          *http.Client
	hub                             *hub
}

func relayVersion() string {
	if agentVersion != "" {
		return agentVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "(devel)" && info.Main.Version != "" {
			return info.Main.Version
		}
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return s.Value[:12]
			}
		}
	}
	return "dev"
}

func relayCertificate(dir string) (tls.Certificate, string, error) {
	path := filepath.Join(dir, "relay.pem")
	var key *ecdsa.PrivateKey
	raw, err := os.ReadFile(path)
	if err == nil {
		pair, e := tls.X509KeyPair(raw, raw)
		if e != nil {
			return tls.Certificate{}, "", e
		}
		key, _ = pair.PrivateKey.(*ecdsa.PrivateKey)
		if key == nil || key.Curve != elliptic.P256() {
			return tls.Certificate{}, "", errors.New("invalid Relay P-256 key")
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if time.Until(leaf.NotAfter) > 30*24*time.Hour {
			return pair, relayCertificatePin(leaf), nil
		}
		// Renew the certificate with the same key so existing pins remain valid.
	} else if !os.IsNotExist(err) {
		return tls.Certificate{}, "", err
	} else {
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, "", err
		}
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now()
	template := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "iAgent Relay"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(10, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	encodedKey, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	bundle := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encodedKey})...)
	if err := savePrivateFile(path, bundle); err != nil {
		return tls.Certificate{}, "", err
	}
	pair, err := tls.X509KeyPair(bundle, bundle)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return pair, relayCertificatePin(leaf), nil
}

func relayCertificatePin(leaf *x509.Certificate) string {
	digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return "sha256//" + base64.StdEncoding.EncodeToString(digest[:])
}

func relayBridgeToken(token string) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte("iagent-relay/v1/bridge"))
	return b64.EncodeToString(m.Sum(nil))
}

func probeRelayWire(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx, done := context.WithTimeout(r.Context(), 3*time.Second)
	defer done()
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"kind":"probe"}`))
	// Complete the close handshake when the measuring side closes the socket.
	_, _, _ = c.Read(ctx)
}

func (n *relayNode) serveWire(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Iagent-Relay-Probe") == "1" {
		probeRelayWire(w, r)
		return
	}
	bridged := subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(n.bridge)) == 1
	if r.Header.Get("Origin") != "" {
		http.Error(w, "Relay requires a server connection", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	s := wrap(conn)
	conn.SetReadLimit(8 << 10)
	defer s.close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p, err := s.first(ctx)
	if err != nil {
		return
	}
	switch {
	case p.Kind == "agent" && !bridged:
		err = n.registerAgent(ctx, s, p)
	case p.Kind == "client" && bridged && p.Owner > 0 && p.Lease != "":
		conn.SetReadLimit(largeWireLimit)
		err = n.hub.clientForOwner(ctx, s, p, p.Owner, p.Lease)
	default:
		err = errors.New("无效的 Relay 连接")
	}
	if err != nil && ctx.Err() == nil {
		reply := packet{Kind: "error", Error: err.Error()}
		if errors.Is(err, errWireLeaseChanged) {
			reply.Code = "lease_changed"
		}
		_ = s.send(reply)
	}
}

func (n *relayNode) post(ctx context.Context, path, token string, input, reply any) (int, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return 0, err
	}
	ctx, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.control+controlCodingPath+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(reply)
	return resp.StatusCode, err
}

func (n *relayNode) redeemDevice(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Device string `json:"device"`
		Proof  string `json:"proof"`
		Owner  int64  `json:"owner"`
		Key    string `json:"key"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&input) != nil {
		jsonReply(w, 400, map[string]string{"error": "设备信息无效"})
		return
	}
	input.Key = bearer(r)
	if !strings.HasPrefix(input.Key, "iac_") || len(input.Key) != 80 {
		jsonReply(w, 403, map[string]string{"error": "安装密钥已失效"})
		return
	}
	var reply json.RawMessage
	status, err := n.post(r.Context(), "relay-verify", n.token, input, &reply)
	if err != nil {
		jsonReply(w, 502, map[string]string{"error": "Relay 未能验证设备绑定"})
		return
	}
	jsonReply(w, status, reply)
}

func (n *relayNode) registerAgent(ctx context.Context, s *socket, p packet) error {
	if err := proveWireDevice(ctx, s, p.Device); err != nil {
		return err
	}
	if p.Owner <= 0 || p.Name == "" || utf8.RuneCountInString(p.Name) > 180 || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 || !p.Installation.validReport() {
		return errors.New("设备信息无效")
	}
	var reply struct {
		Lease   string
		Revoked bool
	}
	// Serialize registration for a device locally. A later registration can
	// otherwise return first and be replaced by an older session on this node.
	unlock, err := n.hub.registrationLock(ctx, p.Device)
	if err != nil {
		return err
	}
	defer unlock()
	status, err := n.post(ctx, "relay-verify", n.token, map[string]any{
		"device": p.Device, "owner": p.Owner, "name": p.Name, "installation": p.Installation, "remoteRevoke": p.RemoteRevoke,
	}, &reply)
	if err == nil && status == http.StatusForbidden && reply.Revoked {
		_ = s.send(packet{Kind: "revoked"})
		return nil
	}
	if err != nil || status != http.StatusOK || reply.Lease == "" {
		return errors.New("Relay 未能验证设备绑定")
	}
	s.conn.SetReadLimit(largeWireLimit)
	if err := s.send(packet{Kind: "ready"}); err != nil {
		return err
	}
	d := &onlineDevice{deviceInfo: deviceInfo{ID: p.Device, Name: p.Name}, owner: p.Owner, lease: reply.Lease, link: s, clients: map[string]*wireClient{}}
	n.hub.mu.Lock()
	old := n.hub.devices[d.ID]
	n.hub.devices[d.ID] = d
	n.hub.mu.Unlock()
	unlock()
	if old != nil {
		old.link.close()
	}
	return n.hub.serveAgentSession(ctx, s, d, nil)
}

func (h *hub) registrationLock(ctx context.Context, device string) (func(), error) {
	// A fixed set of stripes bounds memory for unregistered device IDs.
	hash := sha256.Sum256([]byte(device))
	h.mu.Lock()
	if h.registrations[hash[0]] == nil {
		h.registrations[hash[0]] = make(chan struct{}, 1)
	}
	guard := h.registrations[hash[0]]
	h.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case guard <- struct{}{}:
	}
	held := true
	return func() {
		if held {
			<-guard
			held = false
		}
	}, nil
}

func (n *relayNode) heartbeat(ctx context.Context) (bool, error) {
	connections := map[string]*onlineDevice{}
	leases := map[string]string{}
	total := 0
	n.hub.mu.Lock()
	for id, d := range n.hub.devices {
		connections[id], leases[id] = d, d.lease
		total += len(d.clients)
	}
	n.hub.mu.Unlock()
	var reply struct {
		Enabled    bool
		Revoked    []string
		Disconnect []string
	}
	status, err := n.post(ctx, "relay-heartbeat", n.token, map[string]any{
		"version": n.version, "active_clients": total, "devices": leases,
	}, &reply)
	if status == http.StatusUnauthorized {
		n.disconnectAll()
		return false, errors.New("Relay credentials revoked")
	}
	if err != nil || status != http.StatusOK {
		return false, errors.New("Relay heartbeat failed")
	}
	for _, id := range reply.Revoked {
		if d := connections[id]; d != nil {
			go func() {
				defer d.link.close()
				_ = d.link.send(packet{Kind: "revoked"})
			}()
		}
	}
	for _, id := range reply.Disconnect {
		if d := connections[id]; d != nil {
			d.link.close()
		}
	}
	if !reply.Enabled {
		for _, d := range connections {
			d.link.close()
		}
	}
	return true, nil
}

func (n *relayNode) disconnectAll() {
	n.hub.mu.Lock()
	list := make([]*socket, 0, len(n.hub.devices))
	for _, d := range n.hub.devices {
		list = append(list, d.link)
	}
	n.hub.mu.Unlock()
	for _, s := range list {
		s.close()
	}
}

func (n *relayNode) runHeartbeats(ctx context.Context) {
	last := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		started := time.Now()
		delay := relayHeartbeatInterval
		if ok, err := n.heartbeat(ctx); ok {
			last = time.Now()
		} else if ctx.Err() == nil {
			log.Print(err)
			delay = relayHeartbeatRetry
			if time.Since(last) >= relayControlGrace {
				n.disconnectAll()
			}
		}
		timer.Reset(max(delay-time.Since(started), relayHeartbeatRetry))
	}
}

func runRelayCLI(args []string) error {
	flags := flag.NewFlagSet("relay", flag.ContinueOnError)
	control := flags.String("control", officialOrigin, "control-plane origin")
	data := flags.String("data", "/var/lib/iagent-relay", "persistent Relay state")
	listen := flags.String("listen", ":17881", "Relay TLS address")
	enroll := flags.Bool("enroll", false, "redeem an installation key from stdin")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected Relay arguments")
	}
	site, err := workbenchOrigin(*control)
	if err != nil {
		return err
	}
	_, strPort, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(strPort)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid Relay port")
	}
	if err := os.MkdirAll(*data, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(*data, "relay.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("Relay already running in this directory")
	}
	defer lock.Unlock()
	pair, pin, err := relayCertificate(*data)
	if err != nil {
		return err
	}
	tokenPath := filepath.Join(*data, "relay.token")
	token, err := os.ReadFile(tokenPath)
	if os.IsNotExist(err) && *enroll {
		token = []byte(randomID(32))
		err = savePrivateFile(tokenPath, token)
	}
	if err != nil {
		return err
	}
	raw, err := b64.Strict().DecodeString(string(token))
	if err != nil || len(raw) != 32 {
		return errors.New("invalid Relay credential")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client, err := workbenchClient("")
	if err != nil {
		return err
	}
	n := &relayNode{control: site, version: relayVersion(), token: string(token), bridge: relayBridgeToken(string(token)), client: client,
		hub: &hub{devices: map[string]*onlineDevice{}}}
	mux := http.NewServeMux()
	fail := make(chan error, 1)
	idPath := filepath.Join(*data, "relay.id")
	if *enroll {
		mux.HandleFunc("GET /wire", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Iagent-Relay-Probe") != "1" {
				http.NotFound(w, r)
				return
			}
			probeRelayWire(w, r)
		})
		if err = serve(ctx, *listen, mux, &pair, fail); err != nil {
			return err
		}
		return n.enroll(ctx, idPath, port, pin)
	}
	if _, err := os.Stat(idPath); err != nil {
		return err
	}
	mux.HandleFunc("GET /wire", n.serveWire)
	mux.HandleFunc("POST /api/device-keys/redeem", n.redeemDevice)
	if err := serve(ctx, *listen, mux, &pair, fail); err != nil {
		return err
	}
	go n.runHeartbeats(ctx)
	log.Printf("Relay listening on %s", *listen)
	select {
	case <-ctx.Done():
		return nil
	case err := <-fail:
		return err
	}
}

func (n *relayNode) enroll(ctx context.Context, idPath string, port int, pin string) error {
	key := strings.TrimSpace(os.Getenv("IAGENT_RELAY_KEY"))
	if key == "" {
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 128))
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(raw))
	}
	if !strings.HasPrefix(key, "iar_") || len(key) != 47 {
		return errors.New("invalid Relay installation key")
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	var reply struct {
		ID    string `json:"relay_id"`
		Token string `json:"node_token"`
		Error string `json:"error"`
	}
	status, err := n.post(ctx, "relay-redeem", key, map[string]any{
		"port": port, "tls_pin": pin, "hostname": hostname, "version": n.version, "node_token": n.token,
	}, &reply)
	if err != nil {
		return err
	}
	if status != http.StatusCreated && status != http.StatusOK || reply.ID == "" || reply.Token != n.token {
		return fmt.Errorf("Relay enrollment failed (HTTP %d): %s", status, reply.Error)
	}
	return savePrivateFile(idPath, []byte(reply.ID))
}
