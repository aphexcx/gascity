package beads

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// guardRefused is how bd ends when --if-status or --if-assignee does not hold.
type guardRefused struct{}

func (guardRefused) Error() string { return "exit status 13" }
func (guardRefused) ExitCode() int { return bdCASPreconditionExitCode }

// storedRowOf returns the row that UpdateAsStored shows of the bead gc-1.
func storedRowOf(store Store) (StoredRow, error) {
	var shown StoredRow
	err := UpdateAsStored(store, "gc-1", func(row StoredRow) UpdateOpts {
		shown = row
		return UpdateOpts{}
	})
	return shown, err
}

// UpdateAsStored shows the status, the pin and the date a bd or native Dolt store has
// for a bead, also behind a cache or a wrapper that names its store. Of a store that
// has Gas City's own statuses it shows the one that store gave.
func TestUpdateAsStoredShowsWhatTheStoreHolds(t *testing.T) {
	date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		status     string
		pinned     bool
		deferUntil *time.Time
	}{
		{"open", false, nil},
		{"open", true, nil},
		{"open", false, &date},
		{"in_progress", false, nil},
		{"closed", false, nil},
		{"blocked", false, nil},
		{"hooked", false, nil},
		{"pinned", true, nil},
		{"deferred", false, nil},
		{"deferred", false, &date},
		{"in-review", false, nil},
	} {
		bd := NewBdStore("/city", func(string, string, ...string) ([]byte, error) {
			return json.Marshal([]map[string]any{{
				"id": "gc-1", "title": "work", "status": tc.status, "assignee": "somebody",
				"pinned": tc.pinned, "defer_until": tc.deferUntil, "revision": "7",
			}})
		})
		issue := &beadslib.Issue{
			ID: "gc-1", Title: "work", Status: beadslib.Status(tc.status), IssueType: beadslib.TypeTask, Assignee: "somebody",
			Pinned: tc.pinned, DeferUntil: tc.deferUntil, RowVersion: 7,
		}
		native := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			getIssue: func(context.Context, string) (*beadslib.Issue, error) { return issue, nil },
		})
		memory := NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: tc.status, Assignee: "somebody", Revision: 7}}, nil)
		for _, store := range []struct {
			name string
			Store
			ofBd bool
		}{
			{"bd", bd, true},
			{"bd behind a cache", NewCachingStoreForTest(bd, nil), true},
			{"bd behind a wrapper", WorkStore{Store: bd}, true},
			{"native", native, true},
			{"native behind a wrapper and a cache", NewCachingStoreForTest(WorkStore{Store: native}, nil), true},
			{"memory", memory, false},
			{"memory behind a cache", NewCachingStoreForTest(memory, nil), false},
		} {
			row, err := storedRowOf(store.Store)
			if err != nil {
				t.Errorf("%s, %+v: %v", store.name, tc, err)
				continue
			}
			pinned, wakes := tc.pinned && store.ofBd, tc.deferUntil != nil && store.ofBd
			if row.ID != "gc-1" || row.Assignee != "somebody" || row.Revision != 7 {
				t.Errorf("%s: read %+v, want gc-1 of somebody at revision 7", store.name, row.Bead)
			}
			if row.StoredStatus != tc.status || row.Pinned != pinned || row.Wakes != wakes {
				t.Errorf("%s: read the status %q, pinned %t, wakes %t, want %q, %t, %t", store.name, row.StoredStatus, row.Pinned, row.Wakes, tc.status, pinned, wakes)
			}
		}
	}
	put := NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: "open", IndefinitelyDeferred: true}}, nil)
	if row, err := storedRowOf(put); err != nil || row.StoredStatus != "deferred" {
		t.Errorf("read the status %q (%v) of a bead that carries a deferral, want deferred", row.StoredStatus, err)
	}
}

// A bead that cannot be read is an error, never an open bead without a pin.
func TestUpdateAsStoredReportsAFailedRead(t *testing.T) {
	down := errors.New("ledger unavailable")
	for name, tc := range map[string]struct {
		store Store
		want  error
	}{
		"bd": {NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return nil, down }), down},
		"native": {newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			getIssue: func(context.Context, string) (*beadslib.Issue, error) { return nil, down },
		}), down},
		"native, no such bead": {newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			getIssue: func(context.Context, string) (*beadslib.Issue, error) { return nil, nil },
		}), ErrNotFound},
		"memory, no such bead": {NewMemStore(), ErrNotFound},
	} {
		if row, err := storedRowOf(tc.store); !errors.Is(err, tc.want) || row.StoredStatus != "" {
			t.Errorf("%s: read %+v, %v; want nothing and %v", name, row, err, tc.want)
		}
	}
}

// UpdateAsStored writes on bd with the revision as its guard, or where bd names none
// with the status and the assignee, in bd's own words. When bd refuses the guard, or
// fails in passing, the bead is looked at again.
func TestUpdateAsStoredGuardsItsWriteOnBd(t *testing.T) {
	open := "open"
	passing := errors.New("this transaction conflicts with a committed transaction")
	lost, down := errors.New("i/o timeout"), errors.New("permission denied")
	for _, tc := range []struct {
		name     string
		revision string   // empty where bd names none, as bd query does of an ephemeral bead
		answers  []error  // of bd to the writes, in order
		looks    int      // at the bead
		writes   []string // the guard of each
		want     error
	}{
		{"revision", "7", []error{nil}, 1, []string{"--if-revision 7"}, nil},
		{"legacy revision", "0", []error{nil}, 1, []string{"--if-status hooked --if-assignee somebody"}, nil},
		{"no revision", "", []error{nil}, 1, []string{"--if-status hooked --if-assignee somebody"}, nil},
		{"no revision, bead has changed", "", []error{guardRefused{}, nil}, 2, []string{"--if-status hooked --if-assignee somebody", "--if-status blocked --if-assignee somebody"}, nil},
		{"no revision, fails in passing", "", []error{passing, nil}, 2, []string{"--if-status hooked --if-assignee somebody", "--if-status blocked --if-assignee somebody"}, nil},
		{"revision, no answer", "7", []error{lost, nil}, 2, []string{"--if-revision 7", "--if-revision 7"}, nil},
		{"fails for good", "", []error{down}, 1, []string{"--if-status hooked --if-assignee somebody"}, down},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disableConditionalWriteSleep(t)
			looks := 0
			var writes []string
			bd := NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
				if slices.Contains(args, "--help") {
					return []byte("--if-revision"), nil
				}
				if args[0] == "update" {
					guard, ok := strings.CutPrefix(strings.Join(args, " "), "update --json gc-1 --status open ")
					if !ok {
						t.Errorf("bd was asked to %v", args)
					}
					writes = append(writes, guard)
					return nil, tc.answers[len(writes)-1]
				}
				looks++
				row := map[string]any{"id": "gc-1", "status": []string{"hooked", "blocked"}[min(looks, 2)-1], "assignee": "somebody"}
				if tc.revision != "" {
					row["revision"] = tc.revision
				}
				return json.Marshal([]map[string]any{row})
			})
			err := UpdateAsStored(bd, "gc-1", func(StoredRow) UpdateOpts { return UpdateOpts{Status: &open} })
			if !errors.Is(err, tc.want) || looks != tc.looks || !slices.Equal(writes, tc.writes) {
				t.Errorf("%d looks, writes %q, %v; want %d, %q, %v", looks, writes, err, tc.looks, tc.writes, tc.want)
			}
		})
	}
}

// A bead that somebody changes after each look is not written to in the end.
func TestUpdateAsStoredGivesUpOnABeadThatKeepsChanging(t *testing.T) {
	disableConditionalWriteSleep(t)
	sqlite, err := OpenSQLiteStore(t.TempDir(), WithSQLiteStoreIDPrefix("gc"))
	if err != nil {
		t.Fatalf("opening the SQLite store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.(*SQLiteStore).CloseStore() })
	for name, store := range map[string]Store{"memory": NewMemStore(), "sqlite": sqlite} {
		b, err := store.Create(Bead{Title: "work"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, times := range []int{1, 3} { // from the bead's first revision on
			looks := 0
			mine, theirs := "me", "somebody else"
			err := UpdateAsStored(store, b.ID, func(StoredRow) UpdateOpts {
				if looks++; looks <= times {
					if err := store.Update(b.ID, UpdateOpts{Assignee: &theirs}); err != nil {
						t.Errorf("%s: changing the bead: %v", name, err)
					}
				}
				return UpdateOpts{Assignee: &mine}
			})
			after, getErr := store.Get(b.ID)
			if getErr != nil {
				t.Fatalf("%s: %v", name, getErr)
			}
			wantLooks, wantErr, want := times+1, false, mine
			if times == 3 {
				wantLooks, wantErr, want = 3, true, theirs
			}
			if looks != wantLooks || (err != nil) != wantErr || after.Assignee != want {
				t.Errorf("%s, changed %d times: %d looks, assignee %q, %v; want %d looks, %q, an error: %t", name, times, looks, after.Assignee, err, wantLooks, want, wantErr)
			}
		}
	}
}

// An update that no store can guard is refused, also where another field could be.
func TestUpdateAsStoredRefusesWhatCannotBeGuarded(t *testing.T) {
	store := NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: "open"}}, nil)
	status, parent := "closed", "gc-0"
	for _, opts := range []UpdateOpts{{Status: &status, ParentID: &parent}, {Status: &status, Labels: []string{"new"}}} {
		if err := UpdateAsStored(store, "gc-1", func(StoredRow) UpdateOpts { return opts }); err == nil {
			t.Errorf("the update %+v was accepted", opts)
		}
		if b, err := store.Get("gc-1"); err != nil || b.Status != "open" {
			t.Errorf("after the refused update %+v the bead is %+v (%v)", opts, b, err)
		}
	}
}
