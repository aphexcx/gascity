package beads

import "errors"

// exactReadBatch is how many ids one list by ids asks for. A stop of the cache's
// owner waits for the batch that is being read.
const exactReadBatch = 500

// exactLister is a store that answers for many ids in one read. BdStore is one,
// because each of its reads starts a program. A store that embeds a BdStore but
// reads elsewhere needs its own. A store without it is asked for each id on its
// own.
type exactLister interface {
	// listExact returns the beads it read, by id. Without an error an id that is
	// not among them is one the store does not hold; with one it is unknown.
	listExact(ids []string) (map[string]Bead, error)
}

var errNotExactIDs = errors.New("not a list of exact ids")

func (s *BdStore) listExact(ids []string) (map[string]Bead, error) {
	query := ListQuery{IDs: ids, IncludeClosed: true, TierMode: TierBoth, Live: true}
	if !isIDOnlyExactListQuery(query) {
		return nil, errNotExactIDs
	}
	rows, err := s.List(query)
	found := make(map[string]Bead, len(rows))
	for _, b := range rows {
		found[b.ID] = b
	}
	return found, err
}

// readEach calls answer once for each id with what the backing's Get returns
// for it: the bead, ErrNotFound, or the error of the read. Several ids are read
// with one list where the backing has one; what a failed list leaves unknown is
// asked for id by id. Once the cache's owner is told to stop no further read is
// started; the ids it left unread are returned, and answer was not called for
// them. What a read brought back before is always handed out first.
//
// A bead from the list has no revision, like every row a reconcile pass or a
// live list puts into the cache of such a store.
func (c *CachingStore) readEach(ids []string, answer func(id string, b Bead, err error)) (unread []string) {
	return c.readEachUntil(c.ownerStopped, ids, answer)
}

// readBack is readEach for the cache's own write, which only its caller
// announces: it reads every id, whether or not the owner was told to stop.
func (c *CachingStore) readBack(ids []string, answer func(id string, b Bead, err error)) {
	c.readEachUntil(func() bool { return false }, ids, answer)
}

// readEachUntil is the body of readEach and readBack: stopped ends it early.
func (c *CachingStore) readEachUntil(stopped func() bool, ids []string, answer func(id string, b Bead, err error)) (unread []string) {
	lister, batched := c.backing.(exactLister)
	for len(ids) > 0 {
		if stopped() {
			return ids
		}
		n := 1
		if batched {
			n = min(len(ids), exactReadBatch)
		}
		chunk := ids[:n]
		ids = ids[n:]
		var found map[string]Bead
		complete := false
		if n > 1 {
			var err error
			found, err = lister.listExact(chunk)
			complete = err == nil
		}
		var lacking []string
		for _, id := range chunk {
			if b, ok := found[id]; ok {
				answer(id, b, nil)
			} else {
				lacking = append(lacking, id)
			}
		}
		for i, id := range lacking {
			if complete {
				answer(id, Bead{}, ErrNotFound)
				continue
			}
			if stopped() {
				return append(lacking[i:], ids...)
			}
			b, err := c.backing.Get(id)
			answer(id, b, err)
		}
	}
	return nil
}
