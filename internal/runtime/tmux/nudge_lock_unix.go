//go:build linux || darwin

package tmux

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// tryLockNudgeFile takes the lock at path if it is free. The lock is the
// kernel's and ends with the process, so a killed gc never keeps a session
// locked.
func tryLockNudgeFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockOpenNudgeFile(file, path); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// lockOpenNudgeFile locks file, which was opened at path.
//
// The holder removes the file when it is done, so that sessions which come and
// go leave none behind. A lock on a file that is no longer the one at path was
// released between the open and the lock, and guards nothing.
func lockOpenNudgeFile(file *os.File, path string) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || (err == nil && !isFileAt(file, path)) {
		return errNudgeLockHeld
	}
	if err != nil {
		return fmt.Errorf("locking %s: %w", path, err)
	}
	return nil
}

// unlockNudgeFile ends the lock tryLockNudgeFile took. A file that cannot be
// removed is the next delivery's to lock.
func unlockNudgeFile(file *os.File, path string) {
	if isFileAt(file, path) {
		_ = os.Remove(path)
	}
	// A child forked right now holds the descriptor until its exec: unlock
	// rather than count on the close.
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}

// isFileAt reports whether path still names file.
func isFileAt(file *os.File, path string) bool {
	held, err := file.Stat()
	if err != nil {
		return false
	}
	named, err := os.Lstat(path)
	return err == nil && os.SameFile(held, named)
}
