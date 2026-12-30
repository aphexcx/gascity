package beads_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

func argAfter(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// bd compares whole seconds of UTC, strictly before the bound.
func TestBdStoreUpdatedBeforeReachesBothBdReads(t *testing.T) {
	second := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		bound time.Time
		want  string
	}{
		{"whole second", second, "2026-12-17T12:00:00Z"},
		{"one nanosecond later", second.Add(time.Nanosecond), "2026-12-17T12:00:01Z"},
		{"last nanosecond", second.Add(time.Second - time.Nanosecond), "2026-12-17T12:00:01Z"},
		{"another zone", second.Add(500 * time.Millisecond).In(time.FixedZone("east", 5*60*60+1800)), "2026-12-17T12:00:01Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := beadstest.NewBDStandIn(nil)
			store := beads.NewBdStore(t.TempDir(), bd.Run)
			if _, err := store.List(beads.ListQuery{Status: "closed", UpdatedBefore: tc.bound, Limit: 5, TierMode: beads.TierBoth}); err != nil {
				t.Fatal(err)
			}
			calls := bd.Calls()
			if len(calls) != 3 {
				t.Fatalf("%d bd commands, want the IDs in both planes, a list and a query", len(calls))
			}
			calls = calls[1:]
			if got := argAfter(calls[0].Args, "--updated-before"); got != tc.want {
				t.Errorf("bd list --updated-before = %q, want %q", got, tc.want)
			}
			if got := argAfter(calls[1].Args, "--json"); !strings.HasSuffix(got, " AND updated<"+tc.want) {
				t.Errorf("bd query expression = %q, want it to end with updated<%s", got, tc.want)
			}
			for _, call := range calls {
				if got := argAfter(call.Args, "--limit"); got != "0" {
					t.Errorf("bd %s --limit = %q, want 0: gc filters the last second itself", call.Args[0], got)
				}
			}
		})
	}
}

// What bd sends is a superset of what the query keeps, to the row.
func TestBdStoreUpdatedBeforeKeepsWhatTheFilterKeeps(t *testing.T) {
	second := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var rows []beads.Bead
	for i := -2; i <= 2; i++ {
		at := second.Add(time.Duration(i) * time.Second)
		rows = append(rows,
			beads.Bead{ID: fmt.Sprintf("updated%+d", i), Status: "closed", CreatedAt: second.Add(-time.Hour), UpdatedAt: at},
			beads.Bead{ID: fmt.Sprintf("updated%+d-wisp", i), Status: "closed", CreatedAt: second.Add(-time.Hour), UpdatedAt: at, Ephemeral: true},
			// Without an update time the creation time decides, Go-side.
			beads.Bead{ID: fmt.Sprintf("created%+d", i), Status: "closed", CreatedAt: at},
		)
	}
	for _, offset := range []time.Duration{0, time.Nanosecond, 999 * time.Millisecond, time.Second} {
		query := beads.ListQuery{Status: "closed", UpdatedBefore: second.Add(offset), TierMode: beads.TierBoth, Sort: beads.SortCreatedDescIDAsc}
		want := beads.ApplyListQuery(slices.Clone(rows), query)
		got, err := beads.NewBdStore(t.TempDir(), beadstest.NewBDStandIn(rows).Run).List(query)
		if err != nil {
			t.Fatal(err)
		}
		if gotIDs, wantIDs := beadIDs(got), beadIDs(want); !slices.Equal(gotIDs, wantIDs) {
			t.Errorf("bound +%v: got %v, want %v", offset, gotIDs, wantIDs)
		}
	}
}

func TestBdStoreExcludeLabelsReachBdListOnlyWhenExact(t *testing.T) {
	rows := []beads.Bead{
		{ID: "a", Status: "closed", Labels: []string{"keep", "x:1"}},
		{ID: "b", Status: "closed", Labels: []string{"keep", "b"}},
		{ID: "c", Status: "closed", Labels: []string{"keep", "x:1,b"}},
		{ID: "d", Status: "closed", Labels: []string{"keep", " x:1"}},
	}
	for _, tc := range []struct {
		exclude, wantFlags []string
		wantLimit          string
		want               string
	}{
		{[]string{"x:1"}, []string{"--exclude-label=x:1"}, "1", "b"},
		{[]string{"x:1", "rig/b c"}, []string{"--exclude-label=x:1", "--exclude-label=rig/b c"}, "1", "b"},
		// bd would split these into other labels, or trim them.
		{[]string{"x:1,b"}, nil, "0", "a"},
		{[]string{" x:1", "x:1"}, []string{"--exclude-label=x:1"}, "0", "b"},
		{[]string{`x:"1"`}, nil, "0", "a"},
		{[]string{"x:1\n"}, nil, "0", "a"},
		{[]string{""}, nil, "0", "a"},
	} {
		t.Run(fmt.Sprintf("%q", tc.exclude), func(t *testing.T) {
			bd := beadstest.NewBDStandIn(rows)
			got, err := beads.NewBdStore(t.TempDir(), bd.Run).List(beads.ListQuery{
				Status: "closed", Label: "keep", ExcludeLabels: tc.exclude, Limit: 1, TierMode: beads.TierBoth,
				BDListOnly: true, Sort: beads.SortCreatedDesc, AllowBackingCreatedLimit: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			args := bd.Calls()[0].Args
			var flags []string
			for _, arg := range args {
				if strings.HasPrefix(arg, "--exclude-label") {
					flags = append(flags, arg)
				}
			}
			if !slices.Equal(flags, tc.wantFlags) {
				t.Errorf("flags = %q, want %q", flags, tc.wantFlags)
			}
			if limit := argAfter(args, "--limit"); limit != tc.wantLimit {
				t.Errorf("--limit = %s, want %s", limit, tc.wantLimit)
			}
			if tc.wantLimit == "1" && (len(got) != 1 || got[0].ID != tc.want) {
				t.Errorf("got %v, want [%s]", beadIDs(got), tc.want)
			}
			if len(got) != 1 {
				t.Errorf("got %d rows, want the limit filled", len(got))
			}
		})
	}
}

// The capability promises that bd cuts the read. Every query shape that BdStore
// cuts itself must decline.
func TestBdStoreBoundsListPages(t *testing.T) {
	bounded := beads.ListQuery{
		Status: "closed", Label: "keep", ExcludeLabels: []string{"x:1"}, Limit: 10, TierMode: beads.TierBoth,
		BDListOnly: true, Sort: beads.SortCreatedDesc, AllowBackingCreatedLimit: true,
	}
	for _, tc := range []struct {
		name string
		edit func(*beads.ListQuery)
		want bool
	}{
		{"first read", func(*beads.ListQuery) {}, true},
		{"no limit", func(q *beads.ListQuery) { q.Limit = 0 }, false},
		{"exact order wanted", func(q *beads.ListQuery) { q.AllowBackingCreatedLimit = false }, false},
		{"paging order", func(q *beads.ListQuery) { q.Sort = beads.SortCreatedDescIDAsc }, false},
		{"resumed after a row", func(q *beads.ListQuery) { q.SeekAfter = &beads.SeekBoundary{ID: "a"} }, false},
		{"two commands", func(q *beads.ListQuery) { q.BDListOnly = false }, false},
		{"one plane", func(q *beads.ListQuery) { q.TierMode = beads.TierIssues }, false},
		{"update bound", func(q *beads.ListQuery) { q.UpdatedBefore = time.Unix(1, 0) }, false},
		{"label bd list cannot name", func(q *beads.ListQuery) { q.Label = "a,b" }, false},
		{"label bd cannot exclude", func(q *beads.ListQuery) { q.ExcludeLabels = []string{"x:1", "a,b"} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := bounded
			tc.edit(&query)
			bd := beadstest.NewBDStandIn(nil)
			store := beads.NewBdStore(t.TempDir(), bd.Run)
			if got := beads.ReaderBoundsListPages(store, query); got != tc.want {
				t.Fatalf("BoundsListPages = %v, want %v", got, tc.want)
			}
			if _, err := store.List(query); err != nil {
				t.Fatal(err)
			}
			if limit := argAfter(bd.Calls()[0].Args, "--limit"); tc.want && limit != "10" {
				t.Fatalf("bd list --limit = %s, want the query's 10", limit)
			}
		})
	}
}

func TestBdStoreListFailsWhenBdRefusesAFilter(t *testing.T) {
	refusal := errors.New("exit status 1: Error: unknown flag: --updated-before")
	for _, refused := range []string{"list", "query"} {
		t.Run(refused, func(t *testing.T) {
			store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
				if args[0] == refused {
					return nil, refusal
				}
				return []byte("[]"), nil
			})
			got, err := store.List(beads.ListQuery{Status: "closed", UpdatedBefore: time.Unix(1, 0), TierMode: beads.TierBoth})
			if !errors.Is(err, refusal) || len(got) != 0 {
				t.Fatalf("got %v and error %v, want bd's refusal", got, err)
			}
		})
	}
}

// bd filters its two planes one by one, so for an ID in both a date can hide the
// copy that bd and gc would answer with and bring up the other one.
func TestBdStoreUpdatedBeforeAnswersAsWithoutTheDate(t *testing.T) {
	bound := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	old, recent := bound.Add(-time.Hour), bound.Add(time.Hour)
	closed := func(id string, at time.Time, wisp bool, labels ...string) beads.Bead {
		return beads.Bead{ID: id, Title: id, Status: "closed", CreatedAt: old, UpdatedAt: at, Ephemeral: wisp, Labels: labels}
	}
	noHistory := func(b beads.Bead) beads.Bead {
		b.NoHistory = true
		return b
	}
	plain := []beads.Bead{closed("due", old, true), closed("due-issue", old, false), closed("recent", recent, true)}
	for _, tc := range []struct {
		name  string
		rows  []beads.Bead // Of two rows with one ID, the last is the wisp copy.
		query beads.ListQuery
		want  []string
		calls int
	}{
		{"one copy each", plain, beads.ListQuery{TierMode: beads.TierBoth}, []string{"due", "due-issue"}, 4},
		{"wisps alone", []beads.Bead{plain[0], plain[2]}, beads.ListQuery{TierMode: beads.TierBoth}, []string{"due"}, 4},
		{"recent ephemeral issues copy", []beads.Bead{closed("both", recent, true), noHistory(closed("both", old, false))}, beads.ListQuery{TierMode: beads.TierBoth}, nil, 6},
		{"copies that agree", []beads.Bead{closed("both", old, false), closed("both", old, true)}, beads.ListQuery{TierMode: beads.TierBoth}, []string{"both"}, 6},
		{"nothing due", plain[2:], beads.ListQuery{TierMode: beads.TierBoth}, nil, 3},
		{"recent wisp copy", append(slices.Clone(plain), closed("both", old, false), closed("both", recent, true)), beads.ListQuery{TierMode: beads.TierBoth}, []string{"due", "due-issue"}, 6},
		{"recent wisp copy, issues tier", append(slices.Clone(plain), closed("both", old, false), closed("both", recent, true)), beads.ListQuery{}, []string{"due-issue"}, 4},
		{"recent wisp copy, wisps tier", []beads.Bead{closed("both", old, true), closed("both", recent, true)}, beads.ListQuery{TierMode: beads.TierWisps}, nil, 6},
		{"recent wisp copy, limit", append(slices.Clone(plain), closed("both", old, false), closed("both", recent, true)), beads.ListQuery{TierMode: beads.TierBoth, Limit: 1, Sort: beads.SortCreatedAsc}, []string{"due"}, 6},
		{"old wisp copy", append(slices.Clone(plain), closed("both", recent, false), closed("both", old, true)), beads.ListQuery{TierMode: beads.TierBoth}, []string{"both", "due", "due-issue"}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := beadstest.NewBDStandIn(tc.rows)
			query := tc.query
			query.Status, query.UpdatedBefore = "closed", bound
			got, err := beads.NewBdStore(t.TempDir(), bd.Run).List(query)
			if err != nil {
				t.Fatal(err)
			}
			ids := beadIDs(got)
			slices.Sort(ids)
			if !slices.Equal(ids, tc.want) {
				t.Errorf("got %v, want %v", ids, tc.want)
			}
			if got := len(bd.Calls()); got > tc.calls {
				t.Errorf("%d bd commands, want at most %d", got, tc.calls)
			}
		})
	}
}

// Only a caller that accepts bd's own cut hands bd its exclusions. Every other
// read keeps them Go-side, behind bd's merge of the two planes.
func TestBdStoreExcludeLabelsStayGoSideForOtherReads(t *testing.T) {
	rows := []beads.Bead{{ID: "a", Status: "closed", Labels: []string{"keep", "x:1"}}, {ID: "b", Status: "closed", Labels: []string{"keep"}}}
	for _, query := range []beads.ListQuery{
		{TierMode: beads.TierIssues, Limit: 1},
		{TierMode: beads.TierBoth, Limit: 1},
		{TierMode: beads.TierBoth, BDListOnly: true, Limit: 1},
	} {
		query.Status, query.Label, query.ExcludeLabels = "closed", "keep", []string{"x:1"}
		bd := beadstest.NewBDStandIn(rows)
		got, err := beads.NewBdStore(t.TempDir(), bd.Run).List(query)
		if err != nil {
			t.Fatal(err)
		}
		if ids := beadIDs(got); !slices.Equal(ids, []string{"b"}) {
			t.Errorf("%+v: got %v, want [b]", query, ids)
		}
		args := bd.Calls()[0].Args
		if limit := argAfter(args, "--limit"); limit != "0" || slices.Contains(args, "--exclude-label=x:1") {
			t.Errorf("bd was asked %v, want no exclusion and no limit", args)
		}
	}
}

// bd leaves an excluded type out of both of its planes, so its rows are never sent.
// A type bd cannot be told is dropped from what it sent.
func TestBdStoreTellsBdWhichTypesToLeaveOut(t *testing.T) {
	rows := []beads.Bead{
		{ID: "a-first", Status: "closed", Type: "task"},
		{ID: "work", Status: "open", Type: "task"},
		{ID: "wisp", Status: "open", Type: "chore", Ephemeral: true},
		{ID: "mail", Status: "open", Type: "message", Ephemeral: true},
		{ID: "note", Status: "open", Type: "message"},
		{ID: "a-odd", Status: "open", Type: "a,b"},
		{ID: "a-wisp", Status: "open", Type: "a,b", Ephemeral: true},
	}
	for _, tc := range []struct {
		exclude, want []string
		sent          int
	}{
		{[]string{"message"}, []string{"a-odd", "a-wisp", "wisp", "work"}, 6}, // a wisp comes from both questions
		{[]string{"a,b"}, []string{"mail", "note", "wisp", "work"}, 9},
		{[]string{"message", "chore"}, []string{"a-odd", "a-wisp", "work"}, 4},
	} {
		bd := beadstest.NewBDStandIn(rows)
		got, err := beads.NewBdStore(t.TempDir(), bd.Run).List(beads.ListQuery{AllowScan: true, TierMode: beads.TierBoth, ExcludeTypes: tc.exclude})
		if err != nil {
			t.Fatal(err)
		}
		if ids := slices.Sorted(slices.Values(beadIDs(got))); !slices.Equal(ids, tc.want) {
			t.Errorf("without %v: got %v, want %v", tc.exclude, ids, tc.want)
		}
		if sent := bd.RowsSent(); sent != tc.sent {
			t.Errorf("without %v: bd sent %d rows, want %d", tc.exclude, sent, tc.sent)
		}
		// bd may cut only an answer that is already without them.
		for _, query := range []beads.ListQuery{{TierMode: beads.TierBoth, BDListOnly: true}, {TierMode: beads.TierWisps}} {
			query.Status, query.ExcludeTypes, query.Limit = "open", tc.exclude, 1
			first, err := beads.NewBdStore(t.TempDir(), bd.Run).List(query)
			if err != nil || len(first) != 1 {
				t.Errorf("without %v, %+v: one row = %v, %v", tc.exclude, query, beadIDs(first), err)
			}
		}
		// The question for wisps has to hold by itself: the list beside it can fail.
		if slices.Contains(tc.exclude, "chore") {
			continue // which leaves no wisp bd can name
		}
		alone, err := beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
			if args[0] == "list" {
				return nil, errors.New("exit status 1: Error: unexpected end of data")
			}
			return bd.Run(dir, name, args...)
		}).List(beads.ListQuery{Status: "open", ExcludeTypes: tc.exclude, Limit: 1, TierMode: beads.TierWisps})
		if !beads.IsPartialResult(err) || len(alone) != 1 {
			t.Errorf("without %v, wisps alone: %v, %v; want one row of a partial result", tc.exclude, beadIDs(alone), err)
		}
	}
}

// Without the list of IDs in both planes no row is proven to be the only copy.
func TestBdStoreUpdatedBeforeAsksWithoutTheDateWhenTheProofFails(t *testing.T) {
	bound := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	bd := beadstest.NewBDStandIn([]beads.Bead{
		{ID: "due", Status: "closed", CreatedAt: bound.Add(-time.Hour), UpdatedAt: bound.Add(-time.Hour)},
		{ID: "both", Status: "closed", CreatedAt: bound.Add(-time.Hour), UpdatedAt: bound.Add(-time.Hour)},
		{ID: "both", Status: "closed", CreatedAt: bound.Add(-time.Hour), UpdatedAt: bound.Add(time.Hour), Ephemeral: true},
	})
	for _, refusal := range []string{"'bd sql' is not yet supported in embedded mode", "query error: table not found: wisps"} {
		store := beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
			if args[0] == "sql" {
				return nil, errors.New("exit status 1: Error: " + refusal)
			}
			return bd.Run(dir, name, args...)
		})
		got, err := store.List(beads.ListQuery{Status: "closed", UpdatedBefore: bound, TierMode: beads.TierBoth})
		if err != nil || !slices.Equal(beadIDs(got), []string{"due"}) {
			t.Errorf("%s: got %v and error %v, want [due]", refusal, beadIDs(got), err)
		}
	}
}

// The undated question may meet a row it cannot decode. With no usable row left
// that is a failed read and not a partial one.
func TestBdStoreUpdatedBeforeFailsWhenTheUndatedAnswerKeepsNoRow(t *testing.T) {
	bound := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const (
		old    = `{"id":"both","title":"t","status":"closed","issue_type":"task","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}`
		recent = `{"id":"both","title":"t","status":"closed","issue_type":"task","created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-24T00:00:00Z"}`
	)
	store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		switch {
		case slices.Contains(args, "--updated-before"):
			return []byte("[" + old + "]"), nil
		case args[0] == "sql":
			return []byte(`[{"id":"both"}]`), nil
		}
		return []byte("[" + recent + `,{"id":"broken","title":7}]`), nil
	})
	got, err := store.List(beads.ListQuery{Status: "closed", UpdatedBefore: bound, TierMode: beads.TierBoth, BDListOnly: true})
	if err == nil || beads.IsPartialResult(err) || len(got) != 0 {
		t.Fatalf("got %v and error %v, want no row and a plain error", beadIDs(got), err)
	}
}

func TestBdStoreListsTheIDsInBothPlanes(t *testing.T) {
	rows := []beads.Bead{
		{ID: "issue", Status: "open"},
		{ID: "both", Status: "closed"},
		{ID: "both", Status: "closed", Ephemeral: true},
		{ID: "wisp", Status: "closed", Ephemeral: true},
	}
	query := beads.ListQuery{BDBothPlanes: true, TierMode: beads.TierBoth}
	got, err := beads.NewBdStore(t.TempDir(), beadstest.NewBDStandIn(rows).Run).List(query)
	if err != nil || !slices.Equal(beadIDs(got), []string{"both"}) {
		t.Fatalf("got %v and error %v, want [both]", beadIDs(got), err)
	}
	for _, out := range []string{"", "null", `{"status":"OK"}`, `[{"ID2":"x"}]`} {
		store := beads.NewBdStore(t.TempDir(), func(_, _ string, _ ...string) ([]byte, error) { return []byte(out), nil })
		if got, err := store.List(query); err == nil {
			t.Errorf("answer %q read as %v, want an error: it is no list of IDs", out, beadIDs(got))
		}
	}
	if got, err := beads.NewMemStore().List(query); err == nil {
		t.Errorf("a store without planes answered %v, want a refusal", beadIDs(got))
	}
}

// bothPlanesStore answers a BDBothPlanes query as BdStore does.
type bothPlanesStore struct {
	beads.Store
	both *[]beads.Bead
}

func (s bothPlanesStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.BDBothPlanes {
		return *s.both, nil
	}
	return s.Store.List(q)
}

func TestCachingStoreDoesNotCacheRowsOfBothPlanes(t *testing.T) {
	var both []beads.Bead
	backing := bothPlanesStore{Store: beads.NewMemStore(), both: &both}
	want, err := backing.Create(beads.Bead{Title: "a bead", Type: "task"})
	if err != nil {
		t.Fatal(err)
	}
	both = []beads.Bead{{ID: want.ID}}
	cache := beads.NewCachingStoreForTest(backing, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := cache.List(beads.ListQuery{BDBothPlanes: true, Live: true, TierMode: beads.TierBoth})
	if err != nil || len(rows) != 1 {
		t.Fatalf("got %d rows and error %v, want the one ID", len(rows), err)
	}
	got, err := cache.Get(want.ID)
	if err != nil || got.Title != want.Title {
		t.Fatalf("the cache serves %+v (error %v), want %+v", got, err, want)
	}
}
