package importsvc

import (
	"fmt"
	"time"
)

// DefaultLockWait is how long an add or remove waits for another one on the
// same city before it ends busy.
const DefaultLockWait = 30 * time.Second

// cityLockPoll is how often a waiting add retries a held lock: the OS locks
// used here have no timeout of their own.
const cityLockPoll = 25 * time.Millisecond

// withCityLock runs fn holding the city's import lock, so two adds (or an add
// and a remove) on one city cannot both read the import table and each write
// over the other. It is not the controller's lock, which a running city holds
// for its whole life. A lock held past wait ends with ErrBusy.
func withCityLock(cityPath string, wait time.Duration, fn func() error) error {
	lock, err := openCityLock(cityPath)
	if err != nil {
		return fmt.Errorf("%w: opening the city import lock: %w", ErrScopeLoad, err)
	}
	defer lock.close() //nolint:errcheck // closing the handle also releases the lock

	deadline := time.Now().Add(wait)
	for {
		locked, err := lock.tryLock()
		if err != nil {
			return fmt.Errorf("%w: locking the city for import: %w", ErrInstallFailed, err)
		}
		if locked {
			break
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: waited %s for the import lock on %s", ErrBusy, wait, cityPath)
		}
		time.Sleep(cityLockPoll)
	}
	defer lock.unlock() //nolint:errcheck // closing the handle also releases the lock
	return fn()
}
