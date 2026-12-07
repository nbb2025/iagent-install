//go:build !pi_desktop_bridge

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/gofrs/flock"
)

type codexCLIStatus struct {
	Type          string         `json:"type"`
	State         string         `json:"state,omitempty"`
	DeviceID      string         `json:"deviceId,omitempty"`
	Owner         int64          `json:"ownerId,omitempty"`
	DeviceKind    string         `json:"deviceKind,omitempty"`
	EngineVersion string         `json:"engineVersion,omitempty"`
	Relay         string         `json:"relay,omitempty"`
	Data          string         `json:"dataDir,omitempty"`
	Socket        string         `json:"socket,omitempty"`
	Remote        string         `json:"remote,omitempty"`
	Experimental  bool           `json:"experimental,omitempty"`
	Problem       *engineProblem `json:"error,omitempty"`
}

type codexStatusOutput struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *codexStatusOutput) emit(status codexCLIStatus) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = json.NewEncoder(o.w).Encode(status)
}

func codexCLIProblem(err error) *engineProblem {
	if problem, ok := engineError(err).(*engineProblem); ok {
		return problem
	}
	return codexProblem("ENGINE_UNAVAILABLE", "The Codex device could not complete the request")
}

func runCodexCLI(args []string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	out := &codexStatusOutput{w: os.Stdout}
	if err := codexCLI(ctx, args, os.Stdin, out); err != nil {
		problem := codexCLIProblem(err)
		out.emit(codexCLIStatus{Type: "error", DeviceKind: codexKind, Problem: problem})
		return problem
	}
	return nil
}

func codexDefaultData() (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(config, "iAgent Codex"), nil
}

func codexHome() (string, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(user, ".codex")
	}
	path, err := resolveDataDir(home)
	if err != nil {
		return "", err
	}
	return path, nil
}

func codexDataDir(data, home string) (string, error) {
	dir, err := resolveDataDir(data)
	if err != nil {
		return "", codexProblem("INVALID_ARGUMENT", "Invalid Codex device directory")
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	protected := []string{home, filepath.Join(config, "iAgent Browser"), filepath.Join(config, "PI Desktop"),
		filepath.Join(config, "PI-Desktop"), filepath.Join(config, "PI-Desktop Remote")}
	for _, path := range protected {
		if resolved, err := resolveDataDir(path); err == nil && deviceDirsOverlap(dir, resolved) {
			return "", codexProblem("FORBIDDEN", "Use a dedicated Codex device directory outside Agent, PI-Desktop, and Codex home")
		}
	}
	if deviceDirHasKind(dir, desktopKind) {
		return "", codexProblem("FORBIDDEN", "The directory belongs to a PI-Desktop device")
	}
	for parent := filepath.Dir(dir); parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
		if meta, err := readDeviceMetadata(parent); err == nil && (meta["owner"] != "" || meta["deviceKind"] != "") {
			return "", codexProblem("FORBIDDEN", "The Codex device directory is inside another device directory")
		}
		if _, err := os.Lstat(filepath.Join(parent, "device.key")); err == nil {
			return "", codexProblem("FORBIDDEN", "The Codex device directory is inside another device directory")
		}
	}
	return dir, nil
}

func openCodexStore(dir string, create bool) (*store, error) {
	check := func(meta map[string]string) error {
		if meta["deviceKind"] == codexKind {
			return nil
		}
		if !create {
			return codexProblem("NOT_ENROLLED", "Enroll this Codex device first")
		}
		if len(meta) != 0 {
			return codexProblem("FORBIDDEN", "The data directory already belongs to another device")
		}
		names, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range names {
			if entry.Name() != "device.lock" {
				return codexProblem("FORBIDDEN", "Use an empty directory for a new Codex device")
			}
		}
		return nil
	}
	meta, err := readDeviceMetadata(dir)
	if err != nil {
		return nil, err
	}
	if err := check(meta); err != nil {
		return nil, err
	}
	if err := codexPrivateDir(dir); err != nil {
		return nil, err
	}
	// Write the kind before generating a new identity, while still under the lock.
	s, err := openDeviceStore(dir, func(meta map[string]string) error {
		if err := check(meta); err != nil {
			return err
		}
		if meta["deviceKind"] == codexKind {
			return nil
		}
		if err := savePrivateFile(filepath.Join(dir, "device.json"), codexJSON(map[string]string{"deviceKind": codexKind})); err != nil {
			return err
		}
		meta["deviceKind"] = codexKind
		return nil
	})
	if errors.Is(err, errDeviceStoreBusy) {
		return nil, codexProblem("BUSY", "Another process holds the Codex device lock")
	}
	return s, err
}

var codexVersionPattern = regexp.MustCompile(`^codex-cli ([0-9]+)\.([0-9]+)\.([0-9]+)$`)

func resolveCodexBinary() (string, error) {
	basename := "codex"
	if runtime.GOOS == "windows" {
		basename += ".exe"
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	user, _ := os.UserHomeDir()
	if user != "" {
		dirs = append(dirs, filepath.Join(user, ".local", "bin"),
			filepath.Join(user, ".codex", "packages", "standalone", "current", "bin"), filepath.Join(user, ".cargo", "bin"))
	}
	if runtime.GOOS == "windows" {
		for _, root := range []string{os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")} {
			if filepath.IsAbs(root) {
				dirs = append(dirs, filepath.Join(root, "Programs", "Codex"), filepath.Join(root, "OpenAI", "Codex"),
					filepath.Join(root, "Microsoft", "WinGet", "Links"), filepath.Join(root, "npm", "node_modules", "@openai", "codex", "bin"))
			}
		}
	} else {
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin")
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			continue
		}
		// Look through absolute PATH entries ourselves so cwd-relative PATH
		// entries or wrapper shell aliases never become service executables.
		if !codexTrustedExecutableDir(dir) {
			continue
		}
		bin, err := filepath.EvalSymlinks(filepath.Join(dir, basename))
		if err != nil || !filepath.IsAbs(bin) || !codexTrustedExecutableDir(filepath.Dir(bin)) {
			continue
		}
		info, err := os.Stat(bin)
		if err == nil && info.Mode().IsRegular() && codexTrustedOwner(info) && (runtime.GOOS == "windows" || (info.Mode().Perm()&0111 != 0 && info.Mode().Perm()&0022 == 0)) {
			return bin, nil
		}
	}
	return "", codexProblem("CODEX_NOT_FOUND", "The Codex CLI was not found on a trusted absolute PATH")
}

func codexTrustedExecutableDir(dir string) bool {
	path, err := canonical(dir)
	if err != nil {
		return false
	}
	for {
		info, err := os.Stat(path)
		if err != nil || !codexTrustedOwner(info) {
			return false
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return true
		}
		path = parent
	}
}

func installedCodex(ctx context.Context, home string) (binary, version string, err error) {
	binary, err = resolveCodexBinary()
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, binary, "--version")
	probe.Dir, probe.Env = filepath.Dir(binary), codexProcessEnv(home)
	data, err := probe.Output()
	match := codexVersionPattern.FindStringSubmatch(strings.TrimSpace(string(data)))
	if err != nil || len(match) != 4 {
		return "", "", codexProblem("UNSUPPORTED", "The Codex CLI did not report a supported version")
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	if major == 0 && minor < 174 {
		return "", "", codexProblem("UNSUPPORTED", "Codex CLI 0.174.0 or newer is required")
	}
	return binary, strings.Join(match[1:], "."), nil
}

func codexCLI(ctx context.Context, args []string, input io.Reader, out *codexStatusOutput) error {
	const usage = "Usage: iagent-browser codex enroll | run | stop | desktop | status"
	if len(args) == 0 {
		return codexProblem("INVALID_ARGUMENT", usage)
	}
	mode := args[0]
	switch mode {
	case "enroll", "run", "stop", "desktop", "status":
	default:
		return codexProblem("INVALID_ARGUMENT", usage)
	}
	if mode == "desktop" && runtime.GOOS != "darwin" {
		return codexProblem("UNSUPPORTED", "The official Desktop launcher requires macOS")
	}
	defaultDir, err := codexDefaultData()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("codex "+mode, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	data := flags.String("data", defaultDir, "")
	var workspace, origin *string
	var keyStdin *bool
	if mode == "enroll" {
		workspace = flags.String("workspace", "", "")
		origin = flags.String("server", officialOrigin, "")
		keyStdin = flags.Bool("key-stdin", false, "")
	}
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return codexProblem("INVALID_ARGUMENT", "Invalid Codex command flags")
	}
	home, err := codexHome()
	if err != nil {
		return err
	}
	dir, err := codexDataDir(*data, home)
	if err != nil {
		return err
	}
	if mode == "stop" {
		if err := stopCodexDevice(ctx, dir); err != nil {
			return err
		}
		out.emit(codexCLIStatus{Type: "status", State: "stopped", DeviceKind: codexKind, Data: dir})
		return nil
	}
	if mode == "desktop" || mode == "status" {
		if status, err := codexServiceRequest(ctx, dir, mode, 0); err == nil {
			if status.Problem != nil {
				return status.Problem
			}
			out.emit(status)
			return nil
		}
		if mode == "desktop" {
			return codexProblem("NOT_RUNNING", "Start the Codex device with iagent-browser codex run")
		}
	}
	binary, version, err := installedCodex(ctx, home)
	if err != nil {
		return err
	}
	if mode == "status" {
		meta, err := readDeviceMetadata(dir)
		if err != nil {
			return err
		}
		status := codexCLIStatus{Type: "status", State: "unenrolled", DeviceKind: codexKind, Data: dir, EngineVersion: version}
		if meta["deviceKind"] == codexKind && meta["owner"] != "" {
			binding, err := readLocalBinding(dir)
			if err != nil {
				return err
			}
			status.State, status.DeviceID, status.Owner = "stopped", binding.device(), binding.owner
		}
		out.emit(status)
		return nil
	}
	if _, err := canonical(home); err != nil {
		return codexProblem("AUTH_REQUIRED", "Sign in with the installed Codex CLI first")
	}
	if mode == "enroll" {
		if !*keyStdin {
			return codexProblem("INVALID_ARGUMENT", "Codex enrollment requires --key-stdin")
		}
		return codexEnroll(ctx, dir, home, binary, version, *origin, *workspace, input, out)
	}
	return runCodexDevice(ctx, dir, home, binary, version, out)
}

func codexEnroll(ctx context.Context, dir, home, binary, version, site, workspace string, input io.Reader, out *codexStatusOutput) error {
	site, err := bridgeOrigin(site)
	if err != nil {
		return codexProblem("INVALID_ARGUMENT", "Invalid Codex control plane origin")
	}
	var grant codexWorkspace
	if workspace != "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		if workspace == "~" || strings.HasPrefix(workspace, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(workspace, `~\`)) {
			workspace = filepath.Join(userHome, workspace[1:])
		}
		absolute, err := filepath.Abs(workspace)
		if err != nil {
			return err
		}
		grant, err = validateCodexRoot(absolute, dir, home, userHome)
		if err != nil {
			return err
		}
	}
	s, err := openCodexStore(dir, true)
	if err != nil {
		return err
	}
	defer s.lock.Close()
	if previous := s.get("codexServer"); previous != "" && previous != site {
		return codexProblem("CONFLICT", "This device directory is already bound to another control plane")
	}
	key, err := readCodingKey(input)
	if err != nil {
		return codexProblem("INVALID_ARGUMENT", "Pass the Codex device key on stdin")
	}
	supervisor, err := startCodexSupervisor(ctx, binary, home, true)
	if err != nil {
		return err
	}
	supervisor.close()
	client, err := workbenchClient("")
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	owner := s.deviceOwner()
	result, status, err := redeemDeviceKey(ctx, client, s.identity, owner, site, key, true)
	if err != nil {
		return codexProblem("ENGINE_UNAVAILABLE", "The control plane could not complete Codex enrollment")
	}
	switch {
	case status == http.StatusConflict:
		return codexProblem("CONFLICT", "The control plane refused to rebind this device")
	case status == http.StatusUnauthorized || status == http.StatusForbidden || (owner != 0 && owner != result.Owner):
		return codexProblem("FORBIDDEN", "The control plane refused the Codex device key")
	case status != http.StatusOK || result.Owner <= 0:
		return codexProblem("INVALID_ARGUMENT", "The control plane did not enroll the Codex device")
	}
	api, err := bridgeOrigin(firstNonEmpty(result.Settings.API, site))
	if err != nil {
		return codexProblem("ENGINE_UNAVAILABLE", "The control plane returned an invalid account origin")
	}
	paths := codexWorkspaceGrants(s)
	if grant.project.Path != "" {
		paths = addCodexGrant(paths, grant.project.Path)
	}
	if err := s.putAll(map[string]string{"owner": strconv.FormatInt(result.Owner, 10), "deviceKind": codexKind,
		"codexServer": site, "codexAPI": api, "codexSTUN": result.Settings.STUN, codexWorkspaceGrantsKey: string(codexJSON(paths))}); err != nil {
		return err
	}
	out.emit(codexCLIStatus{Type: "enrolled", State: "stopped", DeviceID: s.deviceID(), Owner: result.Owner,
		DeviceKind: codexKind, Data: dir, EngineVersion: version})
	return nil
}

type codexServiceHTTPError struct {
	code int
	pid  int
}

func (e *codexServiceHTTPError) Error() string {
	return "Codex gateway returned HTTP " + strconv.Itoa(e.code)
}

func codexServiceRequest(ctx context.Context, dir, mode string, expectedPID int) (codexCLIStatus, error) {
	var status codexCLIStatus
	raw, err := os.ReadFile(filepath.Join(dir, "gateway.json"))
	if err != nil {
		return status, err
	}
	var gateway struct{ Socket string }
	if json.Unmarshal(raw, &gateway) != nil || !filepath.IsAbs(gateway.Socket) || filepath.Base(gateway.Socket) != "remote.sock" {
		return status, errors.New("invalid Codex gateway record")
	}
	if err := codexSecurePath(gateway.Socket, false); err != nil {
		return status, err
	}
	client := codexUnixClient(gateway.Socket, expectedPID)
	defer client.CloseIdleConnections()
	method, timeout := http.MethodGet, 2*time.Second
	if mode == "desktop" {
		method, timeout = http.MethodPost, 40*time.Second
	} else if mode == "stop" {
		method = http.MethodPost
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/_iagent/"+mode, nil)
	if err != nil {
		return status, err
	}
	var peer atomic.Int64
	if mode == "stop" {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			pid, _ := codexPeerPID(info.Conn.(*net.UnixConn))
			peer.Store(int64(pid))
		}}))
	}
	res, err := client.Do(req)
	if err != nil {
		return status, err
	}
	defer res.Body.Close()
	if mode == "stop" && res.StatusCode != http.StatusAccepted && res.StatusCode != http.StatusOK {
		return status, &codexServiceHTTPError{code: res.StatusCode, pid: int(peer.Load())}
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 32<<10)).Decode(&status)
	return status, err
}

func stopCodexDevice(ctx context.Context, dir string) error {
	meta, err := readDeviceMetadata(dir)
	if err != nil || len(meta) == 0 {
		return err
	}
	if meta["deviceKind"] != codexKind {
		return codexProblem("FORBIDDEN", "The directory does not belong to a Codex device")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	lock := flock.New(filepath.Join(dir, "device.lock"))
	defer lock.Close()
	for {
		free, err := lock.TryLock()
		if err != nil || free {
			return err
		}
		status, err := codexServiceRequest(ctx, dir, "stop", 0)
		if errors.Is(err, os.ErrNotExist) || codexDeadSocket(err) {
			// The daemon may be creating or removing the socket while holding the lock.
			select {
			case <-ctx.Done():
				return codexProblem("BUSY", "Timed out waiting for the Codex device to stop")
			case <-time.After(75 * time.Millisecond):
				continue
			}
		}
		var httpErr *codexServiceHTTPError
		if errors.As(err, &httpErr) && (httpErr.code == http.StatusNotFound || httpErr.code == http.StatusMethodNotAllowed || httpErr.code == http.StatusNotImplemented) {
			if err := stopLegacyCodexDevice(ctx, dir, httpErr.pid); err != nil && !errors.Is(err, os.ErrProcessDone) {
				return err
			}
		} else if status.Problem != nil {
			return status.Problem
		}
		break
	}
	if free, err := lock.TryLockContext(ctx, 75*time.Millisecond); !free || err != nil {
		return codexProblem("BUSY", "Timed out waiting for the Codex device to stop")
	}
	return nil
}

func stopLegacyCodexDevice(ctx context.Context, dir string, pid int) error {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return codexProblem("UNSUPPORTED", "This Codex daemon does not support the private stop endpoint")
	}
	refused := codexProblem("FORBIDDEN", "The socket peer could not be verified as the Codex daemon for this device")
	if pid <= 1 || pid == os.Getpid() {
		return refused
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer process.Release()
	args, err := codexLegacyProcessArgs(pid)
	if err != nil || len(args) < 3 || args[1] != "codex" || args[2] != "run" {
		return refused
	}
	flags := flag.NewFlagSet("codex run", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	data := flags.String("data", "", "")
	if err := flags.Parse(args[3:]); err != nil || flags.NArg() != 0 {
		return refused
	}
	if flags.NFlag() == 0 {
		// Without a flag, the default can depend on the old process's environment.
		status, err := codexServiceRequest(ctx, dir, "status", pid)
		if err != nil || status.Type != "status" || status.DeviceKind != codexKind || !filepath.IsAbs(status.Data) {
			return refused
		}
		*data = status.Data
	} else if !filepath.IsAbs(*data) {
		cwd, err := codexLegacyProcessCwd(ctx, pid)
		if err != nil || !filepath.IsAbs(cwd) {
			return refused
		}
		*data = filepath.Join(cwd, *data)
	}
	actual, err := resolveDataDir(*data)
	if err != nil || !inside(actual, dir) || !inside(dir, actual) {
		return refused
	}
	return process.Signal(syscall.SIGTERM)
}

func runCodexDevice(parent context.Context, dir, home, binary, version string, out *codexStatusOutput) error {
	storage, err := openCodexStore(dir, false)
	if err != nil {
		return err
	}
	defer storage.lock.Close()
	owner := storage.deviceOwner()
	if owner <= 0 || storage.get("codexServer") == "" {
		return codexProblem("NOT_ENROLLED", "Enroll this Codex device first")
	}
	site, err := bridgeOrigin(storage.get("codexServer"))
	if err != nil {
		return err
	}
	apiOrigin, err := bridgeOrigin(firstNonEmpty(storage.get("codexAPI"), site))
	if err != nil {
		return err
	}
	workspaces, err := newCodexWorkspaces(storage, home)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	supervisor, err := startCodexSupervisor(ctx, binary, home, true)
	if err != nil {
		return err
	}
	defer supervisor.close()
	client, err := workbenchClient("")
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	api := newUpstream(apiOrigin)
	defer api.client.CloseIdleConnections()

	push := newCodingPushClient(site, client, storage.identity, owner)
	backend, err := newCodexBackend(ctx, supervisor, storage, workspaces, site, version, push, api)
	if err != nil {
		return err
	}
	pushDone := make(chan struct{})
	go func() {
		defer close(pushDone)
		push.run(ctx)
	}()
	defer func() {
		cancel()
		<-backend.done
		<-pushDone
	}()

	host, _ := os.Hostname()
	host = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, host)
	name := "Codex"
	if chars := []rune(host); len(chars) > 0 {
		name += " · " + string(chars[:min(150, len(chars))])
	}
	a := &agent{ctx: ctx, id: storage.deviceID(), name: name, owner: owner, store: storage, engine: codexKind, api: api,
		web: site, webClient: client, multiRelay: true, stun: firstNonEmpty(storage.get("codexSTUN"), "stun:stun.cloudflare.com:3478"), peers: make(map[string]*peer)}

	socketPath := filepath.Join(dir, "remote.sock")
	if len(socketPath) >= 100 {
		socketPath = filepath.Join(supervisor.dir, "remote.sock")
	}
	status := codexCLIStatus{Type: "status", State: "connecting", DeviceID: a.id, Owner: owner, DeviceKind: codexKind,
		EngineVersion: version, Data: dir, Socket: socketPath, Remote: "unix://" + socketPath}
	var statusMu sync.Mutex
	update := func(state, relay string) {
		statusMu.Lock()
		defer statusMu.Unlock()
		status.State, status.Relay = state, relay
		out.emit(status)
	}
	gateway := &codexGateway{ctx: ctx, supervisor: supervisor, stop: cancel, status: func() codexCLIStatus {
		statusMu.Lock()
		defer statusMu.Unlock()
		result := status
		if _, err := supervisor.child(); err != nil {
			result.State = "engine_reconnecting"
		}
		return result
	}}
	if err := gateway.listen(socketPath, true); err != nil {
		return err
	}
	defer gateway.close()
	record := filepath.Join(dir, "gateway.json")
	if err := savePrivateFile(record, codexJSON(map[string]string{"socket": socketPath})); err != nil {
		return err
	}
	defer os.Remove(record)
	update("connecting", "")
	a.runUplinkWith(uplinkPort{peer: backend,
		ready:        func(relay string) { update("ready", relay) },
		reconnecting: func() { update("reconnecting", "") },
		revoked: func() {
			update("revoked", "")
			cancel()
		},
	})
	a.revokePeers()
	a.peerWorkers.Wait()
	update("stopped", "")
	return nil
}
