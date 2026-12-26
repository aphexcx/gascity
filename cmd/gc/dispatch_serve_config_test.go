package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// A control dispatcher's drain reads the city config to open the store its
// ready cache primes from. These tests drive the drain's listing through the
// default list path the serve loop uses (nextWorkflowServeBeads) and record the
// config each prime is handed. Apart from the settled clock writeServeConfigCity
// gives the memo (settleServeConfigClock), they use no helper newer than the
// change they guard.

const serveConfigCityToml = `[workspace]
name = "serve-config"
provider = "claude"

[providers.claude]
base = "builtin:claude"
`

const serveConfigProbeProvider = `
[providers.probe]
base = "builtin:claude"
`

const serveConfigImportedPackToml = `[pack]
name = "extra"
schema = 2
`

const serveConfigNamedSession = `
[[named_session]]
template = "captain"
scope = "city"
mode = "always"
`

func writeServeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeServeConfigCity writes a city whose config is composed from city.toml,
// the city's pack.toml and one pack the city imports. It returns the city path
// and the path of the imported pack's pack.toml. The memo runs on a settled
// clock for the test (settleServeConfigClock): the city's files count as
// written before the test began.
func writeServeConfigCity(t *testing.T) (cityPath, importedPack string) {
	t.Helper()
	settleServeConfigClock(t)
	configureIsolatedRuntimeEnv(t)
	cityPath = t.TempDir()
	importedPack = filepath.Join(cityPath, "assets", "extra", "pack.toml")
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml)
	writeServeConfigFile(t, filepath.Join(cityPath, "pack.toml"), `[pack]
name = "serve-config"
schema = 2

[imports.extra]
source = "./assets/extra"
`)
	writeServeConfigFile(t, importedPack, serveConfigImportedPackToml)
	writeServeConfigFile(t, filepath.Join(cityPath, "assets", "extra", "agents", "captain", "agent.toml"), "scope = \"city\"\n")
	writeServeConfigFile(t, filepath.Join(cityPath, "assets", "extra", "agents", "captain", "prompt.md"), "You are the captain.\n")
	return cityPath, importedPack
}

// serveDrainPrimes records the config each ready cache prime of one scope was
// handed. ready, when set, decides from that config whether the prime's store
// holds one ready control bead; otherwise every prime's store is empty.
type serveDrainPrimes struct {
	mu    sync.Mutex
	cfgs  []*config.City
	ready func(*config.City) bool
}

func (p *serveDrainPrimes) all() []*config.City {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*config.City(nil), p.cfgs...)
}

func recordServeDrainPrimes(t *testing.T, dir string) *serveDrainPrimes {
	t.Helper()
	primes := &serveDrainPrimes{}
	installControlReadyCacheSourcesFn(t, dir, func(_, _ string, cfg *config.City) ([]beads.Store, []beads.Store, error) {
		primes.mu.Lock()
		primes.cfgs = append(primes.cfgs, cfg)
		seed := primes.ready != nil && primes.ready(cfg)
		primes.mu.Unlock()
		store := newCloseCountingStore(t, seed)
		return []beads.Store{store}, []beads.Store{store}, nil
	})
	return primes
}

// listServeDrain runs one drain's listing for the city's control dispatcher,
// then expires the ready snapshot it primed so the next listing primes again,
// the way an idle sweep finds an expired snapshot.
func listServeDrain(t *testing.T, cityPath string) {
	t.Helper()
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})
	if _, err := nextWorkflowServeBeads(cityPath, query, cityPath, nil); err != nil {
		t.Fatalf("listing the control dispatcher's queue: %v", err)
	}
	forceControlReadyCacheStale(t, cityPath)
}

func hasNamedSessionFor(cfg *config.City, template string) bool {
	if cfg == nil {
		return false
	}
	for _, ns := range cfg.NamedSessions {
		if ns.Template == template || strings.HasSuffix(ns.Template, "."+template) {
			return true
		}
	}
	return false
}

func hasProbeProvider(cfg *config.City) bool {
	if cfg == nil {
		return false
	}
	_, ok := cfg.Providers["probe"]
	return ok
}

// An idle dispatcher drains every few seconds, and every drain composed the
// whole city config again: city.toml, every imported pack, convention
// discovery. That was most of its system calls. While no file the config came
// from changes, the drains must share one load.
//
// Not parallel: loadCityConfigCalls is process-wide.
func TestServeDrainsLoadTheCityConfigOnceWhileItsFilesAreUnchanged(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	primes := recordServeDrainPrimes(t, cityPath)

	const drains = 5
	before := loadCityConfigCalls.Load()
	for i := 0; i < drains; i++ {
		listServeDrain(t, cityPath)
	}
	loads := loadCityConfigCalls.Load() - before

	cfgs := primes.all()
	if len(cfgs) != drains {
		t.Fatalf("ready cache primes = %d, want %d (one per drain)", len(cfgs), drains)
	}
	for i, cfg := range cfgs {
		if cfg == nil {
			t.Fatalf("prime %d was handed no config", i+1)
		}
	}
	if loads != 1 {
		t.Fatalf("%d drains loaded the city config %d times, want 1: no file the config came from changed between them", drains, loads)
	}
}

// A config read once must still be read again when city.toml changes while the
// dispatcher runs: the next drain opens its store with the edited config.
func TestServeDrainReadsCityTomlAgainWhenItChanges(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	primes := recordServeDrainPrimes(t, cityPath)

	listServeDrain(t, cityPath)
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigProbeProvider)
	listServeDrain(t, cityPath)

	cfgs := primes.all()
	if len(cfgs) != 2 {
		t.Fatalf("ready cache primes = %d, want 2", len(cfgs))
	}
	if hasProbeProvider(cfgs[0]) {
		t.Fatal("the first drain's config already has the provider the edit adds")
	}
	if !hasProbeProvider(cfgs[1]) {
		t.Fatal("the drain after city.toml was edited still used the config from before the edit")
	}
}

// The same holds for a pack the city imports: editing its pack.toml reaches
// the next drain.
func TestServeDrainReadsAnImportedPackAgainWhenItChanges(t *testing.T) {
	cityPath, importedPack := writeServeConfigCity(t)
	primes := recordServeDrainPrimes(t, cityPath)

	listServeDrain(t, cityPath)
	writeServeConfigFile(t, importedPack, serveConfigImportedPackToml+serveConfigNamedSession)
	listServeDrain(t, cityPath)

	cfgs := primes.all()
	if len(cfgs) != 2 {
		t.Fatalf("ready cache primes = %d, want 2", len(cfgs))
	}
	if hasNamedSessionFor(cfgs[0], "captain") {
		t.Fatal("the first drain's config already has the named session the pack edit adds")
	}
	if !hasNamedSessionFor(cfgs[1], "captain") {
		t.Fatal("the drain after the imported pack.toml was edited still used the config from before the edit")
	}
}

// A city.toml broken by an edit (or caught half-written) must not change which
// store the dispatcher opens: the drain keeps the config it had, and the fixed
// file is read on the drain after the fix.
func TestServeDrainKeepsItsConfigWhileCityTomlIsBroken(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	primes := recordServeDrainPrimes(t, cityPath)

	listServeDrain(t, cityPath)
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), "[workspace\nname = \n")
	listServeDrain(t, cityPath)
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigProbeProvider)
	listServeDrain(t, cityPath)

	cfgs := primes.all()
	if len(cfgs) != 3 {
		t.Fatalf("ready cache primes = %d, want 3", len(cfgs))
	}
	if cfgs[1] == nil || cfgs[1] != cfgs[0] {
		t.Fatalf("the drain that met a broken city.toml was handed %p, want the config it had before (%p)", cfgs[1], cfgs[0])
	}
	if !hasProbeProvider(cfgs[2]) {
		t.Fatal("the drain after city.toml was fixed did not read the fixed file")
	}
}

// The follow loop itself: an edit to city.toml made while the dispatcher
// serves reaches it. The edited config is what lets the prime's store hold a
// ready control bead, so the loop ends only once a drain opened its store with
// the edited config and dispatched that bead.
func TestServeFollowPicksUpACityTomlEditWhileItServes(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	setServeFollowTimings(t, 20*time.Millisecond, 20*time.Millisecond)
	prevControl, prevProvider := controlDispatcherServe, workflowServeOpenEventsProvider
	t.Cleanup(func() { controlDispatcherServe, workflowServeOpenEventsProvider = prevControl, prevProvider })
	ep := newTestProvider(t, t.TempDir())
	workflowServeOpenEventsProvider = func(io.Writer) (events.Provider, error) { return ep, nil }

	primes := recordServeDrainPrimes(t, cityPath)
	var editOnce sync.Once
	primes.ready = func(cfg *config.City) bool {
		editOnce.Do(func() {
			// The first prime has read the config. Edit it, and say so on the
			// event bus the way a write to the dispatcher's ledger would.
			writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigProbeProvider)
			ep.Record(events.Event{Type: events.BeadUpdated, Actor: "worker", Subject: "zz-unplaced1"})
		})
		return hasProbeProvider(cfg)
	}
	var dispatched []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		dispatched = append(dispatched, beadID)
		return errServeTestStop
	}

	agent := config.Agent{Name: config.ControlDispatcherAgentName}
	err := runServeFollowUntilStopped(t, agent, cityPath, cityPath, workflowServeControlReadyQuery(agent))
	if !errors.Is(err, errServeTestStop) {
		t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
	}
	if len(dispatched) != 1 {
		t.Fatalf("dispatched = %q, want the one bead the edited config's store holds", dispatched)
	}
	cfgs := primes.all()
	if hasProbeProvider(cfgs[0]) || !hasProbeProvider(cfgs[len(cfgs)-1]) {
		t.Fatalf("primes did not move from the config before the edit to the edited one (%d primes)", len(cfgs))
	}
}
