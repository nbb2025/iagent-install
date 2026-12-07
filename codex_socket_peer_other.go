//go:build !pi_desktop_bridge && !darwin && !linux && !windows

package main

import (
	"context"
	"net"
	"os"
)

func codexPeerPID(*net.UnixConn) (int, error) {
	return 0, codexProblem("UNSUPPORTED", "This platform cannot authenticate private Codex sockets")
}

func codexLegacyProcessArgs(int) ([]string, error)               { return nil, os.ErrInvalid }
func codexLegacyProcessCwd(context.Context, int) (string, error) { return "", os.ErrInvalid }
