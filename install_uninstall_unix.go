//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

func scheduleSelfUninstall(installation, bool) (bool, error) { return false, nil }

func waitForUninstallProcess(context.Context, int) error { return nil }

func removeAgentAutostart(ctx context.Context, home string) error {
	return removeUnixAgentAutostart(ctx, runtime.GOOS, home)
}

func removeUnixAgentAutostart(ctx context.Context, platform, home string) error {
	uid := strconv.Itoa(os.Getuid())
	switch platform {
	case "darwin":
		plist := filepath.Join(home, "Library", "LaunchAgents", "dev.iagent.agent.plist")
		domain := "gui/" + uid
		if !runServiceCommand(ctx, "", "launchctl", "bootout", domain, plist) &&
			runServiceCommand(ctx, "", "launchctl", "list", "dev.iagent.agent") {
			runServiceCommand(ctx, "", "launchctl", "unload", "-w", plist)
		}
		return errors.Join(removeIfPresent(plist), removeIfPresent(filepath.Join(home, ".iagent-browser", "service-macos")))
	case "linux":
		config := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(config) {
			config = filepath.Join(home, ".config")
		}
		userRuntime := os.Getenv("XDG_RUNTIME_DIR")
		if userRuntime == "" {
			userRuntime = filepath.Join("/run/user", uid)
		}
		env := "XDG_RUNTIME_DIR=" + userRuntime
		const service = "iagent-agent.service"
		runServiceCommand(ctx, env, "systemctl", "--user", "disable", "--now", service)
		units := filepath.Join(config, "systemd", "user")
		err := errors.Join(
			removeIfPresent(filepath.Join(units, "default.target.wants", service)),
			removeIfPresent(filepath.Join(units, service)),
			removeIfPresent(filepath.Join(home, ".iagent-browser", "service-linux")),
		)
		runServiceCommand(ctx, env, "systemctl", "--user", "daemon-reload")
		return err
	}
	return nil
}

func runServiceCommand(ctx context.Context, env, name string, args ...string) bool {
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != "" {
		cmd.Env = append(os.Environ(), env)
	}
	return cmd.Run() == nil
}
