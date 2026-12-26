//go:build linux

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

type managedDoltProcLock struct {
	pid                 int
	major, minor, inode uint64
}

func parseManagedDoltProcFlock(line string) (managedDoltProcLock, bool, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[1] != "FLOCK" {
		return managedDoltProcLock{}, false, nil
	}
	if len(fields) < 8 {
		return managedDoltProcLock{}, true, fmt.Errorf("expected at least 8 fields")
	}
	pid, err := strconv.Atoi(fields[4])
	if err != nil {
		return managedDoltProcLock{}, true, fmt.Errorf("pid %q: %w", fields[4], err)
	}
	deviceInode := strings.Split(fields[5], ":")
	if len(deviceInode) != 3 {
		return managedDoltProcLock{}, true, fmt.Errorf("device and inode %q", fields[5])
	}
	major, err := strconv.ParseUint(deviceInode[0], 16, 64)
	if err != nil {
		return managedDoltProcLock{}, true, fmt.Errorf("major %q as hexadecimal: %w", deviceInode[0], err)
	}
	minor, err := strconv.ParseUint(deviceInode[1], 16, 64)
	if err != nil {
		return managedDoltProcLock{}, true, fmt.Errorf("minor %q as hexadecimal: %w", deviceInode[1], err)
	}
	inode, err := strconv.ParseUint(deviceInode[2], 10, 64)
	if err != nil {
		return managedDoltProcLock{}, true, fmt.Errorf("inode %q as decimal: %w", deviceInode[2], err)
	}
	return managedDoltProcLock{pid: pid, major: major, minor: minor, inode: inode}, true, nil
}

// managedDoltLockHolderPIDs returns the PIDs holding an flock on lockPath.
// It reads procLocksPath for FLOCK rows, and confirms each candidate against
// the descriptors under procRoot. A kernel without a lock table is read from
// the descriptors alone.
func managedDoltLockHolderPIDs(lockPath, procLocksPath string) (managedDoltLockHolders, error) {
	return managedDoltLockHolderPIDsWithProcRoot(lockPath, procLocksPath, managedDoltProcRoot)
}

// managedDoltLockHolderPIDsWithProcRoot resolves lockPath's flock holders in
// two stages. The FLOCK rows in procLocksPath are matched on inode alone: the
// device column reports the superblock's `s_dev`, which on btrfs (and any
// filesystem exposing an anonymous device per subvolume) differs from the
// `st_dev` a stat of the same file reports, so keying on the device number
// finds nothing and silently disables the gate. Inode alone is ambiguous
// across filesystems, so every candidate is then confirmed positively by
// walking <procRoot>/<pid>/fd and accepting the PID only when one of its open
// descriptors os.SameFile's the lock file — a stricter identity check than
// any device comparison. A candidate whose descriptors cannot be read (EACCES
// or an exited process) is kept as unverifiable: over-inclusion makes the
// gate see a foreign holder and refuse, which is the fail-closed direction.
// Under-inclusion is impossible, since an flock holder necessarily has the
// file open.
func managedDoltLockHolderPIDsWithProcRoot(lockPath, procLocksPath, procRoot string) (managedDoltLockHolders, error) {
	info, err := os.Stat(lockPath)
	if err != nil {
		return managedDoltLockHolders{}, fmt.Errorf("stat lock file %s: %w", lockPath, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return managedDoltLockHolders{}, fmt.Errorf("stat lock file %s: unsupported file metadata %T", lockPath, info.Sys())
	}
	f, err := os.Open(procLocksPath) //nolint:gosec // fixed procfs path in production; injectable only for tests
	if errors.Is(err, os.ErrNotExist) {
		return managedDoltLockOpeners(info, procRoot)
	}
	if err != nil {
		return managedDoltLockHolders{}, fmt.Errorf("read %s: %w", procLocksPath, err)
	}
	defer f.Close() //nolint:errcheck

	wantInode := stat.Ino
	holders := make(map[int]struct{})
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lock, flock, err := parseManagedDoltProcFlock(scanner.Text())
		if err != nil {
			return managedDoltLockHolders{}, fmt.Errorf("parse %s FLOCK row %q: %w", procLocksPath, scanner.Text(), err)
		}
		if !flock {
			continue
		}
		if lock.inode != wantInode {
			continue
		}
		if managedDoltPIDHoldsFile(lock.pid, procRoot, info) {
			holders[lock.pid] = struct{}{}
		}
	}
	if err := scanner.Err(); err != nil {
		return managedDoltLockHolders{}, fmt.Errorf("read %s: %w", procLocksPath, err)
	}
	pids := make([]int, 0, len(holders))
	for pid := range holders {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return managedDoltLockHolders{pids: pids}, nil
}

// managedDoltPIDHoldsFile reports whether pid has want open as one of its
// descriptors under procRoot. An unreadable descriptor directory yields true:
// the PID stays in the holder set as unverifiable so the caller fails closed.
func managedDoltPIDHoldsFile(pid int, procRoot string, want os.FileInfo) bool {
	fdDir := filepath.Join(procRoot, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		got, err := os.Stat(filepath.Join(fdDir, entry.Name()))
		if err != nil {
			continue
		}
		if os.SameFile(got, want) {
			return true
		}
	}
	return false
}

// managedDoltLockOpeners reads the holders of an exclusive flock on want from
// the open files alone, for a kernel without a lock table (gVisor). Whoever
// holds a flock has the file open, and a Dolt that does not get the lock closes
// the file again within a fraction of a second, so a server that still has it
// open after its SIGTERM grace is the holder.
//
// Every process seen with the file open counts as a holder. A live process of
// this user whose descriptors cannot all be read may be one, and the gate
// refuses on it. Another user's unreadable process is only counted: an ordinary
// user can never read root's, so refusing on those would refuse for good
// wherever root runs anything, init included. Should one of them hold the lock
// after all, the server it is taken from is not writing the journal, and no new
// server starts before the lock is free.
func managedDoltLockOpeners(want os.FileInfo, procRoot string) (managedDoltLockHolders, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return managedDoltLockHolders{}, fmt.Errorf("list processes: %w", err)
	}
	holders := managedDoltLockHolders{fromOpenFiles: true}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		open, err := managedDoltPIDHasFileOpen(pid, procRoot, want)
		switch {
		case open:
			holders.pids = append(holders.pids, pid)
		case err == nil:
		case !pidAlive(pid):
			// Ended since the listing, or a zombie: its files are closed.
		case managedDoltPIDOfOtherUser(pid, procRoot):
			holders.unreadOthers++
		default:
			holders.unread = append(holders.unread, pid)
		}
	}
	sort.Ints(holders.pids)
	sort.Ints(holders.unread)
	return holders, nil
}

// managedDoltPIDHasFileOpen reports whether pid has want open as one of its
// descriptors under procRoot. An error means they could not all be read, so
// that false is a doubt and not an answer. A descriptor closed since the
// listing is no error.
func managedDoltPIDHasFileOpen(pid int, procRoot string, want os.FileInfo) (bool, error) {
	fdDir := filepath.Join(procRoot, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false, err
	}
	var unread error
	for _, entry := range entries {
		got, err := os.Stat(filepath.Join(fdDir, entry.Name()))
		switch {
		case err == nil:
			if os.SameFile(got, want) {
				return true, nil
			}
		case !errors.Is(err, os.ErrNotExist):
			unread = err
		}
	}
	return false, unread
}

// managedDoltPIDOfOtherUser reports whether pid runs as another user than this
// process. An owner that cannot be read is not known to be another user.
func managedDoltPIDOfOtherUser(pid int, procRoot string) bool {
	info, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid)))
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) != os.Geteuid()
}
