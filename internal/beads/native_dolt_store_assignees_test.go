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
			if !filter.SkipWisps {
				if filter.Assignee == nil {
					askedAssignees = append(askedAssignees, "<nil>")
				} else {
					askedAssignees = append(askedAssignees, *filter.Assignee)
				}
			} else if filter.Assignee == nil {
				t.Errorf("durable SkipWisps probe had nil Assignee")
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
			if filter.SkipWisps {
				return nil, nil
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
			if filter.SkipWisps {
				return nil, nil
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

func TestNativeDoltStoreListAssigneesRestoresNativeOrderBeforeLimit(t *testing.T) {
	t0 := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	t.Run("reversed assignee order prefers newer equal-priority molecule", func(t *testing.T) {
		corpus := []*beadslib.Issue{
			{ID: "mol-old", Title: "older molecule", Status: beadslib.StatusInProgress, IssueType: beadslib.IssueType("molecule"), Assignee: "session-alias", Priority: 2, CreatedAt: t1, Ephemeral: true},
			{ID: "mol-new", Title: "newer molecule", Status: beadslib.StatusInProgress, IssueType: beadslib.IssueType("molecule"), Assignee: "session-id", Priority: 2, CreatedAt: t2, Ephemeral: true},
		}
		store := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				if filter.SkipWisps {
					return nil, nil
				}
				return filterNativeIssuesForTest(corpus, filter), nil
			},
		})

		for _, assignees := range [][]string{
			{"session-alias", "session-id"},
			{"session-id", "session-alias"},
		} {
			gotAll, err := store.List(ListQuery{
				Status:    "in_progress",
				Type:      "molecule",
				TierMode:  TierBoth,
				Assignees: assignees,
				Limit:     5,
			})
			if err != nil {
				t.Fatalf("List(%v, limit=5): %v", assignees, err)
			}
			assertBeadIDsForTest(t, gotAll, "mol-new", "mol-old")

			gotOne, err := store.List(ListQuery{
				Status:    "in_progress",
				Type:      "molecule",
				TierMode:  TierBoth,
				Assignees: assignees,
				Limit:     1,
			})
			if err != nil {
				t.Fatalf("List(%v, limit=1): %v", assignees, err)
			}
			assertBeadIDsForTest(t, gotOne, "mol-new")
		}
	})

	t.Run("priority asc created desc id asc applied before limit", func(t *testing.T) {
		corpus := []*beadslib.Issue{
			{ID: "id-p3-newest", Title: "p3", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-b", Priority: 3, CreatedAt: t3, Ephemeral: true},
			{ID: "id-p2-old", Title: "p2 old", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-b", Priority: 2, CreatedAt: t1, Ephemeral: true},
			{ID: "id-p2-tie-b", Title: "p2 tie b", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-b", Priority: 2, CreatedAt: t2, Ephemeral: true},
			{ID: "id-p2-tie-a", Title: "p2 tie a", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-a", Priority: 2, CreatedAt: t2, Ephemeral: true},
			{ID: "id-p1-oldest", Title: "p1", Status: beadslib.StatusOpen, IssueType: beadslib.IssueType("message"), Assignee: "route-a", Priority: 1, CreatedAt: t0, Ephemeral: true},
		}
		store := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
			searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				if filter.SkipWisps {
					return nil, nil
				}
				return filterNativeIssuesForTest(corpus, filter), nil
			},
		})

		for _, assignees := range [][]string{
			{"route-b", "route-a"},
			{"route-a", "route-b"},
		} {
			gotAll, err := store.List(ListQuery{
				Type:      "message",
				Status:    "open",
				TierMode:  TierBoth,
				Assignees: assignees,
			})
			if err != nil {
				t.Fatalf("List(%v): %v", assignees, err)
			}
			assertBeadIDsForTest(t, gotAll, "id-p1-oldest", "id-p2-tie-a", "id-p2-tie-b", "id-p2-old", "id-p3-newest")

			gotTop3, err := store.List(ListQuery{
				Type:      "message",
				Status:    "open",
				TierMode:  TierBoth,
				Assignees: assignees,
				Limit:     3,
			})
			if err != nil {
				t.Fatalf("List(%v, limit=3): %v", assignees, err)
			}
			assertBeadIDsForTest(t, gotTop3, "id-p1-oldest", "id-p2-tie-a", "id-p2-tie-b")
		}
	})
}

func TestNativeDoltStoreListAssigneesResolvesCanonicalWispBeforeFilter(t *testing.T) {
	t1 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 1, 10, 1, 0, 0, time.UTC)

	durableTable := []*beadslib.Issue{
		{
			ID: "msg-dup", Title: "Notice", Status: beadslib.StatusOpen,
			IssueType: beadslib.IssueType("message"), Assignee: "human",
			Priority: 2, CreatedAt: t1, Ephemeral: false,
		},
		{
			ID: "msg-closed-shadow", Title: "Stale open", Status: beadslib.StatusOpen,
			IssueType: beadslib.IssueType("message"), Assignee: "human",
			Priority: 2, CreatedAt: t1, Ephemeral: false,
		},
		{
			ID: "msg-durable-only", Title: "Durable Only", Status: beadslib.StatusOpen,
			IssueType: beadslib.IssueType("message"), Assignee: "durable-user",
			Priority: 2, CreatedAt: t2, Ephemeral: false,
		},
	}
	wispsTable := []*beadslib.Issue{
		{
			ID: "msg-dup", Title: "Handoff", Status: beadslib.StatusOpen,
			IssueType: beadslib.IssueType("message"), Assignee: "other-recipient",
			Priority: 2, CreatedAt: t2, Ephemeral: true,
		},
		{
			ID: "msg-closed-shadow", Title: "Closed canonical", Status: beadslib.StatusClosed,
			IssueType: beadslib.IssueType("message"), Assignee: "human",
			Priority: 2, CreatedAt: t2, Ephemeral: true,
		},
		{
			ID: "msg-third", Title: "Unrelated", Status: beadslib.StatusOpen,
			IssueType: beadslib.IssueType("message"), Assignee: "third-recipient",
			Priority: 2, CreatedAt: t2, Ephemeral: true,
		},
	}

	matchTable := func(rows []*beadslib.Issue, filter beadslib.IssueFilter) []*beadslib.Issue {
		var matched []*beadslib.Issue
		for _, iss := range rows {
			if len(filter.IDs) > 0 && !slices.Contains(filter.IDs, iss.ID) {
				continue
			}
			if filter.IssueType != nil && iss.IssueType != *filter.IssueType {
				continue
			}
			if filter.Status != nil && iss.Status != *filter.Status {
				continue
			}
			if len(filter.ExcludeStatus) > 0 && slices.Contains(filter.ExcludeStatus, iss.Status) {
				continue
			}
			if filter.Ephemeral != nil && iss.Ephemeral != *filter.Ephemeral {
				continue
			}
			if filter.Assignee != nil && iss.Assignee != *filter.Assignee {
				continue
			}
			matched = append(matched, cloneNativeIssueForTest(iss))
		}
		return matched
	}

	var loadedThird []string
	storage := &nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			durableMatches := matchTable(durableTable, filter)
			if filter.SkipWisps {
				return durableMatches, nil
			}
			wispMatches := matchTable(wispsTable, filter)
			byID := make(map[string]*beadslib.Issue, len(durableMatches)+len(wispMatches))
			order := make([]string, 0, len(durableMatches)+len(wispMatches))
			for _, iss := range durableMatches {
				byID[iss.ID] = iss
				order = append(order, iss.ID)
			}
			for _, iss := range wispMatches {
				if _, seen := byID[iss.ID]; !seen {
					order = append(order, iss.ID)
				}
				byID[iss.ID] = iss // wisp shadows durable copy on matching ID
			}
			out := make([]*beadslib.Issue, 0, len(order))
			for _, id := range order {
				iss := byID[id]
				if iss.Assignee == "third-recipient" {
					loadedThird = append(loadedThird, iss.ID)
				}
				out = append(out, iss)
			}
			return out, nil
		},
	}
	store := newNativeDoltStoreForTest(storage)

	t.Run("single route excludes shadowed durable copy", func(t *testing.T) {
		loadedThird = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Assignees: []string{"human"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("List(human) = %+v, want empty (stale durable copies must be shadowed by canonical wisps)", got)
		}
		if len(loadedThird) > 0 {
			t.Fatalf("loaded unrelated recipient rows: %v", loadedThird)
		}
	})

	t.Run("multi route disjoint aliases excludes shadowed durable copy", func(t *testing.T) {
		loadedThird = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Assignees: []string{"human", "human-alias"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("List(human, human-alias) = %+v, want empty", got)
		}
		if len(loadedThird) > 0 {
			t.Fatalf("loaded unrelated recipient rows: %v", loadedThird)
		}
	})

	t.Run("multi route canonical and reversed order keep canonical wisp", func(t *testing.T) {
		for _, assignees := range [][]string{
			{"human", "other-recipient"},
			{"other-recipient", "human"},
		} {
			loadedThird = nil
			got, err := store.List(ListQuery{
				Type:      "message",
				Status:    "open",
				TierMode:  TierBoth,
				Assignees: assignees,
			})
			if err != nil {
				t.Fatalf("List(%v): %v", assignees, err)
			}
			assertBeadIDsForTest(t, got, "msg-dup")
			if got[0].Assignee != "other-recipient" || got[0].Title != "Handoff" {
				t.Fatalf("List(%v)[0] = {Assignee:%q Title:%q}, want canonical wisp {Assignee:%q Title:%q}",
					assignees, got[0].Assignee, got[0].Title, "other-recipient", "Handoff")
			}
			if len(loadedThird) > 0 {
				t.Fatalf("List(%v) loaded unrelated recipient rows: %v", assignees, loadedThird)
			}
		}
	})

	t.Run("unshadowed durable row remains visible", func(t *testing.T) {
		loadedThird = nil
		got, err := store.List(ListQuery{
			Type:      "message",
			Status:    "open",
			TierMode:  TierBoth,
			Assignees: []string{"durable-user"},
		})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		assertBeadIDsForTest(t, got, "msg-durable-only")
		if got[0].Title != "Durable Only" {
			t.Fatalf("got Title = %q, want Durable Only", got[0].Title)
		}
		if len(loadedThird) > 0 {
			t.Fatalf("loaded unrelated recipient rows: %v", loadedThird)
		}
	})
}

func TestNativeDoltStorePreservesUpdatedAt(t *testing.T) {
	createdA := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	updatedA := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	createdB := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	updatedB := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	corpus := []*beadslib.Issue{
		{
			ID: "mol-a", Title: "root A", Status: beadslib.StatusInProgress,
			IssueType: beadslib.IssueType("molecule"), Assignee: "session-alias",
			Priority: 2, CreatedAt: createdA, UpdatedAt: updatedA, Ephemeral: true,
		},
		{
			ID: "mol-b", Title: "root B", Status: beadslib.StatusInProgress,
			IssueType: beadslib.IssueType("molecule"), Assignee: "session-id",
			Priority: 2, CreatedAt: createdB, UpdatedAt: updatedB, Ephemeral: true,
		},
	}

	converted, err := beadFromNativeIssue(corpus[0])
	if err != nil {
		t.Fatalf("beadFromNativeIssue: %v", err)
	}
	if !converted.UpdatedAt.Equal(updatedA) {
		t.Fatalf("beadFromNativeIssue UpdatedAt = %s, want %s", converted.UpdatedAt, updatedA)
	}

	store := newNativeDoltStoreForTest(&nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			if filter.SkipWisps {
				return nil, nil
			}
			return filterNativeIssuesForTest(corpus, filter), nil
		},
	})

	gotGet, err := store.Get("mol-a")
	if err != nil {
		t.Fatalf("Get(mol-a): %v", err)
	}
	if !gotGet.UpdatedAt.Equal(updatedA) {
		t.Fatalf("Get(mol-a) UpdatedAt = %s, want %s", gotGet.UpdatedAt, updatedA)
	}

	gotList, err := store.List(ListQuery{
		Status:    "in_progress",
		Type:      "molecule",
		TierMode:  TierBoth,
		Assignees: []string{"session-alias", "session-id"},
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	assertBeadIDsForTest(t, gotList, "mol-b", "mol-a")
	if !gotList[0].UpdatedAt.Equal(updatedB) {
		t.Fatalf("List[0] (mol-b) UpdatedAt = %s, want %s", gotList[0].UpdatedAt, updatedB)
	}
	if !gotList[1].UpdatedAt.Equal(updatedA) {
		t.Fatalf("List[1] (mol-a) UpdatedAt = %s, want %s", gotList[1].UpdatedAt, updatedA)
	}
}
