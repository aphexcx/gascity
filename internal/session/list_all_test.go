package session

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestListAllSessionBeads exercises the type+label union helper across the
// matrix of bead shapes the production fleet has been observed to carry.
// The motivating bug: canonical configured_named_session beads can lose
// their gc:session label after a crash, but retain issue_type=session.
// A label-only query strands them invisible. The union here makes both
// type-only and label-only beads visible while still filtering out beads
// that satisfy neither predicate.
func TestListAllSessionBeads(t *testing.T) {
	store := beads.NewMemStore()

	// Bead with both Type and Label — the canonical, healthy shape.
	healthy, err := store.Create(beads.Bead{
		Title:    "healthy",
		Type:     BeadType,
		Labels:   []string{LabelSession},
		Metadata: map[string]string{"session_name": "healthy"},
	})
	if err != nil {
		t.Fatalf("create healthy session bead: %v", err)
	}

	// Bead with Type only and NO gc:session label — the production
	// failure mode this whole change exists to fix.
	typeOnly, err := store.Create(beads.Bead{
		Title:    "type-only",
		Type:     BeadType,
		Metadata: map[string]string{"session_name": "type-only"},
	})
	if err != nil {
		t.Fatalf("create type-only session bead: %v", err)
	}

	// Bead with Label only and empty Type — the legacy repairable shape
	// IsSessionBeadOrRepairable was originally written for.
	labelOnly, err := store.Create(beads.Bead{
		Title:    "label-only",
		Labels:   []string{LabelSession},
		Metadata: map[string]string{"session_name": "label-only"},
	})
	if err != nil {
		t.Fatalf("create label-only session bead: %v", err)
	}
	// MemStore.Create defaults empty Type to "task"; rewrite to empty so
	// the repairable shape is preserved.
	empty := ""
	if err := store.Update(labelOnly.ID, beads.UpdateOpts{Type: &empty}); err != nil {
		t.Fatalf("clear type on label-only bead: %v", err)
	}

	// Bead with neither — must not surface.
	if _, err := store.Create(beads.Bead{
		Title: "unrelated",
		Type:  "task",
	}); err != nil {
		t.Fatalf("create unrelated bead: %v", err)
	}

	got, err := ListAllSessionBeads(store, beads.ListQuery{})
	if err != nil {
		t.Fatalf("ListAllSessionBeads: %v", err)
	}
	gotIDs := make(map[string]bool, len(got))
	for _, b := range got {
		if gotIDs[b.ID] {
			t.Errorf("duplicate bead ID %q in result", b.ID)
		}
		gotIDs[b.ID] = true
	}
	if !gotIDs[healthy.ID] {
		t.Errorf("expected healthy bead %s in result", healthy.ID)
	}
	if !gotIDs[typeOnly.ID] {
		t.Errorf("expected type-only bead %s in result (production failure mode)", typeOnly.ID)
	}
	if !gotIDs[labelOnly.ID] {
		t.Errorf("expected label-only repairable bead %s in result", labelOnly.ID)
	}
	if len(got) != 3 {
		t.Errorf("expected exactly 3 session beads, got %d", len(got))
	}
}

// TestListAllSessionBeads_IncludeClosed verifies the caller's
// IncludeClosed filter is preserved across both legs of the union.
func TestListAllSessionBeads_IncludeClosed(t *testing.T) {
	store := beads.NewMemStore()

	open, err := store.Create(beads.Bead{
		Title:  "open",
		Type:   BeadType,
		Labels: []string{LabelSession},
	})
	if err != nil {
		t.Fatalf("create open: %v", err)
	}
	closed, err := store.Create(beads.Bead{
		Title:  "closed",
		Type:   BeadType,
		Labels: []string{LabelSession},
	})
	if err != nil {
		t.Fatalf("create closed: %v", err)
	}
	if err := store.Close(closed.ID); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Default (IncludeClosed=false): only the open bead.
	got, err := ListAllSessionBeads(store, beads.ListQuery{})
	if err != nil {
		t.Fatalf("ListAllSessionBeads open-only: %v", err)
	}
	if len(got) != 1 || got[0].ID != open.ID {
		t.Errorf("open-only query: got %d beads, want exactly open %s; got=%+v", len(got), open.ID, got)
	}

	// IncludeClosed=true: both.
	got, err = ListAllSessionBeads(store, beads.ListQuery{IncludeClosed: true})
	if err != nil {
		t.Fatalf("ListAllSessionBeads include-closed: %v", err)
	}
	ids := map[string]bool{}
	for _, b := range got {
		ids[b.ID] = true
	}
	if !ids[open.ID] || !ids[closed.ID] {
		t.Errorf("include-closed: missing open=%v closed=%v in %+v", ids[open.ID], ids[closed.ID], got)
	}
}

// TestListAllSessionBeads_DedupedAcrossLegs verifies a bead that matches
// both queries (the healthy Type+Label shape) is returned exactly once.
func TestListAllSessionBeads_DedupedAcrossLegs(t *testing.T) {
	store := beads.NewMemStore()
	healthy, err := store.Create(beads.Bead{
		Title:  "healthy",
		Type:   BeadType,
		Labels: []string{LabelSession},
	})
	if err != nil {
		t.Fatalf("create healthy: %v", err)
	}
	got, err := ListAllSessionBeads(store, beads.ListQuery{})
	if err != nil {
		t.Fatalf("ListAllSessionBeads: %v", err)
	}
	count := 0
	for _, b := range got {
		if b.ID == healthy.ID {
			count++
		}
	}
	if count != 1 {
		t.Errorf("healthy bead %s returned %d times, want 1", healthy.ID, count)
	}
}

// TestListAllSessionBeads_SortRespected verifies the caller's Sort field
// is propagated to both legs of the union.
func TestListAllSessionBeads_SortRespected(t *testing.T) {
	store := beads.NewMemStore()

	// Create three Type+Label beads with distinct creation times so
	// sort order is deterministic. MemStore.Create stamps CreatedAt at
	// time.Now(), so we space them with tiny sleeps to keep the test
	// fast but the ordering reliable.
	var ids []string
	for i := 0; i < 3; i++ {
		b, err := store.Create(beads.Bead{
			Title:  "s",
			Type:   BeadType,
			Labels: []string{LabelSession},
		})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids = append(ids, b.ID)
		time.Sleep(2 * time.Millisecond)
	}

	asc, err := ListAllSessionBeads(store, beads.ListQuery{Sort: beads.SortCreatedAsc})
	if err != nil {
		t.Fatalf("asc: %v", err)
	}
	if len(asc) != 3 {
		t.Fatalf("asc len = %d, want 3", len(asc))
	}
	for i, want := range ids {
		if asc[i].ID != want {
			t.Errorf("asc[%d] = %s, want %s", i, asc[i].ID, want)
		}
	}

	desc, err := ListAllSessionBeads(store, beads.ListQuery{Sort: beads.SortCreatedDesc})
	if err != nil {
		t.Fatalf("desc: %v", err)
	}
	if len(desc) != 3 {
		t.Fatalf("desc len = %d, want 3", len(desc))
	}
	for i, want := range []string{ids[2], ids[1], ids[0]} {
		if desc[i].ID != want {
			t.Errorf("desc[%d] = %s, want %s", i, desc[i].ID, want)
		}
	}
}

// TestListAllSessionBeads_GlobalSortAcrossLegs guards against the
// regression where each leg of the union was sorted independently but
// the merged result was not. Creating beads with alternating shapes
// (type-only, label-only, type-only) means a leg-local sort would
// emit type-only rows before label-only rows regardless of CreatedAt;
// only a global sort yields the expected creation order.
func TestListAllSessionBeads_GlobalSortAcrossLegs(t *testing.T) {
	store := beads.NewMemStore()
	empty := ""

	// First bead: type-only.
	b0, err := store.Create(beads.Bead{Title: "t0", Type: BeadType})
	if err != nil {
		t.Fatalf("create b0: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Second bead: label-only (Type cleared after create).
	b1, err := store.Create(beads.Bead{Title: "t1", Labels: []string{LabelSession}})
	if err != nil {
		t.Fatalf("create b1: %v", err)
	}
	if err := store.Update(b1.ID, beads.UpdateOpts{Type: &empty}); err != nil {
		t.Fatalf("clear type on b1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Third bead: type-only.
	b2, err := store.Create(beads.Bead{Title: "t2", Type: BeadType})
	if err != nil {
		t.Fatalf("create b2: %v", err)
	}

	asc, err := ListAllSessionBeads(store, beads.ListQuery{Sort: beads.SortCreatedAsc})
	if err != nil {
		t.Fatalf("asc: %v", err)
	}
	wantAsc := []string{b0.ID, b1.ID, b2.ID}
	if len(asc) != len(wantAsc) {
		t.Fatalf("asc len = %d, want %d (%v)", len(asc), len(wantAsc), asc)
	}
	for i, want := range wantAsc {
		if asc[i].ID != want {
			t.Errorf("asc[%d] = %s, want %s (full order: %+v)", i, asc[i].ID, want, asc)
		}
	}

	desc, err := ListAllSessionBeads(store, beads.ListQuery{Sort: beads.SortCreatedDesc})
	if err != nil {
		t.Fatalf("desc: %v", err)
	}
	wantDesc := []string{b2.ID, b1.ID, b0.ID}
	if len(desc) != len(wantDesc) {
		t.Fatalf("desc len = %d, want %d (%v)", len(desc), len(wantDesc), desc)
	}
	for i, want := range wantDesc {
		if desc[i].ID != want {
			t.Errorf("desc[%d] = %s, want %s (full order: %+v)", i, desc[i].ID, want, desc)
		}
	}
}

// TestListAllSessionBeads_LimitAppliedOnce verifies Limit is applied
// to the merged result, not independently to each underlying query
// (which could return up to 2× the requested rows).
func TestListAllSessionBeads_LimitAppliedOnce(t *testing.T) {
	store := beads.NewMemStore()
	empty := ""

	var ids []string
	for i := 0; i < 4; i++ {
		var b beads.Bead
		var err error
		if i%2 == 0 {
			b, err = store.Create(beads.Bead{Title: "type-only", Type: BeadType})
		} else {
			b, err = store.Create(beads.Bead{Title: "label-only", Labels: []string{LabelSession}})
			if err == nil {
				err = store.Update(b.ID, beads.UpdateOpts{Type: &empty})
			}
		}
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids = append(ids, b.ID)
		time.Sleep(2 * time.Millisecond)
	}

	got, err := ListAllSessionBeads(store, beads.ListQuery{Limit: 2, Sort: beads.SortCreatedAsc})
	if err != nil {
		t.Fatalf("ListAllSessionBeads: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (Limit must be applied to the union, not per leg)", len(got))
	}
	if got[0].ID != ids[0] || got[1].ID != ids[1] {
		t.Errorf("got IDs [%s, %s], want [%s, %s] (oldest two)", got[0].ID, got[1].ID, ids[0], ids[1])
	}
}

// TestListAllSessionBeads_NilStore returns empty without error.
func TestListAllSessionBeads_NilStore(t *testing.T) {
	got, err := ListAllSessionBeads(nil, beads.ListQuery{})
	if err != nil {
		t.Errorf("nil store should not error, got %v", err)
	}
	if len(got) != 0 {
		t.Errorf("nil store should return empty, got %d beads", len(got))
	}
}

// TestListAll_CachePartialDoesNotReadThroughToBackingStore is the regression
// test for ga-tr8iti / #5276. listAllBeads built its query with no Status
// field, so cacheServableForListQueryLocked (internal/beads/caching_store_reads.go)
// never matched it against partialPrimeStatuses and the census fell through to
// a live backing-store read on every call under a partial prime (PrimeActive),
// defeating the cache for this hot path. ListAll must pin Status "open" when
// !IncludeClosed, mirroring listSessionBeadsByMetadata (resolve.go), so a
// cachePartial CachingStore serves the census from its primed snapshot and
// stays blind to a bead written directly to the backing store afterwards.
func TestListAll_CachePartialDoesNotReadThroughToBackingStore(t *testing.T) {
	backing := beads.NewMemStore()
	primed, err := backing.Create(beads.Bead{
		Title:    "primed",
		Type:     BeadType,
		Labels:   []string{LabelSession},
		Metadata: map[string]string{"session_name": "primed"},
	})
	if err != nil {
		t.Fatalf("create primed session bead: %v", err)
	}

	cache := beads.NewCachingStoreForTest(backing, nil)
	if err := cache.PrimeActive(); err != nil {
		t.Fatalf("PrimeActive: %v", err)
	}

	// Written directly to the backing store AFTER the partial-prime snapshot
	// was taken — the cache never observed it, so a cache-served census must
	// not see it either.
	direct, err := backing.Create(beads.Bead{
		Title:    "direct",
		Type:     BeadType,
		Labels:   []string{LabelSession},
		Metadata: map[string]string{"session_name": "direct"},
	})
	if err != nil {
		t.Fatalf("create direct session bead: %v", err)
	}

	store := NewStore(beads.SessionStore{Store: cache})
	got, err := store.ListAll(ListAllOptions{})
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}

	gotIDs := make(map[string]bool, len(got))
	for _, info := range got {
		gotIDs[info.ID] = true
	}
	if !gotIDs[primed.ID] {
		t.Errorf("expected primed bead %s (present at PrimeActive time) in cache-served result", primed.ID)
	}
	if gotIDs[direct.ID] {
		t.Errorf("bead %s written directly to backing after PrimeActive leaked into the census — ListAll should be cache-served under a partial prime, not read through to backing", direct.ID)
	}
}

// One damaged record, or a failed read of one of bd's two tables, costs a listing
// with closed sessions that record or that table, and never the sessions it has.
func TestListAllSessionBeadsWithClosedKeepsWhatADamagedBdStoreHas(t *testing.T) {
	const good = `{"id":"s-1","title":"good","status":"closed","issue_type":"session","labels":["gc:session"],"created_at":"2026-01-02T03:04:05Z"}`
	const damaged = `{"id":"s-2","title":"damaged","status":"closed","issue_type":"session","labels":["gc:session"],"created_at":"not-a-time"}`
	for _, tc := range []struct {
		name     string
		list     string // what bd list prints
		queryErr error  // of bd query, which reads the passing records
	}{
		{"a damaged record", "[" + good + "," + damaged + "]", nil},
		{"the passing records cannot be read", "[" + good + "]", errors.New("exit status 1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
				if args[0] == "query" {
					return []byte("[]"), tc.queryErr
				}
				return []byte(tc.list), nil
			})
			got, err := ListAllSessionBeads(store, beads.ListQuery{IncludeClosed: true, TierMode: beads.TierBoth})
			if len(got) != 1 || got[0].ID != "s-1" || !beads.IsPartialResult(err) {
				t.Errorf("listed %+v, error %v; want s-1 and a partial result", got, err)
			}
		})
	}
}

// A cache that cannot read the closed sessions by type gives the open ones and a
// partial result. The closed ones are then still found by their label.
func TestListAllSessionBeadsWithClosedFindsByLabelWhatTheTypeReadLost(t *testing.T) {
	rows := []beads.Bead{
		{ID: "s-open", Type: BeadType, Status: "open", Labels: []string{LabelSession}},
		{ID: "s-closed", Type: BeadType, Status: "closed", Labels: []string{LabelSession}},
	}
	backing := &legFaultStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil)}
	store := beads.NewCachingStoreForTest(backing, nil)
	if err := store.Prime(t.Context()); err != nil {
		t.Fatal(err)
	}
	backing.typeErr = errors.New("boom")
	got, err := ListAllSessionBeads(store, beads.ListQuery{IncludeClosed: true})
	if len(got) != 2 || !beads.IsPartialResult(err) {
		t.Errorf("listed %+v, error %v; want both sessions and a partial result", got, err)
	}
}

// handOverStore counts how often a list handed over each record.
type handOverStore struct {
	beads.Store
	handedOver map[string]int
	queries    []beads.ListQuery
	afterList  func()
}

func (s *handOverStore) ListsWhole(q beads.ListQuery) bool { return beads.ListsWhole(s.Store, q) }

func (s *handOverStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	s.queries = append(s.queries, q)
	for _, b := range rows {
		s.handedOver[b.ID]++
	}
	if s.afterList != nil {
		s.afterList()
	}
	return rows, err
}

// Closed sessions pile up, and every one the store hands over has its attached
// data, labels and dependencies read first. A listing that takes them in must not
// get the typed ones a second time for having the label too.
func TestListAllSessionBeadsGetsEveryClosedRecordOnce(t *testing.T) {
	rows := []beads.Bead{
		{ID: "s-live", Type: BeadType, Status: "open", Labels: []string{LabelSession}},
		{ID: "s-closed", Type: BeadType, Status: "closed", Labels: []string{LabelSession}},
		{ID: "s-closed-without-label", Type: BeadType, Status: "closed"},
		{ID: "s-closed-without-type", Status: "closed", Labels: []string{LabelSession}},
		{ID: "s-live-without-type", Status: "open", Labels: []string{LabelSession}},
		{ID: "s-task", Type: "task", Status: "closed", Labels: []string{LabelSession}},
	}
	want := []string{"s-closed", "s-closed-without-label", "s-closed-without-type", "s-live", "s-live-without-type"}
	list := func(t *testing.T, store beads.Store, query beads.ListQuery) []string {
		t.Helper()
		all, err := ListAllSessionBeads(store, query)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, b := range all {
			ids = append(ids, b.ID)
		}
		slices.Sort(ids)
		return ids
	}

	t.Run("one hand-over each", func(t *testing.T) {
		store := &handOverStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), handedOver: map[string]int{}}
		if got := list(t, store, beads.ListQuery{IncludeClosed: true}); !slices.Equal(got, want) {
			t.Errorf("listed %v, want %v", got, want)
		}
		for id, times := range store.handedOver {
			if times != 1 {
				t.Errorf("the store handed over %s %d times, want once", id, times)
			}
		}
	})

	// A record may get its type back between the two reads. It must not fall out
	// of both.
	t.Run("a repair between the reads", func(t *testing.T) {
		store := &handOverStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), handedOver: map[string]int{}}
		store.afterList = func() {
			store.afterList = nil
			repaired := BeadType
			for _, id := range []string{"s-closed-without-type", "s-live-without-type"} {
				if err := store.Update(id, beads.UpdateOpts{Type: &repaired}); err != nil {
					t.Error(err)
				}
			}
		}
		if got := list(t, store, beads.ListQuery{IncludeClosed: true}); !slices.Equal(got, want) {
			t.Errorf("listed %v, want %v", got, want)
		}
	})
}
