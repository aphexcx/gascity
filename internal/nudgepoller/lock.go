package nudgepoller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// LockFileName is the shared directory-level flock mutex file for all nudge
// poller lifecycle operations (spawning from cmd/gc and internal/session,
// poller lease acquisition, city stop, and stale-poller reaping).
const LockFileName = "pollers.lock"

// LockPath returns the path to the shared directory-level poller lock file
// inside pollersDir. Its inode is never unlinked so concurrent flock acquirers
// always serialize on the same inode.
func LockPath(pollersDir string) string {
	return filepath.Join(pollersDir, LockFileName)
}

// WithDirLock acquires an exclusive flock on the shared directory-level lock
// inside pollersDir, runs fn, and releases the lock.
func WithDirLock(pollersDir string, fn func() error) error {
	if err := os.MkdirAll(pollersDir, 0o755); err != nil {
		return fmt.Errorf("creating nudge poller dir: %w", err)
	}
	lockPath := LockPath(pollersDir)
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening nudge poller lock: %w", err)
	}
	defer lockFile.Close() //nolint:errcheck
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("locking nudge poller: %w", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

// WithPIDLock serializes poller lifecycle operations for pidPath across all
// packages through the shared directory-level pollers.lock.
//
// If a legacy per-key <key>.pid.lock file already exists on disk (left or held
// by a pre-roll binary), WithPIDLock also waits for an exclusive flock on that
// file while holding pollers.lock. The legacy file is opened without O_CREATE
// so current builds never create per-key lock files, and because the stale
// poller reaper also holds pollers.lock before unlinking orphaned legacy lock
// files, the legacy inode cannot be unlinked while WithPIDLock opens or locks
// it.
func WithPIDLock(pidPath string, fn func() error) error {
	return WithDirLock(filepath.Dir(pidPath), func() error {
		return withExistingLegacyPIDLock(pidPath+".lock", fn)
	})
}

func withExistingLegacyPIDLock(legacyLockPath string, fn func() error) error {
	legacyFile, err := os.OpenFile(legacyLockPath, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return fn()
	}
	if err != nil {
		return fmt.Errorf("opening legacy nudge poller lock: %w", err)
	}
	defer legacyFile.Close() //nolint:errcheck
	if err := syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("locking legacy nudge poller: %w", err)
	}
	defer syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}
