//go:build linux || darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// mailPipeBytesBuffered returns how many bytes a pipe or socket on stdin
// holds right now (FIONREAD). It never waits for a writer.
func mailPipeBytesBuffered(stdin *os.File) (int, error) {
	rc, err := stdin.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var ioctlErr error
	if err := rc.Control(func(fd uintptr) { n, ioctlErr = unix.IoctlGetInt(int(fd), mailFIONREAD) }); err != nil {
		return 0, err
	}
	return n, ioctlErr
}
