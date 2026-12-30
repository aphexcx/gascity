package main

import (
	"errors"
	"reflect"
	"slices"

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
// Questions about closed sessions, which are many, and the reads by id, among
// them the live one that confirms who was found, go to the store unchanged.
//
// Whatever the question, the store gets it once: its answer is kept, an id that
// nobody has included, and a failure is not. An Update, by which a record that
// lost its type is repaired, ends all that was kept.
//
// An answer is as old as its command. A command that waits and then asks again,
// or writes to a session in another way, must not use this store.
type sessionListingStore struct {
	beads.Store
	lists []keptSessionList
	gets  map[string]keptSession
}

type keptSessionList struct {
	query beads.ListQuery
	live  bool // read through the store's live handle
	rows  []beads.Bead
}

type keptSession struct {
	bead beads.Bead
	err  error
}

// List answers a question about live sessions from its listing, and passes any
// other on to the store.
func (s *sessionListingStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	ofSessions := query.Type == session.BeadType || query.Label == session.LabelSession
	if !ofSessions || query.Live || query.IncludesClosed() || query.Limit > 0 {
		return s.listOnce(query, false, s.Store.List)
	}
	// The store has applied the rest of the question, by its own reading of it.
	named := beads.ListQuery{Metadata: query.Metadata, IncludeClosed: true, TierMode: beads.TierBoth}
	unnamed := query
	unnamed.Metadata = nil
	rows, err := s.listOnce(unnamed, false, s.Store.List)
	if err != nil && len(query.Metadata) > 0 && !beads.IsTimeoutError(err) {
		// The listing reads records the question has nothing to do with, and one
		// that cannot be decoded fails it. A store out of time is not asked twice.
		return s.listOnce(query, false, s.Store.List)
	}
	return beads.ApplyListQuery(rows, named), err
}

// ListsWhole implements beads.WholeLister by asking the store: an answer that was
// kept is the store's own.
func (s *sessionListingStore) ListsWhole(query beads.ListQuery) bool {
	return beads.ListsWhole(s.Store, query)
}

// listOnce returns the kept answer to this very question, or asks for one.
func (s *sessionListingStore) listOnce(query beads.ListQuery, live bool, ask func(beads.ListQuery) ([]beads.Bead, error)) ([]beads.Bead, error) {
	for _, kept := range s.lists {
		if kept.live == live && reflect.DeepEqual(kept.query, query) {
			return slices.Clone(kept.rows), nil
		}
	}
	rows, err := ask(query)
	if err == nil {
		s.lists = append(s.lists, keptSessionList{query, live, slices.Clone(rows)})
	}
	return rows, err
}

// Get returns the record with this id.
func (s *sessionListingStore) Get(id string) (beads.Bead, error) {
	if kept, ok := s.gets[id]; ok {
		return kept.bead, kept.err
	}
	b, err := s.Store.Get(id)
	if err == nil || errors.Is(err, beads.ErrNotFound) {
		if s.gets == nil {
			s.gets = map[string]keptSession{}
		}
		s.gets[id] = keptSession{b, err}
	}
	return b, err
}

// Update writes to the store and forgets what was read before.
func (s *sessionListingStore) Update(id string, opts beads.UpdateOpts) error {
	s.lists, s.gets = nil, nil
	return s.Store.Update(id, opts)
}

// Handles returns the handles of the store itself: a live read is never answered
// from a listing, only from the same live read before it.
func (s *sessionListingStore) Handles() beads.StoreHandles {
	handles := beads.HandlesFor(s.Store)
	handles.Live = liveSessionReader{handles.Live, s}
	return handles
}

type liveSessionReader struct {
	beads.LiveReader
	kept *sessionListingStore
}

func (r liveSessionReader) List(query beads.ListQuery) ([]beads.Bead, error) {
	return r.kept.listOnce(query, true, r.LiveReader.List)
}
