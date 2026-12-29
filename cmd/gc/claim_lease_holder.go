package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/federation"
	"github.com/gastownhall/gascity/internal/runtime"
)

// claimLeaseCensusTimeout is how long a round waits for the sessions of a store that
// does not answer. The other stores' tickets go on without them.
const claimLeaseCensusTimeout = 20 * time.Second

// claimLeaseCensus is what one round knows of the city's sessions and stores of tickets,
// by the plans that dispatch goes by.
type claimLeaseCensus struct {
	sessions []dispatchSession
	unread   map[string]error // the homes with a store whose sessions were not read
	work     []dispatchWorkLeg
}

// census returns the reader of a round's census. The first store that asks has it read,
// and the others wait for that.
func (l *claimLeaseLane) census(ctx context.Context, city claimLeaseCity, inBackground func(func())) func() claimLeaseCensus {
	var mu sync.Mutex
	var asked bool
	var census claimLeaseCensus
	read := make(chan struct{})
	return func() claimLeaseCensus {
		mu.Lock()
		first := !asked
		asked = true
		mu.Unlock()
		if first {
			defer close(read)
			census = l.readCensus(ctx, city, inBackground)
			return census
		}
		<-read
		return census
	}
}

// readCensus reads the sessions of each store on its own, so that one that hangs costs
// the round its own sessions alone. Such a store is not asked again before it answers.
func (l *claimLeaseLane) readCensus(ctx context.Context, city claimLeaseCity, inBackground func(func())) claimLeaseCensus {
	out := claimLeaseCensus{unread: make(map[string]error)}
	legs, _, err := dispatchSessionStoreCandidates(dispatchScanOptions{
		CityPath: city.path, Cfg: city.cfg, CityStore: city.store, SessionStore: city.sessions, RigStores: city.rigs,
	})
	if err != nil {
		out.unread[dispatchCityScope] = err
		return out
	}
	work, err := dispatchWorkStoreCandidates(city.path, city.cfg, city.store, city.rigs)
	if err != nil {
		out.unread[dispatchCityScope] = err
		return out
	}
	for _, leg := range work {
		out.work = append(out.work, dispatchWorkLeg{scope: dispatchScope(leg.ref), store: leg.store})
	}

	type answer struct {
		leg      int
		sessions []dispatchSession
		err      error
	}
	answers := make(chan answer, len(legs))
	waiting := make(map[int]bool)
	for i, leg := range legs {
		name := fmt.Sprintf("the sessions of %s (%d)", dispatchScope(leg.ref), i)
		if !l.take(name) {
			out.unread[dispatchHome(dispatchScope(leg.ref))] = fmt.Errorf("%s: still no answer", name)
			continue
		}
		waiting[i] = true
		inBackground(func() {
			defer l.release(name)
			sessions, err := listDispatchSessions(leg)
			answers <- answer{i, sessions, err}
		})
	}
	byLeg := make([][]dispatchSession, len(legs))
	late := time.NewTimer(claimLeaseCensusTimeout)
	defer late.Stop()
	for len(waiting) > 0 {
		var gaveUp error
		select {
		case got := <-answers:
			delete(waiting, got.leg)
			byLeg[got.leg] = got.sessions
			if got.err != nil {
				out.unread[dispatchHome(dispatchScope(legs[got.leg].ref))] = got.err
			}
			continue
		case <-late.C:
			gaveUp = fmt.Errorf("no answer in %s", claimLeaseCensusTimeout)
		case <-ctx.Done():
			gaveUp = ctx.Err()
		}
		for i := range waiting {
			out.unread[dispatchHome(dispatchScope(legs[i].ref))] = gaveUp
		}
		break
	}
	out.sessions = distinctDispatchSessions(slices.Concat(byLeg...), nil)
	return out
}

// holderSearch is the question that dispatch asks of a ticket, for the leased tickets of
// one scope, or false when the scope is no store of tickets. Only those tickets are at
// hand; dispatch reads others by their id where it needs them.
func (c claimLeaseCensus) holderSearch(city claimLeaseCity, scope string, leases []beads.ClaimLease) (dispatchExplainInput, bool) {
	at := slices.IndexFunc(c.work, func(leg dispatchWorkLeg) bool { return leg.scope == scope })
	if at < 0 {
		return dispatchExplainInput{}, false
	}
	work := slices.Clone(c.work)
	work[at].rows = make(map[string]beads.Bead, len(leases))
	for _, lease := range leases {
		work[at].rows[lease.BeadID] = claimLeaseTicket(lease)
	}
	return dispatchExplainInput{
		Cfg: city.cfg, CityPath: city.path, SessionStore: city.sessions, WorkStore: work[at].store, RigStores: city.rigs, Work: work,
	}, true
}

// claimLeaseTicket is the ticket of a lease as dispatch reads one.
func claimLeaseTicket(lease beads.ClaimLease) beads.Bead {
	ticket := beads.Bead{ID: lease.BeadID, Status: "in_progress", Assignee: lease.Holder, Labels: lease.Labels}
	if lease.SessionID != "" {
		ticket.Metadata = map[string]string{beadmeta.SessionIDMetadataKey: lease.SessionID}
	}
	return ticket
}

// claimProof says what makes a claim that of the session that was found for it.
type claimProof int

const (
	claimOfNobodyHere claimProof = iota // no session of the city has the name on the claim
	claimUnproven                       // one has it, and nothing shows that the claim is its own
	claimUnderAName                     // the claim is its own, by all that the ticket and its record say
	claimUnderItsID                     // the claim is under the session's own id, which nobody else has
)

// claimLeaseHolder finds the session that holds a claim, by the rules that dispatch
// finds a ticket's holder by. A name alone proves nothing: the store may be shared, and
// another city can have a session of that name.
func claimLeaseHolder(search dispatchExplainInput, sessions []dispatchSession, lease beads.ClaimLease) (dispatchSession, claimProof) {
	hasName := func(s dispatchSession) bool {
		return slices.Contains(sessionConfigDriftAssignmentIdentifiers(s.Info, search.Cfg), lease.Holder)
	}
	// The hook writes the session on the ticket. A release leaves it there, and a claim
	// made past the hook does not write another, so the holder's own id goes first.
	for _, id := range []string{lease.Holder, lease.SessionID} {
		if !slices.ContainsFunc(sessions, func(s dispatchSession) bool { return s.ID == id && hasName(s) }) {
			continue
		}
		if holder, _, ok := search.findHolder(sessions, id); ok && holder.ID == id && hasName(holder) {
			if id == lease.Holder {
				return holder, claimUnderItsID
			}
			return holder, claimUnderAName
		}
	}
	var named []dispatchSession
	for _, s := range sessions {
		if !hasName(s) {
			continue
		}
		if search.claimOnTicket(s).holds(search) {
			return s, claimUnderAName
		}
		// A name that it had once may be somebody else's by now.
		if !slices.Contains(sessionAssignmentIdentifiersForConfigInfo(s.Info, search.Cfg), lease.Holder) {
			continue
		}
		if found, _, ok := search.findHolder(sessions, s.ID); ok && found.ID == s.ID && found.scope == s.scope {
			named = append(named, s)
		}
	}
	if len(named) != 1 {
		return dispatchSession{}, claimOfNobodyHere
	}
	// The ticket's labels speak for the session, unless the ticket names one that the
	// city has no record of: a city without an identity claims past every label.
	if labeledForThisCity(lease.Labels, federationIdentity(search.Cfg)) &&
		(lease.SessionID == "" || search.homeHasSession(dispatchCityScope, lease.SessionID)) {
		return named[0], claimUnderAName
	}
	return named[0], claimUnproven
}

// labeledForThisCity reports whether a ticket's labels make it this city's own and hand
// it to no other. A ticket that another city handed over is still that city's to claim
// as well.
func labeledForThisCity(labels []string, identity string) bool {
	owners := federation.Owners(labels)
	if identity == "" || len(owners) == 0 || slices.ContainsFunc(owners, func(owner string) bool { return owner != identity }) {
		return false
	}
	return !slices.ContainsFunc(labels, func(label string) bool {
		return strings.HasPrefix(label, federation.HandoffLabelPrefix) && label != federation.HandoffLabel(identity)
	})
}

// claimLeaseHolderLives reports whether a session's own agent is at work. why says what
// stands against it, empty when its runtime is simply gone.
func claimLeaseHolderLives(city claimLeaseCity, s dispatchSession, clk clock.Clock) (alive bool, why string) {
	name := strings.TrimSpace(s.SessionNameMetadata)
	running, alive, err := observeRuntimeProviderLiveness(city.sp, name, drainAckStopPendingProcessNames(city.cfg, s.Info))
	switch {
	case err != nil:
		return false, fmt.Sprintf("its runtime does not say whether it lives: %v", err)
	case !running:
		return false, ""
	case !alive:
		return false, "its agent has ended and left the runtime open"
	}
	if other := runtimeOfAnother(city.sp, name, city.path, s.ID); other != "" {
		return false, "its runtime belongs to " + other
	}
	reason, detail := sessionStuck(city.sp, s.Info, claimLeaseQuietLimit(city.cfg), clk)
	return reason == "", string(reason) + detail
}

// runtimeOfAnother names who has the runtime of that name when its own record says that
// it is not this session. A runtime that keeps no such record, or cannot read it, says
// nothing against the session.
func runtimeOfAnother(sp runtime.Provider, name, cityPath, sessionID string) string {
	ownerCity, ownerID, err := stopSessionOwnership(sp, name)
	switch {
	case err != nil:
		return ""
	case ownerID != "" && ownerID != sessionID:
		return "session " + ownerID
	case ownerCity != "" && !samePath(ownerCity, cityPath):
		return "the city at " + ownerCity
	}
	return ""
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
