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

// WithPIDLock serializes PID changes with both directory-lock users and
// older processes that take only the per-key lock. Neither inode is removed.
// The release after the one shipping #266 may retire and prune per-key
// locks once no pre-#266 build can open or wait on them.
func WithPIDLock(pidPath string, fn func() error) error {
	return withPIDLock(pidPath, true, fn)
}

// WithPIDLockIfAvailable takes the same directory lock as WithPIDLock, but
// skips fn and returns nil if another process holds the per-key lock.
func WithPIDLockIfAvailable(pidPath string, fn func() error) error {
	return withPIDLock(pidPath, false, fn)
}

func withPIDLock(pidPath string, wait bool, fn func() error) error {
	for {
		var busy *os.File
		err := WithDirLock(filepath.Dir(pidPath), func() error {
			f, err := os.OpenFile(pidPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return fmt.Errorf("opening nudge poller key lock: %w", err)
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if errors.Is(err, syscall.EWOULDBLOCK) {
				if !wait {
					return f.Close()
				}
				busy = f
				return nil
			}
			defer f.Close() //nolint:errcheck
			if err != nil {
				return fmt.Errorf("locking nudge poller key: %w", err)
			}
			defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
			return fn()
		})
		if busy == nil {
			return err
		}
		// Wait outside the directory lock. Drop the key before retrying:
		// another build may take the two locks in directory-first order.
		// Reopening under the directory lock always locks the current inode,
		// even if a previous build unlinked the one we waited on.
		err = syscall.Flock(int(busy.Fd()), syscall.LOCK_EX)
		closeErr := busy.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("waiting for nudge poller key: %w", errors.Join(err, closeErr))
		}
	}
}
