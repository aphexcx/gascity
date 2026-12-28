package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// leasedStore is a MemStore whose claims carry a lease, as a bd-backed store's
// do. It records who each lease was renewed for. A renewal leaves the lease as it
// is, so that it is due again in the next round, unless ttl is set.
type leasedStore struct {
	*beads.MemStore
	clk     clock.Clock
	mu      sync.Mutex
	leases  map[string]time.Time // bead -> when its lease runs out
	ttl     time.Duration
	renewed []string
	refuse  map[string]error
	readErr error
	panics  int  // listings that panic first
	hang    bool // listings end only with the caller's context
	active  int
	peak    int // most listings at once
}

func (s *leasedStore) ClaimLeases(ctx context.Context) ([]beads.ClaimLease, error) {
	s.mu.Lock()
	s.active++
	s.peak = max(s.peak, s.active)
	broken := s.panics > 0
	s.panics--
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active--
	}()
	if broken {
		panic("a broken listing")
	}
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.readErr != nil {
		return nil, s.readErr
	}
	rows, err := s.List(beads.ListQuery{Status: "in_progress", TierMode: beads.TierBoth})
	s.mu.Lock()
	defer s.mu.Unlock()
	var leases []beads.ClaimLease
	for _, row := range rows {
		if expires, ok := s.leases[row.ID]; ok {
			leases = append(leases, beads.ClaimLease{BeadID: row.ID, Holder: row.Assignee, Labels: row.Labels, ExpiresAt: expires})
		}
	}
	return leases, err
}

func (s *leasedStore) RenewClaimLease(_ context.Context, id, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuse[id]; err != nil {
		return err
	}
	if s.ttl > 0 {
		s.leases[id] = s.clk.Now().Add(s.ttl)
	}
	s.renewed = append(s.renewed, id+" by "+holder)
	return nil
}

func (s *leasedStore) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.renewed
	s.renewed = nil
	slices.Sort(out)
	return out
}

type claimLeaseFixture struct {
	t       *testing.T
	cfg     *config.City
	store   *leasedStore
	sp      *runtime.Fake
	clk     *clock.Fake
	lane    claimLeaseLane
	log     bytes.Buffer
	session beads.Bead
	name    string
}

func newClaimLeaseFixture(t *testing.T) *claimLeaseFixture {
	t.Helper()
	clk := &clock.Fake{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	f := &claimLeaseFixture{
		t:     t,
		cfg:   &config.City{Agents: []config.Agent{{Name: "worker"}}},
		store: &leasedStore{MemStore: beads.NewMemStore(), clk: clk, leases: map[string]time.Time{}, refuse: map[string]error{}},
		sp:    runtime.NewFake(),
		clk:   clk,
		name:  "worker-1",
	}
	f.session = f.newSession(f.name, map[string]string{"pool_managed": "true"})
	return f
}

// newSession seeds an open session bead and starts its runtime, active now.
func (f *claimLeaseFixture) newSession(name string, extra map[string]string) beads.Bead {
	f.t.Helper()
	meta := map[string]string{"session_name": name, "template": "worker", "state": "active"}
	for k, v := range extra {
		meta[k] = v
	}
	session, err := f.store.Create(beads.Bead{Title: name, Type: sessionBeadType, Status: "open", Labels: []string{sessionBeadLabel}, Metadata: meta})
	if err != nil {
		f.t.Fatalf("seeding session %s: %v", name, err)
	}
	if err := f.sp.Start(context.Background(), name, runtime.Config{Command: "true"}); err != nil {
		f.t.Fatalf("starting %s: %v", name, err)
	}
	f.sp.SetActivity(name, f.clk.Now())
	return session
}

// claim seeds a ticket in progress. Its lease runs low, or is new in a store with a
// ttl.
func (f *claimLeaseFixture) claim(assignee string, labels ...string) string {
	f.t.Helper()
	return f.claimIn(f.store, assignee, labels...)
}

func (f *claimLeaseFixture) claimIn(store *leasedStore, assignee string, labels ...string) string {
	f.t.Helper()
	work, err := store.Create(beads.Bead{Title: "work of " + assignee, Type: "task", Labels: labels})
	if err != nil {
		f.t.Fatalf("seeding work: %v", err)
	}
	inProgress := "in_progress"
	if err := store.Update(work.ID, beads.UpdateOpts{Status: &inProgress, Assignee: &assignee}); err != nil {
		f.t.Fatalf("claiming %s: %v", work.ID, err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	left := time.Minute
	if store.ttl > 0 {
		left = store.ttl
	}
	store.leases[work.ID] = store.clk.Now().Add(left)
	return work.ID
}

func (f *claimLeaseFixture) setMeta(key, value string) {
	f.t.Helper()
	if err := f.store.SetMetadata(f.session.ID, key, value); err != nil {
		f.t.Fatalf("setting %s: %v", key, err)
	}
}

func (f *claimLeaseFixture) city() claimLeaseCity {
	return claimLeaseCity{cfg: f.cfg, sp: f.sp, sessions: f.store, stores: map[string]beads.Store{"the city": f.store}}
}

// round runs one round over the store and returns the leases it renewed.
func (f *claimLeaseFixture) round() []string {
	f.t.Helper()
	f.lane.renewStore(context.Background(), f.city(), "the city", f.clk, func(format string, args ...any) {
		fmt.Fprintf(&f.log, format+"\n", args...)
	})
	return f.store.take()
}

func (f *claimLeaseFixture) wantRound(why string, want ...string) {
	f.t.Helper()
	slices.Sort(want)
	if got := f.round(); !slices.Equal(got, want) {
		f.t.Fatalf("%s: renewed %q, want %q; log:\n%s", why, got, want, f.log.String())
	}
}

func TestClaimLeaseRoundRenewsEveryClaimOfALiveSession(t *testing.T) {
	f := newClaimLeaseFixture(t)
	named := f.newSession("city--overseer", map[string]string{"configured_named_identity": "overseer", "alias": "boss"})
	byID := f.claim(f.session.ID)
	byName := f.claim(f.name)
	byIdentity := f.claim("overseer")
	byAlias := f.claim("boss")
	f.claim("somebody-else")

	// Each lease is renewed as the name on the claim: bd refuses any other.
	f.wantRound("live holders",
		byID+" by "+f.session.ID, byName+" by "+f.name, byIdentity+" by overseer", byAlias+" by boss")
	if named.ID == f.session.ID || f.log.Len() != 0 {
		t.Fatalf("a round that renewed everything logged %q", f.log.String())
	}
}

func TestClaimLeaseRoundStopsWithTheSession(t *testing.T) {
	f := newClaimLeaseFixture(t)
	id := f.claim(f.name)
	f.wantRound("running", id+" by "+f.name)

	if err := f.sp.Stop(f.name); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	f.wantRound("the runtime is gone and the row is still open")

	if err := f.store.Close(f.session.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.wantRound("the row is closed")
}

func TestClaimLeaseRoundStopsForAQuietSession(t *testing.T) {
	f := newClaimLeaseFixture(t)
	id := f.claim(f.name)
	since := f.clk.Now()

	f.clk.Advance(defaultClaimLeaseQuietLimit)
	f.wantRound("quiet up to the limit, as in a long test run", id+" by "+f.name)
	f.clk.Advance(time.Second)
	f.wantRound("quiet past the limit")
	f.clk.Advance(time.Minute)
	f.wantRound("still quiet")
	if got := strings.Count(f.log.String(), "\n"); got != 1 || !strings.Contains(f.log.String(), f.name) || !strings.Contains(f.log.String(), id) || !strings.Contains(f.log.String(), since.Format(time.RFC3339)) {
		t.Fatalf("log = %q, want one line that names the session, the claim and its last activity", f.log.String())
	}

	f.sp.SetActivity(f.name, f.clk.Now())
	f.wantRound("at work again", id+" by "+f.name)
}

func TestClaimLeaseRoundUsesTheCitysOwnStallLimit(t *testing.T) {
	f := newClaimLeaseFixture(t)
	f.cfg.Session.ClaimHolderStallTimeout = "10m"
	id := f.claim(f.name)
	f.clk.Advance(10 * time.Minute)
	f.wantRound("inside the configured limit", id+" by "+f.name)
	f.clk.Advance(time.Second)
	f.wantRound("past the configured limit")
}

// A session of unknown activity cannot be called quiet.
func TestClaimLeaseRoundRenewsWhenActivityIsUnknown(t *testing.T) {
	f := newClaimLeaseFixture(t)
	id := f.claim(f.name)
	f.sp.SetActivity(f.name, time.Time{})
	f.clk.Advance(24 * time.Hour)
	f.wantRound("no activity on record", id+" by "+f.name)
}

func TestClaimLeaseRoundKeepsAQuietSessionThatWaitsOnPurpose(t *testing.T) {
	for name, arrange := range map[string]func(*claimLeaseFixture){
		"pinned": func(f *claimLeaseFixture) { f.setMeta("pin_awake", "true") },
		"holding for a long command": func(f *claimLeaseFixture) {
			f.setMeta("held_until", f.clk.Now().Add(3*defaultClaimLeaseQuietLimit).Format(time.RFC3339))
		},
		"asking a person": func(f *claimLeaseFixture) {
			f.sp.SetPendingInteraction(f.name, &runtime.PendingInteraction{RequestID: "q"})
		},
		"attached": func(f *claimLeaseFixture) { f.sp.SetAttached(f.name, true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaimLeaseFixture(t)
			id := f.claim(f.name)
			arrange(f)
			f.clk.Advance(2 * defaultClaimLeaseQuietLimit)
			f.wantRound(name, id+" by "+f.name)
		})
	}

	f := newClaimLeaseFixture(t)
	f.claim(f.name)
	f.setMeta("held_until", f.clk.Now().Add(time.Hour).Format(time.RFC3339))
	f.clk.Advance(2 * defaultClaimLeaseQuietLimit)
	f.wantRound("a hold that has run out")
}

// The harm this lane exists to end: a session whose window is full answers each
// message at once and does nothing, so it never goes quiet, and its claim looked
// alive for ten hours. Being pinned does not make it able to work.
func TestClaimLeaseRoundStopsAtAFullContextWindow(t *testing.T) {
	f := newClaimLeaseFixture(t)
	f.setMeta("pin_awake", "true")
	id := f.claim(f.name)
	rule := strings.Repeat("─", 80)
	box := "\n" + rule + "\n❯ \n" + rule + "\n"
	f.sp.SetPeekOutput(f.name, "❯ go on\n  ⎿  Context limit reached · /compact or /clear to continue\n"+box)
	f.wantRound("full window, active this second")
	if !strings.Contains(f.log.String(), "context window is full") {
		t.Fatalf("log = %q, want the reason", f.log.String())
	}

	f.sp.SetPeekOutput(f.name, "⏺ Compacted. Going on.\n"+box)
	f.wantRound("cleared", id+" by "+f.name)
}

// In a store two cities share, a holder's name says nothing about whose session
// it is: both may run an "overseer".
func TestClaimLeaseRoundLeavesAnotherCitysClaimAlone(t *testing.T) {
	f := newClaimLeaseFixture(t)
	f.cfg.Federation.Identity = "here"
	f.newSession("city--overseer", map[string]string{"configured_named_identity": "overseer"})
	f.claim("overseer", "owner:there")
	own := f.claim("overseer", "owner:here")
	handed := f.claim("overseer", "owner:there", "handoff:here")
	f.wantRound("shared store", own+" by overseer", handed+" by overseer")
}

// Every renewal is a transaction of the store, so a lease is renewed when it has
// little time left, and one that has run out is taken up again.
func TestClaimLeaseRoundRenewsOnlyALeaseThatRunsLow(t *testing.T) {
	f := newClaimLeaseFixture(t)
	id := f.claim(f.name)
	f.claim(f.name)
	f.store.ttl = 5 * time.Minute
	want := f.round()
	if len(want) != 2 || !strings.HasPrefix(want[0], id) {
		t.Fatalf("first round renewed %q, want both claims", want)
	}
	f.clk.Advance(time.Minute)
	f.wantRound("a minute on")
	f.clk.Advance(time.Minute)
	f.wantRound("two minutes on", want...)
	f.clk.Advance(time.Hour)
	f.wantRound("run out while the machine slept", want...)
}

// A ticket assigned by a plain update has no lease. Renewing would grant one,
// which changes the ticket.
func TestClaimLeaseRoundLeavesAClaimWithoutALeaseAlone(t *testing.T) {
	f := newClaimLeaseFixture(t)
	delete(f.store.leases, f.claim(f.name))
	f.wantRound("assigned by hand")
}

func TestClaimLeaseRoundReportsAStoreItCannotRead(t *testing.T) {
	f := newClaimLeaseFixture(t)
	f.claim(f.name)
	f.claim(f.name)
	f.store.readErr = errors.New("connection refused")
	f.wantRound("the store is away")
	if got := f.log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "the city") || !strings.Contains(got, "connection refused") {
		t.Fatalf("log = %q, want one line for the store", got)
	}
}

func TestClaimLeaseRoundGoesOnPastARefusal(t *testing.T) {
	f := newClaimLeaseFixture(t)
	lost, broken, broken2, good := f.claim(f.name), f.claim(f.name), f.claim(f.name), f.claim(f.name)
	f.store.refuse[lost] = beads.ErrClaimLeaseNotHeld
	f.wantRound("one claim ended since the snapshot", broken+" by "+f.name, broken2+" by "+f.name, good+" by "+f.name)
	if f.log.Len() != 0 {
		t.Fatalf("a claim that merely ended was reported: %q", f.log.String())
	}

	f.store.refuse[broken] = errors.New("connection refused")
	f.store.refuse[broken2] = errors.New("connection refused")
	f.wantRound("the store refused two", good+" by "+f.name)
	if got := f.log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "2 of 3") || !strings.Contains(got, "connection refused") {
		t.Fatalf("log = %q, want one line for both", got)
	}
}

// runtime is a city over the fixture's store and the rigs' stores.
func (f *claimLeaseFixture) runtime(rigs map[string]beads.Store) *CityRuntime {
	for name := range rigs {
		f.cfg.Rigs = append(f.cfg.Rigs, config.Rig{Name: name, Path: f.t.TempDir()})
	}
	return &CityRuntime{
		cityPath:            f.t.TempDir(),
		cityName:            "lease-city",
		cfg:                 f.cfg,
		sp:                  f.sp,
		standaloneCityStore: f.store,
		standaloneRigStores: rigs,
		sessionDrains:       newDrainTracker(),
		rec:                 events.Discard,
		stdout:              io.Discard,
		stderr:              io.Discard,
	}
}

// A tick can take longer than a lease lasts, so here none ever comes. No lease of
// a working session may run out, not that of a ticket claimed later, and not
// because another store hangs or a round panicked.
func TestClaimLeaseLoopNeedsNoTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newClaimLeaseFixture(t)
		newRig := func() *leasedStore {
			return &leasedStore{MemStore: beads.NewMemStore(), leases: map[string]time.Time{}}
		}
		panicky, hung := newRig(), newRig()
		panicky.panics, hung.hang = 1, true
		for _, store := range []*leasedStore{f.store, panicky} {
			store.clk, store.ttl = clock.Real{}, 5*time.Minute
		}
		f.sp.SetActivity(f.name, time.Now())
		held := map[string]*leasedStore{f.claim(f.name): f.store, "panicky " + f.claimIn(panicky, f.name): panicky}
		cr := f.runtime(map[string]beads.Store{"panicky": panicky, "hung": hung})
		cr.startTickDeltaLanes(t.Context(), nil)

		for minute := range 30 {
			<-time.After(time.Minute)
			if minute == 10 {
				held[f.claim(f.name)] = f.store
			}
			for id, store := range held {
				store.mu.Lock()
				left := time.Until(store.leases[strings.TrimPrefix(id, "panicky ")])
				store.mu.Unlock()
				if left <= 0 {
					t.Fatalf("minute %d: the lease of %s ran out %s ago under a live holder", minute, id, -left)
				}
			}
		}
		if n := len(panicky.take()); n < 7 || n > 20 {
			t.Fatalf("%d renewals of one lease in 30 minutes, want about one in two minutes", n)
		}
		<-cr.tickDeltaLanes.cancelLanes() // as a city stop does
		if hung.peak != 1 {
			t.Fatalf("%d rounds at once in a store that hangs, want one", hung.peak)
		}
	})
}

// The controller's own stores are a policy wrapper over a cache over the backend. A
// wrapper that hides the backend's leases would switch the renewal off without a
// word.
func TestClaimLeaseCityNamesTheStoresWithLeases(t *testing.T) {
	f := newClaimLeaseFixture(t)
	leased := wrapStoreWithBeadPolicies(beads.NewCachingStoreForTest(f.store, nil), f.cfg)
	cr := f.runtime(map[string]beads.Store{"leased": leased, "plain": beads.NewMemStore(), "suspended": leased})
	cr.standaloneCityStore = leased
	for i := range f.cfg.Rigs {
		f.cfg.Rigs[i].Suspended = f.cfg.Rigs[i].Name == "suspended"
	}
	city := cr.claimLeaseCity()
	if got, want := slices.Sorted(maps.Keys(city.stores)), []string{"rig leased", "the city"}; !slices.Equal(got, want) {
		t.Fatalf("stores = %q, want %q", got, want)
	}
	if city.cfg != f.cfg || city.sp == nil || city.sessions == nil {
		t.Fatalf("city = %+v, want the runtime's configuration, provider and session store", city)
	}
}

// The emitting wrapper carries the lease methods for every engine, so it has to say
// whether the engine behind it keeps leases.
func TestTheEmittingClassStoreOnlyAdvertisesLeasesItsEngineKeeps(t *testing.T) {
	wrap := func(engine beads.Store) beads.Store {
		return splitClassRoutes(engine).withCLIEmission(t.TempDir()).stores[coordclass.ClassGraph]
	}
	plain := wrap(beads.NewMemStore())
	if _, ok := beads.ClaimLeaseRenewerFor(plain); ok {
		t.Error("an engine without leases was taken for one that keeps them")
	}
	direct, ok := plain.(beads.ClaimLeaseRenewer)
	if !ok {
		t.Fatal("the wrapper does not carry the lease methods; the rest of this row says nothing")
	}
	if _, err := direct.ClaimLeases(context.Background()); !errors.Is(err, beads.ErrClaimLeaseUnsupported) {
		t.Errorf("ClaimLeases: %v, want ErrClaimLeaseUnsupported", err)
	}
	if err := direct.RenewClaimLease(context.Background(), "gc-1", "worker-1"); !errors.Is(err, beads.ErrClaimLeaseUnsupported) {
		t.Errorf("RenewClaimLease: %v, want ErrClaimLeaseUnsupported", err)
	}

	f := newClaimLeaseFixture(t)
	id := f.claim(f.name)
	renewer, ok := beads.ClaimLeaseRenewerFor(wrap(f.store))
	if !ok {
		t.Fatal("the wrapper hides the leases of its engine")
	}
	if err := renewer.RenewClaimLease(context.Background(), id, f.name); err != nil {
		t.Fatal(err)
	}
	if got, want := f.store.take(), []string{id + " by " + f.name}; !slices.Equal(got, want) {
		t.Fatalf("renewed %q, want %q", got, want)
	}
}
