//go:build !linux && !darwin

package tmux

import (
	"errors"
	"os"
)

// tryLockNudgeFile reports that this platform has no lock gc processes can
// share. Deliveries go on under the lock in memory.
func tryLockNudgeFile(string) (*os.File, error) {
	return nil, errors.New("a lock shared between processes is unsupported on this platform")
}

func unlockNudgeFile(*os.File, string) {}
