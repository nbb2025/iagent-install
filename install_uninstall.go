package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func runUninstallCLI(args []string) error {
	flags := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	root := flags.String("install-root", "", "Agent 安装目录，默认读取本机安装记录")
	purge := flags.Bool("purge", false, "同时删除本机绑定和会话数据")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "用法：iagent-browser uninstall [-install-root 目录] [-purge]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		flags.Usage()
		return errors.New("卸载命令包含多余参数")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	i, home, lock, err := lockUninstallation(ctx, *root, *purge)
	if err != nil {
		return err
	}
	defer lock.Close()
	if scheduled, err := scheduleSelfUninstall(i, *purge); scheduled || err != nil {
		return err
	}
	if err := i.uninstall(ctx, home, *purge); err != nil {
		return err
	}
	fmt.Println("Agent 已卸载。")
	if *purge {
		fmt.Printf("已删除本机绑定和会话数据：%s\n", i.data)
	} else {
		fmt.Printf("已保留本机绑定和会话数据：%s\n", i.data)
	}
	return nil
}

func resolveUninstallation(root string, purge bool) (installation, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return installation{}, "", err
	}
	profile := filepath.Join(home, ".iagent-browser")
	if _, err := uninstallDirectory(profile); err != nil {
		return installation{}, "", err
	}
	location := filepath.Join(profile, "installation")
	record, err := os.Lstat(location)
	if err == nil && !record.Mode().IsRegular() {
		return installation{}, "", errors.New("本机 Agent 的安装位置记录无效")
	}
	if err != nil && !os.IsNotExist(err) {
		return installation{}, "", err
	}
	savedRoot, savedData, err := readInstallLocation(location)
	if err != nil && !os.IsNotExist(err) {
		return installation{}, "", err
	}
	config, configErr := os.UserConfigDir()
	defaultData := filepath.Join(config, "iAgent Browser")
	defaultRoot := filepath.Join(os.Getenv("LOCALAPPDATA"), "iAgent")
	if runtime.GOOS != "windows" {
		apps := os.Getenv("XDG_DATA_HOME")
		if apps == "" {
			apps = filepath.Join(home, ".local", "share")
		}
		defaultRoot = filepath.Join(apps, "iagent-browser")
	}
	if root != "" {
		root, err = filepath.Abs(root)
		if err != nil {
			return installation{}, "", err
		}
	}
	data := defaultData
	switch {
	case savedRoot != "":
		if root != "" && !samePath(root, savedRoot) {
			return installation{}, "", errors.New("指定目录与本机 Agent 安装记录不符")
		}
		root, data = savedRoot, savedData
	case configErr != nil:
		return installation{}, "", configErr
	case root == "":
		root = defaultRoot
	}
	i := installation{filepath.Clean(root), filepath.Clean(data), location}
	if err := i.validateUninstallPaths(home, defaultRoot, defaultData, savedRoot != "", purge); err != nil {
		return installation{}, "", err
	}
	return i, home, nil
}

// Return the physical directory for overlap checks. A link in place of the
// installation or data directory itself is never a recursive removal target.
func uninstallDirectory(path string) (string, error) {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\r\n\x00") {
		return "", fmt.Errorf("卸载路径无效：%s", path)
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("卸载路径必须是实际目录：%s", path)
	}
	return filepath.EvalSymlinks(path)
}

func (i installation) validateUninstallPaths(home, defaultRoot, defaultData string, recorded, purge bool) error {
	root, err := uninstallDirectory(i.root)
	if err != nil {
		return err
	}
	data, err := uninstallDirectory(i.data)
	if err != nil {
		return err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	profile := filepath.Join(home, ".iagent-browser")
	if inside(root, home) || inside(data, home) || inside(root, profile) || inside(data, profile) ||
		inside(root, data) || inside(data, root) {
		return errors.New("Agent 安装目录和数据目录必须各自独立，且不能包含用户主目录或安装记录")
	}
	for _, dir := range []string{i.root, i.data} {
		if err := rejectUninstallRepository(dir); err != nil {
			return err
		}
	}
	if !recorded && !samePath(i.root, defaultRoot) && i.uninstallCurrent().Path == "" {
		entries, err := os.ReadDir(i.root)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range entries {
			if owned, _ := uninstallArtifact(pathKey(entry.Name())); owned {
				return fmt.Errorf("无法确认是 Agent 安装目录：%s", i.root)
			}
		}
	}
	if purge && !samePath(i.data, defaultData) {
		entries, err := os.ReadDir(i.data)
		if err == nil {
			key, err := os.Lstat(filepath.Join(i.data, "device.key"))
			if !recorded || err != nil || !key.Mode().IsRegular() || key.Size() != 32 {
				return fmt.Errorf("无法确认是 Agent 数据目录：%s", i.data)
			}
			// A custom -data directory may be shared with other applications.
			for _, entry := range entries {
				switch pathKey(entry.Name()) {
				case "device.key", "device.json", "device.lock", "agent-control", "sessions", "paseo", "workspaces", "pairing", "history":
					continue
				}
				if !strings.HasPrefix(entry.Name(), ".iagent-") || !entry.Type().IsRegular() {
					return fmt.Errorf("Agent 数据目录包含其他文件：%s", filepath.Join(i.data, entry.Name()))
				}
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func rejectUninstallRepository(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return fmt.Errorf("卸载路径包含 Git 项目：%s", dir)
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func lockUninstallation(ctx context.Context, root string, purge bool) (i installation, home string, lock io.Closer, err error) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	err = waitFor(ctx, func() (bool, error) {
		lock, err = lockInstallation(ctx)
		if err != nil {
			return false, err
		}
		i, home, err = resolveUninstallation(root, purge)
		if err == nil {
			var busy bool
			busy, err = i.installStageActive()
			if err == nil && !busy {
				return true, nil
			}
		}
		_ = lock.Close()
		return false, err
	})
	if errors.Is(err, context.DeadlineExceeded) {
		err = errors.New("另一项 Agent 安装仍在进行，请稍后重试")
	}
	return
}

func (i installation) installStageActive() (bool, error) {
	entries, err := os.ReadDir(i.root)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || installStagePID(entry.Name()) == 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if err == nil && !staleInstallStage(info, time.Now()) {
			return true, nil
		}
	}
	return false, nil
}

func (i installation) uninstallCurrent() installRelease {
	info, err := os.Lstat(i.currentPath())
	if err != nil || !info.Mode().IsRegular() {
		return installRelease{}
	}
	current, err := i.currentRelease()
	if err != nil {
		return installRelease{}
	}
	return current
}

func (i installation) stopForUninstall(ctx context.Context) error {
	binding, _ := readLocalBinding(i.data)
	control, controlErr := runningInstance(ctx, i.data, binding)
	current := i.uninstallCurrent()
	var expectedPID int
	if control != nil {
		exe := control.status.Executable
		release := installRelease{Path: filepath.Dir(exe)}
		releases := filepath.Dir(release.Path)
		if !samePath(release.executable(), exe) || pathKey(filepath.Base(releases)) != "releases" ||
			!samePath(filepath.Dir(releases), i.root) {
			return errors.New("当前 Agent 由另一启动方式管理，请先退出该实例")
		}
		expectedPID = control.status.PID
		controlErr = i.stop(ctx, &liveAgent{pid: expectedPID, control: control}, binding)
		if controlErr == nil {
			return waitForUninstallProcess(ctx, expectedPID)
		}
		if !errors.Is(controlErr, errAgentStopRequest) {
			return controlErr
		}
		current = release
	} else if controlErr != nil && !errors.Is(controlErr, errAgentRunning) {
		return controlErr
	}
	if current.Path != "" {
		check, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		pid, err := legacyAgentPID(check, current, i.data)
		if err != nil {
			return fmt.Errorf("确认旧 Agent 进程失败：%w", err)
		}
		if pid > 1 && (expectedPID == 0 || pid == expectedPID) {
			if err := i.stop(ctx, &liveAgent{pid: pid, release: current}, binding); err != nil {
				return err
			}
			if err := waitForUninstallProcess(ctx, pid); err != nil {
				return err
			}
			return waitFor(check, func() (bool, error) {
				activePID, err := legacyAgentPID(check, current, i.data)
				return activePID != pid, err
			})
		}
	}
	free, err := dataUnlocked(i.data)
	if err != nil {
		return err
	}
	_, present := legacyPresence(ctx, binding)
	if !free || present {
		return errors.New("无法确认正在使用数据目录的 Agent，请先退出该实例")
	}
	if expectedPID != 0 {
		free, err := lockAvailable(agentInstanceAddress)
		if err != nil {
			return err
		}
		if free {
			return waitForUninstallProcess(ctx, expectedPID)
		}
	}
	return controlErr
}

func (i installation) uninstall(ctx context.Context, home string, purge bool) error {
	if err := i.stopForUninstall(ctx); err != nil {
		return err
	}
	machine, err := acquireAgentLock(agentInstanceAddress)
	if err != nil {
		return fmt.Errorf("Agent 仍在运行，无法卸载：%w", err)
	}
	defer machine.Close()
	if err := removeAgentAutostart(ctx, home); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := i.removeInstalledFiles(); err != nil {
		return err
	}
	if purge {
		err = removeUninstallTree(i.data)
	} else {
		err = errors.Join(removeIfPresent(instanceTokenPath(i.data)), removeIfPresent(filepath.Join(i.data, "device.lock")))
	}
	if err != nil {
		return err
	}
	return removeIfPresent(i.location)
}

func isManagedNodeRuntimeDir(name string) bool {
	if !strings.HasPrefix(name, "node-v") {
		return false
	}
	rest := name[len("node-v"):]
	digits := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= '0' && c <= '9' {
			digits++
			continue
		}
		if c == '.' && digits > 0 {
			digits = 0
			continue
		}
		return digits > 0 && c == '-'
	}
	return digits > 0
}

func uninstallArtifact(name string) (owned, tree bool) {
	switch name {
	case "agent.log", "agent.pid", "current", "current.json", "start", "start.cmd", "start.ps1":
		return true, false
	case "releases", ".install-lock":
		return true, true
	}
	_, stage := installStageSuffix(name)
	tree = stage || isManagedNodeRuntimeDir(name)
	return tree, tree
}

func (i installation) removeInstalledFiles() error {
	if err := i.removeUninstallArtifacts(); err != nil {
		return err
	}
	// An empty directory is optional cleanup. On Windows the caller's shell
	// can keep its working directory open even after the Agent has exited.
	if entries, err := os.ReadDir(i.root); err == nil && len(entries) == 0 {
		_ = removeIfPresent(i.root)
	}
	return nil
}

func (i installation) removeUninstallArtifacts() error {
	info, err := os.Lstat(i.root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(i.root)
	if err != nil {
		return err
	}
	defer root.Close()
	if opened, e := root.Stat("."); e != nil || !info.IsDir() || !os.SameFile(info, opened) {
		return fmt.Errorf("Agent 安装目录已变化：%s", i.root)
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		owned, tree := uninstallArtifact(pathKey(entry.Name()))
		if !owned {
			continue
		}
		name := entry.Name()
		if tree && entry.IsDir() {
			if installStagePID(name) != 0 {
				stat, err := entry.Info()
				if os.IsNotExist(err) || (err == nil && !staleInstallStage(stat, time.Now())) {
					continue
				}
				if err != nil {
					return err
				}
			}
			if err := rejectGitTrees(root.FS(), name); err != nil {
				return fmt.Errorf("%s：%w", i.root, err)
			}
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		} else if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func rejectGitTrees(root fs.FS, name string) error {
	return fs.WalkDir(root, name, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err == nil && pathKey(entry.Name()) == ".git" {
			return fmt.Errorf("卸载路径包含 Git 项目：%s", path)
		}
		return err
	})
}

func removeUninstallTree(path string) error {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(path)
	info, err := parent.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("数据目录已变化：%s", path)
	}
	if err := rejectGitTrees(parent.FS(), name); err != nil {
		return fmt.Errorf("%s：%w", path, err)
	}
	return parent.RemoveAll(name)
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
