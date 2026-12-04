package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	terminalKernel32         = windows.NewLazySystemDLL("kernel32.dll")
	createPseudoConsole      = terminalKernel32.NewProc("CreatePseudoConsole")
	updateTerminalAttributes = terminalKernel32.NewProc("UpdateProcThreadAttribute")
)

type windowsTerminal struct {
	handle        windows.Handle
	input, output *os.File
}

func (pt *windowsTerminal) Read(data []byte) (int, error)  { return pt.output.Read(data) }
func (pt *windowsTerminal) Write(data []byte) (int, error) { return pt.input.Write(data) }
func (pt *windowsTerminal) SetWriteDeadline(deadline time.Time) error {
	return pt.input.SetWriteDeadline(deadline)
}

func (pt *windowsTerminal) Resize(cols, rows int) error {
	return windows.ResizePseudoConsole(pt.handle, windows.Coord{X: int16(cols), Y: int16(rows)})
}

func (pt *windowsTerminal) Close() error {
	inputErr := pt.input.Close()
	// The output reader continues draining while older Windows consoles
	// synchronously shut down. Closing the pipe then unblocks it on all builds.
	windows.ClosePseudoConsole(pt.handle)
	return errors.Join(inputErr, pt.output.Close())
}

func windowsTerminalPipe(direction, access uint32) (*os.File, windows.Handle, error) {
	// ConPTY needs a synchronous pipe end. The Agent's end uses overlapped
	// I/O so a blocked write can be timed out or interrupted during close.
	name := `\\.\pipe\iagent-terminal-` + randomID(18)
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, 0, err
	}
	console, err := windows.CreateNamedPipe(path, direction|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 4096, 0, nil)
	if err != nil {
		return nil, 0, err
	}
	client, err := windows.CreateFile(path, access, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		_ = windows.CloseHandle(console)
		return nil, 0, err
	}
	if err := windows.ConnectNamedPipe(console, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		_ = windows.CloseHandle(client)
		_ = windows.CloseHandle(console)
		return nil, 0, err
	}
	file := os.NewFile(uintptr(client), name)
	if err := file.SetDeadline(time.Time{}); err != nil {
		_ = file.Close()
		_ = windows.CloseHandle(console)
		return nil, 0, err
	}
	return file, console, nil
}

func startTerminalPTY(ctx context.Context, dir string, cols, rows int, script string) (_ terminalDevice, _ func() int, err error) {
	if err := createPseudoConsole.Find(); err != nil {
		return nil, nil, fmt.Errorf("此 Windows 版本不支持 ConPTY: %w", err)
	}
	input, consoleIn, err := windowsTerminalPipe(windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE)
	if err != nil {
		return nil, nil, err
	}
	defer windows.CloseHandle(consoleIn)
	defer func() {
		if err != nil {
			_ = input.Close()
		}
	}()
	output, consoleOut, err := windowsTerminalPipe(windows.PIPE_ACCESS_OUTBOUND, windows.GENERIC_READ)
	if err != nil {
		return nil, nil, err
	}
	defer windows.CloseHandle(consoleOut)
	var handle windows.Handle
	defer func() {
		if err != nil {
			// There is no output reader until the shell has started.
			_ = output.Close()
			if handle != 0 {
				windows.ClosePseudoConsole(handle)
			}
		}
	}()
	if err = windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, consoleIn, consoleOut, 0, &handle); err != nil {
		return nil, nil, err
	}
	process, err := startWindowsTerminalShell(handle, dir, script)
	if err != nil {
		return nil, nil, fmt.Errorf("无法启动终端 Shell: %w", err)
	}
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = windows.TerminateProcess(process, 1)
		close(cancelled)
	})
	return &windowsTerminal{handle, input, output}, func() int {
		defer windows.CloseHandle(process)
		defer func() {
			if !stop() {
				<-cancelled
			}
		}()
		if result, err := windows.WaitForSingleObject(process, windows.INFINITE); err != nil || result != windows.WAIT_OBJECT_0 {
			return -1
		}
		var code uint32
		if err := windows.GetExitCodeProcess(process, &code); err != nil {
			return -1
		}
		return int(code)
	}, nil
}

func startWindowsTerminalShell(console windows.Handle, dir, script string) (windows.Handle, error) {
	shell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	application, err := windows.UTF16PtrFromString(shell)
	if err != nil {
		return 0, err
	}
	args := []string{shell, "-NoLogo", "-NoProfile"}
	if script != "" {
		// Encoding preserves script text and avoids the Windows command line's quote rules.
		command := utf16.Encode([]rune(script + "\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }; exit 0"))
		bytes := make([]byte, 2*len(command))
		for i, value := range command {
			binary.LittleEndian.PutUint16(bytes[2*i:], value)
		}
		args = append(args, "-EncodedCommand", base64.StdEncoding.EncodeToString(bytes))
	}
	command, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args))
	if err != nil {
		return 0, err
	}
	cwd, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return 0, err
	}
	defer attributes.Delete()
	// The attribute takes the HPCON value in the API's pointer argument.
	if ok, _, err := updateTerminalAttributes.Call(uintptr(unsafe.Pointer(attributes.List())), 0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, uintptr(console), unsafe.Sizeof(console), 0, 0); ok == 0 {
		return 0, err
	}
	startup := windows.StartupInfoEx{ProcThreadAttributeList: attributes.List()}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, "TERM")
	})
	env = append(env, "TERM=xterm-256color")
	envBlock := utf16.Encode([]rune(strings.Join(env, "\x00") + "\x00\x00"))
	var process windows.ProcessInformation
	if err := windows.CreateProcess(application, command, nil, nil, false, windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT,
		&envBlock[0], cwd, &startup.StartupInfo, &process); err != nil {
		return 0, err
	}
	_ = windows.CloseHandle(process.Thread)
	return process.Process, nil
}
