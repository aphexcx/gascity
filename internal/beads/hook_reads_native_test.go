package beads

import (
	"context"
	"errors"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

func TestNativeDoltStore_HookReadCapabilities(t *testing.T) {
	t.Run("GetReadOnly skips dependency hydration and honors read context", func(t *testing.T) {
		var gotFilter beadslib.IssueFilter
		var gotCtx context.Context
		storage := &nativeDoltStorageSpy{
			searchIssues: func(ctx context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				gotCtx = ctx
				gotFilter = filter
				return []*beadslib.Issue{
					{
						ID:        "ci-wisp-seat1",
						Title:     "worker",
						Status:    beadslib.StatusOpen,
						IssueType: beadslib.IssueType("session"),
						Ephemeral: true,
						CreatedAt: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC),
					},
				}, nil
			},
		}
		store := newNativeDoltStoreForTest(storage)
		hookCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		WithNativeDefaultReadContext(func() context.Context { return hookCtx })(store)

		got, err := GetReadOnly(store, "ci-wisp-seat1")
		if err != nil {
			t.Fatalf("GetReadOnly: %v", err)
		}
		if got.ID != "ci-wisp-seat1" {
			t.Fatalf("ID = %q, want ci-wisp-seat1", got.ID)
		}
		if gotFilter.IncludeDependencies {
			t.Fatal("GetReadOnly requested IncludeDependencies=true, want false")
		}
		if gotFilter.Ephemeral == nil || !*gotFilter.Ephemeral {
			t.Fatalf("GetReadOnly for wisp ID requested Ephemeral=%v, want true (wisps-only, zero issues query)", gotFilter.Ephemeral)
		}
		if len(gotFilter.IDs) != 1 || gotFilter.IDs[0] != "ci-wisp-seat1" {
			t.Fatalf("IDs = %v, want [ci-wisp-seat1]", gotFilter.IDs)
		}
		if gotCtx == nil {
			t.Fatal("SearchIssues received nil context")
		}

		// A durable bead ID does not force Ephemeral=true.
		var durableFilter beadslib.IssueFilter
		storage.searchIssues = func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			durableFilter = filter
			return []*beadslib.Issue{
				{
					ID:        "ci-durable-1",
					Title:     "task",
					Status:    beadslib.StatusOpen,
					IssueType: beadslib.IssueType("task"),
					CreatedAt: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC),
				},
			}, nil
		}
		durable, err := GetReadOnly(store, "ci-durable-1")
		if err != nil {
			t.Fatalf("GetReadOnly durable: %v", err)
		}
		if durable.ID != "ci-durable-1" {
			t.Fatalf("durable ID = %q, want ci-durable-1", durable.ID)
		}
		if durableFilter.Ephemeral != nil {
			t.Fatalf("GetReadOnly for non-wisp ID set Ephemeral=%v, want nil", durableFilter.Ephemeral)
		}

		// Canceling the hook context aborts subsequent GetReadOnly reads before touching storage.
		cancel()
		storage.searchIssues = func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
			t.Fatal("SearchIssues must not run after hook context cancellation")
			return nil, nil
		}
		if _, err := GetReadOnly(store, "ci-wisp-seat1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("GetReadOnly after cancel err = %v, want context.Canceled", err)
		}
	})

	t.Run("ListEphemeral pins Ephemeral=true, skips issues probes and dependencies", func(t *testing.T) {
		var filters []beadslib.IssueFilter
		storage := &nativeDoltStorageSpy{
			searchIssues: func(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				filters = append(filters, filter)
				if filter.SkipWisps {
					t.Fatal("ListEphemeral must never issue a SkipWisps durable-table probe")
				}
				if filter.Ephemeral == nil || !*filter.Ephemeral {
					t.Fatalf("ListEphemeral filter.Ephemeral = %v, want true", filter.Ephemeral)
				}
				if filter.IncludeDependencies {
					t.Fatal("ListEphemeral must not hydrate dependencies for mail queries")
				}
				if filter.Assignee != nil && *filter.Assignee == "gascity/worker" {
					return []*beadslib.Issue{
						{
							ID:        "ci-wisp-m1",
							Title:     "hello",
							Status:    beadslib.StatusOpen,
							IssueType: beadslib.IssueType("message"),
							Assignee:  "gascity/worker",
							Ephemeral: true,
							CreatedAt: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC),
						},
					}, nil
				}
				return nil, nil
			},
		}
		store := newNativeDoltStoreForTest(storage)

		got, err := store.ListEphemeral(ListQuery{
			Type:          "message",
			Status:        "open",
			Assignees:     []string{"gascity/worker", "ci-wisp-seat1"},
			ExcludeLabels: []string{"read"},
			TierMode:      TierWisps,
			Live:          true,
		})
		if err != nil {
			t.Fatalf("ListEphemeral: %v", err)
		}
		if len(got) != 1 || got[0].ID != "ci-wisp-m1" {
			t.Fatalf("got = %+v, want single ci-wisp-m1", got)
		}
		if len(filters) != 2 {
			t.Fatalf("SearchIssues calls = %d, want 2 (one per assignee, zero durable probes)", len(filters))
		}
	})

	t.Run("ListReadOnly honors canceled hook read context", func(t *testing.T) {
		storage := &nativeDoltStorageSpy{
			searchIssues: func(context.Context, string, beadslib.IssueFilter) ([]*beadslib.Issue, error) {
				t.Fatal("SearchIssues must not run after hook context cancellation")
				return nil, nil
			},
		}
		store := newNativeDoltStoreForTest(storage)
		hookCtx, cancel := context.WithCancel(context.Background())
		cancel()
		WithNativeDefaultReadContext(func() context.Context { return hookCtx })(store)

		_, err := ListReadOnly(store, ListQuery{
			Status:   "in_progress",
			Assignee: "gascity/worker",
			TierMode: TierBoth,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListReadOnly after cancel err = %v, want context.Canceled", err)
		}
	})
}
