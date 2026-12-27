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
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// cityServerFake is a provider on a shared server with a chosen answer to who
// uses it.
type cityServerFake struct {
	*runtime.Fake
	refusal   error
	unowned   []runtime.UnownedSession
	ownersErr error
	tokens    map[string]string // session name -> the token its process carries
	reclaimed []string
	claims    int
	released  int
}

func (p *cityServerFake) CheckCityServer() error { return p.refusal }

func (p *cityServerFake) ClaimCityServer() (io.Closer, error) {
	if p.refusal != nil {
		return nil, p.refusal
	}
	p.claims++
	return cityServerFakeClaim{p}, nil
}

func (p *cityServerFake) UnownedSessions() ([]runtime.UnownedSession, error) {
	return p.unowned, p.ownersErr
}

func (p *cityServerFake) ReclaimSession(name, token string) (bool, error) {
	if p.tokens[name] != token {
		return false, nil
	}
	p.reclaimed = append(p.reclaimed, name)
	return true, p.Start(context.Background(), name, runtime.Config{})
}

type cityServerFakeClaim struct{ p *cityServerFake }

func (c cityServerFakeClaim) Close() error { c.p.released++; return nil }

// registeredFakeCities writes and registers one file-store city per name and
// serves each from its own provider in the returned map.
func registeredFakeCities(t *testing.T, names ...string) (*supervisor.Registry, map[string]string, map[string]*cityServerFake) {
	t.Helper()
	t.Setenv("GC_HOME", t.TempDir())
	clearInheritedBeadsEnv(t)
	reg := supervisor.NewRegistry(supervisor.RegistryPath())
	paths, providers := make(map[string]string), make(map[string]*cityServerFake)
	for _, name := range names {
		cityPath := canonicalTestPath(filepath.Join(shortSocketTempDir(t, "gc-owner-"), name))
		if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeCityRuntimeConfigNamed(t, filepath.Join(cityPath, "city.toml"), name, "fake")
		if err := reg.Register(cityPath, name); err != nil {
			t.Fatal(err)
		}
		paths[name], providers[name] = cityPath, &cityServerFake{Fake: runtime.NewFake()}
	}
	old := buildSessionProviderByName
	buildSessionProviderByName = func(_ *config.City, _ string, _ config.SessionConfig, cityName, _ string) (runtime.Provider, error) {
		return providers[cityName], nil
	}
	t.Cleanup(func() { buildSessionProviderByName = old })
	return reg, paths, providers
}

func reconcileFakeCities(t *testing.T, reg *supervisor.Registry) (*cityRegistry, string) {
	t.Helper()
	cities := newCityRegistry()
	var stdout, stderr lockedBuffer
	reconcileCities(context.Background(), reg, cities, supervisor.PublicationConfig{}, &stdout, &stderr)
	t.Cleanup(func() {
		running := make(map[string]*managedCity)
		cities.ReadCallback(func(cities map[string]*managedCity, _ map[string]cityInitProgress, _ map[string]*initFailRecord, _ map[string]*panicRecord) {
			for path, mc := range cities {
				running[path] = mc
			}
		})
		for path, mc := range running {
			if err := stopManagedCity(mc, path, io.Discard); err != nil {
				t.Error(err)
			}
		}
	})
	return cities, stderr.String()
}

func cityIsManaged(cities *cityRegistry, path string) bool {
	managed := false
	cities.ReadCallback(func(cities map[string]*managedCity, _ map[string]cityInitProgress, _ map[string]*initFailRecord, _ map[string]*panicRecord) {
		managed = cities[path] != nil
	})
	return managed
}

// A second supervisor that is given a city another one serves loses the
// controller lock. The runtime it built for the attempt is discarded, and with
// it nothing of the live city's.
func TestLostControllerLockLeavesTheLiveCitysSessions(t *testing.T) {
	reg, paths, providers := registeredFakeCities(t, "alpha")
	if err := providers["alpha"].Start(context.Background(), "one", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	holdReleasableControllerLock(t, paths["alpha"])

	cities, stderr := reconcileFakeCities(t, reg)

	if cityIsManaged(cities, paths["alpha"]) || !strings.Contains(stderr, "controller lock") {
		t.Fatalf("the start did not lose the controller lock:\n%s", stderr)
	}
	if !providers["alpha"].IsRunning("one") {
		t.Errorf("the discarded runtime stopped the live city's session:\n%s", stderr)
	}
}

// One refused city is one init failure with a backoff. The supervisor and its
// other cities run on, and the next pass does not start the city again.
func TestRefusedCityLeavesTheSupervisorsOtherCitiesRunning(t *testing.T) {
	reg, paths, providers := registeredFakeCities(t, "alpha", "beta")
	refusal := errors.New(`tmux socket "beta" is in use by the city at /made-up/beta`)
	providers["beta"].refusal = refusal
	prepared := stubSupervisorPrepare(t, func(int) error { return nil })

	cities, stderr := reconcileFakeCities(t, reg)

	if !cityIsManaged(cities, paths["alpha"]) || cityIsManaged(cities, paths["beta"]) {
		t.Fatalf("managed: alpha=%v beta=%v, want only alpha\n%s", cityIsManaged(cities, paths["alpha"]), cityIsManaged(cities, paths["beta"]), stderr)
	}
	if held := providers["alpha"].claims - providers["alpha"].released; held != 1 {
		t.Errorf("the running city holds %d claims on its server, want one", held)
	}
	if *prepared != 1 {
		t.Errorf("%d cities were prepared, want the refused one untouched", *prepared)
	}
	rec := initFailureRecordFor(cities, paths["beta"])
	if rec == nil || rec.lastError != refusal.Error() || rec.backoff.IsZero() {
		t.Fatalf("init failure = %+v, want the refusal with a backoff", rec)
	}
	var again lockedBuffer
	reconcileCities(context.Background(), reg, cities, supervisor.PublicationConfig{}, io.Discard, &again)
	if strings.Contains(again.String(), refusal.Error()) {
		t.Errorf("the refused start loops: the next pass tried it again:\n%s", again.String())
	}
}

// A previous gc of the same city that is still stopping reads as the held
// controller lock it is, so gc start waits for it and tries again.
func TestCityStillServedByAnotherGcFailsAsAHeldControllerLock(t *testing.T) {
	reg, paths, providers := registeredFakeCities(t, "alpha")
	providers["alpha"].refusal = fmt.Errorf("tmux socket %q: %w", "alpha", runtime.ErrCityServedElsewhere)

	cities, stderr := reconcileFakeCities(t, reg)

	rec := initFailureRecordFor(cities, paths["alpha"])
	if rec == nil || !strings.HasPrefix(rec.lastError, "controller lock: controller already running") {
		t.Fatalf("init failure = %+v, want the held controller lock\n%s", rec, stderr)
	}
}

func TestShutdownReleasesTheServerClaimAfterTheLastStop(t *testing.T) {
	sp := &cityServerFake{Fake: runtime.NewFake()}
	cr := serverLifecycleCityRuntime(t, sp)
	if err := cr.claimServers(); err != nil {
		t.Fatal(err)
	}
	if sp.claims != 1 || sp.released != 0 {
		t.Fatalf("claims=%d released=%d before shutdown, want 1 and 0", sp.claims, sp.released)
	}
	cr.shutdown()
	if sp.released != 1 {
		t.Errorf("released %d claims at shutdown, want 1", sp.released)
	}
}

// A provider change onto a server another city uses is refused before a single
// session of this city is stopped.
func TestProviderSwapOntoAServerInUseKeepsTheSessions(t *testing.T) {
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeConfig(t, tomlPath, "fake")
	cfg, err := config.Load(osFS{}, tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newSessionProviderForCityByName(cfg, "tmux", config.SessionConfig{}, "test-city", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	claim, err := claimCityServers(cityServers(other))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = claim.Close() })

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "one", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath: cityPath, CityName: "test-city", TomlPath: tomlPath, Cfg: cfg, SP: sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops: newDrainOps(sp), Rec: events.Discard, Stdout: &stdout, Stderr: &stderr,
	})
	cs := newControllerState(context.Background(), cfg, sp, events.NewFake(), "test-city", cityPath)
	cs.cityBeadStore = beads.NewMemStore()
	cr.setControllerState(cs)

	writeCityRuntimeConfig(t, tomlPath, "tmux")
	lastProviderName := "fake"
	reply := cr.reloadConfigTraced(context.Background(), &lastProviderName, cityPath, nil, reloadSourceManual)

	if reply.Outcome != reloadOutcomeFailed || !strings.Contains(reply.Error, "[session] socket") {
		t.Errorf("reload = %+v, want a refusal that names [session] socket", reply)
	}
	if lastProviderName != "fake" || !sp.IsRunning("one") {
		t.Errorf("provider %q, session running %v; want the old provider and its session kept", lastProviderName, sp.IsRunning("one"))
	}
}

// Sessions without a readable owner come back only by the token this city
// recorded for them. Everything left alone is named, one line per reason.
func TestAdoptionReclaimsByTokenAndNamesTheRest(t *testing.T) {
	store := beads.NewMemStore()
	for name, token := range map[string]string{"lost": "right", "impostor": "ours"} {
		if _, err := store.Create(beads.Bead{Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: map[string]string{
			"session_name": name, "state": "active", "instance_token": token,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	unowned := []runtime.UnownedSession{{Name: "lost"}, {Name: "impostor"}, {Name: "stray"}, {Name: "one", CityPath: "/made-up/other"}, {Name: "two", CityPath: "/made-up/other"}}
	for _, dryRun := range []bool{true, false} {
		sp := &cityServerFake{Fake: runtime.NewFake(), unowned: unowned, tokens: map[string]string{"lost": "right", "impostor": "theirs"}}
		var stderr bytes.Buffer
		result, _ := runAdoptionBarrier(t.TempDir(), sessionFrontDoor(store), sp, &config.City{}, "alpha", clock.Real{}, &stderr, dryRun)
		if result.Adopted != 0 {
			t.Errorf("dryRun=%v: adopted %d unowned session(s)", dryRun, result.Adopted)
		}
		wantReclaimed, wantUnknown := "lost", "leaving 2 session(s) without a readable owner alone: impostor, stray"
		if dryRun {
			wantReclaimed, wantUnknown = "", "leaving 3 session(s) without a readable owner alone: lost, impostor, stray"
		}
		if got := strings.Join(sp.reclaimed, ","); got != wantReclaimed {
			t.Errorf("dryRun=%v: reclaimed %q, want %q", dryRun, got, wantReclaimed)
		}
		log := stderr.String()
		if !strings.Contains(log, wantUnknown+"\n") || !strings.Contains(log, "leaving 2 session(s) of another city alone: one (/made-up/other), two (/made-up/other)\n") || strings.Count(log, "\n") != 2 {
			t.Errorf("dryRun=%v: log = %q, want one line per reason", dryRun, log)
		}
	}
}

// Owners that cannot be read are reported, and the sessions the provider still
// lists as the city's own are adopted: another backend may have answered.
func TestAdoptionGoesOnWhenOwnersCannotBeRead(t *testing.T) {
	sp := &cityServerFake{Fake: runtime.NewFake(), ownersErr: errors.New("server busy")}
	if err := sp.Start(context.Background(), "own", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	result, passed := runAdoptionBarrier(t.TempDir(), sessionFrontDoor(beads.NewMemStore()), sp, &config.City{}, "alpha", clock.Real{}, &stderr, false)
	if result.Adopted != 1 || !passed || !strings.Contains(stderr.String(), "reading session owners: server busy") {
		t.Errorf("adopted %d (passed=%v), log %q; want the session adopted and the failure named", result.Adopted, passed, stderr.String())
	}
}
