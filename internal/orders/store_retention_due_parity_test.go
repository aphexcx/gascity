package orders

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

const retentionParitySeed int64 = 20261210

// Use the native paging predicate with in-memory rows. Native pages
// CreatedBefore and the floor probes, but cannot push down UpdatedBefore.
type nativeLikeRetentionSpy struct {
	*listSpyStore
}

func (nativeLikeRetentionSpy) BoundsListPages(q beads.ListQuery) bool {
	return (&beads.NativeDoltStore{}).BoundsListPages(q)
}

// bdRetentionSpy forwards the page capability of the store it records.
type bdRetentionSpy struct{ *listSpyStore }

func (s bdRetentionSpy) BoundsListPages(q beads.ListQuery) bool {
	return beads.ReaderBoundsListPages(s.Store, q)
}

type parityStoreMode struct {
	name         string
	nativeFilled bool
	wrap         func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery)
}

func parityStoreModes(t *testing.T) []parityStoreMode {
	t.Helper()
	bdDir := t.TempDir()
	return []parityStoreMode{
		{
			// A store gc reaches through the bd program. Mixed priorities keep
			// bd's own order from being newest first.
			name: "bd",
			wrap: func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery) {
				cloned := slices.Clone(rows)
				for i := range cloned {
					priority := i % 4
					cloned[i].Priority = &priority
				}
				spy := &listSpyStore{Store: beads.NewBdStore(bdDir, beadstest.NewBDStandIn(cloned).Run)}
				return bdRetentionSpy{spy}, func() []beads.ListQuery { return spy.queries }
			},
		},
		{
			name: "nonpaging",
			wrap: func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery) {
				spy := &listSpyStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil)}
				return spy, func() []beads.ListQuery { return spy.queries }
			},
		},
		{
			name: "paging_updated",
			wrap: func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery) {
				base := &listSpyStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil)}
				return boundedRetentionSpy{base}, func() []beads.ListQuery { return base.queries }
			},
		},
		{
			// Legacy NativeDoltStore before it decoded UpdatedAt from issues.
			name: "paging_created_only",
			wrap: func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery) {
				cloned := make([]beads.Bead, len(rows))
				for i, b := range rows {
					b.UpdatedAt = time.Time{}
					cloned[i] = b
				}
				base := &listSpyStore{Store: beads.NewMemStoreFrom(len(cloned), cloned, nil)}
				return nativeLikeRetentionSpy{base}, func() []beads.ListQuery { return base.queries }
			},
		},
		{
			name:         "paging_created_fills_updated",
			nativeFilled: true,
			wrap: func(rows []beads.Bead) (beads.Store, func() []beads.ListQuery) {
				base := &listSpyStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil)}
				return nativeLikeRetentionSpy{base}, func() []beads.ListQuery { return base.queries }
			},
		},
	}
}

type partialWarningStore struct {
	beads.Store
	paging  bool
	corrupt string
}

func (s partialWarningStore) BoundsListPages(q beads.ListQuery) bool {
	if s.paging {
		return true
	}
	return beads.ReaderBoundsListPages(s.Store, q)
}

func (s partialWarningStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	if err != nil {
		return nil, err
	}
	return rows, &beads.PartialResultError{
		Op:  "list",
		Err: &beads.RowDecodeError{ID: s.corrupt, Err: errors.New("corrupt metadata")},
	}
}

func runIDs(runs []OrderRun) []string {
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = r.ID
	}
	return ids
}

func assertSelectionParity(t *testing.T, rows []beads.Bead, cutoff time.Time, retainLast int, onlyOrders map[string]struct{}, keptByNative ...string) {
	t.Helper()
	for _, mode := range parityStoreModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			oldStore, _ := mode.wrap(rows)
			newStore, queries := mode.wrap(rows)

			oldRuns, oldErr := NewStore(beads.OrdersStore{Store: oldStore}).ClosedRunsForRetentionContext(context.Background())
			if oldErr != nil && len(beads.SkippedListRowIDs(oldErr)) == 0 {
				t.Fatalf("old read failed: %v", oldErr)
			}
			newRuns, newErr := NewStore(beads.OrdersStore{Store: newStore}).ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{
				Cutoff:     cutoff,
				RetainLast: retainLast,
				OnlyOrders: onlyOrders,
			})
			if newErr != nil && len(beads.SkippedListRowIDs(newErr)) == 0 {
				t.Fatalf("new read failed: %v", newErr)
			}

			oldEligible := SelectRetentionEligibleRuns(oldRuns, cutoff, retainLast, onlyOrders)
			newEligible := SelectRetentionEligibleRuns(newRuns, cutoff, retainLast, onlyOrders)

			wantIDs := runIDs(oldEligible)
			if mode.nativeFilled {
				if len(queries()) == 0 {
					t.Fatal("missing native discovery query")
				}
				q := queries()[0]
				if !q.CreatedBefore.Equal(cutoff) || !q.UpdatedBefore.IsZero() || q.Limit <= 0 {
					t.Fatalf("expected native discovery to page by creation time, got %+v", q)
				}
				for _, id := range keptByNative {
					i := slices.Index(wantIDs, id)
					if i < 0 {
						t.Fatalf("old read did not select backdated row %q", id)
					}
					wantIDs = slices.Delete(wantIDs, i, i+1)
				}
			}
			gotIDs := runIDs(newEligible)
			if !slices.Equal(gotIDs, wantIDs) {
				t.Fatalf("selection mismatch:\nwant (%d): %v\ngot  (%d): %v", len(wantIDs), wantIDs, len(gotIDs), gotIDs)
			}
		})
	}
}

func TestClosedRetentionDueSelectionParity(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	const retainLast = 10

	t.Run("empty_store", func(t *testing.T) {
		assertSelectionParity(t, nil, cutoff, retainLast, nil)
		assertSelectionParity(t, nil, cutoff, retainLast, map[string]struct{}{"alpha": {}})
	})

	t.Run("mixed_legacy_and_current_records", func(t *testing.T) {
		var rows []beads.Bead
		// Order "alpha": 4 current labeled young runs + 8 legacy title-only young
		// runs + 6 mixed old runs -> total 12 young >= 10, so all 6 old runs are due.
		for i := range 4 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("alpha-cur-y-%02d", i), Title: "order:alpha", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:alpha"},
			})
		}
		for i := range 8 {
			at := now.Add(-time.Duration(i+5) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("alpha-leg-y-%02d", i), Title: "order:alpha", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking},
			})
		}
		for i := range 6 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			labels := []string{labelOrderTracking, "order-run:alpha"}
			if i%2 == 0 {
				labels = []string{labelOrderTracking}
			}
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("alpha-old-%02d", i), Title: "order:alpha", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: labels,
			})
		}
		// Order "beta": 3 current young + 4 legacy title-only young = 7 young,
		// plus 6 old runs -> keep 7 young + 3 newest old, select 3 oldest old.
		for i := range 3 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("beta-cur-y-%02d", i), Title: "order:beta", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:beta"},
			})
		}
		for i := range 4 {
			at := now.Add(-time.Duration(i+10) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("beta-leg-y-%02d", i), Title: "order:beta", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking},
			})
		}
		for i := range 6 {
			at := cutoff.Add(-time.Duration(i+1) * 24 * time.Hour)
			labels := []string{labelOrderTracking}
			if i%2 == 1 {
				labels = []string{labelOrderTracking, "order-run:beta"}
			}
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("beta-old-%02d", i), Title: "order:beta", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: labels,
			})
		}
		// Order "gamma": active current order with 25 young runs and 0 old runs
		// (must not disturb Step 2B legacy discovery for beta).
		for i := range 25 {
			at := now.Add(-time.Duration(i+1) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("gamma-y-%02d", i), Title: "order:gamma", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:gamma"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
		assertSelectionParity(t, rows, cutoff, retainLast, map[string]struct{}{"beta": {}})
	})

	t.Run("equal_timestamps_and_page_boundaries", func(t *testing.T) {
		sameOld := cutoff.Add(-2 * time.Hour)
		sameYoung := now.Add(-time.Hour)
		var rows []beads.Bead
		// 1,015 due rows sharing the exact same timestamp (spans 1,000-row page
		// boundary) plus 15 young rows sharing the exact same timestamp.
		for i := range 1015 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("tie-old-%05d", i), Title: "order:ties", Status: "closed",
				CreatedAt: sameOld, UpdatedAt: sameOld,
				Labels: []string{labelOrderTracking, "order-run:ties"},
			})
		}
		for i := range 15 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("tie-young-%05d", i), Title: "order:ties", Status: "closed",
				CreatedAt: sameYoung, UpdatedAt: sameYoung,
				Labels: []string{labelOrderTracking, "order-run:ties"},
			})
		}
		// Also a second order whose rows are all tied at the same old timestamp.
		for i := range 14 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("alltie-%02d", i), Title: "order:alltie", Status: "closed",
				CreatedAt: sameOld, UpdatedAt: sameOld,
				Labels: []string{labelOrderTracking, "order-run:alltie"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
	})

	t.Run("record_exactly_at_cutoff", func(t *testing.T) {
		var rows []beads.Bead
		// 9 young runs + 1 run at exact cutoff (= 10 non-expired) + 5 strictly
		// before cutoff. The exact-cutoff row is retained (not before cutoff) and
		// counts toward the 10-run floor, so all 5 strictly-before rows are due.
		for i := range 9 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("exact-young-%02d", i), Title: "order:exact", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:exact"},
			})
		}
		rows = append(rows, beads.Bead{
			ID: "exact-at-cutoff", Title: "order:exact", Status: "closed",
			CreatedAt: cutoff, UpdatedAt: cutoff, Labels: []string{labelOrderTracking, "order-run:exact"},
		})
		for i := range 5 {
			at := cutoff.Add(-time.Duration(i+1) * time.Nanosecond)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("exact-old-%02d", i), Title: "order:exact", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:exact"},
			})
		}
		// Second order with 12 rows ALL at exact cutoff -> 0 eligible.
		for i := range 12 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("all-at-cutoff-%02d", i), Title: "order:boundary", Status: "closed",
				CreatedAt: cutoff, UpdatedAt: cutoff, Labels: []string{labelOrderTracking, "order-run:boundary"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
	})

	t.Run("order_fewer_than_keep_floor", func(t *testing.T) {
		var rows []beads.Bead
		// Order "small-due": 6 total runs, all expired -> keep all 6, 0 eligible.
		for i := range 6 {
			at := cutoff.Add(-time.Duration(i+1) * 24 * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("small-due-%02d", i), Title: "order:small-due", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:small-due"},
			})
		}
		// Order "small-mixed": 4 young + 5 expired = 9 total (< 10) -> 0 eligible.
		for i := range 4 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("small-mix-y-%02d", i), Title: "order:small-mixed", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:small-mixed"},
			})
		}
		for i := range 5 {
			at := cutoff.Add(-time.Duration(i+1) * 24 * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("small-mix-o-%02d", i), Title: "order:small-mixed", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:small-mixed"},
			})
		}
		// Order "exact-floor": 5 young + 5 expired = 10 total (== 10) -> 0 eligible.
		for i := range 5 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("floor-y-%02d", i), Title: "order:exact-floor", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:exact-floor"},
			})
		}
		for i := range 5 {
			at := cutoff.Add(-time.Duration(i+1) * 24 * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("floor-o-%02d", i), Title: "order:exact-floor", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:exact-floor"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
	})

	t.Run("order_every_record_past_cutoff", func(t *testing.T) {
		var rows []beads.Bead
		for i := range 17 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("expired-only-%02d", i), Title: "order:retired", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:retired"},
			})
		}
		// Add an active order with 20 young runs so Step 2B peels off active orders.
		for i := range 20 {
			at := now.Add(-time.Duration(i+1) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("active-%02d", i), Title: "order:active", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:active"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
		assertSelectionParity(t, rows, cutoff, 3, nil)
	})

	t.Run("records_in_both_tiers", func(t *testing.T) {
		var rows []beads.Bead
		// Mix durable (Ephemeral:false), ephemeral wisp (Ephemeral:true), and
		// NoHistory:true runs across young and expired timestamps.
		for i := range 24 {
			at := now.Add(-time.Duration(i+1) * 12 * time.Hour) // 12h .. 12d
			rows = append(rows, beads.Bead{
				ID:        fmt.Sprintf("tiers-%02d", i),
				Title:     "order:tiers",
				Status:    "closed",
				CreatedAt: at,
				UpdatedAt: at,
				Labels:    []string{labelOrderTracking, "order-run:tiers"},
				Ephemeral: i%3 == 0,
				NoHistory: i%3 == 1,
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
	})

	t.Run("unresolvable_order_name_legacy_bucket", func(t *testing.T) {
		var rows []beads.Bead
		// 6 young unresolvable rows + 10 expired unresolvable rows -> keep 6 young
		// + 4 newest expired, select 6 oldest expired.
		for i := range 6 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("unres-y-%02d", i), Title: "legacy-tracking", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking},
			})
		}
		for i := range 10 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			title := "legacy-tracking"
			if i%2 == 0 {
				title = "order:" // empty name after prefix -> unresolvable
			}
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("unres-o-%02d", i), Title: title, Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking},
			})
		}
		// Include an active labeled order alongside the unresolvable bucket.
		for i := range 15 {
			at := now.Add(-time.Duration(i+1) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("named-%02d", i), Title: "order:named", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:named"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
		// When OnlyOrders is set, unresolvable rows must be ignored by both paths.
		assertSelectionParity(t, rows, cutoff, retainLast, map[string]struct{}{"named": {}})
	})

	t.Run("updated_at_diverges_from_created_at_both_directions", func(t *testing.T) {
		var rows []beads.Bead
		// Counterexample X: young CreatedAt (-1d), expired UpdatedAt (-10d).
		// Counterexample Y: old CreatedAt (-20d), young UpdatedAt (-1h).
		for i := range 5 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("div-y-%02d", i), Title: "order:div", Status: "closed",
				CreatedAt: now.Add(-2 * 24 * time.Hour), UpdatedAt: now.Add(-time.Duration(i+1) * time.Hour),
				Labels: []string{labelOrderTracking, "order-run:div"},
			})
		}
		for i := range 6 {
			// Old CreatedAt (-20d), young UpdatedAt (-2h) -> must count toward floor!
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("div-revived-%02d", i), Title: "order:div", Status: "closed",
				CreatedAt: now.Add(-20*24*time.Hour - time.Duration(i)*time.Hour),
				UpdatedAt: now.Add(-2*time.Hour - time.Duration(i)*time.Minute),
				Labels:    []string{labelOrderTracking, "order-run:div"},
			})
		}
		// Finding 2 remains open: native CreatedBefore keeps these backdated rows despite their old close times.
		var keptByNative []string
		for i := range 8 {
			id := fmt.Sprintf("div-backdated-%02d", i)
			keptByNative = append(keptByNative, id)
			rows = append(rows, beads.Bead{
				ID: id, Title: "order:div", Status: "closed",
				CreatedAt: now.Add(-24*time.Hour - time.Duration(i)*time.Minute),
				UpdatedAt: now.Add(-10*24*time.Hour - time.Duration(i)*time.Minute),
				Labels:    []string{labelOrderTracking, "order-run:div"},
			})
		}
		// Also test legacy title-only Counterexample Y (old CreatedAt, young UpdatedAt).
		for i := range 6 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("legdiv-revived-%02d", i), Title: "order:legdiv", Status: "closed",
				CreatedAt: now.Add(-25*24*time.Hour - time.Duration(i)*time.Hour),
				UpdatedAt: now.Add(-30*time.Minute - time.Duration(i)*time.Minute),
				Labels:    []string{labelOrderTracking},
			})
		}
		for i := range 12 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("legdiv-old-%02d", i), Title: "order:legdiv", Status: "closed",
				CreatedAt: now.Add(-12*24*time.Hour - time.Duration(i)*time.Hour),
				UpdatedAt: now.Add(-12*24*time.Hour - time.Duration(i)*time.Hour),
				Labels:    []string{labelOrderTracking},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil, keptByNative...)
	})

	t.Run("multi_order_run_labels_and_non_tracking_wisp_roots", func(t *testing.T) {
		var rows []beads.Bead
		// 12 closed non-tracking wisp roots carrying order-run:target without
		// order-tracking (newest by CreatedAt) must not satisfy the keep floor.
		for i := range 12 {
			at := now.Add(-time.Duration(i+1) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("wisp-root-%02d", i), Title: "wisp:target", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{"order-run:target"}, Ephemeral: true,
			})
		}
		// 6 multi-label beads belonging to "owner" (first order-run label) that
		// also carry "order-run:target" second. Must not satisfy target's floor.
		for i := range 6 {
			at := now.Add(-time.Duration(i+20) * time.Minute)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("multi-%02d", i), Title: "order:owner", Status: "closed",
				CreatedAt: at, UpdatedAt: at,
				Labels: []string{labelOrderTracking, "order-run:owner", "order-run:target"},
			})
		}
		// 4 actual young tracking beads for target + 12 expired tracking beads.
		for i := range 4 {
			at := now.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("target-y-%02d", i), Title: "order:target", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:target"},
			})
		}
		for i := range 12 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("target-o-%02d", i), Title: "order:target", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:target"},
			})
		}
		// Empty order-run: suffix with legacy title fallback.
		for i := range 3 {
			at := now.Add(-time.Duration(i+10) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("emptysuffix-%02d", i), Title: "order:target", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:"},
			})
		}
		assertSelectionParity(t, rows, cutoff, retainLast, nil)
	})

	t.Run("canceled_page", func(t *testing.T) {
		atOld := cutoff.Add(-24 * time.Hour)
		atYoung := now.Add(-time.Hour)
		var rows []beads.Bead
		for i := range 1205 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("cancel-old-%05d", i), Title: "order:sample", Status: "closed",
				CreatedAt: atOld, UpdatedAt: atOld, Labels: []string{labelOrderTracking, "order-run:sample"},
			})
		}
		for i := range 15 {
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("cancel-young-%02d", i), Title: "order:sample", Status: "closed",
				CreatedAt: atYoung, UpdatedAt: atYoung, Labels: []string{labelOrderTracking, "order-run:sample"},
			})
		}

		for _, cancelAt := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("cancel_after_%d_pages", cancelAt), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if cancelAt == 0 {
					cancel()
				}
				base := &listSpyStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil)}
				spy := cancelingRetentionSpy{
					boundedRetentionSpy: boundedRetentionSpy{base},
					cancelAfter:         max(cancelAt, 1),
					cancel:              cancel,
				}
				got, err := NewStore(beads.OrdersStore{Store: spy}).ClosedRunsForRetentionDueContext(ctx, RetentionReadOptions{
					Cutoff:     cutoff,
					RetainLast: retainLast,
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
				if len(got) != 0 {
					t.Fatalf("got %d runs on canceled read, want 0", len(got))
				}
				if len(base.queries) != cancelAt {
					t.Fatalf("page reads = %d, want %d", len(base.queries), cancelAt)
				}
			})
		}
		// Cancel right after Step 1 (before Step 2A keep-floor probe) and after
		// Step 2A (before Step 2B legacy keep-floor probe).
		t.Run("cancel_before_floor_and_legacy_probes", func(t *testing.T) {
			var probeRows []beads.Bead
			for i := range 5 {
				probeRows = append(probeRows, beads.Bead{
					ID: fmt.Sprintf("probe-old-%02d", i), Title: "order:probe", Status: "closed",
					CreatedAt: atOld, UpdatedAt: atOld, Labels: []string{labelOrderTracking, "order-run:probe"},
				})
			}
			for i := range 3 {
				probeRows = append(probeRows, beads.Bead{
					ID: fmt.Sprintf("probe-y-%02d", i), Title: "order:probe", Status: "closed",
					CreatedAt: atYoung, UpdatedAt: atYoung, Labels: []string{labelOrderTracking, "order-run:probe"},
				})
			}
			for _, cancelAfter := range []int{1, 2} {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				base := &listSpyStore{Store: beads.NewMemStoreFrom(len(probeRows), probeRows, nil)}
				spy := cancelingRetentionSpy{
					boundedRetentionSpy: boundedRetentionSpy{base},
					cancelAfter:         cancelAfter,
					cancel:              cancel,
				}
				got, err := NewStore(beads.OrdersStore{Store: spy}).ClosedRunsForRetentionDueContext(ctx, RetentionReadOptions{
					Cutoff:     cutoff,
					RetainLast: retainLast,
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelAfter=%d: err = %v, want context.Canceled", cancelAfter, err)
				}
				if len(got) != 0 {
					t.Fatalf("cancelAfter=%d: got %d runs, want 0", cancelAfter, len(got))
				}
				if len(base.queries) != cancelAfter {
					t.Fatalf("cancelAfter=%d: page reads = %d, want %d", cancelAfter, len(base.queries), cancelAfter)
				}
			}
		})
	})

	t.Run("corrupt_row_warnings_propagated", func(t *testing.T) {
		var rows []beads.Bead
		for i := range 14 {
			at := cutoff.Add(-time.Duration(i+1) * time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("warn-%02d", i), Title: "order:warn", Status: "closed",
				CreatedAt: at, UpdatedAt: at, Labels: []string{labelOrderTracking, "order-run:warn"},
			})
		}
		for _, paging := range []bool{false, true} {
			t.Run(fmt.Sprintf("paging_%t", paging), func(t *testing.T) {
				oldStore := partialWarningStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), paging: paging, corrupt: "corrupt-row-1"}
				newStore := partialWarningStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), paging: paging, corrupt: "corrupt-row-1"}

				oldRuns, oldErr := NewStore(beads.OrdersStore{Store: oldStore}).ClosedRunsForRetentionContext(context.Background())
				newRuns, newErr := NewStore(beads.OrdersStore{Store: newStore}).ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{
					Cutoff:     cutoff,
					RetainLast: retainLast,
				})
				if !slices.Contains(beads.SkippedListRowIDs(oldErr), "corrupt-row-1") {
					t.Fatalf("old read missing skipped row warning: %v", oldErr)
				}
				if !slices.Contains(beads.SkippedListRowIDs(newErr), "corrupt-row-1") {
					t.Fatalf("new read missing skipped row warning: %v", newErr)
				}
				want := runIDs(SelectRetentionEligibleRuns(oldRuns, cutoff, retainLast, nil))
				got := runIDs(SelectRetentionEligibleRuns(newRuns, cutoff, retainLast, nil))
				if !slices.Equal(got, want) {
					t.Fatalf("corrupt-row selection mismatch: got %v, want %v", got, want)
				}
			})
		}
	})

	t.Run("randomized_fixed_seed", func(t *testing.T) {
		rng := rand.New(rand.NewSource(retentionParitySeed))
		const trials = 100
		orderNames := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"}
		modes := parityStoreModes(t)
		for trial := range trials {
			nRows := rng.Intn(180)
			rows := make([]beads.Bead, 0, nRows)
			for i := range nRows {
				id := fmt.Sprintf("t%03d-r%04d", trial, i)
				status := "closed"
				if rng.Intn(10) == 0 {
					status = "open"
				}
				// Discrete timestamp buckets to produce frequent ties and exact cutoff hits.
				bucket := rng.Intn(9)
				var created time.Time
				switch bucket {
				case 0:
					created = cutoff // exact cutoff
				case 1:
					created = cutoff.Add(-time.Nanosecond)
				case 2:
					created = cutoff.Add(time.Nanosecond)
				case 3, 4:
					created = cutoff.Add(-time.Duration(1+rng.Intn(5)) * 24 * time.Hour)
				default:
					created = now.Add(-time.Duration(1+rng.Intn(6)) * 24 * time.Hour)
				}
				updated := created
				switch rng.Intn(5) {
				case 0:
					updated = time.Time{} // zero UpdatedAt -> falls back to CreatedAt
				case 1:
					// Divergent UpdatedAt across cutoff boundary (Counterexamples X & Y)
					if rng.Intn(2) == 0 {
						updated = now.Add(-time.Duration(1+rng.Intn(48)) * time.Hour)
					} else {
						updated = cutoff.Add(-time.Duration(1+rng.Intn(72)) * time.Hour)
					}
				case 2:
					updated = cutoff
				}

				var labels []string
				var title string
				switch rng.Intn(7) {
				case 0: // current order-run + order-tracking
					name := orderNames[rng.Intn(len(orderNames))]
					labels = []string{labelOrderTracking, "order-run:" + name}
					title = "order:" + name
				case 1: // legacy title-only
					name := orderNames[rng.Intn(len(orderNames))]
					labels = []string{labelOrderTracking}
					title = "order:" + name
				case 2: // unresolvable legacy
					labels = []string{labelOrderTracking}
					title = "legacy"
				case 3: // multi order-run labels
					n1 := orderNames[rng.Intn(len(orderNames))]
					n2 := orderNames[rng.Intn(len(orderNames))]
					labels = []string{labelOrderTracking, "order-run:" + n1, "order-run:" + n2}
					title = "order:" + n1
				case 4: // non-tracking wisp root carrying order-run
					name := orderNames[rng.Intn(len(orderNames))]
					labels = []string{"order-run:" + name}
					title = "wisp:" + name
				case 5: // empty order-run: suffix with legacy title
					name := orderNames[rng.Intn(len(orderNames))]
					labels = []string{labelOrderTracking, "order-run:"}
					title = "order:" + name
				default: // current order-run + order-tracking (weighted higher)
					name := orderNames[rng.Intn(len(orderNames))]
					labels = []string{labelOrderTracking, "order-run:" + name}
					title = "order:" + name
				}
				rows = append(rows, beads.Bead{
					ID:        id,
					Title:     title,
					Status:    status,
					CreatedAt: created,
					UpdatedAt: updated,
					Labels:    labels,
					Ephemeral: rng.Intn(2) == 0,
					NoHistory: rng.Intn(4) == 0,
				})
			}

			retain := 1 + rng.Intn(12)
			var only map[string]struct{}
			if rng.Intn(3) == 0 {
				only = map[string]struct{}{
					orderNames[rng.Intn(len(orderNames))]: {},
					orderNames[rng.Intn(len(orderNames))]: {},
				}
			}

			for _, mode := range modes {
				modeRows := rows
				if mode.nativeFilled {
					// Generate normal native closes here. The named divergence case covers clock skew.
					modeRows = slices.Clone(rows)
					for i, row := range modeRows {
						if row.UpdatedAt.Before(row.CreatedAt) {
							modeRows[i].UpdatedAt = row.CreatedAt
						}
					}
				}
				oldStore, _ := mode.wrap(modeRows)
				newStore, _ := mode.wrap(modeRows)
				oldRuns, err := NewStore(beads.OrdersStore{Store: oldStore}).ClosedRunsForRetentionContext(context.Background())
				if err != nil {
					t.Fatalf("seed=%d trial=%d mode=%s old read: %v", retentionParitySeed, trial, mode.name, err)
				}
				newRuns, err := NewStore(beads.OrdersStore{Store: newStore}).ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{
					Cutoff:     cutoff,
					RetainLast: retain,
					OnlyOrders: only,
				})
				if err != nil {
					t.Fatalf("seed=%d trial=%d mode=%s new read: %v", retentionParitySeed, trial, mode.name, err)
				}
				want := runIDs(SelectRetentionEligibleRuns(oldRuns, cutoff, retain, only))
				got := runIDs(SelectRetentionEligibleRuns(newRuns, cutoff, retain, only))
				if !slices.Equal(got, want) {
					t.Fatalf("seed=%d trial=%d mode=%s retain=%d only=%v mismatch:\nwant (%d): %v\ngot  (%d): %v",
						retentionParitySeed, trial, mode.name, retain, only, len(want), want, len(got), got)
				}
			}
		}
	})
}
