package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// holdSharedNudgeLock takes the lock file of session as another gc process
// does: past the lock in this process's memory.
func holdSharedNudgeLock(t *testing.T, tm *Tmux, session string) (release func()) {
	t.Helper()
	path := tm.nudgeLockPath(session)
	file, err := lockNudgeFile(path, time.Now())
	if err != nil {
		t.Fatalf("taking the shared nudge lock: %v", err)
	}
	return func() { unlockNudgeFile(file, path) }
}

// Every road that takes the nudge lock waits for another process that holds
// it, no longer than its limit, and types nothing meanwhile.
func TestNudgeRoadsWaitForTheLockOfAnotherProcess(t *testing.T) {
	const pane = "%7"
	for _, road := range []struct {
		name  string
		drive func(tm *Tmux, session string) error
	}{
		{"NudgeSession", func(tm *Tmux, session string) error { return tm.NudgeSession(session, "hello") }},
		{"NudgePane", func(tm *Tmux, _ string) error { return tm.NudgePane(pane, "hello") }},
		{"model-switch dialog", (*Tmux).DismissModelSwitchModalIfPresent},
		{"ClearInput", func(tm *Tmux, session string) error {
			return tm.ClearInput(context.Background(), session, 0)
		}},
		{"hidden attach client", func(tm *Tmux, session string) error {
			sink := &recordingWriteCloser{}
			tm.hiddenAttachClients = map[string]*hiddenAttachClient{session: {stdin: sink}}
			_, _, err := tm.sendHiddenAttachedText(session, "hello")
			if typed := sink.written(); typed != "" {
				return fmt.Errorf("typed %q through the client", typed)
			}
			return err
		}},
	} {
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := t.Name()
				t.Cleanup(func() { sessionNudgeLocks.Delete(session) })
				tm := NewTmux()
				var typed []string
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					line := strings.Join(args, " ")
					if strings.Contains(line, "send-keys") || strings.Contains(line, "paste-buffer") {
						typed = append(typed, line)
					}
					if strings.HasSuffix(line, "#{session_name}") && strings.Contains(line, pane) {
						return session, nil
					}
					return "", nil
				}}
				release := holdSharedNudgeLock(t, tm, session)
				defer release()

				start := time.Now()
				err := road.drive(tm, session)
				if err == nil || !strings.Contains(err.Error(), "nudge lock timeout") {
					t.Errorf("error = %v, want the nudge lock's timeout", err)
				}
				if waited := time.Since(start); waited != tm.cfg.NudgeLockTimeout {
					t.Errorf("waited %v, want the limit of %v", waited, tm.cfg.NudgeLockTimeout)
				}
				if len(typed) != 0 {
					t.Errorf("typed %q while another process held the lock", typed)
				}
			})
		})
	}
}

// A delivery that waits goes on as soon as the other process is done, and
// leaves no lock file behind.
func TestNudgeGoesOnWhenTheOtherProcessIsDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newRecoveryPane(t)
		release := holdSharedNudgeLock(t, tm, t.Name())
		const held = 3 * time.Second
		time.AfterFunc(held, release)

		var pasted time.Duration
		start := time.Now()
		pane.onPaste = func() { pasted, pane.draft = time.Since(start), "hello" }
		if err := tm.NudgeSession(t.Name(), "hello"); err != nil {
			t.Fatalf("NudgeSession: %v", err)
		}
		if pasted < held || pasted > held+time.Second {
			t.Errorf("pasted after %v, want soon after %v", pasted, held)
		}
		if len(pane.submitted) != 1 {
			t.Errorf("submitted %q, want the one message", pane.submitted)
		}
		if _, err := os.Lstat(tm.nudgeLockPath(t.Name())); !os.IsNotExist(err) {
			t.Errorf("lock file after the delivery: %v, want none", err)
		}
	})
}

// A lock file that cannot be made is said once and stops no delivery.
func TestNudgeIsDeliveredWithoutASharedLock(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_TMPDIR", blocked)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	synctest.Test(t, func(t *testing.T) {
		tm, pane := newRecoveryPane(t)
		pane.onPaste = func() { pane.draft = "hello" }
		if err := tm.NudgeSession(t.Name(), "hello"); err != nil {
			t.Fatalf("NudgeSession: %v", err)
		}
		if len(pane.submitted) != 1 {
			t.Errorf("submitted %q, want the one message", pane.submitted)
		}
	})
	if got := strings.Count(logged.String(), "without the lock shared with other gc processes"); got != 1 {
		t.Errorf("log names the missing lock %d times, want once:\n%s", got, logged.String())
	}
}

// Sessions of one name on two tmux servers are two input lines: neither waits
// for the other, in one process or in two.
func TestNudgeLockIsPerServerAndSession(t *testing.T) {
	on := func(server string) *Tmux { return NewTmuxWithConfig(Config{SocketName: server}) }
	unlock, ok := on("city-a").lockNudges("lead", time.Second)
	if !ok {
		t.Fatal("the first lock was not free")
	}
	defer unlock()
	for _, other := range []struct{ server, session string }{{"city-b", "lead"}, {"city-a", "second"}} {
		if on(other.server).nudgeLockPath(other.session) == on("city-a").nudgeLockPath("lead") {
			t.Errorf("%v shares the lock file of city-a's lead", other)
		}
		unlock, ok := on(other.server).lockNudges(other.session, time.Second)
		if !ok {
			t.Errorf("%v waits for city-a's lead", other)
			continue
		}
		unlock()
	}
	if _, ok := on("city-a").lockNudges("lead", 100*time.Millisecond); ok {
		t.Error("city-a's lead was locked twice")
	}
}

// Inside a pane tmux itself goes to that pane's server, named or not, so both
// ways to name one server must come to one lock.
func TestNudgeLockFollowsTheServerTmuxPicks(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("TMUX", "")
	unnamed := NewTmux()
	if got, want := unnamed.nudgeLockPath("lead"), NewTmuxWithConfig(Config{SocketName: "default"}).nudgeLockPath("lead"); got != want {
		t.Errorf("lock of the default server = %s, want %s", got, want)
	}
	t.Setenv("TMUX", namedSocketPath("city")+",123,0")
	if got, want := unnamed.nudgeLockPath("lead"), NewTmuxWithConfig(Config{SocketName: "city"}).nudgeLockPath("lead"); got != want {
		t.Errorf("lock inside a pane = %s, want the pane's server %s", got, want)
	}
}

// A lock file that something else removed is replaced by the next delivery.
// The end of the first delivery must not take the new file away.
func TestNudgeLockEndsOnlyItsOwnFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gc-nudge.lock")
	first, err := tryLockNudgeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	second, err := tryLockNudgeFile(path)
	if err != nil {
		t.Fatalf("a new lock beside a removed file: %v", err)
	}
	unlockNudgeFile(first, path)
	if _, err := tryLockNudgeFile(path); !errors.Is(err, errNudgeLockHeld) {
		t.Errorf("lock after the first delivery's end: %v, want it held by the second", err)
	}
	unlockNudgeFile(second, path)
}
