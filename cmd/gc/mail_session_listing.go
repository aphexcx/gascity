package main

import (
	"reflect"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// sessionListingStore is the session store of a command that reads one mailbox
// and ends: gc mail check, inbox and count.
//
// Such a command asks for sessions by several names (alias, session name,
// configured identity), and for some of them more than once. For each question
// the store compares the name with every session record there ever was. The live
// sessions are few, so a question about them is put to the store once without
// the name, and every name is then picked from that listing.
//
// Nothing but the name is taken out of a question. Stores differ in what they
// count as open, so a question with another status gets a listing of its own.
// Questions about closed sessions, which are many, and the live read by id that
// confirms who was found go to the store unchanged.
//
// A listing is as old as its command. A command that waits and then asks again
// must not use this store.
type sessionListingStore struct {
	beads.Store
	listings []sessionListing
}

type sessionListing struct {
	query beads.ListQuery
	rows  []beads.Bead
}

// List answers a question about live sessions from its listing, and passes any
// other on to the store.
func (s *sessionListingStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	ofSessions := query.Type == session.BeadType || query.Label == session.LabelSession
	if !ofSessions || query.Live || query.IncludesClosed() || query.Limit > 0 {
		return s.Store.List(query)
	}
	// The store has applied the rest of the question, by its own reading of it.
	named := beads.ListQuery{Metadata: query.Metadata, IncludeClosed: true, TierMode: beads.TierBoth}
	unnamed := query
	unnamed.Metadata = nil
	for _, listing := range s.listings {
		if reflect.DeepEqual(listing.query, unnamed) {
			return beads.ApplyListQuery(listing.rows, named), nil
		}
	}
	rows, err := s.Store.List(unnamed)
	if err != nil && len(query.Metadata) > 0 && !beads.IsTimeoutError(err) {
		// The listing reads records the question has nothing to do with, and one
		// that cannot be decoded fails it. A store out of time is not asked twice.
		return s.Store.List(query)
	}
	if err == nil {
		s.listings = append(s.listings, sessionListing{unnamed, rows})
	}
	return beads.ApplyListQuery(rows, named), err
}

// Handles returns the handles of the store itself: a live read is never answered
// from a listing.
func (s *sessionListingStore) Handles() beads.StoreHandles {
	return beads.HandlesFor(s.Store)
}
