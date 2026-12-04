package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type installRelease struct {
	Path string `json:"path"`
	Node string `json:"node"`
}

const installNodeEnvKey = "IAGENT_RUNTIME_NODE"
const agentLaunchTimeout = 75 * time.Second

func installNodeEnv(base []string, nodeDir string, windows bool) []string {
	env := make([]string, 0, len(base)+1)
	var path string
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if ok && (key == "PATH" || windows && strings.EqualFold(key, "PATH")) {
			path = value
			continue
		}
		env = append(env, entry)
	}
	separator := ":"
	if windows {
		separator = ";"
	}
	if path == "" {
		path = nodeDir
	} else if path != nodeDir && !strings.HasPrefix(path, nodeDir+separator) {
		path = nodeDir + separator + path
	}
	return append(env, "PATH="+path)
}

func checkInstallNode(ctx context.Context, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--version")
	cmd.Env = installNodeEnv(cmd.Environ(), filepath.Dir(node), runtime.GOOS == "windows")
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("无法运行 Node.js %q，Agent 需要 Node.js 22.19.0 或更高版本: %w", node, err)
	}
	version := strings.TrimSpace(string(output))
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if len(parts) == 3 {
		major, majorErr := strconv.Atoi(parts[0])
		minor, minorErr := strconv.Atoi(parts[1])
		patch, patchErr := strconv.Atoi(parts[2])
		if majorErr == nil && minorErr == nil && patchErr == nil &&
			minor >= 0 && patch >= 0 && (major > 22 || major == 22 && minor >= 19) {
			return nil
		}
	}
	return fmt.Errorf("Node.js %q 报告版本 %q，Agent 需要 Node.js 22.19.0 或更高版本", node, version)
}

func (r installRelease) executable() string {
	name := "agent"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(r.Path, name)
}

func (r installRelease) entry() string {
	if engine, err := os.ReadFile(filepath.Join(r.Path, "runtime", "engine")); err == nil && bytes.Equal(bytes.TrimSpace(engine), []byte("paseo")) {
		return filepath.Join(r.Path, "runtime", "paseo.mjs")
	}
	return filepath.Join(r.Path, "runtime", "pi.mjs")
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	if a == b {
		return true
	}
	x, xerr := os.Stat(a)
	y, yerr := os.Stat(b)
	return xerr == nil && yerr == nil && os.SameFile(x, y)
}

type installation struct {
	root, data, location string
}

const (
	keptInstallReleases = 2
	legacyStageMaxAge   = 24 * time.Hour
)

func pruneOldReleases(releasesDir, activePath string, keep int) {
	if keep < 1 || releasesDir == "" || activePath == "" {
		return
	}
	releasesDir = filepath.Clean(releasesDir)
	dir, err := os.Lstat(releasesDir)
	if err != nil || !dir.IsDir() {
		return
	}
	activePath, err = filepath.EvalSymlinks(activePath)
	if err != nil {
		return
	}
	if parent, e := os.Stat(filepath.Dir(activePath)); e != nil || !os.SameFile(dir, parent) {
		return
	}
	root, err := os.OpenRoot(releasesDir)
	if err != nil {
		return
	}
	defer root.Close()
	if opened, e := root.Stat("."); e != nil || !os.SameFile(dir, opened) {
		return
	}
	active, err := root.Lstat(filepath.Base(activePath))
	if err != nil || !active.IsDir() {
		return
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	var backups []os.FileInfo
	started := time.Now()
	for _, entry := range entries {
		info, e := root.Lstat(entry.Name())
		if e != nil || os.SameFile(info, active) {
			continue
		}
		name := info.Name()
		if _, stage := installStageSuffix(name); stage {
			if staleInstallStage(info, started) {
				_ = root.RemoveAll(name)
			}
			continue
		}
		if strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".partial") ||
			strings.HasPrefix(name, ".extract-") || strings.HasPrefix(name, ".prune-") {
			if (info.IsDir() || info.Mode().IsRegular()) && info.ModTime().Before(started) {
				_ = root.RemoveAll(name)
			}
			continue
		}
		if info.IsDir() {
			backups = append(backups, info)
		}
	}
	sort.SliceStable(backups, func(a, b int) bool {
		return backups[a].ModTime().After(backups[b].ModTime())
	})
	for _, backup := range backups[min(keep-1, len(backups)):] {
		// Ignore a directory that was replaced while being inspected.
		if info, e := root.Lstat(backup.Name()); e == nil && os.SameFile(info, backup) {
			// Move it out of the backup list before removal. A locked file can
			// leave a partially deleted directory with a newer mtime.
			trash := ".prune-" + rand.Text()
			if e = root.Rename(backup.Name(), trash); e == nil {
				_ = root.RemoveAll(trash)
			}
		}
	}
}

func installStageSuffix(name string) (string, bool) {
	for _, prefix := range []string{".install.", ".stage-"} {
		if suffix, ok := strings.CutPrefix(name, prefix); ok {
			return suffix, true
		}
	}
	return "", false
}

func installStagePID(name string) int {
	suffix, ok := installStageSuffix(name)
	pidText, _, found := strings.Cut(suffix, "-")
	if !ok || !found {
		return 0
	}
	pid, err := strconv.ParseInt(pidText, 10, 32)
	if err != nil || pid <= 0 {
		return 0
	}
	return int(pid)
}

func staleInstallStage(info os.FileInfo, now time.Time) bool {
	_, ok := installStageSuffix(info.Name())
	if !ok || !info.IsDir() || !info.ModTime().Before(now) {
		return false
	}
	if pid := installStagePID(info.Name()); pid != 0 {
		process, err := os.FindProcess(pid)
		if runtime.GOOS == "windows" {
			if err == nil {
				_ = process.Release()
			}
			// OpenProcess reports ERROR_INVALID_PARAMETER when the PID no longer exists.
			return errors.Is(err, syscall.Errno(87))
		}
		if err != nil {
			return false
		}
		defer process.Release()
		err = process.Signal(syscall.Signal(0))
		return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH)
	}
	// Old installers did not record the owner of their staging directories.
	return info.ModTime().Before(now.Add(-legacyStageMaxAge))
}

func (i installation) pruneInstallStages(keep string) {
	root, err := os.OpenRoot(i.root)
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if pathKey(name) == pathKey(keep) {
			continue
		}
		if info, e := root.Lstat(name); e == nil && staleInstallStage(info, now) {
			if current, err := root.Lstat(name); err == nil && os.SameFile(info, current) {
				_ = root.RemoveAll(name)
			}
		}
	}
}

func readInstallLocation(location string) (root, data string, err error) {
	saved, err := os.ReadFile(location)
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSuffix(string(saved), "\n"), "\n")
	if len(lines) != 2 || !filepath.IsAbs(lines[0]) || !filepath.IsAbs(lines[1]) ||
		strings.ContainsAny(lines[0]+lines[1], "\r\x00") {
		return "", "", errors.New("本机 Agent 的安装位置记录无效")
	}
	return lines[0], lines[1], nil
}

func resolveInstallation(root, data string) (installation, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return installation{}, err
	}
	location := filepath.Join(home, ".iagent-browser", "installation")
	root, err = filepath.Abs(root)
	if err != nil {
		return installation{}, err
	}
	savedRoot, savedData, err := readInstallLocation(location)
	if err == nil {
		if !samePath(root, savedRoot) {
			return installation{}, errors.New("另一项安装已确定此设备的位置，请重新执行安装命令")
		}
		return installation{savedRoot, savedData, location}, nil
	}
	if !os.IsNotExist(err) {
		return installation{}, err
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return installation{}, err
	}
	if strings.ContainsAny(root+data, "\r\n") {
		return installation{}, errors.New("安装路径不能包含换行符")
	}
	return installation{root, data, location}, nil
}

func (i installation) saveLocation() error {
	if err := os.MkdirAll(filepath.Dir(i.location), 0700); err != nil {
		return err
	}
	return savePrivateFile(i.location, []byte(i.root+"\n"+i.data+"\n"))
}

func (i installation) currentPath() string {
	name := "current"
	if runtime.GOOS == "windows" {
		name += ".json"
	}
	return filepath.Join(i.root, name)
}

func (i installation) checkRelease(r installRelease) error {
	releases := filepath.Join(i.root, "releases")
	rel, err := filepath.Rel(releases, r.Path)
	if (err != nil || filepath.Base(rel) != rel) && samePath(filepath.Dir(r.Path), releases) {
		rel, err = filepath.Base(r.Path), nil
	}
	if err != nil || !filepath.IsAbs(r.Path) || !filepath.IsAbs(r.Node) ||
		rel == "." || !filepath.IsLocal(rel) || filepath.Base(rel) != rel ||
		strings.ContainsAny(r.Path+r.Node, "\r\n") {
		return errors.New("Agent 安装版本路径无效")
	}
	return nil
}

func (i installation) publishStagedRelease(release installRelease, stage string, verifyExisting bool) error {
	if err := i.checkRelease(release); err != nil {
		return err
	}
	stage = filepath.Clean(stage)
	name := filepath.Base(stage)
	if _, ok := installStageSuffix(name); !ok || !filepath.IsAbs(stage) || !samePath(filepath.Dir(stage), i.root) {
		return errors.New("Agent 安装暂存目录无效")
	}
	root, err := os.OpenRoot(i.root)
	if err != nil {
		return err
	}
	defer root.Close()
	build := filepath.Join(name, "release")
	for _, path := range []string{"releases", name, build} {
		if info, err := root.Lstat(path); err != nil || !info.IsDir() {
			return fmt.Errorf("Agent 安装目录无效: %s", path)
		}
	}
	dest := filepath.Join("releases", filepath.Base(release.Path))
	if info, err := root.Lstat(dest); err == nil && info.IsDir() {
		if verifyExisting {
			return verifyExistingUpgrade(root, build, dest)
		}
		return nil // Another installer already published the same release.
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("Agent 安装版本目录无效: %s", release.Path)
	}
	return root.Rename(build, dest)
}

func (i installation) currentRelease() (installRelease, error) {
	var r installRelease
	raw, err := os.ReadFile(i.currentPath())
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if runtime.GOOS == "windows" {
		if err = json.Unmarshal(raw, &r); err != nil {
			return r, err
		}
	} else {
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 2 {
			return r, errors.New("Agent 当前版本记录无效")
		}
		r = installRelease{Path: lines[0], Node: lines[1]}
	}
	return r, i.checkRelease(r)
}

func (i installation) savePID(pid int) error {
	return savePrivateFile(filepath.Join(i.root, "agent.pid"), []byte(strconv.Itoa(pid)+"\n"))
}

func (i installation) commit(release installRelease, pid int) (err error) {
	type update struct {
		file string
		data []byte
		mode os.FileMode
	}
	files := []update{{"agent.pid", []byte(strconv.Itoa(pid) + "\n"), 0600}}
	if runtime.GOOS == "windows" {
		raw, _ := json.Marshal(release)
		files = append(files,
			update{"start.ps1", []byte(windowsLauncher), 0600},
			update{"start.cmd", []byte(windowsLauncherCMD), 0600},
			update{filepath.Base(i.currentPath()), raw, 0600},
		)
	} else {
		files = append(files,
			update{"start", []byte(unixLauncher), 0700},
			update{filepath.Base(i.currentPath()), []byte(release.Path + "\n" + release.Node + "\n"), 0600},
		)
	}
	previous := make([][]byte, len(files))
	for n, f := range files {
		raw, e := os.ReadFile(filepath.Join(i.root, f.file))
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		previous[n] = raw
	}
	for n, f := range files {
		if err = saveFile(filepath.Join(i.root, f.file), f.data, f.mode); err == nil {
			continue
		}
		for j := n - 1; j >= 0; j-- {
			path := filepath.Join(i.root, files[j].file)
			if previous[j] == nil {
				err = errors.Join(err, os.Remove(path))
			} else {
				err = errors.Join(err, saveFile(path, previous[j], files[j].mode))
			}
		}
		return err
	}
	pruneOldReleases(filepath.Join(i.root, "releases"), release.Path, keptInstallReleases)
	return nil
}

type liveAgent struct {
	pid     int
	online  bool
	release installRelease
	control *agentControl
}

func (i installation) existing(ctx context.Context, binding *localBinding, current installRelease) (*liveAgent, error) {
	control, err := runningInstance(ctx, i.data, binding)
	if err != nil {
		return nil, err
	}
	if control != nil {
		exe := control.status.Executable
		r := installRelease{Path: filepath.Dir(exe), Node: current.Node}
		if current.Path != "" && samePath(current.executable(), exe) {
			r = current
		}
		return &liveAgent{pid: control.status.PID, online: control.status.Online, release: r, control: control}, nil
	}
	free, err := dataUnlocked(i.data)
	if err != nil || free {
		return nil, err
	}
	if binding == nil || current.Path == "" {
		return nil, errors.New("本机已有旧版 Agent 占用数据目录，无法确认它的安装位置")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	pid, err := legacyAgentPID(checkCtx, current, i.data)
	if err != nil {
		return nil, fmt.Errorf("确认旧 Agent 进程失败: %w", err)
	}
	online, ok := legacyPresence(checkCtx, binding)
	if pid <= 1 || !ok {
		return nil, errors.New("本机已有旧版 Agent 占用数据目录，无法确认它是此安装的进程")
	}
	return &liveAgent{pid: pid, online: online, release: current}, nil
}

func legacyPresence(ctx context.Context, binding *localBinding) (bool, bool) {
	if binding == nil {
		return false, false
	}
	resp, err := instanceRequest(ctx, binding.settings.Port, "", http.MethodGet, "/presence")
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	var info struct {
		ID     string
		Online bool
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(&info) != nil || info.ID != binding.device() {
		return false, false
	}
	return info.Online, true
}

var errAgentStopRequest = errors.New("停止旧 Agent 失败")

func (i installation) stop(ctx context.Context, active *liveAgent, binding *localBinding) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if active.control != nil {
		resp, err := instanceRequest(ctx, binding.settings.Port, active.control.token, http.MethodPost, "/_iagent/stop")
		if err != nil {
			return fmt.Errorf("%w: %w", errAgentStopRequest, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("%w：未能确认旧 Agent 已接受停止请求", errAgentStopRequest)
		}
	} else {
		pid, err := legacyAgentPID(ctx, active.release, i.data)
		if err != nil {
			return err
		}
		if pid != active.pid {
			return errors.New("旧 Agent 进程已经变化，请重新执行安装命令")
		}
		if err = stopLegacyAgent(ctx, pid); err != nil {
			return err
		}
	}
	err := waitFor(ctx, func() (bool, error) {
		free, err := lockAvailable(agentInstanceAddress)
		if err != nil || !free {
			return false, err
		}
		free, err = dataUnlocked(i.data)
		if err != nil || !free {
			return false, err
		}
		_, present := legacyPresence(ctx, binding)
		return !present, nil
	})
	if err != nil {
		return fmt.Errorf("旧 Agent 未完全退出: %w", err)
	}
	return nil
}

type startedAgent struct {
	cmd    *exec.Cmd
	done   chan struct{}
	pid    int
	online bool
}

func (c *startedAgent) terminate() {
	_ = c.cmd.Process.Kill()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
}

func (i installation) launch(ctx context.Context, release installRelease, binding *localBinding, legacy bool) (*startedAgent, error) {
	logPath := filepath.Join(i.root, "agent.log")
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd := exec.Command(release.executable(), "agent", "-runtime", release.entry(), "-data", i.data)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = installNodeEnv(cmd.Environ(), filepath.Dir(release.Node), runtime.GOOS == "windows")
	cmd.Env = append(cmd.Env, installNodeEnvKey+"="+release.Node)
	detachAgent(cmd)
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	child := &startedAgent{cmd: cmd, done: make(chan struct{}), pid: cmd.Process.Pid}
	go func() { _ = cmd.Wait(); close(child.done) }()
	ready, cancel := context.WithTimeout(ctx, agentLaunchTimeout)
	defer cancel()
	startedAt := time.Now()
	nextProgress := startedAt.Add(8 * time.Second)
	startErr := waitFor(ready, func() (bool, error) {
		select {
		case <-child.done:
			return false, fmt.Errorf("Agent 启动后退出，请查看 %s", logPath)
		default:
		}
		if now := time.Now(); !now.Before(nextProgress) && ready.Err() == nil {
			installStatus("iAgent 正在启动，已等待 %d 秒", "iAgent is still starting (%d seconds elapsed)", int(now.Sub(startedAt)/time.Second))
			nextProgress = now.Add(10 * time.Second)
		}
		if legacy {
			online, ok := legacyPresence(ready, binding)
			child.online = online
			return ok, nil
		}
		control, _ := runningInstance(ready, i.data, binding)
		if control == nil || control.status.PID != child.pid {
			return false, nil
		}
		child.online = control.status.Online
		return true, nil
	})
	if startErr != nil {
		child.terminate()
		return nil, fmt.Errorf("启动未完成，请查看 %s: %w", logPath, startErr)
	}
	onlineCtx, end := context.WithTimeout(ctx, 6*time.Second)
	defer end()
	_ = waitFor(onlineCtx, func() (bool, error) {
		online, _ := legacyPresence(onlineCtx, binding)
		child.online = online
		select {
		case <-child.done:
			return false, errors.New("Agent 已退出")
		default:
			return online, nil
		}
	})
	select {
	case <-child.done:
		return nil, fmt.Errorf("Agent 启动后退出，请查看 %s", logPath)
	default:
		return child, nil
	}
}

func workbenchOrigin(site string) (string, error) {
	site = strings.TrimRight(site, "/")
	u, err := url.Parse(site)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return "", errors.New("工作台地址无效")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback())) {
		return "", errors.New("远程工作台请使用 HTTPS")
	}
	return site, nil
}

func installStatus(chinese, english string, args ...any) {
	if runtime.GOOS == "windows" {
		chinese = english
	}
	fmt.Printf("  "+chinese+"\n", args...)
}

func runInstallCLI(mode string, args []string) error {
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	config, _ := os.UserConfigDir()
	root := flags.String("install-root", "", "Agent 安装目录")
	data := flags.String("data", filepath.Join(config, "iAgent Browser"), "本机数据目录")
	release := flags.String("release", "", "已校验的版本目录")
	stage := flags.String("staging-dir", "", "已校验的版本暂存目录")
	prune := flags.Bool("prune", false, "清理旧版本和安装暂存目录")
	node := flags.String("node", "", "Node.js 可执行文件")
	site := flags.String("web", "", "工作台地址")
	ca := flags.String("ca", "", "局域网工作台证书")
	update := flags.Bool("update", false, "复用现有绑定")
	controlPlane := flags.Bool("control-plane", false, "要求使用主站 Relay 绑定")
	checkIdle := flags.Bool("check-idle", false, "确认本机 Agent 实例锁已经释放")
	runtimePart := flags.String("stage-runtime", "", "暂存拆分运行时组件（code 或 deps）")
	runtimeSHA := flags.String("runtime-sha", "", "拆分运行时组件的 SHA-256")
	upgradeFrom := flags.Int("upgrade-from-pid", 0, "发起远程升级的 Agent PID")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *root == "" {
		return errors.New("缺少安装目录")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	lock, err := lockInstallation(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	if mode == "setup" && *checkIdle {
		free, err := lockAvailable(agentInstanceAddress)
		if err == nil && !free {
			err = errAgentRunning
		}
		return err
	}
	location, err := resolveInstallation(*root, *data)
	if err != nil {
		return err
	}
	if *runtimePart != "" {
		return stageInstallerRuntime(ctx, location, *stage, *runtimePart, *runtimeSHA)
	}
	keepStage := ""
	if *stage != "" && samePath(filepath.Dir(filepath.Clean(*stage)), location.root) {
		keepStage = filepath.Base(*stage)
	}
	if *upgradeFrom != 0 {
		exe, err := os.Executable()
		helper := (installRelease{Path: *stage}).executable()
		if mode != "setup" || !*update || *prune || *upgradeFrom <= 1 || !filepath.IsAbs(*stage) ||
			installStagePID(keepStage) != *upgradeFrom || !samePath(location.data, *data) ||
			err != nil || !samePath(exe, helper) {
			return errors.New("Agent 远程升级的接管参数无效")
		}
		// Windows may keep the helper executable locked until process exit.
		// The next installer operation can prune that remaining file.
		defer os.RemoveAll(*stage)
	}
	location.pruneInstallStages(keepStage)
	current, err := location.currentRelease()
	if err != nil {
		return err
	}
	binding, err := readLocalBinding(location.data)
	if err != nil {
		return err
	}
	if *update && binding == nil {
		return errors.New("请先从工作台绑定此设备")
	}
	if *update && *controlPlane && !binding.settings.MultiRelay {
		return errors.New("此设备使用旧版工作台绑定，请在主站点击「添加设备」，使用新安装命令迁移")
	}
	active, err := location.existing(ctx, binding, current)
	if err != nil {
		return err
	}
	if *upgradeFrom != 0 && (active == nil || active.control == nil || active.pid != *upgradeFrom) {
		return errors.New("发起远程升级的 Agent 已变化，请从工作台重新尝试")
	}
	if *prune {
		path := current.Path
		if active != nil {
			if path != "" && !samePath(path, active.release.Path) {
				// Keep both until the takeover reconciles the pointer and process.
				return nil
			}
			path = active.release.Path
		}
		pruneOldReleases(filepath.Join(location.root, "releases"), path, keptInstallReleases)
		return nil
	}
	if mode == "installed-start" {
		if active != nil {
			fmt.Println("Agent 已在运行")
			return location.savePID(active.pid)
		}
		if current.Path == "" || binding == nil {
			return errors.New("请先安装和绑定 Agent")
		}
		if err := checkInstallNode(ctx, current.Node); err != nil {
			return err
		}
		child, e := location.launch(ctx, current, binding, false)
		if e != nil {
			return e
		}
		if err := location.savePID(child.pid); err != nil {
			child.terminate()
			return err
		}
		return nil
	}
	var cert string
	if *ca != "" {
		raw, e := os.ReadFile(*ca)
		if e != nil {
			return e
		}
		cert = string(raw)
	}
	next := installRelease{Path: *release, Node: *node}
	if err := location.checkRelease(next); err != nil {
		return err
	}
	if err := checkInstallNode(ctx, next.Node); err != nil {
		return err
	}
	if *stage != "" {
		installStatus("正在校验并发布安装版本", "Verifying and publishing the release")
		if err = location.publishStagedRelease(next, *stage, *upgradeFrom != 0); err != nil {
			return err
		}
	}
	return location.setup(ctx, next, current, active, binding, *site, cert, *update)
}

func (i installation) setup(ctx context.Context, next, current installRelease, active *liveAgent, binding *localBinding, site, cert string, update bool) error {
	installStatus("正在检查 Agent 与运行时文件", "Checking Agent and runtime files")
	if err := i.checkRelease(next); err != nil {
		return err
	}
	for _, f := range []string{next.executable(), next.entry(), next.Node} {
		if info, err := os.Stat(f); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("已下载的 Agent 安装缺少 %s", f)
		}
	}
	site, err := workbenchOrigin(site)
	if err != nil {
		return err
	}
	if binding != nil && binding.settings.Web != site {
		return errors.New("此电脑已绑定到另一个工作台，请从原工作台安装或更新")
	}
	if binding == nil && update {
		return errors.New("请先从工作台绑定此设备")
	}
	previousBinding := binding
	connectionChanged := false
	if !update {
		installStatus("正在将设备绑定到工作台", "Binding this device to the workbench")
		if binding != nil {
			// Redeem against the original identity while the old Agent is still serving.
			// An expired key or another account must never interrupt it.
			redeemed, err := redeemBinding(ctx, binding.identity, binding.owner, site, cert, os.Stdin)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(redeemed.settings, binding.settings) {
				binding, connectionChanged = redeemed, true
			}
		} else {
			s, e := openStore(i.data)
			if e != nil {
				return e
			}
			binding, e = redeemBinding(ctx, s.identity, 0, site, cert, os.Stdin)
			if e == nil {
				e = writeBinding(s, binding)
			}
			_ = s.lock.Unlock()
			if e != nil {
				return e
			}
		}
	} else {
		installStatus("复用现有设备绑定", "Reusing the existing device binding")
	}
	if err = i.saveLocation(); err != nil {
		return err
	}
	if !connectionChanged && active != nil && active.control != nil && samePath(active.release.Node, next.Node) &&
		samePath(active.control.status.Executable, next.executable()) &&
		samePath(active.control.status.Runtime, next.entry()) {
		if err = i.commit(next, active.pid); err != nil {
			return err
		}
		fmt.Println("Agent 已是当前版本，继续使用现有进程和设备绑定。")
		return nil
	}
	if active != nil {
		// Restore the running release even if an interrupted earlier install left
		// its pointer behind. Only take over releases in this installation.
		if active.release.Node == "" || !samePath(active.release.Path, current.Path) {
			active.release.Node = next.Node
		}
		if err = i.checkRelease(active.release); err != nil {
			return errors.New("当前 Agent 由另一启动方式管理，请先退出该实例")
		}
		if active.control != nil && !samePath(active.control.status.Runtime, active.release.entry()) {
			return errors.New("当前 Agent 使用自定义运行时，请先退出该实例")
		}
		installStatus("正在停止旧版本的 Agent", "Stopping the previous Agent version")
		if err = i.stop(ctx, active, previousBinding); err != nil {
			return err
		}
	}
	if connectionChanged {
		err = i.saveConnectionBinding(binding)
	}
	bindingSaved := connectionChanged && err == nil
	var child *startedAgent
	if err == nil {
		installStatus("正在启动 iAgent 并等待连接工作台", "Starting iAgent and waiting for the workbench connection")
		child, err = i.launch(ctx, next, binding, false)
		if err == nil {
			err = i.commit(next, child.pid)
			if err != nil {
				child.terminate()
			}
		}
	}
	if err != nil {
		if bindingSaved {
			if restoreErr := i.saveConnectionBinding(previousBinding); restoreErr != nil {
				return errors.Join(err, fmt.Errorf("旧 Agent 绑定恢复失败: %w", restoreErr))
			}
		}
		if active != nil {
			fallback, restoreErr := i.launch(context.WithoutCancel(ctx), active.release, previousBinding, active.control == nil)
			if restoreErr != nil {
				return errors.Join(err, fmt.Errorf("旧 Agent 恢复失败: %w", restoreErr))
			}
			if restoreErr = i.savePID(fallback.pid); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
			return fmt.Errorf("已恢复原版本。此次覆盖安装失败: %w", err)
		}
		return err
	}
	if child.online {
		fmt.Println("Agent 已绑定并上线。返回工作台即可连接。")
	} else {
		fmt.Printf("Agent 已在后台启动，正在连接工作台。日志位于 %s\n", filepath.Join(i.root, "agent.log"))
	}
	return nil
}

func (i installation) saveConnectionBinding(binding *localBinding) error {
	s, err := openStore(i.data)
	if err != nil {
		return err
	}
	defer s.lock.Unlock()
	if s.identity.PublicKey().Equal(binding.identity.PublicKey()) {
		return writeBinding(s, binding)
	}
	return errors.New("Agent 设备身份已变更，请重新安装")
}

const unixLauncher = `#!/bin/sh
set -eu
base=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
IFS= read -r release < "$base/current"
if [ "${1:-}" = "allow" ]; then exec "$release/agent" "$@"; fi
exec "$release/agent" installed-start -install-root "$base"
`

const windowsLauncher = `$ErrorActionPreference = 'Stop'
$base = $env:IAGENT_START_DIR
if (-not $base) { $base = $PSScriptRoot }
$r = Get-Content -Raw -Encoding UTF8 -LiteralPath (Join-Path $base 'current.json') | ConvertFrom-Json
& (Join-Path $r.path 'agent.exe') installed-start -install-root $base
exit $LASTEXITCODE
`

const windowsLauncherCMD = `@echo off
setlocal
set "IAGENT_START_DIR=%~dp0"
powershell.exe -NoProfile -Command "& ([scriptblock]::Create([IO.File]::ReadAllText((Join-Path $env:IAGENT_START_DIR 'start.ps1'))))"
`
