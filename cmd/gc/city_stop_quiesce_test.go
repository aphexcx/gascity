package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/storeref"
	"github.com/gastownhall/gascity/internal/testutil"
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
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })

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
// the store's command runner, landing while a bd read is in flight: the read
// fails with a transport error the runner would answer with managed-Dolt
// recovery and a retry. (A read begun after the stop runs no bd at all:
// TestStoppedCityBdReadRunsNoBd.)
func TestStoppedCityBdRetryDoesNotRecoverManagedDolt(t *testing.T) {
	t.Setenv("GC_BEADS", "bd")
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	writeStopLatchProviderFakes(t, cityPath)
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })

	origRunner := beadsExecCommandRunnerWithEnv
	origRecover := recoverManagedBDCommand
	origSleep := bdCommandRetrySleep
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv = origRunner
		recoverManagedBDCommand = origRecover
		bdCommandRetrySleep = origSleep
	})
	var attempts, recoverCalls int
	var stopErr error
	beadsExecCommandRunnerWithEnv = func(_ map[string]string) beads.CommandRunner {
		return func(_ string, _ string, _ ...string) ([]byte, error) {
			attempts++
			if attempts == 1 {
				// The city stops while this read is in flight.
				stopErr = shutdownBeadsProvider(cityPath)
			}
			return nil, fmt.Errorf("dial tcp 127.0.0.1:3307: connect: connection refused")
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
	if _, err := runner(cityPath, "bd", "list", "--json"); err == nil {
		t.Fatal("runner error = nil, want the connection failure of a stopped city's store")
	}
	if stopErr != nil {
		t.Fatalf("shutdownBeadsProvider: %v", stopErr)
	}
	if recoverCalls != 0 {
		t.Fatalf("recoverCalls = %d after the city's stop, want 0: the runner restarted the stopped city's managed Dolt server", recoverCalls)
	}
	if attempts != 1 {
		t.Fatalf("bd attempts = %d after the city's stop, want 1: a stopped city's store is not retried", attempts)
	}
}

// TestStoppedCityBdReadRunsNoBd is a reader of the city's store that outlives
// the stop and whose read would succeed: bd serves a proxied scope's read by
// starting its proxy and Dolt child again, so the read itself undoes the stop,
// with no failure for the runner to refuse to recover. The API's blocking bead
// list is such a reader: it reads the store live once its wait ends, after
// the city may have stopped. The runner refuses a stopped city's bd command
// before it runs bd at all.
func TestStoppedCityBdReadRunsNoBd(t *testing.T) {
	t.Setenv("GC_BEADS", "bd")
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	writeStopLatchProviderFakes(t, cityPath)
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })

	origRunner, origCtxRunner := beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext
	origRecover := recoverManagedBDCommand
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext = origRunner, origCtxRunner
		recoverManagedBDCommand = origRecover
	})
	var attempts, recoverCalls atomic.Int32
	bd := func(_ string, _ string, _ ...string) ([]byte, error) { //nolint:unparam // a bd that always answers; the count of its runs is the assertion
		attempts.Add(1)
		return []byte("[]"), nil
	}
	beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner { return bd }
	beadsExecCommandRunnerWithEnvContext = func(context.Context, map[string]string) beads.CommandRunner { return bd }
	recoverManagedBDCommand = func(string) error {
		recoverCalls.Add(1)
		return nil
	}
	envFn := func(string) (map[string]string, error) {
		return map[string]string{"GC_DOLT_PORT": "3307"}, nil
	}

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	for _, tt := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "unbound runner", ctx: context.Background()},
		{name: "runner bound to a live context", ctx: t.Context()},
	} {
		attempts.Store(0)
		runner := bdCommandRunnerWithManagedRetryErrContext(tt.ctx, cityPath, envFn)
		_, err := runner(cityPath, "bd", "list", "--json")
		if got := attempts.Load(); got != 0 {
			t.Fatalf("%s: bd ran %d time(s) for a read of the stopped city's store, want 0: a proxied scope's read "+
				"starts its proxy and Dolt child again (read err: %v)", tt.name, got, err)
		}
		if !errors.Is(err, errBeadsProviderStopped) {
			t.Fatalf("%s: read error = %v, want errBeadsProviderStopped", tt.name, err)
		}
	}
	if got := recoverCalls.Load(); got != 0 {
		t.Fatalf("recoverCalls = %d after the city's stop, want 0", got)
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

// goneTicketStore is the city's store as a cache sees it when its Dolt server
// is taken away under a stop. Its live open list leaves the missing tickets
// out, as bd leaves out the deferred and blocked tickets the cache files under
// "open", so the cache asks for each of them by id. Such a read is held in
// flight until gone closes, and then takes goneReadCost and fails.
type goneTicketStore struct {
	beads.Store

	missing     map[string]struct{}
	entered     chan struct{}
	enteredOnce sync.Once
	gone        chan struct{}
	lateReads   atomic.Int32 // reads begun once the store was gone
}

// goneReadCost is what one read of a store that is gone costs. Reading every
// missing ticket at that cost outlasts goneStopGrace, the city's grace.
const (
	goneReadCost  = 300 * time.Millisecond
	goneTickets   = 40
	goneStopGrace = testutil.GoroutineRaceTimeout

	// goneLateReads is how many reads may begin once the store is gone: each
	// of the city's live open lists may have passed its last look at the stop
	// as the order came. A refresh that walks on begins goneTickets-1.
	goneLateReads = 3
)

func newGoneTicketStore(t *testing.T) *goneTicketStore {
	t.Helper()
	s := &goneTicketStore{
		Store:   beads.NewMemStore(),
		missing: make(map[string]struct{}, goneTickets),
		entered: make(chan struct{}),
		gone:    make(chan struct{}),
	}
	for range goneTickets {
		b, err := s.Create(beads.Bead{Title: "a ticket the live open list leaves out"})
		if err != nil {
			t.Fatalf("create ticket: %v", err)
		}
		s.missing[b.ID] = struct{}{}
	}
	return s
}

func (s *goneTicketStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	items, err := s.Store.List(q)
	if err != nil || !q.Live || q.Status != "open" {
		return items, err
	}
	return slices.DeleteFunc(items, func(b beads.Bead) bool {
		_, missing := s.missing[b.ID]
		return missing
	}), nil
}

func (s *goneTicketStore) Get(id string) (beads.Bead, error) {
	if _, missing := s.missing[id]; !missing {
		return s.Store.Get(id)
	}
	select {
	case <-s.gone:
		s.lateReads.Add(1)
	default:
	}
	s.enteredOnce.Do(func() { close(s.entered) })
	<-s.gone
	<-time.After(goneReadCost)
	return beads.Bead{}, fmt.Errorf("getting bead %q: Dolt server unreachable", id)
}

// TestCityStopLeavesTheCacheRefresh is a controller ordered to stop while its
// cache reads, one by one, the tickets a live list left out, with the store
// taken away under it. Each of those reads fails slowly, and they are enough
// to outlast the city's grace, so a refresh that walks on holds run() until
// the supervisor forces the stop and gc stop reports a timeout. The refresh
// must end with the read in flight, and the city must exit inside its grace.
func TestCityStopLeavesTheCacheRefresh(t *testing.T) {
	store := newGoneTicketStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cr := newStopSweepCity(t, wrapWithCachingStore(ctx, store, nil, true), events.NewFake())
	cr.cfg.Daemon.ShutdownTimeout = goneStopGrace.String()

	done := make(chan struct{})
	go func() {
		defer close(done)
		cr.run(ctx)
	}()
	awaitClose(t, store.entered, "the cache's read of the first missing ticket")

	mc := &managedCity{cr: cr, name: "test-city", done: done, cancel: func() {
		cancel()
		close(store.gone)
	}}
	var stderr bytes.Buffer
	start := time.Now()
	err := stopManagedCity(mc, cr.cityPath, &stderr)
	t.Logf("stopped in %s, %d of %d missing tickets read after the stop", time.Since(start).Round(time.Millisecond), store.lateReads.Load(), goneTickets)
	if err != nil {
		t.Errorf("stopManagedCity: %v", err)
	}
	if strings.Contains(stderr.String(), "did not exit") {
		t.Errorf("the city outlived its %s grace:\n%s", goneStopGrace, stderr.String())
	}
	if got := store.lateReads.Load(); got > goneLateReads {
		t.Errorf("the cache began %d reads of a store that was gone, want at most %d", got, goneLateReads)
	}
}

// stopLoopTickets is how many tickets each of the tick's loops finds in the
// tests below, enough that a loop that walks on past the stop stands out from
// the calls the ticket in hand still has to make.
const stopLoopTickets = 12

// errStopLoopStoreGone is what a stopLoopStore answers once it is gone.
var errStopLoopStoreGone = errors.New("dolt server unreachable")

// stopLoopStore is a city's store under one of the tick's ticket loops. It
// knows a ticket of that loop by the call the loop makes for each, and orders
// the city's stop during the first such call. With gone set the store goes
// away with the order: that call and every later one fail.
type stopLoopStore struct {
	beads.Store

	op, prefix string // the loop's call for one ticket, and that ticket's id prefix
	stop       context.CancelFunc
	gone       bool

	mu        sync.Mutex
	handled   map[string]struct{} // tickets the loop handled
	ordered   bool
	lateCalls int // calls of the methods below begun after the order, whichever loop made them
}

// newStopLoopStore watches backing for calls of op that name a ticket whose id
// starts with prefix.
func newStopLoopStore(backing beads.Store, op, prefix string, gone bool, stop context.CancelFunc) *stopLoopStore {
	return &stopLoopStore{
		Store: backing, op: op, prefix: prefix, gone: gone, stop: stop,
		handled: make(map[string]struct{}),
	}
}

// order gives the stop order from outside the loop's own calls.
func (s *stopLoopStore) order() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ordered = true
	s.stop()
}

func (s *stopLoopStore) call(op string, ids ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ordered {
		s.lateCalls++
	}
	if op == s.op {
		for _, id := range ids {
			if strings.HasPrefix(id, s.prefix) {
				s.handled[id] = struct{}{}
				s.ordered = true
				s.stop()
			}
		}
	}
	if s.gone && s.ordered {
		return errStopLoopStoreGone
	}
	return nil
}

// counts returns how many tickets the loop handled and how many calls reached
// the store after the stop.
func (s *stopLoopStore) counts() (handled, lateCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.handled), s.lateCalls
}

func (s *stopLoopStore) Get(id string) (beads.Bead, error) {
	if err := s.call("Get", id); err != nil {
		return beads.Bead{}, err
	}
	return s.Store.Get(id)
}

func (s *stopLoopStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if err := s.call("List", ""); err != nil {
		return nil, err
	}
	return s.Store.List(q)
}

func (s *stopLoopStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if err := s.call("ListByMetadata"); err != nil {
		return nil, err
	}
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *stopLoopStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if err := s.call("Children", parentID); err != nil {
		return nil, err
	}
	return s.Store.Children(parentID, opts...)
}

func (s *stopLoopStore) DepList(id, direction string) ([]beads.Dep, error) {
	if err := s.call("DepList", id); err != nil {
		return nil, err
	}
	return s.Store.DepList(id, direction)
}

func (s *stopLoopStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	if err := s.call("CloseAll", ids...); err != nil {
		return 0, err
	}
	return s.Store.CloseAll(ids, metadata)
}

func (s *stopLoopStore) Delete(id string) error {
	if err := s.call("Delete", id); err != nil {
		return err
	}
	return s.Store.Delete(id)
}

// stopLoopCleanupTTL is the wisp and read-mail retention of the cleanup test.
// Tickets aged past it are collected; tickets younger than it and older than
// wispGCCloseAbandonedTTL are only closed.
const stopLoopCleanupTTL = 72 * time.Hour

// seedStopLoopCleanup returns a store with stopLoopTickets tickets for every
// loop of the wisp cleanup that works on the city's own store.
func seedStopLoopCleanup(now time.Time) beads.Store {
	idle, aged := now.Add(-36*time.Hour), now.Add(-100*time.Hour)
	workflow := func() map[string]string {
		return map[string]string{
			beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
			beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
		}
	}
	ownedBy := func(root string) map[string]string {
		return map[string]string{beadmeta.RootBeadIDMetadataKey: root}
	}
	var seed []beads.Bead
	for i := 1; i <= stopLoopTickets; i++ {
		id := func(kind string) string { return fmt.Sprintf("%s-%02d", kind, i) }
		seed = append(seed,
			makeGCBeadWithMetadata(id("spec-root"), idle, "closed", "task", workflow()),
			makeGCBeadWithMetadata(id("spec"), idle, "open", "spec", ownedBy(id("spec-root"))),
			makeGCBeadWithMetadata(id("member-root"), idle, "closed", "task", workflow()),
			makeGCBeadWithMetadata(id("member-step"), idle, "open", "task", ownedBy(id("member-root"))),
			makeGCBeadWithMetadata(id("idle-root"), idle, "open", "task", workflow()),
			makeGCBeadWithMetadata(id("idle-step"), idle, "closed", "task", ownedBy(id("idle-root"))),
			makeGCBeadWithMetadata(id("expired-root"), aged, "closed", "task", workflow()),
			makeGCOrphanWisp(id("orphan"), aged, id("gone-root")),
			makeGCMessageWisp(id("read-mail"), aged, map[string]string{mail.ReadMetadataKey: "true"}),
		)
	}
	return beads.NewMemStoreFrom(0, seed, nil)
}

// TestCityStopLeavesTheWispCleanup is a city ordered to stop while its tick is
// partway through the wisp cleanup, in each of the cleanup's loops in turn. The
// ticket in hand is finished and no further one is begun, by that loop or by
// the cleanup's later ones. A store gone after the order is not asked again.
func TestCityStopLeavesTheWispCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		op, prefix string
	}{
		{"looking up a spec sidecar's root", "Get", "spec-root-"},
		{"closing a closed root's spec sidecars", "CloseAll", "spec-"},
		{"closing a closed root's members", "CloseAll", "member-step-"},
		{"weighing an idle open root", "Get", "idle-root-"},
		{"deleting an expired root", "Delete", "expired-root-"},
		{"looking up an orphan's root", "Get", "gone-root-"},
		{"deleting read mail", "Delete", "read-mail-"},
	} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/store gone=%t", tc.name, gone), func(t *testing.T) {
				t.Setenv(fsPressureThresholdEnv, "100")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				store := newStopLoopStore(seedStopLoopCleanup(time.Now()), tc.op, tc.prefix, gone, cancel)
				cr := newReapTickRuntime(t.TempDir(), &config.City{}, beads.NewMemStore(), io.Discard)
				cr.standaloneCityStore = store
				cr.wg = newWispGC(time.Hour, stopLoopCleanupTTL, stopLoopCleanupTTL)
				cr.trace = newSessionReconcilerTracer(cr.cityPath, cr.cityName, io.Discard)
				var logged bytes.Buffer
				prevLog := log.Writer()
				log.SetOutput(&logged)
				defer log.SetOutput(prevLog)

				tickOnce(ctx, cr)
				log.SetOutput(prevLog)

				handled, lateCalls := store.counts()
				t.Logf("%d of %d tickets handled, %d store calls after the stop", handled, stopLoopTickets, lateCalls)
				if handled != 1 {
					t.Errorf("the cleanup handled %d of %d tickets, want 1 (the one in hand at the stop)", handled, stopLoopTickets)
				}
				if left := stopLoopTickets - 1; lateCalls >= left {
					t.Errorf("the cleanup made %d store calls after the stop, want fewer than the %d tickets it had left", lateCalls, left)
				}
				if gone && lateCalls != 0 {
					t.Errorf("the cleanup asked a store that was gone %d more times, want 0", lateCalls)
				}
				if got, want := passEnds(t, cr)["wisp_gc"], (passEnd{true, TraceOutcomePartial}); got != want {
					t.Errorf("the tick's trace has the cleanup end as %+v, want %+v", got, want)
				}
				if !strings.Contains(logged.String(), "ordered to stop") {
					t.Errorf("the cleanup did not say that the stop cut its counts short; it logged:\n%s", logged.String())
				}
			})
		}
	}
}

// dueConvergenceLoop is an active convergence loop in its first iteration whose
// wisp has closed and whose gate condition would pass, with that wisp. Both are
// old enough for the wisp cleanup to collect the wisp.
func dueConvergenceLoop(t *testing.T, id, maxIterations, gateMode string) (loop, wisp beads.Bead) {
	t.Helper()
	condition := filepath.Join(t.TempDir(), "condition.sh")
	if err := os.WriteFile(condition, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("writing the gate condition: %v", err)
	}
	aged := time.Now().Add(-stopLoopCleanupTTL - time.Hour)
	wisp = makeGCBeadWithMetadata(id+"-wisp", aged, "closed", "task", map[string]string{
		beadmeta.KindMetadataKey: beadmeta.KindWisp,
		"idempotency_key":        convergence.IdempotencyKey(id, 1),
	})
	wisp.ParentID = id
	loop = makeGCBeadWithMetadata(id, aged, "open", "convergence", map[string]string{
		convergence.FieldState:            convergence.StateActive,
		convergence.FieldIteration:        "1",
		convergence.FieldMaxIterations:    maxIterations,
		convergence.FieldFormula:          "test-formula",
		convergence.FieldTarget:           "test-agent",
		convergence.FieldGateMode:         gateMode,
		convergence.FieldGateCondition:    condition,
		convergence.FieldActiveWisp:       wisp.ID,
		convergence.FieldAgentVerdict:     convergence.VerdictApprove,
		convergence.FieldAgentVerdictWisp: wisp.ID,
	})
	return loop, wisp
}

// useConvergenceStore gives cr's city store as its city convergence scope.
func useConvergenceStore(t *testing.T, cr *CityRuntime, store beads.Store) {
	t.Helper()
	cr.standaloneCityStore = store
	cr.convScopes[""] = cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false)
	if err := hqScope(t, cr).adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}
}

// judgedAs returns a convergence loop's status and the reason it ended for.
func judgedAs(t *testing.T, store beads.Store, id string) string {
	t.Helper()
	loop, err := store.Get(id)
	if err != nil {
		t.Fatalf("reading the loop: %v", err)
	}
	return strings.TrimSpace(loop.Status + " " + loop.Metadata[convergence.FieldTerminalReason])
}

// TestStoppedCityJudgesNoConvergenceRoot is a city ordered to stop in a step of
// its tick before the convergence step, with a convergence loop that is due.
// That tick leaves the loop as it was: a condition cannot run once the city's
// context has ended, and the failure to run it would be stored as its answer.
// The city's next run judges the loop, which then ends as approved.
func TestStoppedCityJudgesNoConvergenceRoot(t *testing.T) {
	for _, tc := range []struct {
		name          string
		maxIterations string
		gateMode      string
		stopIn        string
	}{
		{"in the cleanup, at the last iteration", "1", convergence.GateModeCondition, "cleanup"},
		{"in the cleanup, below the last iteration", "2", convergence.GateModeHybrid, "cleanup"},
		{"before a cleanup that is not due", "1", convergence.GateModeCondition, "demand build"},
		{"in a queued command", "1", convergence.GateModeCondition, "command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(fsPressureThresholdEnv, "100")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			loop, wisp := dueConvergenceLoop(t, "gc-loop", tc.maxIterations, tc.gateMode)
			before := maps.Clone(loop.Metadata)
			backing := beads.NewMemStoreFrom(0, []beads.Bead{loop, wisp}, nil)

			cr, _ := setupConvergenceRuntime(t)
			cr.trace = newSessionReconcilerTracer(cr.cityPath, cr.cityName, io.Discard)
			store := newStopLoopStore(backing, "Get", wisp.ID, false, cancel)
			var wantCleanup passEnd // the zero value: the tick had none
			switch tc.stopIn {
			case "cleanup":
				cr.wg = newWispGC(time.Hour, stopLoopCleanupTTL, 0)
				wantCleanup = passEnd{true, TraceOutcomePartial}
			case "demand build":
				store.op = "" // the stop is ordered here, by no read
				cr.buildFn = func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
					store.order()
					return DesiredStateResult{}
				}
			case "command":
				const other = "gc-other"
				store.prefix = other
				cr.convergenceReqCh <- convergenceRequest{Command: "approve", BeadID: other, replyCh: make(chan convergenceReply, 1)}
				// Left in the queue: carried out, it would judge the loop first.
				cr.convergenceReqCh <- convergenceRequest{Command: "stop", BeadID: loop.ID, replyCh: make(chan convergenceReply, 1)}
			}
			useConvergenceStore(t, cr, store)

			tickOnce(ctx, cr)

			ends := passEnds(t, cr)
			if got := ends["wisp_gc"]; ctx.Err() == nil || got != wantCleanup {
				t.Fatalf("the stop (%v) found the cleanup at %+v, want %+v", ctx.Err(), got, wantCleanup)
			}
			if _, begun := ends["process_convergence_requests"]; begun != (tc.stopIn == "command") {
				t.Errorf("the tick took up queued commands: %t, want %t", begun, !begun)
			}
			if _, begun := ends["convergence_tick"]; begun {
				t.Error("the stopped tick began its convergence step")
			}
			after, err := backing.Get(loop.ID)
			if err != nil {
				t.Fatalf("reading the loop: %v", err)
			}
			if after.Status != "open" || !maps.Equal(after.Metadata, before) {
				t.Errorf("the stopped tick judged the loop:\n got %s %v\nwant open %v", after.Status, after.Metadata, before)
			}
			if _, err := backing.Get(wisp.ID); err != nil {
				t.Errorf("the loop's wisp after the stopped tick: %v", err)
			}

			next, _ := setupConvergenceRuntime(t)
			useConvergenceStore(t, next, backing)
			next.convergenceStartupReconcile(t.Context())
			if got, want := judgedAs(t, backing, loop.ID), "closed "+convergence.TerminalApproved; got != want {
				t.Errorf("the next run left the loop %q, want %q", got, want)
			}
		})
	}
}

// TestCityStopLeavesTheConvergenceStep is a stop inside the convergence step,
// with several loops due. It comes when the first one's condition has passed.
// That loop ends as approved, and the tick judges no further one. After a
// config reload the step reconciles the scope's loops in one pass first, and a
// pass that the stop cut short leaves the scope marked for another.
func TestCityStopLeavesTheConvergenceStep(t *testing.T) {
	for _, reloaded := range []bool{false, true} {
		t.Run(fmt.Sprintf("after a config reload=%t", reloaded), func(t *testing.T) {
			t.Setenv(fsPressureThresholdEnv, "100")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ids := []string{"gc-loop-1", "gc-loop-2", "gc-loop-3"}
			var seed []beads.Bead
			for _, id := range ids {
				loop, wisp := dueConvergenceLoop(t, id, "1", convergence.GateModeCondition)
				seed = append(seed, loop, wisp)
			}
			store := beads.NewMemStoreFrom(0, seed, nil)
			cr, _ := setupConvergenceRuntime(t)
			cr.rec = recorderFunc(func(e events.Event) {
				if e.Type == convergence.EventTerminated {
					cancel()
				}
			})
			useConvergenceStore(t, cr, store)
			hqScope(t, cr).needsStartupReconcile = reloaded

			tickOnce(ctx, cr)

			got := make(map[string]int)
			for _, id := range ids {
				got[judgedAs(t, store, id)]++
			}
			want := map[string]int{"closed " + convergence.TerminalApproved: 1, "open": len(ids) - 1}
			if !maps.Equal(got, want) {
				t.Errorf("the stopped tick left the loops %v, want %v", got, want)
			}
			if marked := hqScope(t, cr).needsStartupReconcile; marked != reloaded {
				t.Errorf("the scope is marked for its reconcile: %t, want %t", marked, reloaded)
			}
		})
	}
}

// queuedCommand is a convergence command that is in the queue when the city is
// ordered to stop.
type queuedCommand struct {
	command, bead string
	params        map[string]string
	refusal       string // what gc refuses it for; "" for a command gc would carry out
}

// seedQueuedCommandLoops returns convergence loops for stoppedCityCommands: two
// active ones that hold agent "busy" at the default limit, one in each other
// state a command asks about, and their wisps.
func seedQueuedCommandLoops(t *testing.T) beads.Store {
	t.Helper()
	var seed []beads.Bead
	add := func(id, target, status string, state map[string]string) {
		loop, wisp := dueConvergenceLoop(t, id, "3", convergence.GateModeCondition)
		loop.Status = status
		loop.Metadata[convergence.FieldTarget] = target
		maps.Copy(loop.Metadata, state)
		if loop.Metadata[convergence.FieldState] == convergence.StateActive {
			wisp.Status = "open"
		} else {
			loop.Metadata[convergence.FieldActiveWisp] = ""
			loop.Metadata[convergence.FieldLastProcessedWisp] = wisp.ID
		}
		seed = append(seed, loop, wisp)
	}
	ended := func(reason string) map[string]string {
		return map[string]string{
			convergence.FieldState:          convergence.StateTerminated,
			convergence.FieldTerminalReason: reason,
		}
	}
	add("gc-active", "busy", "in_progress", nil)
	add("gc-due", "busy", "in_progress", nil)
	add("gc-waiting", "free", "in_progress", map[string]string{
		convergence.FieldState:         convergence.StateWaitingManual,
		convergence.FieldWaitingReason: convergence.WaitManual,
	})
	add("gc-approved", "idle", "closed", ended(convergence.TerminalApproved))
	add("gc-failed", "idle", "closed", ended(convergence.TerminalNoConvergence))
	add("gc-failed-busy", "busy", "closed", ended(convergence.TerminalNoConvergence))
	noFormula := map[string]string{convergence.FieldFormula: "no-such-formula"}
	failedNoFormula := ended(convergence.TerminalNoConvergence)
	maps.Copy(failedNoFormula, noFormula)
	add("gc-failed-no-formula", "idle", "closed", failedNoFormula)
	waiting := map[string]string{
		convergence.FieldState:         convergence.StateWaitingManual,
		convergence.FieldWaitingReason: convergence.WaitManual,
	}
	maps.Copy(waiting, noFormula)
	add("gc-waiting-no-formula", "other", "in_progress", waiting)
	badGate := ended(convergence.TerminalNoConvergence)
	badGate[convergence.FieldGateMode] = "guess"
	add("gc-failed-bad-gate", "idle", "closed", badGate)
	return beads.NewMemStoreFrom(0, seed, nil)
}

// stoppedCityCommands is a command of every kind that gc would carry out, and
// one for every rule gc refuses a command by. The first are at the head of the
// queue, where a loop that takes one more after the stop finds them.
func stoppedCityCommands() []queuedCommand {
	create := func(more map[string]string) map[string]string {
		params := map[string]string{"formula": "test-formula", "target": "idle"}
		maps.Copy(params, more)
		return params
	}
	return []queuedCommand{
		{command: "approve", bead: "gc-waiting"},
		{command: "iterate", bead: "gc-waiting"},
		{command: "stop", bead: "gc-active"},
		{command: "stop", bead: "gc-due"},
		{command: "retry", bead: "gc-failed"},
		{command: "create", params: create(nil)},
		// The formula of a loop that waits for a trigger is looked up when it fires.
		{command: "create", params: create(map[string]string{"formula": "no-such-formula", "trigger": "event", "trigger_condition": "condition.sh"})},

		{command: "approve", bead: "gc-active", refusal: `state is "active", expected "waiting_manual"`},
		{command: "approve", bead: "gc-nowhere", refusal: "not found"},
		{command: "approve", bead: "gc-waiting", params: map[string]string{"rig": "nowhere"}, refusal: "is not registered in this city"},
		{command: "iterate", bead: "gc-active", refusal: `state is "active", expected "waiting_manual"`},
		{command: "stop", bead: "gc-approved", refusal: `cannot stop bead "gc-approved"`},
		{command: "retry", bead: "gc-waiting", refusal: `state is "waiting_manual", expected "terminated"`},
		{command: "retry", bead: "gc-approved", refusal: "approved loops cannot be retried"},
		{command: "retry", bead: "gc-failed-busy", refusal: "per-agent limit reached (2/2 active loops)"},
		{command: "create", params: create(map[string]string{"target": "busy"}), refusal: "per-agent limit reached (2/2 active loops)"},
		{command: "create", params: create(map[string]string{"formula": ""}), refusal: "formula is required"},
		{command: "create", params: create(map[string]string{"gate_mode": "guess"}), refusal: "guess"},
		{command: "create", params: create(map[string]string{"trigger": "guess"}), refusal: "guess"},
		{command: "create", params: create(map[string]string{"formula": "graph-flow"}), refusal: `do not support v2 formula "graph-flow"`},
		{command: "create", params: create(map[string]string{"formula": "no-such-formula"}), refusal: "no-such-formula"},
		{command: "create", params: create(map[string]string{"formula": "asks-for-a-variable"}), refusal: "variable validation failed"},
		{command: "retry", bead: "gc-failed-bad-gate", refusal: "has invalid gate config"},
		{command: "retry", bead: "gc-failed-no-formula", refusal: "no-such-formula"},
		{command: "iterate", bead: "gc-waiting-no-formula", refusal: "no-such-formula"},
		{command: "dance", bead: "gc-active", refusal: `unknown convergence command: "dance"`},
	}
}

// writeCommandFormulas writes the formulas stoppedCityCommands name to dir: one
// that a loop can use, one of a kind it cannot, and one with a variable that no
// command gives.
func writeCommandFormulas(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating the formula folder: %v", err)
	}
	const step = "\n[[steps]]\nid = \"work\"\ntitle = \"Work\"\n"
	for name, head := range map[string]string{
		"test-formula":        "version = 1\n",
		"graph-flow":          "version = 1\ncontract = \"graph.v2\"\n",
		"asks-for-a-variable": "version = 1\n[vars.goal]\ndescription = \"what to reach\"\nrequired = true\n",
	} {
		text := fmt.Sprintf("formula = %q\n%s%s", name, head, step)
		if err := os.WriteFile(filepath.Join(dir, name+".toml"), []byte(text), 0o644); err != nil {
			t.Fatalf("writing formula %s: %v", name, err)
		}
	}
}

// beadLines returns every bead of store as text, in the order of their ids.
func beadLines(t *testing.T, store beads.Store) []string {
	t.Helper()
	var lines []string
	for _, b := range allBeads(t, store) {
		lines = append(lines, fmt.Sprintf("%s %s %s %v", b.ID, b.Type, b.Status, b.Metadata))
	}
	slices.Sort(lines)
	return lines
}

// TestStoppedCityAnswersQueuedCommands is a city ordered to stop in the demand
// build of a tick, with convergence commands in the queue by then. Each command
// gets one answer: the refusal it would have got, or that the city is stopping
// and that it can be sent again. None is carried out, not even the stop of a
// loop whose wisp has closed, which would judge that loop first.
//
// The tick is the one run makes before its loop, after which run ends without
// looking at the queue, or one of the loop, after which Go picks the stop or a
// command at random.
func TestStoppedCityAnswersQueuedCommands(t *testing.T) {
	for _, inLoop := range []bool{false, true} {
		t.Run(fmt.Sprintf("in the loop=%t", inLoop), func(t *testing.T) {
			t.Setenv(fsPressureThresholdEnv, "100")
			withConvergenceSettleBudget(t, stopSweepWait)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store := seedQueuedCommandLoops(t)
			commands := stoppedCityCommands()
			replies := make([]chan convergenceReply, len(commands))

			cr := newStopSweepCity(t, store, events.NewFake())
			formulas := filepath.Join(cr.cityPath, "formulas")
			writeCommandFormulas(t, formulas)
			cr.cfg.FormulaLayers.City = []string{formulas}
			cr.convergenceReqCh = make(chan convergenceRequest, len(commands))
			cr.pokeCh = make(chan struct{}, 1)
			var started, stopped bool // run's goroutine only
			cr.onStarted = func() {
				started = true
				if inLoop {
					cr.pokeCh <- struct{}{}
				} else {
					cr.configDirty.Store(true)
				}
			}
			var before []string
			cr.buildFn = func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
				if started && !stopped {
					stopped = true
					if err := store.Close("gc-due-wisp"); err != nil {
						t.Errorf("closing the due loop's wisp: %v", err)
					}
					before = beadLines(t, store)
					for i, c := range commands {
						replies[i] = make(chan convergenceReply, 1)
						cr.convergenceReqCh <- convergenceRequest{Command: c.command, BeadID: c.bead, User: "someone", Params: c.params, replyCh: replies[i]}
					}
					cancel()
				}
				return DesiredStateResult{State: map[string]TemplateParams{}}
			}

			ran := make(chan struct{})
			go func() {
				defer close(ran)
				cr.run(ctx)
			}()
			waitFor(t, ran, 6*stopSweepWait, "run() returning after the stop")
			if !stopped {
				t.Fatal("the city was not stopped in a tick's demand build")
			}

			for i, c := range commands {
				want := c.refusal
				if want == "" {
					want = convergenceStoppingReply
				}
				select {
				case reply := <-replies[i]:
					if !strings.Contains(reply.Error, want) || len(reply.Result) != 0 {
						t.Errorf("%s %s %v: answered (%q, %s), want an error with %q", c.command, c.bead, c.params, reply.Error, reply.Result, want)
					}
				default:
					t.Errorf("%s %s %v: no answer, want an error with %q", c.command, c.bead, c.params, want)
				}
			}
			if after := beadLines(t, store); !slices.Equal(after, before) {
				t.Errorf("the stopped city changed its store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
			}
		})
	}
}

// withConvergenceSettleBudget overrides how long a stopping city waits for the
// checks of its queued commands, for the duration of a test.
func withConvergenceSettleBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	prev := convergenceSettleBudget
	convergenceSettleBudget = budget
	t.Cleanup(func() { convergenceSettleBudget = prev })
}

// silentStore is a city's store that stops answering reads of one bead.
type silentStore struct {
	beads.Store

	bead    string
	silent  atomic.Bool
	asked   atomic.Int32 // reads by id begun while silent
	entered chan struct{}
	release chan struct{}
}

func (s *silentStore) ask(ids ...string) {
	if len(ids) == 0 || !s.silent.Load() {
		return
	}
	s.asked.Add(1)
	if slices.Contains(ids, s.bead) {
		close(s.entered)
		<-s.release
	}
}

func (s *silentStore) Get(id string) (beads.Bead, error) {
	s.ask(id)
	return s.Store.Get(id)
}

func (s *silentStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.ask(q.IDs...)
	return s.Store.List(q)
}

// TestCityStopIsNotHeldUpByQueuedCommands is a city stopped with two commands
// in the queue and a store that does not answer the question about the first.
// Both callers are told to send theirs again, the second without a question,
// and the sessions are stopped while the read is still in flight. The city's
// storage binding is closed, and run returns, only after that read, as
// TestCityStopStopsSessionsWhileALaneReadIsInFlight has it for the lanes.
func TestCityStopIsNotHeldUpByQueuedCommands(t *testing.T) {
	withConvergenceSettleBudget(t, 200*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &silentStore{
		Store: seedQueuedCommandLoops(t), bead: "gc-active",
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	cr := newStopSweepCity(t, store, events.NewFake())
	witness := &sessionStopWitness{Provider: cr.sp, reached: make(chan struct{})}
	cr.sp = witness
	cr.od = &recordingOrderDispatcher{onDrain: func() { witness.drained.Store(true) }}
	closed := make(chan struct{})
	cr.storageRoutes = &storageRoutes{closers: []io.Closer{closeSignal(closed)}}
	cr.convergenceReqCh = make(chan convergenceRequest, 2)
	replies := make(chan convergenceReply, 2)
	cr.onStarted = func() {
		store.silent.Store(true)
		for range cap(replies) {
			cr.convergenceReqCh <- convergenceRequest{Command: "approve", BeadID: "gc-active", replyCh: replies}
		}
		cancel()
	}

	ran := make(chan struct{})
	go func() {
		defer close(ran)
		cr.run(ctx)
	}()
	waitFor(t, store.entered, 6*stopSweepWait, "the question about the first command")
	select {
	case <-witness.reached:
	case <-time.After(stopSweepWait):
		t.Error("the sessions' stop was not reached while the store kept silent")
	}
	for range cap(replies) {
		select {
		case reply := <-replies:
			if reply.Error != convergenceUncheckedReply {
				t.Errorf("answered %q, want %q", reply.Error, convergenceUncheckedReply)
			}
		default:
			t.Error("a queued command has no answer although the sessions are being stopped")
		}
	}
	select {
	case <-ran:
		t.Error("run() returned while a read of the city's store was in flight")
	case <-closed:
		t.Error("the city's storage binding was closed while a read of the city's store was in flight")
	case <-time.After(stopSweepHeld):
	}
	close(store.release)
	waitFor(t, ran, stopSweepWait, "run() returning once the read was released")
	if asked := store.asked.Load(); asked != 1 {
		t.Errorf("the stopping city read %d beads by id, want 1: only the first command's", asked)
	}
}

// TestQueuedCommandsAfterTheStoreIsGone is a run loop that ends when the city's
// store is no longer its own to ask: in a forced stop, after which the
// supervisor takes the store away whether or not run has returned, and after a
// shutdown() from outside run has closed the storage binding.
func TestQueuedCommandsAfterTheStoreIsGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(cr *CityRuntime)
	}{
		{"forced stop", func(cr *CityRuntime) {
			cr.forceStopShutdown = &atomic.Bool{}
			cr.forceStopShutdown.Store(true)
		}},
		{"already shut down", (*CityRuntime).shutdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withConvergenceSettleBudget(t, stopSweepWait)
			cr, _ := setupConvergenceRuntime(t)
			store := &silentStore{Store: seedQueuedCommandLoops(t)}
			useConvergenceStore(t, cr, store)
			tc.stop(cr)
			store.silent.Store(true)
			replies := make(chan convergenceReply, 1)
			cr.convergenceReqCh <- convergenceRequest{Command: "approve", BeadID: "gc-active", replyCh: replies}

			cr.settleConvergenceRequests()
			if reply := <-replies; reply.Error != convergenceUncheckedReply {
				t.Errorf("answered %q, want %q", reply.Error, convergenceUncheckedReply)
			}
			if asked := store.asked.Load(); asked != 0 {
				t.Errorf("the stopping city read %d beads, want 0", asked)
			}
		})
	}
}

// TestRefusalsThatNeedNoStore is a command queued in a city whose store may not
// be asked: in a forced stop, after a shutdown() from outside run, or when the
// commands before it have used up the time for the checks. What the command, the
// config, the formulas and gc's memory show to be wrong with it is still its
// answer, and the store is not read.
func TestRefusalsThatNeedNoStore(t *testing.T) {
	create := func(more map[string]string) convergenceRequest {
		params := map[string]string{"formula": "test-formula", "target": "idle"}
		maps.Copy(params, more)
		return convergenceRequest{Command: "create", User: "someone", Params: params}
	}
	for _, city := range []struct {
		name   string
		budget time.Duration
		stop   func(cr *CityRuntime)
	}{
		{"forced stop", stopSweepWait, func(cr *CityRuntime) {
			cr.forceStopShutdown = &atomic.Bool{}
			cr.forceStopShutdown.Store(true)
		}},
		{"already shut down", stopSweepWait, (*CityRuntime).shutdown},
		{"no time left", 0, func(*CityRuntime) {}},
	} {
		for _, tc := range []struct {
			name string
			req  convergenceRequest
			want string
		}{
			{"unknown gate mode", create(map[string]string{"gate_mode": "guess"}), `"guess"`},
			{"unknown trigger", create(map[string]string{"trigger": "guess"}), `"guess"`},
			{"no formula", create(map[string]string{"formula": ""}), "formula is required"},
			{"formula of another kind", create(map[string]string{"formula": "graph-flow"}), `do not support v2 formula "graph-flow"`},
			{"unknown rig", create(map[string]string{"rig": "nowhere"}), "is not registered in this city"},
			{"agent at its limit", create(map[string]string{"target": "busy"}), "per-agent limit reached (2/2 active loops)"},
			{"unknown command", convergenceRequest{Command: "dance", User: "someone"}, `unknown convergence command: "dance"`},
			{"no bead id", convergenceRequest{Command: "approve", BeadID: "no bead", User: "someone"}, "not found"},
			{"nothing wrong", create(nil), convergenceStoppingReply},
			{"for the store to tell", convergenceRequest{Command: "approve", BeadID: "gc-active", User: "someone"}, convergenceUncheckedReply},
		} {
			t.Run(city.name+"/"+tc.name, func(t *testing.T) {
				withConvergenceSettleBudget(t, city.budget)
				cr, _ := setupConvergenceRuntime(t)
				store := newStopLoopStore(seedQueuedCommandLoops(t), "", "", false, func() {})
				useConvergenceStore(t, cr, store)
				formulas := t.TempDir()
				writeCommandFormulas(t, formulas)
				hqScope(t, cr).adapter.formulaSearchPaths = []string{formulas}
				city.stop(cr)
				store.order()
				tc.req.replyCh = make(chan convergenceReply, 1)

				cr.settleConvergenceRequests(tc.req)
				if reply := <-tc.req.replyCh; !strings.Contains(reply.Error, tc.want) {
					t.Errorf("answered %q, want an error with %q", reply.Error, tc.want)
				}
				if _, reads := store.counts(); reads != 0 {
					t.Errorf("the stopping city read its store %d times, want 0", reads)
				}
			})
		}
	}
}

// TestForcedStopRefusesFromTheCache is a command about an open loop in a forced
// stop of a city whose store is cached: the cached loop shows that gc would
// refuse the command, and the store behind the cache is not read.
func TestForcedStopRefusesFromTheCache(t *testing.T) {
	withConvergenceSettleBudget(t, stopSweepWait)
	cr, _ := setupConvergenceRuntime(t)
	backing := newStopLoopStore(seedQueuedCommandLoops(t), "", "", false, func() {})
	cached := beads.NewCachingStoreForTest(backing, nil)
	if err := cached.Prime(t.Context()); err != nil {
		t.Fatalf("priming the cache: %v", err)
	}
	useConvergenceStore(t, cr, wrapStoreWithBeadPolicies(cached, cr.cfg))
	cr.forceStopShutdown = &atomic.Bool{}
	cr.forceStopShutdown.Store(true)
	backing.order()
	req := convergenceRequest{Command: "approve", BeadID: "gc-active", User: "someone", replyCh: make(chan convergenceReply, 1)}

	cr.settleConvergenceRequests(req)
	if reply, want := <-req.replyCh, `state is "active", expected "waiting_manual"`; !strings.Contains(reply.Error, want) {
		t.Errorf("answered %q, want an error with %q", reply.Error, want)
	}
	if _, reads := backing.counts(); reads != 0 {
		t.Errorf("the stopping city read the store behind its cache %d times, want 0", reads)
	}
}

// TestStoppedCityCannotCountTheLoops is a create queued in a city that stops
// before it has indexed its loops and cannot list them either: in a forced stop
// the store may not be asked, and in another its listing fails. The agent may be
// at its limit, which nobody knows. What is wrong with the command itself is its
// answer. A create with nothing wrong in it is not promised that it will do.
func TestStoppedCityCannotCountTheLoops(t *testing.T) {
	for _, tc := range []struct {
		name     string
		forced   bool
		gateMode string
		want     string
	}{
		{"forced stop, unknown gate mode", true, "guess", `"guess"`},
		{"forced stop, nothing wrong", true, "", convergenceUncheckedReply},
		{"listing fails, unknown gate mode", false, "guess", `"guess"`},
		{"listing fails, nothing wrong", false, "", "checking concurrency limits: injected list failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withConvergenceSettleBudget(t, stopSweepWait)
			cr, _ := setupConvergenceRuntime(t)
			store := convergenceListErrorStore{Store: seedQueuedCommandLoops(t), err: errors.New("injected list failure")}
			cr.standaloneCityStore = store
			cr.convScopes[""] = cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false)
			cr.forceStopShutdown = &atomic.Bool{}
			cr.forceStopShutdown.Store(tc.forced)
			req := convergenceRequest{
				Command: "create", User: "someone",
				Params:  map[string]string{"formula": "test-formula", "target": "busy", "gate_mode": tc.gateMode},
				replyCh: make(chan convergenceReply, 1),
			}

			cr.settleConvergenceRequests(req)
			if reply := <-req.replyCh; !strings.Contains(reply.Error, tc.want) {
				t.Errorf("answered %q, want an error with %q", reply.Error, tc.want)
			}
		})
	}
}

// slowCountStore is a store that lists the loops once counted is closed. It takes
// no time to read one of them.
type slowCountStore struct {
	beads.Store
	counted chan struct{}
}

func (s slowCountStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Type == "convergence" {
		<-s.counted
	}
	return s.Store.List(q)
}

// TestStoppedCityKeepsARetrysRefusal is a retry queued in a city that stops
// before it has indexed its loops, so that the store has to tell what the loop
// is and how many its agent has. What is wrong with the retry is its answer, also
// when the time for the checks ends before the loops are counted. When they are
// counted in time, the limit goes first.
func TestStoppedCityKeepsARetrysRefusal(t *testing.T) {
	const full = "per-agent limit reached"
	for _, count := range []struct {
		name  string
		takes time.Duration
	}{
		{"counted too late", 2 * convergenceSettleBudget},
		{"counted in time", convergenceSettleBudget / 2},
	} {
		inTime := count.takes < convergenceSettleBudget
		for _, tc := range []struct {
			name, id string
			refusal  string // what is wrong with the retry itself
		}{
			{"approved loop", "gc-approved", "approved loops cannot be retried"},
			{"loop has not ended", "gc-waiting", `state is "waiting_manual", expected "terminated"`},
			{"unknown gate mode", "gc-failed-bad-gate", "has invalid gate config"},
			{"formula not there", "gc-failed-no-formula", "no-such-formula"},
			{"nothing wrong", "gc-failed", ""},
		} {
			for _, target := range []string{"idle", "busy"} {
				want := tc.refusal
				switch {
				case inTime && target == "busy":
					want = full
				case want == "" && inTime:
					want = convergenceStoppingReply
				case want == "":
					want = convergenceUncheckedReply
				}
				t.Run(count.name+"/"+tc.name+"/"+target+" agent", func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						cr, _ := setupConvergenceRuntime(t)
						counted := make(chan struct{})
						loops := seedQueuedCommandLoops(t)
						if err := loops.SetMetadata(tc.id, convergence.FieldTarget, target); err != nil {
							t.Fatal(err)
						}
						cr.convScopes[""] = cr.newConvergenceScope("", slowCountStore{loops, counted}, cr.cityPath, []string{sharedTestFormulaDir}, false)
						req := convergenceRequest{Command: "retry", BeadID: tc.id, User: "someone", replyCh: make(chan convergenceReply, 1)}

						time.AfterFunc(count.takes, func() { close(counted) })
						cr.settleConvergenceRequests(req)
						if reply := <-req.replyCh; !strings.Contains(reply.Error, want) {
							t.Errorf("answered %q, want an error with %q", reply.Error, want)
						}
						cr.convergenceSettling.end()
					})
				})
			}
		}
	}
}

// TestStoppedCityStartsNoBdUpkeep is a command queued in a city on a bd store
// that stops before it has indexed its loops, so that they are counted in the
// store. A bd command that is not strictly read-only may bring bd's version
// markers up to date, and a database with them. So the checks ask bd with
// --readonly. A store that has no such mode is asked nothing about a command that
// gc knows to be wrong without it: that is its answer. About any other command it
// is asked as ever, and it counts for a retry once it has told what is wrong.
func TestStoppedCityStartsNoBdUpkeep(t *testing.T) {
	const (
		server  = `{"backend":"dolt","dolt_mode":"server"}`
		proxied = `{"backend":"dolt","dolt_mode":"proxied-server"}`
		full    = "per-agent limit reached (2/2 active loops)"
	)
	create := func(target, gateMode string) convergenceRequest {
		return convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
			"formula": "test-formula", "target": target, "gate_mode": gateMode,
		}}
	}
	retry := convergenceRequest{Command: "retry", BeadID: "gc-approved", User: "someone"}
	source := "list --json --all --include-infra --include-gates --include-templates --limit 0 --id gc-approved"
	count := []string{
		"list --json --type=convergence --include-infra --include-gates --include-templates --limit 0",
		"query --json ephemeral=true AND type=convergence --limit 0",
	}
	readonly := func(calls ...string) []string {
		for i := range calls {
			calls[i] = "--readonly " + calls[i]
		}
		return calls
	}
	for _, tc := range []struct {
		name     string
		metadata string // the store's metadata.json; "" writes none
		req      convergenceRequest
		want     string
		calls    []string // what bd is asked
	}{
		{"unknown gate mode", server, create("idle", "guess"), `"guess"`, readonly(count[0], count[1])},
		{"unknown gate mode, agent at its limit", server, create("busy", "guess"), full, readonly(count[0], count[1])},
		{"nothing wrong", server, create("idle", ""), convergenceStoppingReply, readonly(count[0], count[1])},
		{"approved loop", server, retry, "approved loops cannot be retried", readonly(source, count[0], count[1])},
		{"no such mode, unknown gate mode", proxied, create("idle", "guess"), `"guess"`, nil},
		{"no such mode, unknown gate mode, agent at its limit", proxied, create("busy", "guess"), `"guess"`, nil},
		{"no such mode, agent at its limit", proxied, create("busy", ""), full, count},
		{"no such mode, approved loop", proxied, retry, "approved loops cannot be retried", append([]string{source}, count...)},
		{"mode not known, unknown gate mode", "", create("idle", "guess"), `"guess"`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withConvergenceSettleBudget(t, stopSweepWait)
			dir := t.TempDir()
			if tc.metadata != "" {
				if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(tc.metadata), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bd := &bdStandIn{}
			for _, b := range allBeads(t, seedQueuedCommandLoops(t)) {
				bd.add(b)
			}
			cr, _ := setupConvergenceRuntime(t)
			cached := beads.NewCachingStoreForTest(beads.NewBdStore(dir, bd.run), nil)
			cr.convScopes[""] = cr.newConvergenceScope("", wrapStoreWithBeadPolicies(cached, cr.cfg), cr.cityPath, []string{sharedTestFormulaDir}, false)
			tc.req.replyCh = make(chan convergenceReply, 1)

			cr.settleConvergenceRequests(tc.req)
			if reply := <-tc.req.replyCh; !strings.Contains(reply.Error, tc.want) {
				t.Errorf("answered %q, want an error with %q", reply.Error, tc.want)
			}
			cr.convergenceSettling.end()
			if !slices.Equal(bd.calls, tc.calls) {
				t.Errorf("bd was asked\n     %s\nwant %s", strings.Join(bd.calls, "\n     "), strings.Join(tc.calls, "\n     "))
			}
		})
	}
}

// TestStoppedCityCountsTheLoopsInItsCache is a command queued in a city that stops
// before it has indexed its loops, on a bd store without a strict read-only mode.
// gc's cache holds every open bead of that store, so the loops are counted there:
// the limit goes first, as ever, and bd is run only for a loop that has ended,
// which the cache does not hold. A cache that holds a part, or is not sure of a
// bead, counts nothing.
func TestStoppedCityCountsTheLoopsInItsCache(t *testing.T) {
	const full = "per-agent limit reached (2/2 active loops)"
	create := func(target, gateMode string) convergenceRequest {
		return convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
			"formula": "test-formula", "target": target, "gate_mode": gateMode,
		}}
	}
	retry := func(id string) convergenceRequest {
		return convergenceRequest{Command: "retry", BeadID: id, User: "someone"}
	}
	const whole, part, unsure = "whole", "holds a part", "not sure of a bead"
	for _, tc := range []struct {
		name   string
		cache  string
		forced bool
		req    convergenceRequest
		want   string
		source string // the one loop that bd is asked for
	}{
		{"unknown gate mode, agent at its limit", whole, false, create("busy", "guess"), full, ""},
		{"unknown gate mode", whole, false, create("idle", "guess"), `"guess"`, ""},
		{"nothing wrong", whole, false, create("idle", ""), convergenceStoppingReply, ""},
		{"active source, agent at its limit", whole, false, retry("gc-active"), full, ""},
		{"waiting source", whole, false, retry("gc-waiting"), `state is "waiting_manual", expected "terminated"`, ""},
		{"ended source, agent at its limit", whole, false, retry("gc-failed-busy"), full, "gc-failed-busy"},
		{"forced stop, unknown gate mode, agent at its limit", whole, true, create("busy", "guess"), full, ""},
		{"unknown gate mode, agent at its limit", part, false, create("busy", "guess"), `"guess"`, ""},
		{"unknown gate mode, agent at its limit", unsure, false, create("busy", "guess"), `"guess"`, ""},
	} {
		t.Run("cache "+tc.cache+"/"+tc.name, func(t *testing.T) {
			withConvergenceSettleBudget(t, stopSweepWait)
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"proxied-server"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			bd := &bdStandIn{}
			for _, b := range allBeads(t, seedQueuedCommandLoops(t)) {
				bd.add(b)
			}
			cached := beads.NewCachingStoreForTest(beads.NewBdStore(dir, bd.run), nil)
			prime := func() error { return cached.Prime(t.Context()) }
			if tc.cache == part {
				prime = cached.PrimeActive
			}
			if err := prime(); err != nil {
				t.Fatalf("priming the cache: %v", err)
			}
			if _, ok := cached.CachedList(beads.ListQuery{AllowScan: true, TierMode: beads.TierBoth}); ok != (tc.cache != part) {
				t.Fatalf("the primed cache holds every open bead: %t, want %t; bd was asked\n     %s", ok, !ok, strings.Join(bd.calls, "\n     "))
			}
			if tc.cache == unsure {
				bd.failUpdates = true
				if err := cached.SetMetadataBatch("gc-waiting", map[string]string{"note": "lost"}); err == nil {
					t.Fatal("the write that leaves the cache unsure did not fail")
				}
			}
			cr, _ := setupConvergenceRuntime(t)
			cr.convScopes[""] = cr.newConvergenceScope("", wrapStoreWithBeadPolicies(cached, cr.cfg), cr.cityPath, []string{sharedTestFormulaDir}, false)
			cr.forceStopShutdown = &atomic.Bool{}
			cr.forceStopShutdown.Store(tc.forced)
			tc.req.replyCh = make(chan convergenceReply, 1)
			var want []string
			if tc.source != "" {
				want = []string{"list --json --all --include-infra --include-gates --include-templates --limit 0 --id " + tc.source}
			}
			before := len(bd.calls)

			cr.settleConvergenceRequests(tc.req)
			if reply := <-tc.req.replyCh; !strings.Contains(reply.Error, tc.want) {
				t.Errorf("answered %q, want an error with %q", reply.Error, tc.want)
			}
			cr.convergenceSettling.end()
			if calls := bd.calls[before:]; !slices.Equal(calls, want) {
				t.Errorf("bd was asked\n     %s\nwant %s", strings.Join(calls, "\n     "), strings.Join(want, "\n     "))
			}
		})
	}
}

// TestForcedStopRefusesAWorkFormulaInTheGraphStore is a create queued in a city
// whose loops live in a store for graph beads only, with a formula that makes
// work beads. Its refusal needs no store.
func TestForcedStopRefusesAWorkFormulaInTheGraphStore(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	cr.convScopes[""] = cr.newConvergenceScope("", beads.NewMemStore(), cr.cityPath, []string{sharedTestFormulaDir}, true)
	cr.forceStopShutdown = &atomic.Bool{}
	cr.forceStopShutdown.Store(true)
	req := convergenceRequest{
		Command: "create", User: "someone", Params: map[string]string{"formula": "test-formula", "target": "idle"},
		replyCh: make(chan convergenceReply, 1),
	}

	cr.settleConvergenceRequests(req)
	if reply, want := <-req.replyCh, "compiles to work-class beads"; !strings.Contains(reply.Error, want) {
		t.Errorf("answered %q, want an error with %q", reply.Error, want)
	}
}

// TestCheckOfAQueuedCommandLeavesNoTrace is a retry queued as the city stops,
// of a loop that ended without the cache's knowledge. The check of the command
// reads the ended loop, and nothing else learns of it: gc publishes no
// bead.closed, and on a bd store it runs no bd show, which would make the loop
// the ticket that a later bd command without an id acts on.
func TestCheckOfAQueuedCommandLeavesNoTrace(t *testing.T) {
	const refusal = "approved loops cannot be retried"
	settleRetry := func(t *testing.T, store beads.Store, id string) {
		t.Helper()
		withConvergenceSettleBudget(t, stopSweepWait)
		cr, _ := setupConvergenceRuntime(t)
		cr.standaloneCityStore = store
		cr.convScopes[""] = cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false)
		req := convergenceRequest{Command: "retry", BeadID: id, User: "someone", replyCh: make(chan convergenceReply, 1)}
		cr.settleConvergenceRequests(req)
		if reply := <-req.replyCh; !strings.Contains(reply.Error, refusal) {
			t.Errorf("answered %q, want an error with %q", reply.Error, refusal)
		}
	}

	t.Run("bd store", func(t *testing.T) {
		row, err := json.Marshal([]map[string]any{{
			"id": "gc-ended", "title": "ended", "status": "closed", "issue_type": "convergence",
			"created_at": "2026-01-02T03:04:05Z",
			"metadata": map[string]string{
				convergence.FieldState:          convergence.StateTerminated,
				convergence.FieldTerminalReason: convergence.TerminalApproved,
				convergence.FieldTarget:         "idle",
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var calls []string
		bd := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			call := strings.Join(args, " ")
			calls = append(calls, call)
			if strings.Contains(call, "gc-ended") {
				return row, nil
			}
			return []byte("[]"), nil
		})
		cached := beads.NewCachingStoreForTest(bd, nil)
		settleRetry(t, wrapStoreWithBeadPolicies(cached, &config.City{}), "gc-ended")

		mu.Lock()
		defer mu.Unlock()
		if len(calls) == 0 {
			t.Error("the check did not read the loop")
		}
		for _, call := range calls {
			if slices.Contains(strings.Fields(call), "show") {
				t.Errorf("the check ran bd %s; all its calls: %q", call, calls)
			}
		}
	})

	t.Run("cache with a stale row", func(t *testing.T) {
		backing := &halfWrittenStore{Store: seedQueuedCommandLoops(t)}
		var mu sync.Mutex
		var published []string
		cached := beads.NewCachingStoreForTest(backing, func(eventType, id string, _ json.RawMessage) {
			mu.Lock()
			defer mu.Unlock()
			published = append(published, eventType+" "+id)
		})
		if err := cached.Prime(t.Context()); err != nil {
			t.Fatalf("priming the cache: %v", err)
		}
		if err := cached.SetMetadataBatch("gc-waiting", map[string]string{"note": "stale"}); !errors.Is(err, errHalfWritten) {
			t.Fatalf("the write that makes the cached row stale: %v", err)
		}
		if err := backing.Store.SetMetadataBatch("gc-waiting", map[string]string{
			convergence.FieldState:          convergence.StateTerminated,
			convergence.FieldTerminalReason: convergence.TerminalApproved,
		}); err != nil {
			t.Fatal(err)
		}
		if err := backing.Close("gc-waiting"); err != nil {
			t.Fatal(err)
		}
		settleRetry(t, wrapStoreWithBeadPolicies(cached, &config.City{}), "gc-waiting")

		mu.Lock()
		defer mu.Unlock()
		if len(published) != 0 {
			t.Errorf("the check published %q, want nothing", published)
		}
	})
}

var errHalfWritten = errors.New("injected write failure")

// halfWrittenStore fails every metadata batch, so that a cache over it does not
// know what the bead holds.
type halfWrittenStore struct{ beads.Store }

func (halfWrittenStore) SetMetadataBatch(string, map[string]string) error { return errHalfWritten }

// TestStoppedCityWithoutConvergence is a command queued in a city that has no
// convergence scopes: one that ended before it set them up can take the command
// later, one without a bead store never can.
func TestStoppedCityWithoutConvergence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store beads.Store
		want  string
	}{
		{"not set up yet", beads.NewMemStore(), convergenceUncheckedReply},
		{"no bead store", nil, errNoConvergence.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withConvergenceSettleBudget(t, stopSweepWait)
			cr, _ := setupConvergenceRuntime(t)
			cr.convScopes = nil
			cr.standaloneCityStore = tc.store
			replies := make(chan convergenceReply, 1)
			cr.settleConvergenceRequests(convergenceRequest{Command: "approve", BeadID: "gc-loop", replyCh: replies})
			if reply := <-replies; reply.Error != tc.want {
				t.Errorf("answered %q, want %q", reply.Error, tc.want)
			}
		})
	}
}

// TestInterruptedReconcileKeepsTheAgentLimit is a command that would start one
// more loop for an agent at its limit, taken up after a reconcile that did not
// get to fill the scope's index: the city was stopped inside it, or the loops
// could not be listed. The limit holds, and the scope's next reconcile fills
// the index as ever.
func TestInterruptedReconcileKeepsTheAgentLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stopped bool // the stop comes in the reconcile's first read of a loop
	}{
		{"city stopped", true},
		{"loops not listed", false},
	} {
		for _, req := range []convergenceRequest{
			{Command: "create", Params: map[string]string{"formula": "test-formula", "target": "busy"}},
			{Command: "retry", BeadID: "gc-failed-busy"},
		} {
			t.Run(tc.name+"/"+req.Command, func(t *testing.T) {
				t.Setenv(fsPressureThresholdEnv, "100")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				backing := seedQueuedCommandLoops(t)
				cr, _ := setupConvergenceRuntime(t)
				useConvergenceStore(t, cr, newStopLoopStore(backing, "Get", "gc-", false, cancel))
				scope := hqScope(t, cr)
				scope.needsStartupReconcile = true
				if !tc.stopped {
					scope.store = convergenceListErrorStore{Store: backing, err: errors.New("injected list failure")}
				}

				tickOnce(ctx, cr)

				if stopped := ctx.Err() != nil; stopped != tc.stopped || !scope.needsStartupReconcile {
					t.Fatalf("after the tick: stopped %t, marked for a reconcile %t; want %t and true", stopped, scope.needsStartupReconcile, tc.stopped)
				}
				before := beadLines(t, backing)
				if reply := cr.handleConvergenceRequest(ctx, req); !strings.Contains(reply.Error, "per-agent limit reached (2/2 active loops)") {
					t.Errorf("answered (%q, %s), want the refusal of the limit", reply.Error, reply.Result)
				}
				if after := beadLines(t, backing); !slices.Equal(after, before) {
					t.Errorf("the command changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
				}

				scope.store = backing
				cr.convergenceTick(t.Context())
				if scope.needsStartupReconcile {
					t.Error("the scope is still marked after a whole reconcile")
				}
				want := map[string]string{"gc-active": "busy", "gc-due": "busy", "gc-waiting": "free", "gc-waiting-no-formula": "other"}
				if got := scope.adapter.activeIndex; !maps.Equal(got, want) {
					t.Errorf("the next reconcile filled the index with %v, want %v", got, want)
				}
			})
		}
	}
}

// TestFailingListingKeepsTheCommandsOwnRefusal is a running city whose store
// answers for one bead and fails every listing, so that the scope's index is
// not filled and an agent's loops cannot be counted. A command that is wrong in
// itself is refused for that. One with nothing wrong in it is not carried out
// while the count is unknown.
func TestFailingListingKeepsTheCommandsOwnRefusal(t *testing.T) {
	const uncounted = "checking concurrency limits: injected list failure"
	create := func(more map[string]string) convergenceRequest {
		params := map[string]string{"formula": "test-formula", "target": "idle"}
		maps.Copy(params, more)
		return convergenceRequest{Command: "create", User: "someone", Params: params}
	}
	retry := func(id string) convergenceRequest {
		return convergenceRequest{Command: "retry", BeadID: id, User: "someone"}
	}
	for _, tc := range []struct {
		name string
		req  convergenceRequest
		want string
	}{
		{"create with an unknown gate mode", create(map[string]string{"gate_mode": "guess"}), `"guess"`},
		{"create with an unknown trigger", create(map[string]string{"trigger": "guess"}), `"guess"`},
		{"create without a formula", create(map[string]string{"formula": ""}), "formula is required"},
		{"retry of an approved loop", retry("gc-approved"), "approved loops cannot be retried"},
		{"retry of a loop that has not ended", retry("gc-waiting"), `state is "waiting_manual", expected "terminated"`},
		{"retry of a loop with an unknown gate mode", retry("gc-failed-bad-gate"), "has invalid gate config"},
		{"create with nothing wrong", create(nil), uncounted},
		{"retry with nothing wrong", retry("gc-failed"), uncounted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbidAccountLookup(t)
			t.Setenv(fsPressureThresholdEnv, "100")
			backing := seedQueuedCommandLoops(t)
			store := convergenceListErrorStore{Store: backing, err: errors.New("injected list failure")}
			cr, _ := setupConvergenceRuntime(t)
			cr.standaloneCityStore = store
			cr.convScopes[""] = cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false)
			cr.convergenceStartupReconcile(t.Context())
			if !hqScope(t, cr).needsStartupReconcile {
				t.Fatal("the reconcile did not fail with the listing")
			}
			before := beadLines(t, backing)

			if reply := cr.handleConvergenceRequest(t.Context(), tc.req); !strings.Contains(reply.Error, tc.want) {
				t.Errorf("answered (%q, %s), want an error with %q", reply.Error, reply.Result, tc.want)
			}
			if after := beadLines(t, backing); !slices.Equal(after, before) {
				t.Errorf("the command changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
			}
		})
	}
}

// TestCityStopInTheCleanupsLastTicket is a stop that leaves the cleanup nothing
// to skip: the pass ran whole, and the log and the tick's trace say so.
func TestCityStopInTheCleanupsLastTicket(t *testing.T) {
	t.Setenv(fsPressureThresholdEnv, "100")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readMail := makeGCMessageWisp("read-mail", time.Now().Add(-stopLoopCleanupTTL-time.Hour), map[string]string{mail.ReadMetadataKey: "true"})
	store := newStopLoopStore(beads.NewMemStoreFrom(0, []beads.Bead{readMail}, nil), "Delete", readMail.ID, false, cancel)
	cr := newReapTickRuntime(t.TempDir(), &config.City{}, beads.NewMemStore(), io.Discard)
	cr.standaloneCityStore = store
	cr.wg = newWispGC(time.Hour, stopLoopCleanupTTL, stopLoopCleanupTTL)
	cr.trace = newSessionReconcilerTracer(cr.cityPath, cr.cityName, io.Discard)
	var logged bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(prevLog)

	tickOnce(ctx, cr)
	log.SetOutput(prevLog)

	if handled, _ := store.counts(); handled != 1 {
		t.Fatalf("the cleanup deleted %d messages, want 1", handled)
	}
	if got, want := passEnds(t, cr)["wisp_gc"], (passEnd{true, TraceOutcomeComplete}); got != want {
		t.Errorf("the tick's trace has the cleanup end as %+v, want %+v", got, want)
	}
	if strings.Contains(logged.String(), "ordered to stop") {
		t.Errorf("a cleanup that ran whole says that the stop cut its counts short:\n%s", logged.String())
	}
}

// TestCityStopInTheCleanupsLastPermittedTicket is a stop during a deletion in a
// sweep that may delete only so many tickets in one pass. When that was the
// last one it might delete, the stop kept it from nothing: the pass ran whole.
// When it was not, the pass was cut short.
func TestCityStopInTheCleanupsLastPermittedTicket(t *testing.T) {
	const tickets = 3
	for _, sweep := range []string{"orphans", "sessions"} {
		for _, batchCap := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/cap=%d", sweep, batchCap), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				now := time.Now()
				var seed []beads.Bead
				for i := 1; i <= tickets; i++ {
					id := fmt.Sprintf("last-%02d", i)
					if sweep == "sessions" {
						seed = append(seed, closedSessionPurgeBead(id, "session", now.Add(-2*infraSessionPurgeAgeDefault)))
					} else {
						seed = append(seed, makeGCOrphanWisp(id, now.Add(-stopLoopCleanupTTL-time.Hour), "gone-root"))
					}
				}
				store := newStopLoopStore(beads.NewMemStoreFrom(0, seed, nil), "Delete", "last-", false, cancel)
				graph, ledger := beads.GraphStore{Store: store}, beads.SessionStore{}
				if sweep == "sessions" {
					t.Setenv("GC_INFRA_SESSION_PURGE_AGE", "")
					prev := wispGCSessionPurgeBatchCap
					wispGCSessionPurgeBatchCap = batchCap
					t.Cleanup(func() { wispGCSessionPurgeBatchCap = prev })
					graph, ledger = beads.GraphStore{Store: beads.NewMemStore()}, beads.SessionStore{Store: store}
				} else {
					withReapOrphansEnforced(t, true)
					withReapOrphanBatchCap(t, batchCap)
				}
				var logged bytes.Buffer
				prevLog := log.Writer()
				log.SetOutput(&logged)
				defer log.SetOutput(prevLog)

				pass := newTickPass(ctx)
				purged, err := newWispGC(time.Hour, stopLoopCleanupTTL, 0).runGC(pass, graph, ledger, beads.MailStore{}, now)
				log.SetOutput(prevLog)

				if handled, _ := store.counts(); purged != 1 || handled != 1 || err != nil || ctx.Err() == nil {
					t.Fatalf("runGC = (%d, %v) with %d deletions, stop %v; want one deletion with the stop in it", purged, err, handled, ctx.Err())
				}
				want, wantLine := TraceOutcomeComplete, false
				if batchCap > 1 {
					want, wantLine = TraceOutcomePartial, true
				}
				if got := pass.outcome(); got != want {
					t.Errorf("the pass ends as %s, want %s", got, want)
				}
				if line := strings.Contains(logged.String(), "ordered to stop"); line != wantLine {
					t.Errorf("the log says that the stop cut the pass short: %t, want %t:\n%s", line, wantLine, logged.String())
				}
			})
		}
	}
}

// passEnd is how the trace says that a pass of the tick ended.
type passEnd struct {
	stopped bool             // the city had been ordered to stop by then
	outcome TraceOutcomeCode // whether that cut the pass itself short
}

// passEnds reads back the trace of cr's tick and returns its passes by name.
func passEnds(t *testing.T, cr *CityRuntime) map[string]passEnd {
	t.Helper()
	if err := cr.trace.Close(); err != nil {
		t.Fatalf("closing the trace: %v", err)
	}
	records, err := ReadTraceRecords(traceCityRuntimeDir(cr.cityPath), TraceFilter{})
	if err != nil {
		t.Fatalf("reading the trace: %v", err)
	}
	ends := make(map[string]passEnd)
	for _, r := range records {
		if name, ok := r.Fields["operation_name"].(string); ok {
			ends[name] = passEnd{r.Fields["stopped"] == true, r.OutcomeCode}
		}
	}
	return ends
}

// TestCityStopLeavesTheSessionPurge is the cleanup's one loop over a store of
// its own, the relocated session ledger. A stop that lands while it deletes one
// closed session leaves the others, and the purge's place is after that one.
func TestCityStopLeavesTheSessionPurge(t *testing.T) {
	t.Setenv("GC_INFRA_SESSION_PURGE_AGE", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	var closed []beads.Bead
	for i := 1; i <= stopLoopTickets; i++ {
		at := now.Add(-2*infraSessionPurgeAgeDefault + time.Duration(i)*time.Minute)
		closed = append(closed, closedSessionPurgeBead(fmt.Sprintf("gcs-%02d", i), "session", at))
	}
	ledger := newStopLoopStore(beads.NewMemStoreFrom(0, closed, nil), "Delete", "gcs-", false, cancel)
	wg := newWispGC(time.Hour, stopLoopCleanupTTL, 0)

	purged, err := wg.runGC(ctx, beads.GraphStore{Store: beads.NewMemStore()}, beads.SessionStore{Store: ledger}, beads.MailStore{}, now)
	if err != nil {
		t.Errorf("runGC: %v", err)
	}
	if handled, _ := ledger.counts(); handled != 1 || purged != 1 {
		t.Errorf("the purge handled %d of %d sessions and reported %d, want 1 and 1 (the one in hand at the stop)", handled, stopLoopTickets, purged)
	}
	if at := wg.(*memoryWispGC).sessionPurgeCursor; at == nil || at.ID != "gcs-01" {
		t.Errorf("the purge would resume after %+v, want after gcs-01", at)
	}

	// Stopped before it looks at any session, the purge has not moved.
	place := &beads.SeekBoundary{CreatedAt: closed[4].CreatedAt, ID: closed[4].ID}
	purged, next, err := purgeClosedInfraSessionsPage(ctx, ledger, now, infraSessionPurgeAgeDefault, 0, 0, place)
	if purged != 0 || err != nil || next != place {
		t.Errorf("a purge begun after the stop = (%d, %+v, %v), want its place %+v kept", purged, next, err, place)
	}
}

// TestStoppedCityBeginsNoWispCleanup is the order that comes earlier in the
// same tick: a due cleanup asks the store nothing and is still due.
func TestStoppedCityBeginsNoWispCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	store := newStopLoopStore(seedStopLoopCleanup(now), "", "", false, cancel)
	wg := newWispGC(time.Hour, stopLoopCleanupTTL, stopLoopCleanupTTL)
	store.order()

	purged, err := wg.runGC(ctx, beads.GraphStore{Store: store}, beads.SessionStore{Store: store}, beads.MailStore{Store: store}, now)
	if purged != 0 || err != nil {
		t.Errorf("runGC after the stop = (%d, %v), want (0, nil)", purged, err)
	}
	if _, lateCalls := store.counts(); lateCalls != 0 {
		t.Errorf("the cleanup made %d store calls after the stop, want 0", lateCalls)
	}
	if !wg.shouldRun(now) {
		t.Error("a cleanup that did not run counts as run")
	}
}

// TestCityStopSkipsTheSessionPurge is a stop in the last sweep before the
// session ledger's, with both on a store that is gone: the ledger is not asked.
func TestCityStopSkipsTheSessionPurge(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	store := newStopLoopStore(seedStopLoopCleanup(now), "Get", "gone-root-", true, cancel)
	wg := newWispGC(time.Hour, stopLoopCleanupTTL, 0)

	if _, err := wg.runGC(ctx, beads.GraphStore{Store: store}, beads.SessionStore{Store: store}, beads.MailStore{}, now); !errors.Is(err, errStopLoopStoreGone) {
		t.Errorf("runGC = %v, want the failed read in hand at the stop", err)
	}
	if handled, lateCalls := store.counts(); handled != 1 || lateCalls != 0 {
		t.Errorf("the cleanup handled %d orphans and made %d store calls after the stop, want 1 and 0", handled, lateCalls)
	}
}

// recorderFunc is an events.Recorder that is only its Record.
type recorderFunc func(events.Event)

func (f recorderFunc) Record(e events.Event) { f(e) }

// ticketReads records the tickets a loop reads by id.
type ticketReads struct {
	beads.Store
	read map[string]struct{}
}

func (s ticketReads) Get(id string) (beads.Bead, error) {
	s.read[id] = struct{}{}
	return s.Store.Get(id)
}

// TestCityStopLeavesTheWorktreeReaper is a city ordered to stop while its tick
// is partway through the closed-bead worktree reaper, which the city switched
// on. What was removed stays removed, no further ticket is read, no further
// worktree is removed, and none is reported as protected when all that was
// wrong with it is that the city stopped.
func TestCityStopLeavesTheWorktreeReaper(t *testing.T) {
	const worktrees = 3
	for _, tc := range []struct {
		name        string
		worktrees   int
		op, prefix  string // the store call the stop lands in; none for a stop on the first removal
		gone        bool
		wantReads   int
		wantRemoved int
		wantWhole   bool
	}{
		{name: "reading a ticket", worktrees: worktrees, op: "Get", prefix: "ga-stop", wantReads: 1},
		{name: "reading a ticket, store gone", worktrees: worktrees, op: "Get", prefix: "ga-stop", gone: true, wantReads: 1},
		{name: "reading the last ticket", worktrees: 1, op: "Get", prefix: "ga-stop", wantReads: 1},
		{name: "looking for borrowers, store gone", worktrees: worktrees, op: "List", gone: true, wantReads: worktrees},
		{name: "removing a worktree", worktrees: worktrees, wantReads: worktrees, wantRemoved: 1},
		{name: "removing the last worktree", worktrees: 1, wantReads: 1, wantRemoved: 1, wantWhole: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cityPath, rigRoot := initReapRig(t)
			var closed []beads.Bead
			var paths []string
			for i := 1; i <= tc.worktrees; i++ {
				id := fmt.Sprintf("ga-stop%02d", i)
				closed = append(closed, beads.Bead{ID: id, Status: "closed"})
				paths = append(paths, addClosedWorktree(t, rigRoot, cityPath, "builder", id))
			}
			t.Setenv(fsPressureThresholdEnv, "100")
			injectLiveness(t, liveWorktreeState{scanned: true})
			store := newStopLoopStore(beads.NewMemStoreFrom(1, closed, nil), tc.op, tc.prefix, tc.gone, cancel)
			tickets := ticketReads{Store: store, read: make(map[string]struct{})}

			cfg := reapTestConfig(rigRoot)
			enabled := true
			cfg.Daemon = config.DaemonConfig{AutoReapClosedBeadWorktrees: &enabled}
			var stderr bytes.Buffer
			cr := newReapTickRuntime(cityPath, cfg, tickets, &stderr)
			cr.trace = newSessionReconcilerTracer(cityPath, cr.cityName, io.Discard)
			cr.rec = recorderFunc(func(e events.Event) {
				if e.Type == events.BeadWorktreeReaped {
					store.order()
				}
			})

			tickOnce(ctx, cr)

			removed := 0
			for _, path := range paths {
				if _, err := os.Stat(path); os.IsNotExist(err) {
					removed++
				}
			}
			if removed != tc.wantRemoved {
				t.Errorf("the reaper removed %d worktrees, want %d", removed, tc.wantRemoved)
			}
			if len(tickets.read) != tc.wantReads {
				t.Errorf("the reaper read %d of %d tickets, want %d", len(tickets.read), tc.worktrees, tc.wantReads)
			}
			if _, lateCalls := store.counts(); lateCalls != 0 {
				t.Errorf("the reaper made %d store calls after the stop, want 0", lateCalls)
			}
			if strings.Contains(stderr.String(), "protecting") {
				t.Errorf("the reaper reported worktrees it had not judged when the stop came:\n%s", stderr.String())
			}
			ends := passEnds(t, cr)
			want := passEnd{true, TraceOutcomePartial}
			if tc.wantWhole {
				want.outcome = TraceOutcomeComplete
			}
			if got := ends["reap_closed_bead_worktrees"]; got != want {
				t.Errorf("the tick's trace has the reaper end as %+v, want %+v", got, want)
			}
			// The agent-home cleanup comes next and begins nothing.
			if got, want := ends["cleanup_agent_home_worktrees"], (passEnd{true, TraceOutcomeCanceled}); got != want {
				t.Errorf("the tick's trace has the agent-home cleanup end as %+v, want %+v", got, want)
			}
		})
	}
}

// TestCityStopLeavesTheReapersScans is a city ordered to stop inside one of the
// reaper's two bulk scans. The scan resolves no further path, and the reaper
// decides nothing from the part it had read.
func TestCityStopLeavesTheReapersScans(t *testing.T) {
	const worktrees, tickets = 3, 3
	const liveness = 1 + worktrees // the rig's main checkout is scanned too
	for _, tc := range []struct {
		name        string
		stopAt      int // the resolved path the stop lands in; 0 for none
		wantRemoved int
	}{
		{name: "no stop", wantRemoved: worktrees},
		{name: "looking for live worktrees", stopAt: 1},
		{name: "resolving the candidates", stopAt: liveness + 1},
		{name: "looking for borrowers", stopAt: liveness + worktrees + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cityPath, rigRoot := initReapRig(t)
			var seed []beads.Bead
			var paths []string
			for i := 1; i <= worktrees; i++ {
				id := fmt.Sprintf("ga-stop%02d", i)
				seed = append(seed, beads.Bead{ID: id, Status: "closed"})
				paths = append(paths, addClosedWorktree(t, rigRoot, cityPath, "builder", id))
			}
			for i := 1; i <= tickets; i++ {
				seed = append(seed, beads.Bead{ID: fmt.Sprintf("ga-open%02d", i), Status: "open", Metadata: map[string]string{
					beadmeta.WorkDirMetadataKey: filepath.Join(rigRoot, fmt.Sprintf("elsewhere-%02d", i)),
				}})
			}
			t.Setenv(fsPressureThresholdEnv, "100")
			injectLiveness(t, liveWorktreeState{scanned: true})
			resolved := 0
			prev := resolveScannedPath
			resolveScannedPath = func(path string) string {
				if resolved++; resolved == tc.stopAt {
					cancel()
				}
				return prev(path)
			}
			t.Cleanup(func() { resolveScannedPath = prev })

			cfg := reapTestConfig(rigRoot)
			enabled := true
			cfg.Daemon = config.DaemonConfig{AutoReapClosedBeadWorktrees: &enabled}
			var stderr bytes.Buffer
			cr := newReapTickRuntime(cityPath, cfg, beads.NewMemStoreFrom(1, seed, nil), &stderr)
			cr.trace = newSessionReconcilerTracer(cityPath, cr.cityName, io.Discard)
			skipped := 0
			cr.rec = recorderFunc(func(e events.Event) {
				if e.Type == events.BeadWorktreeReapSkipped {
					skipped++
				}
			})

			tickOnce(ctx, cr)

			wantResolved, wantEnd := tc.stopAt, passEnd{true, TraceOutcomePartial}
			if tc.stopAt == 0 {
				wantResolved, wantEnd = liveness+worktrees+tickets, passEnd{false, TraceOutcomeComplete}
			}
			if resolved != wantResolved {
				t.Errorf("the scans resolved %d paths, want %d (none after the stop)", resolved, wantResolved)
			}
			removed := 0
			for _, path := range paths {
				if _, err := os.Stat(path); os.IsNotExist(err) {
					removed++
				}
			}
			if removed != tc.wantRemoved {
				t.Errorf("the reaper removed %d worktrees, want %d", removed, tc.wantRemoved)
			}
			if skipped != 0 {
				t.Errorf("the reaper reported %d worktrees as protected, want none", skipped)
			}
			if tc.stopAt != 0 && strings.Contains(stderr.String(), "reapClosedBeadWorktrees") {
				t.Errorf("the reaper has something to say about a scan the stop cut short:\n%s", stderr.String())
			}
			if got := passEnds(t, cr)["reap_closed_bead_worktrees"]; got != wantEnd {
				t.Errorf("the tick's trace has the reaper end as %+v, want %+v", got, wantEnd)
			}
		})
	}
}

// TestStoppedCityBeginsNoWorktreeReaper is the order that comes earlier in the
// same tick: the reaper does not scan the host's processes, which can take it
// longer than the city's whole grace.
func TestStoppedCityBeginsNoWorktreeReaper(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	scans := 0
	prev := collectLiveWorktreeStateFn
	collectLiveWorktreeStateFn = func() liveWorktreeState {
		scans++
		return liveWorktreeState{scanned: true}
	}
	t.Cleanup(func() { collectLiveWorktreeStateFn = prev })
	rigs := map[string]beads.Store{reapTestRigName: beads.NewMemStore()}

	report := reapClosedBeadWorktrees(ctx, t.TempDir(), reapTestConfig(t.TempDir()), rigs, nil, false, events.Discard, nil, io.Discard)
	if scans != 0 || len(report.Reaped)+len(report.Protected) != 0 {
		t.Errorf("a reaper begun after the stop scanned the processes %d time(s) and reported %+v, want neither", scans, report)
	}
}

// TestCityStopLeavesTheAgentHomeCleanup is the reaper's other half, which runs
// right after it when reaping is switched on: a stop that lands while it reads
// one agent home's ticket leaves the other homes as they are.
func TestCityStopLeavesTheAgentHomeCleanup(t *testing.T) {
	const rig = "ga-rig"
	homes := []string{"alpha", "bravo", "charlie"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cityPath := t.TempDir()
	enabled := true
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test", Prefix: "ga"},
		Daemon:    config.DaemonConfig{AutoReapClosedBeadWorktrees: &enabled},
	}
	var closed []beads.Bead
	var markers []string
	for i, home := range homes {
		cfg.Agents = append(cfg.Agents, config.Agent{Name: home, Dir: rig})
		closed = append(closed, beads.Bead{ID: fmt.Sprintf("ga-stop%02d", i+1), Status: "closed"})
		marker := filepath.Join(cityPath, ".gc", "worktrees", rig, home, worktreeStaleFileName)
		if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
			t.Fatalf("create home %s: %v", home, err)
		}
		if err := os.WriteFile(marker, []byte("stale\n"), 0o644); err != nil {
			t.Fatalf("mark home %s stale: %v", home, err)
		}
		markers = append(markers, marker)
	}
	orig := newAgentWorktreeGitProbe
	t.Cleanup(func() { newAgentWorktreeGitProbe = orig })
	newAgentWorktreeGitProbe = func(path string) agentWorktreeGitProbe {
		i := slices.Index(homes, filepath.Base(path))
		return &fakeAgentWorktreeGit{isRepo: true, currentBranch: closed[i].ID, defaultBranch: "main"}
	}
	t.Setenv(fsPressureThresholdEnv, "100")
	injectLiveness(t, liveWorktreeState{scanned: true})
	store := newStopLoopStore(beads.NewMemStoreFrom(1, closed, nil), "Get", "ga-stop", false, cancel)
	cr := newReapTickRuntime(cityPath, cfg, store, io.Discard)
	cr.standaloneRigStores = map[string]beads.Store{rig: store}
	cr.trace = newSessionReconcilerTracer(cityPath, cr.cityName, io.Discard)

	tickOnce(ctx, cr)

	if handled, _ := store.counts(); handled != 1 {
		t.Errorf("the cleanup read %d of %d agent homes' tickets, want 1 (the one in hand at the stop)", handled, len(homes))
	}
	reset := 0
	for _, marker := range markers {
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			reset++
		}
	}
	if reset != 1 {
		t.Errorf("the cleanup reset %d of %d agent homes, want 1 (the one in hand at the stop)", reset, len(homes))
	}
	ends := passEnds(t, cr)
	if got, want := ends["reap_closed_bead_worktrees"], (passEnd{false, TraceOutcomeComplete}); got != want {
		t.Errorf("the tick's trace has the reaper before the stop end as %+v, want %+v", got, want)
	}
	if got, want := ends["cleanup_agent_home_worktrees"], (passEnd{true, TraceOutcomePartial}); got != want {
		t.Errorf("the tick's trace has the agent-home cleanup end as %+v, want %+v", got, want)
	}
}

// TestStopOrderRefusesRecovery is the time between a city's stop order and the
// stop of its bead provider, up to the city's whole shutdown budget. A store
// read that finds the managed Dolt server gone in that time must not start it
// again, on either recovery path, and a recovery the order overtakes during
// its probe must not go on. Reads themselves still run: the stop's own
// bookkeeping needs the store. TestControllerShutdown and
// TestSupervisorBootPhasesCoverEveryPostPrepareStep stop a whole city of each
// hosting and pin that its stop is recorded as an order.
func TestStopOrderRefusesRecovery(t *testing.T) {
	prevNow, prevCD := providerRecoverNow, providerRecoverCooldown
	providerRecoverCooldown = func() time.Duration { return 0 }
	t.Cleanup(func() { providerRecoverNow, providerRecoverCooldown = prevNow, prevCD })
	recovers := func(t *testing.T, opsFile string) int {
		t.Helper()
		_, n := countOps(readProviderOps(t, opsFile), "health", "recover")
		return n
	}

	t.Run("bd retry path", func(t *testing.T) {
		t.Setenv("GC_BEADS", "bd")
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
		origRunner := beadsExecCommandRunnerWithEnv
		origRecover := recoverManagedBDCommand
		origSleep := bdCommandRetrySleep
		t.Cleanup(func() {
			beadsExecCommandRunnerWithEnv = origRunner
			recoverManagedBDCommand = origRecover
			bdCommandRetrySleep = origSleep
		})
		var attempts, recoverCalls int
		beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner {
			return func(string, string, ...string) ([]byte, error) {
				attempts++
				return nil, errors.New("dial tcp 127.0.0.1:3307: connect: connection refused")
			}
		}
		recoverManagedBDCommand = func(string) error {
			recoverCalls++
			return nil
		}
		bdCommandRetrySleep = func(time.Duration) {}
		runner := bdCommandRunnerWithManagedRetry(cityPath, func(string) map[string]string {
			return map[string]string{"GC_DOLT_PORT": "3307"}
		})

		_, cancel := newCityContext(cityPath)
		cancel()
		if _, err := runner(cityPath, "bd", "show", "gc-1", "--json"); err == nil {
			t.Fatal("runner error = nil, want the connection failure")
		}
		if attempts != 1 {
			t.Errorf("bd ran %d times for a read after the stop order, want 1: the store is still read, and not retried", attempts)
		}
		if recoverCalls != 0 {
			t.Errorf("a read after the stop order started %d recoveries, want 0", recoverCalls)
		}
	})

	t.Run("health path", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		opsFile := writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })

		_, cancel := newCityContext(cityPath)
		cancel()
		if err := healthBeadsProvider(cityPath); !errors.Is(err, errBeadsProviderStopping) {
			t.Errorf("healthBeadsProvider() after the stop order = %v, want errBeadsProviderStopping", err)
		}
		if err := recoverUnhealthyProviderOwnedScopes(t.Context(), cityPath, []string{cityPath}); !errors.Is(err, errBeadsProviderStopping) {
			t.Errorf("a provider-owned scope's recovery after the stop order = %v, want errBeadsProviderStopping", err)
		}
		// A native store's read that lost its server reopens the store with the
		// environment resolved here. Resolved without a server, the reopen
		// fails to dial, which the read takes for a server about to come back
		// and retries for a minute and a half. The refusal ends the read.
		cfg := &config.City{Workspace: config.Workspace{Name: "demo"}}
		if _, err := nativeDoltOpenEnvForScopeContext(t.Context(), cityPath, cfg, cityPath); !errors.Is(err, errBeadsProviderStopping) {
			t.Errorf("a native reopen's environment after the stop order = %v, want errBeadsProviderStopping", err)
		}
		latchBeadsProviderStopped(cityPath)
		if _, err := nativeDoltOpenEnvForScopeContext(t.Context(), cityPath, cfg, cityPath); !errors.Is(err, errBeadsProviderStopped) {
			t.Errorf("a native reopen's environment after the provider's stop = %v, want errBeadsProviderStopped", err)
		}
		if got := recovers(t, opsFile); got != 0 {
			t.Errorf("the health path ran %d recover(s) after the stop order, want 0", got)
		}

		// The city's next run is not the one that was ordered to stop.
		clearBeadsProviderStopped(cityPath)
		_, cancelNext := newCityContext(cityPath)
		defer cancelNext()
		_ = healthBeadsProvider(cityPath)
		if got := recovers(t, opsFile); got != 1 {
			t.Errorf("the city's next run ran %d recover(s) for its failed health, want 1", got)
		}

		// The earlier run's cancel may be called once more, by its forced stop
		// or a late socket request. That orders nothing of the next run.
		cancel()
		_ = healthBeadsProvider(cityPath)
		if got := recovers(t, opsFile); got != 2 {
			t.Errorf("recoveries = %d after the earlier run's cancel was called again, want 2: it stopped the recovery of a running city", got)
		}
	})

	// A config reload runs the bead store lifecycle too. One the order
	// overtakes, or that retries a start the stop ended, must neither start
	// the provider nor reopen what the stop closed.
	t.Run("config reload in flight at the order", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		opsFile := writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
		cfg := &config.City{Workspace: config.Workspace{Name: "demo"}}
		_, cancel := newCityContext(cityPath)
		cancel()
		reload := func(when string) {
			t.Helper()
			err := cityRuntimeStartBeadsLifecycle(cityPath, "demo", cfg, io.Discard)
			if !errors.Is(err, errBeadsProviderStopping) {
				t.Errorf("the reload's lifecycle %s = %v, want errBeadsProviderStopping", when, err)
			}
			if isRetryableManagedDoltLifecycleError(err) {
				t.Errorf("the reload would retry its refusal %s: %v", when, err)
			}
			if err := healthBeadsProvider(cityPath); err == nil {
				t.Errorf("recovery is open again after the reload %s", when)
			}
		}
		reload("after the order")
		if err := shutdownBeadsProvider(cityPath); err != nil {
			t.Fatalf("shutdownBeadsProvider: %v", err)
		}
		reload("after the provider's stop")
		if !beadsProviderStopped(cityPath) {
			t.Error("the reload lifted the stop latch of a city ordered to stop")
		}
		if starts, recoveries := countOps(readProviderOps(t, opsFile), "start", "recover"); starts != 0 || recoveries != 0 {
			t.Errorf("provider ops: %d start(s), %d recover(s) after the stop order, want none", starts, recoveries)
		}
	})

	// A reload's start can wait for the provider slot behind another op, and
	// the order can come while it waits.
	t.Run("provider start waiting for its slot at the order", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		opsFile := writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
		_, cancel := newCityContext(cityPath)
		release, err := acquireProviderSemaphoreForOp(cityPath, "start")
		if err != nil {
			t.Fatalf("taking the provider slot: %v", err)
		}
		started := make(chan error, 1)
		go func() { started <- ensureBeadsProvider(cityPath) }()
		select {
		case err := <-started:
			release()
			t.Fatalf("the provider start did not wait for its slot (err: %v)", err)
		case <-time.After(stopSweepHeld):
		}
		cancel()
		release()
		select {
		case err := <-started:
			if !errors.Is(err, errBeadsProviderStopping) {
				t.Errorf("the start that waited through the stop order = %v, want errBeadsProviderStopping", err)
			}
		case <-time.After(hangBudget):
			t.Fatal("the provider start never returned")
		}
		if starts, _ := countOps(readProviderOps(t, opsFile), "start", "recover"); starts != 0 {
			t.Errorf("the provider was started %d time(s) after the stop order, want 0", starts)
		}
	})

	// The refusal is about the city's managed server. A rig served by another
	// one is still read and written until the stop is done.
	t.Run("rig with a server of its own", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
		writeRig := func(name, endpoint string) string {
			dir := filepath.Join(cityPath, name)
			if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			body := "issue_prefix: " + name + "\ngc.endpoint_status: verified\n" + endpoint
			if err := os.WriteFile(filepath.Join(dir, ".beads", "config.yaml"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			return dir
		}
		own := writeRig("own", "gc.endpoint_origin: explicit\ndolt.host: rig-db.example.com\ndolt.port: 3308\n")
		inherited := writeRig("inherited", "gc.endpoint_origin: inherited_city\n")
		cfg := &config.City{Workspace: config.Workspace{Name: "demo"}, Rigs: []config.Rig{{Name: "own", Path: own}, {Name: "inherited", Path: inherited}}}
		_, cancel := newCityContext(cityPath)
		cancel()

		env, err := bdRuntimeEnvForRigWithErrorRecoveryContext(t.Context(), cityPath, cfg, own, true)
		if err != nil || env["GC_DOLT_HOST"] != "rig-db.example.com" {
			t.Errorf("a rig with its own server resolved (%q, %v) after the city's stop order, want its server", env["GC_DOLT_HOST"], err)
		}
		if _, err := bdRuntimeEnvForRigWithErrorRecoveryContext(t.Context(), cityPath, cfg, inherited, true); !errors.Is(err, errBeadsProviderStopping) {
			t.Errorf("a rig on the city's server resolved with %v after the stop order, want errBeadsProviderStopping", err)
		}
	})

	t.Run("order during the probe", func(t *testing.T) {
		cityPath := t.TempDir()
		writeMinimalCityToml(t, cityPath)
		opsFile := writeStopLatchProviderFakes(t, cityPath)
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
		// The probe says it has begun and waits for the order to be given.
		probing, ordered := filepath.Join(t.TempDir(), "probing"), filepath.Join(t.TempDir(), "ordered")
		for _, fifo := range []string{probing, ordered} {
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("Mkfifo(%q): %v", fifo, err)
			}
		}
		script := gcBeadsBdScriptPath(cityPath)
		body, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		held := strings.Replace(string(body), "  health)\n", fmt.Sprintf("  health)\n    : > %q\n    read -r _ < %q || true\n", probing, ordered), 1)
		if err := os.WriteFile(script, []byte(held), 0o755); err != nil {
			t.Fatal(err)
		}
		_, cancel := newCityContext(cityPath)
		given := make(chan error, 1)
		go func() {
			if _, err := os.ReadFile(probing); err != nil {
				given <- err
				return
			}
			cancel()
			given <- os.WriteFile(ordered, []byte("\n"), 0o600)
		}()
		reserved := false
		providerRecoverNow = func() time.Time {
			reserved = true
			return time.Now()
		}
		t.Cleanup(func() { providerRecoverNow = prevNow })

		if err := healthBeadsProvider(cityPath); !errors.Is(err, errBeadsProviderStopping) {
			t.Errorf("healthBeadsProvider() overtaken by the stop order = %v, want errBeadsProviderStopping", err)
		}
		select {
		case err := <-given:
			if err != nil {
				t.Fatalf("giving the order during the probe: %v", err)
			}
		case <-time.After(hangBudget):
			t.Fatal("the health path ran no probe")
		}
		if got := recovers(t, opsFile); got != 0 {
			t.Errorf("the health path ran %d recover(s) after the stop order, want 0", got)
		}
		if reserved {
			t.Error("the refused recovery took the recover cooldown, which the city's next start may need")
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
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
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
		t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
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

// TestStoppedCityStartedAgainPassesItsStoreAheadCheck is the start a stopped
// city keeps. The supervisor's city start runs its store-ahead check, which
// reads every store through gc's own bd runner, before the bead store
// lifecycle starts the provider. A city this process stopped and now starts
// again must pass that check and start.
func TestStoppedCityStartedAgainPassesItsStoreAheadCheck(t *testing.T) {
	clearInheritedBeadsEnv(t)
	cityPath := initializedCityDir(t, t.TempDir())
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
	stubSchemaProbeScopes(t, "bd version 1.3.4 (x)", nil)
	oldApplies := supervisorStoreAheadApplies
	supervisorStoreAheadApplies = func(string) bool { return true }
	t.Cleanup(func() { supervisorStoreAheadApplies = oldApplies })
	origRunner, origCtxRunner := beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext = origRunner, origCtxRunner
	})
	var reads atomic.Int32
	bd := func(_ string, _ string, _ ...string) ([]byte, error) { //nolint:unparam // a bd that always answers; the count of its runs is the assertion
		reads.Add(1)
		return []byte(`{"count":3}`), nil
	}
	beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner { return bd }
	beadsExecCommandRunnerWithEnvContext = func(context.Context, map[string]string) beads.CommandRunner { return bd }
	opsLog := filepath.Join(t.TempDir(), "provider-ops.log")
	t.Setenv("GC_BEADS", "exec:"+writeSpyScript(t, opsLog))

	_, cancel := newCityContext(cityPath)
	cancel()
	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	cfg := config.DefaultCity("restarted")
	prepareErr := prepareCityForSupervisor(cityPath, "restarted", &cfg, io.Discard, nil)
	if reads.Load() == 0 {
		t.Fatalf("the store-ahead check read no store through gc's bd runner (supervisor prepare = %v)", prepareErr)
	}
	ops := readProviderOps(t, opsLog)
	if _, starts := countOps(ops, "stop", "start"); starts == 0 {
		t.Fatalf("the city started again did not reach its bead store lifecycle (supervisor prepare = %v, provider ops %q)", prepareErr, ops)
	}
	if beadsProviderStopped(cityPath) {
		t.Fatal("the city started again kept its stop latch")
	}
	if beadsProviderStopOrdered(cityPath) {
		t.Fatal("the city started again kept the stop order of its earlier run")
	}
}

// TestStoppedCityWhoseStartIsRefusedStaysStopped is the other side of that
// start: a start the store-ahead check refuses leaves the city down, so it
// leaves the city's stop latch as it found it. Here gc stop still holds the
// city's controller lock while it retires the stores, and the check fails
// without reading.
func TestStoppedCityWhoseStartIsRefusedStaysStopped(t *testing.T) {
	clearInheritedBeadsEnv(t)
	cityPath := initializedCityDir(t, t.TempDir())
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
	stubSchemaProbeScopes(t, "bd version 1.3.4 (x)", nil)
	oldApplies := supervisorStoreAheadApplies
	supervisorStoreAheadApplies = func(string) bool { return true }
	t.Cleanup(func() { supervisorStoreAheadApplies = oldApplies })
	opsLog := filepath.Join(t.TempDir(), "provider-ops.log")
	t.Setenv("GC_BEADS", "exec:"+writeSpyScript(t, opsLog))

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	holdControllerLock(t, cityPath)
	cfg := config.DefaultCity("refused")
	if err := prepareCityForSupervisor(cityPath, "refused", &cfg, io.Discard, nil); !errors.Is(err, errControllerAlreadyRunning) {
		t.Fatalf("supervisor prepare = %v while gc stop held the controller lock, want the store-ahead check's lock failure", err)
	}
	if _, starts := countOps(readProviderOps(t, opsLog), "stop", "start"); starts != 0 {
		t.Fatal("the bead store lifecycle ran after the store-ahead check failed")
	}
	if !beadsProviderStopped(cityPath) {
		t.Fatal("a start the store-ahead check refused lifted the stopped city's latch")
	}
}

// TestRestartedCityReadsItsStoresInGCStartsMigrationCheck is gc restart. Its
// stop leg stops the city's bead provider in this process (gc stop's
// shutdownBeadsProviderForStop, which latches the city), and its start leg
// then runs gc start's migration check in the same process, reading every
// store through gc's bd runner before anything starts the city. That check
// must read them, as it does for a city this process never stopped.
func TestRestartedCityReadsItsStoresInGCStartsMigrationCheck(t *testing.T) {
	clearInheritedBeadsEnv(t)
	t.Setenv("GC_BEADS", "bd")
	// No provider health run while the env is built.
	t.Setenv("GC_DOLT", "skip")
	cityPath := initializedCityDir(t, t.TempDir())
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
	stubSchemaProbeScopes(t, "bd version 1.4.0 (x)", nil)
	origRunner, origCtxRunner := beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext = origRunner, origCtxRunner
	})
	var reads atomic.Int32
	bd := func(_ string, _ string, _ ...string) ([]byte, error) { //nolint:unparam // a bd that always answers; the count of its runs is the assertion
		reads.Add(1)
		return []byte(`{"count":3}`), nil
	}
	beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner { return bd }
	beadsExecCommandRunnerWithEnvContext = func(context.Context, map[string]string) beads.CommandRunner { return bd }

	if err := shutdownBeadsProviderForStop(cityPath); err != nil {
		t.Fatalf("gc stop's provider shutdown: %v", err)
	}
	var stderr bytes.Buffer
	refused := refuseSupervisorStartForPendingMigration(cityPath, &stderr)
	if reads.Load() == 0 {
		t.Fatalf("gc start's migration check read no store of the city its stop leg had just stopped (refused=%t, stderr=%q)", refused, stderr.String())
	}
	if refused || strings.Contains(stderr.String(), "could not read the schema") {
		t.Fatalf("gc start's migration check after the stop: refused=%t, stderr=%q, want every store read and the start let through", refused, stderr.String())
	}
}
