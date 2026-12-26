//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	testDoltFlockHelperEnv      = "GC_TEST_DOLT_FLOCK_HELPER"
	testDoltFlockHelperLockPath = "GC_TEST_DOLT_FLOCK_HELPER_LOCK_PATH"
	testDoltFlockHelperOpenOnly = "GC_TEST_DOLT_FLOCK_HELPER_OPEN_ONLY"
)

type testDoltFlockHelper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	output *bytes.Buffer
}

func requireProcLocks(t *testing.T) {
	t.Helper()
	f, err := os.Open("/proc/locks")
	if err != nil {
		t.Skipf("/proc/locks unavailable: %v", err)
	}
	_ = f.Close()
}

func startTestDoltFlockHelper(t *testing.T, dir, lockPath string, extraEnv ...string) *testDoltFlockHelper {
	t.Helper()
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("create helper readiness pipe: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDoltFlockHelperProcess$", "-test.v")
	cmd.Dir = dir
	cmd.Env = sanitizedBaseEnv(append([]string{
		testDoltFlockHelperEnv + "=1",
		testDoltFlockHelperLockPath + "=" + lockPath,
	}, extraEnv...)...)
	cmd.ExtraFiles = []*os.File{readyW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		t.Fatalf("create helper control pipe: %v", err)
	}
	output := &bytes.Buffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = readyR.Close()
		_ = readyW.Close()
		t.Fatalf("start flock helper: %v", err)
	}
	_ = readyW.Close()
	helper := &testDoltFlockHelper{cmd: cmd, stdin: stdin, output: output}
	t.Cleanup(func() {
		_ = helper.stdin.Close()
		if helper.cmd.ProcessState == nil {
			_ = helper.cmd.Process.Kill()
		}
		_ = helper.cmd.Wait()
	})
	ready := make([]byte, 1)
	if _, err := io.ReadFull(readyR, ready); err != nil {
		_ = readyR.Close()
		t.Fatalf("wait for flock helper readiness: %v\n%s", err, output)
	}
	_ = readyR.Close()
	return helper
}

func TestDoltFlockHelperProcess(t *testing.T) {
	if os.Getenv(testDoltFlockHelperEnv) != "1" {
		return
	}
	signal.Ignore(syscall.SIGTERM)
	lockPath := os.Getenv(testDoltFlockHelperLockPath)
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open helper lock file: %v", err)
	}
	defer f.Close() //nolint:errcheck
	if os.Getenv(testDoltFlockHelperOpenOnly) != "1" {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatalf("take helper flock: %v", err)
		}
	}
	ready := os.NewFile(3, "flock-ready")
	if ready == nil {
		t.Fatal("open helper readiness descriptor")
	}
	if _, err := ready.Write([]byte{1}); err != nil {
		t.Fatalf("signal helper readiness: %v", err)
	}
	_ = ready.Close()
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatalf("wait for helper release: %v", err)
	}
}

func TestManagedDoltProcLocksParserUsesHexDeviceAndDecimalInode(t *testing.T) {
	lock, flock, err := parseManagedDoltProcFlock("8: FLOCK ADVISORY WRITE 3675383 103:07:2153249400 0 EOF")
	if err != nil {
		t.Fatalf("parse /proc/locks FLOCK row: %v", err)
	}
	if !flock {
		t.Fatal("FLOCK row was not recognized")
	}
	want := managedDoltProcLock{pid: 3675383, major: 259, minor: 7, inode: 2153249400}
	if lock != want {
		t.Fatalf("parsed lock = %+v, want %+v", lock, want)
	}
}

// writeProcLocksFixture renders a single-row /proc/locks fixture naming pid,
// the given hex device pair, and inode.
func writeProcLocksFixture(t *testing.T, pid int, major, minor uint64, inode uint64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proc-locks")
	row := fmt.Sprintf("1: FLOCK ADVISORY WRITE %d %02x:%02x:%d 0 EOF\n", pid, major, minor, inode)
	if err := os.WriteFile(path, []byte(row), 0o644); err != nil {
		t.Fatalf("write proc locks fixture: %v", err)
	}
	return path
}

func statInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("stat %s: unsupported file metadata %T", path, info.Sys())
	}
	return stat.Ino
}

// TestManagedDoltLockHolderPIDsToleratesDivergentSuperblockDevice pins the
// btrfs defect: /proc/locks reports the superblock's s_dev, which on btrfs
// (one anonymous device per subvolume) differs from the st_dev a stat of the
// same file returns. Keying the holder lookup on the device number found no
// rows and silently disabled the SIGKILL gate. The fixture's device column is
// deliberately nonsense; only the inode and the positive fd confirmation may
// decide the match.
func TestManagedDoltLockHolderPIDsToleratesDivergentSuperblockDevice(t *testing.T) {
	requireProcLocks(t)
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	helper := startTestDoltFlockHelper(t, dataDir, lockPath)
	pid := helper.cmd.Process.Pid
	procLocks := writeProcLocksFixture(t, pid, 0xff, 0xfe, statInode(t, lockPath))

	holders, err := managedDoltLockHolderPIDs(lockPath, procLocks)
	if err != nil {
		t.Fatalf("resolve lock holder with divergent device column: %v", err)
	}
	pids := holders.pids
	if len(pids) != 1 || pids[0] != pid {
		t.Fatalf("holders = %v, want [%d]; the device column must not gate the match", pids, pid)
	}
}

// TestManagedDoltLockHolderPIDsRejectsInodeCollisionWithoutOpenDescriptor
// covers the other half of inode-only matching: a PID whose FLOCK row carries
// the same inode on a different filesystem does not hold this file, and the
// /proc/<pid>/fd confirmation must exclude it.
func TestManagedDoltLockHolderPIDsRejectsInodeCollisionWithoutOpenDescriptor(t *testing.T) {
	requireProcLocks(t)
	_, lockPath := makeDoltDataDirWithLock(t)
	// This process has the lock file's inode in a FLOCK row per the fixture,
	// but never opened the file, so no descriptor can confirm it.
	procLocks := writeProcLocksFixture(t, os.Getpid(), 0xff, 0xfe, statInode(t, lockPath))

	holders, err := managedDoltLockHolderPIDs(lockPath, procLocks)
	if err != nil {
		t.Fatalf("resolve lock holders: %v", err)
	}
	pids := holders.pids
	if len(pids) != 0 {
		t.Fatalf("holders = %v, want none: an inode collision without an open descriptor is not a holder", pids)
	}
}

// TestManagedDoltLockHolderPIDsKeepsUnverifiablePID pins the fail-closed
// direction: when a candidate's descriptor directory cannot be read, the PID
// stays in the holder set so the gate sees a foreign holder and refuses.
func TestManagedDoltLockHolderPIDsKeepsUnverifiablePID(t *testing.T) {
	requireProcLocks(t)
	_, lockPath := makeDoltDataDirWithLock(t)
	procLocks := writeProcLocksFixture(t, 4242, 0xff, 0xfe, statInode(t, lockPath))
	emptyProcRoot := t.TempDir() // no 4242/fd directory to read

	holders, err := managedDoltLockHolderPIDsWithProcRoot(lockPath, procLocks, emptyProcRoot)
	if err != nil {
		t.Fatalf("resolve lock holders: %v", err)
	}
	pids := holders.pids
	if len(pids) != 1 || pids[0] != 4242 {
		t.Fatalf("holders = %v, want [4242]: an unverifiable candidate must be kept so the gate fails closed", pids)
	}
}

func TestStopManagedDoltSIGKILLsWedgedSoleLockHolder(t *testing.T) {
	requireProcLocks(t)
	city, lockPath := raceTestCity(t, "[workspace]\nname = \"race-test\"\n\n[daemon]\ndolt_stop_timeout = \"0s\"\n\n[dolt]\ndolt_lock_release_timeout = \"2s\"\n")
	dataDir := filepath.Join(city, ".beads", "dolt")
	helper := startTestDoltFlockHelper(t, dataDir, lockPath)
	pid := helper.cmd.Process.Pid
	if err := os.WriteFile(os.Getenv("GC_DOLT_PID_FILE"), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	report, err := stopManagedDoltProcessWithOptions(city, "", false)
	if err != nil {
		t.Fatalf("stop-managed refused SIGKILL of its sole lock holder pid %d: %v\n%s", pid, err, helper.output)
	}
	if !report.Forced {
		t.Fatalf("stop-managed did not report forced termination: %+v", report)
	}
	if pidAlive(pid) {
		t.Fatalf("sole lock holder pid %d still alive after stop-managed", pid)
	}
}

func TestManagedDoltLockHolderPIDsSeesKnownHeldLock(t *testing.T) {
	requireProcLocks(t)
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	helper := startTestDoltFlockHelper(t, dataDir, lockPath)

	holders, err := managedDoltLockHolderPIDs(lockPath, "/proc/locks")
	if err != nil {
		t.Fatalf("resolve known lock holder: %v", err)
	}
	pids := holders.pids
	want := helper.cmd.Process.Pid
	if len(pids) != 1 || pids[0] != want {
		t.Fatalf("holders for known-held lock = %v, want [%d]", pids, want)
	}
}

func TestManagedDoltSIGKILLLockGateRefusesOtherHolder(t *testing.T) {
	requireProcLocks(t)
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	helper := startTestDoltFlockHelper(t, dataDir, lockPath)
	targetPID := os.Getpid()

	_, err := waitManagedDoltSIGKILLLockGate(targetPID, readProcStartTimeTicks(targetPID), dataDir, func(int) bool { return true }, time.Second, 0, time.Millisecond)
	if err == nil {
		t.Fatal("expected SIGKILL gate to refuse a lock held by another process")
	}
	if !strings.Contains(err.Error(), "other holder pid(s)") || !strings.Contains(err.Error(), strconv.Itoa(helper.cmd.Process.Pid)) {
		t.Fatalf("expected other-holder reason naming pid %d, got %v", helper.cmd.Process.Pid, err)
	}
	if strings.Contains(err.Error(), "could not measure lock ownership") {
		t.Fatalf("other-holder refusal was misreported as measurement failure: %v", err)
	}
}

// TestManagedDoltSIGKILLLockGateRefusesWhenAnotherDatabaseIsHeld covers a
// data dir holding several databases: the target holds one store lock and a
// stranger holds another. Consulting only the first held lock made the
// sole-holder exception depend on os.ReadDir ordering, so the gate must
// examine every held lock and refuse.
func TestManagedDoltSIGKILLLockGateRefusesWhenAnotherDatabaseIsHeld(t *testing.T) {
	requireProcLocks(t)
	dataDir := t.TempDir()
	makeLock := func(db string) string {
		nomsDir := filepath.Join(dataDir, db, ".dolt", "noms")
		if err := os.MkdirAll(nomsDir, 0o755); err != nil {
			t.Fatalf("mkdir noms dir for %s: %v", db, err)
		}
		lockPath := filepath.Join(nomsDir, "LOCK")
		if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
			t.Fatalf("write lock file for %s: %v", db, err)
		}
		return lockPath
	}
	// "a" sorts first, so os.ReadDir yields the target's lock before the
	// stranger's — the ordering under which the old single-lock gate would
	// have wrongly permitted the kill.
	targetLock := makeLock("a-target-db")
	strangerLock := makeLock("b-stranger-db")
	holdFlock(t, targetLock)
	stranger := startTestDoltFlockHelper(t, dataDir, strangerLock)

	_, err := waitManagedDoltSIGKILLLockGate(os.Getpid(), readProcStartTimeTicks(os.Getpid()), dataDir, func(int) bool { return true }, time.Second, 0, time.Millisecond)
	if err == nil {
		t.Fatal("expected SIGKILL gate to refuse while another database's lock is held by a stranger")
	}
	if !strings.Contains(err.Error(), strangerLock) {
		t.Fatalf("expected refusal to name the stranger's lock %q, got %v", strangerLock, err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(stranger.cmd.Process.Pid)) {
		t.Fatalf("expected refusal to name stranger pid %d, got %v", stranger.cmd.Process.Pid, err)
	}
}

// TestManagedDoltSIGKILLLockGateRefusesWhenOwnershipCannotBeMeasured covers a
// lock table that is there but cannot be read. Only a table that does not
// exist sends the lookup to the open files; every other failure stays an error,
// even when the open files would name the target as the sole opener.
func TestManagedDoltSIGKILLLockGateRefusesWhenOwnershipCannotBeMeasured(t *testing.T) {
	selfLink := filepath.Join(t.TempDir(), "proc-locks")
	if err := os.Symlink(selfLink, selfLink); err != nil {
		t.Fatalf("link lock table to itself: %v", err)
	}
	for name, unreadableProcLocks := range map[string]string{
		"open fails": selfLink,
		"read fails": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			dataDir, lockPath := makeDoltDataDirWithLock(t)
			holdFlock(t, lockPath)
			useProcView(t, os.Getpid())

			_, err := waitManagedDoltSIGKILLLockGateWithProcLocks(os.Getpid(), readProcStartTimeTicks(os.Getpid()), dataDir, func(int) bool { return true }, time.Second, 0, time.Millisecond, unreadableProcLocks)
			if err == nil {
				t.Fatal("expected SIGKILL gate to fail closed when lock ownership cannot be measured")
			}
			if !strings.Contains(err.Error(), "could not measure lock ownership") || !strings.Contains(err.Error(), "read "+unreadableProcLocks) {
				t.Fatalf("expected could-not-measure reason naming %q, got %v", unreadableProcLocks, err)
			}
			if strings.Contains(err.Error(), "other holder pid(s)") {
				t.Fatalf("measurement failure was misreported as another holder: %v", err)
			}
		})
	}
}

func TestManagedDoltSIGKILLLockGateRefusesWhenFlockAndProcLocksDisagree(t *testing.T) {
	requireProcLocks(t)
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	startTestDoltFlockHelper(t, dataDir, lockPath)
	emptyProcLocks := filepath.Join(t.TempDir(), "empty-proc-locks")
	if err := os.WriteFile(emptyProcLocks, nil, 0o644); err != nil {
		t.Fatalf("write empty proc locks fixture: %v", err)
	}

	_, err := waitManagedDoltSIGKILLLockGateWithProcLocks(os.Getpid(), readProcStartTimeTicks(os.Getpid()), dataDir, func(int) bool { return true }, time.Second, 0, time.Millisecond, emptyProcLocks)
	if err == nil {
		t.Fatal("expected SIGKILL gate to fail closed when flock and proc lock probes disagree")
	}
	if !strings.Contains(err.Error(), "could not measure lock ownership") || !strings.Contains(err.Error(), "no matching FLOCK row") {
		t.Fatalf("expected empty-holder measurement reason, got %v", err)
	}
}

// useProcView points the open-file walk at a proc root that lists only pids,
// each one the real /proc entry, so the verdict does not depend on what else
// runs on the test host. It returns the root for tests that add entries.
func useProcView(t *testing.T, pids ...int) string {
	t.Helper()
	root := t.TempDir()
	for _, pid := range pids {
		name := strconv.Itoa(pid)
		if err := os.Symlink(filepath.Join("/proc", name), filepath.Join(root, name)); err != nil {
			t.Fatalf("link proc entry %d: %v", pid, err)
		}
	}
	orig := managedDoltProcRoot
	t.Cleanup(func() { managedDoltProcRoot = orig })
	managedDoltProcRoot = root
	return root
}

// useMissingProcLocks makes every gate in the test see a kernel without a lock
// table, as gVisor is, and returns the path that does not exist.
func useMissingProcLocks(t *testing.T) string {
	t.Helper()
	orig := managedDoltProcLocksPath
	t.Cleanup(func() { managedDoltProcLocksPath = orig })
	managedDoltProcLocksPath = filepath.Join(t.TempDir(), "missing-proc-locks")
	return managedDoltProcLocksPath
}

// addUnreadProcess lists pid under root as a process of this user whose
// descriptors cannot be read, as one that is not dumpable is. A regular file in
// place of the fd directory fails for root too, which a permission bit would
// not.
func addUnreadProcess(t *testing.T, root string, pid int) string {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("make proc entry %d: %v", pid, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fd"), nil, 0o644); err != nil {
		t.Fatalf("make unreadable fd entry for %d: %v", pid, err)
	}
	return dir
}

// addDescriptorLink lists pid under root with one descriptor that links to
// target(its own path): to itself it cannot be read, to nothing it is closed.
func addDescriptorLink(t *testing.T, root string, pid int, target func(link string) string) {
	t.Helper()
	fdDir := filepath.Join(root, strconv.Itoa(pid), "fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatalf("make proc entry %d: %v", pid, err)
	}
	link := filepath.Join(fdDir, "3")
	if err := os.Symlink(target(link), link); err != nil {
		t.Fatalf("link descriptor of %d: %v", pid, err)
	}
}

// addOtherUsersUnreadProcess lists a live process of another user whose
// descriptors this user cannot read: init, or for root, who can read
// everything, a made-up entry given away. It returns how many it listed, which
// is none where init runs as this user.
func addOtherUsersUnreadProcess(t *testing.T, root string) int {
	t.Helper()
	if os.Geteuid() == 0 {
		if err := os.Chown(addUnreadProcess(t, root, os.Getpid()), 65534, 65534); err != nil {
			t.Fatalf("give proc entry away: %v", err)
		}
		return 1
	}
	if _, err := os.ReadDir("/proc/1/fd"); err == nil {
		t.Log("init's descriptors are readable here, so no other user's process is at hand")
		return 0
	}
	if err := os.Symlink("/proc/1", filepath.Join(root, "1")); err != nil {
		t.Fatalf("link init's proc entry: %v", err)
	}
	return 1
}

func requireOtherUsersUnreadProcess(t *testing.T, root string) {
	t.Helper()
	if addOtherUsersUnreadProcess(t, root) == 0 {
		t.Skip("this case is about another user's process")
	}
}

// removeSoleProcess takes the one process listed under root away again and
// returns its PID.
func removeSoleProcess(t *testing.T, root string) int {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("proc view = %v, %v; want one process", entries, err)
	}
	if err := os.Remove(filepath.Join(root, entries[0].Name())); err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(entries[0].Name())
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func openLockFile(t *testing.T, lockPath string) {
	t.Helper()
	f, err := os.Open(lockPath)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
}

func readManagedDoltTestLog(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("GC_DOLT_LOG_FILE"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read dolt log: %v", err)
	}
	return string(data)
}

func TestManagedDoltLockHolderPIDsWithoutLockTable(t *testing.T) {
	self := os.Getpid()
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, root, lockPath string)
		// wantOpener and wantUnread say how this process is counted beside the
		// real holder.
		wantOpener       bool
		wantUnread       bool
		wantUnreadOthers int
	}{
		"sole opener": {
			arrange: func(*testing.T, string, string) {},
		},
		"second opener without the lock": {
			arrange: func(t *testing.T, root, lockPath string) {
				openLockFile(t, lockPath)
				if err := os.Symlink("/proc/self", filepath.Join(root, strconv.Itoa(self))); err != nil {
					t.Fatal(err)
				}
			},
			wantOpener: true,
		},
		"unread process of this user": {
			arrange:    func(t *testing.T, root, _ string) { addUnreadProcess(t, root, self) },
			wantUnread: true,
		},
		"process of this user with one unread descriptor": {
			arrange: func(t *testing.T, root, _ string) {
				addDescriptorLink(t, root, self, func(link string) string { return link })
			},
			wantUnread: true,
		},
		"descriptor closed since the listing": {
			arrange: func(t *testing.T, root, _ string) {
				addDescriptorLink(t, root, self, func(link string) string { return link + "-closed" })
			},
		},
		"unread process of another user": {
			arrange:          func(t *testing.T, root, _ string) { requireOtherUsersUnreadProcess(t, root) },
			wantUnreadOthers: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir, lockPath := makeDoltDataDirWithLock(t)
			holder := startTestDoltFlockHelper(t, dataDir, lockPath).cmd.Process.Pid
			tc.arrange(t, useProcView(t, holder), lockPath)
			want := []int{holder}
			var wantUnread []int
			if tc.wantOpener {
				want = append(want, self)
				slices.Sort(want)
			}
			if tc.wantUnread {
				wantUnread = []int{self}
			}

			holders, err := managedDoltLockHolderPIDs(lockPath, useMissingProcLocks(t))
			if err != nil {
				t.Fatalf("resolve lock holders without a lock table: %v", err)
			}
			if !slices.Equal(holders.pids, want) || !slices.Equal(holders.unread, wantUnread) || holders.unreadOthers != tc.wantUnreadOthers || !holders.fromOpenFiles {
				t.Fatalf("holders = %+v, want pids %v from the open files, %v unread and %d unread of other users", holders, want, wantUnread, tc.wantUnreadOthers)
			}
		})
	}
}

// TestManagedDoltLockHolderPIDsWithoutLockTableSkipsEndedProcesses pins what is
// not in doubt: a process that has ended, reaped or still a zombie, has closed
// its files. gVisor lets nobody but root read a zombie's descriptors, so
// counting one would keep the gate shut until its parent reaps it.
func TestManagedDoltLockHolderPIDsWithoutLockTableSkipsEndedProcesses(t *testing.T) {
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	holder := startTestDoltFlockHelper(t, dataDir, lockPath).cmd.Process.Pid
	endedHelper := func() *exec.Cmd {
		otherDir, otherLock := makeDoltDataDirWithLock(t)
		cmd := startTestDoltFlockHelper(t, otherDir, otherLock).cmd
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("end helper: %v", err)
		}
		return cmd
	}
	reaped := endedHelper()
	_ = reaped.Wait()
	zombie := endedHelper() // reaped by the helper's own cleanup
	waitForManagedDoltProcessExit(zombie.Process.Pid, 10*time.Second, pidAlive)

	root := useProcView(t, holder)
	addUnreadProcess(t, root, reaped.Process.Pid)
	addUnreadProcess(t, root, zombie.Process.Pid)

	holders, err := managedDoltLockHolderPIDs(lockPath, useMissingProcLocks(t))
	if err != nil {
		t.Fatalf("resolve lock holders without a lock table: %v", err)
	}
	if !slices.Equal(holders.pids, []int{holder}) || len(holders.unread) != 0 {
		t.Fatalf("holders = %+v, want [%d] and none unread: an ended process holds nothing", holders, holder)
	}
}

func TestManagedDoltLockHolderPIDsWithoutLockTableOrProcRootFails(t *testing.T) {
	_, lockPath := makeDoltDataDirWithLock(t)
	root := useProcView(t)
	if err := os.Remove(root); err != nil {
		t.Fatalf("remove proc root: %v", err)
	}

	holders, err := managedDoltLockHolderPIDs(lockPath, useMissingProcLocks(t))
	if err == nil {
		t.Fatalf("holders = %+v, want an error: nothing was read", holders)
	}
	if !strings.Contains(err.Error(), root) {
		t.Fatalf("error does not name the proc root %q: %v", root, err)
	}
}

func TestManagedDoltSIGKILLLockGateWithoutLockTable(t *testing.T) {
	self := os.Getpid()
	sameStart := func(ticks uint64) uint64 { return ticks }
	for name, tc := range map[string]struct {
		arrange    func(t *testing.T, root, lockPath string)
		startTicks func(uint64) uint64
		wantRefuse string
		wantBasis  string
	}{
		"target is the sole opener": {
			arrange:   func(*testing.T, string, string) {},
			wantBasis: "0 unreadable process(es) of other users",
		},
		"target is the sole opener beside an unread process of another user": {
			arrange:   func(t *testing.T, root, _ string) { requireOtherUsersUnreadProcess(t, root) },
			wantBasis: "1 unreadable process(es) of other users",
		},
		"second opener": {
			arrange: func(t *testing.T, root, lockPath string) {
				openLockFile(t, lockPath)
				if err := os.Symlink("/proc/self", filepath.Join(root, strconv.Itoa(self))); err != nil {
					t.Fatal(err)
				}
			},
			wantRefuse: fmt.Sprintf("other holder pid(s): [%d]", self),
		},
		"unread process of this user": {
			arrange:    func(t *testing.T, root, _ string) { addUnreadProcess(t, root, self) },
			wantRefuse: fmt.Sprintf("could not read the open files of pid(s) [%d]", self),
		},
		"target itself is unread": {
			arrange: func(t *testing.T, root, _ string) {
				addUnreadProcess(t, root, removeSoleProcess(t, root))
			},
			wantRefuse: "could not read the open files of pid(s) [",
		},
		"target does not have the file open": {
			arrange:    func(t *testing.T, root, _ string) { removeSoleProcess(t, root) },
			wantRefuse: "no process seen has it open",
		},
		"target is another process than the one that was sent SIGTERM": {
			arrange:    func(*testing.T, string, string) {},
			startTicks: func(ticks uint64) uint64 { return ticks - 1 },
			wantRefuse: "sent SIGTERM",
		},
		"start time of the target was not known": {
			arrange:    func(*testing.T, string, string) {},
			startTicks: func(uint64) uint64 { return 0 },
			wantRefuse: "sent SIGTERM",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir, lockPath := makeDoltDataDirWithLock(t)
			target := startTestDoltFlockHelper(t, dataDir, lockPath).cmd.Process.Pid
			root := useProcView(t, target)
			tc.arrange(t, root, lockPath)
			road := fmt.Sprintf("the open files under %s, as %s does not exist", root, useMissingProcLocks(t))
			if tc.startTicks == nil {
				tc.startTicks = sameStart
			}

			basis, err := waitManagedDoltSIGKILLLockGate(target, tc.startTicks(readProcStartTimeTicks(target)), dataDir, pidAlive, time.Second, 0, time.Millisecond)
			if tc.wantRefuse == "" {
				if err != nil {
					t.Fatalf("SIGKILL gate refused its sole lock opener: %v", err)
				}
				for _, words := range []string{tc.wantBasis, road} {
					if !strings.Contains(basis, words) {
						t.Errorf("basis of the SIGKILL does not say %q: %q", words, basis)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("expected SIGKILL gate to refuse, it cleared on %q", basis)
			}
			for _, words := range []string{tc.wantRefuse, road} {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("refusal does not say %q: %v", words, err)
				}
			}
		})
	}
}

// TestManagedDoltSIGKILLLockGateWithLockTableHasNoBasisToReport keeps the
// clearance that rests on the lock table as quiet as it was.
func TestManagedDoltSIGKILLLockGateWithLockTableHasNoBasisToReport(t *testing.T) {
	requireProcLocks(t)
	dataDir, lockPath := makeDoltDataDirWithLock(t)
	target := startTestDoltFlockHelper(t, dataDir, lockPath).cmd.Process.Pid

	basis, err := waitManagedDoltSIGKILLLockGate(target, 0, dataDir, pidAlive, time.Second, 0, time.Millisecond)
	if err != nil {
		t.Fatalf("SIGKILL gate refused its sole lock holder: %v", err)
	}
	if basis != "" {
		t.Fatalf("basis = %q, want none", basis)
	}
}

func TestManagedDoltSIGKILLWithoutLockTableIsLogged(t *testing.T) {
	for name, end := range map[string]func(city string, pid int) error{
		"stop": func(city string, _ int) error {
			report, err := stopManagedDoltProcessWithOptions(city, "", false)
			if err == nil && !report.Forced {
				err = fmt.Errorf("stop did not report forced termination: %+v", report)
			}
			return err
		},
		"terminate": terminateManagedDoltPID,
	} {
		t.Run(name, func(t *testing.T) {
			city, lockPath := raceTestCity(t, "[workspace]\nname = \"race-test\"\n\n[daemon]\ndolt_stop_timeout = \"0s\"\n\n[dolt]\ndolt_lock_release_timeout = \"2s\"\n")
			helper := startTestDoltFlockHelper(t, filepath.Join(city, ".beads", "dolt"), lockPath)
			pid := helper.cmd.Process.Pid
			if err := os.WriteFile(os.Getenv("GC_DOLT_PID_FILE"), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
				t.Fatalf("write pid file: %v", err)
			}
			unreadOthers := addOtherUsersUnreadProcess(t, useProcView(t, pid))
			useMissingProcLocks(t)

			if err := end(city, pid); err != nil {
				t.Fatalf("refused SIGKILL of the sole lock opener pid %d: %v\n%s", pid, err, helper.output)
			}
			if pidAlive(pid) {
				t.Fatalf("sole lock opener pid %d still alive", pid)
			}
			doltLog := readManagedDoltTestLog(t)
			for _, words := range []string{fmt.Sprintf("SIGKILL of dolt pid %d", pid), fmt.Sprintf("%d unreadable process(es) of other users", unreadOthers)} {
				if !strings.Contains(doltLog, words) {
					t.Errorf("dolt log does not say %q:\n%s", words, doltLog)
				}
			}
		})
	}
}

// TestManagedDoltStartWaitsForAHolderNobodyCouldSee covers what the open files
// cannot show: another user's process, root copying the store, holds the lock
// while the managed server only has the file open. The server is ended, and
// nothing starts on the store until that lock is free.
func TestManagedDoltStartWaitsForAHolderNobodyCouldSee(t *testing.T) {
	city, lockPath := raceTestCity(t, "[workspace]\nname = \"race-test\"\n\n[daemon]\ndolt_stop_timeout = \"0s\"\n")
	shimLockReleaseTimeout(t, 150*time.Millisecond)
	unseen := startTestDoltFlockHelper(t, t.TempDir(), lockPath)
	server := startTestDoltFlockHelper(t, filepath.Join(city, ".beads", "dolt"), lockPath, testDoltFlockHelperOpenOnly+"=1")
	pid := server.cmd.Process.Pid
	if err := os.WriteFile(os.Getenv("GC_DOLT_PID_FILE"), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	addOtherUsersUnreadProcess(t, useProcView(t, pid))
	useMissingProcLocks(t)

	report, err := stopManagedDoltProcessWithOptions(city, "", false)
	if err == nil || !strings.Contains(err.Error(), lockPath) || !strings.Contains(err.Error(), "still held") {
		t.Fatalf("stop = %+v, %v; want an error that says %s is still held", report, err, lockPath)
	}
	if !report.Forced || pidAlive(pid) {
		t.Fatalf("stop = %+v, pid %d alive %t; want it ended", report, pid, pidAlive(pid))
	}

	origStart := managedDoltStartSQLServerFn
	t.Cleanup(func() { managedDoltStartSQLServerFn = origStart })
	spawned := errors.New("spawn reached")
	managedDoltStartSQLServerFn = func(string, string, string, *os.File) (managedDoltStartedProcess, error) {
		return managedDoltStartedProcess{}, spawned
	}
	start := func() error {
		_, err := startManagedDoltProcessWithOptions(city, "127.0.0.1", "13317", "root", "warning", -1, 2*time.Second, false)
		return err
	}
	if err := start(); err == nil || errors.Is(err, spawned) || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("start while the lock is held = %v, want a refusal that names %s", err, lockPath)
	}
	if err := unseen.stdin.Close(); err != nil {
		t.Fatalf("release the unseen holder: %v", err)
	}
	_ = unseen.cmd.Wait()
	if err := start(); !errors.Is(err, spawned) {
		t.Fatalf("start once the lock is free = %v, want a server to be spawned", err)
	}
}

// TestRecoverManagedDoltRestartsFrozenServerWithoutLockTable takes the whole
// road on a real server: frozen, it ignores SIGTERM and keeps its store lock,
// and recovery must end it and bring the store back with its data.
func TestRecoverManagedDoltRestartsFrozenServerWithoutLockTable(t *testing.T) {
	skipSlowCmdGCTest(t, "starts a real dolt sql-server; run via make test-cmd-gc-process")
	if _, err := exec.LookPath("dolt"); err != nil {
		t.Skip("dolt not installed")
	}
	city, seededLock := raceTestCity(t, "[workspace]\nname = \"frozen-test\"\n\n[daemon]\ndolt_stop_timeout = \"1s\"\n\n[dolt]\ndolt_lock_release_timeout = \"5s\"\n")
	layout, err := resolveManagedDoltRuntimeLayout(city)
	if err != nil {
		t.Fatal(err)
	}
	// raceTestCity seeds a bare noms LOCK; this server makes its own store.
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(filepath.Dir(seededLock)))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopManagedDoltProcessesUnderTestCity(t, city)
		if t.Failed() {
			if data, err := os.ReadFile(layout.LogFile); err == nil {
				t.Logf("dolt sql-server log:\n%s", data)
			}
		}
	})
	started, err := startManagedDoltProcessWithOptions(city, "127.0.0.1", strconv.Itoa(reserveRandomTCPPort(t)), "root", "warning", -1, 60*time.Second, false)
	if err != nil {
		t.Fatalf("start managed dolt: %v", err)
	}
	port := strconv.Itoa(started.Port)
	execSQL := func(port, statement string) {
		t.Helper()
		db, err := managedDoltOpenDB("127.0.0.1", port, "root")
		if err != nil {
			t.Fatalf("open managed dolt db: %v", err)
		}
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	execSQL(port, "CREATE DATABASE kept")
	execSQL(port, "CREATE TABLE kept.work (id INT PRIMARY KEY)")

	addOtherUsersUnreadProcess(t, useProcView(t, started.PID))
	useMissingProcLocks(t)
	if err := syscall.Kill(started.PID, syscall.SIGSTOP); err != nil {
		t.Fatalf("freeze dolt pid %d: %v", started.PID, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(started.PID, syscall.SIGCONT) })
	// Recovery defers on the first silent probe and acts once the silence has
	// lasted managedDoltBusyLimit; date the first probe back past it.
	since := time.Now().UTC().Add(-2 * managedDoltBusyLimit).Format(time.RFC3339Nano)
	if err := os.WriteFile(managedDoltBusyPath(layout), []byte(since+"\n"), 0o600); err != nil {
		t.Fatalf("date the first silent probe back: %v", err)
	}

	report, err := recoverManagedDoltProcess(city, "127.0.0.1", port, "root", "warning", 60*time.Second)
	if err != nil {
		t.Fatalf("recover frozen dolt pid %d: %v", started.PID, err)
	}
	if !report.Forced || !report.Restarted || !report.Healthy || report.PID == started.PID {
		t.Fatalf("recover report = %+v, want a forced stop of pid %d and a healthy new server", report, started.PID)
	}
	if pidAlive(started.PID) {
		t.Fatalf("frozen dolt pid %d still alive after recovery", started.PID)
	}
	execSQL(strconv.Itoa(report.Port), "INSERT INTO kept.work VALUES (1)")
}
