//go:build !pi_desktop_bridge && !windows

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

func codexSecurePath(path string, directory bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return os.ErrPermission
	}
	if directory {
		if !info.IsDir() {
			return os.ErrInvalid
		}
		return os.Chmod(path, 0700)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return os.ErrPermission
	}
	return nil
}

func codexPrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return os.ErrPermission
	}
	return codexSecurePath(path, true)
}

func codexBindSocket(path string) (*net.UnixListener, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func codexRuntimeDir() (string, error) {
	base := os.TempDir()
	if len(filepath.Join(base, "iagent-codex-1234567890", "native-123.sock")) >= 100 {
		base = "/tmp"
	}
	return os.MkdirTemp(base, "iagent-codex-")
}

func codexSyncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func codexDeadSocket(err error) bool { return errors.Is(err, syscall.ECONNREFUSED) }

func codexAtomicReplace(from, to string) error { return os.Rename(from, to) }

func codexTrustedOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Geteuid()))
}
