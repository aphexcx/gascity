package beads

import (
	"context"
	"testing"

	beadslib "github.com/steveyegge/beads"
)

func TestListQueryEmptyTypeValidationAndMatches(t *testing.T) {
	if err := (ListQuery{Type: "session", EmptyType: true}).Validate(); err == nil {
		t.Fatal("Validate(Type+EmptyType) = nil, want error")
	}
	q := ListQuery{EmptyType: true}
	if err := q.Validate(); err != nil {
		t.Fatalf("Validate(EmptyType) = %v, want nil", err)
	}
	if !q.HasFilter() {
		t.Fatal("HasFilter(EmptyType) = false, want true")
	}
	if !q.Matches(Bead{Type: "", Status: "open"}) {
		t.Fatal("Matches(empty type) = false, want true")
	}
	if q.Matches(Bead{Type: "session", Status: "open"}) {
		t.Fatal("Matches(session type) = true, want false")
	}
}

func TestNativeDoltStoreListExactOpenAndEmptyTypeFilter(t *testing.T) {
	wispSession := &beadslib.Issue{
		ID:        "gc-wisp-1",
		Title:     "wisp session",
		Status:    beadslib.StatusOpen,
		IssueType: beadslib.IssueType("session"),
		Ephemeral: true,
		Priority:  2,
		Labels:    []string{"gc:session"},
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	issueSession := &beadslib.Issue{
		ID:        "gc-issue-1",
		Title:     "issue session",
		Status:    beadslib.StatusOpen,
		IssueType: beadslib.IssueType("session"),
		Priority:  2,
		Labels:    []string{"gc:session"},
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	emptyTypeWisp := &beadslib.Issue{
		ID:        "gc-empty-wisp",
		Title:     "repairable wisp session",
		Status:    beadslib.StatusOpen,
		IssueType: beadslib.IssueType(""),
		Ephemeral: true,
		Priority:  2,
		Labels:    []string{"gc:session"},
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	emptyTypeUnlabeled := &beadslib.Issue{
		ID:        "gc-empty-other",
		Title:     "non-session empty type",
		Status:    beadslib.StatusOpen,
		IssueType: beadslib.IssueType(""),
		Priority:  2,
		Labels:    []string{"other"},
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	unrelatedMsg := &beadslib.Issue{
		ID:        "gc-msg-1",
		Title:     "message",
		Status:    beadslib.StatusOpen,
		IssueType: beadslib.IssueType("message"),
		Ephemeral: true,
		Priority:  2,
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	closedSession := &beadslib.Issue{
		ID:        "gc-closed-1",
		Title:     "closed session",
		Status:    beadslib.StatusClosed,
		IssueType: beadslib.IssueType("session"),
		Ephemeral: true,
		Priority:  2,
		Labels:    []string{"gc:session"},
		Metadata:  []byte(`{"session_name":"overseer"}`),
	}
	allIssues := []*beadslib.Issue{
		wispSession, issueSession, emptyTypeWisp, emptyTypeUnlabeled, unrelatedMsg, closedSession,
	}

	var captured []beadslib.IssueFilter
	storage := &nativeDoltStorageSpy{
		searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			captured = append(captured, filter)
			return filterNativeIssuesForTest(allIssues, filter), nil
		},
	}
	store := newNativeDoltStoreForTest(storage)

	t.Run("typed_open_session_uses_exact_status_and_type_on_both_tiers", func(t *testing.T) {
		captured = nil
		got, err := store.List(ListQuery{
			Status:      "open",
			ExactStatus: true,
			Type:        "session",
			TierMode:    TierBoth,
			Metadata:    map[string]string{"session_name": "overseer"},
		})
		if err != nil {
			t.Fatalf("List(typed): %v", err)
		}
		if len(captured) != 1 {
			t.Fatalf("SearchIssues calls = %d, want 1", len(captured))
		}
		f := captured[0]
		if f.Status == nil || *f.Status != beadslib.StatusOpen {
			t.Fatalf("filter.Status = %v, want open", f.Status)
		}
		if len(f.ExcludeStatus) != 0 {
			t.Fatalf("filter.ExcludeStatus = %v, want empty when ExactStatus is true", f.ExcludeStatus)
		}
		if f.IssueType == nil || *f.IssueType != beadslib.IssueType("session") {
			t.Fatalf("filter.IssueType = %v, want session", f.IssueType)
		}
		if f.Ephemeral != nil {
			t.Fatalf("filter.Ephemeral = %v, want nil for TierBoth", *f.Ephemeral)
		}
		if len(got) != 2 || got[0].ID != "gc-wisp-1" || got[1].ID != "gc-issue-1" {
			t.Fatalf("got = %+v, want [gc-wisp-1, gc-issue-1]", got)
		}
	})

	t.Run("empty_type_session_label_uses_exact_empty_issue_type", func(t *testing.T) {
		captured = nil
		got, err := store.List(ListQuery{
			Status:      "open",
			ExactStatus: true,
			EmptyType:   true,
			Label:       "gc:session",
			TierMode:    TierBoth,
			Metadata:    map[string]string{"session_name": "overseer"},
		})
		if err != nil {
			t.Fatalf("List(empty type): %v", err)
		}
		if len(captured) != 1 {
			t.Fatalf("SearchIssues calls = %d, want 1", len(captured))
		}
		f := captured[0]
		if f.Status == nil || *f.Status != beadslib.StatusOpen {
			t.Fatalf("filter.Status = %v, want open", f.Status)
		}
		if len(f.ExcludeStatus) != 0 {
			t.Fatalf("filter.ExcludeStatus = %v, want empty when ExactStatus is true", f.ExcludeStatus)
		}
		if f.IssueType == nil || *f.IssueType != beadslib.IssueType("") {
			t.Fatalf("filter.IssueType = %v, want pointer to empty string", f.IssueType)
		}
		if len(f.Labels) != 1 || f.Labels[0] != "gc:session" {
			t.Fatalf("filter.Labels = %v, want [gc:session]", f.Labels)
		}
		if f.Ephemeral != nil {
			t.Fatalf("filter.Ephemeral = %v, want nil for TierBoth", *f.Ephemeral)
		}
		if len(got) != 1 || got[0].ID != "gc-empty-wisp" {
			t.Fatalf("got = %+v, want [gc-empty-wisp]", got)
		}
	})

	t.Run("default_status_open_keeps_normalized_exclude_status", func(t *testing.T) {
		captured = nil
		_, err := store.List(ListQuery{
			Status:   "open",
			Type:     "task",
			TierMode: TierBoth,
		})
		if err != nil {
			t.Fatalf("List(default open): %v", err)
		}
		if len(captured) != 1 {
			t.Fatalf("SearchIssues calls = %d, want 1", len(captured))
		}
		f := captured[0]
		if f.Status != nil {
			t.Fatalf("filter.Status = %v, want nil when ExactStatus is false", *f.Status)
		}
		if len(f.ExcludeStatus) != 2 {
			t.Fatalf("filter.ExcludeStatus = %v, want [closed in_progress]", f.ExcludeStatus)
		}
	})

	t.Run("ids_filter_pushes_down_to_backing_search_for_mixed_order_resolution", func(t *testing.T) {
		captured = nil
		got, err := store.List(ListQuery{
			IDs:      []string{"gc-wisp-1", "gc-empty-wisp"},
			TierMode: TierBoth,
			Metadata: map[string]string{"session_name": "overseer"},
		})
		if err != nil {
			t.Fatalf("List(IDs): %v", err)
		}
		if len(captured) != 1 {
			t.Fatalf("SearchIssues calls = %d, want 1", len(captured))
		}
		f := captured[0]
		if len(f.IDs) != 2 || f.IDs[0] != "gc-wisp-1" || f.IDs[1] != "gc-empty-wisp" {
			t.Fatalf("filter.IDs = %v, want [gc-wisp-1 gc-empty-wisp]", f.IDs)
		}
		if len(got) != 2 || got[0].ID != "gc-wisp-1" || got[1].ID != "gc-empty-wisp" {
			t.Fatalf("got = %+v, want [gc-wisp-1, gc-empty-wisp]", got)
		}
	})
}

func TestSQLiteListSQLEmptyType(t *testing.T) {
	sqlText, args := sqliteListSQL(ListQuery{
		Status:      "open",
		ExactStatus: true,
		EmptyType:   true,
		Label:       "gc:session",
		TierMode:    TierBoth,
	}, "b.id")
	if sqlText == "" {
		t.Fatal("sqliteListSQL returned empty SQL")
	}
	if !containsSubstring(sqlText, "b.issue_type=''") {
		t.Fatalf("sqliteListSQL = %q, want b.issue_type=''", sqlText)
	}
	if len(args) == 0 {
		t.Fatalf("sqliteListSQL args empty, want status/label args")
	}
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
