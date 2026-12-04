package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

type windowsAgentLock windows.Handle

func (lock windowsAgentLock) Close() error {
	return windows.CloseHandle(windows.Handle(lock))
}

func acquireAgentLock(address string) (io.Closer, error) {
	name, err := windows.UTF16PtrFromString(`Global\iAgentBrowser-` + strings.ReplaceAll(address, ":", "-"))
	if err != nil {
		return nil, err
	}
	// The object exists while its creating process holds a handle. It is
	// deliberately unowned so the lock has no dependency on a Go OS thread.
	handle, err := windows.CreateMutex(nil, false, name)
	if err != nil {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		return nil, err
	}
	return windowsAgentLock(handle), nil
}

func isLockInUse(err error) bool {
	return errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func detachAgent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
}

func detachUpgradeHelper(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}

func legacyAgentPID(ctx context.Context, release installRelease, data string) (int, error) {
	script := `$ErrorActionPreference='Stop'; [Console]::OutputEncoding=[Text.UTF8Encoding]::new($false)
$items = @(Get-CimInstance -ClassName Win32_Process -Filter "Name='agent.exe'" | Select-Object ProcessId,ExecutablePath,CommandLine)
ConvertTo-Json -InputObject $items -Compress`
	powershell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", script)
	detachAgent(cmd)
	raw, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	var processes []struct {
		ProcessID      int
		ExecutablePath string
		CommandLine    string
	}
	if err := json.Unmarshal(raw, &processes); err != nil {
		return 0, err
	}
	for _, process := range processes {
		if !samePath(process.ExecutablePath, release.executable()) {
			continue
		}
		argv, err := windows.DecomposeCommandLine(process.CommandLine)
		if err == nil && (len(argv) == 4 || (len(argv) == 6 && argv[4] == "-data" && samePath(argv[5], data))) &&
			argv[1] == "agent" && argv[2] == "-runtime" && samePath(argv[3], release.entry()) {
			return process.ProcessID, nil
		}
	}
	return 0, nil
}

func stopLegacyAgent(ctx context.Context, pid int) error {
	taskkill := filepath.Join(os.Getenv("SystemRoot"), "System32", "taskkill.exe")
	cmd := exec.CommandContext(ctx, taskkill, "/PID", strconv.Itoa(pid), "/T", "/F")
	detachAgent(cmd)
	return cmd.Run()
}
