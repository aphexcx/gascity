package main

import (
	"context"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// suspendHoldFixture is one session with a ticket in progress, driven through
// whole controller passes over the store's current rows.
type suspendHoldFixture struct {
	*reconcilerTestEnv
	t         *testing.T
	sessionID string
	workID    string
	dops      drainOps
}

func newSuspendHoldFixture(t *testing.T, running bool) *suspendHoldFixture {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addDesired("worker", "worker", running)
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	// Woken well before the first pass, so an exit is no rapid crash.
	env.setSessionMetadata(&session, map[string]string{
		"last_woke_at": env.clk.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
	})
	if running {
		if err := env.sp.SetMeta("worker", "GC_SESSION_ID", session.ID); err != nil {
			t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
		}
	}
	task, err := env.store.Create(beads.Bead{Title: "assigned task", Type: "task"})
	if err != nil {
		t.Fatalf("Create(task): %v", err)
	}
	status := "in_progress"
	if err := env.store.Update(task.ID, beads.UpdateOpts{Status: &status, Assignee: &session.ID}); err != nil {
		t.Fatalf("Update(task): %v", err)
	}
	return &suspendHoldFixture{reconcilerTestEnv: env, t: t, sessionID: session.ID, workID: task.ID, dops: newDrainOps(env.sp)}
}

func (f *suspendHoldFixture) suspend() {
	f.t.Helper()
	suspendSession(f.t, f.store, f.sessionID, f.clk.Now())
}

// suspendSession writes what `gc session suspend` writes in a managed city.
func suspendSession(t *testing.T, store beads.Store, sessionID string, now time.Time) {
	t.Helper()
	if err := sessionFrontDoor(store).ApplyPatch(sessionID, map[string]string{
		"held_until":   now.Add(indefiniteHoldDuration).UTC().Format(time.RFC3339),
		"sleep_intent": "user-hold",
		"state":        "suspended",
	}); err != nil {
		t.Fatalf("suspend: %v", err)
	}
}

// pass runs one controller pass and reports how many sessions it started.
func (f *suspendHoldFixture) pass() int {
	f.t.Helper()
	row, err := f.store.Get(f.sessionID)
	if err != nil {
		f.t.Fatalf("Get(session): %v", err)
	}
	work, err := f.store.Get(f.workID)
	if err != nil {
		f.t.Fatalf("Get(work): %v", err)
	}
	return reconcileSessionBeads(
		context.Background(), []beads.Bead{row}, f.desiredState,
		configuredSessionNames(f.cfg, "", f.store), f.cfg, f.sp, f.store,
		f.dops, []beads.Bead{work}, nil, f.dt, map[string]int{"worker": 1}, false, nil, "",
		nil, f.clk, f.rec, 0, 0, &f.stdout, &f.stderr, f.startOptions...,
	)
}

// drainToSleep passes until the suspended session's drain has ended.
func (f *suspendHoldFixture) drainToSleep() {
	f.t.Helper()
	for range 10 {
		if woken := f.pass(); woken != 0 {
			f.t.Fatalf("a pass of the drain started %d sessions, want 0; stderr=%s", woken, f.stderr.String())
		}
		if !f.sp.IsRunning("worker") && f.sessionInfo(f.sessionID).MetadataState == string(sessionpkg.StateAsleep) {
			return
		}
		f.clk.Time = f.clk.Now().Add(5 * time.Second)
		if f.dt.get(f.sessionID) == nil {
			waitForProviderStopped(f.t, f.sp, "worker")
		}
	}
	f.t.Fatalf("the suspended session's drain did not end: %+v", f.sessionInfo(f.sessionID))
}

// requireStaysDown passes a few times more and wants no start.
func (f *suspendHoldFixture) requireStaysDown() {
	f.t.Helper()
	for i := range 3 {
		f.clk.Time = f.clk.Now().Add(time.Minute)
		if woken := f.pass(); woken != 0 || f.sp.IsRunning("worker") {
			f.t.Fatalf("pass %d started the suspended session (woken=%d), and nobody asked for a wake; stderr=%s", i+1, woken, f.stderr.String())
		}
	}
}

// TestSuspendedSessionWithWorkStaysDownUntilWake: a suspend holds a session
// that has a ticket in progress after its drain has ended, and ends with an
// explicit wake. The drain's end clears sleep_intent and keeps held_until; a
// pass must not take that row for a crashed session under a heartbeat hold.
func TestSuspendedSessionWithWorkStaysDownUntilWake(t *testing.T) {
	f := newSuspendHoldFixture(t, true)
	f.suspend()
	f.drainToSleep()
	f.requireStaysDown()

	if _, err := sessionFrontDoor(f.store).WakeSession(f.sessionID, f.clk.Now(), sessionpkg.WakeOpts{}); err != nil {
		t.Fatalf("WakeSession: %v", err)
	}
	if woken := f.pass(); woken != 1 || !f.sp.IsRunning("worker") {
		t.Fatalf("woken = %d after the wake, want 1; stderr=%s", woken, f.stderr.String())
	}
}

// TestSuspendOutlivesEveryClearedIntent: the other writes that clear
// sleep_intent and keep held_until leave the suspend in force too.
func TestSuspendOutlivesEveryClearedIntent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(f *suspendHoldFixture) error
	}{
		{"drain cut off at its deadline", func(f *suspendHoldFixture) error {
			completeDrain(f.sessionInfo(f.sessionID), sessionFrontDoor(f.store), &drainState{reason: "user-hold"}, f.clk)
			return nil
		}},
		{"gc session kill", func(f *suspendHoldFixture) error {
			fence, err := writeSessionKillFence(f.store, f.sessionID, f.clk.Now())
			if err != nil {
				return err
			}
			return fence.clear(f.store)
		}},
		{"the sleep that gc stop writes", func(f *suspendHoldFixture) error {
			return sessionFrontDoor(f.store).Sleep(f.sessionID, string(sessionpkg.SleepReasonCityStop), f.clk.Now())
		}},
		{"end of a wait", func(f *suspendHoldFixture) error {
			return clearSessionWaitHold(sessionFrontDoor(f.store), f.sessionID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuspendHoldFixture(t, false)
			f.suspend()
			if err := tc.clear(f); err != nil {
				t.Fatalf("clearing the intent: %v", err)
			}
			info := f.sessionInfo(f.sessionID)
			if info.SleepIntent != "" || info.HeldUntil == "" {
				t.Fatalf("sleep_intent = %q, held_until = %q: the case no longer clears one and keeps the other", info.SleepIntent, info.HeldUntil)
			}
			f.requireStaysDown()
		})
	}
}

// TestLongestHeartbeatKeepsCrashRecovery: the longest hold `gc runtime
// heartbeat` can set, also by a clock that runs ahead, still lets a session
// whose process died start again.
func TestLongestHeartbeatKeepsCrashRecovery(t *testing.T) {
	for _, clockAhead := range []time.Duration{0, 30 * time.Minute} {
		t.Run(clockAhead.String(), func(t *testing.T) {
			f := newSuspendHoldFixture(t, false)
			heldUntil := f.clk.Now().Add(clockAhead + maximumHeartbeatDuration).UTC().Format(time.RFC3339)
			if err := f.store.SetMetadata(f.sessionID, "held_until", heldUntil); err != nil {
				t.Fatalf("SetMetadata(held_until): %v", err)
			}
			if woken := f.pass(); woken != 1 || !f.sp.IsRunning("worker") {
				t.Fatalf("woken = %d, want 1: a heartbeat hold must not stop crash recovery; stderr=%s", woken, f.stderr.String())
			}
		})
	}
}
