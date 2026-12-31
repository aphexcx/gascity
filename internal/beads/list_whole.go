package beads

// WholeLister is an optional capability of a store: it tells which lists are sure
// to have every bead that matches and that the store can decode. A cache that fell
// behind and a script that leaves closed beads out both give a shorter list and no
// error, and another question may bring up what is missing.
type WholeLister interface {
	ListsWhole(ListQuery) bool
}

// ListsWhole reports whether a List of the query that succeeds is sure to have
// every bead that matches (see WholeLister). A store that does not say is not sure.
func ListsWhole(store Store, query ListQuery) bool {
	lister, ok := store.(WholeLister)
	return ok && lister.ListsWhole(query)
}

// ListsWhole implements WholeLister: a list reads the records.
func (s *NativeDoltStore) ListsWhole(ListQuery) bool { return true }

// ListsWhole implements WholeLister: bd reads the records.
func (s *BdStore) ListsWhole(ListQuery) bool { return true }

// ListsWhole implements WholeLister: a list reads the records.
func (s *SQLiteStore) ListsWhole(ListQuery) bool { return true }

// ListsWhole implements WholeLister: the store holds the records.
func (m *MemStore) ListsWhole(ListQuery) bool { return true }

// ListsWhole implements WholeLister. A list that does not go to the backing store
// may lack beads that another process made, and the labels of those it has.
func (c *CachingStore) ListsWhole(query ListQuery) bool {
	return (query.Live || query.IncludesClosed()) && ListsWhole(c.backing, query)
}
