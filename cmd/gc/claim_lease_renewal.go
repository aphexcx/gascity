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
// The store may be shared with another city. Leases themselves are not: bd keeps
// them in a table that is never synced, so each city sees and reclaims only what
// its own replica granted. What two cities can share is a holder's NAME, so a
// ticket that another city owns is left alone all the same (federation.MayClaim).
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
	cfg      *config.City
	sp       runtime.Provider
	sessions beads.Store
	stores   map[string]beads.Store // by the name a log line gives the store
}

// claimLeaseLane renews the claim leases of one city. The zero value is ready to
// use.
type claimLeaseLane struct {
	mu   sync.Mutex
	busy map[string]bool // stores whose round still runs
	// withheld remembers, by store and session name, why a session's leases were
	// last not renewed, so a standing reason is logged once.
	withheld map[string]map[string]sessionStuckReason
}

// claimLeaseCity reads the city for one round, with the stores whose claims carry
// leases: the city's own and those of the rigs in service. It is read afresh each
// time, because a config edit closes the stores and opens new ones.
func (cr *CityRuntime) claimLeaseCity() claimLeaseCity {
	cr.serviceStateMu.RLock()
	city := claimLeaseCity{cfg: cr.cfg, sp: cr.sp, stores: make(map[string]beads.Store)}
	cr.serviceStateMu.RUnlock()
	city.sessions = resolveSessionStore(cr.storageRoutes, cr.cityBeadStore(), city.cfg, cr.cityPath, cr.rec)
	add := func(name string, store beads.Store) {
		if _, ok := beads.ClaimLeaseRenewerFor(store); ok {
			city.stores[name] = store
		}
	}
	for name, store := range cr.routeRecoveryRigStores(city.cfg) {
		add("rig "+name, store)
	}
	add("the city", cr.cityBeadStore())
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
	l.mu.Lock()
	var free []string
	for name := range city.stores {
		if !l.busy[name] {
			free = append(free, name)
		}
	}
	if l.busy == nil {
		l.busy = make(map[string]bool)
	}
	for _, name := range free {
		l.busy[name] = true
	}
	l.mu.Unlock()
	for _, name := range free {
		inBackground(func() {
			defer func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				delete(l.busy, name)
			}()
			ctx, cancel := context.WithTimeout(ctx, claimLeaseRoundTimeout)
			defer cancel()
			l.renewStore(ctx, city, name, clock.Real{}, logf)
		})
	}
}

// renewStore renews the leases in one store that run low and whose holder is a live
// session. A claim that ended since the listing is no failure; every other refusal
// is counted and reported in one line.
func (l *claimLeaseLane) renewStore(ctx context.Context, city claimLeaseCity, name string, clk clock.Clock, logf func(string, ...any)) {
	renewer, ok := beads.ClaimLeaseRenewerFor(city.stores[name])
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
		report("%s: %v", name, err)
		return
	}
	low := make(map[string][]string) // holder -> beads
	for _, lease := range leases {
		if lease.ExpiresAt.Sub(clk.Now()) >= claimLeaseRenewBelow {
			continue
		}
		if ours, _ := federation.MayClaim(lease.Labels, federationIdentity(city.cfg)); ours {
			low[lease.Holder] = append(low[lease.Holder], lease.BeadID)
		}
	}
	if len(low) == 0 {
		l.setWithheld(name, nil)
		return
	}
	sessions, err := loadOpenSessionInfos(city.sessions)
	if err != nil {
		report("%s: %v", name, err)
		return
	}
	withheld := make(map[string]sessionStuckReason)
	defer func() { l.setWithheld(name, withheld) }()
	limit := claimLeaseQuietLimit(city.cfg)
	renewed, failed := 0, 0
	var firstErr error
	for _, info := range sessions {
		sessionName := strings.TrimSpace(info.SessionNameMetadata)
		holders := sessionAssignmentIdentifiersInfo(info)
		if alias := stableAssignmentAliasForConfigInfo(info, city.cfg); alias != "" {
			holders = append(holders, alias)
		}
		var held []string
		for _, holder := range holders {
			held = append(held, low[holder]...)
		}
		if sessionName == "" || len(held) == 0 || !city.sp.IsRunning(sessionName) {
			continue
		}
		reason, detail := sessionStuck(city.sp, info, limit, clk)
		if reason != "" {
			withheld[sessionName] = reason
			if l.lastWithheld(name, sessionName) != reason {
				report("%s holds %s, no longer renewed: %s%s", sessionName, strings.Join(held, ", "), reason, detail)
			}
		}
		for _, holder := range holders {
			ids := low[holder]
			delete(low, holder) // seen to, under whichever name comes first
			if reason != "" {
				continue
			}
			for _, id := range ids {
				switch err := renewer.RenewClaimLease(ctx, id, holder); {
				case err == nil:
					renewed++
				case errors.Is(err, beads.ErrClaimLeaseNotHeld), errors.Is(err, beads.ErrClaimLeaseUnsupported):
				default:
					failed++
					if firstErr == nil {
						firstErr = err
					}
				}
			}
		}
	}
	if failed > 0 {
		report("%s: %d of %d not renewed: %v", name, failed, failed+renewed, firstErr)
	}
}

func (l *claimLeaseLane) lastWithheld(store, session string) sessionStuckReason {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.withheld[store][session]
}

func (l *claimLeaseLane) setWithheld(store string, reasons map[string]sessionStuckReason) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.withheld == nil {
		l.withheld = make(map[string]map[string]sessionStuckReason)
	}
	l.withheld[store] = reasons
}

// claimLeaseQuietLimit is the city's own limit for a claim holder that has
// stalled, or the default when the city sets none.
func claimLeaseQuietLimit(cfg *config.City) time.Duration {
	if cfg != nil {
		if limit := cfg.Session.ClaimHolderStallTimeoutDuration(); limit > 0 {
			return limit
		}
	}
	return defaultClaimLeaseQuietLimit
}
