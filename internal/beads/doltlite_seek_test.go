//go:build gascity_native_beads

package beads

import (
	"testing"
	"time"
)

// The doltlite seek-safety gates: SQL cannot express the compound
// (created_at, id) boundary, so every SQL-side row cut must be disabled for
// seeked queries and the exact filter applied Go-side before the limit.

func TestDoltliteBoundedTopNDisqualifiesSeek(t *testing.T) {
	sets := []doltliteTableSet{doltliteIssueTables, doltliteWispTables}
	base := ListQuery{Type: "task", Sort: SortCreatedDesc}
	if !doltliteCanSelectBoundedTopN(base, sets, "", 10, "") {
		t.Fatal("baseline bounded query should qualify for SQL top-N (test setup wrong)")
	}
	seeked := base
	seeked.SeekAfter = &SeekBoundary{CreatedAt: time.Now(), ID: "gc-1"}
	if doltliteCanSelectBoundedTopN(seeked, sets, "", 10, "") {
		t.Fatal("seeked query must not take the SQL top-N path — the SQL LIMIT would cut before the boundary filter")
	}
}

func TestDoltliteCountUnsupportedForSeek(t *testing.T) {
	base := ListQuery{Type: "task"}
	if !doltliteCountSupported(base) {
		t.Fatal("baseline query should be countable (test setup wrong)")
	}
	seeked := base
	seeked.SeekAfter = &SeekBoundary{CreatedAt: time.Now(), ID: "gc-1"}
	if doltliteCountSupported(seeked) {
		t.Fatal("seeked query must be count-unsupported — Count cannot reproduce the Go-side boundary")
	}
}

func TestDoltliteFilterBeforeTimesAppliesSeek(t *testing.T) {
	ts := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	rows := []Bead{
		{ID: "gc-3", CreatedAt: ts.Add(2 * time.Second)}, // newer than boundary — drop
		{ID: "gc-2", CreatedAt: ts},                      // boundary row — drop
		{ID: "gc-1", CreatedAt: ts},                      // tie, smaller id — keep (after in DESC)
		{ID: "gc-0", CreatedAt: ts.Add(-time.Second)},    // older — keep
	}
	q := ListQuery{
		Sort:      SortCreatedDesc,
		SeekAfter: &SeekBoundary{CreatedAt: ts, ID: "gc-2"},
	}
	out := filterDoltliteBeforeTimes(rows, q)
	if len(out) != 2 || out[0].ID != "gc-1" || out[1].ID != "gc-0" {
		ids := make([]string, len(out))
		for i, b := range out {
			ids[i] = b.ID
		}
		t.Fatalf("filtered = %v, want [gc-1 gc-0]", ids)
	}
}

// The store embeds a BdStore, whose page capability speaks of bd's cut and not
// of this store's own SQL.
func TestDoltliteReadStoreDeclinesBdPages(t *testing.T) {
	query := ListQuery{
		Status: "closed", Label: "order-tracking", Limit: 10, TierMode: TierBoth,
		BDListOnly: true, Sort: SortCreatedDesc, AllowBackingCreatedLimit: true,
	}
	backing := NewBdStore(t.TempDir(), nil)
	if !ReaderBoundsListPages(backing, query) {
		t.Fatal("BdStore must bound this query (test setup wrong)")
	}
	if ReaderBoundsListPages(&DoltliteReadStore{BdStore: backing}, query) {
		t.Fatal("DoltliteReadStore claimed the page capability of its BdStore")
	}
}

// Both planes leave an excluded type out, and a bounded read is filled with what is
// left.
func TestDoltliteListLeavesOutTypes(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 7, 11, 12, minute, 0, 0, time.UTC) }
	store := newDoltliteStoreWithRows(t, []testDoltliteIssue{
		{ID: "gc-1", Title: "work", Status: "open", IssueType: "task", CreatedAt: at(1)},
		{ID: "gc-2", Title: "note", Status: "open", IssueType: "message", CreatedAt: at(2)},
	}, []testDoltliteIssue{
		{ID: "gc-3", Title: "chore", Status: "open", IssueType: "chore", CreatedAt: at(3)},
		{ID: "gc-4", Title: "mail", Status: "open", IssueType: "message", CreatedAt: at(4)},
	})
	for _, limit := range []int{0, 2} {
		rows, err := store.List(ListQuery{Status: "open", ExcludeTypes: []string{"message"}, TierMode: TierBoth, Sort: SortCreatedAsc, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != "gc-1" || rows[1].ID != "gc-3" {
			t.Errorf("limit %d: got %v, want gc-1 and gc-3", limit, rows)
		}
	}
}
