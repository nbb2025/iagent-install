package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gofrs/flock"
)

// OS locks cover every local account and installation directory. Unix reserves
// loopback sockets. Windows uses the global kernel object namespace.
var agentInstanceAddress = "127.0.0.1:17891"
var agentSetupAddress = "127.0.0.1:17892"

var errAgentRunning = errors.New("本机已有 iAgent Agent 在运行")
var localAgentClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       time.Second,
}

type instanceStatus struct {
	PID        int    `json:"pid"`
	Device     string `json:"device"`
	Executable string `json:"executable"`
	Runtime    string `json:"runtime"`
	Online     bool   `json:"online"`
}

type agentControl struct {
	token  string
	status instanceStatus
	stop   context.CancelFunc
}

func (a *agent) controlRequest(w http.ResponseWriter, r *http.Request) {
	c := a.control
	if c == nil || r.Header.Get("Origin") != "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+c.token)) != 1 {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.URL.Path == "/_iagent/instance" && r.Method == http.MethodGet:
		status := c.status
		a.mu.Lock()
		status.Online = a.link != nil
		a.mu.Unlock()
		jsonReply(w, 200, status)
	case r.URL.Path == "/_iagent/stop" && r.Method == http.MethodPost:
		w.WriteHeader(http.StatusNoContent)
		_ = http.NewResponseController(w).Flush()
		c.stop()
	default:
		http.NotFound(w, r)
	}
}

func instanceTokenPath(data string) string {
	return filepath.Join(data, "agent-control")
}

func instanceRequest(ctx context.Context, port int, token, method, path string) (*http.Response, error) {
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	req, err := http.NewRequestWithContext(ctx, method, "http://"+address+path, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return localAgentClient.Do(req)
}

func runningInstance(ctx context.Context, data string, binding *localBinding) (*agentControl, error) {
	free, err := lockAvailable(agentInstanceAddress)
	if err != nil {
		return nil, err
	}
	if binding != nil {
		raw, readErr := os.ReadFile(instanceTokenPath(data))
		if readErr == nil && len(raw) == 43 {
			token := string(raw)
			result, requestErr := instanceRequest(ctx, binding.settings.Port, token, http.MethodGet, "/_iagent/instance")
			if requestErr == nil {
				defer result.Body.Close()
				var status instanceStatus
				if result.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(result.Body, 16<<10)).Decode(&status) == nil &&
					status.PID > 1 && status.Device == binding.device() &&
					filepath.IsAbs(status.Executable) && filepath.IsAbs(status.Runtime) {
					return &agentControl{token: token, status: status}, nil
				}
			}
		}
	}
	if free {
		return nil, nil
	}
	return nil, fmt.Errorf("%w，无法从当前配置确认实例。请使用原系统账号和安装位置", errAgentRunning)
}

func lockAvailable(address string) (bool, error) {
	lock, err := acquireAgentLock(address)
	if err == nil {
		_ = lock.Close()
		return true, nil
	}
	if isLockInUse(err) {
		return false, nil
	}
	return false, err
}

// waitFor returns the condition's error or the context deadline.
func waitFor(ctx context.Context, ready func() (bool, error)) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := ready()
		if ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func lockInstallation(ctx context.Context) (io.Closer, error) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	var lock io.Closer
	err := waitFor(ctx, func() (bool, error) {
		var err error
		lock, err = acquireAgentLock(agentSetupAddress)
		if isLockInUse(err) {
			return false, nil
		}
		return err == nil, err
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("另一项 Agent 安装或启动仍在进行，请稍后重试")
	}
	return lock, err
}

func dataUnlocked(data string) (bool, error) {
	if _, err := os.Stat(data); os.IsNotExist(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	lock := flock.New(filepath.Join(data, "device.lock"))
	free, err := lock.TryLock()
	if free {
		err = lock.Unlock()
	}
	return free, err
}

func runAgent(ctx context.Context, cancel context.CancelFunc, fail chan error, data, web, name, entry, projectBase string, port int, api *upstream, stun string) error {
	machine, err := acquireAgentLock(agentInstanceAddress)
	if isLockInUse(err) {
		return errAgentRunning
	}
	if err != nil {
		return err
	}
	defer machine.Close()

	s, err := openStore(data)
	if err != nil {
		return err
	}
	defer s.lock.Unlock()
	binding, err := bindingFromMetadata(s.identity, s.meta)
	if err != nil {
		return err
	}
	if binding == nil {
		return errors.New("请登录工作台，点击「添加设备」并执行安装命令")
	}
	saved := binding.settings
	origins := map[string]bool{web: true}
	if saved.Web != "" {
		web, port, stun = saved.Web, saved.Port, saved.STUN
		api = newUpstream(saved.API)
		origins = map[string]bool{web: true}
		for _, origin := range saved.Origins {
			origins[origin] = true
		}
	}
	webClient, err := workbenchClient(saved.Certificate)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	entry, err = filepath.Abs(entry)
	if err != nil {
		return err
	}
	a := &agent{
		ctx: ctx, store: s, api: api, webClient: webClient, multiRelay: saved.MultiRelay, id: binding.device(), name: name,
		web: web, connectURL: web, stun: stun, origins: origins, owner: binding.owner, peers: map[string]*peer{},
		proposals: make(map[string]*proposal), terminals: make(map[string]*workTerminal),
	}
	a.engine = "pi"
	if filepath.Base(entry) == "paseo.mjs" {
		a.engine = "paseo"
	}
	a.projects, err = newWorkspaces(ctx, s.dir, projectBase, a.broadcast)
	if err != nil {
		return err
	}
	computer := ""
	if a.engine == "paseo" {
		computer = computerBinaryPath(executable, entry, os.Getenv(installNodeEnvKey) == "")
	}
	a.pi, err = startPi(ctx, entry, s.dir, api.base, a.web, computer, a.changed, a.setSessionRun, a.delta, a.timing, a.tool)
	if err != nil {
		cancel()
		return err
	}
	if a.engine == "paseo" {
		go a.forwardEngineEvents(a.pi.events)
	}
	defer func() {
		cancel()
		_ = a.pi.in.Close()
		a.closeTerminals()
		<-a.pi.done
	}()
	a.control = &agentControl{
		token:  randomID(32),
		status: instanceStatus{PID: os.Getpid(), Device: a.id, Executable: executable, Runtime: entry},
		stop:   cancel,
	}
	tokenPath := instanceTokenPath(s.dir)
	if err := savePrivateFile(tokenPath, []byte(a.control.token)); err != nil {
		return err
	}
	defer os.Remove(tokenPath)
	local := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := serve(ctx, local, http.HandlerFunc(a.local), nil, fail); err != nil {
		return err
	}
	go a.runUplink()
	log.Printf("本机 Agent %s 正在运行", a.name)
	sessionPath := s.path
	if a.engine == "paseo" {
		sessionPath = filepath.Join(s.dir, "paseo", "pi", "sessions")
	}
	log.Printf("iAgent 本地会话目录 %s", sessionPath)
	select {
	case <-ctx.Done():
		return nil
	case err := <-fail:
		return err
	case <-a.pi.done:
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("本机 iAgent 进程已退出")
	}
}
