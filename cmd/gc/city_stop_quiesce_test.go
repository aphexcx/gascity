package main

import (
	"context"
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
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/executionevent"
	"github.com/gastownhall/gascity/internal/runtime"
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
	t.Cleanup(func() { lastBeadsProviderRecover.Delete(cityKey) })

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
	t.Cleanup(func() { lastBeadsProviderRecover.Delete(cityKey) })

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
