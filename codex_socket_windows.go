//go:build !pi_desktop_bridge

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SIO_AF_UNIX_GETPEERPID is _WSAIOR(IOC_VENDOR, 256) in afunix.h.
const codexUnixPeerPID = 0x58000100

func codexPeerPID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid, written uint32
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		peerErr = windows.WSAIoctl(windows.Handle(fd), codexUnixPeerPID, nil, 0, (*byte)(unsafe.Pointer(&pid)), 4, &written, nil, 0)
	})
	if err != nil {
		return 0, err
	}
	if peerErr != nil {
		return 0, peerErr
	}
	if pid == 0 {
		return 0, os.ErrPermission
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return 0, err
	}
	defer token.Close()
	peer, err := token.GetTokenUser()
	if err != nil {
		return 0, err
	}
	currentToken := windows.GetCurrentProcessToken()
	current, err := currentToken.GetTokenUser()
	if err != nil {
		return 0, err
	}
	if !peer.User.Sid.Equals(current.User.Sid) || token.IsElevated() != currentToken.IsElevated() {
		return 0, os.ErrPermission
	}
	return int(pid), nil
}

func codexSecurePath(path string, directory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if directory != info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return os.ErrPermission
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	owner, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	sid, _, err := owner.Owner()
	if err != nil || !sid.Equals(user.User.Sid) {
		return os.ErrPermission
	}
	if !directory {
		// Check the AF_UNIX reparse tag before accepting or removing an entry.
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return err
		}
		handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(handle)
		var attributes struct{ FileAttributes, ReparseTag uint32 }
		if err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo,
			(*byte)(unsafe.Pointer(&attributes)), uint32(unsafe.Sizeof(attributes))); err != nil {
			return err
		}
		const afUnixReparseTag = 0x80000023
		if attributes.ReparseTag != afUnixReparseTag {
			return os.ErrPermission
		}
		return nil
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")(A;OICI;FA;;;SY)")
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func codexPrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return codexSecurePath(path, true)
}

func codexBindSocket(path string) (*net.UnixListener, error) {
	return net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
}

func codexRuntimeDir() (string, error) {
	dir, err := os.MkdirTemp("", "iagent-codex-")
	if err != nil {
		return "", err
	}
	if err := codexSecurePath(dir, true); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}

func codexDeadSocket(err error) bool { return errors.Is(err, windows.WSAECONNREFUSED) }
func codexSyncDir(string) error      { return nil } // Go cannot flush a directory handle on Windows.

func codexAtomicReplace(from, to string) error {
	source, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(source, target, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func codexTrustedOwner(os.FileInfo) bool { return true }

func codexLegacyProcessArgs(int) ([]string, error)               { return nil, os.ErrInvalid }
func codexLegacyProcessCwd(context.Context, int) (string, error) { return "", os.ErrInvalid }
