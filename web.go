package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const accountTimeout = 22 * time.Second

//go:embed install/uninstall.sh
var uninstaller string

//go:embed install/codex-install.sh
var codexInstaller string

//go:embed install/codex-install.ps1
var codexInstallerWindows string

//go:embed install/uninstall.ps1
var uninstallerWindows string

//go:embed install/relay-install.sh
var relayInstaller string

//go:embed install/relay-uninstall.sh
var relayUninstaller string

//go:embed install/relay-update.sh
var relayUpdater string

func serve(ctx context.Context, addr string, handler http.Handler, certificate *tls.Certificate, fail chan<- error) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if certificate != nil {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{*certificate}, MinVersion: tls.VersionTLS12})
	}
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: 8 * time.Second, IdleTimeout: 90 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	go func() {
		if e := srv.Serve(ln); e != nil && !errors.Is(e, http.ErrServerClosed) {
			fail <- e
		}
	}()
	return nil
}

type deviceInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type onlineDevice struct {
	deviceInfo
	owner   int64
	lease   string
	link    *socket
	clients map[string]*wireClient
}

// Keep the shared Agent reader free to consume other peers' frames and pongs.
type wireClient struct {
	*socket
	outgoing    chan string
	queuedBytes atomic.Int64
}

func (c *wireClient) enqueue(body string) bool {
	size := int64(len(body))
	if c.queuedBytes.Add(size) <= 2*wireLimit {
		select {
		case c.outgoing <- body:
			return true
		default:
		}
	}
	c.queuedBytes.Add(-size)
	return false
}

func (c *wireClient) forward(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case body := <-c.outgoing:
			err := c.send(packet{Kind: "box", Body: body})
			c.queuedBytes.Add(-int64(len(body)))
			if err != nil {
				c.close()
				return
			}
		}
	}
}

type hub struct {
	api                                *upstream
	mu                                 sync.Mutex
	devices                            map[string]*onlineDevice
	registrations                      [256]chan struct{}
	port                               int
	stun                               string
	registry                           *enrollmentRegistry
	agentConfig                        agentSettings
	installSite, installPin, downloads string
	publicCert                         []byte
}

func (h *hub) handler() http.Handler {
	mux := http.NewServeMux()
	updates := h.updateCommands()
	uninstalls := h.uninstallCommands()
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, 200, map[string]any{
			"localPort": h.port, "stun": h.stun, "agentUpdate": updates,
			"uninstallCommands": uninstalls, "deviceDirectoryVersion": 1,
		})
	})
	mux.HandleFunc("/api/account/", h.account)
	mux.HandleFunc("GET /api/devices", h.list)
	mux.HandleFunc("POST /api/devices/rename", h.changeDevice)
	mux.HandleFunc("POST /api/devices/remove", h.changeDevice)
	mux.HandleFunc("POST /api/device-keys", h.issueKey)
	mux.HandleFunc("POST /api/device-keys/status", h.enrollmentStatus)
	mux.HandleFunc("POST /api/device-keys/redeem", h.redeemKey)
	serveScript := func(path, script string) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, script)
		})
	}
	for file, script := range map[string]string{
		"install.sh": installer, "install.ps1": installerWindows,
		"uninstall.sh": uninstaller, "uninstall.ps1": uninstallerWindows,
	} {
		serveScript("/"+file, script)
		serveScript("/install/"+file, script)
	}
	serveScript("/update.sh", h.updateScript())
	serveScript("/update.ps1", h.updateScriptWindows())
	serveScript("/install/codex-install.sh", codexInstaller)
	serveScript("/install/codex-install.ps1", codexInstallerWindows)
	serveScript("/install/relay-install.sh", relayInstaller)
	serveScript("/install/relay-uninstall.sh", relayUninstaller)
	serveScript("/install/relay-update.sh", relayUpdater)
	mux.HandleFunc("GET /install/{file}", func(w http.ResponseWriter, r *http.Request) {
		file := r.PathValue("file")
		switch file {
		case "workbench.pem":
			if len(h.publicCert) == 0 {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-pem-file")
			w.Write(h.publicCert)
		case "release.json":
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(h.downloads, file))
		case runtimeArchive, runtimeCodeArchive, runtimeDepsArchive, "sha256.txt", "agent-darwin-arm64", "agent-darwin-amd64", "agent-linux-arm64", "agent-linux-amd64", "agent-windows-amd64.exe", "agent-windows-arm64.exe",
			"computer-darwin-amd64", "computer-darwin-arm64", "computer-windows-amd64.exe", "computer-windows-arm64.exe":
			http.ServeFile(w, r, filepath.Join(h.downloads, file))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("GET /wire", h.serveWire)
	static, _ := fs.Sub(assets, "public")
	mux.Handle("/", http.FileServer(http.FS(static)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		if r.URL.Path == "/" || r.URL.Path == "/install/sha256.txt" || strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	})
}
func (h *hub) account(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/account/")
	allowed := map[string]string{"login": "POST", "login/2fa": "POST", "refresh": "POST", "logout": "POST", "me": "GET"}
	if allowed[path] != r.Method {
		http.NotFound(w, r)
		return
	}
	var body any
	if r.Method == "POST" {
		var data map[string]string
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 24<<10)).Decode(&data); err != nil {
			jsonReply(w, 400, map[string]string{"error": "登录请求格式无效"})
			return
		}
		body = data
	}
	ctx, done := context.WithTimeout(r.Context(), accountTimeout)
	defer done()
	resp, err := h.api.request(ctx, "/api/v1/auth/"+path, bearer(r), body, nil)
	if err != nil {
		jsonReply(w, 502, map[string]string{"error": "无法连接 iAgent 登录服务"})
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, 1<<20))
}
func (h *hub) serveWire(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	s := wrap(c)
	defer s.close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	p, err := s.first(ctx)
	if err != nil {
		return
	}
	switch p.Kind {
	case "agent":
		err = h.agent(ctx, s, p)
	case "client":
		err = h.client(ctx, s, p)
	default:
		err = errors.New("无效的连接请求")
	}
	if err != nil && ctx.Err() == nil {
		s.send(packet{Kind: "error", Error: err.Error()})
	}
}
func (h *hub) agent(ctx context.Context, s *socket, p packet) error {
	if err := proveWireDevice(ctx, s, p.Device); err != nil {
		return err
	}
	if len(p.Name) > 180 || p.Owner < 0 || !p.Installation.validReport() {
		return errors.New("设备信息无效")
	}
	h.mu.Lock()
	h.registry.mu.Lock()
	record := h.registry.devices[p.Device]
	if record.Owner == 0 || p.Owner != record.Owner {
		h.registry.mu.Unlock()
		h.mu.Unlock()
		_ = s.send(packet{Kind: "revoked"})
		return errors.New("请先在工作台添加设备并执行安装命令")
	}
	record.Hostname = p.Name
	record.LastSeen = time.Now().UnixMilli()
	record.RemoteRevoke = p.RemoteRevoke
	record.Installation = p.Installation
	err := h.registry.saveDevice(p.Device, record)
	h.registry.mu.Unlock()
	if err != nil {
		h.mu.Unlock()
		return errors.New("设备状态保存失败")
	}
	if err := s.send(packet{Kind: "ready"}); err != nil {
		h.mu.Unlock()
		return err
	}
	d := &onlineDevice{deviceInfo: record.display(p.Device), owner: record.Owner, link: s, clients: map[string]*wireClient{}}
	old := h.devices[p.Device]
	h.devices[p.Device] = d
	h.mu.Unlock()
	if old != nil {
		old.link.close()
	}
	return h.serveAgentSession(ctx, s, d, func() {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
		record := h.registry.devices[d.ID]
		record.LastSeen = time.Now().UnixMilli()
		if err := h.registry.saveDevice(d.ID, record); err != nil {
			log.Print("无法保存设备最后在线时间")
		}
	})
}

func proveWireDevice(ctx context.Context, s *socket, device string) error {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	k, err := keysFor(private, device, "registration", true)
	if err != nil {
		return errors.New("无效设备")
	}
	challenge := randomID(32)
	if err := s.send(packet{Kind: "challenge", Pub: b64.EncodeToString(private.PublicKey().Bytes()), Body: b64.EncodeToString(k.seal([]byte(challenge)))}); err != nil {
		return err
	}
	answer, err := s.first(ctx)
	if err != nil || answer.Kind != "proof" || subtle.ConstantTimeCompare([]byte(challenge), []byte(answer.Body)) != 1 {
		return errors.New("设备身份校验失败")
	}
	return nil
}

func (h *hub) serveAgentSession(ctx context.Context, s *socket, d *onlineDevice, disconnected func()) error {
	go s.heartbeat(ctx)
	defer func() {
		h.mu.Lock()
		if h.devices[d.ID] == d {
			delete(h.devices, d.ID)
			if disconnected != nil {
				disconnected()
			}
		}
		clients := make([]*socket, 0, len(d.clients))
		for _, c := range d.clients {
			clients = append(clients, c.socket)
		}
		h.mu.Unlock()
		for _, c := range clients {
			c.close()
		}
	}()
	for {
		p, err := s.read(ctx)
		if err != nil {
			return nil
		}
		h.mu.Lock()
		c := d.clients[p.Peer]
		h.mu.Unlock()
		if c != nil {
			switch p.Kind {
			case "box":
				if !c.enqueue(p.Body) {
					c.close()
				}
			case "leave":
				c.close()
			}
		}
	}
}
func (h *hub) client(ctx context.Context, s *socket, p packet) error {
	user, err := h.api.who(ctx, p.Token)
	if err != nil {
		return errors.New("登录已失效，请重新登录")
	}
	return h.clientForOwner(ctx, s, p, user.ID, "")
}

var errWireLeaseChanged = errors.New("设备连接正在切换，请重试")

func (h *hub) clientForOwner(ctx context.Context, s *socket, p packet, owner int64, lease string) error {
	pub, err := b64.DecodeString(p.Pub)
	if err != nil || len(pub) != 32 {
		return errors.New("浏览器公钥无效")
	}
	peer := randomID(16)
	h.mu.Lock()
	d := h.devices[p.Device]
	if lease != "" && (d == nil || d.owner == owner && d.lease != lease) {
		h.mu.Unlock()
		return errWireLeaseChanged
	}
	if d == nil || d.owner != owner || d.lease != lease {
		h.mu.Unlock()
		return errors.New("设备未在线或不属于当前账号")
	}
	if len(d.clients) >= 64 {
		h.mu.Unlock()
		return errors.New("设备连接已达上限")
	}
	client := &wireClient{socket: s, outgoing: make(chan string, 32)}
	d.clients[peer] = client
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(d.clients, peer)
		h.mu.Unlock()
		_ = d.link.send(packet{Kind: "leave", Peer: peer})
	}()
	if err = d.link.send(packet{Kind: "join", Peer: peer, Pub: p.Pub}); err != nil {
		return errors.New("设备连接中断")
	}
	if err = s.send(packet{Kind: "ready"}); err != nil {
		return err
	}
	forwardCtx, stopForwarding := context.WithCancel(ctx)
	defer stopForwarding()
	go client.forward(forwardCtx)
	go s.heartbeat(forwardCtx)
	for {
		frame, e := s.read(ctx)
		if e != nil {
			return nil
		}
		if frame.Kind != "box" {
			return errors.New("无效会话帧")
		}
		if e = d.link.send(packet{Kind: "box", Peer: peer, Body: frame.Body}); e != nil {
			return errors.New("设备已离线")
		}
	}
}
