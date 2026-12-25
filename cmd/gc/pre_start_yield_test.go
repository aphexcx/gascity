package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// preparingProvider is a runtime whose pre_start yields until the preparation it
// waits for has ended.
type preparingProvider struct {
	*runtime.Fake
	mu        sync.Mutex
	readyAt   map[string]time.Time
	attempts  map[string]int
	startedAt map[string]time.Time
}

func newPreparingProvider(sp *runtime.Fake) *preparingProvider {
	return &preparingProvider{Fake: sp, readyAt: map[string]time.Time{}, attempts: map[string]int{}, startedAt: map[string]time.Time{}}
}

func (p *preparingProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts[name]++
	if time.Now().Before(p.readyAt[name]) {
		return errPendingPreparation
	}
	p.startedAt[name] = time.Now()
	return p.Fake.Start(ctx, name, cfg)
}

func (p *preparingProvider) seen(name string) (attempts int, startedAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts[name], p.startedAt[name]
}

// yieldedStartEnv is a pool lane whose workspace is being prepared, driven the
// way the controller drives it: asynchronous starts on the real clock, which is
// the synctest bubble's.
type yieldedStartEnv struct {
	*poolStartBackoffHarness
	reads    beads.Store // the store as the controller sees it
	provider *preparingProvider
	limiter  *asyncStartLimiter
	tracker  *asyncStartTracker
	stderr   *syncBuffer
	ctx      context.Context
}

func newYieldedStartEnv(ctx context.Context, t *testing.T, preparation time.Duration) (*yieldedStartEnv, beads.Bead) {
	t.Helper()
	h := newPoolStartBackoffHarness(t, nil)
	env := &yieldedStartEnv{
		poolStartBackoffHarness: h,
		reads:                   h.store,
		provider:                newPreparingProvider(h.sp),
		limiter:                 newAsyncStartLimiter(1),
		tracker:                 &asyncStartTracker{},
		stderr:                  newSyncBuffer(),
		ctx:                     ctx,
	}
	env.provider.readyAt["sky"] = time.Now().Add(preparation)
	return env, h.pendingSessionBead()
}

func (e *yieldedStartEnv) pass() {
	e.t.Helper()
	rows := e.rows()
	reapStaleSessionBeads("", e.reads, e.provider, nil, clock.Real{}, e.stderr)
	e.reconcile(rows)
}

func (e *yieldedStartEnv) rows() []beads.Bead {
	e.t.Helper()
	rows, err := loadSessionBeads(e.store)
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

// reconcile runs a pass over rows, which a slow pass read some time before.
func (e *yieldedStartEnv) reconcile(rows []beads.Bead, opts ...startExecutionOption) {
	e.t.Helper()
	reconcileSessionBeads(
		e.ctx, rows, e.desired, configuredSessionNames(e.cfg, "", e.store),
		e.cfg, e.provider, e.reads, nil, nil, nil, newDrainTracker(), map[string]int{"helper": 1}, false, nil, "",
		nil, clock.Real{}, events.Discard, time.Minute, 0, e.stderr, e.stderr,
		append([]startExecutionOption{
			withStartStabilityWaiter(immediateStartStabilityWaiter),
			withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
			withWorkStartFailurePolicy(e.policy),
			withAsyncStartExecution(), withAsyncStartLimiter(e.limiter), withAsyncStartTracker(e.tracker),
		}, opts...)...,
	)
}

func (e *yieldedStartEnv) session(id string) beads.Bead {
	e.t.Helper()
	b, err := e.store.Get(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// TestYieldedStartIsTriedAgainAsSoonAsThePreparationEnds: one pass is enough for
// a start whose pre_start yields. It starts within seconds of the preparation's
// end, under the same session, and nothing is charged to the work.
func TestYieldedStartIsTriedAgainAsSoonAsThePreparationEnds(t *testing.T) {
	for _, preparation := range []time.Duration{time.Second, 10 * time.Second, 40 * time.Second, 4 * time.Minute} {
		t.Run(preparation.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, row := newYieldedStartEnv(t.Context(), t, preparation)
				begin := time.Now()
				env.pass()
				<-time.After(preparation + 20*time.Second)
				synctest.Wait()

				_, startedAt := env.provider.seen("sky")
				if startedAt.IsZero() {
					t.Fatalf("the start was not tried again in its own pass\nlog: %s", env.stderr)
				}
				if late := startedAt.Sub(begin) - preparation; late > 15*time.Second {
					t.Errorf("started %s after the preparation ended, want within 15s", late)
				}
				if got := env.session(row.ID); got.Status == "closed" || got.Metadata["state"] != "active" {
					t.Errorf("session status=%q state=%q, want the same session active\nlog: %s", got.Status, got.Metadata["state"], env.stderr)
				}
				for _, key := range []string{beadmeta.StartFailuresMetadataKey, beadmeta.StartPendingSinceMetadataKey, beadmeta.StartBackoffUntilMetadataKey} {
					if got := env.meta(key); got != "" {
						t.Errorf("%s = %q, want no trace of the yield on the work", key, got)
					}
				}
			})
		})
	}
}

// makeRestart turns the first create row into a restart: a session that ran
// before and holds no create claim.
func (e *yieldedStartEnv) makeRestart(id string) {
	e.t.Helper()
	if err := e.store.SetMetadataBatch(id, map[string]string{
		"pending_create_claim": "", "state": "asleep", "creation_complete_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		"wake_request": "explicit", "session_key": "conversation-1", "started_config_hash": "config-1",
	}); err != nil {
		e.t.Fatal(err)
	}
}

// TestPassesLeaveAWaitingStartAlone: passes that run while a start waits for its
// preparation neither start it a second time nor take it for dead. A slow pass
// judges rows it read long before.
func TestPassesLeaveAWaitingStartAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
		lag     time.Duration // between a pass's read of the rows and its look at them
	}{
		{"first start", false, 0},
		{"restart", true, 0},
		{"first start, slow passes", false, 100 * time.Second},
		{"restart, slow passes", true, 100 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const preparation = 4 * time.Minute
				env, row := newYieldedStartEnv(t.Context(), t, preparation)
				if tc.restart {
					env.makeRestart(row.ID)
				}
				env.pass()
				for elapsed := time.Duration(0); elapsed < preparation; elapsed += 30*time.Second + tc.lag {
					<-time.After(30 * time.Second)
					rows := env.rows()
					<-time.After(tc.lag)
					env.reconcile(rows)
				}
				<-time.After(30 * time.Second)
				synctest.Wait()
				if got := env.session(row.ID); got.Status == "closed" || got.Metadata["state"] != "active" {
					t.Errorf("session status=%q state=%q, want the same session active\nlog: %s", got.Status, got.Metadata["state"], env.stderr)
				}
				if got := strings.Count(env.stderr.String(), string(TraceOutcomeStartEnqueued)); got != 1 {
					t.Errorf("%d starts enqueued, want the one that waited\nlog: %s", got, env.stderr)
				}
				if got := env.sp.CountCalls("Start", "sky"); got != 1 {
					t.Errorf("%d runtimes started, want 1", got)
				}
				if got := env.session(row.ID).Metadata["churn_count"]; got != "" && got != "0" {
					t.Errorf("churn_count = %q, want the wait uncounted", got)
				}
			})
		})
	}
}

// TestHandoffNeedsOnePassWhenItsPreparationYields: the pass that stops a lane for
// its handoff is the only one its fresh session needs, also when the workspace
// is not ready at once.
func TestHandoffNeedsOnePassWhenItsPreparationYields(t *testing.T) {
	for _, named := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			env, session, name := newHandoffScenario(t, named, nil)
			provider := newPreparingProvider(env.sp)
			provider.readyAt[name] = time.Now().Add(30 * time.Second)
			env.provider = provider
			env.startOptions = append(env.startOptions, withAsyncStartExecution(), withAsyncStartTracker(&asyncStartTracker{}))

			env.reconcileHandoff(session)
			<-time.After(time.Minute)
			synctest.Wait()

			got, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !env.sp.IsRunning(name) || got.Metadata["state"] != "active" || got.Metadata["reset_committed_at"] != "" {
				t.Errorf("named=%t: running=%t state=%q reset_committed_at=%q, want a finished handoff after one pass\nstderr: %s",
					named, env.sp.IsRunning(name), got.Metadata["state"], got.Metadata["reset_committed_at"], env.stderr.String())
			}
			if attempts, _ := provider.seen(name); attempts < 2 {
				t.Errorf("named=%t: %d attempts, want the yield and a second try", named, attempts)
			}
		})
	}
}

// TestSlowPassLeavesAStartThatJustEndedAlone: the start ended after the pass had
// read its rows, and its process is gone again. The old rows still show a start
// under way; judging it is for the next pass, which reads what became of it.
func TestSlowPassLeavesAStartThatJustEndedAlone(t *testing.T) {
	for name, restart := range map[string]bool{"first start": false, "restart": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, row := newYieldedStartEnv(t.Context(), t, 10*time.Second)
				if restart {
					env.makeRestart(row.ID)
				}
				env.pass()
				<-time.After(5 * time.Second)
				readAt, rows := time.Now(), env.rows()
				<-time.After(30 * time.Second)
				synctest.Wait()
				if got := env.session(row.ID).Metadata["state"]; got != "active" {
					t.Fatalf("precondition: state = %q, want the start finished", got)
				}
				if err := env.sp.Stop("sky"); err != nil {
					t.Fatal(err)
				}
				<-time.After(100 * time.Second)

				env.reconcile(rows, withRowsReadAt(readAt))

				got := env.session(row.ID)
				if got.Status == "closed" || got.Metadata["state"] != "active" || (got.Metadata["churn_count"] != "" && got.Metadata["churn_count"] != "0") {
					t.Errorf("status=%q state=%q churn_count=%q, want the session left as its start wrote it", got.Status, got.Metadata["state"], got.Metadata["churn_count"])
				}
				if starts := env.sp.CountCalls("Start", "sky"); starts != 1 {
					t.Errorf("%d runtimes started, want none by the slow pass", starts)
				}
			})
		})
	}
}

// TestResetDuringAWaitingStartDoesNotStartTwice: a pass carries out a reset that
// arrives while a start waits. The first start hands the session back; only then
// does a pass start it again.
func TestResetDuringAWaitingStartDoesNotStartTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, row := newYieldedStartEnv(t.Context(), t, 4*time.Minute)
		env.makeRestart(row.ID)
		env.pass()
		<-time.After(2 * time.Minute)
		if err := env.store.SetMetadata(row.ID, "restart_requested", "true"); err != nil {
			t.Fatal(err)
		}
		env.pass()
		env.pass()
		if got := strings.Count(env.stderr.String(), string(TraceOutcomeStartEnqueued)); got != 1 {
			t.Errorf("%d starts enqueued while the first one waits, want 1\nlog: %s", got, env.stderr)
		}
		<-time.After(20 * time.Second)
		env.pass()
		<-time.After(3 * time.Minute)
		synctest.Wait()
		if got := env.session(row.ID); got.Metadata["state"] != "active" || env.sp.CountCalls("Start", "sky") != 1 {
			t.Errorf("status=%q state=%q runtimes started=%d, want the reset session started once\nlog: %s",
				got.Status, got.Metadata["state"], env.sp.CountCalls("Start", "sky"), env.stderr)
		}
	})
}

// TestFinishedStartKeepsItsOwnLease: the row already shows what the start
// wrote. A process that ran for ten minutes and ended is no rapid crash, though
// its start ended after the pass began to read.
func TestFinishedStartKeepsItsOwnLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, row := newYieldedStartEnv(t.Context(), t, 0)
		env.makeRestart(row.ID)
		readAt := time.Now()
		if err := env.store.SetMetadataBatch(row.ID, map[string]string{
			"state": "active", "wake_request": "", "last_woke_at": readAt.UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
		env.tracker.holdStart(row.ID)()
		rows := env.rows()
		<-time.After(10 * time.Minute)
		env.reconcile(rows, withRowsReadAt(readAt))
		if got := env.session(row.ID).Metadata["wake_attempts"]; got != "" && got != "0" {
			t.Errorf("wake_attempts = %q, want a long run not counted as a crash", got)
		}
	})
}

// panicStore panics when it is asked to write one bead.
type panicStore struct {
	beads.Store
	id string
}

func (s *panicStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if id == s.id {
		panic("store fault")
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

// TestPanicWhilePreparingLeavesNoStartHeld: the first candidate of a batch was
// prepared but never ran, because preparing the second one panicked.
func TestPanicWhilePreparingLeavesNoStartHeld(t *testing.T) {
	mem := beads.NewMemStore()
	desired := make(map[string]TemplateParams)
	var candidates []startCandidate
	for _, name := range []string{"first", "second"} {
		b, err := mem.Create(beads.Bead{
			Title: name, Type: sessionBeadType, Labels: []string{sessionBeadLabel},
			Metadata: map[string]string{"session_name": name, "template": name, "generation": "1", "instance_token": "token-" + name, "state": "asleep"},
		})
		if err != nil {
			t.Fatal(err)
		}
		tp := TemplateParams{Command: "true", SessionName: name, TemplateName: name}
		desired[name] = tp
		candidates = append(candidates, startCandidate{info: sessiontest.SeedBead(t, b), tp: tp})
	}
	cfg := &config.City{Agents: []config.Agent{{Name: "first"}, {Name: "second"}}}
	tracker := &asyncStartTracker{}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("precondition: preparing the second candidate did not panic")
			}
		}()
		executePlannedStarts(context.Background(), candidates, cfg, desired, runtime.NewFake(), &panicStore{Store: mem, id: candidates[1].info.ID}, "test-city",
			clock.Real{}, events.Discard, 0, io.Discard, io.Discard, withAsyncStartExecution(), withAsyncStartTracker(tracker))
	}()
	if tracker.startActiveSince(candidates[0].info.ID, time.Time{}) {
		t.Error("a session whose start never ran counts as being started")
	}
}

// TestStartTrackerHolds covers what a pass asks of the tracker.
func TestStartTrackerHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := &asyncStartTracker{}
		early := time.Now()
		end := tracker.holdStart("a")
		<-time.After(time.Second)
		if !tracker.startActiveSince("a", time.Now()) || tracker.startActiveSince("b", early) {
			t.Error("want the running start active and no other")
		}
		end()
		<-time.After(time.Second)
		late := time.Now()
		endSecond := tracker.holdStart("a")
		end() // a second call of the first hold must not end the second one
		if !tracker.startActiveSince("a", late) {
			t.Error("the second start is no longer held")
		}
		endSecond()
		if !tracker.startActiveSince("a", late) || tracker.startActiveSince("a", late.Add(time.Minute)) || tracker.startActiveSince("a", time.Time{}) {
			t.Error("an ended start counts only for rows read before it ended")
		}
		tracker.forgetStartsBefore(late)
		if !tracker.startActiveSince("a", late) {
			t.Error("forgot a start that ended after the rows were read")
		}
		tracker.forgetStartsBefore(late.Add(time.Minute))
		if tracker.startActiveSince("a", early) {
			t.Error("kept a start older than the rows")
		}
	})
}

// flakyStore fails reads of one bead while broken is set.
type flakyStore struct {
	beads.Store
	id     string
	broken atomic.Bool
}

func (s *flakyStore) Get(id string) (beads.Bead, error) {
	if id == s.id && s.broken.Load() {
		return beads.Bead{}, errors.New("store does not answer")
	}
	return s.Store.Get(id)
}

// TestWaitingStartSurvivesAStoreHiccup: one failed renewal does not end the wait.
func TestWaitingStartSurvivesAStoreHiccup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, row := newYieldedStartEnv(t.Context(), t, time.Minute)
		store := &flakyStore{Store: env.store, id: row.ID}
		env.reads = store
		env.pass()
		<-time.After(10 * time.Second)
		store.broken.Store(true)
		<-time.After(20 * time.Second)
		store.broken.Store(false)
		<-time.After(time.Minute)
		synctest.Wait()
		if got := env.session(row.ID); got.Metadata["state"] != "active" || !env.sp.IsRunning("sky") {
			t.Errorf("session status=%q state=%q, want it started\nlog: %s", got.Status, got.Metadata["state"], env.stderr)
		}
	})
}

// TestWaitingStartGivesUpItsPlace: while a start waits for its preparation, the
// only start place is free for another session.
func TestWaitingStartGivesUpItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, _ := newYieldedStartEnv(t.Context(), t, 30*time.Second)
		env.pass()
		<-time.After(time.Second) // inside the first pause
		release, reserved, outcome := reserveAsyncStartSlot(t.Context(), env.limiter)
		if !reserved {
			t.Fatalf("the waiting start holds the only start place: %s", outcome)
		}
		// Held past the end of the preparation: the start must wait for a place.
		<-time.After(40 * time.Second)
		synctest.Wait()
		if attempts, _ := env.provider.seen("sky"); attempts != 1 {
			t.Errorf("%d attempts while another start held the only place, want 1", attempts)
		}
		release()
		<-time.After(20 * time.Second)
		synctest.Wait()
		if !env.sp.IsRunning("sky") {
			t.Errorf("the start did not go on once a place was free\nlog: %s", env.stderr)
		}
		if _, reserved, outcome := reserveAsyncStartSlot(t.Context(), env.limiter); !reserved {
			t.Errorf("the finished start still holds a place: %s", outcome)
		}
	})
}

// TestYieldedStartFallsBackToThePasses: a preparation that outlasts the start's
// own waiting goes back to the passes, still without a charge.
func TestYieldedStartFallsBackToThePasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, row := newYieldedStartEnv(t.Context(), t, time.Hour)
		env.pass()
		<-time.After(10 * time.Minute)
		synctest.Wait()
		attempts, startedAt := env.provider.seen("sky")
		if !startedAt.IsZero() || attempts < 2 || attempts > 40 {
			t.Errorf("attempts = %d, started at %v, want a bounded number of tries", attempts, startedAt)
		}
		if !env.tracker.wait(time.Second) {
			t.Error("the start is still waiting after ten minutes")
		}
		if got := env.meta(beadmeta.StartFailuresMetadataKey); got != "" {
			t.Errorf("gc.start_failures = %q, want the yield uncounted", got)
		}
		if env.meta(beadmeta.StartPendingSinceMetadataKey) == "" {
			t.Error("gc.start_pending_since is empty, want the preparation handed to the passes")
		}
		if got := env.session(row.ID); got.Status != "closed" {
			t.Errorf("session status = %q, want the pending create rolled back as before", got.Status)
		}
	})
}

// TestYieldedStartStopsWhenItIsNoLongerWanted: a waiting start ends when its
// session is closed or its controller stops.
func TestYieldedStartStopsWhenItIsNoLongerWanted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		handedBack bool // the session lives on and a pass starts it again
		end        func(env *yieldedStartEnv, sessionID string, cancel context.CancelFunc) error
	}{
		{"session closed", false, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error { return env.store.Close(id) }},
		{"another command", false, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, "command", "another")
		}},
		{"another incarnation took over", false, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, "instance_token", "another")
		}},
		{"reset asked for", true, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, "restart_requested", "true")
		}},
		{"another reset committed", true, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, "reset_committed_at", time.Now().UTC().Format(time.RFC3339))
		}},
		{"another ticket bound", true, func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, beadmeta.TriggerBeadIDMetadataKey, "another")
		}},
		{"controller stopped", false, func(_ *yieldedStartEnv, _ string, cancel context.CancelFunc) error { cancel(); return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				env, row := newYieldedStartEnv(ctx, t, time.Minute)
				env.pass()
				<-time.After(5 * time.Second)
				synctest.Wait()
				before, _ := env.provider.seen("sky")
				if err := tc.end(env, row.ID, cancel); err != nil {
					t.Fatal(err)
				}
				<-time.After(2 * time.Minute)
				synctest.Wait()
				if after, _ := env.provider.seen("sky"); after != before {
					t.Errorf("%d more attempts after the start was no longer wanted", after-before)
				}
				if !env.tracker.wait(time.Second) {
					t.Error("the start is still waiting")
				}
				if got := env.session(row.ID).Metadata["state"]; got == "failed-create" && tc.handedBack {
					t.Errorf("state = %q, want the session handed back to the passes", got)
				}
			})
		})
	}
}
