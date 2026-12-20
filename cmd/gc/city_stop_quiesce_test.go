package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/storeref"
)

// A stopped city must let go of its store. The supervisor's stop of one city
// (stopManagedCity) cancels the city's context, waits for run() to return, and
// only then stops the city's bead provider; `gc stop CITY` returns once that
// has happened. Anything of the city's still reading after that point finds
// the managed Dolt server gone, and the recovery-enabled store runner answers
// a failed read by starting the server again.

// stopSweepWait bounds every wait in these tests that should end at once.
const stopSweepWait = 5 * time.Second

// stopSweepHeld is how long a stop test holds the sweep's store read while it
// watches for run() returning. The retention lane's stop test uses the same
// window (assertBindingClosesAfterTheDelete).
const stopSweepHeld = 300 * time.Millisecond

// stopSweepStore is the city store a stop test watches. It counts the
// completions sweep's per-root step reads and its convergence-stamp writes,
// and it can hold the first step read in flight.
type stopSweepStore struct {
	beads.Store

	hold        chan struct{}
	entered     chan struct{}
	enteredOnce sync.Once
	reads       chan struct{}

	stepReads   atomic.Int32
	stampWrites atomic.Int32
}

func newStopSweepStore(backing beads.Store, roots int) *stopSweepStore {
	return &stopSweepStore{
		Store:   backing,
		entered: make(chan struct{}),
		reads:   make(chan struct{}, 4*roots),
	}
}

// holdFirstStepRead makes the sweep's first per-root step read block until
// the returned channel is closed.
func (s *stopSweepStore) holdFirstStepRead() chan struct{} {
	s.hold = make(chan struct{})
	return s.hold
}

// ListByMetadata counts the reads that name a workflow root: the completions
// sweep's per-root step listing (executionevent.currentStepRows).
func (s *stopSweepStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if _, perRoot := filters[beadmeta.RootBeadIDMetadataKey]; perRoot {
		n := s.stepReads.Add(1)
		select {
		case s.reads <- struct{}{}:
		default:
		}
		if n == 1 && s.hold != nil {
			s.enteredOnce.Do(func() { close(s.entered) })
			<-s.hold
		}
	}
	return s.Store.ListByMetadata(filters, limit, opts...)
}

// SetMetadata counts the sweep's convergence-stamp writes.
func (s *stopSweepStore) SetMetadata(id, key, value string) error {
	if key == beadmeta.CompletionFactsConvergedMetadataKey {
		s.stampWrites.Add(1)
	}
	return s.Store.SetMetadata(id, key, value)
}

// awaitStepReads waits, up to bound, until the sweep has read want roots'
// steps, and returns how many it had read.
func (s *stopSweepStore) awaitStepReads(want int32, bound time.Duration) int32 {
	deadline := time.After(bound)
	for s.stepReads.Load() < want {
		select {
		case <-s.reads:
		case <-deadline:
			return s.stepReads.Load()
		}
	}
	return s.stepReads.Load()
}

// seedStopSweepCorpus builds roots closed graph.v2 workflow roots, each with
// one closed step, and a journal that already holds every step's completion
// fact. A sweep over it reads each root's steps and, finding nothing to emit,
// stamps the root converged: one read and one write per root.
func seedStopSweepCorpus(t *testing.T, roots int) (beads.Store, *events.Fake) {
	t.Helper()
	backing := beads.NewMemStore()
	for i := 1; i <= roots; i++ {
		root, err := backing.Create(beads.Bead{
			ID: fmt.Sprintf("gcg-stop-root-%02d", i),
			Metadata: map[string]string{
				beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
				beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
			},
		})
		if err != nil {
			t.Fatalf("create root %d: %v", i, err)
		}
		step, err := backing.Create(beads.Bead{
			ID: fmt.Sprintf("gcg-stop-step-%02d", i),
			Metadata: map[string]string{
				beadmeta.RootBeadIDMetadataKey: root.ID,
				beadmeta.StepIDMetadataKey:     "build",
				beadmeta.SessionIDMetadataKey:  "gcs-session",
			},
		})
		if err != nil {
			t.Fatalf("create step %d: %v", i, err)
		}
		if err := backing.Close(step.ID); err != nil {
			t.Fatalf("close step %d: %v", i, err)
		}
		if err := backing.Close(root.ID); err != nil {
			t.Fatalf("close root %d: %v", i, err)
		}
	}
	journal := events.NewFake()
	if emitted := executionevent.ReconcileCompletedStores(journal, []beads.GraphStore{{Store: backing}}, "seed"); emitted != roots {
		t.Fatalf("seeded %d completion facts, want %d", emitted, roots)
	}
	return backing, journal
}

// newStopSweepCity builds a runtime run() can drive, as
// newRetentionLaneCity does, with store as the controller's city store and
// journal as its event provider. The completions lane polls every millisecond,
// so its startup sweep begins as soon as run() arms the delta lanes.
func newStopSweepCity(t *testing.T, store beads.Store, journal events.Provider) *CityRuntime {
	t.Helper()
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeConfig(t, tomlPath, "fake")
	cfg, err := config.Load(osFS{}, tomlPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	sp := runtime.NewFake()
	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath: cityPath,
		CityName: "test-city",
		TomlPath: tomlPath,
		Cfg:      cfg,
		SP:       sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops:   newDrainOps(sp),
		Rec:    events.Discard,
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	cr.od = &recordingOrderDispatcher{}
	cs := newControllerState(context.Background(), cfg, sp, journal, "test-city", cityPath)
	cs.cityBeadStore = store
	cs.eventProv = journal
	cr.setControllerState(cs)
	cr.orderTrackingRetention.fsPressure = retentionLaneNoFSPressure
	cr.completionsLaneOf().poll = time.Millisecond
	return cr
}

// TestCityStopJoinsTheCompletionsSweep drives run() as the supervisor's city
// goroutine does and stops it while the completions sweep is in the middle of
// a chunk, holding one root's step read.
//
// run() returning is what closes the supervisor's mc.done, after which
// stopManagedCity stops the city's bead provider and `gc stop CITY` returns.
// So run() must not return while the sweep still holds a read of the city's
// store, and the sweep must not read or write the store again once the read
// in flight returns: the chunk stops between roots instead of walking the
// rest of its 64 roots, which on a remote store took minutes.
func TestCityStopJoinsTheCompletionsSweep(t *testing.T) {
	const roots = 8
	backing, journal := seedStopSweepCorpus(t, roots)
	store := newStopSweepStore(backing, roots)
	cr := newStopSweepCity(t, store, journal)
	gate := store.holdFirstStepRead()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ran := make(chan struct{})
	go func() {
		defer close(ran)
		cr.run(ctx)
	}()
	waitFor(t, store.entered, stopSweepWait, "the completions sweep holding its first root's step read")

	// The supervisor's stop: cancel the city's context and wait for run().
	cancel()
	select {
	case <-ran:
		close(gate)
		reads := store.awaitStepReads(roots, stopSweepWait)
		t.Fatalf("run() returned while the completions sweep still held a read of the city's store, so the supervisor's "+
			"mc.done closed and gc stop would return rc 0 with the sweep alive; once the read was released the sweep "+
			"read %d of %d roots' steps and wrote %d convergence stamps after the stop had returned",
			reads, roots, store.stampWrites.Load())
	case <-time.After(stopSweepHeld):
	}
	close(gate)
	waitFor(t, ran, stopSweepWait, "run() returning once the sweep's read was released")

	if got := store.stepReads.Load(); got != 1 {
		t.Fatalf("the sweep read %d roots' steps, want 1 (the read in flight at the stop): the chunk walked on past a canceled context", got)
	}
	if got := store.stampWrites.Load(); got > 1 {
		t.Fatalf("the sweep wrote %d convergence stamps, want at most 1 (the root in flight at the stop)", got)
	}
}

// writeStopLatchProviderFakes writes a managed bd provider script, as
// writeBreakerAwarePreflightFakes does, whose health always fails and whose
// stop, start and recover succeed. Every op it is called with is appended to
// the returned file.
func writeStopLatchProviderFakes(t *testing.T, cityPath string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads", "dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "issue_prefix: gc\ngc.endpoint_origin: managed_city\ngc.endpoint_status: verified\n"
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	opsFile := filepath.Join(t.TempDir(), "provider-ops.log")
	script := gcBeadsBdScriptPath(cityPath)
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$1" >> %q
case "$1" in
  health)
    printf '%%s\n' unhealthy >&2
    exit 1
    ;;
  stop|start|recover)
    exit 0
    ;;
  *)
    exit 2
    ;;
esac
`, opsFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return opsFile
}

// TestStoppedCityHealthDoesNotRecoverManagedDolt is the provider half of the
// stop: once the city's bead provider has been shut down, a reader that
// outlived the stop and resolves the managed target through the health path
// finds the server down. The health path must refuse to recover it; the 30s
// recover cooldown is a pacing rule, not a stop.
func TestStoppedCityHealthDoesNotRecoverManagedDolt(t *testing.T) {
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	opsFile := writeStopLatchProviderFakes(t, cityPath)
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	healthErr := healthBeadsProvider(cityPath)

	ops := readProviderOps(t, opsFile)
	if _, recovers := countOps(ops, "stop", "recover"); recovers != 0 {
		t.Fatalf("provider ops = %v: the health check after the city's stop recovered its managed Dolt server (health err: %v)", ops, healthErr)
	}
	if healthErr == nil {
		t.Fatal("healthBeadsProvider() = nil for a stopped city whose server is down, want an error naming the stop")
	}
}

// TestStoppedCityBdRetryDoesNotRecoverManagedDolt is the same stop seen from
// the store's command runner: a bd read that fails with a transport error the
// runner would answer with managed-Dolt recovery and a retry.
func TestStoppedCityBdRetryDoesNotRecoverManagedDolt(t *testing.T) {
	t.Setenv("GC_BEADS", "bd")
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	writeStopLatchProviderFakes(t, cityPath)
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})

	origRunner := beadsExecCommandRunnerWithEnv
	origRecover := recoverManagedBDCommand
	origSleep := bdCommandRetrySleep
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv = origRunner
		recoverManagedBDCommand = origRecover
		bdCommandRetrySleep = origSleep
	})
	var attempts, recoverCalls int
	beadsExecCommandRunnerWithEnv = func(_ map[string]string) beads.CommandRunner {
		return func(_ string, _ string, _ ...string) ([]byte, error) {
			attempts++
			return nil, fmt.Errorf("dial tcp 127.0.0.1:3307: connect: connection refused")
		}
	}
	recoverManagedBDCommand = func(_ string) error {
		recoverCalls++
		return nil
	}
	bdCommandRetrySleep = func(time.Duration) {}

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	runner := bdCommandRunnerWithManagedRetry(cityPath, func(_ string) map[string]string {
		return map[string]string{"GC_DOLT_PORT": "3307"}
	})
	if _, err := runner(cityPath, "bd", "list", "--json"); err == nil {
		t.Fatal("runner error = nil, want the connection failure of a stopped city's store")
	}
	if recoverCalls != 0 {
		t.Fatalf("recoverCalls = %d after the city's stop, want 0: the runner restarted the stopped city's managed Dolt server", recoverCalls)
	}
	if attempts != 1 {
		t.Fatalf("bd attempts = %d after the city's stop, want 1: a stopped city's store is not retried", attempts)
	}
}

// TestCityForcedShutdownJoinsTheCompletionsSweep is the stop that does not wait
// for run(): stopManagedCity's forced path calls shutdown() while run() is still
// busy. shutdown() must not close the city's storage binding while the sweep
// holds a read of the city's store, and the sweep must not read again after the
// read in flight returns.
func TestCityForcedShutdownJoinsTheCompletionsSweep(t *testing.T) {
	const roots = 4
	backing, journal := seedStopSweepCorpus(t, roots)
	store := newStopSweepStore(backing, roots)
	cr := newStopSweepCity(t, store, journal)
	closed := make(chan struct{})
	cr.storageRoutes = &storageRoutes{closers: []io.Closer{closeSignal(closed)}}
	gate := store.holdFirstStepRead()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cr.startTickDeltaLanes(ctx, journal)
	waitFor(t, store.entered, stopSweepWait, "the completions sweep holding its first root's step read")

	forced := &atomic.Bool{}
	forced.Store(true)
	cr.forceStopShutdown = forced
	shutDown := make(chan struct{})
	go func() {
		defer close(shutDown)
		cr.shutdown()
	}()
	select {
	case <-closed:
		close(gate)
		t.Fatal("shutdown() closed the city's storage binding while the completions sweep still held a read of the city's store")
	case <-time.After(stopSweepHeld):
	}
	close(gate)
	waitFor(t, shutDown, stopSweepWait, "shutdown() returning once the sweep's read was released")
	waitFor(t, closed, stopSweepWait, "the storage binding's close")
	if got := store.stepReads.Load(); got != 1 {
		t.Fatalf("the sweep read %d roots' steps, want 1: it walked on after the forced shutdown canceled it", got)
	}
}

// closeSignal is a storage-binding closer that closes its channel.
type closeSignal chan struct{}

func (c closeSignal) Close() error {
	close(c)
	return nil
}

// sessionStopWitness is the city's runtime provider, watched for shutdown()'s
// session stop: shutdown() drains the order dispatchers and then lists the
// sessions it stops, so the first ListRunning after the drain is that stop.
type sessionStopWitness struct {
	runtime.Provider

	drained atomic.Bool
	reached chan struct{}
	once    sync.Once
}

func (w *sessionStopWitness) ListRunning(prefix string) ([]string, error) {
	if w.drained.Load() {
		w.once.Do(func() { close(w.reached) })
	}
	return w.Provider.ListRunning(prefix)
}

// TestCityStopStopsSessionsWhileALaneReadIsInFlight is the stop's other half:
// run() must not hold shutdown()'s session stop behind a lane's store call.
// The supervisor waits the city's shutdown budget for run() (five seconds when
// unset) and then forces the stop, and a forced stop kills the sessions
// without their interrupt, while one completions pass can read the journal for
// over a minute on a large city. So with the sweep's read held, the session
// stop is reached at once, and run() still returns only after the read is
// released and the lanes' loops have returned: shutdown() waits for them
// before it closes the storage binding.
func TestCityStopStopsSessionsWhileALaneReadIsInFlight(t *testing.T) {
	const roots = 4
	backing, journal := seedStopSweepCorpus(t, roots)
	store := newStopSweepStore(backing, roots)
	cr := newStopSweepCity(t, store, journal)
	witness := &sessionStopWitness{Provider: cr.sp, reached: make(chan struct{})}
	cr.sp = witness
	cr.od = &recordingOrderDispatcher{onDrain: func() { witness.drained.Store(true) }}
	closed := make(chan struct{})
	cr.storageRoutes = &storageRoutes{closers: []io.Closer{closeSignal(closed)}}
	gate := store.holdFirstStepRead()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ran := make(chan struct{})
	go func() {
		defer close(ran)
		cr.run(ctx)
	}()
	waitFor(t, store.entered, stopSweepWait, "the completions sweep holding its first root's step read")

	cancel()
	select {
	case <-witness.reached:
	case <-ran:
		close(gate)
		t.Fatal("run() returned while the completions sweep still held a read of the city's store")
	case <-time.After(stopSweepWait):
		close(gate)
		waitFor(t, ran, stopSweepWait, "run() returning once the sweep's read was released")
		t.Fatalf("shutdown()'s session stop was not reached within %s of the stop while the completions sweep held a read "+
			"of the city's store: run() waited for the lanes before its deferred shutdown(), so a supervisor past the "+
			"city's shutdown budget forces the stop and kills the sessions without their interrupt", stopSweepWait)
	}
	select {
	case <-ran:
		close(gate)
		t.Fatal("run() returned while the completions sweep still held a read of the city's store")
	case <-closed:
		close(gate)
		t.Fatal("shutdown() closed the city's storage binding while the completions sweep still held a read of the city's store")
	case <-time.After(stopSweepHeld):
	}
	close(gate)
	waitFor(t, ran, stopSweepWait, "run() returning once the sweep's read was released")
	select {
	case <-closed:
	default:
		t.Fatal("run() returned before shutdown() had waited for the lanes' loops and closed the storage binding")
	}
	if got := store.stepReads.Load(); got != 1 {
		t.Fatalf("the sweep read %d roots' steps, want 1 (the read in flight at the stop)", got)
	}
}

// TestStoppedLanesNeverStart covers the order a forced stop can take:
// shutdown() runs before run() reaches the delta lanes, which then never start.
func TestStoppedLanesNeverStart(t *testing.T) {
	var lanes tickDeltaLanesRun
	if done := lanes.cancelLanes(); done != nil {
		t.Fatal("lanes never started returned a wait channel")
	}
	if _, ok := lanes.begin(context.Background()); ok {
		t.Fatal("lanes stopped before their start were started")
	}
	ran := false
	lanes.goLoop(func() { ran = true })
	if ran {
		t.Fatal("a loop handed to stopped lanes ran")
	}
}

// cancelOnListStore cancels a stop context on its first List, standing in for
// a city stop that lands while a backstop pass reads its first work leg.
type cancelOnListStore struct {
	*countingRouteStore
	stop func()
}

func (s *cancelOnListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.stop()
	return s.countingRouteStore.List(q)
}

// TestBackstopPassesReadNoLegAfterTheStop pins the bound on the stop's wait
// for the two plan-walking backstops: once canceled, a pass finishes the work
// leg it is reading and reads no other, and it reports itself partial so the
// lane keeps the unread legs owed instead of counting them converged.
func TestBackstopPassesReadNoLegAfterTheStop(t *testing.T) {
	newPlan := func(t *testing.T, stop func()) (storeref.ResolvedPlan, []*countingRouteStore, beads.Store) {
		t.Helper()
		var once sync.Once
		stopOnce := func() { once.Do(stop) }
		work := &countingRouteStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{unroutedWorkBead("CW-1"), detachedOrphanWorkBead("CD-1")}, nil)}
		rig := &countingRouteStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{unroutedWorkBead("RW-1"), detachedOrphanWorkBead("RD-1")}, nil)}
		binding := &countingRouteStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{unroutedWorkBead("GB-1"), detachedOrphanWorkBead("GD-1")}, nil)}
		topo := assembleResidencyTopology(
			&config.City{Rigs: []config.Rig{{Name: "gascity", Path: "rigs/gascity"}}},
			&cancelOnListStore{countingRouteStore: work, stop: stopOnce},
			map[string]beads.Store{"gascity": &cancelOnListStore{countingRouteStore: rig, stop: stopOnce}},
			[]storeref.ClassBinding{{
				Classes: []coordclass.Class{coordclass.ClassGraph},
				Leg: storeref.Leg{
					Ref:   storeref.ClassRef([]coordclass.Class{coordclass.ClassGraph}),
					Store: &cancelOnListStore{countingRouteStore: binding, stop: stopOnce},
				},
			}},
			nil,
		)
		plan, err := storeref.Plan(storeref.RoutedWork{}, topo)
		if err != nil {
			t.Fatalf("Plan(RoutedWork): %v", err)
		}
		sessions := beads.NewMemStoreFrom(0, []beads.Bead{detachedOrphanSessionBead()}, nil)
		return plan, []*countingRouteStore{work, rig, binding}, sessions
	}
	legsRead := func(stores []*countingRouteStore) int {
		n := 0
		for _, s := range stores {
			if s.reads() > 0 || s.writes > 0 {
				n++
			}
		}
		return n
	}

	t.Run("route recovery", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		plan, stores, _ := newPlan(t, cancel)
		report := newRouteRecoveryLane().backstopPass(ctx, plan, backstopReasonCadence)
		if got := legsRead(stores); got != 1 {
			t.Fatalf("the pass touched %d work legs after the stop landed in the first, want 1", got)
		}
		if !report.partial {
			t.Fatal("a pass the stop cut short reported partial=false: the legs it never read would count as converged")
		}
	})
	t.Run("detached orphans", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		plan, stores, sessions := newPlan(t, cancel)
		report := newDetachedOrphanLane().backstopPass(ctx, plan, sessions, backstopReasonCadence)
		if got := legsRead(stores); got != 1 {
			t.Fatalf("the pass touched %d work legs after the stop landed in the first, want 1", got)
		}
		if !report.partial {
			t.Fatal("a pass the stop cut short reported partial=false: the legs it never read would count as converged")
		}
	})
	t.Run("control: an uncanceled pass reads every leg", func(t *testing.T) {
		plan, stores, _ := newPlan(t, func() {})
		if report := newRouteRecoveryLane().backstopPass(context.Background(), plan, backstopReasonCadence); report.partial {
			t.Fatalf("an uncanceled pass reported partial (err=%v)", report.err)
		}
		if got := legsRead(stores); got != len(stores) {
			t.Fatalf("an uncanceled pass touched %d of %d work legs", got, len(stores))
		}
	})
}

// TestCityRecoveryWhileRunningAndAfterARestart is what the stop latch leaves
// alone. A running city whose managed Dolt server died still recovers it, on
// both recovery paths; a stopped city refuses; and the same city, started
// again, recovers again: startBeadsLifecycle, the start of every city start,
// lifts the latch before anything else it does.
func TestCityRecoveryWhileRunningAndAfterARestart(t *testing.T) {
	prevNow, prevCD := providerRecoverNow, providerRecoverCooldown
	providerRecoverCooldown = func() time.Duration { return 0 }
	t.Cleanup(func() { providerRecoverNow, providerRecoverCooldown = prevNow, prevCD })

	t.Run("health path", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		opsFile := writeStopLatchProviderFakes(t, cityPath)
		cityKey := normalizePathForCompare(cityPath)
		t.Cleanup(func() {
			lastBeadsProviderRecover.Delete(cityKey)
			clearBeadsProviderStopped(cityPath)
		})
		recovers := func() int {
			_, r := countOps(readProviderOps(t, opsFile), "health", "recover")
			return r
		}

		_ = healthBeadsProvider(cityPath)
		if got := recovers(); got != 1 {
			t.Fatalf("a running city's failed health ran %d recover(s), want 1: provider ops %v", got, readProviderOps(t, opsFile))
		}
		if err := shutdownBeadsProvider(cityPath); err != nil {
			t.Fatalf("shutdownBeadsProvider: %v", err)
		}
		if err := healthBeadsProvider(cityPath); !errors.Is(err, errBeadsProviderStopped) {
			t.Fatalf("healthBeadsProvider() after the stop = %v, want errBeadsProviderStopped", err)
		}
		if got := recovers(); got != 1 {
			t.Fatalf("the stopped city ran %d recover(s) in all, want still 1", got)
		}
		// The start's own outcome is not this test's subject: the fake provider
		// publishes no runtime state, so the start may fail after its first step.
		cfg := &config.City{Workspace: config.Workspace{Name: "demo"}}
		_ = startBeadsLifecycle(cityPath, "demo", cfg, io.Discard)
		if beadsProviderStopped(cityPath) {
			t.Fatal("startBeadsLifecycle left the city's stop latch set")
		}
		_ = healthBeadsProvider(cityPath)
		if got := recovers(); got != 2 {
			t.Fatalf("the restarted city's failed health brought recoveries to %d, want 2: provider ops %v", got, readProviderOps(t, opsFile))
		}
	})

	t.Run("bd retry path", func(t *testing.T) {
		t.Setenv("GC_BEADS", "bd")
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		writeStopLatchProviderFakes(t, cityPath)
		cityKey := normalizePathForCompare(cityPath)
		t.Cleanup(func() {
			lastBeadsProviderRecover.Delete(cityKey)
			clearBeadsProviderStopped(cityPath)
		})
		origRunner := beadsExecCommandRunnerWithEnv
		origRecover := recoverManagedBDCommand
		origSleep := bdCommandRetrySleep
		t.Cleanup(func() {
			beadsExecCommandRunnerWithEnv = origRunner
			recoverManagedBDCommand = origRecover
			bdCommandRetrySleep = origSleep
		})
		var attempts, recoverCalls int
		beadsExecCommandRunnerWithEnv = func(_ map[string]string) beads.CommandRunner {
			return func(_ string, _ string, _ ...string) ([]byte, error) {
				attempts++
				if attempts%2 == 1 {
					return nil, fmt.Errorf("dial tcp 127.0.0.1:3307: connect: connection refused")
				}
				return []byte("ok"), nil
			}
		}
		recoverManagedBDCommand = func(_ string) error {
			recoverCalls++
			return nil
		}
		bdCommandRetrySleep = func(time.Duration) {}
		runner := bdCommandRunnerWithManagedRetry(cityPath, func(_ string) map[string]string {
			return map[string]string{"GC_DOLT_PORT": "3307"}
		})

		if out, err := runner(cityPath, "bd", "list", "--json"); err != nil || string(out) != "ok" {
			t.Fatalf("a running city's read = (%q, %v), want the retry's ok after recovery", out, err)
		}
		if recoverCalls != 1 {
			t.Fatalf("a running city's connection failure ran %d recoveries, want 1", recoverCalls)
		}
		if err := shutdownBeadsProvider(cityPath); err != nil {
			t.Fatalf("shutdownBeadsProvider: %v", err)
		}
		attempts = 0
		if _, err := runner(cityPath, "bd", "list", "--json"); err == nil {
			t.Fatal("a stopped city's read succeeded, want its connection failure")
		}
		if recoverCalls != 1 {
			t.Fatalf("the stopped city brought recoveries to %d, want still 1", recoverCalls)
		}
		// The start's first act (startBeadsLifecycle, proven on the health path).
		clearBeadsProviderStopped(cityPath)
		attempts = 0
		if out, err := runner(cityPath, "bd", "list", "--json"); err != nil || string(out) != "ok" {
			t.Fatalf("a restarted city's read = (%q, %v), want the retry's ok after recovery", out, err)
		}
		if recoverCalls != 2 {
			t.Fatalf("a restarted city's connection failure brought recoveries to %d, want 2", recoverCalls)
		}
	})
}
