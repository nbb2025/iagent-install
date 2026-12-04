//go:build !windows

package main

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWorkspaceListWithFIFOIgnoreFile(t *testing.T) {
	w, pr := projectForTest(t)
	fifo := filepath.Join(pr.Path, ".gitignore")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := w.files(pr, "files.list", ".", "", "", "")
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		// Release a blocked reader when running against the old implementation.
		if fd, err := unix.Open(fifo, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
		t.Fatal("listDir blocked opening a FIFO .gitignore with no writer")
	}
}
