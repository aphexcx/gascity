package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// When a control dispatcher's ready snapshot is primed again. These tests use
// no helper newer than the change they guard, so the same file runs against
// the code before it.

// ageControlReadyCache moves dir's primed snapshot back by age, as if it had
// been primed that long ago.
func ageControlReadyCache(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	controlReadyCacheRegistry.mu.Lock()
	defer controlReadyCacheRegistry.mu.Unlock()
	entry, ok := controlReadyCacheRegistry.byDir[dir]
	if !ok {
		t.Fatalf("no primed snapshot for %q", dir)
	}
	entry.primedAt = entry.primedAt.Add(-age)
}

// dropControlReadySnapshotOnCleanup removes dir's snapshot from the
// process-wide registry when the test ends.
func dropControlReadySnapshotOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		controlReadyCacheRegistry.mu.Lock()
		delete(controlReadyCacheRegistry.byDir, dir)
		controlReadyCacheRegistry.mu.Unlock()
	})
}

// The sweep is how the loop finds a change that publishes no event, such as a
// worker's raw bd write closing a step bead. A snapshot that outlived one
// capped sleep would hide such a change from the next sweep and dispatch it
// later, so the sweep one capped sleep after a prime reads the ledgers again.
// A file scope primes again. A bd CLI scope primes a three-second snapshot on
// its first listing and after each drop, then uses one batched bd ready per
// listing once that snapshot expires.
func TestIdleSweepAtTheBackoffCapReadsTheLedgersAgain(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	primes := 0
	installControlReadyCacheSourcesFn(t, dir, func(_, _ string, _ *config.City) ([]beads.Store, []beads.Store, error) {
		primes++
		store := newCloseCountingStore(t, false)
		return []beads.Store{store}, []beads.Store{store}, nil
	})
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})

	if _, _, err := tryControlReadyFromCacheOrFallback("", query, dir, nil); err != nil {
		t.Fatalf("first listing: %v", err)
	}
	// The next idle drain starts one capped sleep after this one ended.
	ageControlReadyCache(t, dir, workflowServeMaxIdleSleep)
	if _, _, err := tryControlReadyFromCacheOrFallback("", query, dir, nil); err != nil {
		t.Fatalf("listing one idle sweep later: %v", err)
	}

	if primes != 2 {
		t.Fatalf("primes = %d, want 2: the idle sweep %s after a prime answered from that prime instead of reading the ledgers", primes, workflowServeMaxIdleSleep)
	}
}

// After a cycle processes a control bead, the drain lists again. That listing
// must read the ledger the cycle just wrote. Answered from the snapshot primed
// before the write, it offers the bead it just closed again; the dispatch of a
// closed bead is a no-op that counts as progress, so the drain kept offering it
// until the snapshot aged out.
func TestServeDrainListsAgainAfterItProcessesABead(t *testing.T) {
	cityDir, store := setUpControlReadyFileStoreCity(t)
	noBDOnPathForTest(t)
	dropControlReadySnapshotOnCleanup(t, cityDir)
	prevControl, prevPoll := controlDispatcherServe, workflowServeIdlePollInterval
	t.Cleanup(func() { controlDispatcherServe, workflowServeIdlePollInterval = prevControl, prevPoll })
	workflowServeIdlePollInterval = time.Millisecond

	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	ready, err := store.Create(beads.Bead{Assignee: agentCfg.QualifiedName(), Type: "task"})
	if err != nil {
		t.Fatalf("create ready control bead: %v", err)
	}
	var offered []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		offered = append(offered, beadID)
		if len(offered) > 1 {
			return fmt.Errorf("offered %s again after closing it", beadID)
		}
		return store.Close(beadID)
	}

	if _, err := drainWorkflowServeWork(agentCfg, cityDir, cityDir, workflowServeControlReadyQuery(agentCfg), nil, nil, io.Discard); err != nil {
		t.Fatalf("drainWorkflowServeWork = %v (offered %q), want one dispatch of %s and an idle exit", err, offered, ready.ID)
	}
	if len(offered) != 1 || offered[0] != ready.ID {
		t.Fatalf("offered = %q, want exactly [%s]", offered, ready.ID)
	}
}

// A bead event from the dispatcher's own ledger wakes the follow loop so the
// next drain finds what changed. Answered from a snapshot primed before the
// change, that drain finds nothing and the loop goes back to sleep with the
// new work undispatched.
func TestServeFollowListsAgainAfterAnEventWake(t *testing.T) {
	cityDir, store := setUpControlReadyFileStoreCity(t)
	noBDOnPathForTest(t)
	dropControlReadySnapshotOnCleanup(t, cityDir)
	// No sweep fires: the second drain happens only because the event woke the
	// loop.
	setServeFollowTimings(t, time.Hour, time.Hour)
	prevList, prevControl, prevProvider := workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider
	t.Cleanup(func() {
		workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider = prevList, prevControl, prevProvider
	})
	ep := newTestProvider(t, t.TempDir())
	workflowServeOpenEventsProvider = func(io.Writer) (events.Provider, error) { return ep, nil }

	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	var created string
	listings := 0
	workflowServeList = func(cityPath, workQuery, dir string, env map[string]string) ([]hookBead, error) {
		queue, err := nextWorkflowServeBeads(cityPath, workQuery, dir, env)
		listings++
		if listings == 1 {
			// The first listing primed a snapshot of an empty queue. A worker
			// now creates a ready control bead, and the bus reports it.
			bead, createErr := store.Create(beads.Bead{Assignee: agentCfg.QualifiedName(), Type: "task"})
			if createErr != nil {
				return nil, createErr
			}
			created = bead.ID
			ep.Record(events.Event{Type: events.BeadCreated, Actor: "worker", Subject: bead.ID})
		}
		return queue, err
	}
	var dispatched []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		dispatched = append(dispatched, beadID)
		return errServeTestStop
	}

	done := make(chan error, 1)
	go func() {
		done <- runWorkflowServeFollow(agentCfg, cityDir, cityDir, workflowServeControlReadyQuery(agentCfg), nil, io.Discard)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errServeTestStop) {
			t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("after %d listings the bead %s the event reported was never dispatched: the drain the event woke answered from the snapshot primed before it", listings, created)
	}
	if len(dispatched) != 1 || dispatched[0] != created {
		t.Fatalf("dispatched = %q, want [%s]", dispatched, created)
	}
}

// bdBackedControlReadyCity is a city whose own ledger is read through the bd
// CLI, with a fake bd first on PATH. The fake appends each invocation's
// arguments to log as one line. It answers `version` as a current bd, answers
// `ready` and an open-status `list` with the beads in readyFile (none until a
// test writes the file, the way a raw bd write lands), and answers every other
// read with an empty array.
type bdBackedControlReadyCity struct {
	dir       string
	log       string
	readyFile string
}

func setUpBdBackedControlReadyCity(t *testing.T) bdBackedControlReadyCity {
	t.Helper()
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "bd")
	city := installLoggingFakeBD(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(city.dir, "city.toml"), []byte("[workspace]\nname = \"test-city\"\n"), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	dropControlReadySnapshotOnCleanup(t, city.dir)
	return city
}

// installLoggingFakeBD puts the logging fake bd first on PATH for a scope at
// dir, and returns the scope with the fake's log and ready file.
func installLoggingFakeBD(t *testing.T, dir string) bdBackedControlReadyCity {
	t.Helper()
	return installLoggingFakeBDIn(t, dir, t.TempDir())
}

// installLoggingFakeBDIn is installLoggingFakeBD with the fake written into
// bin, which goes first on PATH.
func installLoggingFakeBDIn(t *testing.T, dir, bin string) bdBackedControlReadyCity {
	t.Helper()
	city := bdBackedControlReadyCity{dir: dir}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatalf("make the fake bd's directory: %v", err)
	}
	logs := t.TempDir()
	city.log = filepath.Join(logs, "bd.log")
	city.readyFile = filepath.Join(logs, "ready.json")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %[1]s
printf '%%s %%s\n' "$GC_DOLT_PORT" "$BEADS_DOLT_SERVER_PORT" > %[1]s.ports
printf '%%s %%s\n' "$GC_DOLT_HOST" "$BEADS_DOLT_SERVER_HOST" > %[1]s.hosts
case "$BEADS_DOLT_PASSWORD" in
  fixture-before) echo before > %[1]s.rotation ;;
  fixture-after) echo after > %[1]s.rotation ;;
esac
case " $* " in
  *" version "*)
    echo "bd version 1.3.1"
    exit 0
    ;;
  *" ready "*|*" list "*"--status=open"*|*" list "*"--status open"*)
    if [ -s %[2]s ]; then cat %[2]s; else echo '[]'; fi
    exit 0
    ;;
esac
echo '[]'
`, shellquote.Quote(city.log), shellquote.Quote(city.readyFile))
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return city
}

// calls returns every bd invocation the fake has logged so far.
func (c bdBackedControlReadyCity) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(c.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read fake bd log: %v", err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// setReady makes the fake bd's ledger hold exactly items as its ready beads.
func (c bdBackedControlReadyCity) setReady(t *testing.T, items string) {
	t.Helper()
	if err := os.WriteFile(c.readyFile, []byte(items), 0o644); err != nil {
		t.Fatalf("write fake bd ready set: %v", err)
	}
}

// ageControlReadySnapshotIfPrimed moves dir's snapshot back by age, as if it
// had been primed that long ago. A scope with no snapshot is left as it is.
func ageControlReadySnapshotIfPrimed(dir string, age time.Duration) {
	controlReadyCacheRegistry.mu.Lock()
	defer controlReadyCacheRegistry.mu.Unlock()
	if entry, ok := controlReadyCacheRegistry.byDir[dir]; ok {
		entry.primedAt = entry.primedAt.Add(-age)
	}
}

// The batched ready the fallback takes: one bd process for the whole scope.
var controlReadyBatchedReadyArgs = fmt.Sprintf("--readonly --sandbox ready --json --exclude-type=epic --limit=%d", controlReadyFallbackLimit)

// An idle control dispatcher drains once per capped sweep, every few seconds,
// for as long as it lives, and its ready snapshot has expired by each of those
// sweeps. On a scope whose ledger is read through the bd CLI, a drain that
// finds the snapshot expired must cost one bd process: the batched ready
// answers the same ready set, live. Priming a new snapshot instead costs a bd
// process per listed status, per tier and per projection, so every idle drain
// paid that whole prime again.
func TestIdleDrainsOfABdBackedScopeEachSpawnOneBatchedBdReady(t *testing.T) {
	city := setUpBdBackedControlReadyCity(t)
	prevControl := controlDispatcherServe
	t.Cleanup(func() { controlDispatcherServe = prevControl })
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		return fmt.Errorf("an idle scope offered %s", beadID)
	}
	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	query := workflowServeControlReadyQuery(agentCfg)

	// The first drain finds no snapshot and primes one.
	if _, err := drainWorkflowServeWork(agentCfg, city.dir, city.dir, query, nil, nil, io.Discard); err != nil {
		t.Fatalf("first drain: %v", err)
	}
	primed := len(city.calls(t))

	const sweeps = 4
	perDrain := make([]int, 0, sweeps)
	var spawned [][]string
	wrong := false
	for sweep := 1; sweep <= sweeps; sweep++ {
		// Each idle drain starts one capped sleep after the one before ended.
		ageControlReadySnapshotIfPrimed(city.dir, workflowServeMaxIdleSleep)
		before := len(city.calls(t))
		if _, err := drainWorkflowServeWork(agentCfg, city.dir, city.dir, query, nil, nil, io.Discard); err != nil {
			t.Fatalf("idle drain %d at the cap: %v", sweep, err)
		}
		calls := city.calls(t)[before:]
		perDrain = append(perDrain, len(calls))
		spawned = append(spawned, calls)
		if len(calls) != 1 || calls[0] != controlReadyBatchedReadyArgs {
			wrong = true
		}
	}
	if wrong {
		t.Fatalf("bd processes per idle drain at the cap = %v, want 1 each (the batched ready %q); the first drain primed with %d; spawned per capped drain:\n%s",
			perDrain, controlReadyBatchedReadyArgs, primed, formatSpawnedPerDrain(spawned))
	}
}

func formatSpawnedPerDrain(spawned [][]string) string {
	var b strings.Builder
	for i, calls := range spawned {
		fmt.Fprintf(&b, "  drain %d:\n", i+1)
		for _, call := range calls {
			fmt.Fprintf(&b, "    bd %s\n", call)
		}
	}
	return b.String()
}

// A worker that closes a step with a raw bd write publishes no event, so the
// next capped sweep is how the dispatcher finds the work that write made
// ready. That sweep must read the ledger, not an older snapshot of it.
func TestAWriteThatPublishesNoEventIsDispatchedByTheNextCappedSweep(t *testing.T) {
	city := setUpBdBackedControlReadyCity(t)
	prevControl, prevPoll := controlDispatcherServe, workflowServeIdlePollInterval
	t.Cleanup(func() { controlDispatcherServe, workflowServeIdlePollInterval = prevControl, prevPoll })
	workflowServeIdlePollInterval = time.Millisecond
	var dispatched []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		dispatched = append(dispatched, beadID)
		// Dispatching the bead closes it: the ledger holds no ready work again.
		city.setReady(t, "[]")
		return nil
	}
	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	query := workflowServeControlReadyQuery(agentCfg)

	if _, err := drainWorkflowServeWork(agentCfg, city.dir, city.dir, query, nil, nil, io.Discard); err != nil {
		t.Fatalf("idle drain: %v", err)
	}
	if len(dispatched) != 0 {
		t.Fatalf("the idle drain dispatched %q from an empty ledger", dispatched)
	}
	// A raw bd write makes a step ready. No event reports it.
	const stepID = "gc-raw-write"
	city.setReady(t, `[{"id":"`+stepID+`","title":"step","status":"open","issue_type":"task","assignee":"`+agentCfg.QualifiedName()+`","created_at":"2026-12-19T00:00:00Z"}]`)
	ageControlReadySnapshotIfPrimed(city.dir, workflowServeMaxIdleSleep)

	if _, err := drainWorkflowServeWork(agentCfg, city.dir, city.dir, query, nil, nil, io.Discard); err != nil {
		t.Fatalf("drain one capped sweep after the write: %v", err)
	}
	if len(dispatched) != 1 || dispatched[0] != stepID {
		t.Fatalf("dispatched = %q one capped sweep (%s) after a write that published no event, want [%s]; bd calls:\n%s",
			dispatched, workflowServeMaxIdleSleep, stepID, strings.Join(city.calls(t), "\n"))
	}
}

// A snapshot is dropped when the caller knows the ledger changed. A prime that
// began before the drop read the ledger before that change, so it must not
// store its snapshot: the next listing would answer from it and offer work
// the change already finished. The serve loop lists and drops on one
// goroutine, so this needs two callers of one scope at once; a prime is held
// open here while another caller closes the bead and drops the snapshot.
func TestAPrimeThatStartedBeforeADropDoesNotStoreItsSnapshot(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	primeStarted := make(chan struct{})
	releasePrime := make(chan struct{})
	var mu sync.Mutex
	ledger := []beads.Bead{{ID: "gc-1", Status: "open", Type: "task", Assignee: config.ControlDispatcherAgentName}}
	primes := 0
	installControlReadyCacheSourcesFn(t, dir, func(_, _ string, _ *config.City) ([]beads.Store, []beads.Store, error) {
		mu.Lock()
		primes++
		first := primes == 1
		store := beads.NewMemStoreFrom(1, append([]beads.Bead(nil), ledger...), nil)
		mu.Unlock()
		if first {
			// The first prime has read the ledger; hold it until the drop.
			close(primeStarted)
			<-releasePrime
		}
		return []beads.Store{store}, nil, nil
	})
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})

	listed := make(chan error, 1)
	go func() {
		_, _, err := tryControlReadyFromCacheOrFallback("", query, dir, nil)
		listed <- err
	}()
	<-primeStarted
	// Another caller closes gc-1 and drops the snapshot while that prime runs.
	mu.Lock()
	ledger = nil
	mu.Unlock()
	invalidateControlReadyCache(dir)
	close(releasePrime)
	if err := <-listed; err != nil {
		t.Fatalf("the listing whose prime the drop overtook: %v", err)
	}

	queue, _, err := tryControlReadyFromCacheOrFallback("", query, dir, nil)
	if err != nil {
		t.Fatalf("the listing after the drop: %v", err)
	}
	var ids []string
	for _, b := range queue {
		ids = append(ids, b.ID)
	}
	if len(ids) != 0 {
		t.Fatalf("the listing after the drop offered %q (primes = %d), want nothing: the prime that began before the drop stored the snapshot it took before gc-1 closed", ids, primes)
	}
}

// controlReadyPackCity is a city that imports one locked remote pack
// (newPackCacheFixture) and has one rig, "ext", rooted outside the city
// directory. GC_CITY is unset, so only the caller names the city a scope
// belongs to. Its config has been loaded, so the pack is the city's active
// remote cache.
type controlReadyPackCity struct {
	packCacheFixture
	rig string
}

func setUpControlReadyPackCity(t *testing.T) controlReadyPackCity {
	t.Helper()
	configureIsolatedRuntimeEnv(t)
	c := controlReadyPackCity{packCacheFixture: newPackCacheFixture(t, 1), rig: t.TempDir()}
	cityToml := filepath.Join(c.city, "city.toml")
	data, err := os.ReadFile(cityToml)
	if err != nil {
		t.Fatalf("read city.toml: %v", err)
	}
	rig := fmt.Sprintf("\n[[rigs]]\nname = \"ext\"\nprefix = \"ex\"\npath = %q\n", c.rig)
	if err := os.WriteFile(cityToml, append(data, rig...), 0o644); err != nil {
		t.Fatalf("write city.toml: %v", err)
	}
	t.Setenv("GC_BEADS", "bd")
	for _, key := range []string{"GC_CITY", "GC_CITY_PATH", "GC_DOLT_PASSWORD", "BEADS_DOLT_PASSWORD"} {
		t.Setenv(key, "")
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	forgetServeConfigOnCleanup(t, c.city)
	dropControlReadySnapshotOnCleanup(t, c.city)
	dropControlReadySnapshotOnCleanup(t, c.rig)
	if _, err := loadCityConfigWithoutBuiltinPackRefresh(c.city, io.Discard); err != nil {
		t.Fatalf("load the city: %v", err)
	}
	return c
}

// An expired sweep must notice an endpoint change without repeating discovery
// while the dispatcher is idle. Keep the startup environment across all calls.
type expiredSweepFixture struct {
	city, bin, toml string
	bd              bdBackedControlReadyCity
	agent           config.Agent
	env             map[string]string
	listener        *net.TCPListener
}

func primeExpiredSweep(t *testing.T, managed bool) expiredSweepFixture {
	t.Helper()
	return primeExpiredScope(t, managed, !managed)
}

func newExpiredScope(t *testing.T, rig bool) expiredSweepFixture {
	t.Helper()
	c := setUpControlReadyPackCity(t)
	settleServeConfigClock(t)
	f := expiredSweepFixture{city: c.city, bin: t.TempDir(), agent: config.Agent{Name: config.ControlDispatcherAgentName}}
	dir := c.city
	if rig {
		f.agent.Dir = "ext"
		dir = c.rig
	}
	f.bd = installLoggingFakeBDIn(t, dir, f.bin)
	return f
}

func primeExpiredScope(t *testing.T, managed, rig bool) expiredSweepFixture {
	t.Helper()
	f := newExpiredScope(t, rig)
	dir := f.city
	if managed {
		writeServeConfigFile(t, filepath.Join(dir, ".beads", "config.yaml"),
			"issue_prefix: mc\ngc.endpoint_origin: managed_city\ngc.endpoint_status: verified\ndolt.mode: server\ndolt.auto-start: false\n")
		writeServeConfigFile(t, filepath.Join(dir, ".beads", "metadata.json"),
			`{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_database":"mc"}`)
		f.listener = listenOnRandomPort(t).(*net.TCPListener)
		t.Cleanup(func() { _ = f.listener.Close() })
		if err := writeDoltState(dir, doltRuntimeState{
			Running: true, PID: os.Getpid(), Port: f.listener.Addr().(*net.TCPAddr).Port,
			DataDir: filepath.Join(dir, ".beads", "dolt"), StartedAt: time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
	} else {
		path := filepath.Join(f.city, "city.toml")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f.toml = string(data) + "dolt_port = \"3307\"\n"
		writeServeConfigFile(t, path, f.toml)
	}
	f.prime(t)
	return f
}

func (f *expiredSweepFixture) prime(t *testing.T) {
	t.Helper()
	env, err := controllerWorkQueryEnv(f.city, workflowServeCityConfig(f.city), &f.agent)
	if err != nil {
		t.Fatal(err)
	}
	f.env = env
	if _, err := nextWorkflowServeBeads(f.city, workflowServeControlReadyQuery(f.agent), f.bd.dir, env); err != nil {
		t.Fatalf("prime: %v", err)
	}
	ageControlReadyCache(t, f.bd.dir, workflowServeMaxIdleSleep)
}

func (f expiredSweepFixture) movePort(t *testing.T) string {
	t.Helper()
	if f.listener != nil {
		return fmt.Sprint(writeReachableManagedDoltState(t, f.city))
	}
	writeServeConfigFile(t, filepath.Join(f.city, "city.toml"), strings.Replace(f.toml, "3307", "44008", 1))
	return "44008"
}

func (f expiredSweepFixture) checkPort(t *testing.T, want string) {
	t.Helper()
	ports, err := os.ReadFile(f.bd.log + ".ports")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(ports)); got != strings.TrimSpace(want+" "+want) {
		t.Fatalf("bd ready ports = %q, want both %q", got, want)
	}
}

// Drain all connections queued before a marker connection. This counts even
// short-lived probes without racing an accept goroutine or sleeping.
func (f expiredSweepFixture) drainProbes(t *testing.T) int {
	t.Helper()
	if f.listener == nil {
		return 0
	}
	marker, err := net.DialTimeout("tcp", f.listener.Addr().String(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = marker.Close() }()
	if err := f.listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for n := 0; ; n++ {
		conn, err := f.listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if conn.RemoteAddr().String() == marker.LocalAddr().String() {
			return n
		}
	}
}

func (f expiredSweepFixture) sweep(t *testing.T) {
	t.Helper()
	if _, err := nextWorkflowServeBeads(f.city, workflowServeControlReadyQuery(f.agent), f.bd.dir, f.env); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredSweepRefreshesHostOnlyRig(t *testing.T) {
	f := newExpiredScope(t, true)
	path := filepath.Join(f.city, "city.toml")
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"before", "after"} {
		host := phase + ".example.org"
		writeServeConfigFile(t, path, string(base)+fmt.Sprintf("dolt_host = %q\n", host))
		writeServeConfigFile(t, filepath.Join(f.bd.dir, ".beads", ".env"), "BEADS_DOLT_PASSWORD=fixture-"+phase+"\n")
		if phase == "before" {
			f.prime(t)
		}
		start := len(f.bd.calls(t))
		f.sweep(t)
		if calls := f.bd.calls(t)[start:]; len(calls) != 1 || calls[0] != controlReadyBatchedReadyArgs {
			t.Fatalf("expired sweep spawned %q, want one batched ready", calls)
		}
		for suffix, want := range map[string]string{".hosts": host + " " + host, ".ports": "", ".rotation": phase} {
			got, err := os.ReadFile(f.bd.log + suffix)
			if err != nil || strings.TrimSpace(string(got)) != want {
				t.Errorf("bd ready %s = %q, %v, want %q", suffix, got, err, want)
			}
		}
	}
}

func primeBdOwnedSweep(t *testing.T, rig bool, configYAML string) expiredSweepFixture {
	t.Helper()
	f := newExpiredScope(t, rig)
	f.listener = listenOnRandomPort(t).(*net.TCPListener)
	t.Cleanup(func() { _ = f.listener.Close() })
	port := fmt.Sprint(f.listener.Addr().(*net.TCPAddr).Port)
	dir := filepath.Join(f.bd.dir, ".beads")
	writeServeConfigFile(t, filepath.Join(dir, "config.yaml"), configYAML)
	writeServeConfigFile(t, filepath.Join(dir, "metadata.json"), directLocalMetadata)
	writeServeConfigFile(t, filepath.Join(dir, "dolt-server.pid"), fmt.Sprint(os.Getpid()))
	writeServeConfigFile(t, filepath.Join(dir, "dolt-server.port"), port)
	f.prime(t)
	return f
}

func TestExpiredSweepSettlesBdOwnedDirectScope(t *testing.T) {
	for _, scope := range []string{"city", "rig"} {
		t.Run(scope, func(t *testing.T) {
			f := primeBdOwnedSweep(t, scope == "rig", bdTemplateBeadsConfig)
			now := time.Now().Add(2 * workflowServeConfigTimestampSlack)
			setServeConfigClock(t, func() time.Time { return now })
			f.drainProbes(t)
			controlReadyCacheRegistry.mu.Lock()
			entry := controlReadyCacheRegistry.byDir[f.bd.dir]
			controlReadyCacheRegistry.mu.Unlock()
			// A resolution reads the scope files and .env, then takes a new
			// set of stamps. A stat-only sweep keeps the original set.
			stamps := entry.inputs.stamps
			for elapsed := workflowServeMaxIdleSleep; elapsed <= 75*time.Second; elapsed += workflowServeMaxIdleSleep {
				now = now.Add(workflowServeMaxIdleSleep)
				f.sweep(t)
				if len(stamps) == 0 || len(entry.inputs.stamps) == 0 || &stamps[0] != &entry.inputs.stamps[0] {
					t.Errorf("re-resolved unchanged scope at %s", elapsed)
					stamps = entry.inputs.stamps
				}
			}
			if n := f.drainProbes(t); n != 0 {
				t.Errorf("steady sweeps made %d dials", n)
			}
			if scope == "rig" {
				// The city's external binding cannot vouch for the rig's server.
				writeServeConfigFile(t, scopeMetadataJSONPath(f.city), directExternalMetadata)
			}
			addr := f.listener.Addr()
			if err := f.listener.Close(); err != nil {
				t.Fatal(err)
			}
			writeServeConfigFile(t, filepath.Join(f.city, ".beads", ".env"), "BEADS_DOLT_PASSWORD=fixture-after\n")
			f.sweep(t)
			now = now.Add(workflowServeMaxIdleSleep)
			f.checkPortRecovery(t, addr, "")
			if got, err := os.ReadFile(f.bd.log + ".rotation"); err != nil || strings.TrimSpace(string(got)) != "after" {
				t.Errorf("bd missed the credential edit after recovery (%v)", err)
			}
		})
	}
}

func TestExpiredSweepRetriesBdOwnedPortAfterOutage(t *testing.T) {
	f := primeBdOwnedSweep(t, true,
		"issue_prefix: prov\ngc.endpoint_origin: inherited_city\ngc.endpoint_status: verified\ndolt.auto-start: false\n")
	addr := f.listener.Addr()
	port := fmt.Sprint(addr.(*net.TCPAddr).Port)
	f.sweep(t)
	f.checkPort(t, port)
	if err := f.listener.Close(); err != nil {
		t.Fatal(err)
	}
	writeServeConfigFile(t, filepath.Join(f.city, ".beads", ".env"), "BEADS_DOLT_PASSWORD=fixture-after\n")
	f.sweep(t)
	f.checkPort(t, port)
	f.checkPortRecovery(t, addr, port)
	if got, err := os.ReadFile(f.bd.log + ".rotation"); err != nil || strings.TrimSpace(string(got)) != "after" {
		t.Fatalf("bd missed the credential edit after recovery (%v)", err)
	}
}

// Only reachability changes. The published endpoint files stay untouched.
func (f expiredSweepFixture) checkPortRecovery(t *testing.T, addr net.Addr, wantPort string) {
	t.Helper()
	f.listener = listenOnTCPAddress(t, addr.String()).(*net.TCPListener)
	t.Cleanup(func() { _ = f.listener.Close() })
	f.sweep(t)
	f.checkPort(t, wantPort)
	if f.drainProbes(t) == 0 {
		t.Fatal("did not re-probe the recovered listener")
	}
	f.sweep(t)
	if f.drainProbes(t) != 0 {
		t.Fatal("repeated discovery after recovery")
	}
}

func TestExpiredSweepRetriesManagedPortAfterOutage(t *testing.T) {
	for _, scope := range []string{"city", "rig"} {
		t.Run(scope, func(t *testing.T) {
			f := primeExpiredScope(t, true, scope == "rig")
			addr := f.listener.Addr()
			port := fmt.Sprint(addr.(*net.TCPAddr).Port)
			if err := f.listener.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(f.city, "city.toml")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writeServeConfigFile(t, path, string(data)+"\n# refresh during restart\n")
			f.sweep(t)
			during, err := os.ReadFile(f.bd.log + ".ports")
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(during)) != port+" "+port {
				t.Errorf("lost port %s during outage", port)
			}

			f.checkPortRecovery(t, addr, port)
		})
	}
}

func TestExpiredSweepKeepsManagedPortWithAmbientHost(t *testing.T) {
	f := primeExpiredSweep(t, true)
	port := fmt.Sprint(f.listener.Addr().(*net.TCPAddr).Port)
	// Withdraw the runtime publication before setting the container host.
	// No dial to the ambient address is needed to observe the fallback.
	if err := os.Remove(managedDoltStatePath(f.city)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_DOLT_HOST", "host.docker.internal")
	t.Setenv("GC_DOLT_PORT", "")
	f.sweep(t)
	f.checkPort(t, port)
}

func TestExpiredSweepBacksOffDuringSustainedOutage(t *testing.T) {
	f := primeExpiredSweep(t, true)
	addr := f.listener.Addr()
	if err := f.listener.Close(); err != nil {
		t.Fatal(err)
	}
	writeServeConfigFile(t, filepath.Join(f.city, ".beads", ".env"), "BEADS_DOLT_PASSWORD=fixture-before\n")
	now := time.Now().Add(2 * workflowServeConfigTimestampSlack)
	setServeConfigClock(t, func() time.Time { return now })
	f.sweep(t)
	now = now.Add(workflowServeMaxIdleSleep)
	f.sweep(t)
	f.listener = listenOnTCPAddress(t, addr.String()).(*net.TCPListener)
	t.Cleanup(func() { _ = f.listener.Close() })
	now = now.Add(workflowServeMaxIdleSleep)
	f.sweep(t)
	if f.drainProbes(t) != 0 {
		t.Error("kept probing on every sweep")
	}
	now = now.Add(time.Minute)
	f.sweep(t)
	if f.drainProbes(t) == 0 {
		t.Error("did not retry after backoff")
	}
}

func TestExpiredSweepClearsOldPortForStorageBinding(t *testing.T) {
	f := primeExpiredSweep(t, true)
	writeServeConfigFile(t, scopeMetadataJSONPath(f.city), completeBoundStorageMetadata)
	f.sweep(t)
	ports, err := os.ReadFile(f.bd.log + ".ports")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(ports)) != "" {
		t.Error("carried the old managed port into a storage binding")
	}
}

func TestExpiredSweepKeepsLegacyPortDuringStateEdit(t *testing.T) {
	f := primeExpiredSweep(t, true)
	if err := os.Remove(filepath.Join(f.city, ".beads", "config.yaml")); err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(f.listener.Addr().(*net.TCPAddr).Port)
	f.sweep(t)
	f.checkPort(t, port)
	writeServeConfigFile(t, managedDoltStatePath(f.city), "{")
	f.sweep(t)
	f.checkPort(t, port)
}

func (f expiredSweepFixture) recordDiscovery(t *testing.T) string {
	t.Helper()
	f.drainProbes(t)
	log := filepath.Join(f.bin, "probes")
	for _, path := range []string{filepath.Join(f.bin, "ps"), filepath.Join(f.bin, "lsof"), filepath.Join(f.city, ".gc", "scripts", "gc-beads-bd.sh")} {
		writeServeConfigFile(t, path, "#!/bin/sh\necho \"$0\" >> "+shellquote.Quote(log)+"\nexit 1\n")
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return log
}

func TestExpiredSweepBrokenRigWaitsForRepair(t *testing.T) {
	f := primeExpiredScope(t, true, true)
	trace := filepath.Join(f.bin, "trace")
	t.Setenv("GC_WORKFLOW_TRACE", trace)
	probes := f.recordDiscovery(t)
	yaml := filepath.Join(f.bd.dir, ".beads", "config.yaml")
	writeServeConfigFile(t, yaml, "gc.endpoint_origin: explicit\n")
	for range 4 {
		f.sweep(t)
	}
	lines, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	forks, err := os.ReadFile(probes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	n := bytes.Count(lines, []byte("serve scope-env-error"))
	dials := f.drainProbes(t)
	t.Logf("4 broken sweeps: traces=%d dials=%d forks=%d", n, dials, bytes.Count(forks, []byte("\n")))
	if n != 1 || dials != 0 || len(forks) != 0 {
		t.Error("want one trace and no discovery probes")
	}
	writeServeConfigFile(t, yaml, "gc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: 127.0.0.1\ndolt.port: 44008\ndolt.auto-start: false\n")
	f.sweep(t)
	f.checkPort(t, "44008")
}

func TestExpiredSweepPicksUpRotatedCredentials(t *testing.T) {
	for _, source := range []string{".env", "credentials"} {
		t.Run(source, func(t *testing.T) {
			f := primeExpiredSweep(t, false)
			path := filepath.Join(f.bd.dir, ".beads", ".env")
			prefix := "BEADS_DOLT_PASSWORD="
			if source == "credentials" {
				path = os.Getenv("BEADS_CREDENTIALS_FILE")
				prefix = "[127.0.0.1:3307]\npassword="
			}
			for _, phase := range []string{"before", "after"} {
				writeServeConfigFile(t, path, prefix+"fixture-"+phase+"\n")
				if phase == "before" {
					// Establish the old password through an already watched file.
					writeServeConfigFile(t, filepath.Join(f.city, "city.toml"), f.toml+"\n# initial credentials\n")
				}
				f.sweep(t)
				got, err := os.ReadFile(f.bd.log + ".rotation")
				if err != nil || strings.TrimSpace(string(got)) != phase {
					t.Fatalf("bd missed %s rotation phase (%v)", phase, err)
				}
			}
		})
	}
}

func TestExpiredSweepsDoNotRepeatDoltDiscovery(t *testing.T) {
	for _, scope := range []string{"managed", "rig"} {
		t.Run(scope, func(t *testing.T) {
			f := primeExpiredSweep(t, scope == "managed")
			startup := maps.Clone(f.env)
			log := f.recordDiscovery(t)
			query := workflowServeControlReadyQuery(f.agent)
			start := len(f.bd.calls(t))
			full, pack := loadCityConfigCalls.Load(), loadPrematerializedCityConfigCalls.Load()
			creds := hostedCredentialProbeLoads.Load()
			for i := range 4 {
				if _, err := nextWorkflowServeBeads(f.city, query, f.bd.dir, f.env); err != nil {
					t.Fatal(err)
				}
				if calls := f.bd.calls(t)[start+i:]; len(calls) != 1 || calls[0] != controlReadyBatchedReadyArgs {
					t.Fatalf("sweep %d spawned %q, want one batched ready", i+1, calls)
				}
			}
			probes, err := os.ReadFile(log)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			dials := f.drainProbes(t)
			full, pack = loadCityConfigCalls.Load()-full, loadPrematerializedCityConfigCalls.Load()-pack
			creds = hostedCredentialProbeLoads.Load() - creds
			t.Logf("4 sweeps: bd=4 config=%d prematerialized=%d credentials=%d dials=%d forks=%d",
				full, pack, creds, dials, bytes.Count(probes, []byte("\n")))
			if full != 0 || pack != 0 || creds != 0 || dials != 0 || len(probes) != 0 {
				t.Errorf("steady sweeps repeated discovery, subprocesses: %s", probes)
			}
			want := f.movePort(t)
			for range 2 {
				if _, err := nextWorkflowServeBeads(f.city, query, f.bd.dir, f.env); err != nil {
					t.Fatal(err)
				}
				f.checkPort(t, want)
			}
			if !maps.Equal(f.env, startup) {
				t.Fatal("refresh mutated the startup environment")
			}
		})
	}
}

func TestServeFollowSurvivesExpiredSweepSettingsErrors(t *testing.T) {
	for _, file := range []string{"city.toml", "dolt-state.json", "config.yaml"} {
		t.Run(file, func(t *testing.T) {
			f := primeExpiredSweep(t, file == "dolt-state.json")
			yaml := filepath.Join(f.bd.dir, ".beads", "config.yaml")
			switch file {
			case "city.toml":
				writeServeConfigFile(t, filepath.Join(f.city, file), "[workspace")
			case "dolt-state.json":
				writeServeConfigFile(t, managedDoltStatePath(f.city), "{")
			case "config.yaml":
				writeServeConfigFile(t, yaml, "gc.endpoint_origin: explicit\n")
			}
			prevOpen, prevWait := workflowServeOpenEventsProvider, workflowServeWaitForWake
			t.Cleanup(func() { workflowServeOpenEventsProvider, workflowServeWaitForWake = prevOpen, prevWait })
			ep := newTestProvider(t, t.TempDir())
			workflowServeOpenEventsProvider = func(io.Writer) (events.Provider, error) { return ep, nil }
			var want string
			workflowServeWaitForWake = func(<-chan workflowWatchResult, time.Duration, int) (bool, error) {
				if want != "" {
					return false, errServeTestStop
				}
				if file == "config.yaml" {
					writeServeConfigFile(t, yaml, "gc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: 127.0.0.1\ndolt.port: 44008\ndolt.auto-start: false\n")
					want = "44008"
				} else {
					want = f.movePort(t)
				}
				return false, nil
			}
			err := runWorkflowServeFollow(f.agent, f.city, f.bd.dir, workflowServeControlReadyQuery(f.agent), f.env, io.Discard)
			if !errors.Is(err, errServeTestStop) {
				t.Fatalf("follow exited before recovery: %v", err)
			}
			f.checkPort(t, want)
		})
	}
}

func TestExpiredSweepUsesCurrentRigDoltPort(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "bd")
	city, rig := t.TempDir(), t.TempDir()
	forgetServeConfigOnCleanup(t, city)
	dropControlReadySnapshotOnCleanup(t, rig)
	bd := installLoggingFakeBD(t, rig)
	writePort := func(port string) {
		writeServeConfigFile(t, filepath.Join(city, "city.toml"), fmt.Sprintf(`[workspace]
name = "test-city"
[[rigs]]
name = "ext"
prefix = "ex"
path = %q
dolt_port = %q
`, rig, port))
	}
	writePort("3307")
	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "ext"}
	query := workflowServeControlReadyQuery(agent)
	env, err := controllerWorkQueryEnv(city, workflowServeCityConfig(city), &agent)
	if err != nil {
		t.Fatal(err)
	}
	if env["GC_DOLT_PORT"] != "3307" || env["BEADS_DOLT_SERVER_PORT"] != "3307" {
		t.Fatalf("startup ports = %q, %q, want 3307", env["GC_DOLT_PORT"], env["BEADS_DOLT_SERVER_PORT"])
	}
	if _, err := nextWorkflowServeBeads(city, query, rig, env); err != nil {
		t.Fatalf("prime: %v", err)
	}

	// No event drops the snapshot and the serve loop keeps its startup env.
	writePort("44008")
	ageControlReadyCache(t, rig, workflowServeMaxIdleSleep)
	before := len(bd.calls(t))
	if _, err := nextWorkflowServeBeads(city, query, rig, env); err != nil {
		t.Fatalf("expired sweep: %v", err)
	}
	if calls := bd.calls(t)[before:]; len(calls) != 1 || calls[0] != controlReadyBatchedReadyArgs {
		t.Fatalf("expired sweep spawned %q, want the one batched ready", calls)
	}
	ports, err := os.ReadFile(bd.log + ".ports")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(ports)); got != "44008 44008" {
		t.Fatalf("expired bd ready got ports %q, want 44008 44008", got)
	}
}

// An idle dispatcher finds its snapshot expired at every capped sweep. Each of
// those sweeps runs the batched bd ready, so it must run bd the way the prime
// does, for the city the caller loaded: no line on the dispatcher's log every
// few seconds, on a city scope or on a rig rooted outside the city.
func TestAnExpiredSweepRunsBdForItsCityAndLogsNothing(t *testing.T) {
	for _, scope := range []string{"city", "external rig"} {
		t.Run(scope, func(t *testing.T) {
			c := setUpControlReadyPackCity(t)
			dir, agent := c.city, config.Agent{Name: config.ControlDispatcherAgentName}
			if scope == "external rig" {
				dir, agent.Dir = c.rig, "ext"
			}
			bd := installLoggingFakeBD(t, dir)
			query := workflowServeControlReadyQuery(agent)
			var logs bytes.Buffer
			restore := captureLogOutput(&logs)
			defer restore()

			if _, err := nextWorkflowServeBeads(c.city, query, dir, nil); err != nil {
				t.Fatalf("the listing that primes: %v", err)
			}
			for sweep := 1; sweep <= 3; sweep++ {
				ageControlReadySnapshotIfPrimed(dir, workflowServeMaxIdleSleep)
				before := len(bd.calls(t))
				if _, err := nextWorkflowServeBeads(c.city, query, dir, nil); err != nil {
					t.Fatalf("expired sweep %d: %v", sweep, err)
				}
				if calls := bd.calls(t)[before:]; len(calls) != 1 || calls[0] != controlReadyBatchedReadyArgs {
					t.Fatalf("expired sweep %d spawned %q, want the one batched ready", sweep, calls)
				}
			}
			if logs.Len() != 0 {
				t.Fatalf("the prime and 3 expired sweeps of a %s scope logged:\n%s", scope, logs.String())
			}
		})
	}
}

// An expired sweep guards the bd it runs the way the prime does. A bd that
// comes from a locked remote pack whose checkout has local changes is refused
// before it runs. A pack the bd does not come from is not the sweep's to
// check, as it is not the prime's.
func TestAnExpiredSweepGuardsBdAsThePrimeDoes(t *testing.T) {
	agent := config.Agent{Name: config.ControlDispatcherAgentName}
	query := workflowServeControlReadyQuery(agent)

	t.Run("bd from a dirty locked pack is refused", func(t *testing.T) {
		c := setUpControlReadyPackCity(t)
		bd := installLoggingFakeBDIn(t, c.city, filepath.Join(c.caches[0], "bin"))
		if _, err := nextWorkflowServeBeads(c.city, query, c.city, nil); err != nil {
			t.Fatalf("the listing that primes, with the pack clean: %v", err)
		}
		if err := os.WriteFile(filepath.Join(c.caches[0], ".dirty"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		// The pack's last clean verdict runs out, as its one-minute life does.
		config.ResetRemoteCacheValidationCache()
		ageControlReadySnapshotIfPrimed(c.city, workflowServeMaxIdleSleep)
		before := len(bd.calls(t))
		_, err := nextWorkflowServeBeads(c.city, query, c.city, nil)
		if err == nil || !strings.Contains(err.Error(), "has local worktree changes") {
			t.Fatalf("expired sweep with bd from a dirty pack: err = %v, want the dirty checkout refused", err)
		}
		if calls := bd.calls(t)[before:]; len(calls) != 0 {
			t.Fatalf("the refused sweep ran bd from the dirty pack: %q", calls)
		}
	})

	t.Run("a dirty pack bd does not come from", func(t *testing.T) {
		c := setUpControlReadyPackCity(t)
		bd := installLoggingFakeBD(t, c.city)
		if _, err := nextWorkflowServeBeads(c.city, query, c.city, nil); err != nil {
			t.Fatalf("the listing that primes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(c.caches[0], ".dirty"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		config.ResetRemoteCacheValidationCache()
		ageControlReadySnapshotIfPrimed(c.city, workflowServeMaxIdleSleep)
		before := len(bd.calls(t))
		if _, err := nextWorkflowServeBeads(c.city, query, c.city, nil); err != nil {
			t.Fatalf("expired sweep beside a dirty pack bd does not come from: %v", err)
		}
		if calls := bd.calls(t)[before:]; len(calls) == 0 {
			t.Fatal("the expired sweep ran no bd")
		}
	})
}
