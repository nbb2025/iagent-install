//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func acquireAgentLock(address string) (io.Closer, error) {
	return net.ListenPacket("udp4", address)
}

func isLockInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}

func detachAgent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func detachUpgradeHelper(cmd *exec.Cmd) { detachAgent(cmd) }

func legacyAgentPID(ctx context.Context, release installRelease, data string) (int, error) {
	raw, err := exec.CommandContext(ctx, "/bin/ps", "-axww", "-o", "pid=,command=").Output()
	if err != nil {
		return 0, err
	}
	expected := release.executable() + " agent -runtime " + release.entry()
	withData := expected + " -data " + data
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		index := bytes.IndexAny(line, " \t")
		if index <= 0 {
			continue
		}
		command := string(bytes.TrimSpace(line[index:]))
		if command == expected || command == withData {
			return strconv.Atoi(string(line[:index]))
		}
	}
	return 0, nil
}

func stopLegacyAgent(ctx context.Context, pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}
