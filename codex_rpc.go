//go:build !pi_desktop_bridge

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

const (
	codexRequestTimeout = 15 * time.Second
	codexFrameLimit     = 32 << 20
)

type codexNativeError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *codexNativeError) Error() string { return fmt.Sprintf("Codex RPC %d: %s", e.Code, e.Message) }

type codexFrame struct {
	Version string            `json:"jsonrpc,omitempty"`
	ID      json.RawMessage   `json:"id,omitempty"`
	Method  string            `json:"method,omitempty"`
	Params  json.RawMessage   `json:"params,omitempty"`
	Result  json.RawMessage   `json:"result,omitempty"`
	Error   *codexNativeError `json:"error,omitempty"`
}

func codexJSON(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err) // All outbound native parameters are typed data.
	}
	return data
}

type codexNativeEvent struct {
	generation uint64
	rpc        *codexRPC
	local      uint64
	frame      codexFrame
}

type codexRPC struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   *websocket.Conn
	event  func(codexFrame)
	done   chan struct{}
	next   atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan codexFrame
}

func newCodexRPC(ctx context.Context, conn *websocket.Conn, event func(codexFrame)) *codexRPC {
	ctx, cancel := context.WithCancel(ctx)
	return &codexRPC{ctx: ctx, cancel: cancel, conn: conn, event: event, done: make(chan struct{}),
		pending: make(map[string]chan codexFrame)}
}

func (c *codexRPC) read() {
	defer close(c.done)
	defer c.close()
	for {
		kind, raw, err := c.conn.Read(c.ctx)
		if err != nil {
			return
		}
		var frame codexFrame
		if kind != websocket.MessageText || json.Unmarshal(raw, &frame) != nil {
			return
		}
		if frame.Method != "" {
			c.event(frame)
			continue
		}
		c.mu.Lock()
		waiter := c.pending[string(frame.ID)]
		delete(c.pending, string(frame.ID))
		c.mu.Unlock()
		if waiter != nil {
			waiter <- frame
		}
	}
}

func (c *codexRPC) close() {
	c.cancel()
	_ = c.conn.CloseNow()
}

func (c *codexRPC) write(ctx context.Context, frame codexFrame) error {
	frame.Version = "2.0"
	return c.conn.Write(ctx, websocket.MessageText, codexJSON(frame))
}

func (c *codexRPC) call(ctx context.Context, method string, params, result any) error {
	id := codexJSON("iagent-" + strconv.FormatUint(c.next.Add(1), 10))
	waiter := make(chan codexFrame, 1)
	c.mu.Lock()
	c.pending[string(id)] = waiter
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, string(id))
		c.mu.Unlock()
	}()
	if err := c.write(ctx, codexFrame{ID: id, Method: method, Params: codexJSON(params)}); err != nil {
		return err
	}
	var reply codexFrame
	select {
	case reply = <-waiter:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		// Prefer a reply already delivered by the reader before the socket closed.
		select {
		case reply = <-waiter:
		default:
			return c.ctx.Err()
		}
	}
	if reply.Error != nil {
		return reply.Error
	}
	if len(reply.Result) == 0 {
		return errors.New("Codex RPC response is missing a result")
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(reply.Result, result)
}

func (c *codexRPC) initialize(ctx context.Context, home string) error {
	params := map[string]any{
		"clientInfo":   map[string]string{"name": "iagent_browser", "title": "iAgent Browser", "version": companionVersion()},
		"capabilities": map[string]bool{"experimentalApi": true, "requiredHumanApproval": true, "requestAttestation": false},
	}
	var result struct{ CodexHome string }
	if err := c.call(ctx, "initialize", params, &result); err != nil {
		return err
	}
	actual, err := canonical(result.CodexHome)
	if err != nil || pathKey(actual) != pathKey(home) {
		return codexProblem("UNSUPPORTED", "The app server reported an unexpected Codex home")
	}
	return c.write(ctx, codexFrame{Method: "initialized"})
}

func (c *codexRPC) checkAuth(ctx context.Context) error {
	var result struct {
		Account            json.RawMessage
		RequiresOpenAIAuth *bool
	}
	if err := c.call(ctx, "account/read", map[string]bool{"refreshToken": false}, &result); err != nil {
		return err
	}
	if result.RequiresOpenAIAuth == nil {
		return codexProblem("UNSUPPORTED", "The app server did not report its authentication requirements")
	}
	if *result.RequiresOpenAIAuth && (len(result.Account) == 0 || string(result.Account) == "null") {
		return codexProblem("AUTH_REQUIRED", "Sign in with the installed Codex CLI first")
	}
	return nil
}

func codexUnixClient(path string, expectedPID int) *http.Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "unix", path)
		if err != nil {
			return nil, err
		}
		pid, err := codexPeerPID(conn.(*net.UnixConn))
		if err != nil || pid <= 0 || (expectedPID != 0 && expectedPID != pid) {
			_ = conn.Close()
			return nil, os.ErrPermission
		}
		return conn, nil
	}}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func dialCodexSocket(ctx context.Context, path string, pid int) (*websocket.Conn, error) {
	if err := codexSecurePath(path, false); err != nil {
		return nil, err
	}
	client := codexUnixClient(path, pid)
	defer client.CloseIdleConnections()
	conn, resp, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	conn.SetReadLimit(codexFrameLimit)
	return conn, nil
}

type codexChild struct {
	rpc        *codexRPC
	path       string
	pid        int
	generation uint64
	cancel     context.CancelFunc
	done       chan struct{}
}

type codexSupervisor struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	binary   string
	home     string
	isolated bool
	dir      string
	gate     chan struct{}
	localSeq atomic.Uint64

	mu      sync.Mutex
	current *codexChild
	writers map[string]uint64 // Zero identifies the workbench connection.
	events  []codexNativeEvent
	ready   chan struct{}
}

func startCodexSupervisor(ctx context.Context, binary, home string, auth bool) (*codexSupervisor, error) {
	return launchCodexSupervisor(ctx, binary, home, auth, false, make(chan struct{}, 1))
}

func launchCodexSupervisor(ctx context.Context, binary, home string, auth, isolated bool, gate chan struct{}) (*codexSupervisor, error) {
	dir, err := codexRuntimeDir()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &codexSupervisor{ctx: ctx, cancel: cancel, done: make(chan struct{}), binary: binary, home: home, isolated: isolated,
		dir: dir, gate: gate, ready: make(chan struct{}, 1), writers: make(map[string]uint64)}
	child, err := s.launch(1, auth)
	if err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s.current = child
	go s.watch(child, auth)
	return s, nil
}

func (s *codexSupervisor) close() {
	s.cancel()
	<-s.done
}

func codexProcessEnv(home string) []string {
	env := append([]string(nil), os.Environ()...)
	env = deleteCodexEnv(env, "CODEX_HOME", "CODEX_APP_SERVER_USE_LOCAL_DAEMON")
	return append(env, "CODEX_HOME="+home)
}

func deleteCodexEnv(env []string, names ...string) []string {
	result := env[:0]
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		keep := true
		for _, name := range names {
			if strings.EqualFold(key, name) {
				keep = false
				break
			}
		}
		if keep {
			result = append(result, item)
		}
	}
	return result
}

func (s *codexSupervisor) launch(generation uint64, auth bool) (*codexChild, error) {
	ctx, cancel := context.WithCancel(s.ctx)
	path := filepath.Join(s.dir, "native-"+strconv.FormatUint(generation, 10)+".sock")
	cmd := exec.CommandContext(ctx, s.binary, "app-server", "-c", "thread_unload_delay_secs=0", "--listen", "unix://"+path)
	cmd.Env, cmd.Dir = codexProcessEnv(s.home), s.dir
	if s.isolated {
		// Pin the database home and send loopback requests directly.
		cmd.Env = deleteCodexEnv(cmd.Env, "CODEX_SQLITE_HOME", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"OPENAI_API_KEY", "CODEX_API_KEY", "RUST_LOG")
		cmd.Env = append(cmd.Env, "CODEX_SQLITE_HOME="+s.home, "NO_PROXY=127.0.0.1,localhost")
	}
	configureCommand(cmd)
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 2 * time.Second
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, codexProblem("UNSUPPORTED", "The Codex app server could not start")
	}
	child := &codexChild{path: path, pid: cmd.Process.Pid, generation: generation, cancel: cancel, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(child.done)
	}()
	success := false
	defer func() {
		if !success {
			child.close()
			_ = os.Remove(path)
		}
	}()
	wait, stop := context.WithTimeout(ctx, codexRequestTimeout)
	defer stop()
	for {
		dial, stopDial := context.WithTimeout(wait, 300*time.Millisecond)
		conn, err := dialCodexSocket(dial, path, child.pid)
		stopDial()
		if err == nil {
			var c *codexRPC
			c = newCodexRPC(ctx, conn, func(frame codexFrame) {
				s.publish(codexNativeEvent{generation: generation, rpc: c, frame: frame})
			})
			child.rpc = c
			go c.read()
			break
		}
		select {
		case <-child.done:
			return nil, codexProblem("UNSUPPORTED", "The Codex app server exited during startup")
		case <-wait.Done():
			return nil, codexProblem("UNSUPPORTED", "The Codex app server did not open a private socket")
		case <-time.After(40 * time.Millisecond):
		}
	}
	if err := child.rpc.initialize(wait, s.home); err != nil {
		return nil, codexProblem("UNSUPPORTED", "The Codex app server initialization failed")
	}
	if auth {
		if err := child.rpc.checkAuth(wait); err != nil {
			return nil, err
		}
	}
	success = true
	return child, nil
}

func (c *codexChild) close() {
	c.cancel()
	if c.rpc != nil {
		c.rpc.close()
		<-c.rpc.done
	}
	<-c.done
}

func (s *codexSupervisor) watch(child *codexChild, auth bool) {
	defer close(s.done)
	defer os.RemoveAll(s.dir)
	for {
		select {
		case <-s.ctx.Done():
		case <-child.rpc.done:
		case <-child.done:
		}
		s.mu.Lock()
		s.current = nil
		clear(s.writers)
		s.mu.Unlock()
		child.close()
		_ = os.Remove(child.path)
		s.publish(codexNativeEvent{generation: child.generation, frame: codexFrame{Method: "$disconnected"}})
		delay := time.Second
		generation := child.generation + 1
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(delay):
			}
			next, err := s.launch(generation, auth)
			generation++
			if err == nil {
				child = next
				s.mu.Lock()
				s.current = child
				s.mu.Unlock()
				s.publish(codexNativeEvent{generation: child.generation, rpc: child.rpc, frame: codexFrame{Method: "$connected"}})
				break
			}
			delay = min(delay*2, 8*time.Second)
		}
	}
}

func (s *codexSupervisor) child() (*codexChild, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil || s.current.rpc.ctx.Err() != nil {
		return nil, codexProblem("ENGINE_UNAVAILABLE", "The local Codex app server is reconnecting")
	}
	return s.current, nil
}

func (s *codexSupervisor) publish(event codexNativeEvent) {
	s.mu.Lock()
	if len(s.events) == 4096 {
		clear(s.events)
		s.events = append(s.events[:0], codexNativeEvent{generation: event.generation, frame: codexFrame{Method: "$gap"}})
	}
	s.events = append(s.events, event)
	s.mu.Unlock()
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (s *codexSupervisor) takeEvents() []codexNativeEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := s.events
	s.events = nil
	return events
}

func (s *codexSupervisor) mutation(ctx context.Context) (func(), error) {
	return codexMutation(ctx, s.gate)
}

func codexMutation(ctx context.Context, gate chan struct{}) (func(), error) {
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return nil, err
		}
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *codexSupervisor) foreignWriter(chat string, requester uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, found := s.writers[chat]
	return found && owner != requester
}

func (s *codexSupervisor) setWriter(c *codexRPC, chat string, owner uint64, claim bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil || s.current.rpc != c {
		return
	}
	if existing, found := s.writers[chat]; !found || existing == owner {
		if claim {
			s.writers[chat] = owner
		} else {
			delete(s.writers, chat)
		}
	}
}

func (s *codexSupervisor) dropLocalWriter(owner uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for chat, writer := range s.writers {
		if writer == owner {
			delete(s.writers, chat)
		}
	}
}

type codexGateway struct {
	ctx        context.Context
	supervisor *codexSupervisor
	listeners  []*http.Server
	mu         sync.Mutex
	desktop    *codexDesktopLaunch
	status     func() codexCLIStatus
	stop       context.CancelFunc
}

type codexPeerPIDKey struct{}
type codexGatewaySocketKey struct{}

func (g *codexGateway) listen(path string, reuseStale bool) error {
	if _, err := os.Lstat(path); err == nil {
		if !reuseStale || codexSecurePath(path, false) != nil {
			return codexProblem("SOCKET_OCCUPIED", "The Codex socket path is occupied")
		}
		dial := net.Dialer{Timeout: 300 * time.Millisecond}
		conn, dialErr := dial.DialContext(g.ctx, "unix", path)
		if conn != nil {
			_ = conn.Close()
		}
		if !codexDeadSocket(dialErr) {
			return codexProblem("SOCKET_OCCUPIED", "The Codex socket path is occupied")
		}
		if info, statErr := os.Lstat(path); statErr != nil || info.Mode()&os.ModeSymlink != 0 {
			return codexProblem("SOCKET_OCCUPIED", "The Codex socket path is occupied")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := codexBindSocket(path)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: g, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return g.ctx },
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			pid, err := codexPeerPID(c.(*net.UnixConn))
			if err != nil || pid <= 0 {
				_ = c.Close()
				return ctx
			}
			ctx = context.WithValue(ctx, codexPeerPIDKey{}, pid)
			return context.WithValue(ctx, codexGatewaySocketKey{}, path)
		}}
	g.listeners = append(g.listeners, server)
	go func() {
		defer listener.Close()
		_ = server.Serve(listener)
	}()
	return nil
}

func (g *codexGateway) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closeDesktop()
	for _, server := range g.listeners {
		_ = server.Close()
	}
}

func (g *codexGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pid, _ := r.Context().Value(codexPeerPIDKey{}).(int)
	if pid <= 0 || r.Header.Get("Origin") != "" {
		http.Error(w, "same-user socket clients only", http.StatusForbidden)
		return
	}
	socket, _ := r.Context().Value(codexGatewaySocketKey{}).(string)
	switch {
	case r.URL.Path == "/_iagent/stop" && r.Method == http.MethodPost && g.stop != nil && filepath.Base(socket) == "remote.sock":
		jsonReply(w, http.StatusAccepted, codexCLIStatus{Type: "status", State: "stopping", DeviceKind: codexKind})
		_ = http.NewResponseController(w).Flush()
		g.stop()
	case g.ctx.Err() != nil:
		http.Error(w, "Codex device is stopping", http.StatusServiceUnavailable)
	case r.URL.Path == "/_iagent/status" && r.Method == http.MethodGet:
		jsonReply(w, http.StatusOK, g.status())
	case r.URL.Path == "/_iagent/desktop" && r.Method == http.MethodPost:
		status, err := g.launchDesktop(r.Context())
		if err != nil {
			jsonReply(w, http.StatusConflict, codexCLIStatus{Type: "error", Problem: codexCLIProblem(err)})
			return
		}
		jsonReply(w, http.StatusOK, status)
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		g.proxy(w, r, pid)
	default:
		http.NotFound(w, r)
	}
}

func codexLocalMutation(method string) bool {
	switch method {
	case "thread/read", "thread/list", "thread/loaded/list", "thread/turns/list", "thread/items/list", "thread/items/read",
		"thread/queue/list", "thread/settings/read", "thread/goal/get", "thread/memory/read", "thread/attachment/list",
		"thread/attachmentOwner/list", "thread/backgroundTerminals/list", "thread/timeline/list", "thread/guardianReview",
		"thread/search", "thread/searchOccurrences", "thread/search/stream", "thread/search/stream/cancel":
		return false
	}
	return strings.HasPrefix(method, "thread/") || strings.HasPrefix(method, "turn/") || method == "review/start"
}

type codexProxyRequest struct {
	method string
	chat   string
	model  string
	unlock func()
	timer  *time.Timer
}

func (g *codexGateway) proxy(w http.ResponseWriter, r *http.Request, pid int) {
	child, err := g.supervisor.child()
	if err != nil {
		http.Error(w, "Codex app server reconnecting", http.StatusServiceUnavailable)
		return
	}
	upstreamCtx, stopDial := context.WithTimeout(r.Context(), 3*time.Second)
	upstream, err := dialCodexSocket(upstreamCtx, child.path, child.pid)
	stopDial()
	if err != nil {
		http.Error(w, "Codex app server reconnecting", http.StatusServiceUnavailable)
		return
	}
	defer upstream.CloseNow()
	w.Header().Set("x-codex-websocket-max-unfragmented-message-bytes", strconv.Itoa(codexFrameLimit))
	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer client.CloseNow()
	client.SetReadLimit(codexFrameLimit)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	local := g.supervisor.localSeq.Add(1)
	socket, _ := r.Context().Value(codexGatewaySocketKey{}).(string)
	pending := make(map[string]codexProxyRequest)
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stop()
		for {
			kind, raw, err := upstream.Read(ctx)
			if err != nil {
				return
			}
			var f codexFrame
			if kind != websocket.MessageText || json.Unmarshal(raw, &f) != nil {
				return
			}
			if f.Method == "" {
				mu.Lock()
				request := pending[string(f.ID)]
				delete(pending, string(f.ID))
				mu.Unlock()
				if f.Error == nil {
					g.recordLocalReply(child, local, request, f.Result)
					if request.method == "initialize" {
						g.observeDesktop(pid, socket)
					}
				}
				if request.timer != nil {
					request.timer.Stop()
					request.unlock()
				}
			} else {
				g.supervisor.publish(codexNativeEvent{generation: child.generation, local: local, frame: f})
			}
			deliver, cancel := context.WithTimeout(ctx, codexRequestTimeout)
			err = client.Write(deliver, kind, raw)
			cancel()
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		stop()
		_ = upstream.CloseNow()
		<-done
		g.supervisor.dropLocalWriter(local)
		for _, request := range pending {
			if request.timer != nil {
				request.timer.Stop()
				request.unlock()
			}
		}
	}()
	for {
		kind, raw, err := client.Read(ctx)
		if err != nil {
			return
		}
		var f codexFrame
		if kind != websocket.MessageText || json.Unmarshal(raw, &f) != nil {
			return
		}
		if f.Method == "initialize" || codexLocalMutation(f.Method) {
			if len(f.ID) == 0 || string(f.ID) == "null" {
				return
			}
			key := string(f.ID)
			request := codexProxyRequest{method: f.Method}
			if f.Method != "initialize" {
				request.unlock, err = g.supervisor.mutation(ctx)
				if err != nil {
					return
				}
				var params struct {
					ThreadID, Model   string
					CollaborationMode struct{ Settings struct{ Model string } }
				}
				_ = json.Unmarshal(f.Params, &params)
				request.chat = params.ThreadID
				request.model = firstNonEmpty(params.Model, params.CollaborationMode.Settings.Model)
				if f.Method != "thread/fork" && f.Method != "thread/unsubscribe" && g.supervisor.foreignWriter(request.chat, local) {
					request.unlock()
					problem := codexFrame{Version: "2.0", ID: f.ID, Error: &codexNativeError{Code: -32600,
						Message: "thread " + request.chat + " already has an active writer"}}
					deliver, cancel := context.WithTimeout(ctx, codexRequestTimeout)
					err := client.Write(deliver, kind, codexJSON(problem))
					cancel()
					if err != nil {
						return
					}
					continue
				}
				request.timer = time.AfterFunc(codexRequestTimeout, stop)
			}
			mu.Lock()
			if _, exists := pending[key]; exists {
				mu.Unlock()
				if request.timer != nil {
					request.timer.Stop()
					request.unlock()
				}
				return
			}
			pending[key] = request
			mu.Unlock()
		}
		deliver, cancel := context.WithTimeout(ctx, codexRequestTimeout)
		err = upstream.Write(deliver, kind, raw)
		cancel()
		if err != nil {
			return
		}
	}
}

func (g *codexGateway) recordLocalReply(child *codexChild, local uint64, request codexProxyRequest, result json.RawMessage) {
	chat := request.chat
	c := child.rpc
	publish := func(method string, params any) {
		g.supervisor.publish(codexNativeEvent{generation: child.generation, local: local,
			frame: codexFrame{Method: method, Params: codexJSON(params)}})
	}
	switch request.method {
	case "thread/start", "thread/fork", "thread/resume":
		var created struct {
			Thread struct{ ID, Cwd, Model string }
			Model  string
		}
		if json.Unmarshal(result, &created) == nil && codexID(created.Thread.ID) {
			g.supervisor.setWriter(c, created.Thread.ID, local, true)
			created.Thread.Model = firstNonEmpty(created.Model, created.Thread.Model)
			if created.Thread.Model != "" {
				publish("$thread/model", created)
			}
		}
	case "turn/start", "turn/steer", "thread/queue/add", "thread/queue/start", "thread/shellCommand", "review/start":
		if codexID(chat) {
			g.supervisor.setWriter(c, chat, local, true)
		}
		if request.method == "turn/start" {
			var started struct {
				Turn  codexTurn
				Model string
			}
			if json.Unmarshal(result, &started) == nil && codexID(started.Turn.ID) {
				publish("$turn/model", map[string]any{"threadId": chat, "turn": started.Turn, "model": firstNonEmpty(started.Model, request.model)})
			}
		}
	case "thread/unsubscribe", "thread/delete", "thread/archive":
		g.supervisor.setWriter(c, chat, local, false)
	}
}
