//go:build !windows

package processgrouptest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Where /proc is absent (Darwin, the BSDs), ProcessState asks ps(1).
var procStatusDir = "/proc"

// psTimeout bounds each ps(1) call so a hung ps cannot hang a test.
const psTimeout = 10 * time.Second

// reapPollPeriod is how often the Require helpers re-read the process table.
const reapPollPeriod = 20 * time.Millisecond

// ProcessState reports a process's one-letter state ("R", "S", "Z", ...) and
// whether the process table still holds an entry for it at all. A zombie, a
// child that exited but that its parent never waited on, exists with state
// "Z"; a reaped process does not exist.
//
// kill(pid, 0) succeeds on a zombie, so it cannot tell the two apart; this
// reads the State line of /proc/<pid>/status where /proc exists and asks
// ps(1) elsewhere. Neither looks at /proc/<pid>/task, which gVisor does not
// provide for a zombie.
func ProcessState(pid int) (state string, exists bool, err error) {
	if _, err := os.Stat(procStatusDir + "/self/status"); err == nil {
		data, err := os.ReadFile(procStatusDir + "/" + strconv.Itoa(pid) + "/status")
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		for line := range strings.Lines(string(data)) {
			if value, ok := strings.CutPrefix(line, "State:"); ok {
				if value = strings.TrimSpace(value); value != "" {
					return value[:1], true, nil
				}
				break
			}
		}
		return "", false, fmt.Errorf("pid %d: missing or empty State line", pid)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}

	// Include ourselves so even a missing child must yield successful,
	// nonempty output. A timeout or any other ps error is never absence.
	self := os.Getpid()
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	pids := fmt.Sprintf("%d,%d", pid, self)
	out, err := exec.CommandContext(ctx, "ps", "-o", "pid=,stat=", "-p", pids).Output()
	if ctx.Err() != nil {
		return "", false, fmt.Errorf("ps for pid %d: %w", pid, ctx.Err())
	}
	if err != nil {
		return "", false, fmt.Errorf("ps for pid %d: %w", pid, err)
	}
	return parsePSState(out, pid, self)
}

func parsePSState(out []byte, pid, self int) (string, bool, error) {
	var state string
	var sawSelf bool
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", false, fmt.Errorf("malformed ps row %q", line)
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil || (id != self && id != pid) {
			return "", false, fmt.Errorf("unexpected ps pid %q", fields[0])
		}
		if id == self {
			sawSelf = true
		}
		if id == pid {
			state = fields[1][:1]
		}
	}
	if !sawSelf {
		return "", false, fmt.Errorf("ps omitted control pid %d", self)
	}
	return state, state != "", nil
}

// RequireReaped fails the test unless pid leaves the process table, zombie
// included, within limit. The fixture owns cleanup because a PID alone
// cannot identify a child after its waiter has begun.
//
// It polls because reaping is a kernel-side transition that a background
// waiter does not report to the test.
func RequireReaped(t *testing.T, pid int, limit time.Duration) {
	t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(reapPollPeriod)
	defer tick.Stop()
	for {
		state, exists, err := ProcessState(pid)
		if err == nil && !exists {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("pid %d not reaped within %s: last state %q, exists %t, read error %v", pid, limit, state, exists, err)
		}
	}
}

// RequireRunning fails the test unless pid exists and is not a zombie.
func RequireRunning(t *testing.T, pid int) {
	t.Helper()
	state, exists, err := ProcessState(pid)
	if err != nil {
		t.Fatalf("reading state of pid %d: %v", pid, err)
	}
	if !exists || state == "Z" {
		t.Fatalf("pid %d: state %q, exists %t; want a running process", pid, state, exists)
	}
}

// WaitForFile waits until a test subprocess has created path, its readiness
// marker, and fails the test if that has not happened within limit.
func WaitForFile(t *testing.T, path string, limit time.Duration) {
	t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(reapPollPeriod)
	defer tick.Stop()
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat readiness marker %s: %v", path, err)
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("subprocess did not create readiness marker %s within %s", path, limit)
		}
	}
}

// BlockingScript returns an executable, its readiness marker and a release
// function. Only the test holds the FIFO open for writing, so closing it
// releases this particular child without signaling a possibly reused PID.
func BlockingScript(t *testing.T) (path, ready string, release func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "poller")
	const script = `#!/bin/sh
exec 3<"$0.fifo" || exit 1
: > "$0.ready" || exit 1
read -r line <&3
exit 0
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := path + ".fifo"
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	hold, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		// A late starter must fail its open instead of waiting for a writer.
		if err := os.Remove(fifo); err != nil {
			t.Error(err)
		}
		if err := hold.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(release)
	return path, path + ".ready", release
}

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
	tick := time.NewTicker(reapPollPeriod)
	defer tick.Stop()
	for {
		state, exists, err := ProcessState(pid)
		if err == nil && (!exists || state == "Z" || state == "X" || state == "x") {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child process %d (from %s) still running %s after its caller's timeout (last state %q, read error %v)", pid, path, limit, state, err)
		}
	}
}
