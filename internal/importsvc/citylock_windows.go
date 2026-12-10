//go:build windows

package importsvc

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/gastownhall/gascity/internal/citylayout"
	"golang.org/x/sys/windows"
)

// cityLock is an exclusive lock on <city>/.gc/import.lock. Windows cannot
// lock a directory handle the way flock can, so the lock is a file under the
// runtime root, which the config watcher ignores.
type cityLock struct {
	file *os.File
}

func openCityLock(cityPath string) (*cityLock, error) {
	dir := filepath.Join(cityPath, citylayout.RuntimeRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "import.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	return &cityLock{file: file}, nil
}

// tryLock takes the lock without blocking. It reports false when another
// process (or another handle in this one) holds it.
func (l *cityLock) tryLock() (bool, error) {
	var overlapped windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(l.file.Fd()), flags, 0, 1, 0, &overlapped); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (l *cityLock) unlock() error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &overlapped)
}

func (l *cityLock) close() error {
	return l.file.Close()
}
