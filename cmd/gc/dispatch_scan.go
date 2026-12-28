package main

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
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

// dispatchSession is a session with the store that holds its record. Two stores
// can give one id, so a session is its id in its own store.
type dispatchSession struct {
	sessionpkg.Info
	scope string // empty where the caller read one store of sessions alone
	store beads.Store
}

// dispatchScan is what one dispatch check read of the city.
type dispatchScan struct {
	work     []dispatchWorkLeg
	sessions []dispatchSession // the open ones, in the order of their stores
	front    beads.Store       // the store the city's sessions live in
	skipped  []string          // the rigs whose store failed a read
}

// readDispatchScan reads the tickets of every store gc ready reads and the
// sessions of every store the session census reads. A rig that fails a read is
// skipped as a whole and named; a failure of any other store is an error.
func readDispatchScan(opts dispatchScanOptions) (dispatchScan, error) {
	scan := dispatchScan{sessions: []dispatchSession{}}
	skips := func(leg classStoreCandidate) bool {
		if leg.onError != storeref.PolicyPartialDegrade {
			return false
		}
		if scope := dispatchScope(leg.ref); !slices.Contains(scan.skipped, scope) {
			scan.skipped = append(scan.skipped, scope)
		}
		return true
	}

	sessionStores, front, err := dispatchSessionStoreCandidates(opts)
	scan.front = front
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
		for _, info := range infos {
			scan.sessions = append(scan.sessions, dispatchSession{Info: info, scope: dispatchScope(leg.ref), store: leg.store})
		}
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

	seen := make(map[string][]dispatchSession, len(scan.sessions))
	scan.sessions = slices.DeleteFunc(scan.sessions, func(s dispatchSession) bool {
		if slices.Contains(scan.skipped, s.scope) || slices.ContainsFunc(seen[s.ID], func(have dispatchSession) bool {
			return dispatchIsCopy(have.scope, have.CreatedAt, s.scope, s.CreatedAt)
		}) {
			return true
		}
		seen[s.ID] = append(seen[s.ID], s)
		return false
	})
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
// session store the caller resolved, front.
func dispatchSessionStoreCandidates(opts dispatchScanOptions) (stores []classStoreCandidate, front beads.Store, err error) {
	sessions := opts.SessionStore
	if sessions == nil && opts.CityStore != nil {
		sessions = cliSessionStore(opts.CityStore, opts.Cfg, opts.CityPath)
	}
	stores, err = sessionCensusStoreCandidates(opts.CityPath, opts.Cfg, opts.CityStore, opts.RigStores, nil)
	if err != nil {
		return nil, nil, err
	}
	if sessions != nil && !slices.ContainsFunc(stores, func(leg classStoreCandidate) bool { return leg.store == sessions }) {
		stores = append([]classStoreCandidate{{store: sessions}}, stores...)
	}
	return stores, sessions, nil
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

// readers are the sessions a mail can have for its reader: those of the store that
// gc mail status judges it by.
func (s dispatchScan) readers() []sessionpkg.Info {
	var infos []sessionpkg.Info
	for _, sess := range s.sessions {
		if sess.store == s.front {
			infos = append(infos, sess.Info)
		}
	}
	return infos
}

// dispatchHome is the scope whose sessions and tickets a scope's records mean by
// an id. The stores of the city are one: a split moves rows between them and
// keeps their ids.
func dispatchHome(scope string) string {
	if strings.HasPrefix(scope, "rig ") {
		return scope
	}
	return dispatchCityScope
}

// dispatchHomeOfRef is the home a session's record names for the ticket it was
// started for, empty when it names none.
func dispatchHomeOfRef(ref string) string {
	if strings.TrimSpace(ref) == "" {
		return ""
	}
	ref = normalizeIdleClaimStoreRef(ref)
	if rig, ok := strings.CutPrefix(ref, "rig:"); ok {
		return "rig " + rig
	}
	if ref == "city" {
		return dispatchCityScope
	}
	return ""
}

// dispatchLookup is the answer to "which ticket has this id": found, missing
// from every store that can hold it, or unread, when a store that may hold it
// was not read.
type dispatchLookup struct {
	work   beads.Bead
	home   string // the home of the store that gave the ticket
	own    bool   // that store is the one of the ticket being explained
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
		// gc sling opens the store of its own ticket alone.
		own := dispatchWorkLeg{scope: dispatchCityScope, store: in.WorkStore}
		var legs []dispatchWorkLeg
		for name, rs := range in.RigStores {
			if rs == in.WorkStore {
				own.scope = "rig " + name
				continue
			}
			legs = append(legs, dispatchWorkLeg{scope: "rig " + name, store: rs})
		}
		return slices.DeleteFunc(append([]dispatchWorkLeg{own}, legs...), func(leg dispatchWorkLeg) bool { return leg.store == nil })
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

// claimLegs are the stores the ticket of a session's record is looked up in, in one
// order for every ticket a check explains. Of the copies of a ticket the one in the
// graph store comes first, which is where gc finds the owner of a claim
// (sessionOwnsLiveClaim): a migration put it there and left the other behind.
func (in dispatchExplainInput) claimLegs() []dispatchWorkLeg {
	if in.Work == nil {
		return in.workLegs()
	}
	legs := slices.Clone(in.Work)
	slices.SortStableFunc(legs, func(a, b dispatchWorkLeg) int {
		return cmp.Compare(dispatchCopyRank(a.scope), dispatchCopyRank(b.scope))
	})
	return legs
}

func dispatchCopyRank(scope string) int {
	if scope == dispatchGraphScope {
		return 0
	}
	return 1
}

// home is the home of the ticket being explained.
func (in dispatchExplainInput) home() string {
	for _, leg := range in.workLegs() {
		if leg.store == in.WorkStore {
			return dispatchHome(leg.scope)
		}
	}
	return ""
}

// lookupDispatchWork finds the ticket of an id: in the stores of home alone when
// the record that has the id says so, and else in every store.
func lookupDispatchWork(in dispatchExplainInput, id, home string) dispatchLookup {
	id = strings.TrimSpace(id)
	if id == "" {
		return dispatchLookup{}
	}
	if b, ok := in.WorkByID[id]; ok && (home == "" || home == in.home()) {
		return dispatchLookup{work: b, home: in.home(), own: true, found: true}
	}
	return in.lookupIn(in.workLegs(), id, home)
}

// lookupClaimed finds the ticket that a session's record means, in the order of
// claimLegs.
func (in dispatchExplainInput) lookupClaimed(id, home string) dispatchLookup {
	if in.Work == nil {
		return lookupDispatchWork(in, id, home)
	}
	return in.lookupIn(in.claimLegs(), id, home)
}

func (in dispatchExplainInput) lookupIn(legs []dispatchWorkLeg, id, home string) dispatchLookup {
	elsewhere := func(scope string) bool { return home != "" && dispatchHome(scope) != home }
	var out dispatchLookup
	var read bool
	for _, leg := range legs {
		if elsewhere(leg.scope) {
			continue
		}
		read = true
		b, ok := leg.rows[id]
		var err error
		if !ok {
			b, err = readDispatchBead(leg.store, id)
		}
		if err == nil {
			return dispatchLookup{work: b, home: dispatchHome(leg.scope), own: leg.store == in.WorkStore, found: true}
		}
		if !errors.Is(err, beads.ErrNotFound) {
			out.failed = true
			if in.Work != nil {
				out.unread = append(out.unread, leg.scope)
			}
		}
	}
	if home != "" {
		if !read {
			return dispatchLookup{failed: true, unread: []string{home}}
		}
		out.failed = out.failed || in.Work == nil
		return out
	}
	missing := in.missing(id)
	return dispatchLookup{failed: out.failed || missing.failed, unread: append(out.unread, missing.unread...)}
}

// missing is the answer for an id that no store the check has read gives.
func (in dispatchExplainInput) missing(id string) dispatchLookup {
	// Only a scan reads every store that can hold a ticket.
	out := dispatchLookup{failed: in.Work == nil}
	for _, scope := range in.Unread {
		if dispatchScopeMayHold(in.Cfg, scope, id) {
			out.failed = true
			out.unread = append(out.unread, scope)
		}
	}
	return out
}

// readDispatchBead reads one row live and by its exact id. Get is bd show on a
// bd store, and before bd 1.4.0 that made the row the target of the next bd
// update without an id.
func readDispatchBead(store beads.Store, id string) (beads.Bead, error) {
	return beads.ReadExactID(liveBeadReader(store), id)
}

// dispatchScopeMayHold reports whether a rig, or the city, may hold a ticket of an
// id: any may be there but one of another store's own prefix.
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
	citys := storeref.IDInNamespace(id, config.EffectiveHQPrefix(cfg)) || bdIDIsClassReserved(id) // residency:allow — see above
	if scope == dispatchCityScope {
		return citys || !elsewhere
	}
	return !elsewhere && !citys
}

// dispatchClaimState says what became of the ticket a session's record names.
type dispatchClaimState int

const (
	dispatchClaimNone      dispatchClaimState = iota // the record names no ticket
	dispatchClaimHeld                                // the session holds it
	dispatchClaimGivenUp                             // the ticket says the session does not hold it
	dispatchClaimLost                                // no store gave the ticket: see lookup
	dispatchClaimUnsettled                           // more than one store has a ticket or a session it can mean, and no record says which
)

// dispatchClaim is the ticket a session's record names, by its last claim or
// else by the ticket it was started for.
type dispatchClaim struct {
	state  dispatchClaimState
	id     string
	lookup dispatchLookup
}

func (c dispatchClaim) unread() bool { return c.state == dispatchClaimLost && c.lookup.isUnread() }

// doubt says why the ticket that keeps a session busy is not at hand, empty when it is.
func (c dispatchClaim) doubt() string {
	switch {
	case c.unread():
		return c.lookup.absence()
	case c.state == dispatchClaimUnsettled:
		return "in more than one store"
	default:
		return ""
	}
}

// holds reports whether the claim is the very ticket being explained, also where it
// was read through a second handle on its store, and not one of the same id in
// another store.
func (c dispatchClaim) holds(in dispatchExplainInput) bool {
	return c.state == dispatchClaimHeld && c.id == in.Bead.ID &&
		(c.lookup.home == in.home() || dispatchIsCopy(c.lookup.home, c.lookup.work.CreatedAt, in.home(), in.Bead.CreatedAt))
}

// keepsBusy reports whether a session's claim keeps it from another ticket: it
// holds one, also where the stores do not settle which, or may hold the one that
// could not be read. gc sling reads the store of its own ticket alone, so there only
// the ticket a session was started for counts; the note of its last claim outlives
// the work.
func (in dispatchExplainInput) keepsBusy(info sessionpkg.Info, claim dispatchClaim) bool {
	if claim.state == dispatchClaimHeld || claim.state == dispatchClaimUnsettled {
		return true
	}
	return claim.unread() && (in.Work != nil || strings.TrimSpace(info.TriggerBeadID) != "")
}

// dispatchSessionLiveClaim says which ticket a session's record names and whether
// the session holds it, judged by the ticket (claimedWorkStillHeldBy).
func dispatchSessionLiveClaim(in dispatchExplainInput, s dispatchSession) dispatchClaim {
	trigger, triggerHome := strings.TrimSpace(s.TriggerBeadID), dispatchHomeOfRef(s.TriggerBeadStoreRef)
	var noted dispatchClaim
	if id := in.stampedClaim(s); id != "" {
		var home string
		if id == trigger {
			home = triggerHome
		}
		if noted = in.notedClaim(s, id, home); noted.state != dispatchClaimLost {
			return noted
		}
	}
	if trigger != "" {
		if started := in.startedClaim(s, trigger, triggerHome); started.state != dispatchClaimLost || noted.state == dispatchClaimNone {
			return started
		}
	}
	return noted
}

// claimOf judges the ticket that a session's record means, by the ticket. One of
// another store is not the session's when it names somebody else, and neither is any
// that has nothing but another session's name.
func (in dispatchExplainInput) claimOf(s dispatchSession, id string, got dispatchLookup) dispatchClaim {
	claim := dispatchClaim{state: dispatchClaimLost, id: id, lookup: got}
	if got.found {
		claim.state = dispatchClaimGivenUp
		key := dispatchHolderKey(got.work)
		byNameAlone := strings.TrimSpace(got.work.Assignee) == "" && key == dispatchRecordedName(got.work)
		somebodyElses := key != "" && (got.home != dispatchHome(s.scope) || byNameAlone) && !in.names(got.work, s)
		if claimedWorkStillHeldBy(got.work, s.ID) && !somebodyElses && !in.namesOther(got.work, s) {
			claim.state = dispatchClaimHeld
		}
	}
	return claim
}

// names reports whether a ticket names a session for its holder. Where the assignee
// was the session's before and is another's now, it is the other's.
func (in dispatchExplainInput) names(b beads.Bead, s dispatchSession) bool {
	rank := dispatchRankOfName(b, s.Info)
	return rank != dispatchNoName && !slices.ContainsFunc(in.Scanned, func(other dispatchSession) bool { return dispatchRankOfName(b, other.Info) > rank })
}

// dispatchNameRank orders the names under which a ticket can mean a session: what the
// session is called now comes before what it was called.
type dispatchNameRank int

const (
	dispatchNoName       dispatchNameRank = iota
	dispatchFormerAlias                   // an alias it had
	dispatchNameBeside                    // its name, which the ticket records beside an assignee
	dispatchIdentityName                  // its configured identity
	dispatchPresentName                   // its id, its name or its alias
)

func dispatchRankOfName(b beads.Bead, s sessionpkg.Info) dispatchNameRank {
	key, recorded := dispatchHolderKey(b), dispatchRecordedName(b)
	switch {
	case key == "":
		return dispatchNoName
	case dispatchSessionAnswersTo(s, key):
		return dispatchPresentName
	case strings.TrimSpace(s.ConfiguredNamedIdentity) == key:
		return dispatchIdentityName
	case recorded != "" && recorded == strings.TrimSpace(s.SessionNameMetadata):
		return dispatchNameBeside
	case slices.Contains(sessionpkg.AssigneeIdentities(s), key):
		return dispatchFormerAlias
	default:
		return dispatchNoName
	}
}

// dispatchRecordedName is the name of the session that claimed a ticket, which gc hook
// --claim writes beside the session's id. Two stores can give two sessions one id, and
// then the name tells which of them the ticket means.
func dispatchRecordedName(b beads.Bead) string {
	return strings.TrimSpace(b.Metadata[beadmeta.SessionNameMetadataKey])
}

// namesOther reports whether a ticket's record means another session of s's id: the one
// that has the recorded name, open or ended, or one whose name gc has emptied since. A
// session alone under its id is meant under any name, for it can have been renamed since.
func (in dispatchExplainInput) namesOther(b beads.Bead, s dispatchSession) bool {
	name, own := dispatchRecordedName(b), strings.TrimSpace(s.SessionNameMetadata)
	if name == "" || own == "" || name == own {
		return false
	}
	for other := range in.namesakes("", s.ID) {
		if other.name == name || other.name == "" {
			return true
		}
	}
	return false
}

// stampedClaim is the ticket gc hook --claim last wrote on the session's record,
// read live: the note is written while the check runs.
func (in dispatchExplainInput) stampedClaim(s dispatchSession) string {
	if s.store == nil || strings.TrimSpace(s.ID) == "" {
		return ""
	}
	b, err := readDispatchBead(s.store, s.ID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(b.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey])
}

// notedClaim judges the ticket that the note of a session's last claim means. The
// note is an id alone, unless home says whose, and it outlives the work.
func (in dispatchExplainInput) notedClaim(s dispatchSession, id, home string) dispatchClaim {
	return in.claimByID(s, id, home, true)
}

// startedClaim judges the ticket a session was started for. When its record names no
// store, a session of the city can mean the ticket of another store, for gc keeps the
// sessions it starts for a rig there. One of a rig means the rig's own, unless the id
// by its prefix is not the rig's or the rig has no such ticket.
func (in dispatchExplainInput) startedClaim(s dispatchSession, id, home string) dispatchClaim {
	if home != "" {
		return in.claimAt(s, id, home)
	}
	own := dispatchHome(s.scope)
	if own == dispatchCityScope || !dispatchScopeMayHold(in.Cfg, own, id) {
		return in.claimByID(s, id, "", false)
	}
	claim := in.claimAt(s, id, own)
	if claim.state == dispatchClaimLost && !claim.unread() {
		// The rig has no such ticket, and one elsewhere is the session's if it names it.
		other := in.claimByID(s, id, "", false)
		if other.state == dispatchClaimUnsettled || other.state == dispatchClaimHeld && in.names(other.lookup.work, s) {
			return other
		}
	}
	return claim
}

// claimAt judges the ticket of an id in one home.
func (in dispatchExplainInput) claimAt(s dispatchSession, id, home string) dispatchClaim {
	own, others, _ := in.ticketsOfID(s, id, home, false)
	if len(own) > 0 {
		return own[0].claim
	}
	if len(others) > 0 {
		return others[0].claim
	}
	return in.claimOf(s, id, in.lookupClaimed(id, home))
}

// dispatchNamedTicket is a ticket of the id that a session's record names.
type dispatchNamedTicket struct {
	claim   dispatchClaim
	holder  bool // the ticket is held, and under this session
	scope   string
	created time.Time
}

// claimByID judges the ticket that a session means by an id which two stores can
// give. The tickets settle it, and never the order of the stores: the one of the
// session's own home that it holds by the ticket's own word, else the one of another
// home that is held under its id and can mean no session of that home (rival), else the
// one of its own home, else the only other one there is.
//
// noted says that the session wrote the id when it claimed. Then a ticket held under
// its id is its own also beside another session of the id, if no other ticket can be
// meant and no record says that the other one claimed it. Where the note can mean the
// ticket of its own home as well, or both sessions have it, nothing settles it. The note
// outlives the work, so a ticket of its own home that is done explains it.
func (in dispatchExplainInput) claimByID(s dispatchSession, id, home string, noted bool) dispatchClaim {
	own, others, extra := in.ticketsOfID(s, id, home, noted)
	if len(own) > 0 && own[0].holder {
		return own[0].claim
	}
	held := slices.DeleteFunc(slices.Clone(others), func(t dispatchNamedTicket) bool { return !t.holder })
	explained := slices.ContainsFunc(own, func(t dispatchNamedTicket) bool { return t.claim.lookup.work.Status == "closed" })
	var mine []dispatchNamedTicket
	var open bool
	for _, t := range held {
		rival := in.rival(t.claim.lookup, s)
		if rival == dispatchRivalNone || rival == dispatchRivalSilent && noted && len(own) == 0 && len(held) == 1 {
			mine = append(mine, t)
			continue
		}
		open = open || noted && (len(own) == 0 || !explained && rival != dispatchRivalHolds)
	}
	switch {
	case len(mine) == 1:
		return mine[0].claim
	case len(mine) > 1 || open:
		return dispatchClaim{state: dispatchClaimUnsettled, id: id}
	case len(own) > 0 && (!extra || home != "" || len(others) > 0 || own[0].claim.state == dispatchClaimHeld):
		return own[0].claim
	case len(own) > 0 || len(others) == 0:
		return in.claimOf(s, id, in.lookupClaimed(id, home))
	}
	rest := slices.DeleteFunc(others, func(t dispatchNamedTicket) bool { return t.holder })
	switch len(rest) {
	case 0: // each is held under another session
		return dispatchClaim{state: dispatchClaimLost, id: id, lookup: in.missing(id)}
	case 1:
		return rest[0].claim
	default: // none names this session
		claim := rest[max(0, slices.IndexFunc(rest, func(t dispatchNamedTicket) bool { return t.claim.lookup.work.Status != "closed" }))].claim
		claim.state = dispatchClaimGivenUp
		return claim
	}
}

// ticketsOfID reads the tickets of an id from the stores a session's record can mean:
// those of the session's own home, the ticket itself before a copy of it (claimLegs),
// and one for each other home. extra says that the session's own home is not that of the
// ticket gc sling asks about, and that a store of it was read all the same.
func (in dispatchExplainInput) ticketsOfID(s dispatchSession, id, home string, noted bool) (own, others []dispatchNamedTicket, extra bool) {
	legs := in.claimLegs()
	if in.Work == nil && s.store != nil && !slices.ContainsFunc(legs, func(leg dispatchWorkLeg) bool { return leg.store == s.store }) {
		// gc sling reads the sessions from a store that can hold their tickets too. In a
		// split city that is the graph store.
		legs, extra = append([]dispatchWorkLeg{{scope: dispatchCityScope, store: s.store}}, legs...), in.home() != dispatchCityScope
	}
	for _, leg := range legs {
		at := dispatchHome(leg.scope)
		mine := at == dispatchHome(s.scope)
		if home != "" && at != home {
			continue
		}
		b, atHand := leg.rows[id]
		if !atHand && leg.store == in.WorkStore {
			b, atHand = in.WorkByID[id]
		}
		// A scan has every ticket at hand that another store's session can hold.
		if !atHand && (in.Work != nil && !mine || !dispatchScopeMayHold(in.Cfg, at, id)) {
			continue
		}
		if !atHand || noted && !in.names(b, s) {
			// The session can have claimed it since the rows were read.
			if live, err := readDispatchBead(leg.store, id); err == nil {
				b = live
			} else if !atHand {
				continue
			}
		}
		t := dispatchNamedTicket{claim: in.claimOf(s, id, dispatchLookup{work: b, home: at, found: true}), scope: leg.scope, created: b.CreatedAt}
		t.holder = t.claim.state == dispatchClaimHeld && in.names(b, s)
		if mine {
			own = append(own, t)
			continue
		}
		if !slices.ContainsFunc(others, func(have dispatchNamedTicket) bool {
			return dispatchIsCopy(have.scope, have.created, t.scope, t.created)
		}) {
			others = append(others, t)
		}
	}
	return own, others, extra
}

// dispatchHolderKey is the session a ticket names for its holder: the id that gc hook
// --claim writes, or else the assignee, or else the name written beside the id.
func dispatchHolderKey(b beads.Bead) string {
	return cmp.Or(strings.TrimSpace(b.Metadata[beadmeta.SessionIDMetadataKey]), strings.TrimSpace(b.Assignee), dispatchRecordedName(b))
}

// dispatchRival is what speaks for another session where a ticket names one of another
// home.
type dispatchRival int

const (
	dispatchRivalNone   dispatchRival = iota // the ticket's home has and had none that it can mean
	dispatchRivalSilent                      // it has or had one, whose record does not name the ticket
	dispatchRivalClaims                      // that one's record names the ticket too
	dispatchRivalHolds                       // and it runs
)

// rival judges whether a ticket that names s can mean a session of the ticket's own home
// as well, or one that home had. It cannot where the recorded name is that of s and not
// of the other; one whose name gc has emptied since says nothing against s.
func (in dispatchExplainInput) rival(got dispatchLookup, s dispatchSession) dispatchRival {
	name := dispatchRecordedName(got.work)
	byName := name != "" && name == strings.TrimSpace(s.SessionNameMetadata)
	out := dispatchRivalNone
	for other := range in.namesakes(got.home, dispatchHolderKey(got.work)) {
		if byName && other.name != name {
			continue
		}
		found := dispatchRivalSilent
		if other.ticket() == got.work.ID {
			if found = dispatchRivalClaims; other.live {
				found = dispatchRivalHolds
			}
		}
		out = max(out, found)
	}
	return out
}

// dispatchNamesake is a session of a home that a ticket names, or the record of one that
// has ended.
type dispatchNamesake struct {
	name   string // empty where the record has none
	live   bool
	ticket func() string // the id of its home's ticket that its record names, by its last claim or else by the ticket it was started for
}

// namesakes are the sessions of a home, or of every one where it is empty, that a ticket
// names by key: the open ones, and the records of those that had that id. A record that a
// second handle on a store shows again is none beside the first.
func (in dispatchExplainInput) namesakes(home, key string) iter.Seq[dispatchNamesake] {
	ticketOf := func(home, stamped, trigger, ref string) string {
		trigger = strings.TrimSpace(trigger)
		if stamped != "" && stamped != trigger {
			return stamped
		}
		if startedIn := dispatchHomeOfRef(ref); startedIn != "" && startedIn != home {
			return "" // that one is another store's
		}
		return trigger
	}
	return func(yield func(dispatchNamesake) bool) {
		for _, s := range in.Scanned {
			at := dispatchHome(s.scope)
			if home != "" && at != home || !dispatchSessionHasName(s.Info, key) {
				continue
			}
			if !yield(dispatchNamesake{
				name: strings.TrimSpace(s.SessionNameMetadata), live: in.sessionLiveness(s.Info).live(),
				ticket: func() string { return ticketOf(at, in.stampedClaim(s), s.TriggerBeadID, s.TriggerBeadStoreRef) },
			}) {
				return
			}
		}
		stores := in.workLegs()
		if in.SessionStore != nil {
			stores = append([]dispatchWorkLeg{{scope: dispatchCityScope, store: in.SessionStore}}, slices.DeleteFunc(stores, func(leg dispatchWorkLeg) bool { return leg.store == in.SessionStore })...)
		}
		for _, leg := range stores {
			at := dispatchHome(leg.scope)
			if home != "" && at != home || !dispatchScopeMayHold(in.Cfg, at, key) {
				continue
			}
			b, had := dispatchStoreSession(leg.store, key)
			if !had || slices.ContainsFunc(in.Scanned, func(s dispatchSession) bool {
				return s.ID == b.ID && (s.scope == leg.scope || dispatchIsCopy(s.scope, s.CreatedAt, leg.scope, b.CreatedAt))
			}) {
				continue
			}
			// gc sling scans the city's sessions alone, so this one can be open.
			info := sessionpkg.Info{ID: b.ID, Closed: b.Status == "closed", MetadataState: b.Metadata["state"], SleepReason: b.Metadata["sleep_reason"]}
			if !yield(dispatchNamesake{
				name: strings.TrimSpace(b.Metadata["session_name"]), live: in.sessionLiveness(info).live(),
				ticket: func() string {
					return ticketOf(at, strings.TrimSpace(b.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]), b.Metadata[beadmeta.TriggerBeadIDMetadataKey], b.Metadata[beadmeta.TriggerBeadStoreRefMetadataKey])
				},
			}) {
				return
			}
		}
	}
}

func dispatchStoreHasSession(store beads.Store, id string) bool {
	_, had := dispatchStoreSession(store, id)
	return had
}

// dispatchStoreSession is the record of a session in a store, open or closed.
func dispatchStoreSession(store beads.Store, id string) (beads.Bead, bool) {
	b, err := readDispatchBead(store, id)
	return b, err == nil && sessionpkg.IsSessionBeadOrRepairable(b)
}
