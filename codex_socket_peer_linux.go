//go:build !pi_desktop_bridge

package main

import (
	"net"
	"os"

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
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil {
			peerErr = err
			return
		}
		if cred.Uid != uint32(os.Geteuid()) {
			peerErr = os.ErrPermission
			return
		}
		pid = int(cred.Pid)
	})
	if err != nil {
		return 0, err
	}
	return pid, peerErr
}
