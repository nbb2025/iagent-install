package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

func removeAgentAutostart(_ context.Context, _ string) error {
	startup, err := windows.KnownFolderPath(windows.FOLDERID_Startup, windows.KF_FLAG_DONT_VERIFY)
	if err != nil || startup == "" {
		appdata, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		startup = filepath.Join(appdata, "Microsoft", "Windows", "Start Menu", "Programs", "Startup")
	}
	// Set-iAgentLoginStartup creates a command file in Startup.
	return removeIfPresent(filepath.Join(startup, "iAgent.cmd"))
}

func waitForUninstallProcess(ctx context.Context, pid int) error {
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return nil
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return waitFor(ctx, func() (bool, error) {
		status, err := windows.WaitForSingleObject(process, 0)
		return status == windows.WAIT_OBJECT_0, err
	})
}

func scheduleSelfUninstall(i installation, purge bool) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	root, _ := uninstallDirectory(i.root)
	data, _ := uninstallDirectory(i.data)
	if !inside(root, exe) && !(purge && inside(data, exe)) {
		return false, nil
	}
	dir, err := os.MkdirTemp("", "iagent-uninstall-")
	if err != nil {
		return false, err
	}
	launched := false
	defer func() {
		if !launched {
			_ = os.RemoveAll(dir)
		}
	}()
	temp, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	if inside(root, temp) || inside(data, temp) {
		return false, fmt.Errorf("临时目录必须位于 Agent 安装和数据目录之外：%s", temp)
	}
	source, err := os.Open(exe)
	if err != nil {
		return false, err
	}
	defer source.Close()
	copyPath := filepath.Join(dir, "uninstall-agent.exe")
	copyFile, err := os.Create(copyPath)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(copyFile, source)
	if err := errors.Join(err, copyFile.Close()); err != nil {
		return false, err
	}

	logPath := filepath.Join(dir, "result.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return false, err
	}
	defer logFile.Close()
	// The installed executable is still mapped until its process exits. The
	// temporary copy enters the same CLI, including the installer lock.
	const script = `[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
Wait-Process -Id ([int]$env:IAGENT_UNINSTALL_PARENT) -ErrorAction SilentlyContinue
$exe = Join-Path $env:IAGENT_UNINSTALL_TEMP 'uninstall-agent.exe'
try {
  $options = @('uninstall', '-install-root', $env:IAGENT_UNINSTALL_ROOT)
  if ($env:IAGENT_UNINSTALL_PURGE -eq 'true') { $options += '-purge' }
  & $exe @options
  exit $LASTEXITCODE
} finally {
  [IO.File]::Delete($exe)
}`
	powershell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.Command(powershell, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"IAGENT_UNINSTALL_PARENT="+strconv.Itoa(os.Getpid()),
		"IAGENT_UNINSTALL_TEMP="+dir,
		"IAGENT_UNINSTALL_ROOT="+i.root,
		"IAGENT_UNINSTALL_PURGE="+strconv.FormatBool(purge),
	)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	detachAgent(cmd)
	if err := cmd.Start(); err != nil {
		return false, err
	}
	_ = cmd.Process.Release()
	launched = true
	fmt.Printf("Agent 卸载已安排，将在此进程退出后完成。结果日志：%s\n", logPath)
	if purge {
		fmt.Printf("将删除本机绑定和会话数据：%s\n", i.data)
	} else {
		fmt.Printf("将保留本机绑定和会话数据：%s\n", i.data)
	}
	return true, nil
}
