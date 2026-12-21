package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/testutil"
)

type pollerLockTestEnv struct {
	cityPath    string
	sessionName string
	agentName   string
	pidPath     string
	livePID     int
	mgr         *session.Manager
	sessionID   string
}

func newPollerLockTestEnv(t *testing.T) *pollerLockTestEnv {
	t.Helper()
	cityPath := t.TempDir()
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := session.NewManagerWithOptions(store, sp, session.WithCityPath(cityPath))

	info, err := mgr.CreateSession(context.Background(), session.CreateOptions{
		Template:  "helper",
		Command:   "claude",
		WorkDir:   t.TempDir(),
		Provider:  "claude",
		ExtraMeta: map[string]string{"session_origin": "manual"},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !sp.IsRunning(info.SessionName) {
		t.Fatalf("session %q is not running after CreateSession", info.SessionName)
	}

	agentName := session.PollerKeyFromInfo(info)
	if agentName == "" {
		t.Fatal("PollerKeyFromInfo returned empty key")
	}
	liveProc := startPollerLikeProcessForSession(t, cityPath, info.SessionName, agentName)

	return &pollerLockTestEnv{
		cityPath:    cityPath,
		sessionName: info.SessionName,
		agentName:   agentName,
		pidPath:     nudgePollerPIDPath(cityPath, info.SessionName, agentName),
		livePID:     liveProc.Process.Pid,
		mgr:         mgr,
		sessionID:   info.ID,
	}
}

type pollerLockEntry struct {
	name string
	call func(*pollerLockTestEnv) error
}

func pollerLockEntries() []pollerLockEntry {
	return []pollerLockEntry{
		{
			name: "cmd_gc_spawner",
			call: func(env *pollerLockTestEnv) error {
				return ensureNudgePoller(env.cityPath, env.agentName, env.sessionName)
			},
		},
		{
			name: "session_submit_spawner",
			call: func(env *pollerLockTestEnv) error {
				outcome, err := env.mgr.Submit(
					context.Background(),
					env.sessionID,
					"deferred follow-up",
					"",
					runtime.Config{},
					session.SubmitIntentFollowUp,
				)
				if err != nil {
					return err
				}
				if !outcome.Queued {
					return errors.New("expected deferred follow-up submit to queue")
				}
				return nil
			},
		},
		{
			name: "poller_lease",
			call: func(env *pollerLockTestEnv) error {
				release, err := acquireNudgePollerLease(env.cityPath, env.sessionName, env.agentName)
				if err == nil {
					release()
					return errors.New("unexpectedly acquired lease while live poller PID was recorded")
				}
				if errors.Is(err, errNudgePollerRunning) {
					return nil
				}
				return err
			},
		},
	}
}

// openFIFOWriterOnceReaderReady polls open(O_WRONLY|O_NONBLOCK) on pidPath
// until the holder goroutine opens the FIFO for reading inside its poller lock.
func openFIFOWriterOnceReaderReady(t *testing.T, pidPath string, holderDone <-chan error) *os.File {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fd, err := syscall.Open(pidPath, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			return os.NewFile(uintptr(fd), pidPath)
		}
		if !errors.Is(err, syscall.ENXIO) && !errors.Is(err, syscall.EINTR) {
			t.Fatalf("open FIFO writer %q: %v", pidPath, err)
		}
		select {
		case herr := <-holderDone:
			t.Fatalf("holder returned before opening pid FIFO: %v", herr)
		case <-time.After(2 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for holder to open pid FIFO %q inside its lock", pidPath)
	return nil
}

func releaseFIFOWithPID(t *testing.T, w *os.File, pid int) {
	t.Helper()
	if w == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "%d\n", pid)
	_ = w.Close()
}

func TestNudgePollerSharedLockSerializesAllThreeEntries(t *testing.T) {
	entries := pollerLockEntries()
	for _, holder := range entries {
		for _, waiter := range entries {
			if holder.name == waiter.name {
				continue
			}
			holder := holder
			waiter := waiter
			t.Run(holder.name+"_blocks_"+waiter.name, func(t *testing.T) {
				env := newPollerLockTestEnv(t)
				if err := os.MkdirAll(filepath.Dir(env.pidPath), 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := syscall.Mkfifo(env.pidPath, 0o600); err != nil {
					t.Fatalf("Mkfifo(%q): %v", env.pidPath, err)
				}

				holderDone := make(chan error, 1)
				go func() {
					holderDone <- holder.call(env)
				}()

				// Rendezvous: holder has acquired its lock and opened the FIFO.
				fifoWriter := openFIFOWriterOnceReaderReady(t, env.pidPath, holderDone)
				released := false
				defer func() {
					if !released {
						releaseFIFOWithPID(t, fifoWriter, env.livePID)
						<-holderDone
					}
				}()

				// Atomically replace the FIFO path with a regular PID file while
				// holder remains blocked reading the unlinked FIFO inode inside its
				// lock. A waiter that does not share holder's lock reads the regular
				// file and returns immediately instead of waiting.
				livePIDData := []byte(fmt.Sprintf("%d\n", env.livePID))
				if err := fsys.WriteFileAtomic(fsys.OSFS{}, env.pidPath, livePIDData, 0o644); err != nil {
					t.Fatalf("WriteFileAtomic(regular pid): %v", err)
				}

				// A pre-roll spawner opens with O_CREATE even if no key file
				// existed at entry. It must meet the holder on the same inode.
				old, err := os.OpenFile(env.pidPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer old.Close() //nolint:errcheck
				if err := syscall.Flock(int(old.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("legacy spawner could enter beside %s: %v", holder.name, err)
				}

				waiterDone := make(chan error, 1)
				go func() {
					waiterDone <- waiter.call(env)
				}()

				select {
				case werr := <-waiterDone:
					t.Fatalf("waiter %s returned while %s still held the poller lock (err=%v)", waiter.name, holder.name, werr)
				case <-time.After(300 * time.Millisecond):
				}

				// Release holder and verify both holder and waiter complete cleanly.
				releaseFIFOWithPID(t, fifoWriter, env.livePID)
				released = true

				select {
				case herr := <-holderDone:
					if herr != nil {
						t.Fatalf("holder %s returned error: %v", holder.name, herr)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("holder %s did not finish after FIFO release", holder.name)
				}

				select {
				case werr := <-waiterDone:
					if werr != nil {
						t.Fatalf("waiter %s returned error after holder released lock: %v", waiter.name, werr)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("waiter %s did not unblock after holder %s released lock", waiter.name, holder.name)
				}
			})
		}
	}
}

func TestNudgePollerStartSkipsBusyReapKey(t *testing.T) {
	city := t.TempDir()
	busy := nudgePollerPIDPath(city, "busy", "busy")
	stale := nudgePollerPIDPath(city, "stale", "stale")
	if err := os.MkdirAll(filepath.Dir(busy), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{busy, stale} {
		if err := os.WriteFile(path, []byte("incomplete"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.OpenFile(busy+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	start := startNudgePoller
	defer func() { startNudgePoller = start }()
	var started string
	startNudgePoller = func(_, _, name string) error {
		started = name
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		maybeStartNudgePoller(nudgeTarget{cityPath: city, sessionName: "other", sessionID: "other"})
	}()
	select {
	case <-done:
	case <-time.After(testutil.GoroutineRaceTimeout):
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		<-done
		t.Fatal("unrelated poller start waited for a busy key")
	}
	if started != "other" {
		t.Fatalf("started %q, want other", started)
	}
	if data, err := os.ReadFile(busy); err != nil || string(data) != "incomplete" {
		t.Fatalf("reaped a PID being written: %q, %v", data, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlocked stale PID not reaped: %v", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := reapStaleNudgePollers(city); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(busy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("next reap missed the released key: %v", err)
	}
}

func TestNudgePollerReapAllowsUnrelatedSubmit(t *testing.T) {
	env := newPollerLockTestEnv(t)
	dir := filepath.Dir(env.pidPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeNudgePollerPID(env.pidPath, env.livePID); err != nil {
		t.Fatal(err)
	}
	// Pause the sweep inside its first PID read. A separate writer keeps
	// the next key busy until both the sweep and the submit have finished.
	gate := filepath.Join(dir, "000.pid")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	busy := filepath.Join(dir, "001.pid")
	if err := os.WriteFile(busy, []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(busy+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close() //nolint:errcheck
	if err := syscall.Flock(int(writer.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan error, 1)
	go func() { reaped <- reapStaleNudgePollers(env.cityPath) }()
	w := openFIFOWriterOnceReaderReady(t, gate, reaped)
	submitted := make(chan error, 1)
	go func() { submitted <- pollerLockEntries()[1].call(env) }()

	// EOF makes the gate stale and lets the reaper release the directory
	// lock. Either operation may finish first while the writer holds its key.
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-submitted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(hangBudget):
		t.Fatal("unrelated submit blocked on sweep")
	}
	select {
	case err := <-reaped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(hangBudget):
		_ = syscall.Flock(int(writer.Fd()), syscall.LOCK_UN)
		<-reaped
		t.Fatal("reaper waited for the busy key")
	}
	if _, err := os.Stat(gate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale FIFO survived sweep: %v", err)
	}
	if data, err := os.ReadFile(busy); err != nil || string(data) != "incomplete" {
		t.Fatalf("sweep changed a busy PID: %q, %v", data, err)
	}
	if err := syscall.Flock(int(writer.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := reapStaleNudgePollers(env.cityPath); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(busy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("next sweep missed the released key: %v", err)
	}
}

func TestNudgePollerSharedLockReaperWaitsForSessionSubmitSpawner(t *testing.T) {
	env := newPollerLockTestEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.pidPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := syscall.Mkfifo(env.pidPath, 0o600); err != nil {
		t.Fatalf("Mkfifo(%q): %v", env.pidPath, err)
	}

	entries := pollerLockEntries()
	sessionEntry := entries[1]

	holderDone := make(chan error, 1)
	go func() {
		holderDone <- sessionEntry.call(env)
	}()

	fifoWriter := openFIFOWriterOnceReaderReady(t, env.pidPath, holderDone)
	released := false
	defer func() {
		if !released {
			releaseFIFOWithPID(t, fifoWriter, env.livePID)
			<-holderDone
		}
	}()

	livePIDData := []byte(fmt.Sprintf("%d\n", env.livePID))
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, env.pidPath, livePIDData, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic(regular pid): %v", err)
	}

	reapDone := make(chan error, 1)
	go func() {
		reapDone <- reapStaleNudgePollers(env.cityPath)
	}()

	select {
	case rerr := <-reapDone:
		t.Fatalf("reapStaleNudgePollers returned while session_submit_spawner held its lock (err=%v)", rerr)
	case <-time.After(300 * time.Millisecond):
	}

	releaseFIFOWithPID(t, fifoWriter, env.livePID)
	released = true

	select {
	case herr := <-holderDone:
		if herr != nil {
			t.Fatalf("session_submit_spawner returned error: %v", herr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session_submit_spawner did not finish after FIFO release")
	}

	select {
	case rerr := <-reapDone:
		if rerr != nil {
			t.Fatalf("reapStaleNudgePollers returned error: %v", rerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reapStaleNudgePollers did not unblock after session_submit_spawner released lock")
	}
}

func TestNudgePollerSharedLockWaitsForLegacyPerKeyLock(t *testing.T) {
	for _, entry := range pollerLockEntries() {
		entry := entry
		t.Run(entry.name, func(t *testing.T) {
			env := newPollerLockTestEnv(t)
			if err := os.MkdirAll(filepath.Dir(env.pidPath), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			legacyLockPath := env.pidPath + ".lock"
			legacyFile, err := os.OpenFile(legacyLockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("OpenFile(legacy lock): %v", err)
			}
			defer legacyFile.Close() //nolint:errcheck
			// A legacy process can be descheduled between open and flock.
			if err := reapStaleNudgePollers(env.cityPath); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatalf("Flock(legacy lock): %v", err)
			}
			if err := writeNudgePollerPID(env.pidPath, env.livePID); err != nil {
				t.Fatal(err)
			}
			unlocked := false
			defer func() {
				if !unlocked {
					_ = syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_UN)
				}
			}()

			done := make(chan error, 1)
			go func() {
				done <- entry.call(env)
			}()

			select {
			case err := <-done:
				t.Fatalf("%s returned while pre-roll legacy .pid.lock was held (err=%v)", entry.name, err)
			case <-time.After(300 * time.Millisecond):
			}

			if err := syscall.Flock(int(legacyFile.Fd()), syscall.LOCK_UN); err != nil {
				t.Fatalf("Flock(LOCK_UN): %v", err)
			}
			unlocked = true

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s returned error after legacy lock release: %v", entry.name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s did not unblock after legacy lock release", entry.name)
			}
		})
	}
}

func TestNudgePollerSharedLockSessionSubmitKeepsPerKeyLockFile(t *testing.T) {
	env := newPollerLockTestEnv(t)
	if err := os.MkdirAll(filepath.Dir(env.pidPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	livePIDData := []byte(fmt.Sprintf("%d\n", env.livePID))
	if err := os.WriteFile(env.pidPath, livePIDData, 0o644); err != nil {
		t.Fatalf("WriteFile(pid): %v", err)
	}

	outcome, err := env.mgr.Submit(
		context.Background(),
		env.sessionID,
		"deferred follow-up",
		"",
		runtime.Config{},
		session.SubmitIntentFollowUp,
	)
	if err != nil {
		t.Fatalf("Manager.Submit: %v", err)
	}
	if !outcome.Queued {
		t.Fatal("Manager.Submit outcome.Queued = false, want true")
	}

	pollersDir := citylayout.RuntimePath(env.cityPath, "nudges", "pollers")
	entries, err := os.ReadDir(pollersDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", pollersDir, err)
	}
	var perKeyLocks []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".pid.lock") {
			perKeyLocks = append(perKeyLocks, entry.Name())
		}
	}
	if len(perKeyLocks) != 1 || perKeyLocks[0] != filepath.Base(env.pidPath)+".lock" {
		t.Fatalf("Manager.Submit must share the legacy key lock: %v", perKeyLocks)
	}
}
