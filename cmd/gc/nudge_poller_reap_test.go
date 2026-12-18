package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/processgroup/processgrouptest"
)

// These tests pin gf-x76j: a `gc nudge poll` sidecar started by a gc process
// that keeps running (the supervisor's API mail notify reaches
// ensureNudgePoller through controllerState.NotifyMail) is reaped when it
// exits. Before the fix the starter released the child without waiting on
// it, so every poller that exited stayed a zombie under the supervisor for
// the supervisor's whole life. internal/session's submit tests pin the same
// for the session manager's ensureSessionSubmitPoller.

// nudgePollerReapLimit is the safety deadline for the starter's background
// waiter to reap an exited poller. Reaping normally takes microseconds.
const nudgePollerReapLimit = 10 * time.Second

// useNudgePollerStubForTest installs a poller that exits when the test releases it.
func useNudgePollerStubForTest(t *testing.T) (ready string, release func()) {
	t.Helper()
	stub, ready, release := processgrouptest.BlockingScript(t)
	orig := nudgePollerExecutable
	nudgePollerExecutable = func() (string, error) { return stub, nil }
	t.Cleanup(func() { nudgePollerExecutable = orig })
	return ready, release
}

func readNudgePollerPIDForTest(t *testing.T, pidPath string) int {
	t.Helper()
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", pidPath, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file %s holds %q, want a pid", pidPath, data)
	}
	return pid
}

func TestEnsureNudgePollerReapsPollerThatExitsAfterCallerReturns(t *testing.T) {
	ready, release := useNudgePollerStubForTest(t)
	cityPath := t.TempDir()

	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err != nil {
		t.Fatalf("ensureNudgePoller: %v", err)
	}
	pid := readNudgePollerPIDForTest(t, nudgePollerPIDPath(cityPath, "session-worker", "worker"))

	processgrouptest.WaitForFile(t, ready, nudgePollerReapLimit)
	release()
	processgrouptest.RequireReaped(t, pid, nudgePollerReapLimit)
}

func TestEnsureNudgePollerReapsPollerKilledAfterPIDWriteFails(t *testing.T) {
	useNudgePollerStubForTest(t)
	cityPath := t.TempDir()
	// A non-empty directory where the pid file belongs makes the atomic
	// rename fail after the poller has started, so ensureNudgePoller kills
	// the poller it can no longer track.
	pidPath := nudgePollerPIDPath(cityPath, "session-worker", "worker")
	if err := os.MkdirAll(pidPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", pidPath, err)
	}
	if err := os.WriteFile(filepath.Join(pidPath, "occupied"), nil, 0o644); err != nil {
		t.Fatalf("WriteFile(occupied): %v", err)
	}
	var pid int
	var writeErr error
	err := ensureNudgePollerWithPIDWriter(cityPath, "worker", "session-worker", func(path string, child int) error {
		pid = child
		writeErr = writeNudgePollerPID(path, child)
		return writeErr
	})
	if pid <= 1 || writeErr == nil || !errors.Is(err, writeErr) || !strings.Contains(err.Error(), "write nudge poller pid: renaming temp file") {
		t.Fatalf("pid %d, error %v, want the poller PID and its failed rename (%v)", pid, err, writeErr)
	}
	processgrouptest.RequireReaped(t, pid, nudgePollerReapLimit)
}

func TestEnsureNudgePollerLeavesRunningPollerRunning(t *testing.T) {
	ready, release := useNudgePollerStubForTest(t)
	cityPath := t.TempDir()

	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err != nil {
		t.Fatalf("ensureNudgePoller: %v", err)
	}
	pid := readNudgePollerPIDForTest(t, nudgePollerPIDPath(cityPath, "session-worker", "worker"))
	processgrouptest.WaitForFile(t, ready, nudgePollerReapLimit)

	processgrouptest.RequireRunning(t, pid)
	release()
	processgrouptest.RequireReaped(t, pid, nudgePollerReapLimit)
}
