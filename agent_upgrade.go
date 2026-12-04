package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	upgradeDownloadTimeout  = 5 * time.Minute
	upgradeReplyGrace       = time.Second
	upgradeManifestLimit    = 64 << 10
	upgradeProgressInterval = 250 * time.Millisecond
)

var (
	errUnmanagedAgent      = errors.New("当前 Agent 非安装脚本托管，请使用下方升级命令手动更新。")
	cnbInstallDownloadBase = "https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download"
)

type agentUpgradeReply struct {
	Status  string `json:"status"`
	Release string `json:"release,omitempty"`
	Message string `json:"message,omitempty"`
	handoff *upgradeHandoff
}

type upgradeHandoff struct {
	stage string
	cmd   *exec.Cmd
}

type upgradeProgress struct {
	Stage           string `json:"stage"`
	Component       string `json:"component,omitempty"`
	Step            int    `json:"step"`
	TotalSteps      int    `json:"totalSteps,omitempty"`
	DownloadedBytes int64  `json:"downloadedBytes,omitempty"`
	TotalBytes      int64  `json:"totalBytes,omitempty"`
	Reused          bool   `json:"reused,omitempty"`
}

// One tracker belongs to the upgrade goroutine. Stage changes and the last
// byte count are immediate. Intermediate writes are limited to four per second.
type upgradeProgressTracker struct {
	notify func(upgradeProgress)
	value  upgradeProgress
	sent   upgradeProgress
	sentAt time.Time
}

func (p *upgradeProgressTracker) advance(stage, component string) {
	p.value = upgradeProgress{Stage: stage, Component: component, Step: p.value.Step + 1, TotalSteps: p.value.TotalSteps}
	p.report()
}

func (p *upgradeProgressTracker) report() {
	if p.notify != nil && p.value != p.sent {
		p.sent = p.value
		p.sentAt = time.Now()
		p.notify(p.value)
	}
}

func (p *upgradeProgressTracker) Write(data []byte) (int, error) {
	p.value.DownloadedBytes += int64(len(data))
	if time.Since(p.sentAt) >= upgradeProgressInterval {
		p.report()
	}
	return len(data), nil
}

type upgradeCapability struct {
	mu        sync.Mutex
	available bool
	until     time.Time
}

func (a *agent) canSelfUpgrade() bool {
	if a.control == nil || a.store == nil {
		return false
	}
	cache := &a.upgradeCapability
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !time.Now().Before(cache.until) {
		_, _, err := resolveCurrentInstallation(a.control.status, a.store.dir)
		cache.available = err == nil
		// The installer may update its pointers after starting this process.
		cache.until = time.Now().Add(5 * time.Second)
	}
	return cache.available
}

func resolveCurrentInstallation(status instanceStatus, data string) (installation, installRelease, error) {
	if !filepath.IsAbs(status.Executable) {
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	exe, err := filepath.EvalSymlinks(status.Executable)
	if err != nil {
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	running := installRelease{Path: filepath.Dir(exe)}
	releases := filepath.Dir(running.Path)
	if pathKey(filepath.Base(releases)) != "releases" || !samePath(running.executable(), exe) {
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	entry, err := filepath.EvalSymlinks(status.Runtime)
	if err != nil || !samePath(running.entry(), entry) {
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return installation{}, installRelease{}, err
	}
	location := filepath.Join(home, ".iagent-browser", "installation")
	root, installedData, err := readInstallLocation(location)
	missing := os.IsNotExist(err)
	if missing {
		root, installedData = filepath.Dir(releases), data
	} else if err != nil {
		return installation{}, installRelease{}, err
	}
	canonicalRoot, rootErr := filepath.EvalSymlinks(root)
	canonicalInstalledData, installedDataErr := filepath.EvalSymlinks(installedData)
	canonicalData, dataErr := filepath.EvalSymlinks(data)
	if rootErr != nil || installedDataErr != nil || dataErr != nil ||
		!samePath(canonicalRoot, filepath.Dir(releases)) || !samePath(canonicalInstalledData, canonicalData) {
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	// Keep the spelling stored by the installer so preexisting current pointers still work.
	running.Path = filepath.Join(root, "releases", filepath.Base(running.Path))
	for _, path := range []string{filepath.Dir(running.Path), running.Path} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return installation{}, installRelease{}, errUnmanagedAgent
		}
	}
	for _, path := range []string{running.executable(), running.entry()} {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			return installation{}, installRelease{}, errUnmanagedAgent
		}
	}
	i := installation{root: root, data: installedData, location: location}
	current, err := i.currentRelease()
	if err != nil {
		return installation{}, installRelease{}, err
	}
	if current.Path == "" {
		if missing {
			return installation{}, installRelease{}, fmt.Errorf("%w [installation_and_current_missing]", errUnmanagedAgent)
		}
		return installation{}, installRelease{}, errUnmanagedAgent
	}
	// The process is authoritative if an interrupted install left an older pointer.
	running.Node = current.Node
	return i, running, i.checkRelease(running)
}

func (a *agent) prepareUpgrade(ctx context.Context, notify func(upgradeProgress)) (reply agentUpgradeReply, err error) {
	platform := &deviceInstallation{OS: runtime.GOOS, Arch: runtime.GOARCH}
	unsupported := agentUpgradeReply{Status: "unsupported", Message: errUnmanagedAgent.Error()}
	if a.control == nil || !platform.supported() {
		return unsupported, nil
	}
	if !a.upgradeMu.TryLock() {
		return reply, errors.New("Agent 正在升级，请稍后重试")
	}
	defer func() {
		if reply.handoff == nil {
			a.upgradeMu.Unlock()
		}
	}()
	i, running, err := resolveCurrentInstallation(a.control.status, a.store.dir)
	if errors.Is(err, errUnmanagedAgent) {
		unsupported.Message = err.Error()
		return unsupported, nil
	}
	if err != nil {
		return reply, err
	}
	binding, err := readLocalBinding(i.data)
	if err != nil {
		return reply, err
	}
	if binding == nil || binding.owner != a.owner || binding.device() != a.id || binding.settings.Web != a.web {
		return reply, errors.New("本机 Agent 绑定已变化，请重新连接")
	}
	if _, err := workbenchOrigin(a.web); err != nil {
		return reply, err
	}
	ctx, cancel := context.WithTimeout(ctx, upgradeDownloadTimeout)
	defer cancel()
	progress := upgradeProgressTracker{notify: notify}
	progress.advance("manifest", "")
	hashes, err := a.upgradeManifest(ctx)
	if err != nil {
		return reply, err
	}
	target := platform.available(hashes)
	if target == "" {
		return reply, errors.New("工作台安装包清单缺少当前平台的 Agent 或运行时校验值")
	}
	if running.id() == target {
		return agentUpgradeReply{Status: "up_to_date", Release: target}, nil
	}
	version := target
	if platform.OS != "windows" {
		version = hashes[platform.binaryFilename()] + "-" + platform.runtimeDigest(hashes)
	}
	next := installRelease{Path: filepath.Join(i.root, "releases", version), Node: running.Node}
	progress.value.TotalSteps = 7
	if hasSplitRuntime(hashes) {
		progress.value.TotalSteps += 2
	}
	if name := platform.computerBinaryFilename(); name != "" && hashes[name] != "" {
		progress.value.TotalSteps++
	}
	handoff, err := a.stageUpgrade(ctx, i, running, next, binding.settings.Certificate, platform.binaryFilename(), hashes, &progress)
	if err != nil {
		return reply, err
	}
	progress.advance("restart", "")
	return agentUpgradeReply{Status: "restarting", Release: target, handoff: handoff}, nil
}

func shouldUseCNBInstall(web, cert string) bool {
	source := os.Getenv("IAGENT_INSTALL_SOURCE")
	if cert != "" || source == "site" || upgradeCNBBase() == "" {
		return false
	}
	if source == "cnb" || os.Getenv("IAGENT_CNB_BASE") != "" {
		return true
	}
	u, err := url.Parse(web)
	return err == nil && u.Scheme == "https" && u.User == nil && strings.EqualFold(u.Hostname(), "ai.iagent.dev")
}

func upgradeCNBBase() string {
	if base := os.Getenv("IAGENT_CNB_BASE"); base != "" {
		return strings.TrimRight(base, "/")
	}
	return cnbInstallDownloadBase
}

func cnbDownloadClient(base *http.Client) *http.Client {
	client := &http.Client{}
	if base != nil {
		*client = *base
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.User != nil || len(via) >= 5 {
			return errors.New("invalid CNB redirect")
		}
		if len(via) > 0 && req.URL.Scheme == via[0].URL.Scheme && req.URL.Host == via[0].URL.Host {
			return nil
		}
		if req.URL.Scheme != "https" {
			return errors.New("invalid CNB redirect scheme")
		}
		host := strings.ToLower(req.URL.Hostname())
		if host == "cnb.cool" || strings.HasSuffix(host, ".cnb.cool") || strings.HasSuffix(host, ".myqcloud.com") {
			return nil
		}
		return errors.New("invalid CNB redirect host")
	}
	return client
}

func (a *agent) upgradeDownloadURL(ctx context.Context, client *http.Client, rawURL, name string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载 %s 失败（%w）", name, err)
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("下载 %s 失败（HTTP %d）", name, res.StatusCode)
	}
	return res, nil
}

func (a *agent) upgradeManifest(ctx context.Context) (map[string]string, error) {
	path := "/install/sha256.txt"
	if a.multiRelay {
		path = controlCodingPath + "sha256.txt"
	}
	res, err := a.upgradeDownloadURL(ctx, a.webClient, a.web+path, "sha256.txt")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, upgradeManifestLimit+1))
	if err != nil {
		return nil, fmt.Errorf("读取 sha256.txt 失败（%w）", err)
	}
	if len(raw) > upgradeManifestLimit {
		return nil, errors.New("工作台安装包清单过大")
	}
	hashes := parseReleaseManifest(raw)
	if hashes == nil {
		return nil, errors.New("工作台安装包清单 sha256.txt 无效")
	}
	return hashes, nil
}

func (a *agent) downloadVerifiedFileFromURL(ctx context.Context, client *http.Client, rawURL, name, path, expected string, mode os.FileMode, progress *upgradeProgressTracker) error {
	res, err := a.upgradeDownloadURL(ctx, client, rawURL, name)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	hash := sha256.New()
	if res.ContentLength > 0 {
		progress.value.TotalBytes = res.ContentLength
		progress.report()
	}
	_, err = io.Copy(io.MultiWriter(file, hash, progress), res.Body)
	if err = errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("保存 %s 失败（%w）", name, err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		_ = os.Remove(path)
		return fmt.Errorf("安装包 %s 的 SHA-256 校验失败", name)
	}
	progress.report()
	return nil
}

func (a *agent) downloadVerifiedUpgradeFile(ctx context.Context, name, path, expected string, mode os.FileMode, progress *upgradeProgressTracker) error {
	return a.downloadVerifiedUpgradeFileWithCert(ctx, "", name, path, expected, mode, progress)
}

func (a *agent) downloadVerifiedUpgradeFileWithCert(ctx context.Context, cert, name, path, expected string, mode os.FileMode, progress *upgradeProgressTracker) error {
	if shouldUseCNBInstall(a.web, cert) {
		return a.downloadVerifiedFileFromURL(ctx, cnbDownloadClient(a.webClient), upgradeCNBBase()+"/"+name, name, path, expected, mode, progress)
	}
	return a.downloadVerifiedFileFromURL(ctx, a.webClient, a.web+"/install/"+name, name, path, expected, mode, progress)
}

func (a *agent) stageUpgrade(ctx context.Context, i installation, running, next installRelease, cert, binary string, hashes map[string]string, progress *upgradeProgressTracker) (_ *upgradeHandoff, err error) {
	if info, err := os.Stat(next.Node); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("本机安装记录中的 Node.js 不可用，请使用升级命令手动更新")
	}
	pid := strconv.Itoa(a.control.status.PID)
	stage, err := os.MkdirTemp(i.root, ".stage-"+pid+"-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(stage))
		}
	}()
	build := installRelease{Path: filepath.Join(stage, "release")}
	if err := os.Mkdir(build.Path, 0700); err != nil {
		return nil, err
	}
	progress.advance("binary", binary)
	reuseBinary := false
	if hasSplitRuntime(hashes) && runtimeFileMatches(a.control.status.Executable, hashes[binary]) {
		reuseBinary = copyUpgradeExecutable(a.control.status.Executable, build.executable()) == nil &&
			runtimeFileMatches(build.executable(), hashes[binary])
		if !reuseBinary {
			_ = os.Remove(build.executable())
		}
	}
	if reuseBinary {
		progress.value.Reused = true
		progress.report()
	} else {
		if err := a.downloadVerifiedUpgradeFileWithCert(ctx, cert, binary, build.executable(), hashes[binary], 0700, progress); err != nil {
			return nil, err
		}
	}
	if hasSplitRuntime(hashes) {
		for _, part := range []runtimePart{runtimeCode, runtimeDeps} {
			progress.advance("runtime", part.archive)
			if part.reuse(ctx, running.Path, build.Path, hashes[part.archive]) {
				progress.value.Reused = true
				progress.report()
				// Reuse satisfies both the download and extraction steps.
				progress.value.Step++
				continue
			}
			path := filepath.Join(stage, part.archive)
			if err := a.downloadVerifiedUpgradeFileWithCert(ctx, cert, part.archive, path, hashes[part.archive], 0600, progress); err != nil {
				return nil, err
			}
			progress.advance("extract", part.archive)
			if err := part.extract(ctx, path, build.Path, hashes[part.archive]); err != nil {
				return nil, err
			}
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		}
	} else {
		archive := filepath.Join(stage, runtimeArchive)
		progress.advance("runtime", runtimeArchive)
		if err := a.downloadVerifiedUpgradeFileWithCert(ctx, cert, runtimeArchive, archive, hashes[runtimeArchive], 0600, progress); err != nil {
			return nil, err
		}
		progress.advance("extract", runtimeArchive)
		if err := extractUpgradeRuntime(ctx, archive, build.Path); err != nil {
			return nil, fmt.Errorf("解包 %s 失败（%w）", runtimeArchive, err)
		}
		if err := os.Remove(archive); err != nil {
			return nil, err
		}
	}
	platform := deviceInstallation{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if name := platform.computerBinaryFilename(); name != "" && hashes[name] != "" {
		progress.advance("binary", name)
		source, dest := running.computerExecutable(), build.computerExecutable()
		if runtimeFileMatches(source, hashes[name]) && copyUpgradeExecutable(source, dest) == nil && runtimeFileMatches(dest, hashes[name]) {
			progress.value.Reused = true
			progress.report()
		} else {
			_ = os.Remove(dest)
			if err := a.downloadVerifiedUpgradeFileWithCert(ctx, cert, name, dest, hashes[name], 0700, progress); err != nil {
				return nil, err
			}
		}
	}
	progress.advance("verify", "")
	if info, err := os.Lstat(build.entry()); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("安装包缺少 Agent 运行时入口")
	}
	if err := i.checkStagedUpgrade(next, stage); err != nil {
		return nil, err
	}

	progress.advance("install", "")
	// Use a separate executable so Windows can rename the staged release while setup runs.
	helper := (installRelease{Path: stage}).executable()
	if err := copyUpgradeExecutable(build.executable(), helper); err != nil {
		return nil, err
	}
	args := []string{
		"setup", "-update", "-install-root", i.root, "-data", i.data, "-release", next.Path,
		"-staging-dir", stage, "-node", next.Node, "-web", a.web, "-upgrade-from-pid", pid,
	}
	if cert != "" {
		path := filepath.Join(stage, "workbench.pem")
		if err := os.WriteFile(path, []byte(cert), 0600); err != nil {
			return nil, err
		}
		args = append(args, "-ca", path)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(helper, args...)
	cmd.Dir = i.root
	cmd.Env = installNodeEnv(cmd.Environ(), filepath.Dir(next.Node), runtime.GOOS == "windows")
	detachUpgradeHelper(cmd)
	return &upgradeHandoff{stage: stage, cmd: cmd}, nil
}

func copyUpgradeExecutable(src, dst string) error {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	dest, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(dest, source)
	return errors.Join(err, dest.Close())
}

func (a *agent) finishUpgrade(handoff *upgradeHandoff, sendErr error) {
	defer a.upgradeMu.Unlock()
	defer os.RemoveAll(handoff.stage)
	if sendErr != nil {
		return
	}
	// Allow the relay or buffered WebRTC channel to deliver the response before setup stops us.
	timer := time.NewTimer(upgradeReplyGrace)
	defer timer.Stop()
	select {
	case <-a.ctx.Done():
		return
	case <-timer.C:
	}
	file, err := os.OpenFile(filepath.Join(handoff.cmd.Dir, "agent.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("无法打开 Agent 升级日志（%v）", err)
		return
	}
	defer file.Close()
	handoff.cmd.Stdout, handoff.cmd.Stderr = file, file
	if err := handoff.cmd.Run(); err != nil {
		log.Printf("Agent 升级接管失败（%v）", err)
	}
}
