package main

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/orders"
)

// retentionRowWarnings collects identified decode failures across history and
// descendant reads. It accepts no other partial failure: a failed tier or
// interrupted query cannot establish the retention floor.
type retentionRowWarnings map[string]struct{}

func (w retentionRowWarnings) accept(err error) bool {
	if err == nil {
		return true
	}
	ids := beads.SkippedListRowIDs(err)
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		w[id] = struct{}{}
	}
	return true
}

func (w retentionRowWarnings) report() {
	if len(w) == 0 {
		return
	}
	ids := make([]string, 0, len(w))
	for id := range w {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	log.Printf("order-tracking retention: skipped %d unreadable row(s); their roots are retained when descendant safety cannot be established: %s", len(ids), strings.Join(ids, ","))
}

// errRetentionOtherRecord marks a refused retention delete: the id also names a
// record that is not a closed order run, and the delete would take that record.
var errRetentionOtherRecord = errors.New("id names a record that is not a closed order run")

// deleteClosedOrderRun is deleteWorkflowBead for an id that retention found
// closed and expired. It first asks which record the delete would take.
//
// A bd store can hold one id twice: an old closed copy in its issues table and
// the record in use in its wisps table. bd filters each table by status and
// label before it merges them, and bd show looks at issues first, so both the
// history reads and a point read can answer with the closed copy. bd delete
// takes the wisps record. Of bd's reads only a list by id alone answers with
// that record. The test-only DoltLite reader prefers issues in every read, so
// there this check does not see the other record.
//
// An id the read does not return is left to the delete: some providers leave
// closed beads out of a list by id.
func deleteClosedOrderRun(store beads.Store, id string) error {
	rows, err := beads.HandlesFor(store).Live.List(beads.ListQuery{
		IDs: []string{id}, IncludeClosed: true, TierMode: beads.TierBoth,
		// The native store reports a row it cannot decode only in this order.
		Sort: beads.SortCreatedDescIDAsc, SkipDependencies: true,
	})
	if err != nil {
		return fmt.Errorf("reading the record to delete: %w", err)
	}
	for _, b := range rows {
		if b.Status != "closed" || !orders.IsTrackingBead(b) {
			return errRetentionOtherRecord
		}
	}
	return deleteWorkflowBead(store, id)
}

// logRetainedForOtherRecord names the ids deleteClosedOrderRun refused. The
// closed copy stays until the other record is gone, and without this line it
// would look like a run retention never found.
func logRetainedForOtherRecord(ids []string) {
	if len(ids) == 0 {
		return
	}
	log.Printf("order-tracking retention: retained %d expired closed copy(ies) whose id also names a record that is not a closed order run (a delete would take that record): %s", len(ids), strings.Join(ids, ","))
}
