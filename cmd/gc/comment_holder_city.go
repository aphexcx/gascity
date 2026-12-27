package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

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
// Any other ticket is this city's when it lies in a store of this city (outside).
//
// known are sessions of this city the caller has already read.
func (c *ticketCity) check(front *sessionpkg.Store, ticket beads.Bead, known ...sessionpkg.Info) error {
	if c == nil {
		return nil
	}
	if err := c.byLabel(ticket); err != nil {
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
	if claimed != "" {
		session, found, err := rowOf(front.Store().Store, claimed)
		if err != nil {
			return fmt.Errorf("reading session %s, which claimed %s: %w", claimed, ticket.ID, err)
		}
		if !found || !sessionpkg.IsSessionBeadOrRepairable(session) {
			return &heldElsewhereError{ticketID: ticket.ID, why: "this city has no session " + claimed + ", which claimed it"}
		}
	}
	why, err := c.outside(ticket)
	if err != nil {
		return err
	}
	if why != "" {
		return &heldElsewhereError{ticketID: ticket.ID, why: why}
	}
	return nil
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

// storeHolds reports whether a store holds a ticket itself. The row is compared,
// since two stores can each hold a ticket of one ID.
func storeHolds(store beads.Store, ticket beads.Bead) (bool, error) {
	row, found, err := rowOf(store, ticket.ID)
	return found && row.Title == ticket.Title && row.CreatedAt.Truncate(time.Second).Equal(ticket.CreatedAt.Truncate(time.Second)), err
}

// cityStoreHolds reports whether a ticket that was reached through another store
// lies in one of the city's own. A route can lead to a rig of this city as well as
// to another city, and says nothing of whose store it leads to: which stores are
// the city's own is read from its configuration. One that cannot be asked leaves
// the answer open, and is an error.
func cityStoreHolds(cityPath string, cfg *config.City, ticket beads.Bead) (bool, error) {
	if cfg == nil || cityPath == "" {
		return false, nil
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	scopes := []execStoreTarget{bdCityScopeTarget(cityPath, cfg)}
	for _, rig := range cfg.Rigs {
		if strings.TrimSpace(rig.Path) == "" {
			continue
		}
		scope := bdRigScopeTarget(cityPath, rig)
		if strings.EqualFold(scope.Prefix, beadPrefix(cfg, ticket.ID)) {
			scopes = slices.Insert(scopes, 0, scope) // the likeliest first
		} else {
			scopes = append(scopes, scope)
		}
	}
	var unread error
	for _, scope := range scopes {
		store, err := openStoreAtForCityWithConfig(scope.ScopeRoot, cityPath, cfg)
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("opening the %s store to look for %s: %w", scopeLabel(scope), ticket.ID, err))
			continue
		}
		here, err := storeHolds(store, ticket)
		_ = closeBeadStoreHandle(store)
		if here {
			return true, nil
		}
		unread = errors.Join(unread, err)
	}
	return false, unread
}

// outside is ticketCity's for a ticket this ledger answered for. A ticket a class
// binding of the city holds is the city's, whatever the ledger has of it.
func (l *commentLedger) outside(ticket beads.Bead) (why string, err error) {
	here := l.bound[ticket.ID]
	if !here {
		if here, err = storeHolds(l.store, ticket); err != nil {
			return "", err
		}
	}
	if !here {
		if here, err = cityStoreHolds(l.cityPath, l.cfg, ticket); err != nil || here {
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
// with (bdDatabaseSelectors) name a store that bd does not find to be the one of
// the scope gc resolved. It asks bd nothing when they name no store. env is the
// ledger's own.
func bdSelectorsNameAnotherLedger(cityPath string, target execStoreTarget, bdPath string, selectors, env []string) (bool, error) {
	store, database := bdSelectorsNameStore(selectors)
	if !store {
		return false, nil
	}
	runner := &bdWatchRunner{bdPath: bdPath, dir: target.ScopeRoot, env: env, cityPath: cityPath, scopeRoot: target.ScopeRoot, stderr: io.Discard}
	same, err := bdSelectorsMatchScope(context.Background(), runner.run, target.ScopeRoot, selectors, database, env)
	return !same, err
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
