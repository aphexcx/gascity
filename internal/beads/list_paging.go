package beads

import (
	"errors"
	"log/slog"
	"slices"
)

// BoundedListPager is an optional backing-fetch capability. A true result means
// each backing result honors the query's limit and compound seek boundary,
// including exclusion filters. A logical slice limit alone does not qualify.
type BoundedListPager interface {
	BoundsListPages(ListQuery) bool
}

// ReaderBoundsListPages reports whether paging avoids repeated whole reads.
// Unknown readers conservatively use one complete read instead.
func ReaderBoundsListPages(reader interface {
	List(ListQuery) ([]Bead, error)
}, query ListQuery,
) bool {
	pager, ok := reader.(BoundedListPager)
	return ok && pager.BoundsListPages(query)
}

// BoundsListPages reports the native store's exact backing-page support.
func (s *NativeDoltStore) BoundsListPages(query ListQuery) bool {
	return query.Sort == SortCreatedDescIDAsc && query.Limit > 0 && nativeCreatedLimitPushdown(query) == query.Limit
}

// BoundsListPages reports whether bd itself cuts the read at the query's limit.
// bd list resumes after no row and cuts in its own order, so this holds only for
// a first read by a caller that accepts that order. A read of both planes is one
// bounded read only when a single bd list answers it.
//
// bd merges the two copies of an ID that sits in both planes after its cut. An
// answer is therefore complete only when it holds less than half the limit, and
// a caller checks the rows it uses with a SinglePlaneProof.
func (s *BdStore) BoundsListPages(query ListQuery) bool {
	if query.Limit <= 0 || !acceptsBdCut(query) {
		return false
	}
	if query.Label != "" && !bdFlagNamesLabel(query.Label) {
		return false // bd list would miss rows that bd query still finds.
	}
	serverQuery, clientFilteredAssignees := bdServerQueryForAssignees(query)
	return !bdListRequiresClientLimit(query, serverQuery, clientFilteredAssignees)
}

// SinglePlaneProof tells whether rows read from a bd-backed store are the only
// copies of their IDs. bd keeps its rows in two planes, and an ID can sit in both.
// Which copy an answer then holds depends on the filters and the limit bd was
// given, on bd's mode, and on how gc merges two answers.
//
// The IDs in both planes are listed before the read and again after it. A copy
// that comes or goes in between is in one of the two lists.
type SinglePlaneProof struct {
	reader interface {
		List(ListQuery) ([]Bead, error)
	}
	before map[string]bool
	err    error
}

// StartSinglePlaneProof lists the IDs in both planes. Call it before the read.
func StartSinglePlaneProof(reader interface {
	List(ListQuery) ([]Bead, error)
},
) *SinglePlaneProof {
	before, err := idsInBothPlanes(reader)
	return &SinglePlaneProof{reader: reader, before: before, err: err}
}

// Holds reports whether each of rows, all read since the proof started, is the
// only copy of its ID. Without both lists nothing is proven.
func (p *SinglePlaneProof) Holds(rows []Bead) bool {
	if len(rows) == 0 {
		return true
	}
	after, err := map[string]bool(nil), p.err
	if err == nil {
		after, err = idsInBothPlanes(p.reader)
	}
	if err != nil {
		if !isBdSQLUnsupportedInEmbeddedMode(err) {
			slog.Warn("beads: IDs in both bd planes unknown, reading without bd's filters", "error", err)
		}
		return false
	}
	return !slices.ContainsFunc(rows, func(b Bead) bool { return p.before[b.ID] || after[b.ID] })
}

func idsInBothPlanes(reader interface {
	List(ListQuery) ([]Bead, error)
},
) (map[string]bool, error) {
	rows, err := reader.List(ListQuery{BDBothPlanes: true, TierMode: TierBoth})
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(rows))
	for _, row := range rows {
		ids[row.ID] = true
	}
	return ids, nil
}

// BoundsListPages forwards authoritative reads to the backing capability.
// Cache-only scans do not have bounded backing pagination.
func (c *CachingStore) BoundsListPages(query ListQuery) bool {
	return query.Live && ReaderBoundsListPages(c.backing, query)
}

func (r logicalLiveStoreReader) BoundsListPages(query ListQuery) bool {
	query.Live, query.TierMode = true, TierBoth
	return ReaderBoundsListPages(r.store, query)
}

func (r liveStoreReader) BoundsListPages(query ListQuery) bool {
	query.Live, query.TierMode = true, TierBoth
	return ReaderBoundsListPages(r.store.backing, query)
}

// ListAllPages reads a complete result with exact pages only when the reader
// bounds its backing fetch. Any partial result is an error: safety checks must
// never interpret an omitted row as proof that no live work exists.
func ListAllPages(reader LiveReader, query ListQuery) ([]Bead, error) {
	query.Sort = SortCreatedDescIDAsc
	query.Limit = 1000
	if !ReaderBoundsListPages(reader, query) {
		query.Limit = 0
		return reader.List(query)
	}
	var rows []Bead
	for {
		page, err := reader.List(query)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if len(page) < query.Limit {
			return rows, nil
		}
		last := page[len(page)-1]
		next := &SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
		if query.SeekAfter != nil && !query.SeekAfter.After(last, query.Sort) {
			return nil, errors.New("list page did not advance")
		}
		query.SeekAfter = next
	}
}
