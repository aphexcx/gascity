//go:build !windows

package importsvc

import (
	"errors"
	"os"
	"syscall"
)

// cityLock is an exclusive flock on the city (or pack root) directory itself.
// Locking the directory creates nothing on disk, and every path that reaches
// the directory, symlinked or not, contends for the same lock.
type cityLock struct {
	dir *os.File
}

func openCityLock(cityPath string) (*cityLock, error) {
	dir, err := os.Open(cityPath)
	if err != nil {
		return nil, err
	}
	return &cityLock{dir: dir}, nil
}

// tryLock takes the lock without blocking. It reports false when another
// process (or another handle in this one) holds it.
func (l *cityLock) tryLock() (bool, error) {
	if err := syscall.Flock(int(l.dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (l *cityLock) unlock() error {
	return syscall.Flock(int(l.dir.Fd()), syscall.LOCK_UN)
}

func (l *cityLock) close() error {
	return l.dir.Close()
}
