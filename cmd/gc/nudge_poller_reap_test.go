package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

// useNudgePollerStubForTest points ensureNudgePoller at a shell script with
// the given body, so the test controls when the "poller" exits.
func useNudgePollerStubForTest(t *testing.T, body string) {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "nudge-poller-stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("WriteFile(stub): %v", err)
	}
	orig := nudgePollerExecutable
	nudgePollerExecutable = func() (string, error) { return stub, nil }
	t.Cleanup(func() { nudgePollerExecutable = orig })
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
	useNudgePollerStubForTest(t, "exit 0\n")
	cityPath := t.TempDir()

	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err != nil {
		t.Fatalf("ensureNudgePoller: %v", err)
	}
	pid := readNudgePollerPIDForTest(t, nudgePollerPIDPath(cityPath, "session-worker", "worker"))

	processgrouptest.RequireReaped(t, pid, nudgePollerReapLimit)
}

func TestEnsureNudgePollerReapsPollerKilledAfterPIDWriteFails(t *testing.T) {
	useNudgePollerStubForTest(t, "exec sleep 60\n")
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
	baseline, err := processgrouptest.ZombieChildren()
	if err != nil {
		t.Fatalf("ZombieChildren: %v", err)
	}

	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err == nil {
		t.Fatal("ensureNudgePoller with an unwritable pid file error = nil, want write error")
	}

	processgrouptest.RequireNoNewZombieChildren(t, baseline, nudgePollerReapLimit)
}

func TestEnsureNudgePollerLeavesRunningPollerRunning(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	useNudgePollerStubForTest(t, ": > '"+ready+"'\nexec sleep 60\n")
	cityPath := t.TempDir()

	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err != nil {
		t.Fatalf("ensureNudgePoller: %v", err)
	}
	pid := readNudgePollerPIDForTest(t, nudgePollerPIDPath(cityPath, "session-worker", "worker"))
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		processgrouptest.RequireReaped(t, pid, nudgePollerReapLimit)
	})
	processgrouptest.WaitForFile(t, ready, nudgePollerReapLimit)

	processgrouptest.RequireRunning(t, pid)
}
