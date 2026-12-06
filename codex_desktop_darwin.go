//go:build !pi_desktop_bridge

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const codexDesktopBundleID = "com.openai.codex"

type codexDesktopLaunch struct {
	bundle, path, listenerPath string
	socket                     os.FileInfo
	server                     *http.Server
	armed                      bool
	initialized                chan struct{}
}

func findCodexDesktop(ctx context.Context) (bundle, binary string, err error) {
	applications := []string{"/Applications/Codex.app", "/Applications/ChatGPT.app"}
	if user, err := os.UserHomeDir(); err == nil {
		applications = append(applications, filepath.Join(user, "Applications", "Codex.app"), filepath.Join(user, "Applications", "ChatGPT.app"))
	}
	result, _ := exec.CommandContext(ctx, "/usr/bin/mdfind", `kMDItemCFBundleIdentifier == "com.openai.codex"`).Output()
	applications = append(applications, strings.Split(strings.TrimSpace(string(result)), "\n")...)
	checked := make(map[string]bool)
	for _, candidate := range applications {
		if !filepath.IsAbs(candidate) {
			continue
		}
		path, err := canonical(candidate)
		if err != nil || checked[path] || !strings.HasSuffix(path, ".app") {
			continue
		}
		checked[path] = true
		// This is OpenAI's Developer ID team and the official desktop bundle ID.
		req := `=identifier "com.openai.codex" and anchor apple generic and certificate leaf[subject.OU] = "2DC432GLL2"`
		if err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "-R", req, path).Run(); err != nil {
			continue
		}
		for _, executable := range []string{"codex", "bin/codex", "codex-cli/bin/codex", "codex-cli/CodexCLI.app/Contents/MacOS/codex"} {
			bin, err := filepath.EvalSymlinks(filepath.Join(path, "Contents", "Resources", executable))
			if err != nil || !inside(path, bin) {
				continue
			}
			info, err := os.Stat(bin)
			if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
				return path, bin, nil
			}
		}
	}
	return "", "", codexProblem("UNSUPPORTED", "A signed official Codex Desktop bundle with a bundled CLI was not found")
}

func codexDesktopRunning(ctx context.Context) (bool, error) {
	const query = `ObjC.import('AppKit'); $.NSRunningApplication.runningApplicationsWithBundleIdentifier("com.openai.codex").count;`
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", query).Output()
	if err != nil {
		return false, codexProblem("DESKTOP_PROBE_FAILED", "Could not determine if Codex Desktop is already running")
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false, codexProblem("DESKTOP_PROBE_FAILED", "Could not determine if Codex Desktop is already running")
	}
	return count > 0, nil
}

func (g *codexGateway) launchDesktop(ctx context.Context) (codexCLIStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	alreadyRunning, err := codexDesktopRunning(ctx)
	if err != nil {
		return codexCLIStatus{}, err
	}
	if alreadyRunning {
		return codexCLIStatus{}, codexProblem("DESKTOP_ALREADY_RUNNING", "Quit Codex Desktop before using the experimental launcher")
	}
	bundle, binary, err := findCodexDesktop(ctx)
	if err != nil {
		return codexCLIStatus{}, err
	}

	g.mu.Lock()
	if g.desktop != nil && g.desktop.initialized != nil {
		g.mu.Unlock()
		return codexCLIStatus{}, codexProblem("BUSY", "A Codex Desktop launch is already pending")
	}
	launch, err := g.prepareDesktop(bundle)
	g.mu.Unlock()
	if err != nil {
		return codexCLIStatus{}, err
	}
	success := false
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.desktop != launch {
			return
		}
		if !success {
			g.closeDesktop()
		} else {
			launch.initialized, launch.armed = nil, false
		}
	}()

	probe, stopProbe := context.WithTimeout(ctx, 8*time.Second)
	cmd := exec.CommandContext(probe, binary, "app-server", "daemon", "version")
	cmd.Env, cmd.Dir = codexProcessEnv(g.supervisor.home), g.supervisor.dir
	raw, err := cmd.Output()
	stopProbe()
	var versions struct{ Status, AppServerVersion, SocketPath string }
	if err != nil || json.Unmarshal(raw, &versions) != nil || versions.Status != "running" || versions.AppServerVersion == "" ||
		pathKey(versions.SocketPath) != pathKey(launch.path) {
		return codexCLIStatus{}, codexProblem("DESKTOP_PROBE_FAILED", "The bundled Codex CLI could not verify the gateway daemon")
	}
	if running, err := codexDesktopRunning(ctx); err != nil || running {
		if err != nil {
			return codexCLIStatus{}, err
		}
		return codexCLIStatus{}, codexProblem("DESKTOP_ALREADY_RUNNING", "Codex Desktop started before the experimental launcher could open it")
	}
	g.mu.Lock()
	launch.armed = true
	initialized := launch.initialized
	g.mu.Unlock()
	cmd = exec.CommandContext(ctx, "/usr/bin/open", "--env", "CODEX_APP_SERVER_USE_LOCAL_DAEMON=1",
		"--env", "CODEX_HOME="+g.supervisor.home, "-a", bundle)
	if err := cmd.Run(); err != nil {
		return codexCLIStatus{}, codexProblem("DESKTOP_PROBE_FAILED", "macOS could not open Codex Desktop")
	}
	select {
	case <-initialized:
		success = true
		status := g.status()
		status.State, status.Experimental = "desktop_connected", true
		return status, nil
	case <-ctx.Done():
		return codexCLIStatus{}, codexProblem("DESKTOP_DID_NOT_CONNECT", "Codex Desktop did not initialize through the gateway")
	case <-g.ctx.Done():
		return codexCLIStatus{}, codexProblem("ENGINE_UNAVAILABLE", "The Codex device stopped during Desktop startup")
	}
}

// Caller holds g.mu.
func (g *codexGateway) prepareDesktop(bundle string) (*codexDesktopLaunch, error) {
	dir := filepath.Join(g.supervisor.home, "app-server-control")
	if err := codexPrivateDir(dir); err != nil {
		return nil, codexProblem("SOCKET_OCCUPIED", "The canonical Codex socket directory is unavailable")
	}
	path := filepath.Join(dir, "app-server-control.sock")
	if g.desktop != nil {
		info, err := os.Lstat(path)
		if err == nil && os.SameFile(info, g.desktop.socket) {
			g.desktop.bundle, g.desktop.initialized = bundle, make(chan struct{}, 1)
			return g.desktop, nil
		}
		return nil, codexProblem("SOCKET_OCCUPIED", "The canonical Codex socket changed")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil, codexProblem("SOCKET_OCCUPIED", "The canonical Codex socket is occupied")
	}
	socket := path
	if len(path) >= 100 {
		socket = filepath.Join(g.supervisor.dir, "desktop.sock")
	}
	if err := g.listen(socket, false); err != nil {
		return nil, codexProblem("SOCKET_OCCUPIED", "The canonical Codex socket could not be published")
	}
	server := g.listeners[len(g.listeners)-1]
	g.listeners = g.listeners[:len(g.listeners)-1]
	if socket != path {
		if err := os.Symlink(socket, path); err != nil {
			_ = server.Close()
			return nil, codexProblem("SOCKET_OCCUPIED", "The canonical Codex socket is occupied")
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		_ = server.Close()
		return nil, err
	}
	g.desktop = &codexDesktopLaunch{bundle: bundle, path: path, listenerPath: socket, socket: info,
		server: server, initialized: make(chan struct{}, 1)}
	return g.desktop, nil
}

// Caller holds g.mu.
func (g *codexGateway) closeDesktop() {
	launch := g.desktop
	if launch == nil {
		return
	}
	g.desktop = nil
	if info, err := os.Lstat(launch.path); err == nil && os.SameFile(info, launch.socket) {
		_ = os.Remove(launch.path)
	}
	_ = launch.server.Close()
}

func (g *codexGateway) observeDesktop(pid int, socket string) {
	g.mu.Lock()
	launch := g.desktop
	if launch == nil || !launch.armed || launch.initialized == nil || launch.listenerPath != socket {
		g.mu.Unlock()
		return
	}
	bundle, initialized := launch.bundle, launch.initialized
	g.mu.Unlock()

	ctx, cancel := context.WithTimeout(g.ctx, 2*time.Second)
	defer cancel()
	for i := 0; pid > 1 && i < 5; i++ {
		cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "comm=")
		raw, err := cmd.Output()
		if err != nil {
			return
		}
		executable, err := filepath.EvalSymlinks(strings.TrimSpace(string(raw)))
		if err == nil && filepath.IsAbs(executable) && inside(bundle, executable) {
			select {
			case initialized <- struct{}{}:
			default:
			}
			return
		}
		info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return
		}
		pid = int(info.Eproc.Ppid)
	}
}
