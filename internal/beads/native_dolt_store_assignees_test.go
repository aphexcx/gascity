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

func TestNativeDoltStoreListAssigneesPushesIntoBackingSearch(t *testing.T) {
	t1 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 1, 10, 1, 0, 0, time.UTC)
	t3 := time.Date(2026, 7, 1, 10, 2, 0, 0, time.UTC)
	t4 := time.Date(2026, 7, 1, 10, 3, 0, 0, time.UTC)

	corpus := []*beadslib.Issue{
		{ID: "msg-a", Title: "for a", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-a", Priority: 2, CreatedAt: t1, Ephemeral: true},
		{ID: "msg-b", Title: "for b", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-b", Priority: 2, CreatedAt: t2, Ephemeral: true},
		{ID: "msg-other", Title: "for other", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "other-recipient", Priority: 2, CreatedAt: t3, Ephemeral: true},
		{ID: "msg-closed", Title: "closed for a", Status: beadslib.StatusClosed, IssueType: beadslib.IssueType("message"), Assignee: "route-a", Priority: 2, CreatedAt: t4, Ephemeral: true},
	}

	var askedAssignees []string
	var loadedOther []string
	storage := &nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			if filter.Assignee == nil {
				askedAssignees = append(askedAssignees, "<nil>")
			} else {
				askedAssignees = append(askedAssignees, *filter.Assignee)
			}
			matched := filterNativeIssuesForTest(corpus, filter)
			for _, iss := range matched {
				if iss.Assignee == "other-recipient" {
					loadedOther = append(loadedOther, iss.ID)
				}
			}
			return matched, nil
		},
	}
	store := newNativeDoltStoreForTest(storage)

	t.Run("single assignee", func(t *testing.T) {
		askedAssignees = nil
		loadedOther = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Assignees: []string{"route-a"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		assertBeadIDsForTest(t, got, "msg-a")
		if !slices.Equal(askedAssignees, []string{"route-a"}) {
			t.Fatalf("backing SearchIssues assignees = %v, want [route-a]", askedAssignees)
		}
		if len(loadedOther) > 0 {
			t.Fatalf("backing SearchIssues loaded unrelated recipient rows: %v", loadedOther)
		}
	})

	t.Run("multiple assignees deduplicated", func(t *testing.T) {
		askedAssignees = nil
		loadedOther = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Sort:      SortCreatedAsc,
			Assignees: []string{"route-a", "route-b", "route-a"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		assertBeadIDsForTest(t, got, "msg-a", "msg-b")
		if !slices.Equal(askedAssignees, []string{"route-a", "route-b"}) {
			t.Fatalf("backing SearchIssues assignees = %v, want [route-a route-b]", askedAssignees)
		}
		if len(loadedOther) > 0 {
			t.Fatalf("backing SearchIssues loaded unrelated recipient rows: %v", loadedOther)
		}
	})

	t.Run("no matching mail still filters at store", func(t *testing.T) {
		askedAssignees = nil
		loadedOther = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Assignees: []string{"nobody-a", "nobody-b"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("List = %+v, want empty", got)
		}
		if !slices.Equal(askedAssignees, []string{"nobody-a", "nobody-b"}) {
			t.Fatalf("backing SearchIssues assignees = %v, want [nobody-a nobody-b]", askedAssignees)
		}
		if len(loadedOther) > 0 {
			t.Fatalf("backing SearchIssues loaded unrelated recipient rows: %v", loadedOther)
		}
	})

	t.Run("empty string in Assignees preserves unassigned match", func(t *testing.T) {
		unassignedCorpus := append(append([]*beadslib.Issue(nil), corpus...), &beadslib.Issue{
			ID: "msg-unassigned", Title: "unassigned", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "", Priority: 2, CreatedAt: t4, Ephemeral: true,
		})
		unassignedStore := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				return filterNativeIssuesForTest(unassignedCorpus, filter), nil
			},
		})
		got, err := unassignedStore.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Sort:      SortCreatedAsc,
			Assignees: []string{"route-a", ""},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		assertBeadIDsForTest(t, got, "msg-a", "msg-unassigned")
	})
}

func TestNativeDoltStoreListAssigneesDedupesConcurrentReassignment(t *testing.T) {
	ts := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	storage := &nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			if filter.Assignee == nil {
				t.Fatal("expected per-assignee filter, got nil Assignee")
			}
			// Simulate a bead moving from route-a to route-b between legs.
			return []*beadslib.Issue{{
				ID:        "msg-moved",
				Title:     "moved",
				Status:    beadslib.StatusOpen,
				IssueType: beadslib.IssueType("message"),
				Assignee:  *filter.Assignee,
				Priority:  2,
				CreatedAt: ts,
				Metadata:  json.RawMessage(`{"mail.read":"false"}`),
				Ephemeral: true,
			}}, nil
		},
	}
	store := newNativeDoltStoreForTest(storage)

	got, err := store.List(ListQuery{
		Type:      "message",
		Status:    "open",
		TierMode:  TierBoth,
		Assignees: []string{"route-a", "route-b"},
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	assertBeadIDsForTest(t, got, "msg-moved")
}

func TestNativeDoltStoreListAssigneesPreservesDecodeErrorReporting(t *testing.T) {
	ts := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	storage := &nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			if filter.Assignee == nil {
				t.Fatal("expected per-assignee filter, got nil Assignee")
			}
			switch *filter.Assignee {
			case "route-a":
				return []*beadslib.Issue{{
					ID: "msg-good", Title: "good", Status: beadslib.StatusOpen,
					IssueType: beadslib.IssueType("message"), Assignee: "route-a",
					Priority: 2, CreatedAt: ts, Ephemeral: true,
				}}, nil
			case "route-b":
				return []*beadslib.Issue{{
					ID: "msg-corrupt", Title: "bad", Status: beadslib.StatusOpen,
					IssueType: beadslib.IssueType("message"), Assignee: "route-b",
					Priority: 2, CreatedAt: ts, Metadata: json.RawMessage(`{bad`), Ephemeral: true,
				}}, nil
			default:
				return nil, nil
			}
		},
	}
	store := newNativeDoltStoreForTest(storage)

	got, err := store.List(ListQuery{
		Type:      "message",
		Status:    "open",
		TierMode:  TierBoth,
		Sort:      SortCreatedDescIDAsc,
		Assignees: []string{"route-a", "route-b"},
	})
	if !IsPartialResult(err) {
		t.Fatalf("err = %v, want PartialResultError", err)
	}
	var rowErr *RowDecodeError
	if !errors.As(err, &rowErr) || rowErr.ID != "msg-corrupt" {
		t.Fatalf("err = %v, want RowDecodeError for msg-corrupt", err)
	}
	assertBeadIDsForTest(t, got, "msg-good")
}

func TestSQLiteStoreListAssigneesPushesSQLInClause(t *testing.T) {
	sqlText, args := sqliteListSQL(ListQuery{
		Type:      "message",
		Status:    "open",
		TierMode:  TierBoth,
		Assignees: []string{"route-a", "route-b"},
	}, "b.bead_json")
	if !strings.Contains(sqlText, "b.assignee IN (?,?)") {
		t.Fatalf("sqliteListSQL = %q, want b.assignee IN (?,?)", sqlText)
	}
	if len(args) < 2 || args[len(args)-2] != "route-a" || args[len(args)-1] != "route-b" {
		t.Fatalf("sqliteListSQL args = %v, want route-a and route-b", args)
	}

	store, err := OpenSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSQLiteStore: %v", err)
	}
	defer func() {
		if closer, ok := store.(interface{ CloseStore() error }); ok {
			_ = closer.CloseStore()
		}
	}()
	for _, b := range []Bead{
		{ID: "msg-a", Title: "a", Type: "message", Status: "open", Assignee: "route-a", Ephemeral: true, CreatedAt: time.Unix(1, 0).UTC()},
		{ID: "msg-b", Title: "b", Type: "message", Status: "open", Assignee: "route-b", Ephemeral: true, CreatedAt: time.Unix(2, 0).UTC()},
		{ID: "msg-c", Title: "c", Type: "message", Status: "open", Assignee: "other", Ephemeral: true, CreatedAt: time.Unix(3, 0).UTC()},
	} {
		if _, err := store.Create(b); err != nil {
			t.Fatalf("Create(%s): %v", b.ID, err)
		}
	}
	got, err := store.List(ListQuery{
		Type:      "message",
		Status:    "open",
		TierMode:  TierBoth,
		Sort:      SortCreatedAsc,
		Assignees: []string{"route-a", "route-b"},
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	assertBeadIDsForTest(t, got, "msg-a", "msg-b")
}
