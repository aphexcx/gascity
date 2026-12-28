package beads

import (
	"slices"
	"testing"
)

// TestListQueryIDsSelectsExactlyTheNamedBeads pins the IN-list selector a lane
// that already knows which beads it needs uses instead of one Get per bead.
//
// The negative is "the beads nobody named are absent". Its control is that the
// named ones are all present — a filter that matched nothing would satisfy the
// negative and say nothing about the selector.
func TestListQueryIDsSelectsExactlyTheNamedBeads(t *testing.T) {
	store := NewMemStore()
	var ids []string
	for range 5 {
		b, err := store.Create(Bead{Title: "work"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		ids = append(ids, b.ID)
	}
	want := []string{ids[1], ids[3]}

	got, err := store.List(ListQuery{IDs: want})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("List(IDs=%v) returned %d bead(s), want %d", want, len(got), len(want))
	}
	found := map[string]bool{}
	for _, b := range got {
		found[b.ID] = true
	}
	for _, id := range want {
		if !found[id] {
			t.Fatalf("List(IDs=%v) missing %s; the selector is matching nothing rather than selecting", want, id)
		}
	}
}

// TestListQueryIDsIsAFilterNotAScan pins that an IDs query needs no AllowScan:
// naming the rows IS the filter, and requiring the scan opt-in would push the
// batched form back into the population-read vocabulary it exists to leave.
func TestListQueryIDsIsAFilterNotAScan(t *testing.T) {
	if !(ListQuery{IDs: []string{"ga-1"}}).HasFilter() {
		t.Fatal("ListQuery{IDs} reports no filter, so it would require AllowScan")
	}
	if (ListQuery{}).HasFilter() {
		t.Fatal("the empty query reports a filter; HasFilter is not discriminating")
	}
}

// TestListQueryIDsComposesWithStatus pins that IDs narrows conjunctively like
// every other selector — the route-repair re-verify asks "these ids, still
// open", and an IDs clause that overrode Status would hand it closed rows.
func TestListQueryIDsComposesWithStatus(t *testing.T) {
	store := NewMemStore()
	open, err := store.Create(Bead{Title: "open"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	closed, err := store.Create(Bead{Title: "closed"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.Close(closed.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	got, err := store.List(ListQuery{IDs: []string{open.ID, closed.ID}, Status: "open"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].ID != open.ID {
		t.Fatalf("List(IDs+open) = %v, want only %s", beadIDsOf(got), open.ID)
	}
	// Control: without the status clause both ids come back, so the assertion
	// above measured the composition and not an empty id set.
	both, err := store.List(ListQuery{IDs: []string{open.ID, closed.ID}, IncludeClosed: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(both) != 2 {
		t.Fatalf("List(IDs, IncludeClosed) = %v, want both ids", beadIDsOf(both))
	}
}

// TestListQueryLabelsAnyReachesEveryReadThatNarrows pins where the filter goes:
// into the native search, and past every shortcut that would answer or cut rows
// without it.
func TestListQueryLabelsAnyReachesEveryReadThatNarrows(t *testing.T) {
	q := ListQuery{LabelsAny: []string{"alpha", "beta"}}
	if !q.HasFilter() {
		t.Error("ListQuery{LabelsAny} reports no filter, so it would require AllowScan")
	}
	if got := nativeIssueFilterFromListQuery(q).LabelsAny; !slices.Equal(got, q.LabelsAny) {
		t.Errorf("the native search gets the labels %v, want %v", got, q.LabelsAny)
	}
	if !bdListRequiresClientLimit(q, q, false) {
		t.Error("bd list may cut rows before the filter has seen them")
	}
	if canApplyWispsServerLimit(q) {
		t.Error("bd query may cut rows before the filter has seen them")
	}
	byID := ListQuery{IDs: []string{"gc-1"}, IncludeClosed: true}
	if !isIDOnlyExactListQuery(byID) {
		t.Fatal("the plain id lookup is not one; the check below proves nothing")
	}
	byID.LabelsAny = q.LabelsAny
	if isIDOnlyExactListQuery(byID) {
		t.Error("an id lookup with labels is served as a lookup by id alone")
	}
}

func beadIDsOf(items []Bead) []string {
	out := make([]string, 0, len(items))
	for _, b := range items {
		out = append(out, b.ID)
	}
	return out
}
