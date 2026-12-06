//go:build !pi_desktop_bridge && !darwin && !linux && !windows

package main

import "net"

func codexPeerPID(*net.UnixConn) (int, error) {
	return 0, codexProblem("UNSUPPORTED", "This platform cannot authenticate private Codex sockets")
}
