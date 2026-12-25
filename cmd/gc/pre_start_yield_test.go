package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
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
	rows, err := loadSessionBeads(e.store)
	if err != nil {
		e.t.Fatal(err)
	}
	reapStaleSessionBeads("", e.store, e.provider, nil, clock.Real{}, e.stderr)
	reconcileSessionBeads(
		e.ctx, rows, e.desired, configuredSessionNames(e.cfg, "", e.store),
		e.cfg, e.provider, e.store, nil, nil, nil, newDrainTracker(), map[string]int{"helper": 1}, false, nil, "",
		nil, clock.Real{}, events.Discard, time.Minute, 0, e.stderr, e.stderr,
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
		withWorkStartFailurePolicy(e.policy),
		withAsyncStartExecution(), withAsyncStartLimiter(e.limiter), withAsyncStartTracker(e.tracker),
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

// TestPassesLeaveAWaitingStartAlone: passes that run while a start waits for its
// preparation neither start it a second time nor take it for dead.
func TestPassesLeaveAWaitingStartAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim string // pending_create_claim: a first create holds it, a restart does not
	}{{"first start", "true"}, {"restart", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const preparation = 4 * time.Minute
				env, row := newYieldedStartEnv(t.Context(), t, preparation)
				if tc.claim == "" {
					if err := env.store.SetMetadataBatch(row.ID, map[string]string{
						"pending_create_claim": "", "state": "asleep", "creation_complete_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
						"wake_request": "explicit",
					}); err != nil {
						t.Fatal(err)
					}
				}
				for elapsed := time.Duration(0); elapsed < preparation+30*time.Second; elapsed += 30 * time.Second {
					env.pass()
					<-time.After(30 * time.Second)
				}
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
			})
		})
	}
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
		name string
		end  func(env *yieldedStartEnv, sessionID string, cancel context.CancelFunc) error
	}{
		{"session closed", func(env *yieldedStartEnv, id string, _ context.CancelFunc) error { return env.store.Close(id) }},
		{"another incarnation took over", func(env *yieldedStartEnv, id string, _ context.CancelFunc) error {
			return env.store.SetMetadata(id, "instance_token", "another")
		}},
		{"controller stopped", func(_ *yieldedStartEnv, _ string, cancel context.CancelFunc) error { cancel(); return nil }},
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
			})
		})
	}
}
