//go:build linux || darwin

package tmux

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The holder removes the lock file at the end of its delivery. A delivery that
// opened the file before that can lock it afterwards, while a third holds the
// new file at the same path.
func TestNudgeLockOnARemovedFileIsNoLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gc-nudge.lock")
	first, err := tryLockNudgeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	late, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Close() //nolint:errcheck // read-only descriptor
	unlockNudgeFile(first, path)
	third, err := tryLockNudgeFile(path)
	if err != nil {
		t.Fatalf("lock after the first delivery's end: %v", err)
	}
	defer unlockNudgeFile(third, path)
	if err := lockOpenNudgeFile(late, path); !errors.Is(err, errNudgeLockHeld) {
		t.Errorf("lock on the removed file: %v, want it held by the third delivery", err)
	}
}
