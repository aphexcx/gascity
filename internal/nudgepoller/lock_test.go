package nudgepoller

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestWithPIDLockSerializesAndKeepsPerKeyLockFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pollers")
	pidA := filepath.Join(dir, PollerFileStem("sess-a", "agent-a")+".pid")
	pidB := filepath.Join(dir, PollerFileStem("sess-b", "agent-b")+".pid")

	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- WithPIDLock(pidA, func() error {
			close(entered)
			<-release
			return nil
		})
	}()

	<-entered

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- WithPIDLock(pidB, func() error { return nil })
	}()

	select {
	case err := <-secondDone:
		close(release)
		<-firstDone
		t.Fatalf("second WithPIDLock returned while first held lock (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first WithPIDLock: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second WithPIDLock: %v", err)
	}

	for _, pid := range []string{pidA, pidB} {
		if _, err := os.Stat(pid + ".lock"); err != nil {
			t.Fatalf("missing per-key lock for %s: %v", pid, err)
		}
	}
	if _, err := os.Stat(LockPath(dir)); err != nil {
		t.Fatalf("shared lock file %q missing: %v", LockPath(dir), err)
	}
}

// Probe through a separate open file description so the check cannot change
// the holder's flock. A shared probe must conflict with an exclusive holder.
func checkPollerLock(t *testing.T, path string, held bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	if held {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("shared flock on %q = %v, want exclusive holder", path, err)
		}
	} else if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("exclusive flock on released %q: %v", path, err)
	}
}

func TestWithPIDLockIfAvailableFreeKey(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "free.pid")
	// Both entry points must exclude other holders of the same directory
	// lock. Probe it inside each callback without racing two goroutines.
	if err := WithDirLock(dir, func() error {
		checkPollerLock(t, LockPath(dir), true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := WithPIDLockIfAvailable(pid, func() error {
		called = true
		checkPollerLock(t, LockPath(dir), true)
		checkPollerLock(t, pid+".lock", true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("skipped a free key")
	}
	checkPollerLock(t, pid+".lock", false)
	checkPollerLock(t, LockPath(dir), false)
}

func TestWithPIDLockIfAvailableBusyKey(t *testing.T) {
	dir := t.TempDir()
	pid := filepath.Join(dir, "busy.pid")
	holder, err := os.OpenFile(pid+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close() //nolint:errcheck
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	called := false
	done := make(chan error, 1)
	go func() {
		done <- WithPIDLockIfAvailable(pid, func() error {
			called = true
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
		<-done
		t.Fatal("waited for the holder to release a busy key")
	}
	if called {
		t.Fatal("callback ran for a busy key")
	}
	checkPollerLock(t, pid+".lock", true)
	checkPollerLock(t, LockPath(dir), false)
}

func TestWithDirLockAndWithPIDLockMutuallyExclude(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pollers")
	pidPath := filepath.Join(dir, PollerFileStem("sess-worker", "agent")+".pid")

	entered := make(chan struct{})
	release := make(chan struct{})
	dirDone := make(chan error, 1)
	go func() {
		dirDone <- WithDirLock(dir, func() error {
			close(entered)
			<-release
			return nil
		})
	}()

	<-entered

	pidDone := make(chan error, 1)
	go func() {
		pidDone <- WithPIDLock(pidPath, func() error { return nil })
	}()

	select {
	case err := <-pidDone:
		close(release)
		<-dirDone
		t.Fatalf("WithPIDLock returned while WithDirLock held lock (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-dirDone; err != nil {
		t.Fatalf("WithDirLock: %v", err)
	}
	if err := <-pidDone; err != nil {
		t.Fatalf("WithPIDLock: %v", err)
	}
}

func TestWithPIDLockWaitsForExistingLegacyPIDLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pollers")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	pidPath := filepath.Join(dir, PollerFileStem("sess-legacy", "agent")+".pid")
	legacyLockPath := pidPath + ".lock"

	legacyFile, err := os.OpenFile(legacyLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("OpenFile(legacy lock): %v", err)
	}
	defer legacyFile.Close() //nolint:errcheck
	if err := syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("Flock(LOCK_EX): %v", err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			_ = syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_UN)
		}
	}()

	done := make(chan error, 1)
	go func() {
		done <- WithPIDLock(pidPath, func() error { return nil })
	}()

	select {
	case err := <-done:
		t.Fatalf("WithPIDLock returned while existing legacy .pid.lock was held (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	other := make(chan error, 1)
	go func() {
		other <- WithPIDLock(filepath.Join(dir, "other.pid"), func() error { return nil })
	}()
	select {
	case err := <-other:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting for one legacy lock blocked an unrelated key")
	}

	if err := syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("Flock(LOCK_UN): %v", err)
	}
	unlocked = true

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WithPIDLock after legacy unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WithPIDLock did not unblock after legacy unlock")
	}
}

func TestLockPathInodeStaysStable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pollers")
	pidPath := filepath.Join(dir, PollerFileStem("sess-stable", "agent")+".pid")

	if err := WithDirLock(dir, func() error { return nil }); err != nil {
		t.Fatalf("initial WithDirLock: %v", err)
	}
	beforeInfo, err := os.Stat(LockPath(dir))
	if err != nil {
		t.Fatalf("Stat(before): %v", err)
	}

	if err := WithPIDLock(pidPath, func() error { return nil }); err != nil {
		t.Fatalf("WithPIDLock: %v", err)
	}
	afterInfo, err := os.Stat(LockPath(dir))
	if err != nil {
		t.Fatalf("Stat(after): %v", err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("shared pollers.lock inode changed across lock calls (must remain stable)")
	}
}
