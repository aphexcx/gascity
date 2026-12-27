package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/processgroup/processgrouptest"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
)

// nudgePollerLogLines returns what the pollers of a city left for an operator to
// read, one entry for each line.
func nudgePollerLogLines(t *testing.T, cityPath string) []string {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(filepath.Dir(nudgePollerPIDPath(cityPath, "any", "any")), "*.log*"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, path := range logs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines = slices.AppendSeq(lines, strings.Lines(string(data)))
	}
	return lines
}

// sessionScriptForTest is a session provider that starts nothing: its one session
// runs, idle, until it has taken a nudge. Its poller then has nothing left to do.
func sessionScriptForTest(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session-stand-in")
	script := "#!/bin/sh\ncase \"$1\" in\nis-running) if [ -e \"$0.nudged\" ]; then echo false; else echo true; fi ;;\nnudge) cat >\"$0.nudged\" ;;\nget-meta) ;;\n*) exit 2 ;;\nesac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// A tombstone's repair ends a wait's hold, and its line is the only trace of
// that. The repair is often made by a poller that gc started by itself, whose
// output nobody is reading at that moment.
func TestNudgePollerStartedByGCLeavesItsRepairLine(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, false, "worker")
	t.Setenv("GC_HOME", t.TempDir())
	t.Setenv("GC_SESSION", "exec:"+sessionScriptForTest(t))
	tomlPath := filepath.Join(cityPath, "city.toml")
	toml, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tomlPath, append(toml, "\n[session]\nnudge_poll_interval = \"20ms\"\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	if err := store.SetMetadataBatch(owner.ID, heldByWait()); err != nil {
		t.Fatal(err)
	}
	created, err := store.Create(beads.Bead{
		Type: waitBeadType, Labels: []string{waitBeadLabel, "session:" + owner.ID},
		Metadata: map[string]string{"session_id": owner.ID, "state": waitStateReady, "registered_epoch": "1", "delivery_attempt": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessFront := sessionFrontDoor(store)
	wait, err := sessFront.GetWait(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	reminderID := waitNudgeID(wait)
	if err := sessFront.FailWaitFromNudge(wait.ID, now, reminderID, "expired", ""); err != nil {
		t.Fatal(err)
	}
	// The enqueue repairs too, so the tombstone comes after it: only the poller is
	// left to repair it.
	due := newQueuedNudgeWithOptions("worker", "look at the build", "session", now, queuedNudgeOptions{SessionID: owner.ID, ContinuationEpoch: "1"})
	if err := enqueueQueuedNudgeWithStore(cityPath, beads.NudgesStore{Store: store}, due); err != nil {
		t.Fatal(err)
	}
	if err := nudgequeue.WithState(cityPath, func(state *nudgeQueueState) error {
		state.Tombstones = append(state.Tombstones, nudgequeue.Tombstone{
			ID: reminderID, Agent: "worker", SessionID: owner.ID, Source: "wait",
			Reference:     &nudgeReference{Kind: "bead", ID: wait.ID},
			TerminalState: "expired", TerminalReason: "expired",
			TerminalAt: now.Add(-nudgequeue.DeadLetterRetention), DeletedAt: now.Add(-time.Hour), RepairPending: true,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gc := filepath.Join(t.TempDir(), "gc")
	if err := os.Symlink(os.Args[0], gc); err != nil {
		t.Fatal(err)
	}
	orig := nudgePollerExecutable
	nudgePollerExecutable = func() (string, error) { return gc, nil }
	t.Cleanup(func() { nudgePollerExecutable = orig })
	if err := ensureNudgePoller(cityPath, owner.ID, owner.Metadata["session_name"]); err != nil {
		t.Fatal(err)
	}
	pid := readNudgePollerPIDForTest(t, nudgePollerPIDPath(cityPath, owner.Metadata["session_name"], owner.ID))
	t.Cleanup(func() {
		if err := stopCityNudgePollers(cityPath); err != nil {
			t.Error(err)
		}
	})
	processgrouptest.RequireReaped(t, pid, time.Minute)

	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	if tombstone, ok := state.Tombstone(reminderID); !ok || tombstone.RepairPending {
		t.Fatalf("the poller did not repair the tombstone; its log: %q", nudgePollerLogLines(t, cityPath))
	}
	reopened, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer closeBeadStoreHandle(reopened) //nolint:errcheck // read-only
	after, err := reopened.Get(owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	for key := range heldByWait() {
		if after.Metadata[key] != "" {
			t.Errorf("session's %s = %q after the repair, want it empty", key, after.Metadata[key])
		}
	}
	want := fmt.Sprintf("gc nudge: tombstone %q repaired: terminal wait reference; session %q: cleared wait_hold, sleep_intent, sleep_reason\n", reminderID, owner.ID)
	got := slices.DeleteFunc(nudgePollerLogLines(t, cityPath), func(line string) bool { return !strings.Contains(line, "tombstone") })
	if !slices.Equal(got, []string{want}) {
		t.Errorf("lines about the repair in the poller's log:\n got %q\nwant %q", got, want)
	}
}

// startNudgePollerStubForTest starts a poller that runs body, and waits until it
// has ended.
func startNudgePollerStubForTest(t *testing.T, cityPath, body string) {
	t.Helper()
	useNudgePollerStubForTest(t, body)
	if err := ensureNudgePoller(cityPath, "worker", "session-worker"); err != nil {
		t.Fatalf("ensureNudgePoller: %v", err)
	}
	pidPath := nudgePollerPIDPath(cityPath, "session-worker", "worker")
	processgrouptest.RequireReaped(t, readNudgePollerPIDForTest(t, pidPath), nudgePollerReapLimit)
}

func TestNudgePollerLogOutlivesTheNextPoller(t *testing.T) {
	cityPath := t.TempDir()
	startNudgePollerStubForTest(t, cityPath, "echo first >&2\n")
	startNudgePollerStubForTest(t, cityPath, "echo second >&2\n")
	if got, want := nudgePollerLogLines(t, cityPath), []string{"first\n", "second\n"}; !slices.Equal(got, want) {
		t.Errorf("the pollers' log = %q, want %q", got, want)
	}
}

func TestNudgePollerStartsWithoutItsLog(t *testing.T) {
	cityPath := t.TempDir()
	pidPath := nudgePollerPIDPath(cityPath, "session-worker", "worker")
	if err := os.MkdirAll(strings.TrimSuffix(pidPath, ".pid")+".log", 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	startNudgePollerStubForTest(t, cityPath, "echo lost >&2\n: > '"+ran+"'\n")
	if _, err := os.Stat(ran); err != nil {
		t.Errorf("the poller did not run: %v", err)
	}
}

// A poller lives as long as its session, so it keeps its own log in bounds.
func TestNudgePollerSetsItsFullLogAsideWhileItRuns(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, false, "worker")
	markNudgePollCityRunningForTest(t)
	owner := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	sessionName := owner.Metadata["session_name"]
	logPath := strings.TrimSuffix(nudgePollerPIDPath(cityPath, sessionName, owner.ID), ".pid") + ".log"
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close() //nolint:errcheck
	oldStderr, oldObserve := os.Stderr, nudgeObserveTarget
	t.Cleanup(func() { os.Stderr, nudgeObserveTarget = oldStderr, oldObserve })
	os.Stderr = log
	full := strings.Repeat("x", 1<<20) + "\n"
	observed := 0
	nudgeObserveTarget = func(nudgeTarget, beads.Store, runtime.Provider) (worker.LiveObservation, error) {
		observed++
		if observed == 1 {
			if _, err := log.WriteString(full); err != nil {
				t.Error(err)
			}
		}
		idle := time.Now().Add(-time.Hour)
		return worker.LiveObservation{Running: observed == 1, LastActivity: &idle}, nil
	}

	if code := cmdNudgePoll([]string{owner.ID}, sessionName, time.Millisecond, 0, true, io.Discard, log); code != 0 {
		t.Fatalf("cmdNudgePoll = %d, want 0", code)
	}
	if got, err := os.ReadFile(logPath); err != nil || strings.Contains(string(got), full) {
		t.Errorf("the poller left %d bytes in its log (%v), want them set aside", len(got), err)
	}
	if got, err := os.ReadFile(logPath + ".1"); err != nil || !strings.Contains(string(got), full) {
		t.Errorf("the log set aside holds %d bytes (%v), want the %d of the full log", len(got), err, len(full))
	}
}
