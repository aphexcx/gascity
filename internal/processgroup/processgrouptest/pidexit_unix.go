//go:build !windows

package processgrouptest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// procStatusDir is where ProcessState and ZombieChildren read process state.
// Where it is absent (darwin, the BSDs) they ask ps(1) instead.
const procStatusDir = "/proc"

// psTimeout bounds each ps(1) call so a hung ps cannot hang a test.
const psTimeout = 5 * time.Second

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
	if procAvailable() {
		fields, err := readProcStatus(pid)
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return fields.state, true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	text := strings.TrimSpace(string(out))
	var exitErr *exec.ExitError
	if text == "" && errors.As(err, &exitErr) {
		// ps exits non-zero with no output when no process has this pid.
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("ps -o stat= -p %d: %w", pid, err)
	}
	return text[:1], true, nil
}

// ZombieChildren returns the pids of this process's children that have
// exited and have not been reaped.
func ZombieChildren() ([]int, error) {
	self := os.Getpid()
	if procAvailable() {
		entries, err := os.ReadDir(procStatusDir)
		if err != nil {
			return nil, err
		}
		var zombies []int
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			fields, err := readProcStatus(pid)
			if err != nil {
				// The process exited between ReadDir and the read.
				continue
			}
			if fields.ppid == self && fields.state == "Z" {
				zombies = append(zombies, pid)
			}
		}
		return zombies, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,stat=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps -A -o pid=,ppid=,stat=: %w", err)
	}
	var zombies []int
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		if pidErr != nil || ppidErr != nil {
			continue
		}
		if ppid == self && strings.HasPrefix(fields[2], "Z") {
			zombies = append(zombies, pid)
		}
	}
	return zombies, scanner.Err()
}

// RequireReaped fails the test unless pid leaves the process table, zombie
// included, within limit. A process still running at the limit is killed
// before the test fails, so a failing run does not leak it.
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
			if exists && state != "Z" {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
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

// RequireNoNewZombieChildren fails the test unless every zombie child of
// this process that is not in baseline is reaped within limit. Take baseline
// with ZombieChildren before the code under test starts its child.
func RequireNoNewZombieChildren(t *testing.T, baseline []int, limit time.Duration) {
	t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(reapPollPeriod)
	defer tick.Stop()
	for {
		zombies, err := ZombieChildren()
		var fresh []int
		for _, pid := range zombies {
			if !slices.Contains(baseline, pid) {
				fresh = append(fresh, pid)
			}
		}
		if err == nil && len(fresh) == 0 {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("zombie children of pid %d not reaped within %s: %v (baseline %v, read error %v)", os.Getpid(), limit, fresh, baseline, err)
		}
	}
}

type procStatusFields struct {
	state string
	ppid  int
}

func procAvailable() bool {
	_, err := os.Stat(procStatusDir + "/self/status")
	return err == nil
}

// readProcStatus reads the State and PPid lines of /proc/<pid>/status.
func readProcStatus(pid int) (procStatusFields, error) {
	data, err := os.ReadFile(procStatusDir + "/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return procStatusFields{}, err
	}
	var fields procStatusFields
	var sawState, sawPPid bool
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "State":
			if value == "" {
				return procStatusFields{}, fmt.Errorf("pid %d: empty State line", pid)
			}
			fields.state = value[:1]
			sawState = true
		case "PPid":
			ppid, err := strconv.Atoi(value)
			if err != nil {
				return procStatusFields{}, fmt.Errorf("pid %d: PPid %q: %w", pid, value, err)
			}
			fields.ppid = ppid
			sawPPid = true
		}
	}
	if err := scanner.Err(); err != nil {
		return procStatusFields{}, err
	}
	if !sawState || !sawPPid {
		return procStatusFields{}, fmt.Errorf("pid %d: status lacks State or PPid", pid)
	}
	return fields, nil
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
