package beads

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// RawStatus answers with the status a bd or native Dolt store itself holds, which
// their reads turn into "open", also behind a cache or a wrapper that names its
// store. A store that keeps Gas City's own statuses answers with the one it gave.
func TestRawStatusAnswersWithTheStoresOwnStatus(t *testing.T) {
	expired := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, status := range []string{"open", "blocked", "deferred", "review", "in_progress", "closed"} {
		bd := NewBdStore("/city", func(_, _ string, args ...string) ([]byte, error) {
			if args[0] != "show" {
				t.Errorf("unexpected bd command: %v", args)
			}
			return json.Marshal([]map[string]any{{"id": "gc-1", "title": "work", "status": status, "defer_until": expired}})
		})
		issue := &beadslib.Issue{ID: "gc-1", Title: "work", Status: beadslib.Status(status), IssueType: beadslib.TypeTask, DeferUntil: &expired}
		native := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			getIssue: func(context.Context, string) (*beadslib.Issue, error) { return issue, nil },
			searchIssues: func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				return []*beadslib.Issue{issue}, nil
			},
		})
		for name, store := range map[string]Store{
			"bd":                           bd,
			"bd behind a cache":            NewCachingStoreForTest(bd, nil),
			"bd behind a wrapper":          WorkStore{Store: bd},
			"native":                       native,
			"native behind a cache":        NewCachingStoreForTest(native, nil),
			"native, wrapped and cached":   NewCachingStoreForTest(WorkStore{Store: native}, nil),
			"memory":                       NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: status}}, nil),
			"memory behind a cache":        NewCachingStoreForTest(NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: status}}, nil), nil),
			"cached memory behind wrapper": WorkStore{Store: NewCachingStoreForTest(NewMemStoreFrom(1, []Bead{{ID: "gc-1", Status: status}}, nil), nil)},
		} {
			t.Run(status+"/"+name, func(t *testing.T) {
				b, err := store.Get("gc-1")
				if err != nil {
					t.Fatal(err)
				}
				if got, err := RawStatus(store, b); err != nil || got != status {
					t.Errorf("RawStatus of a bead read as %q = %q, %v; want %q", b.Status, got, err, status)
				}
			})
		}
	}
	if got, err := RawStatus(NewMemStore(), Bead{ID: "gc-1", Status: "open", IndefinitelyDeferred: true}); err != nil || got != "deferred" {
		t.Errorf("RawStatus of a bead that carries a deferral = %q, %v; want deferred", got, err)
	}
}

// A status that cannot be read is an error, never the folded one.
func TestRawStatusReportsAFailedRead(t *testing.T) {
	down := errors.New("ledger unavailable")
	read := Bead{ID: "gc-1", Status: "open"}
	for name, tc := range map[string]struct {
		store Store
		want  error
	}{
		"bd": {NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return nil, down }), down},
		"native": {newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			getIssue: func(context.Context, string) (*beadslib.Issue, error) { return nil, down },
		}), down},
		"native, no such bead": {newNativeDoltStoreForTest(&nativeDoltStorageSpy{}), ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := RawStatus(tc.store, read); !errors.Is(err, tc.want) || got != "" {
				t.Errorf("RawStatus = %q, %v; want no status and %v", got, err, tc.want)
			}
		})
	}
}
