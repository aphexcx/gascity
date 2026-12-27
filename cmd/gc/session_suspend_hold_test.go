package main

import (
	"context"
	"errors"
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
	name      string
	sessionID string
	workID    string
	dops      drainOps
}

func newSuspendHoldFixture(t *testing.T, running bool) *suspendHoldFixture {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{}
	f := &suspendHoldFixture{reconcilerTestEnv: env, t: t, dops: newDrainOps(env.sp)}
	return f.beside("worker", running)
}

// beside adds a session with a ticket of its own to the same city. A pass of
// either fixture covers both.
func (f *suspendHoldFixture) beside(name string, running bool) *suspendHoldFixture {
	f.t.Helper()
	env := f.reconcilerTestEnv
	env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: name, StartCommand: "test-cmd"})
	env.addDesired(name, name, running)
	session := env.createSessionBead(name, name)
	env.markSessionActive(&session)
	// Woken well before the first pass, so an exit is no rapid crash.
	env.setSessionMetadata(&session, map[string]string{
		"last_woke_at": env.clk.Now().Add(-30 * time.Minute).UTC().Format(time.RFC3339),
	})
	if running {
		if err := env.sp.SetMeta(name, "GC_SESSION_ID", session.ID); err != nil {
			f.t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
		}
	}
	task, err := env.store.Create(beads.Bead{Title: "assigned task", Type: "task"})
	if err != nil {
		f.t.Fatalf("Create(task): %v", err)
	}
	status := "in_progress"
	if err := env.store.Update(task.ID, beads.UpdateOpts{Status: &status, Assignee: &session.ID}); err != nil {
		f.t.Fatalf("Update(task): %v", err)
	}
	return &suspendHoldFixture{reconcilerTestEnv: env, t: f.t, name: name, sessionID: session.ID, workID: task.ID, dops: f.dops}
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
	return f.passOver(f.rows())
}

// rows reads the open sessions as a pass does when it begins.
func (f *suspendHoldFixture) rows() []beads.Bead {
	f.t.Helper()
	rows, err := loadSessionBeads(f.store)
	if err != nil {
		f.t.Fatalf("loadSessionBeads: %v", err)
	}
	return rows
}

// passOver runs one controller pass over rows that were read before it.
func (f *suspendHoldFixture) passOver(rows []beads.Bead) int {
	f.t.Helper()
	work, err := f.store.List(beads.ListQuery{Status: "in_progress", Type: "task"})
	if err != nil {
		f.t.Fatalf("List(work): %v", err)
	}
	return reconcileSessionBeads(
		context.Background(), rows, f.desiredState,
		configuredSessionNames(f.cfg, "", f.store), f.cfg, f.sp, f.store,
		f.dops, work, nil, f.dt, map[string]int{"worker": 1}, false, nil, "",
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
		if !f.sp.IsRunning(f.name) && f.sessionInfo(f.sessionID).MetadataState == string(sessionpkg.StateAsleep) {
			return
		}
		f.clk.Time = f.clk.Now().Add(5 * time.Second)
		if f.dt.get(f.sessionID) == nil {
			waitForProviderStopped(f.t, f.sp, f.name)
		}
	}
	f.t.Fatalf("the suspended session's drain did not end: %+v", f.sessionInfo(f.sessionID))
}

// requireStaysDown passes a few times more and wants no start.
func (f *suspendHoldFixture) requireStaysDown() {
	f.t.Helper()
	for i := range 3 {
		f.clk.Time = f.clk.Now().Add(time.Minute)
		if woken := f.pass(); woken != 0 || f.sp.IsRunning(f.name) {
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

// suspendMarks are the three values that a suspend leaves on a session's row.
type suspendMarks struct{ heldUntil, intent, sleepReason string }

func (f *suspendHoldFixture) marks() suspendMarks {
	info := f.sessionInfo(f.sessionID)
	return suspendMarks{info.HeldUntil, info.SleepIntent, info.SleepReason}
}

// requireNoMarks wants nothing of a suspend on the row.
func (f *suspendHoldFixture) requireNoMarks(when string) {
	f.t.Helper()
	if got := f.marks(); got.heldUntil != "" || got.intent == "user-hold" || got.sleepReason == "user-hold" {
		f.t.Fatalf("%s the running session keeps marks of its suspend: %+v", when, got)
	}
}

// drainToDeadline is drainToSleep for a drain that nobody acknowledges in time.
// Its end stores the sleep reason user-hold.
func (f *suspendHoldFixture) drainToDeadline() {
	f.t.Helper()
	// An acknowledgement does not count without a generation.
	if err := f.store.SetMetadata(f.sessionID, "generation", ""); err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	f.clk.Time = f.clk.Now().Add(defaultDrainTimeout + time.Minute)
	f.drainToSleep()
	if got := f.marks(); got.sleepReason != "user-hold" || got.intent != "" || got.heldUntil == "" {
		f.t.Fatalf("marks after a drain cut off at its deadline = %+v, want the sleep reason user-hold and the hold", got)
	}
}

func (f *suspendHoldFixture) attach(store beads.Store) error {
	f.t.Helper()
	handle, err := workerHandleForSessionWithConfig("", store, f.sp, f.cfg, f.sessionID)
	if err != nil {
		f.t.Fatal(err)
	}
	return handle.Attach(f.t.Context())
}

// resumeAsBefore starts the suspended session again and leaves on its row what
// the program did before a start or an attach ended a suspend.
func (f *suspendHoldFixture) resumeAsBefore(by string) {
	f.t.Helper()
	left := f.marks()
	switch by {
	case "the controller":
		// Its crash recovery took the suspend for a heartbeat's hold.
		if _, err := sessionFrontDoor(f.store).WakeSession(f.sessionID, f.clk.Now(), sessionpkg.WakeOpts{}); err != nil {
			f.t.Fatalf("WakeSession: %v", err)
		}
		if woken := f.pass(); woken != 1 {
			f.t.Fatalf("woken = %d, want 1; stderr=%s", woken, f.stderr.String())
		}
		left.sleepReason = "" // the start had cleared it
	case "an attach":
		if err := f.attach(f.store); err != nil {
			f.t.Fatalf("Attach: %v", err)
		}
	}
	if err := f.store.SetMetadataBatch(f.sessionID, map[string]string{
		"held_until": left.heldUntil, "sleep_intent": left.intent, "sleep_reason": left.sleepReason,
	}); err != nil {
		f.t.Fatal(err)
	}
	if !f.sp.IsRunning(f.name) || f.marks() != left || left.heldUntil == "" {
		f.t.Fatalf("running = %v, marks = %+v: want a running session under the old hold", f.sp.IsRunning(f.name), f.marks())
	}
	f.clk.Time = f.clk.Now().Add(30 * time.Minute) // a later exit is no rapid crash
}

// kill does what `gc session kill` writes and stops.
func (f *suspendHoldFixture) kill() {
	f.t.Helper()
	f.killUnseen()
	f.exit()
}

// killUnseen is kill for a controller whose view of the runtime lags behind the
// stop: the row says killed and the process still shows until exit.
func (f *suspendHoldFixture) killUnseen() {
	f.t.Helper()
	fence, err := writeSessionKillFence(f.store, f.sessionID, f.clk.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	if err := fence.clear(f.store); err != nil {
		f.t.Fatal(err)
	}
}

// exit ends the session's process.
func (f *suspendHoldFixture) exit() {
	f.t.Helper()
	if err := f.sp.Stop(f.name); err != nil {
		f.t.Fatal(err)
	}
}

// requireRecovered wants the next passes to start the session once.
func (f *suspendHoldFixture) requireRecovered() {
	f.t.Helper()
	woken := 0
	for range 3 {
		woken += f.pass()
		f.clk.Time = f.clk.Now().Add(time.Minute)
	}
	if woken != 1 || !f.sp.IsRunning(f.name) {
		f.t.Fatalf("woken = %d, running = %v: want the session with its ticket started again once; marks %+v; stderr=%s",
			woken, f.sp.IsRunning(f.name), f.marks(), f.stderr.String())
	}
}

// TestSessionResumedBeforeTheUpgradeIsRecovered: a session that was suspended
// and started again by a program that left the hold in place. A pass clears it,
// and the session is started again when its process ends. A session beside it
// that really is suspended, with the same hold on its row, stays down.
func TestSessionResumedBeforeTheUpgradeIsRecovered(t *testing.T) {
	for _, by := range []string{"the controller", "an attach"} {
		for _, end := range []struct {
			name  string
			first bool // the process ends before the first pass sees it
			end   func(*suspendHoldFixture)
		}{
			{"gc session kill", false, (*suspendHoldFixture).kill},
			{"exit", false, (*suspendHoldFixture).exit},
			{"exit before the first pass", true, (*suspendHoldFixture).exit},
		} {
			t.Run("started by "+by+", ended by "+end.name, func(t *testing.T) {
				f := newSuspendHoldFixture(t, true)
				parked := f.beside("parked", true)
				f.suspend()
				parked.suspend()
				f.drainToDeadline()
				parked.drainToSleep()
				wantParked := parked.marks()
				if wantParked.heldUntil == "" || wantParked.intent != "" {
					t.Fatalf("marks of the suspended session = %+v, want the hold without its intent", wantParked)
				}
				f.resumeAsBefore(by)

				if !end.first {
					if woken := f.pass(); woken != 0 || !f.sp.IsRunning(f.name) {
						t.Fatalf("woken = %d, running = %v: want the resumed session left running", woken, f.sp.IsRunning(f.name))
					}
					f.requireNoMarks("after one pass")
				}
				end.end(f)
				f.requireRecovered()
				f.requireNoMarks("started again,")

				if got := parked.marks(); got != wantParked || f.sp.IsRunning(parked.name) {
					t.Fatalf("the suspended session beside it: running = %v, marks = %+v; want it down with %+v", f.sp.IsRunning(parked.name), got, wantParked)
				}
				if work, err := f.store.Get(parked.workID); err != nil || work.Status != "in_progress" || work.Assignee != parked.sessionID {
					t.Fatalf("ticket of the suspended session = %+v, %v; want it still in progress there", work, err)
				}
			})
		}
	}
}

// TestSessionResumedAfterAnIdleDrainIsRecovered: without a ticket the suspend's
// drain leaves its intent on the row, and so did an attach by the program
// before this change. The sleep since the suspend shows the resume all the same.
func TestSessionResumedAfterAnIdleDrainIsRecovered(t *testing.T) {
	f := newSuspendHoldFixture(t, true)
	setTicket := func(status, assignee string) {
		if err := f.store.Update(f.workID, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
			t.Fatal(err)
		}
	}
	setTicket("open", "")
	f.suspend()
	f.drainToSleep()
	if info := f.sessionInfo(f.sessionID); info.SleepIntent != "user-hold" || info.SleptAt == "" || f.sp.IsRunning(f.name) {
		t.Fatalf("running = %v, intent = %q, slept_at = %q: want the session down with its intent", f.sp.IsRunning(f.name), info.SleepIntent, info.SleptAt)
	}
	f.pass()
	if got := f.marks(); got.intent != "user-hold" || got.heldUntil == "" || f.sp.IsRunning(f.name) {
		t.Fatalf("running = %v, marks = %+v: want the suspended session left down", f.sp.IsRunning(f.name), got)
	}
	f.resumeAsBefore("an attach")
	setTicket("in_progress", f.sessionID)
	if f.pass(); !f.sp.IsRunning(f.name) {
		t.Fatal("the pass stopped the resumed session")
	}
	f.requireNoMarks("after one pass")
	f.exit()
	f.requireRecovered()
}

// TestKillOfASuspendedSessionKeepsTheSuspend: a session is suspended and then
// killed, before its drain begins or during it, and the next passes still see
// the process that the kill has ended. That process is no resume.
func TestKillOfASuspendedSessionKeepsTheSuspend(t *testing.T) {
	for name, passes := range map[string]int{"before the drain": 0, "during the drain": 1} {
		t.Run(name, func(t *testing.T) {
			f := newSuspendHoldFixture(t, true)
			f.suspend()
			for range passes {
				f.pass()
			}
			f.clk.Time = f.clk.Now().Add(time.Second)
			f.killUnseen()
			f.pass()
			if got := f.marks(); got.heldUntil == "" {
				t.Fatalf("marks = %+v: the pass took the killed process for a resumed session", got)
			}
			f.exit()
			f.requireStaysDown()
		})
	}
}

// failingClearStore fails the first write that clears held_until.
type failingClearStore struct {
	beads.Store
	failed bool
}

func (s *failingClearStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if held, ok := kvs["held_until"]; ok && held == "" && !s.failed {
		s.failed = true
		return errors.New("the store is away")
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

// TestFailedEndOfASuspendIsMadeGood: an attach that starts the session and
// cannot write the end of its suspend reports it, and the next pass clears the
// marks.
func TestFailedEndOfASuspendIsMadeGood(t *testing.T) {
	f := newSuspendHoldFixture(t, true)
	f.suspend()
	f.drainToDeadline()
	if err := f.attach(&failingClearStore{Store: f.store}); !errors.Is(err, sessionpkg.ErrStateSync) {
		t.Fatalf("Attach = %v, want ErrStateSync", err)
	}
	if !f.sp.IsRunning(f.name) || f.marks().heldUntil == "" {
		t.Fatalf("running = %v, marks = %+v: want a started session whose hold was not cleared", f.sp.IsRunning(f.name), f.marks())
	}
	f.pass()
	f.requireNoMarks("after one pass")
	f.clk.Time = f.clk.Now().Add(30 * time.Minute)
	f.exit()
	f.requireRecovered()
}

// TestPassLeavesASuspendAtWork: a suspend whose process still runs reads awake,
// held and running, as a resumed session does. A pass must not take the one for
// the other, also when the session was suspended and resumed before.
func TestPassLeavesASuspendAtWork(t *testing.T) {
	resumed := func(f *suspendHoldFixture) {
		f.suspend()
		f.drainToDeadline()
		f.resumeAsBefore("the controller")
	}
	for _, tc := range []struct {
		name   string
		before func(*suspendHoldFixture)
		after  func(*suspendHoldFixture) error
		drains bool
	}{
		{"first suspend", nil, nil, true},
		{"second suspend, over marks of the first", resumed, nil, true},
		{"its intent cleared by the end of a wait", resumed, func(f *suspendHoldFixture) error {
			return clearSessionWaitHold(sessionFrontDoor(f.store), f.sessionID)
		}, false},
		{"under a kill whose command died before it stopped the process", nil, func(f *suspendHoldFixture) error {
			_, err := writeSessionKillFence(f.store, f.sessionID, f.clk.Now())
			f.clk.Time = f.clk.Now().Add(sessionpkg.KillPendingGrace + time.Minute)
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuspendHoldFixture(t, true)
			if tc.before != nil {
				tc.before(f)
			}
			f.suspend()
			if tc.after != nil {
				if err := tc.after(f); err != nil {
					t.Fatal(err)
				}
			}
			want := f.marks()
			for range 2 {
				f.pass()
				if got := f.marks(); !f.sp.IsRunning(f.name) || got != want {
					t.Fatalf("running = %v, marks = %+v; want the process still up and the suspend's %+v", f.sp.IsRunning(f.name), got, want)
				}
				if !tc.drains {
					f.clk.Time = f.clk.Now().Add(time.Minute)
					continue
				}
				if f.dt.get(f.sessionID) == nil {
					t.Fatal("the suspended session does not drain")
				}
				break
			}
			if !tc.drains {
				return
			}
			f.drainToSleep()
			f.requireStaysDown()
		})
	}
}

// TestSuspendDuringThePassSurvives: the pass read a resumed session's old hold,
// and somebody suspended the session again before the pass wrote. The
// controller's cache does not show that write yet.
func TestSuspendDuringThePassSurvives(t *testing.T) {
	for _, state := range []string{"active", "awake"} {
		t.Run(state, func(t *testing.T) {
			f := newSuspendHoldFixture(t, true)
			f.suspend()
			f.drainToDeadline()
			f.resumeAsBefore("the controller")
			if err := f.store.SetMetadata(f.sessionID, "state", state); err != nil {
				t.Fatal(err)
			}
			durable := f.store
			cache := beads.NewCachingStoreForTest(durable, nil)
			if err := cache.Prime(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.store = cache
			rows := f.rows()
			suspendSession(t, durable, f.sessionID, f.clk.Now())
			f.passOver(rows)

			f.store = durable
			if got := f.marks(); got.intent != "user-hold" || got.heldUntil != f.clk.Now().Add(indefiniteHoldDuration).UTC().Format(time.RFC3339) {
				t.Fatalf("marks = %+v: the pass wrote over a suspend it had not seen", got)
			}
			f.drainToSleep()
			f.requireStaysDown()
		})
	}
}

// TestPassKeepsOtherHoldsOfARunningSession: a pass leaves the hold of a
// heartbeat, the marks of a wait, a quarantine and a pin on a running session.
// Where they stand beside the hold of an ended suspend, only that one goes.
func TestPassKeepsOtherHoldsOfARunningSession(t *testing.T) {
	for _, beside := range []bool{false, true} {
		for name, other := range map[string]map[string]string{
			"heartbeat":  {"held_until": "12h"},
			"wait":       {"wait_hold": "true", "sleep_intent": "wait-hold", "sleep_reason": "wait-hold"},
			"quarantine": {"quarantined_until": "2h"},
			"pin":        {"pin_awake": "true"},
		} {
			title := name
			if beside {
				title += " beside an ended suspend"
			}
			t.Run(title, func(t *testing.T) {
				f := newSuspendHoldFixture(t, true)
				if beside {
					f.suspend()
					f.drainToDeadline()
					f.resumeAsBefore("the controller")
				}
				row := map[string]string{"last_woke_at": f.clk.Now().UTC().Format(time.RFC3339)} // a stable session loses its quarantine
				for key, value := range other {
					if d, err := time.ParseDuration(value); err == nil {
						value = f.clk.Now().Add(d).UTC().Format(time.RFC3339)
					}
					row[key] = value
				}
				if err := f.store.SetMetadataBatch(f.sessionID, row); err != nil {
					t.Fatal(err)
				}
				f.pass()
				got, err := f.store.Get(f.sessionID)
				if err != nil {
					t.Fatal(err)
				}
				for key := range other {
					if got.Metadata[key] != row[key] {
						t.Errorf("%s = %q after the pass, want %q", key, got.Metadata[key], row[key])
					}
				}
				if held := got.Metadata["held_until"]; beside && held != row["held_until"] {
					t.Errorf("held_until = %q after the pass, want %q", held, row["held_until"])
				}
			})
		}
	}
}
