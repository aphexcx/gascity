package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// faultyReadStore fails the reads it is told to fail.
type faultyReadStore struct {
	*failingTerminalNudgeStore
	failGet       string
	failListLabel string
}

func (s *faultyReadStore) Get(id string) (beads.Bead, error) {
	if s.failGet != "" && id == s.failGet {
		return beads.Bead{}, fmt.Errorf("getting %q:\ndolt connection refused", id)
	}
	return s.failingTerminalNudgeStore.Get(id)
}

func (s *faultyReadStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.failListLabel != "" && query.Label == s.failListLabel {
		return nil, fmt.Errorf("listing %q: dolt connection refused", query.Label)
	}
	return s.failingTerminalNudgeStore.List(query)
}

// readsThrough puts a store whose reads can fail between the wait loop and r's
// store.
func (r *deadWaitReminder) readsThrough() *faultyReadStore {
	faulty := &faultyReadStore{failingTerminalNudgeStore: r.store}
	r.sessFront = cliSessionFrontDoor(faulty, nil, r.dir)
	return faulty
}

func (r *deadWaitReminder) requireMarkers(t *testing.T, want map[string]string) {
	t.Helper()
	owner, err := r.store.Get(r.wait.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"wait_hold", "sleep_intent", "sleep_reason"} {
		if got := owner.Metadata[key]; got != want[key] {
			t.Errorf("session's %s = %q, want %q", key, got, want[key])
		}
	}
}

func (r *deadWaitReminder) deadReminderLine(cleared string) string {
	return fmt.Sprintf("gc wait: wait %q failed, its reminder is dead; session %q: cleared %s\n", r.wait.ID, r.wait.SessionID, cleared)
}

// The write that ends the hold does not depend on the read before it. When only
// the read fails, the markers go all the same and nobody knows what they held.
func TestDeadReminderSaysWhenTheHoldItClearedCouldNotBeRead(t *testing.T) {
	for name, pass := range map[string]func(*deadWaitReminder) error{
		"prepare":  (*deadWaitReminder).prepareWaits,
		"dispatch": (*deadWaitReminder).dispatchWaits,
	} {
		t.Run(name, func(t *testing.T) {
			r := newDeadWaitReminder(t, waitStateReady, heldByWait())
			r.expireWithRecord(t)
			store := r.readsThrough()
			store.failGet = r.wait.SessionID
			got := r.lines(t, func() error { return pass(r) })
			if len(got) != 1 {
				t.Fatalf("lines of the wait loop: %q, want one, though the error has two", got)
			}
			for _, want := range []string{r.wait.ID, r.wait.SessionID, "its reminder is dead", "could not be read"} {
				if !strings.Contains(got[0], want) {
					t.Errorf("line %q does not say %q", got[0], want)
				}
			}
			for _, claim := range []string{"wait_hold", "sleep_intent", "sleep_reason"} {
				if strings.Contains(got[0], claim) {
					t.Errorf("line %q names %s, which was not read", got[0], claim)
				}
			}
			// sleep_reason is emptied only when it was seen to be the wait's.
			r.requireEnd(t, map[string]string{"sleep_reason": "wait-hold"})
			store.failGet = ""
			if again := r.lines(t, func() error { return pass(r) }); len(again) != 0 {
				t.Errorf("the next pass wrote %q", again)
			}
		})
	}
}

// strandHold lets pass end r's wait while the store keeps it from ending the
// wait's hold, and then lets the store answer again.
func (r *deadWaitReminder) strandHold(t *testing.T, fault string, pass func(*deadWaitReminder) error) {
	t.Helper()
	store := r.readsThrough()
	switch fault {
	case "clear refused":
		r.store.failID = r.wait.SessionID
	case "lookup failed":
		store.failListLabel = "session:" + r.wait.SessionID
	default:
		t.Fatalf("unknown fault %q", fault)
	}
	r.warnings.Reset()
	if err := pass(r); err == nil {
		t.Fatal("the pass did not return the store's fault")
	}
	if r.warnings.Len() != 0 {
		t.Errorf("lines for a hold that was not ended: %q", r.warnings.String())
	}
	wait, err := r.store.Get(r.wait.ID)
	if err != nil || wait.Status != "closed" {
		t.Fatalf("the pass left the wait %q (%v), want it closed", wait.Status, err)
	}
	r.requireMarkers(t, heldByWait())
	r.store.failID, store.failListLabel = "", ""
	// Nothing in memory is handed on: the next pass is that of a new process.
	r.sessFront = cliSessionFrontDoor(r.store, nil, r.dir)
}

// A closed wait is in no list of open waits. Its hold is ended all the same by
// the first pass that finds the store answering.
func TestWaitLoopEndsTheHoldItCouldNotEndBefore(t *testing.T) {
	for _, fault := range []string{"clear refused", "lookup failed"} {
		for name, pass := range map[string]func(*deadWaitReminder) error{
			"prepare":  (*deadWaitReminder).prepareWaits,
			"dispatch": (*deadWaitReminder).dispatchWaits,
		} {
			t.Run(fault+"/"+name, func(t *testing.T) {
				r := newDeadWaitReminder(t, waitStateReady, heldByWait())
				r.expireWithRecord(t)
				r.strandHold(t, fault, pass)
				want := []string{r.deadReminderLine("wait_hold, sleep_intent, sleep_reason")}
				if got := r.lines(t, r.prepareWaits); !slices.Equal(got, want) {
					t.Errorf("lines of the next pass:\n got %q\nwant %q", got, want)
				}
				r.requireEnd(t, nil)
				if again := r.lines(t, r.prepareWaits); len(again) != 0 {
					t.Errorf("the pass after it wrote %q", again)
				}
			})
		}
	}
}

// A store that still refuses keeps the hold, and keeps no other wait from its turn.
func TestWaitLoopGoesOnWhileAHoldCannotBeEnded(t *testing.T) {
	r := newDeadWaitReminder(t, waitStateReady, heldByWait())
	r.expireWithRecord(t)
	r.strandHold(t, "clear refused", (*deadWaitReminder).prepareWaits)
	other, err := r.store.Create(beads.Bead{Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: map[string]string{
		"session_name": "other", "agent_name": "other", "continuation_epoch": "1", "state": "awake",
	}})
	if err != nil {
		t.Fatal(err)
	}
	ready := r.addWait(t, other.ID, waitStateReady)
	r.store.failID = r.wait.SessionID
	var woken map[string]bool
	if got := r.lines(t, func() (err error) {
		woken, err = prepareWaitWakeStateWithSnapshot(r.dir, r.sessFront, r.store, r.nudges, r.clk.Now(), nil)
		return err
	}); len(got) != 0 {
		t.Errorf("lines while the store refuses: %q", got)
	}
	if !woken[ready.SessionID] {
		t.Errorf("sessions with a ready wait: %v, want %q among them", woken, ready.SessionID)
	}
	r.requireMarkers(t, heldByWait())
	r.store.failID = ""
	want := []string{r.deadReminderLine("wait_hold, sleep_intent, sleep_reason")}
	if got := r.lines(t, r.prepareWaits); !slices.Equal(got, want) {
		t.Errorf("lines once the store answers:\n got %q\nwant %q", got, want)
	}
	r.requireMarkers(t, nil)
}

// The later pass takes only what the ended wait left behind.
func TestWaitLoopLeavesWhatIsNotTheEndedWaits(t *testing.T) {
	for _, tc := range []struct {
		name        string
		since       func(*testing.T, *deadWaitReminder)
		wantCleared string
		wantMarkers map[string]string
	}{
		{
			name: "another wait opened since",
			since: func(t *testing.T, r *deadWaitReminder) {
				r.addWait(t, r.wait.SessionID, waitStatePending)
			},
			wantMarkers: heldByWait(),
		},
		{
			name: "suspended since",
			since: func(t *testing.T, r *deadWaitReminder) {
				if err := r.store.SetMetadataBatch(r.wait.SessionID, map[string]string{"sleep_intent": "user-hold"}); err != nil {
					t.Fatal(err)
				}
			},
			wantCleared: "wait_hold, sleep_reason",
			wantMarkers: map[string]string{"sleep_intent": "user-hold"},
		},
		{
			name: "woken since",
			since: func(t *testing.T, r *deadWaitReminder) {
				if err := r.store.SetMetadataBatch(r.wait.SessionID, map[string]string{"wait_hold": "", "sleep_intent": "", "sleep_reason": ""}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "asleep for another reason since",
			since: func(t *testing.T, r *deadWaitReminder) {
				if err := r.store.SetMetadataBatch(r.wait.SessionID, map[string]string{"sleep_reason": "idle-timeout"}); err != nil {
					t.Fatal(err)
				}
			},
			wantCleared: "wait_hold, sleep_intent",
			wantMarkers: map[string]string{"sleep_reason": "idle-timeout"},
		},
		{
			name: "woken and suspended since",
			since: func(t *testing.T, r *deadWaitReminder) {
				if err := r.store.SetMetadataBatch(r.wait.SessionID, map[string]string{"wait_hold": "", "sleep_intent": "user-hold", "sleep_reason": "user-hold"}); err != nil {
					t.Fatal(err)
				}
			},
			wantMarkers: map[string]string{"sleep_intent": "user-hold", "sleep_reason": "user-hold"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeadWaitReminder(t, waitStateReady, heldByWait())
			r.expireWithRecord(t)
			r.strandHold(t, "clear refused", (*deadWaitReminder).prepareWaits)
			tc.since(t, r)
			var want []string
			if tc.wantCleared != "" {
				want = []string{r.deadReminderLine(tc.wantCleared)}
			}
			if got := r.lines(t, r.prepareWaits); !slices.Equal(got, want) {
				t.Errorf("lines of the next pass:\n got %q\nwant %q", got, want)
			}
			r.requireMarkers(t, tc.wantMarkers)
		})
	}
	t.Run("a hold without an ended wait", func(t *testing.T) {
		r := newDeadWaitReminder(t, waitStateReady, heldByWait())
		if err := r.store.Delete(r.wait.ID); err != nil {
			t.Fatal(err)
		}
		if got := r.lines(t, r.prepareWaits); len(got) != 0 {
			t.Errorf("lines for a hold no wait left: %q", got)
		}
		r.requireMarkers(t, heldByWait())
	})
}

// gc session wait writes its wait and its hold from another process. The
// controller's cache can know the hold before the wait it belongs to.
func TestWaitLoopSeesAWaitItsCacheDoesNotKnow(t *testing.T) {
	r := newDeadWaitReminder(t, waitStateReady, heldByWait())
	r.expireWithRecord(t)
	r.strandHold(t, "clear refused", (*deadWaitReminder).prepareWaits)
	cached := beads.NewCachingStoreForTest(r.store, nil)
	if err := cached.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.sessFront = cliSessionFrontDoor(cached, nil, r.dir)
	opened := r.addWait(t, r.wait.SessionID, waitStatePending)
	if known, err := r.sessFront.WaitsForSession(r.wait.SessionID); err != nil || len(known) != 0 {
		t.Fatalf("the cache already knows %v (%v), so this test shows nothing", known, err)
	}
	if got := r.lines(t, r.prepareWaits); len(got) != 0 {
		t.Errorf("lines while wait %s is open: %q", opened.ID, got)
	}
	r.requireMarkers(t, heldByWait())

	// Once that wait has ended too, the hold goes, through the same cache.
	r.clk.Advance(time.Minute)
	if err := cliSessionFrontDoor(r.store, nil, r.dir).CancelWait(opened.ID, r.clk.Now(), ""); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("gc wait: wait %q ended (canceled), and a later pass ended its hold; session %q: cleared wait_hold, sleep_intent, sleep_reason\n", opened.ID, r.wait.SessionID)
	if got := r.lines(t, r.prepareWaits); !slices.Equal(got, []string{want}) {
		t.Errorf("lines once it has ended:\n got %q\nwant %q", got, want)
	}
	r.requireMarkers(t, nil)
	if again := r.lines(t, r.prepareWaits); len(again) != 0 {
		t.Errorf("the pass after it wrote %q", again)
	}
}

// Every way the wait loop ends a wait ends its hold too, so every one of them can
// leave it behind.
func TestWaitLoopEndsTheHoldOfAnyEndedWait(t *testing.T) {
	now := time.Date(2026, 3, 2, 4, 5, 6, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		waitMeta  map[string]string
		wantState string
	}{
		{name: "expired", waitMeta: map[string]string{"expires_at": now.Add(-time.Minute).Format(time.RFC3339)}, wantState: waitStateExpired},
		{name: "continuation gone", waitMeta: map[string]string{"registered_epoch": "0"}, wantState: waitStateCanceled},
		{name: "dependency gone", waitMeta: map[string]string{"kind": "deps", "dep_ids": "gone-1", "dep_mode": "all"}, wantState: waitStateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeadWaitReminder(t, waitStatePending, heldByWait())
			if err := r.store.SetMetadataBatch(r.wait.ID, tc.waitMeta); err != nil {
				t.Fatal(err)
			}
			r.strandHold(t, "clear refused", (*deadWaitReminder).prepareWaits)
			got := r.lines(t, r.prepareWaits)
			want := fmt.Sprintf("gc wait: wait %q ended (%s), and a later pass ended its hold; session %q: cleared wait_hold, sleep_intent, sleep_reason\n", r.wait.ID, tc.wantState, r.wait.SessionID)
			if !slices.Equal(got, []string{want}) {
				t.Errorf("lines of the next pass:\n got %q\nwant %q", got, want)
			}
			r.requireMarkers(t, nil)
			if again := r.lines(t, r.prepareWaits); len(again) != 0 {
				t.Errorf("the pass after it wrote %q", again)
			}
		})
	}
}

// The line names the wait whose hold was left: the one that ended last.
func TestWaitLoopNamesTheWaitThatEndedLast(t *testing.T) {
	r := newDeadWaitReminder(t, waitStateReady, heldByWait())
	later := r.addWait(t, r.wait.SessionID, waitStatePending)
	if err := r.sessFront.CancelWait(later.ID, r.clk.Now(), ""); err != nil {
		t.Fatal(err)
	}
	r.expireWithRecord(t)
	r.strandHold(t, "clear refused", (*deadWaitReminder).prepareWaits)
	want := []string{r.deadReminderLine("wait_hold, sleep_intent, sleep_reason")}
	if got := r.lines(t, r.prepareWaits); !slices.Equal(got, want) {
		t.Errorf("lines of the next pass:\n got %q\nwant %q", got, want)
	}
}
