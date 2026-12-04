//go:build !windows

package main

import (
	"os"
	"syscall"
)

const ignoreFileOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
