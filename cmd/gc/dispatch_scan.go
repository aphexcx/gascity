package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/storeref"
)

// The scopes of a city's own stores, as readyLegLabel names them; a rig's is
// "rig NAME".
const (
	dispatchCityScope  = "city"
	dispatchGraphScope = "graph"
)

// dispatchWorkLeg is one store of tickets the dispatch check read.
type dispatchWorkLeg struct {
	scope string
	store beads.Store
	rows  map[string]beads.Bead // its open and in-progress rows by id
	ready *dispatchReadyReader
}

// dispatchSessionLeg is one store of sessions the dispatch check read, with the
// sessions no earlier store holds.
type dispatchSessionLeg struct {
	scope    string
	store    beads.Store
	sessions []sessionpkg.Info
}

// dispatchScan is what one dispatch check read of the city.
type dispatchScan struct {
	work     []dispatchWorkLeg
	sessions []dispatchSessionLeg
	skipped  []string // the rigs whose store failed a read
}

// readDispatchScan reads the tickets of every store gc ready reads and the
// sessions of every store the session census reads. A rig that fails a read is
// skipped as a whole and named; a failure of any other store is an error.
func readDispatchScan(opts dispatchScanOptions) (dispatchScan, error) {
	var scan dispatchScan
	skips := func(leg classStoreCandidate) bool {
		if leg.onError != storeref.PolicyPartialDegrade {
			return false
		}
		if scope := dispatchScope(leg.ref); !slices.Contains(scan.skipped, scope) {
			scan.skipped = append(scan.skipped, scope)
		}
		return true
	}

	sessionStores, err := dispatchSessionStoreCandidates(opts)
	if err != nil {
		return scan, fmt.Errorf("listing sessions: %w", err)
	}
	for _, leg := range sessionStores {
		infos, err := sessionFrontDoor(leg.store).List("", "")
		if err != nil {
			if skips(leg) {
				continue
			}
			return scan, fmt.Errorf("listing sessions: %w", err)
		}
		scan.sessions = append(scan.sessions, dispatchSessionLeg{scope: dispatchScope(leg.ref), store: leg.store, sessions: infos})
	}

	workStores, err := dispatchWorkStoreCandidates(opts.CityPath, opts.Cfg, opts.CityStore, opts.RigStores)
	if err != nil {
		return scan, fmt.Errorf("listing work: %w", err)
	}
	for _, leg := range workStores {
		scope := dispatchScope(leg.ref)
		if slices.Contains(scan.skipped, scope) {
			continue
		}
		rows, err := listDispatchWork(leg.store)
		if err != nil {
			if skips(leg) {
				continue
			}
			return scan, err
		}
		read := dispatchWorkLeg{scope: scope, store: leg.store, rows: make(map[string]beads.Bead, len(rows))}
		for _, b := range rows {
			if opts.VisitWork != nil && scope != dispatchGraphScope {
				opts.VisitWork(leg.store, b)
			}
			read.rows[b.ID] = b
		}
		read.ready = newDispatchReadyReader(leg.store, read.rows)
		scan.work = append(scan.work, read)
	}

	scan.sessions = slices.DeleteFunc(scan.sessions, func(leg dispatchSessionLeg) bool { return slices.Contains(scan.skipped, leg.scope) })
	for i := range scan.sessions {
		scan.sessions[i].sessions = slices.DeleteFunc(scan.sessions[i].sessions, func(s sessionpkg.Info) bool {
			return dispatchSessionReadBefore(scan.sessions[:i], scan.sessions[i].scope, s)
		})
	}
	return scan, nil
}

func listDispatchWork(store beads.Store) ([]beads.Bead, error) {
	var rows []beads.Bead
	for _, status := range []string{"open", "in_progress"} {
		items, err := beads.HandlesFor(store).Live.List(beads.ListQuery{Status: status, TierMode: beads.FederatedReadTier})
		if err != nil {
			return nil, fmt.Errorf("listing %s work: %w", status, err)
		}
		rows = append(rows, items...)
	}
	return rows, nil
}

// dispatchSessionStoreCandidates is the session census's store plan, behind the
// session store the caller resolved.
func dispatchSessionStoreCandidates(opts dispatchScanOptions) ([]classStoreCandidate, error) {
	sessions := opts.SessionStore
	if sessions == nil && opts.CityStore != nil {
		sessions = cliSessionStore(opts.CityStore, opts.Cfg, opts.CityPath)
	}
	stores, err := sessionCensusStoreCandidates(opts.CityPath, opts.Cfg, opts.CityStore, opts.RigStores, nil)
	if err != nil {
		return nil, err
	}
	if sessions != nil && !slices.ContainsFunc(stores, func(leg classStoreCandidate) bool { return leg.store == sessions }) {
		stores = append([]classStoreCandidate{{store: sessions}}, stores...)
	}
	return stores, nil
}

// dispatchScope names the store of a census ref as a skipped scope is named.
func dispatchScope(ref string) string {
	return readyLegLabel(storeref.StoreRef(dispatchPlanRef(ref)))
}

// dispatchPlanRef is the plan's ref of a scoped census ref, whose city store
// carries the city's name.
func dispatchPlanRef(ref string) string {
	if strings.HasPrefix(ref, "city:") {
		return string(storeref.WorkRef)
	}
	return ref
}

// dispatchIsCopy reports whether the rows two stores hold under one id are one
// row read twice. A storage migration leaves the city's copy behind, and a
// second handle on a store shows its rows again; the ids of two independent
// stores can meet.
func dispatchIsCopy(scopeA string, createdA time.Time, scopeB string, createdB time.Time) bool {
	if !strings.HasPrefix(scopeA, "rig ") && !strings.HasPrefix(scopeB, "rig ") {
		return true
	}
	return !createdA.IsZero() && createdA.Equal(createdB)
}

func dispatchSessionReadBefore(earlier []dispatchSessionLeg, scope string, s sessionpkg.Info) bool {
	for _, leg := range earlier {
		for _, have := range leg.sessions {
			if have.ID == s.ID && dispatchIsCopy(leg.scope, have.CreatedAt, scope, s.CreatedAt) {
				return true
			}
		}
	}
	return false
}

// dispatchTicket is a routed ticket and the store it was read from.
type dispatchTicket struct {
	beads.Bead
	leg       dispatchWorkLeg
	ambiguous bool // another store's ticket has the same id
}

// tickets returns the routed tickets in the order of their ids. The copies of
// one ticket count once, from the store gc ready reads it from.
func (s dispatchScan) tickets() []dispatchTicket {
	var out []dispatchTicket
	for i, leg := range s.work {
		for _, b := range leg.rows {
			if b.Type == "session" || b.Type == "message" || dispatchRouteOf(b) == "" {
				continue
			}
			copied := slices.ContainsFunc(s.work[:i], func(earlier dispatchWorkLeg) bool {
				have, ok := earlier.rows[b.ID]
				return ok && dispatchIsCopy(earlier.scope, have.CreatedAt, leg.scope, b.CreatedAt)
			})
			if !copied {
				out = append(out, dispatchTicket{Bead: b, leg: leg})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b dispatchTicket) int { return strings.Compare(a.ID, b.ID) })
	for i := range out {
		out[i].ambiguous = i > 0 && out[i-1].ID == out[i].ID || i+1 < len(out) && out[i+1].ID == out[i].ID
	}
	return out
}

// sessionsFor returns every session read, those of the ticket's own store first,
// so that an id two stores give means the ticket's own.
func (s dispatchScan) sessionsFor(scope string) []dispatchSessionLeg {
	at := slices.IndexFunc(s.sessions, func(leg dispatchSessionLeg) bool { return leg.scope == scope })
	if at <= 0 || len(s.sessions[at].sessions) == 0 {
		return s.sessions
	}
	own := []dispatchSessionLeg{s.sessions[at]}
	return append(append(own, s.sessions[:at]...), s.sessions[at+1:]...)
}

func dispatchSessionInfos(legs []dispatchSessionLeg) []sessionpkg.Info {
	infos := []sessionpkg.Info{}
	for _, leg := range legs {
		infos = append(infos, leg.sessions...)
	}
	return infos
}

// dispatchLookup is the answer to "which ticket has this id": found, missing
// from every store that can hold it, or unread, when a store that may hold it
// was not read.
type dispatchLookup struct {
	work   beads.Bead
	found  bool
	unread []string // the scopes not read, when the ticket was not found
	failed bool     // some store could not be read
}

func (l dispatchLookup) isUnread() bool { return !l.found && l.failed }

// absence says why a ticket is not at hand.
func (l dispatchLookup) absence() string {
	if !l.failed {
		return "not found"
	}
	if len(l.unread) == 0 {
		return "could not be read"
	}
	return "could not be read: " + strings.Join(l.unread, ", ")
}

// workLegs are the stores a ticket's id is looked up in, the store of the ticket
// being explained first: an id in one of its fields means that store's row.
func (in dispatchExplainInput) workLegs() []dispatchWorkLeg {
	if in.Work == nil {
		legs := []dispatchWorkLeg{{store: in.WorkStore}}
		for _, rs := range in.RigStores {
			if rs != in.WorkStore {
				legs = append(legs, dispatchWorkLeg{store: rs})
			}
		}
		return slices.DeleteFunc(legs, func(leg dispatchWorkLeg) bool { return leg.store == nil })
	}
	legs := make([]dispatchWorkLeg, 0, len(in.Work))
	for _, own := range []bool{true, false} {
		for _, leg := range in.Work {
			if (leg.store == in.WorkStore) == own {
				legs = append(legs, leg)
			}
		}
	}
	return legs
}

func lookupDispatchWork(in dispatchExplainInput, id string) dispatchLookup {
	id = strings.TrimSpace(id)
	if id == "" {
		return dispatchLookup{}
	}
	if b, ok := in.WorkByID[id]; ok {
		return dispatchLookup{work: b, found: true}
	}
	var out dispatchLookup
	for _, leg := range in.workLegs() {
		if b, ok := leg.rows[id]; ok {
			return dispatchLookup{work: b, found: true}
		}
		b, err := liveBeadRead(leg.store, id)
		if err == nil {
			return dispatchLookup{work: b, found: true}
		}
		if !errors.Is(err, beads.ErrNotFound) {
			out.failed = true
			if leg.scope != "" {
				out.unread = append(out.unread, leg.scope)
			}
		}
	}
	for _, scope := range in.Unread {
		if dispatchScopeMayHold(in.Cfg, scope, id) {
			out.failed = true
			out.unread = append(out.unread, scope)
		}
	}
	// Only a scan reads every store that can hold a ticket.
	out.failed = out.failed || in.Work == nil
	return out
}

// dispatchScopeMayHold reports whether a rig whose store was not read may hold a
// ticket that no other store has: any id may be there but one of another store's
// own prefix.
//
// residency:allow — it judges an absence by the configured prefixes; it opens,
// reads and chooses no store.
func dispatchScopeMayHold(cfg *config.City, scope, id string) bool {
	if cfg == nil {
		return true
	}
	var elsewhere bool
	for _, rig := range cfg.Rigs {
		covers := storeref.IDInNamespace(id, rig.EffectivePrefix()) // residency:allow — see above
		if covers && scope == "rig "+rig.Name {
			return true
		}
		elsewhere = elsewhere || covers
	}
	return !elsewhere && !storeref.IDInNamespace(id, config.EffectiveHQPrefix(cfg)) && !bdIDIsClassReserved(id) // residency:allow — see above
}

// dispatchClaimState says what became of the ticket a session's record names.
type dispatchClaimState int

const (
	dispatchClaimNone    dispatchClaimState = iota // the record names no ticket
	dispatchClaimHeld                              // the session holds it
	dispatchClaimGivenUp                           // the ticket says the session does not hold it
	dispatchClaimLost                              // no store gave the ticket: see lookup
)

// dispatchClaim is the ticket a session's record names, by its last claim or
// else by the ticket it was started for.
type dispatchClaim struct {
	state  dispatchClaimState
	id     string
	lookup dispatchLookup
}

func (c dispatchClaim) unread() bool { return c.state == dispatchClaimLost && c.lookup.isUnread() }

// keepsBusy reports whether a session's claim keeps it from another ticket: it
// holds one, or may hold the one that could not be read. gc sling reads the
// store of its own ticket alone, so there only the ticket a session was started
// for counts; the note of its last claim outlives the work.
func (in dispatchExplainInput) keepsBusy(info sessionpkg.Info, claim dispatchClaim) bool {
	if claim.state == dispatchClaimHeld {
		return true
	}
	return claim.unread() && (in.Work != nil || strings.TrimSpace(info.TriggerBeadID) != "")
}

// dispatchSessionLiveClaim reuses sessionOwnsLiveClaim and
// claimedWorkStillHeldBy from session_ownership.go to determine whether a live
// session currently holds a work bead.
func dispatchSessionLiveClaim(in dispatchExplainInput, info sessionpkg.Info) dispatchClaim {
	judge := func(id string, got dispatchLookup) dispatchClaim {
		claim := dispatchClaim{state: dispatchClaimLost, id: id, lookup: got}
		if got.found {
			claim.state = dispatchClaimGivenUp
			if claimedWorkStillHeldBy(got.work, info.ID) {
				claim.state = dispatchClaimHeld
			}
		}
		return claim
	}
	var stamped dispatchClaim
	if store := in.sessionStore(info); store != nil && strings.TrimSpace(info.ID) != "" {
		owns, claimID, err := sessionOwnsLiveClaim(in.CityPath, in.Cfg, store, in.RigStores, info)
		if claimID != "" {
			for _, leg := range in.Work {
				if b, ok := leg.rows[claimID]; ok && leg.store == in.WorkStore && claimedWorkStillHeldBy(b, info.ID) {
					return judge(claimID, dispatchLookup{work: b, found: true})
				}
			}
			if err == nil && owns {
				return dispatchClaim{state: dispatchClaimHeld, id: claimID}
			}
			if stamped = judge(claimID, lookupDispatchWork(in, claimID)); stamped.lookup.found {
				return stamped
			}
		}
	}
	if id := strings.TrimSpace(info.TriggerBeadID); id != "" {
		if trigger := judge(id, lookupDispatchWork(in, id)); trigger.lookup.found || stamped.state == dispatchClaimNone {
			return trigger
		}
	}
	return stamped
}

// sessionStore is the store that holds a session's record.
func (in dispatchExplainInput) sessionStore(info sessionpkg.Info) beads.Store {
	for _, leg := range in.SessionLegs {
		if slices.ContainsFunc(leg.sessions, func(s sessionpkg.Info) bool {
			return s.ID == info.ID && s.SessionName == info.SessionName && s.CreatedAt.Equal(info.CreatedAt)
		}) {
			return leg.store
		}
	}
	return in.SessionStore
}
