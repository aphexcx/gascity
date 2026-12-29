package main

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/orders"
)

const cmdRetentionParitySeed int64 = 20261210

type nativeRetentionParityStore struct{ beads.Store }

func (nativeRetentionParityStore) BoundsListPages(q beads.ListQuery) bool {
	return (&beads.NativeDoltStore{}).BoundsListPages(q)
}

// selectClosedOrderTrackingFromRuns mirrors the selection rules of
// closedOrderTrackingCandidates / sweepClosedOrderTrackingRetentionStoreUntil
// without deleting anything, iterating buckets in sorted key order so old and
// new read outputs can be compared id-for-id in fixed order.
func selectClosedOrderTrackingFromRuns(runs []orders.OrderRun, now time.Time, policy orderTrackingRetentionPolicy, onlyOrders map[string]struct{}) []string {
	if policy.deleteAfterClose <= 0 {
		return nil
	}
	if policy.retainLast < minClosedOrderTrackingRetained {
		policy.retainLast = minClosedOrderTrackingRetained
	}
	byOrder := bucketClosedRetentionRuns(runs, onlyOrders)
	buckets := make([]string, 0, len(byOrder))
	for bucket := range byOrder {
		buckets = append(buckets, bucket)
	}
	sort.Strings(buckets)

	cutoff := now.Add(-policy.deleteAfterClose)
	var ids []string
	for _, bucket := range buckets {
		group := byOrder[bucket]
		sort.Slice(group, func(i, j int) bool {
			left := orderTrackingClosedReferenceTime(group[i])
			right := orderTrackingClosedReferenceTime(group[j])
			if left.Equal(right) {
				return group[i].ID > group[j].ID
			}
			return left.After(right)
		})
		if len(group) <= policy.retainLast {
			continue
		}
		for _, run := range group[policy.retainLast:] {
			if !orderTrackingClosedReferenceTime(run).Before(cutoff) {
				continue
			}
			ids = append(ids, run.ID)
		}
	}
	return ids
}

// TestOrderTrackingRetentionSelectionOnlyParity proves that before any delete
// path switches to ClosedRunsForRetentionDueContext, the cutoff-aware read
// picks the exact same bead IDs in the exact same order as the legacy
// whole-history read through cmd/gc's own bucketing and cutoff rules, without
// deleting anything.
func TestOrderTrackingRetentionSelectionOnlyParity(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	cutoff := now.Add(-policy.deleteAfterClose)
	bdDir := t.TempDir()

	compare := func(t *testing.T, rows []beads.Bead, only map[string]struct{}) {
		t.Helper()
		mem := beads.NewMemStoreFrom(len(rows), rows, nil)
		// Give native rows a close time at or after creation. The orders
		// suite covers backdated closes separately.
		nativeRows := slices.Clone(rows)
		for i, row := range nativeRows {
			if row.UpdatedAt.Before(row.CreatedAt) {
				nativeRows[i].UpdatedAt = row.CreatedAt
			}
		}
		native := beads.NewMemStoreFrom(len(nativeRows), nativeRows, nil)
		for _, mode := range []struct {
			name  string
			store beads.Store
		}{
			{"nonpaging", mem},
			{"bd", beads.NewBdStore(bdDir, beadstest.NewBDStandIn(rows).Run)},
			{"paging_updated", retentionBoundedStore{mem}},
			{"paging_created_fills_updated", nativeRetentionParityStore{native}},
		} {
			orderStore := orders.NewStore(beads.OrdersStore{Store: mode.store})
			oldRuns, err := orderStore.ClosedRunsForRetentionContext(context.Background())
			if err != nil {
				t.Fatalf("%s old read: %v", mode.name, err)
			}
			newRuns, err := orderStore.ClosedRunsForRetentionDueContext(context.Background(), orders.RetentionReadOptions{
				Cutoff:     cutoff,
				RetainLast: policy.retainLast,
				OnlyOrders: only,
			})
			if err != nil {
				t.Fatalf("%s new read: %v", mode.name, err)
			}
			want := selectClosedOrderTrackingFromRuns(oldRuns, now, policy, only)
			got := selectClosedOrderTrackingFromRuns(newRuns, now, policy, only)
			if !slices.Equal(got, want) {
				t.Fatalf("%s selection mismatch:\nwant (%d): %v\ngot  (%d): %v", mode.name, len(want), want, len(got), got)
			}
		}
	}

	t.Run("mixed_legacy_ties_cutoff_tiers_and_unresolvable", func(t *testing.T) {
		var rows []beads.Bead
		// Mixed legacy + current for sample-a
		for i := range 6 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("a-leg-y-%02d", i), Title: "order:sample-a", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking}, Ephemeral: i%2 == 0,
			})
		}
		for i := range 4 {
			at := now.Add(-time.Duration(i+10) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("a-cur-y-%02d", i), Title: "order:sample-a", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:sample-a"},
			})
		}
		for i := range 5 {
			at := cutoff.Add(-time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("a-old-tie-%02d", i), Title: "order:sample-a", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:sample-a"}, Ephemeral: i%2 == 1,
			})
		}
		// Exact cutoff boundary for sample-b (9 young + 1 exact cutoff + 3 due)
		for i := range 9 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("b-y-%02d", i), Title: "order:sample-b", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:sample-b"},
			})
		}
		rows = append(rows, beads.Bead{
			ID: "b-exact", Title: "order:sample-b", Status: "closed",
			CreatedAt: cutoff, UpdatedAt: cutoff, Labels: []string{labelOrderTracking, "order-run:sample-b"},
		})
		for i := range 3 {
			at := cutoff.Add(-time.Duration(i+1) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("b-old-%02d", i), Title: "order:sample-b", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:sample-b"},
			})
		}
		// Unresolvable legacy bucket (14 expired rows -> keep 10, select 4)
		for i := range 14 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("unres-%02d", i), Title: "legacy", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking}, NoHistory: i%2 == 0,
			})
		}
		compare(t, rows, nil)
		compare(t, rows, map[string]struct{}{"sample-a": {}, "sample-b": {}})
	})

	t.Run("created_before_cutoff_closed_recently", func(t *testing.T) {
		var rows []beads.Bead
		for i := range policy.retainLast + 1 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("recent-%02d", i), Title: "order:recent", Status: "closed",
				CreatedAt: cutoff.Add(-time.Duration(i+1) * time.Hour), UpdatedAt: now.Add(-time.Hour),
				Labels: []string{labelOrderTracking, "order-run:recent"},
			})
		}
		compare(t, rows, nil)
	})

	t.Run("randomized_fixed_seed", func(t *testing.T) {
		rng := rand.New(rand.NewSource(cmdRetentionParitySeed))
		names := []string{"job-a", "job-b", "job-c", "job-d", "job-e"}
		for trial := range 50 {
			n := rng.Intn(140)
			rows := make([]beads.Bead, 0, n)
			for i := range n {
				at := now.Add(-time.Duration(rng.Intn(14*24)) * time.Hour)
				if rng.Intn(12) == 0 {
					at = cutoff
				}
				updated := at
				if rng.Intn(4) == 0 {
					updated = time.Time{}
				} else if rng.Intn(5) == 0 {
					updated = now.Add(-time.Duration(rng.Intn(14*24)) * time.Hour)
				}
				var title string
				var labels []string
				switch rng.Intn(4) {
				case 0:
					name := names[rng.Intn(len(names))]
					title = "order:" + name
					labels = []string{labelOrderTracking, "order-run:" + name}
				case 1:
					name := names[rng.Intn(len(names))]
					title = "order:" + name
					labels = []string{labelOrderTracking}
				case 2:
					title = "legacy"
					labels = []string{labelOrderTracking}
				default:
					name := names[rng.Intn(len(names))]
					title = "order:" + name
					labels = []string{labelOrderTracking, "order-run:" + name, "order-run:" + names[rng.Intn(len(names))]}
				}
				rows = append(rows, beads.Bead{
					ID:        fmt.Sprintf("c%02d-%04d", trial, i),
					Title:     title,
					Status:    "closed",
					CreatedAt: at,
					UpdatedAt: updated,
					Labels:    labels,
					Ephemeral: rng.Intn(2) == 0,
				})
			}
			var only map[string]struct{}
			if rng.Intn(3) == 0 {
				only = map[string]struct{}{names[rng.Intn(len(names))]: {}}
			}
			compare(t, rows, only)
		}
	})
}
