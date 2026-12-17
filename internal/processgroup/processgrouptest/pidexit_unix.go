//go:build !windows

package processgrouptest

import (
	"errors"
	"os"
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
		select {
		case <-tick.C:
		case <-deadline.C:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d (from %s) still running %s after its caller's timeout (last signal-0 probe: %v)", pid, path, limit, err)
		}
	}
}
