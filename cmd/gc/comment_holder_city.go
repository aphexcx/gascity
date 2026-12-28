package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/federation"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/storeref"
)

// heldElsewhereError says why a held ticket cannot be shown to be this city's.
// Its assignee is then a name in another city, whatever session has that name
// here.
type heldElsewhereError struct {
	ticketID string
	why      string
	// inDoubt says that the ticket's own facts disagree: a live session here has
	// its assignee's name, and no label says which city that name is of.
	inDoubt bool
}

func (e *heldElsewhereError) Error() string {
	return fmt.Sprintf("%s may be held in another city: %s", e.ticketID, e.why)
}

// ticketCity decides whether the holder of a ticket is to be looked for among
// this city's sessions. Nil is for a ticket that is known to be this city's.
type ticketCity struct {
	cfg *config.City
	// outside says why a ticket is not known to lie in a store of this city, and
	// "" for one that does.
	outside func(ticket beads.Bead) (why string, err error)
	// apart reports whether the comments on a ticket are in another store than its
	// row. outside is then asked of the store with the comments. Nil is for never.
	apart func(ticket beads.Bead) bool
}

// byLabel returns a *heldElsewhereError for a ticket whose owner label alone
// says that its holder is another city's. It needs no session, so it can be asked before
// any is read. In a city without an identity a claim, or an assignee that can be
// the ID of a session here, leaves the answer to check: that session may hold it.
func (c *ticketCity) byLabel(ticket beads.Bead) error {
	assignee := strings.TrimSpace(ticket.Assignee)
	if c == nil || assignee == "" {
		return nil
	}
	identity, owners := federationIdentity(c.cfg), strings.Join(federation.Owners(ticket.Labels), ", ")
	if ok, _ := federation.MayClaim(ticket.Labels, identity); !ok {
		return &heldElsewhereError{ticketID: ticket.ID, why: "its owner label names " + owners}
	}
	mayBeID := storeref.IDInNamespace(assignee, config.EffectiveHQPrefix(c.cfg)) || bdIDIsClassReserved(assignee) // residency:allow — asks for the form of a name; nothing is read by it
	if identity == "" && owners != "" && !mayBeID && strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey]) == "" {
		return ownedByAnotherCity(ticket.ID, owners)
	}
	return nil
}

// ownedByAnotherCity is the answer for an owner label in a city that has no
// identity, and so never wrote one.
func ownedByAnotherCity(ticketID, owners string) error {
	return &heldElsewhereError{ticketID: ticketID, why: "its owner label names " + owners + ", and this city has no identity"}
}

// check returns a *heldElsewhereError for a ticket that is not known to be this
// city's, and any other error when it could not find out. In this order: an
// owner label of another city settles it (federation.MayClaim, the rule every
// claim follows), then an assignee that is a session's ID and not a name, then
// the session the claim recorded, when it holds the ticket here now. In a city
// without an identity any owner label comes next: it cannot have written one, so
// the ticket is another city's, whoever here claimed it before. Then the recorded
// session is asked again: a session this city has no record of is another city's.
// That says nothing of a ticket whose labels give it to this city by name and whose
// assignee is a session here: a new assignment leaves the old claim as it was.
// Any other ticket is this city's when it lies in a store of this city (outside).
// Where the comments are apart from the row, nothing in the row says whose they are,
// not even a session's ID, and outside is asked before all but the labels.
//
// known are the sessions of this city that answer to the assignee's name.
func (c *ticketCity) check(front *sessionpkg.Store, ticket beads.Bead, known ...sessionpkg.Info) error {
	if c == nil {
		return nil
	}
	if err := c.byLabel(ticket); err != nil {
		return err
	}
	apart, err := c.commentsApart(ticket)
	if err != nil {
		return err
	}
	if holderIndex(known, strings.TrimSpace(ticket.Assignee)) >= 0 {
		return nil
	}
	claimed := strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey])
	if claimed != "" && holderIndex(known, claimed) >= 0 {
		return nil
	}
	if owners := federation.Owners(ticket.Labels); federationIdentity(c.cfg) == "" && len(owners) > 0 {
		return ownedByAnotherCity(ticket.ID, strings.Join(owners, ", "))
	}
	if claimed != "" && (len(known) == 0 || !labelsGiveTo(ticket.Labels, federationIdentity(c.cfg))) {
		session, found, err := rowOf(front.Store().Store, claimed)
		if err != nil {
			return fmt.Errorf("reading session %s, which claimed %s: %w", claimed, ticket.ID, err)
		}
		if !found || !sessionpkg.IsSessionBeadOrRepairable(session) {
			return &heldElsewhereError{
				ticketID: ticket.ID,
				why:      "this city has no session " + claimed + ", which claimed it",
				inDoubt:  len(known) > 0 && len(federation.Owners(ticket.Labels)) == 0 && len(federation.HandoffTargets(ticket.Labels)) == 0,
			}
		}
	}
	if apart {
		return nil // outside has been asked
	}
	return c.lies(ticket)
}

// lies returns a *heldElsewhereError for a ticket that is not known to lie in a store
// of this city.
func (c *ticketCity) lies(ticket beads.Bead) error {
	why, err := c.outside(ticket)
	if err != nil {
		return err
	}
	if why != "" {
		return &heldElsewhereError{ticketID: ticket.ID, why: why}
	}
	return nil
}

// commentsApart reports whether a ticket's comments are in another store than its
// row, and returns lies' error for them.
func (c *ticketCity) commentsApart(ticket beads.Bead) (bool, error) {
	if c == nil || c.apart == nil || !c.apart(ticket) {
		return false, nil
	}
	return true, c.lies(ticket)
}

// labelsGiveTo reports whether labels give a ticket to a city by its name: a
// handoff to it, or its own owner label and no other city's name. A ticket that is
// handed to another city keeps its owner label.
func labelsGiveTo(labels []string, identity string) bool {
	if identity == "" {
		return false
	}
	named := slices.Concat(federation.Owners(labels), federation.HandoffTargets(labels))
	return federation.HasHandoffTo(labels, identity) ||
		(len(named) > 0 && !slices.ContainsFunc(named, func(city string) bool { return city != identity }))
}

// reachedByRoute is why a ticket is not this city's when bd answered for it from
// a store that is not.
const reachedByRoute = "bd found it by a prefix route, in a store that is not this city's"

// rowOf returns the row that a store itself has of an ID. A read by ID does not
// say whose the row is: for one the store does not have, bd follows the prefix
// routes in its routes.jsonl to another store. A list by ID follows none.
func rowOf(store beads.Store, id string) (row beads.Bead, found bool, err error) {
	rows, err := beads.HandlesFor(store).Live.List(beads.ListQuery{IDs: []string{id}, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		return beads.Bead{}, false, fmt.Errorf("looking %s up in one store: %w", id, err)
	}
	i := slices.IndexFunc(rows, func(b beads.Bead) bool { return b.ID == id })
	if i < 0 {
		return beads.Bead{}, false, nil
	}
	return rows[i], true, nil
}

// outside is ticketCity's for a ticket this ledger answered for. One the ledger has
// itself is where the command's flags lead, since bd asks the store it opens first.
// For any other the store that bd's route leads to has answered. A ticket that a class
// binding of the city holds is the city's, and that says nothing of the ledger's
// ticket of that ID, which has the comments. Without one there is no comment either.
func (l *commentLedger) outside(ticket beads.Bead) (why string, err error) {
	if copied, bound := l.bound[ticket.ID]; bound && !copied {
		return "", nil
	}
	_, here, err := rowOf(l.store, ticket.ID)
	if err != nil {
		return "", err
	}
	if !here {
		if here, err = l.routes.leadHome(ticket.ID); err != nil || here {
			return "", err
		}
		return reachedByRoute, nil
	}
	other, err := l.otherLedger()
	if err != nil {
		return "", fmt.Errorf("comparing the ledger the command named with this city's: %w", err)
	}
	if other {
		return "it is in a ledger the command named, which is not this city's", nil
	}
	return "", nil
}

// bdSelectorsNameAnotherLedger reports whether the selectors the ledger runs
// with (bdDatabaseSelectors), or the database that the caller's environment names,
// lead to a store that bd does not find to be the one of the scope gc resolved. It
// asks bd nothing when neither names a store.
func bdSelectorsNameAnotherLedger(scope bdScope, selectors []string) (bool, error) {
	store, database := bdSelectorsNameStore(selectors)
	inherited := hookClaimEnvValue(scope.env, bdServerDatabaseEnv) != ""
	if !store && !inherited {
		return false, nil
	}
	own := scope.configured()
	same, err := bdStoreMatchesScope(context.Background(), own.watchRunner().run, scope.watchRunner().run, scope.target.ScopeRoot, selectors, database || inherited, own.env)
	return !same, err
}

// selectorsLeadAbroad reports whether the ledger that a command opened by its own flags,
// or by the database that its environment names, is another city's. It is this city's when
// it is the own store of any scope of the city, not only of the one gc resolved: a command
// of the city can name one of its rigs with bd's own flags.
func (r *ticketRoutes) selectorsLeadAbroad() (bool, error) {
	other, err := bdSelectorsNameAnotherLedger(r.asked, r.selectors)
	if err != nil || !other {
		return other, err
	}
	store, err := r.selected()
	if err != nil {
		return false, err
	}
	others := slices.DeleteFunc(cityScopes(r.asked.cityPath, r.cfg, ""), func(s execStoreTarget) bool {
		return samePath(s.ScopeRoot, r.asked.target.ScopeRoot)
	})
	owned := r.ownerOf(store, others)
	return owned.scope == nil, owned.err
}

// selected returns the store that the command's flags and environment open.
func (r *ticketRoutes) selected() (openedStore, error) {
	dir, err := r.asked.beadsDir(r.selectors...)
	if err != nil {
		return openedStore{}, err
	}
	store := openedStore{dir: normalizePathForCompare(dir)}
	if store.bdDatabase, err = r.asked.database(r.selectors...); err != nil || store.Embedded {
		return store, err
	}
	settings, _, err := storeSettings(store.dir)
	if err != nil {
		return openedStore{}, err
	}
	store.Socket = cmp.Or(store.Socket, settings.Socket) // bd before 1.4 does not say so
	if _, database := bdSelectorsNameStore(r.selectors); database {
		// bd dolt show answers for the configured database when a flag gives only the name
		// of one (bdSelectorsMatchScope).
		var rows []struct {
			Name string `json:"name"`
		}
		if err := r.asked.ask(&rows, r.selectors, "sql", "SELECT DATABASE() AS name"); err != nil {
			return openedStore{}, err
		}
		if len(rows) != 1 || rows[0].Name == "" {
			return openedStore{}, errors.New("bd sql returned no database name")
		}
		store.Database = rows[0].Name
	}
	store.proxied = settings.proxied()
	store.byName = !strings.EqualFold(store.Database, cmp.Or(settings.Database, defaultBdDatabase))
	return store, nil
}

// bdSelectorsNameStore reports whether database selectors name a store at all,
// and whether one does with a database flag and not only with a directory. The
// other selectors say how bd opens a store, not which one.
func bdSelectorsNameStore(selectors []string) (store, database bool) {
	directory, global := false, false
	for i := 0; i < len(selectors); i++ {
		name, value, _ := strings.Cut(selectors[i], "=")
		switch name {
		case "-C", "--directory":
			directory = true
			i++
		case "--db", "--database":
			database = true
			i++
		case "--dolt-auto-commit":
			i++
		case "--global":
			global = flagIsOn(value)
		}
	}
	database = database || global
	return directory || database, database
}

// noNoticeElsewhere tells a commenter what a *heldElsewhereError means for its
// comment, and returns any other error as it is.
func noNoticeElsewhere(err error) error {
	var elsewhere *heldElsewhereError
	if errors.As(err, &elsewhere) {
		return fmt.Errorf("%w. Nobody was sent a notice; tell its holder in that city", err)
	}
	return err
}

// holders returns the live sessions of this city that hold a ticket, and a
// *heldElsewhereError when the ticket is not known to be this city's.
func (l *commentLedger) holders(front *sessionpkg.Store, ticket beads.Bead) ([]sessionpkg.Info, error) {
	holders, err := liveTicketHolders(front, ticket)
	if err != nil || strings.TrimSpace(ticket.Assignee) == "" {
		return nil, err
	}
	if err := l.city.check(front, ticket, holders...); err != nil {
		return nil, noNoticeElsewhere(err)
	}
	return holders, nil
}
