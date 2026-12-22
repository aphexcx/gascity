package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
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
// the store's command runner, landing while a bd read is in flight: the read
// fails with a transport error the runner would answer with managed-Dolt
// recovery and a retry. (A read begun after the stop runs no bd at all:
// TestStoppedCityBdReadRunsNoBd.)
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
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})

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
// session stop: reached closes when the stop's interrupt reaches the session
// named session. Its interrupt ends the session, as an agent's own exit on
// its interrupt does, so the graceful stop does not wait out its budget.
type sessionStopWitness struct {
	*runtime.Fake

	session string
	reached chan struct{}
	once    sync.Once
}

func (w *sessionStopWitness) Interrupt(name string) error {
	if err := w.Fake.Interrupt(name); err != nil {
		return err
	}
	if name == w.session {
		w.once.Do(func() { close(w.reached) })
	}
	return w.Stop(name)
}

// TestCityStopStopsSessionsWhileALaneReadIsInFlight is the stop's other half:
// run() must not hold shutdown()'s session stop behind a lane's store call.
// The supervisor waits the city's shutdown budget for run() (five seconds when
// unset) and then forces the stop, and a forced stop kills the sessions
// without their interrupt, while one completions pass can read the journal for
// over a minute on a large city. So with the sweep's read held, the session's
// interrupt arrives at once, and run() still returns only after the read is
// released and the lanes' loops have returned: shutdown() waits for them
// before it closes the storage binding.
//
// The session starts as shutdown() drains the order dispatchers, once run()'s
// reconciler, which stops sessions the city does not want, has stopped
// running; the stop that follows the drain is what reaches it.
func TestCityStopStopsSessionsWhileALaneReadIsInFlight(t *testing.T) {
	const roots = 4
	backing, journal := seedStopSweepCorpus(t, roots)
	store := newStopSweepStore(backing, roots)
	cr := newStopSweepCity(t, store, journal)
	fake, ok := cr.sp.(*runtime.Fake)
	if !ok {
		t.Fatalf("the stop sweep city's provider is %T, want *runtime.Fake", cr.sp)
	}
	witness := &sessionStopWitness{Fake: fake, session: "worker", reached: make(chan struct{})}
	cr.sp = witness
	var started error
	cr.od = &recordingOrderDispatcher{onDrain: func() {
		started = witness.Start(context.Background(), witness.session, runtime.Config{})
	}}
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
		t.Fatalf("run() returned while the completions sweep still held a read of the city's store (session start: %v)", started)
	case <-time.After(stopSweepWait):
		close(gate)
		waitFor(t, ran, stopSweepWait, "run() returning once the sweep's read was released")
		t.Fatalf("the session's interrupt did not arrive within %s of the stop while the completions sweep held a read "+
			"of the city's store (session start: %v): the session stop waited for the lanes, so a supervisor past the "+
			"city's shutdown budget forces the stop and kills the sessions without their interrupt", stopSweepWait, started)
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
	var ran atomic.Bool
	lanes.goLoop(func() { ran.Store(true) })
	// A loop goLoop launched would run on a goroutine of its own, so wait
	// for every loop the lanes launched to return before looking.
	lanes.loops.Wait()
	if ran.Load() {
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

// TestStoppedCityStartedAgainPassesItsStoreAheadCheck is the start a stopped
// city keeps. The supervisor's city start runs its store-ahead check, which
// reads every store through gc's own bd runner, before the bead store
// lifecycle starts the provider. A city this process stopped and now starts
// again must pass that check and start.
func TestStoppedCityStartedAgainPassesItsStoreAheadCheck(t *testing.T) {
	clearInheritedBeadsEnv(t)
	cityPath := initializedCityDir(t, t.TempDir())
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})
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
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})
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

// latchRefusingStore is a city store that answers as gc's bd runner does once
// this process has latched the city stopped: every call is refused with
// errBeadsProviderStopped and counted (bdCommandRunnerWithManagedRetryErrContext
// refuses a latched city's bd command before it runs bd).
type latchRefusingStore struct {
	beads.Store
	cityPath string
	refused  atomic.Int32
}

func (s *latchRefusingStore) refuse() error {
	if beadsProviderStopped(s.cityPath) {
		s.refused.Add(1)
		return errBeadsProviderStopped
	}
	return nil
}

func (s *latchRefusingStore) Get(id string) (beads.Bead, error) {
	if err := s.refuse(); err != nil {
		return beads.Bead{}, err
	}
	return s.Store.Get(id)
}

func (s *latchRefusingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if err := s.refuse(); err != nil {
		return nil, err
	}
	return s.Store.List(q)
}

func (s *latchRefusingStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if err := s.refuse(); err != nil {
		return nil, err
	}
	return s.Store.ListByLabel(label, limit, opts...)
}

func (s *latchRefusingStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if err := s.refuse(); err != nil {
		return nil, err
	}
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *latchRefusingStore) Update(id string, opts beads.UpdateOpts) error {
	if err := s.refuse(); err != nil {
		return err
	}
	return s.Store.Update(id, opts)
}

func (s *latchRefusingStore) SetMetadata(id, key, value string) error {
	if err := s.refuse(); err != nil {
		return err
	}
	return s.Store.SetMetadata(id, key, value)
}

func (s *latchRefusingStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if err := s.refuse(); err != nil {
		return err
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

// slowListProvider is the city's session provider whose listing takes a
// while on the clock of the synctest bubble it runs in, as a tmux listing on a
// loaded host does.
type slowListProvider struct {
	runtime.Provider
	delay time.Duration
}

func (p slowListProvider) ListRunning(prefix string) ([]string, error) {
	<-time.After(p.delay)
	return p.Provider.ListRunning(prefix)
}

// TestZeroTimeoutCityStopWritesSessionBookkeepingBeforeTheLatch is a city
// configured with shutdown_timeout "0s" stopped by the supervisor while one of
// its sessions runs. Both of stopManagedCity's waits are sized from that
// timeout, so neither waits, and the supervisor stops the city's bead provider
// at once, latching the city while the forced shutdown() is still listing its
// sessions. Its writes then come after the latch, which refuses them: the
// session's city-stop sleep reason and its asleep state never land, and the
// session's bead keeps no deliberate-stop marker for restart logic to read.
// The forced cleanup gets its own bounded chance to finish before the latch,
// whatever the city's shutdown timeout.
func TestZeroTimeoutCityStopWritesSessionBookkeepingBeforeTheLatch(t *testing.T) {
	cityPath := t.TempDir()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", cityPath)
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })

	synctest.Test(t, func(t *testing.T) {
		backing := beads.NewMemStore()
		session, err := backing.Create(beads.Bead{
			Title:  "worker",
			Type:   sessionBeadType,
			Labels: []string{sessionBeadLabel},
			Metadata: map[string]string{
				"session_name": "worker",
				"template":     "worker",
				"state":        "active",
			},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		store := &latchRefusingStore{Store: backing, cityPath: cityPath}
		sp := runtime.NewFake()
		if err := sp.Start(context.Background(), "worker", runtime.Config{}); err != nil {
			t.Fatalf("start session: %v", err)
		}
		cr := &CityRuntime{
			cityPath: cityPath,
			cityName: "zero-timeout",
			cfg: &config.City{
				Workspace: config.Workspace{Name: "zero-timeout"},
				Daemon:    config.DaemonConfig{ShutdownTimeout: "0s"},
			},
			sp:                  slowListProvider{Provider: sp, delay: time.Second},
			rec:                 events.Discard,
			standaloneCityStore: store,
			stdout:              io.Discard,
			stderr:              io.Discard,
			forceStopShutdown:   &atomic.Bool{},
		}
		mc := &managedCity{
			name:   "zero-timeout",
			cancel: func() {},
			done:   make(chan struct{}), // run() is still busy: the stop forces shutdown()
			cr:     cr,
		}

		var stderr bytes.Buffer
		if err := stopManagedCity(mc, cityPath, &stderr); err != nil {
			t.Fatalf("stopManagedCity: %v; stderr=%q", err, stderr.String())
		}
		if !beadsProviderStopped(cityPath) {
			t.Fatal("stopManagedCity returned without latching the city's bead provider")
		}
		// Let the forced shutdown() run out on the bubble's clock: its listing
		// ends a second in, and nothing of it waits a minute.
		<-time.After(time.Minute)
		synctest.Wait()

		if sp.IsRunning("worker") {
			t.Fatal("the forced stop left the session running")
		}
		got, err := backing.Get(session.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if n := store.refused.Load(); n != 0 {
			t.Fatalf("the stop latch refused %d store call(s) of the city's own shutdown: the supervisor stopped the bead "+
				"provider before the forced session cleanup finished (sleep_reason=%q, state=%q)",
				n, got.Metadata["sleep_reason"], got.Metadata["state"])
		}
		if got.Metadata["sleep_reason"] != string(sessionpkg.SleepReasonCityStop) {
			t.Fatalf("sleep_reason = %q, want %q: the session's bead keeps no deliberate-stop marker",
				got.Metadata["sleep_reason"], sessionpkg.SleepReasonCityStop)
		}
		if got.Metadata["state"] != "asleep" {
			t.Fatalf("state = %q, want asleep after the city stop", got.Metadata["state"])
		}
	})
}

// TestStoppedCityWhoseStartLosesTheLockKeepsItsReadersRefused is a start of a
// city this process stopped, overlapping a reader of the city's store left
// over from the stop, where the start then loses the controller lock. Until
// the start holds the lock it owns nothing, so the latch must stand for every
// other reader of the city throughout: the reader's bd command runs no bd.
// Here the reader runs while the start resolves its bd version, before it
// tries the lock.
func TestStoppedCityWhoseStartLosesTheLockKeepsItsReadersRefused(t *testing.T) {
	clearInheritedBeadsEnv(t)
	cityPath := initializedCityDir(t, t.TempDir())
	t.Cleanup(func() { clearBeadsProviderStopped(cityPath) })
	stubSchemaProbeScopes(t, "bd version 1.3.4 (x)", nil)
	oldApplies := supervisorStoreAheadApplies
	supervisorStoreAheadApplies = func(string) bool { return true }
	t.Cleanup(func() { supervisorStoreAheadApplies = oldApplies })
	opsLog := filepath.Join(t.TempDir(), "provider-ops.log")
	t.Setenv("GC_BEADS", "exec:"+writeSpyScript(t, opsLog))
	readerRuns := stubLeftoverReaderBd(t)

	var readerErr error
	readerRan := false
	stubbedVersion := schemaProbeBDVersion
	schemaProbeBDVersion = func(binary string) (bdVersionVerdict, error) {
		if !readerRan {
			readerRan = true
			_, readerErr = leftoverReader(cityPath)(cityPath, "bd", "list", "--json")
		}
		return stubbedVersion(binary)
	}

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	holdControllerLock(t, cityPath)
	cfg := config.DefaultCity("lost-lock")
	if err := prepareCityForSupervisor(cityPath, "lost-lock", &cfg, io.Discard, nil); !errors.Is(err, errControllerAlreadyRunning) {
		t.Fatalf("supervisor prepare = %v while another process held the controller lock, want the lock failure", err)
	}
	if !readerRan {
		t.Fatal("the start never resolved its bd version: the leftover reader did not run")
	}
	if got := readerRuns.Load(); got != 0 {
		t.Fatalf("a leftover reader of the stopped city ran bd %d time(s) while a start that then lost the controller lock "+
			"was under way, want 0 (reader err: %v)", got, readerErr)
	}
	if !errors.Is(readerErr, errBeadsProviderStopped) {
		t.Fatalf("leftover reader error = %v, want errBeadsProviderStopped", readerErr)
	}
	if !beadsProviderStopped(cityPath) {
		t.Fatal("a start that lost the controller lock left the stopped city unlatched")
	}
}

// TestStoppedCityStartReadsItsStoresAndNoOneElses is the same start holding
// the controller lock: its store-ahead check reads every store of the city
// this process stopped, and a leftover reader of the city running beside that
// check is still refused. Only the start's own probe passes the latch; the
// latch is lifted when the bead store lifecycle starts.
func TestStoppedCityStartReadsItsStoresAndNoOneElses(t *testing.T) {
	clearInheritedBeadsEnv(t)
	cityPath := initializedCityDir(t, t.TempDir())
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})
	stubSchemaProbeScopes(t, "bd version 1.3.4 (x)", nil)
	oldApplies := supervisorStoreAheadApplies
	supervisorStoreAheadApplies = func(string) bool { return true }
	t.Cleanup(func() { supervisorStoreAheadApplies = oldApplies })
	opsLog := filepath.Join(t.TempDir(), "provider-ops.log")
	t.Setenv("GC_BEADS", "exec:"+writeSpyScript(t, opsLog))

	var probeReads, readerRuns atomic.Int32
	var readerErr error
	stubBdExec(t, func(_ string, _ string, args ...string) ([]byte, error) { //nolint:unparam // a bd that always answers; the count of its runs is the assertion
		if len(args) > 0 && args[0] == "list" {
			readerRuns.Add(1)
			return []byte("[]"), nil
		}
		if probeReads.Add(1) == 1 {
			// A leftover reader of the city runs while the start's probe reads.
			_, readerErr = leftoverReader(cityPath)(cityPath, "bd", "list", "--json")
		}
		return []byte(`{"count":3}`), nil
	})

	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	cfg := config.DefaultCity("restarted")
	prepareErr := prepareCityForSupervisor(cityPath, "restarted", &cfg, io.Discard, nil)
	if probeReads.Load() == 0 {
		t.Fatalf("the store-ahead check read no store of the city it starts (supervisor prepare = %v)", prepareErr)
	}
	if got := readerRuns.Load(); got != 0 {
		t.Fatalf("a leftover reader of the stopped city ran bd %d time(s) during the start's store-ahead check, want 0: "+
			"only the start's own probe passes the latch (reader err: %v)", got, readerErr)
	}
	if !errors.Is(readerErr, errBeadsProviderStopped) {
		t.Fatalf("leftover reader error = %v, want errBeadsProviderStopped", readerErr)
	}
	if beadsProviderStopped(cityPath) {
		t.Fatal("the city started again kept its stop latch")
	}
}

// leftoverReader is gc's store runner of a reader of the city that outlived
// its stop: unbound, with the managed retry.
func leftoverReader(cityPath string) beads.CommandRunner {
	return bdCommandRunnerWithManagedRetryErrContext(context.Background(), cityPath, func(string) (map[string]string, error) {
		return map[string]string{"GC_DOLT_PORT": "3307"}, nil
	})
}

// stubBdExec makes bd, as gc's runners run it, the given function.
func stubBdExec(t *testing.T, bd beads.CommandRunner) {
	t.Helper()
	origRunner, origCtxRunner := beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv, beadsExecCommandRunnerWithEnvContext = origRunner, origCtxRunner
	})
	beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner { return bd }
	beadsExecCommandRunnerWithEnvContext = func(context.Context, map[string]string) beads.CommandRunner { return bd }
}

// stubLeftoverReaderBd makes bd a command that answers and counts its runs.
func stubLeftoverReaderBd(t *testing.T) *atomic.Int32 {
	t.Helper()
	var runs atomic.Int32
	stubBdExec(t, func(_ string, _ string, _ ...string) ([]byte, error) { //nolint:unparam // a bd that always answers; the count of its runs is the assertion
		runs.Add(1)
		return []byte("[]"), nil
	})
	return &runs
}

// writeHeldProviderFakes is writeStopLatchProviderFakes whose op held, health
// or recover, waits in the middle: it logs the op, opens the returned entered
// FIFO for writing (which returns once the test opens it to read), reads the
// release FIFO to its end (once the test opens and closes it for writing), and
// then logs "<op>-done". Health fails and recover succeeds, as before.
func writeHeldProviderFakes(t *testing.T, cityPath, held string) (opsFile, entered, release string) {
	t.Helper()
	opsFile = writeStopLatchProviderFakes(t, cityPath)
	dir := t.TempDir()
	entered = filepath.Join(dir, "entered")
	release = filepath.Join(dir, "release")
	for _, fifo := range []string{entered, release} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifo, err)
		}
	}
	t.Cleanup(func() {
		// Release a provider op the test never released, so it ends now.
		for _, fifo := range []string{entered, release} {
			if f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
				f.Close() //nolint:errcheck // test cleanup
			}
		}
	})
	body := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$1" >> %[1]q
if [ "$1" = %[2]q ]; then
  : > %[3]q
  cat %[4]q > /dev/null
  printf '%%s\n' "$1-done" >> %[1]q
fi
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
`, opsFile, held, entered, release)
	if err := os.WriteFile(gcBeadsBdScriptPath(cityPath), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return opsFile, entered, release
}

// awaitHeldProviderOp waits, up to stopSweepWait, for the held provider op to
// open its entered FIFO.
func awaitHeldProviderOp(t *testing.T, entered string) {
	t.Helper()
	opened := make(chan error, 1)
	go func() {
		f, err := os.Open(entered)
		if err == nil {
			_, err = io.Copy(io.Discard, f)
			f.Close() //nolint:errcheck // a FIFO opened only to read its end
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatalf("waiting for the held provider op: %v", err)
		}
	case <-time.After(stopSweepWait):
		t.Fatalf("the held provider op did not start within %s", stopSweepWait)
	}
}

// releaseHeldProviderOp lets the held provider op go on.
func releaseHeldProviderOp(t *testing.T, release string) {
	t.Helper()
	f, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("releasing the held provider op: %v", err)
	}
	f.Close() //nolint:errcheck // closing the FIFO is the release
}

// opIndex returns the index of op in ops, or -1.
func opIndex(ops []string, op string) int {
	for i, o := range ops {
		if o == op {
			return i
		}
	}
	return -1
}

// TestStoppedCityHealthProbeInFlightDoesNotRecover is a health check of the
// city's managed Dolt whose probe is in flight when the city stops. The probe
// then fails, as it does once the stop has taken the server down, and the
// health path must not answer it with recovery: the stop latch is read again
// where the recovery is admitted, not only on the way in.
func TestStoppedCityHealthProbeInFlightDoesNotRecover(t *testing.T) {
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	opsFile, entered, release := writeHeldProviderFakes(t, cityPath, "health")
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})

	healthDone := make(chan error, 1)
	go func() { healthDone <- healthBeadsProvider(cityPath) }()
	awaitHeldProviderOp(t, entered)
	if err := shutdownBeadsProvider(cityPath); err != nil {
		t.Fatalf("shutdownBeadsProvider: %v", err)
	}
	releaseHeldProviderOp(t, release)
	var healthErr error
	select {
	case healthErr = <-healthDone:
	case <-time.After(stopSweepWait):
		t.Fatalf("the health check did not return within %s of its probe's release", stopSweepWait)
	}

	ops := readProviderOps(t, opsFile)
	if opIndex(ops, "recover") >= 0 {
		t.Fatalf("provider ops = %v: the health check whose probe was in flight at the stop recovered the stopped city's "+
			"managed Dolt server after the stop (health err: %v)", ops, healthErr)
	}
	if healthErr == nil {
		t.Fatal("healthBeadsProvider() = nil for a city stopped during its probe, want an error")
	}
}

// TestCityStopWaitsForTheRecoveryUnderWay is the other order: the city stops
// while the health path's recovery of its managed Dolt is under way. The stop
// must come after that recovery, or the recovery starts again the server the
// stop has just stopped: latching the city waits for an admitted recovery to
// end, and the provider's stop runs after the latch.
func TestCityStopWaitsForTheRecoveryUnderWay(t *testing.T) {
	cityPath := t.TempDir()
	writeMinimalCityToml(t, cityPath)
	opsFile, entered, release := writeHeldProviderFakes(t, cityPath, "recover")
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() {
		lastBeadsProviderRecover.Delete(cityKey)
		clearBeadsProviderStopped(cityPath)
	})

	healthDone := make(chan error, 1)
	go func() { healthDone <- healthBeadsProvider(cityPath) }()
	awaitHeldProviderOp(t, entered)
	stopDone := make(chan error, 1)
	go func() { stopDone <- shutdownBeadsProvider(cityPath) }()
	select {
	case err := <-stopDone:
		releaseHeldProviderOp(t, release)
		t.Fatalf("the city's stop returned (err %v) while a recovery of its managed Dolt was under way: provider ops %v; "+
			"the recovery then starts again the server the stop stopped", err, readProviderOps(t, opsFile))
	case <-time.After(stopSweepHeld):
	}
	releaseHeldProviderOp(t, release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("shutdownBeadsProvider: %v", err)
		}
	case <-time.After(stopSweepWait):
		t.Fatalf("the city's stop did not return within %s of the recovery's end", stopSweepWait)
	}
	select {
	case <-healthDone:
	case <-time.After(stopSweepWait):
		t.Fatalf("the health check did not return within %s of its recovery's end", stopSweepWait)
	}

	ops := readProviderOps(t, opsFile)
	recovered, stopped := opIndex(ops, "recover-done"), opIndex(ops, "stop")
	if recovered < 0 || stopped < 0 || stopped < recovered {
		t.Fatalf("provider ops = %v, want the stop after the recovery that was under way at it", ops)
	}
	if !beadsProviderStopped(cityPath) {
		t.Fatal("the city's stop left it unlatched")
	}
}

// TestStoppedCityBdRetryAfterTheWaitDoesNotRetry is the store runner's half: a
// read fails on a transport error, the runner recovers the managed Dolt and
// waits before its retry, and the city stops during that wait. The runner must
// look at the stop latch again when the wait ends and return the failure
// instead of retrying a stopped city's store.
func TestStoppedCityBdRetryAfterTheWaitDoesNotRetry(t *testing.T) {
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
	var stopErr error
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
	// The city stops while the runner waits before its retry.
	bdCommandRetrySleep = func(time.Duration) { stopErr = shutdownBeadsProvider(cityPath) }

	runner := bdCommandRunnerWithManagedRetry(cityPath, func(_ string) map[string]string {
		return map[string]string{"GC_DOLT_PORT": "3307"}
	})
	if _, err := runner(cityPath, "bd", "list", "--json"); err == nil {
		t.Fatal("runner error = nil, want the read's connection failure")
	}
	if stopErr != nil {
		t.Fatalf("shutdownBeadsProvider: %v", stopErr)
	}
	if recoverCalls != 1 {
		t.Fatalf("recoverCalls = %d, want 1: the recovery before the stop", recoverCalls)
	}
	if attempts != 1 {
		t.Fatalf("bd attempts = %d, want 1: the runner retried the store of a city that stopped during its wait", attempts)
	}
}

// startupScanStore counts the route-recovery scan's reads of one work leg (the
// full live open listing, routeRecoveryLane.backstopLeg) and runs onScan on
// each.
type startupScanStore struct {
	beads.Store
	onScan func()
	scans  atomic.Int32
}

func (s *startupScanStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Status == "open" && q.AllowScan && q.Live && len(q.IDs) == 0 {
		s.scans.Add(1)
		s.onScan()
	}
	return s.Store.List(q)
}

// TestCityStopDuringTheStartupRouteScanReadsNoOtherLeg is run()'s startup
// route-recovery scan, the backstop run() runs itself before the session
// reconcile, stopped while it reads its first work leg. The city's context
// ends there, so the scan must read no other leg and repair nothing more:
// once canceled, a pass stops before its next work leg, as the lanes' passes
// do, but only if it is given the city's context.
func TestCityStopDuringTheStartupRouteScanReadsNoOtherLeg(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var once sync.Once
	stop := func() { once.Do(cancel) }
	city := &startupScanStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{unroutedWorkBead("CW-1")}, nil), onScan: stop}
	rig := &startupScanStore{Store: beads.NewMemStoreFrom(0, []beads.Bead{unroutedWorkBead("RW-1")}, nil), onScan: stop}
	cr := newStopSweepCity(t, city, events.NewFake())
	cr.cfg.Rigs = append(cr.cfg.Rigs, config.Rig{Name: "gascity", Path: filepath.Join(cr.cityPath, "rigs", "gascity")})
	cr.cs.beadStores = map[string]beads.Store{"gascity": rig}

	ran := make(chan struct{})
	go func() {
		defer close(ran)
		cr.run(ctx)
	}()
	waitFor(t, ran, stopSweepWait, "run() returning after the stop during its startup route scan")

	if got := city.scans.Load() + rig.scans.Load(); got != 1 {
		t.Fatalf("the startup route scan read %d work legs (city %d, rig %d), want 1: the city stopped while it read its "+
			"first leg, and the scan went on to the next", got, city.scans.Load(), rig.scans.Load())
	}
}
