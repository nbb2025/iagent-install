//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	pty "github.com/aymanbagabas/go-pty"
	"golang.org/x/sys/unix"
)

type unixTerminal struct {
	*os.File
	pty pty.UnixPty
}

func (pt *unixTerminal) Resize(cols, rows int) error { return pt.pty.Resize(cols, rows) }

func (pt *unixTerminal) Close() error {
	return errors.Join(pt.File.Close(), pt.pty.Close())
}

func pollableTerminalMaster(master *os.File) (*os.File, error) {
	// The PTY library can leave the master blocking even when Go accepts a
	// deadline, because File.Fd makes a pollable descriptor blocking for
	// ioctls. Register a nonblocking duplicate so deadlines and Close can
	// interrupt I/O on Linux as well as on Darwin.
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	file := os.NewFile(uintptr(fd), master.Name())
	if err := file.SetWriteDeadline(time.Time{}); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func startTerminalPTY(ctx context.Context, dir string, cols, rows int, command string) (terminalDevice, func() int, error) {
	device, err := pty.New()
	if err != nil {
		return nil, nil, err
	}
	unixPTY := device.(pty.UnixPty)
	master, err := pollableTerminalMaster(unixPTY.Master())
	if err != nil {
		_ = unixPTY.Close()
		return nil, nil, fmt.Errorf("无法配置终端 I/O: %w", err)
	}
	pt := &unixTerminal{master, unixPTY}
	if err := pt.Resize(cols, rows); err != nil {
		_ = pt.Close()
		return nil, nil, fmt.Errorf("无法设置终端大小: %w", err)
	}
	shell := resolveTerminalShell(runtime.GOOS, os.Getenv("SHELL"), canExecuteFile, exec.LookPath)
	args := []string{"-i"}
	if command != "" {
		switch filepath.Base(shell) {
		case "zsh", "bash", "sh", "dash", "ksh":
		default:
			shell = "/bin/sh"
		}
		// Login profiles can configure the toolchain and can also change cwd.
		args = []string{"-lc", "cd \"$1\" || exit\n" + command, "iagent-script", dir}
	}
	cmd := unixPTY.CommandContext(ctx, shell, args...)
	if command != "" {
		// A script and its foreground children share the new PTY process group.
		cmd = unixPTY.Command(shell, args...)
	}
	cmd.Dir = dir
	cmd.Env = mergeTerminalEnv(os.Environ(), "TERM=xterm-256color", "SHELL="+shell)
	if err := cmd.Start(); err != nil {
		_ = pt.Close()
		return nil, nil, fmt.Errorf("无法启动终端 Shell: %w", err)
	}
	// Only the child needs a slave descriptor. Keeping the parent's copy
	// prevents the master reader from seeing EOF when the shell exits.
	_ = unixPTY.Slave().Close()
	var stop func() bool
	var cancelled chan struct{}
	if command != "" {
		cancelled = make(chan struct{})
		pid := cmd.Process.Pid
		stop = context.AfterFunc(ctx, func() {
			_ = unix.Kill(-pid, unix.SIGKILL)
			close(cancelled)
		})
	}
	return pt, func() int {
		_ = cmd.Wait()
		if stop != nil && !stop() {
			<-cancelled
		}
		if cmd.ProcessState == nil {
			return -1
		}
		if command != "" && cmd.ProcessState.ExitCode() == -1 {
			if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal())
			}
		}
		return cmd.ProcessState.ExitCode()
	}, nil
}
