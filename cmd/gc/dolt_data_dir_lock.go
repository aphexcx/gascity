package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// Dolt holds an exclusive flock on each database's `.dolt/noms/LOCK` for the
// whole life of the store — from open until the chunk journal is flushed and
// the store is closed. A second `dolt sql-server` binding the same data_dir
// while that lock is held races the prior instance's journal flush and
// corrupts the noms journal (gastownhall/gascity#3174). These helpers probe
// that on-disk lock so lifecycle operations can key their singleton guard on
// what dolt actually enforces, rather than on TCP readiness or PID files.

// managedDoltDataDirLockPollInterval is the cadence for re-probing a held
// dolt store lock while waiting for release.
const managedDoltDataDirLockPollInterval = 250 * time.Millisecond

// Where the kernel shows who holds a store lock: its lock table, and the
// procfs mount whose per-PID directories list open descriptors. Replaced only
// by tests.
var (
	managedDoltProcLocksPath = "/proc/locks"
	managedDoltProcRoot      = "/proc"
)

// managedDoltDataDirLockFiles returns the existing dolt exclusive store lock
// files under dataDir: the root-level `.dolt/noms/LOCK` when dataDir is
// itself a dolt directory, plus the per-database `<db>/.dolt/noms/LOCK`
// paths. Candidates are stat'd directly — never globbed — because glob
// metacharacters in the literal dataDir path (an unmatched `[` errors out, a
// valid `[x]`/`?`/`*` matches the wrong directories) would silently disable
// the guard and re-open the #3174 race for any city at such a path.
func managedDoltDataDirLockFiles(dataDir string) []string {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil
	}
	var files []string
	appendLockCandidate := func(path string) {
		_, err := os.Stat(path)
		switch {
		case err == nil:
			files = append(files, path)
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			// No store at this path — nothing to probe.
		default:
			// Unknowable lock state: fail open to keep the legacy behavior,
			// but say so (the guard is silently disabled otherwise).
			fmt.Fprintf(os.Stderr, "warning: cannot probe dolt store lock %s: %v; treating as free (gastownhall/gascity#3174)\n", path, err)
		}
	}
	appendLockCandidate(filepath.Join(dataDir, ".dolt", "noms", "LOCK"))
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			fmt.Fprintf(os.Stderr, "warning: cannot enumerate dolt databases under %s: %v; per-database store locks not probed (gastownhall/gascity#3174)\n", dataDir, err)
		}
		return files
	}
	for _, entry := range entries {
		appendLockCandidate(filepath.Join(dataDir, entry.Name(), ".dolt", "noms", "LOCK"))
	}
	return files
}

// managedDoltDataDirHeldLocks probes each dolt store lock under dataDir with
// a non-blocking flock and returns every lock currently held by a live
// process, in enumeration order. A free lock is acquired and released within
// the probe; callers run this only before spawning or after signaling a
// server, never while a healthy owned server should keep its lock.
func managedDoltDataDirHeldLocks(dataDir string) []string {
	var held []string
	for _, path := range managedDoltDataDirLockFiles(dataDir) {
		f, err := os.Open(path) //nolint:gosec // path derives from the managed data dir layout
		if err != nil {
			// Vanishing between enumeration and open means the store was removed —
			// genuinely free. Anything else means the lock state is unknowable;
			// fail open to keep the legacy behavior, but say so (the guard is
			// silently disabled otherwise). Mirrors the disk-preflight
			// fail-open-with-warning convention.
			if !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "warning: cannot probe dolt store lock %s: %v; treating as free (gastownhall/gascity#3174)\n", path, err)
			}
			continue
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			continue
		}
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			held = append(held, path)
			continue
		}
		fmt.Fprintf(os.Stderr, "warning: cannot probe dolt store lock %s: %v; treating as free (gastownhall/gascity#3174)\n", path, err)
	}
	return held
}

// managedDoltDataDirLockHolder returns the path of the first dolt store lock
// under dataDir held by a live process, or "" when every lock is free.
func managedDoltDataDirLockHolder(dataDir string) string {
	held := managedDoltDataDirHeldLocks(dataDir)
	if len(held) == 0 {
		return ""
	}
	return held[0]
}

// waitForManagedDoltDataDirLockFree blocks until no live process holds a dolt
// exclusive store lock under dataDir, or timeout elapses. Lock release on a
// clean dolt shutdown happens only after the chunk journal is flushed, so a
// successful return also means the prior instance finished writing. On
// timeout it returns an error naming the held lock — callers fail closed
// rather than racing the holder. A non-positive timeout probes exactly once.
func waitForManagedDoltDataDirLockFree(dataDir string, timeout time.Duration) error {
	holder := managedDoltDataDirLockHolder(dataDir)
	if holder == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		remain := time.Until(deadline)
		if remain < managedDoltDataDirLockPollInterval {
			time.Sleep(remain)
		} else {
			time.Sleep(managedDoltDataDirLockPollInterval)
		}
		holder = managedDoltDataDirLockHolder(dataDir)
		if holder == "" {
			return nil
		}
	}
	return fmt.Errorf("dolt exclusive store lock %s is still held by a live process after %s; a prior dolt sql-server has not released the data dir", holder, timeout)
}

// managedDoltLockHolders is one reading of who holds a store lock.
type managedDoltLockHolders struct {
	pids []int
	// fromOpenFiles says the kernel has no lock table, so pids are the
	// processes seen with the lock file open.
	fromOpenFiles bool
	// unread are the live processes of this user whose descriptors could not
	// be read.
	unread []int
	// unreadOthers counts the live processes of other users whose descriptors
	// could not be read.
	unreadOthers int
}

// source says where the holders were read, for a refusal or a log line.
func (h managedDoltLockHolders) source(procLocksPath string) string {
	if !h.fromOpenFiles {
		return procLocksPath
	}
	return fmt.Sprintf("the open files under %s, as %s does not exist; not counted: %d unreadable process(es) of other users", managedDoltProcRoot, procLocksPath, h.unreadOthers)
}

// waitManagedDoltSIGKILLLockGate gates a SIGKILL on the dolt exclusive store
// lock being free or held solely by the process being terminated. It blocks
// until the gate is safe, pid exits, or lockWindow elapses. A measurement
// failure or any other holder fails closed to protect the journal
// (gastownhall/gascity#3174). startTicks is pid's start time as read before its
// SIGTERM; gracePeriod is the SIGTERM grace that already elapsed, reported in
// the error for context. When the clearance rests on the open files instead of
// the kernel's lock table, basis says so and the caller logs it with the
// SIGKILL.
func waitManagedDoltSIGKILLLockGate(pid int, startTicks uint64, dataDir string, alive func(int) bool, gracePeriod, lockWindow, pollInterval time.Duration) (basis string, err error) {
	return waitManagedDoltSIGKILLLockGateWithProcLocks(pid, startTicks, dataDir, alive, gracePeriod, lockWindow, pollInterval, managedDoltProcLocksPath)
}

// waitManagedDoltSIGKILLLockGateWithProcLocks evaluates the gate against
// every held lock under dataDir, not just the first: with several databases
// in one data dir, keying on a single lock would let os.ReadDir ordering
// decide whether the sole-holder exception applies. SIGKILL is permitted only
// once every held lock resolves to exactly pid.
func waitManagedDoltSIGKILLLockGateWithProcLocks(pid int, startTicks uint64, dataDir string, alive func(int) bool, gracePeriod, lockWindow, pollInterval time.Duration, procLocksPath string) (basis string, err error) {
	lockDeadline := time.Now().Add(lockWindow)
	for {
		if !alive(pid) {
			return "", nil
		}
		blocker, holders, measureErr := managedDoltSIGKILLLockBlocker(dataDir, pid, startTicks, procLocksPath)
		if blocker == "" {
			if !holders.fromOpenFiles {
				return "", nil
			}
			return "sole holder of its store locks, read from " + holders.source(procLocksPath), nil
		}
		if !time.Now().Before(lockDeadline) {
			base := fmt.Sprintf("pid %d did not exit within %s and a live process still holds dolt exclusive store lock %s; refusing SIGKILL mid-journal-write (gastownhall/gascity#3174)", pid, gracePeriod, blocker)
			if measureErr != nil {
				return "", fmt.Errorf("%s; could not measure lock ownership: %w", base, measureErr)
			}
			if len(holders.pids) == 0 {
				if holders.fromOpenFiles {
					return "", fmt.Errorf("%s; could not measure lock ownership: flock probe reports held but no process seen has it open, read from %s", base, holders.source(procLocksPath))
				}
				return "", fmt.Errorf("%s; could not measure lock ownership: flock probe reports held but %s has no matching FLOCK row", base, procLocksPath)
			}
			otherPIDs := make([]int, 0, len(holders.pids))
			for _, holderPID := range holders.pids {
				if holderPID != pid {
					otherPIDs = append(otherPIDs, holderPID)
				}
			}
			return "", fmt.Errorf("%s; other holder pid(s): %v, read from %s", base, otherPIDs, holders.source(procLocksPath))
		}
		time.Sleep(pollInterval)
	}
}

// managedDoltSIGKILLLockBlocker returns the first held lock under dataDir
// that does not resolve to pid alone, along with its measured holders and any
// measurement failure. An empty path means every held lock (if any) is held
// solely by pid, so SIGKILL is safe; the holders are then the last reading.
//
// Holders read from the open files need two things more. Every live process of
// this user must have been read, pid among them. And pid must still be the
// process that was sent SIGTERM: the reading rests on that process having kept
// the lock file open for the whole grace, which says nothing about a successor
// of its PID.
//
//nolint:staticcheck // SA4023 on non-Linux builds only: there the holder lookup always fails closed (dolt_data_dir_lock_other.go).
func managedDoltSIGKILLLockBlocker(dataDir string, pid int, startTicks uint64, procLocksPath string) (string, managedDoltLockHolders, error) {
	var holders managedDoltLockHolders
	for _, held := range managedDoltDataDirHeldLocks(dataDir) {
		var err error
		holders, err = managedDoltLockHolderPIDs(held, procLocksPath)
		if err != nil {
			return held, managedDoltLockHolders{}, err
		}
		if len(holders.unread) > 0 {
			return held, holders, fmt.Errorf("could not read the open files of pid(s) %v; holders read from %s", holders.unread, holders.source(procLocksPath))
		}
		if len(holders.pids) != 1 || holders.pids[0] != pid {
			return held, holders, nil
		}
		if holders.fromOpenFiles && (startTicks == 0 || readProcStartTimeTicks(pid) != startTicks) {
			return held, holders, fmt.Errorf("pid %d is not known to be the process that was sent SIGTERM; holders read from %s", pid, holders.source(procLocksPath))
		}
	}
	return "", holders, nil
}

// appendManagedDoltLog adds a line of gc's own to the managed server's log, the
// file every managed-dolt failure points the operator to. The provider script
// drops what the gc helper prints when an operation succeeds, so the log is
// where a forced stop can still be read afterwards.
func appendManagedDoltLog(logFile, message string) {
	line := time.Now().UTC().Format(time.RFC3339) + " gc: " + message + "\n"
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		_, err = f.WriteString(line)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		log.Printf("%s (not in the managed dolt log: %v)", message, err)
	}
}

// resolveManagedDoltLockReleaseTimeout returns the configured wait window for
// dolt's on-disk exclusive lock. Reads `[dolt].dolt_lock_release_timeout`
// from city.toml when available; falls back to
// config.DefaultDoltLockReleaseTimeout when the config cannot be loaded.
// Mirrors resolveManagedDoltStopTimeout's empty-cityPath guard.
func resolveManagedDoltLockReleaseTimeout(cityPath string) time.Duration {
	if strings.TrimSpace(cityPath) == "" {
		return config.DefaultDoltLockReleaseTimeout
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil || cfg == nil {
		return config.DefaultDoltLockReleaseTimeout
	}
	return cfg.Dolt.DoltLockReleaseTimeoutDuration()
}
