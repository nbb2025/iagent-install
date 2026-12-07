//go:build !pi_desktop_bridge

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"strconv"

	"golang.org/x/sys/unix"
)

func codexPeerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err != nil {
			peerErr = err
			return
		}
		if cred.Uid != uint32(os.Geteuid()) {
			peerErr = os.ErrPermission
			return
		}
		pid, peerErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	})
	if err != nil {
		return 0, err
	}
	return pid, peerErr
}

func codexLegacyProcessArgs(pid int) ([]string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return nil, err
	}
	if info.Eproc.Ucred.Uid != uint32(os.Geteuid()) || info.Proc.P_pid != int32(pid) {
		return nil, os.ErrPermission
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, os.ErrInvalid
	}
	count := binary.NativeEndian.Uint32(raw[:4])
	_, remaining, found := bytes.Cut(raw[4:], []byte{0}) // Skip the executable path.
	if !found || count == 0 || count > uint32(len(remaining)) {
		return nil, os.ErrInvalid
	}
	remaining = bytes.TrimLeft(remaining, "\x00")
	args := make([]string, 0, count)
	for range count {
		var arg []byte
		arg, remaining, found = bytes.Cut(remaining, []byte{0})
		if !found {
			return nil, os.ErrInvalid
		}
		args = append(args, string(arg))
	}
	return args, nil
}

func codexLegacyProcessCwd(ctx context.Context, pid int) (string, error) {
	raw, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-F0n").Output()
	if err != nil {
		return "", err
	}
	for _, field := range bytes.Split(raw, []byte{0}) {
		if path, ok := bytes.CutPrefix(field, []byte{'n'}); ok {
			return string(path), nil
		}
	}
	return "", os.ErrInvalid
}
