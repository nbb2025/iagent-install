//go:build !pi_desktop_bridge && !darwin

package main

import "context"

type codexDesktopLaunch struct{}

func findCodexDesktop(context.Context) (string, string, error) {
	return "", "", codexProblem("UNSUPPORTED", "The official Desktop launcher requires macOS")
}

func (g *codexGateway) launchDesktop(context.Context) (codexCLIStatus, error) {
	return codexCLIStatus{}, codexProblem("UNSUPPORTED", "The official Desktop launcher requires macOS")
}

func (g *codexGateway) closeDesktop()              {}
func (g *codexGateway) observeDesktop(int, string) {}
