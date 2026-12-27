package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/federation"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// heldElsewhereError says why a held ticket cannot be shown to be this city's.
// Its assignee is then a name in another city, whatever session has that name
// here.
type heldElsewhereError struct {
	ticketID string
	why      string
}

func (e *heldElsewhereError) Error() string {
	return fmt.Sprintf("%s may be held in another city: %s. Nobody was sent a notice; tell its holder in that city", e.ticketID, e.why)
}

// ticketCity decides whether the holder of a ticket is to be looked for among
// this city's sessions. Nil is for a ticket that is known to be this city's.
type ticketCity struct {
	cfg *config.City
	// otherLedger reports whether the command's own flags took it to a ledger
	// that is not known to be this city's.
	otherLedger func() (bool, error)
}

// check returns a *heldElsewhereError for a ticket that is not known to be this
// city's, and any other error when it could not find out. In this order: an
// owner label of another city settles it (federation.MayClaim, the rule every
// claim follows), then an assignee that is a session's ID and not a name, then
// the session the claim recorded, when it holds the ticket here now. In a city
// without an identity any owner label comes next: it cannot have written one, so
// the ticket is another city's, whoever here claimed it before. Then the recorded
// session is asked again, by whether this city has a record of it. A ticket
// claimed without gc's hook records none, and is this city's unless it was
// reached in a ledger the command named itself.
//
// known are sessions of this city the caller has already read.
func (c *ticketCity) check(front *sessionpkg.Store, ticket beads.Bead, known ...sessionpkg.Info) error {
	if c == nil {
		return nil
	}
	elsewhere := func(why string) error { return &heldElsewhereError{ticketID: ticket.ID, why: why} }
	identity, owners := federationIdentity(c.cfg), strings.Join(federation.Owners(ticket.Labels), ", ")
	if ok, _ := federation.MayClaim(ticket.Labels, identity); !ok {
		return elsewhere("its owner label names " + owners)
	}
	if holderIndex(known, strings.TrimSpace(ticket.Assignee)) >= 0 {
		return nil
	}
	claimed := strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey])
	if claimed != "" && holderIndex(known, claimed) >= 0 {
		return nil
	}
	if identity == "" && owners != "" {
		return elsewhere("its owner label names " + owners + ", and this city has no identity")
	}
	if claimed != "" {
		_, err := front.Get(claimed)
		if errors.Is(err, beads.ErrNotFound) || errors.Is(err, sessionpkg.ErrSessionNotFound) {
			return elsewhere("this city has no session " + claimed + ", which claimed it")
		}
		if err != nil {
			return fmt.Errorf("reading session %s, which claimed %s: %w", claimed, ticket.ID, err)
		}
		return nil
	}
	other, err := c.otherLedger()
	if err != nil {
		return fmt.Errorf("comparing the ledger the command named with this city's: %w", err)
	}
	if other {
		return elsewhere("it is in a ledger the command named, and its claim recorded no session")
	}
	return nil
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

// holders returns the live sessions of this city that hold a ticket, and a
// *heldElsewhereError when the ticket is not known to be this city's.
func (l *commentLedger) holders(front *sessionpkg.Store, ticket beads.Bead) ([]sessionpkg.Info, error) {
	holders, err := liveTicketHolders(front, ticket)
	if err != nil || strings.TrimSpace(ticket.Assignee) == "" {
		return nil, err
	}
	if err := l.city.check(front, ticket, holders...); err != nil {
		return nil, err
	}
	return holders, nil
}
