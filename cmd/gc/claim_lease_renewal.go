package main

// Claim leases: the controller proves a claim holder alive.
//
// A claim in a bd-backed store carries a lease that runs out after a few
// minutes. Renewing it used to be each worker's own duty, so every worker wrote
// a loop, and a loop outlives what it speaks for: a session that could not take
// one more turn looked alive for ten hours because its loop was. The lease now
// says what the controller can see for itself. It renews the lease of each ticket
// in progress whose holder is a live session of this city, and stops when that
// session is gone or stuck; the lease then runs out by itself.
//
// Renewing never decides anything about the work. Whether a lease that has run
// out costs the holder its claim stays with bd reclaim and
// auto_reclaim_stale_claims. Nor does it hand out leases: a claim that has none,
// such as a ticket assigned by a plain update, is left as it is.
//
// # Whose claim it is
//
// The store may be shared with another city, and then a holder's NAME says little:
// both cities may run a session of that name. A claim is this city's when it is under a
// session's own id, when the session that the hook wrote on it is this city's, or, for a
// claim made past the hook, when something else shows it (claimLeaseHolder). A ticket
// that another city owns is left alone all the same, and so is a claim under a name
// whose lease another replica of the store granted.
//
// # Off the tick
//
// A tick can take longer than a lease lasts, so the renewal runs on a timer of its
// own and takes nothing from the tick: each round reads the configuration, the
// stores, the claims and the sessions itself. Each store has its own worker, so one
// that hangs holds up nobody else's leases.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/federation"
	"github.com/gastownhall/gascity/internal/runtime"
)

const (
	// claimLeaseRoundEvery is how often each store's leases are looked at.
	claimLeaseRoundEvery = time.Minute

	// claimLeaseRenewBelow is the time left on a lease under which it is renewed.
	// Every renewal is a transaction of the store, so a fresh lease is left alone;
	// of bd's five minutes this leaves room for two rounds that fail.
	claimLeaseRenewBelow = 3*time.Minute + 30*time.Second

	// claimLeaseRoundTimeout ends a store's round, so that a later one can try
	// again. A bd program that already runs is ended by its own time limit.
	claimLeaseRoundTimeout = 2 * time.Minute

	// defaultClaimLeaseQuietLimit is how long a holder may show no activity
	// before its leases are no longer renewed, in a city that does not set
	// [session] claim_holder_stall_timeout. It is long because a healthy session is
	// often quiet for an hour or two, while a long job runs or an answer is due,
	// and a lease let go too early makes a working lane look dead.
	defaultClaimLeaseQuietLimit = 3 * time.Hour
)

// claimLeaseCity is the city as one round sees it.
type claimLeaseCity struct {
	path     string
	cfg      *config.City
	sp       runtime.Provider
	store    beads.Store // the city's own tickets
	sessions beads.Store
	rigs     map[string]beads.Store // the rigs in service
	stores   map[string]beads.Store // those whose claims carry leases, by scope
	node     func() (string, error) // the name that leases are granted under here
}

// claimLeaseLane renews the claim leases of one city. The zero value is ready to
// use.
type claimLeaseLane struct {
	mu   sync.Mutex
	busy map[string]bool // the work on a store that still runs
	node string          // the name of this replica, as last read
	// withheld remembers, by scope, why a ticket, a session's claims or the whole store
	// were last not renewed, so a standing reason is logged once.
	withheld map[string]map[string]string
}

// What a withheld reason is about: the kind, and behind it which one.
const (
	withheldTicket  = "ticket "
	withheldSession = "session "
	withheldStore   = "store"
)

// take marks name as at work, or reports that it still is.
func (l *claimLeaseLane) take(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[name] {
		return false
	}
	if l.busy == nil {
		l.busy = make(map[string]bool)
	}
	l.busy[name] = true
	return true
}

func (l *claimLeaseLane) release(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.busy, name)
}

// claimLeaseCity reads the city for one round. It is read afresh each time, because a
// config edit closes the stores and opens new ones.
func (cr *CityRuntime) claimLeaseCity() claimLeaseCity {
	cr.serviceStateMu.RLock()
	city := claimLeaseCity{path: cr.cityPath, cfg: cr.cfg, sp: cr.sp, stores: make(map[string]beads.Store)}
	cr.serviceStateMu.RUnlock()
	city.store = cr.cityBeadStore()
	city.sessions = resolveSessionStore(cr.storageRoutes, city.store, city.cfg, cr.cityPath, cr.rec)
	city.rigs = cr.routeRecoveryRigStores(city.cfg)
	city.node = func() (string, error) {
		return beads.ClaimLeaseNode(bdCommandRunnerForCity(cr.cityPath), cr.cityPath)
	}
	add := func(scope string, store beads.Store) {
		if _, ok := beads.ClaimLeaseRenewerFor(store); ok {
			city.stores[scope] = store
		}
	}
	for name, store := range city.rigs {
		add("rig "+name, store)
	}
	add(dispatchCityScope, city.store)
	return city
}

// runClaimLeaseLoop has a round at once and then every claimLeaseRoundEvery. It and
// every store's round are among the loops a city stop waits for.
func (cr *CityRuntime) runClaimLeaseLoop(ctx context.Context) {
	logf := func(format string, args ...any) {
		fmt.Fprintf(cr.stderr, "%s: claim leases: %s\n", cr.logPrefix, fmt.Sprintf(format, args...)) //nolint:errcheck // best-effort stderr
	}
	inBackground := func(work func()) {
		cr.tickDeltaLanes.goLoop(func() { cr.safeTick(work, "claim-leases") })
	}
	ticker := time.NewTicker(claimLeaseRoundEvery)
	defer ticker.Stop()
	for {
		cr.claimLeases.round(ctx, cr.claimLeaseCity(), inBackground, logf)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// round looks at every store's leases, each on its own through inBackground, and
// leaves out a store whose last round still runs.
func (l *claimLeaseLane) round(ctx context.Context, city claimLeaseCity, inBackground func(func()), logf func(string, ...any)) {
	census := l.census(ctx, city, inBackground)
	for scope := range city.stores {
		if !l.take(scope) {
			continue
		}
		inBackground(func() {
			defer l.release(scope)
			ctx, cancel := context.WithTimeout(ctx, claimLeaseRoundTimeout)
			defer cancel()
			l.renewStore(ctx, city, scope, census, clock.Real{}, logf)
		})
	}
}

// leaseHolder is a session whose claims' leases run low, as one round found it.
type leaseHolder struct {
	session dispatchSession
	alive   bool
	why     string   // what stands against it
	held    []string // the claims not renewed for that
}

// renewStore renews the leases in one store that run low and whose holder is a live
// session. A claim that ended since the listing is no failure; every other refusal
// is counted and reported in one line.
func (l *claimLeaseLane) renewStore(ctx context.Context, city claimLeaseCity, scope string, census func() claimLeaseCensus, clk clock.Clock, logf func(string, ...any)) {
	renewer, ok := beads.ClaimLeaseRenewerFor(city.stores[scope])
	if !ok {
		return
	}
	report := func(format string, args ...any) {
		if !errors.Is(ctx.Err(), context.Canceled) { // unless the city stops
			logf(format, args...)
		}
	}
	leases, err := renewer.ClaimLeases(ctx)
	if err != nil {
		report("%s: %v", scope, err)
		if !beads.IsPartialResult(err) {
			return
		}
	}
	said := l.withheldIn(scope)
	defer func() { l.setWithheld(scope, said) }()
	withhold := func(whose, reason, format string, args ...any) {
		if said[whose] != reason {
			said[whose] = reason
			report(format, args...)
		}
	}
	forgetGone := func(kind string, here []string) {
		maps.DeleteFunc(said, func(whose, _ string) bool {
			return strings.HasPrefix(whose, kind) && !slices.Contains(here, strings.TrimPrefix(whose, kind))
		})
	}
	if err == nil {
		listed := make([]string, 0, len(leases))
		for _, lease := range leases {
			listed = append(listed, lease.BeadID)
		}
		forgetGone(withheldTicket, listed)
	}
	low := leasesRunningLow(leases, federationIdentity(city.cfg), clk.Now())
	if len(low) == 0 {
		return
	}
	known := census()
	open := make([]string, 0, len(known.sessions))
	for _, s := range known.sessions {
		open = append(open, s.scope+" "+s.ID)
	}
	forgetGone(withheldSession, open)
	if err := known.unread[dispatchHome(scope)]; err != nil {
		report("%s: %d leases run low, and its sessions could not be read: %v", scope, len(low), err)
		return
	}
	search, ok := known.holderSearch(city, scope, leases)
	if !ok {
		report("%s: %d leases run low in a store that is not among the city's stores of tickets", scope, len(low))
		return
	}
	renewed, failed := 0, 0
	var firstErr error
	var unfound []string
	holders := make(map[string]*leaseHolder)
	// Finding a holder reads the store, so each lease is renewed before the next holder
	// is looked for: a round that ends early has then renewed the most urgent ones.
	for i, lease := range low {
		if ctx.Err() != nil {
			report("%s: %d of %d leases that run low were not looked at: %v", scope, len(low)-i, len(low), ctx.Err())
			break
		}
		search.Bead = claimLeaseTicket(lease)
		session, proof := claimLeaseHolder(search, known.sessions, lease)
		switch proof {
		case claimOfNobodyHere:
			unfound = append(unfound, lease.BeadID)
			continue
		case claimUnproven:
			names := "no session"
			if lease.SessionID != "" {
				names = "session " + lease.SessionID
			}
			withhold(withheldTicket+lease.BeadID, names, "%s is not renewed: it is claimed as %s, a name of %s, but it names %s, and nothing else shows that the claim is this city's",
				lease.BeadID, lease.Holder, session.SessionNameMetadata, names)
			continue
		case claimUnderAName:
			elsewhere, err := l.grantedElsewhere(city, lease.GrantedNode)
			if err != nil {
				report("%s: %v", scope, err)
			}
			if elsewhere {
				withhold(withheldTicket+lease.BeadID, "at "+lease.GrantedNode, "%s is not renewed: its lease was granted at %s", lease.BeadID, lease.GrantedNode)
				continue
			}
		case claimUnderItsID: // whatever replica granted the lease, the session lives here
		}
		delete(said, withheldTicket+lease.BeadID)
		key := withheldSession + session.scope + " " + session.ID
		holder := holders[key]
		if holder == nil {
			holder = &leaseHolder{session: session}
			holder.alive, holder.why = claimLeaseHolderLives(city, session, clk)
			holders[key] = holder
		}
		if !holder.alive {
			holder.held = append(holder.held, lease.BeadID)
			continue
		}
		switch err := renewer.RenewClaimLease(ctx, lease.BeadID, lease.Holder); {
		case err == nil:
			renewed++
		case errors.Is(err, beads.ErrClaimLeaseNotHeld):
		case errors.Is(err, beads.ErrClaimLeaseUnsupported):
			withhold(withheldStore, "unsupported", "%s: its leases cannot be renewed from here: %v", scope, err)
		default:
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(holders)) {
		holder := holders[key]
		if holder.why == "" {
			delete(said, key)
			continue
		}
		withhold(key, holder.why, "%s holds %s, no longer renewed: %s", holder.session.SessionNameMetadata, strings.Join(holder.held, ", "), holder.why)
	}
	if len(unfound) > 0 && len(known.unread) > 0 {
		report("%s: found no holder of %s, but not every session could be read: %v", scope, strings.Join(unfound, ", "), known.unread)
	}
	if failed > 0 {
		report("%s: %d of %d not renewed: %v", scope, failed, failed+renewed, firstErr)
	}
}

// leasesRunningLow are the leases to renew by their time, without those on a ticket that
// another city owns: the one that ends first before the others, and then those that have
// run out, the last one first.
func leasesRunningLow(leases []beads.ClaimLease, identity string, now time.Time) []beads.ClaimLease {
	var low []beads.ClaimLease
	for _, lease := range leases {
		if ours, _ := federation.MayClaim(lease.Labels, identity); ours && lease.ExpiresAt.Sub(now) < claimLeaseRenewBelow {
			low = append(low, lease)
		}
	}
	slices.SortStableFunc(low, func(a, b beads.ClaimLease) int {
		switch overA, overB := !a.ExpiresAt.After(now), !b.ExpiresAt.After(now); {
		case overA && overB:
			return b.ExpiresAt.Compare(a.ExpiresAt)
		case overA:
			return 1
		case overB:
			return -1
		}
		return a.ExpiresAt.Compare(b.ExpiresAt)
	})
	return low
}

// grantedElsewhere reports whether another replica of the store granted a lease: only
// that one sees whether the holder lives. A lease or a city without a name for its
// replica proves nothing, as in bd reclaim. The name is read again before a lease is
// called another's, for it can change under a running city.
func (l *claimLeaseLane) grantedElsewhere(city claimLeaseCity, node string) (bool, error) {
	l.mu.Lock()
	here := l.node
	l.mu.Unlock()
	if node == "" || node == here {
		return false, nil
	}
	here, err := city.node()
	if err != nil {
		return false, err
	}
	l.mu.Lock()
	l.node = here
	l.mu.Unlock()
	return here != "" && node != here, nil
}

// withheldIn returns a copy of the reasons that stand for a store.
func (l *claimLeaseLane) withheldIn(scope string) map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	reasons := make(map[string]string, len(l.withheld[scope]))
	maps.Copy(reasons, l.withheld[scope])
	return reasons
}

func (l *claimLeaseLane) setWithheld(scope string, reasons map[string]string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.withheld == nil {
		l.withheld = make(map[string]map[string]string)
	}
	l.withheld[scope] = reasons
}
