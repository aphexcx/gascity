//go:build !windows

package processgrouptest

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// RequireProcessGoneFromPIDFile reads the pid a test subprocess recorded at
// path and fails the test unless that process has exited within limit. A
// survivor is killed before the test fails, so a failing run never leaks it.
//
// It polls because a process the test did not start gives no exit signal to
// wait on: a grandchild reparented away from the test is a black-box boundary.
func RequireProcessGoneFromPIDFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read child pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("child pid file %s holds %q, want a pid", path, data)
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		// Signal 0 still succeeds for an orphan whose new parent hasn't
		// reaped it. An unreadable stat file isn't proof of exit.
		if runtime.GOOS == "linux" && err == nil {
			stat, readErr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
			if readErr == nil && linuxProcessExited(string(stat)) {
				return
			}
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d (from %s) still running %s after its caller's timeout (last signal-0 probe: %v)", pid, path, limit, err)
		}
	}
}

// linuxProcessExited checks the state following /proc/<pid>/stat's comm
// field. The command itself can contain spaces and closing parentheses.
func linuxProcessExited(stat string) bool {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return false
	}
	fields := strings.Fields(stat[end+1:])
	return len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X" || fields[0] == "x")
}
