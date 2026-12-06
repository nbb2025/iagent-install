//go:build pi_desktop_bridge

package main

import (
	"embed"
	"fmt"
	"os"
)

// The test suite also exercises Relay's HTTP handler in this build.
var assets embed.FS

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: iagent-bridge enroll | bridge | version")
		os.Exit(1)
	}
	if err := runBridgeCLI(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
