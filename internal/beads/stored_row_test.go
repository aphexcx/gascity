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

// ReadStoredRow answers with the status, the pin and the date a bd or native Dolt
// store has for a bead, also behind a cache or a wrapper that names its store. A
// store that has Gas City's own statuses answers with the one it gave.
func TestReadStoredRowAnswersWithWhatTheStoreHolds(t *testing.T) {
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
		bd := NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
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
			row, err := ReadStoredRow(store.Store, "gc-1")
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
	if row, err := ReadStoredRow(put, "gc-1"); err != nil || row.StoredStatus != "deferred" {
		t.Errorf("read the status %q (%v) of a bead that carries a deferral, want deferred", row.StoredStatus, err)
	}
}

// A bead that cannot be read is an error, never an open bead without a pin.
func TestReadStoredRowReportsAFailedRead(t *testing.T) {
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
		if row, err := ReadStoredRow(tc.store, "gc-1"); !errors.Is(err, tc.want) || row.StoredStatus != "" {
			t.Errorf("%s: read %+v, %v; want nothing and %v", name, row, err, tc.want)
		}
	}
}

// UpdateStoredRow writes only to a bead that is still as it was read. It guards by
// the revision where there is one, and else, on bd, by the status and assignee.
func TestUpdateStoredRowGuardsItsWrite(t *testing.T) {
	status, other := "open", "somebody else"
	for _, revision := range []string{"7", "0", ""} {
		var row map[string]any
		var writes []string
		bd := NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
			switch {
			case slices.Contains(args, "--help"):
				return []byte("--if-revision"), nil
			case args[0] == "update":
				writes = append(writes, strings.Join(args, " "))
				return nil, nil
			}
			return json.Marshal([]map[string]any{row})
		})
		row = map[string]any{"id": "gc-1", "status": "deferred", "revision": revision}
		if revision == "" {
			delete(row, "revision") // as bd query answers for an ephemeral bead
		}
		read, err := ReadStoredRow(bd, "gc-1")
		if err != nil {
			t.Fatalf("revision %q: %v", revision, err)
		}
		written, err := UpdateStoredRow(bd, read, UpdateOpts{Status: &status})
		want := "update --json gc-1 --status open --if-status deferred --if-assignee "
		if revision == "7" {
			want = "update --json gc-1 --status open --if-revision 7"
		}
		if !written || err != nil || !slices.Equal(writes, []string{want}) {
			t.Errorf("revision %q: wrote %q (%t, %v), want %q", revision, writes, written, err, want)
		}
	}

	store := NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: "open", Revision: 7}}, nil)
	for _, guarded := range []bool{true, false} {
		store.DisableConditionalWrites = !guarded
		read, err := ReadStoredRow(store, "gc-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Update("gc-1", UpdateOpts{Assignee: &other}); err != nil {
			t.Fatal(err)
		}
		mine := "me"
		written, err := UpdateStoredRow(store, read, UpdateOpts{Assignee: &mine})
		if err != nil || written != !guarded {
			t.Errorf("guarded %t: the write over a bead that has changed answered %t, %v", guarded, written, err)
		}
	}

	down := errors.New("ledger unavailable")
	failing := NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return nil, down })
	if written, err := UpdateStoredRow(failing, StoredRow{Bead: Bead{ID: "gc-1", Status: "open"}, StoredStatus: "open"}, UpdateOpts{Status: &status}); written || !errors.Is(err, down) {
		t.Errorf("a store that is down answered %t, %v, want its error", written, err)
	}
}
