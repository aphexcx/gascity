package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

type retentionDueQueryLog struct {
	query beads.ListQuery
	rows  int
}

type retentionDueSpyStore struct {
	beads.Store
	paging       bool
	mu           sync.Mutex
	queries      []retentionDueQueryLog
	rowsReturned int
	deleted      []string
}

func (s *retentionDueSpyStore) BoundsListPages(q beads.ListQuery) bool {
	if s.paging {
		return true
	}
	if b, ok := s.Store.(interface{ BoundsListPages(beads.ListQuery) bool }); ok {
		return b.BoundsListPages(q)
	}
	return false
}

func (s *retentionDueSpyStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	s.mu.Lock()
	s.queries = append(s.queries, retentionDueQueryLog{query: q, rows: len(rows)})
	s.rowsReturned += len(rows)
	s.mu.Unlock()
	return rows, err
}

func (s *retentionDueSpyStore) Delete(id string) error {
	if err := s.Store.Delete(id); err != nil {
		return err
	}
	s.mu.Lock()
	s.deleted = append(s.deleted, id)
	s.mu.Unlock()
	return nil
}

func (s *retentionDueSpyStore) snapshotCounts() (calls int, rows int, queries []retentionDueQueryLog) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries), s.rowsReturned, slices.Clone(s.queries)
}

func (s *retentionDueSpyStore) deletedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.deleted)
}

func seedYoungOrderTrackingHistory(now time.Time, ordersCount, runsPerOrder int) []beads.Bead {
	rows := make([]beads.Bead, 0, ordersCount*runsPerOrder+1)
	for o := range ordersCount {
		name := fmt.Sprintf("order-%02d", o)
		for i := range runsPerOrder {
			age := time.Hour + time.Duration(i)*30*time.Minute
			if age >= 6*24*time.Hour {
				age = 6*24*time.Hour - time.Minute
			}
			at := now.Add(-age)
			rows = append(rows, beads.Bead{
				ID:        fmt.Sprintf("young-%02d-%04d", o, i),
				Title:     "order:" + name,
				Status:    "closed",
				Type:      "task",
				CreatedAt: at,
				UpdatedAt: at,
				Labels:    []string{labelOrderTracking, "order-run:" + name},
				Ephemeral: i%2 == 0,
			})
		}
	}
	rows = append(rows, beads.Bead{
		ID:        "open-tracking",
		Title:     "order:order-00",
		Status:    "open",
		Type:      "task",
		CreatedAt: now.Add(-5 * time.Minute),
		UpdatedAt: now.Add(-5 * time.Minute),
		Labels:    []string{labelOrderTracking, "order-run:order-00"},
	})
	return rows
}

func newRetentionDueTestStore(t *testing.T, backend string, rows []beads.Bead) *retentionDueSpyStore {
	t.Helper()
	switch backend {
	case "paging":
		return &retentionDueSpyStore{
			Store:  beads.NewMemStoreFrom(len(rows), rows, nil),
			paging: true,
		}
	case "nonpaging":
		return &retentionDueSpyStore{
			Store: beads.NewMemStoreFrom(len(rows), rows, nil),
		}
	case "sqlite":
		raw, err := beads.OpenSQLiteStore(t.TempDir(), beads.WithSQLiteStoreRetention(0, 0))
		if err != nil {
			t.Fatalf("OpenSQLiteStore: %v", err)
		}
		if closer, ok := raw.(interface{ CloseStore() error }); ok {
			t.Cleanup(func() { _ = closer.CloseStore() })
		}
		for _, b := range rows {
			if _, err := raw.Create(b); err != nil {
				t.Fatalf("Create(%s): %v", b.ID, err)
			}
		}
		return &retentionDueSpyStore{Store: raw}
	default:
		t.Fatalf("unknown backend %q", backend)
		return nil
	}
}

// TestRetentionWatchdogCleanPassReadsBoundedRows verifies that on a clean pass
// where no closed order-tracking rows are past the retention cutoff, the
// watchdog sweep asks the store for at most one cutoff-filtered list call and
// receives zero rows rather than hydrating the full seven-day history.
func TestRetentionWatchdogCleanPassReadsBoundedRows(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	rows := seedYoungOrderTrackingHistory(now, 10, 250) // 2,500 closed young rows

	for _, backend := range []string{"paging", "nonpaging", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			spy := newRetentionDueTestStore(t, backend, rows)
			sweep, err := sweepClosedOrderTrackingRetentionStoreUntil(
				context.Background(), spy, now, policy, nil, orderTrackingRetentionWatchdogDeleteBudget,
			)
			if err != nil {
				t.Fatalf("sweep error: %v", err)
			}
			if sweep.deleted != 0 {
				t.Fatalf("deleted = %d, want 0 on a clean pass", sweep.deleted)
			}
			calls, gotRows, queries := spy.snapshotCounts()
			if calls > 1 || gotRows > 0 {
				t.Fatalf("clean pass read %d rows across %d List calls; want <= 1 call and 0 rows (bound: 1 cutoff query, 0 rows)", gotRows, calls)
			}
			if calls == 1 && queries[0].query.CreatedBefore.IsZero() && queries[0].query.UpdatedBefore.IsZero() {
				t.Fatalf("clean pass List query carried no cutoff: %+v", queries[0].query)
			}
		})
	}
}

// TestRetentionCandidatesCleanPassReadsBoundedRows verifies that the candidate
// selection caller (used by count and confirmed prune paths) obeys the same
// clean-pass bound: at most one cutoff-filtered list call returning zero rows.
func TestRetentionCandidatesCleanPassReadsBoundedRows(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	rows := seedYoungOrderTrackingHistory(now, 10, 250) // 2,500 closed young rows

	for _, backend := range []string{"paging", "nonpaging", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			spy := newRetentionDueTestStore(t, backend, rows)
			sel, err := closedOrderTrackingCandidates(spy, now, policy, nil)
			if err != nil {
				t.Fatalf("closedOrderTrackingCandidates: %v", err)
			}
			if len(sel.ids) != 0 {
				t.Fatalf("selected %d candidates, want 0 on a clean pass", len(sel.ids))
			}
			calls, gotRows, queries := spy.snapshotCounts()
			if calls > 1 || gotRows > 0 {
				t.Fatalf("clean pass candidates read %d rows across %d List calls; want <= 1 call and 0 rows", gotRows, calls)
			}
			if calls == 1 && queries[0].query.CreatedBefore.IsZero() && queries[0].query.UpdatedBefore.IsZero() {
				t.Fatalf("clean pass candidates List query carried no cutoff: %+v", queries[0].query)
			}
		})
	}
}

// TestRetentionSteadyStateReadsOnlyDueRowsAndKeepFloor verifies that when only
// one order out of twenty has expired rows, retention reads only the due rows
// plus that single order's keep-floor probe (never hydrating the other nineteen
// orders' young history) and deletes exactly those due rows.
func TestRetentionSteadyStateReadsOnlyDueRowsAndKeepFloor(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	const (
		ordersCount  = 20
		runsPerOrder = 150 // 3,000 young closed rows across 20 orders
		dueCount     = 5
	)
	baseRows := seedYoungOrderTrackingHistory(now, ordersCount, runsPerOrder)
	wantDue := make([]string, 0, dueCount)
	for i := range dueCount {
		at := now.Add(-9*24*time.Hour - time.Duration(i)*time.Minute)
		id := fmt.Sprintf("due-order-00-%02d", i)
		wantDue = append(wantDue, id)
		baseRows = append(baseRows, beads.Bead{
			ID:        id,
			Title:     "order:order-00",
			Status:    "closed",
			Type:      "task",
			CreatedAt: at,
			UpdatedAt: at,
			Labels:    []string{labelOrderTracking, "order-run:order-00"},
			Ephemeral: i%2 == 0,
		})
	}

	// Bound: 1 cutoff query (5 due rows) + 1 per-order keep-floor query for
	// order-00 (10 rows) = at most 2 List calls and 15 rows total (out of 3,005).
	const maxListCalls = 2
	const maxRowsRead = dueCount + minClosedOrderTrackingRetained

	for _, backend := range []string{"paging", "nonpaging", "sqlite"} {
		t.Run(backend+"/candidates", func(t *testing.T) {
			spy := newRetentionDueTestStore(t, backend, baseRows)
			sel, err := closedOrderTrackingCandidates(spy, now, policy, nil)
			if err != nil {
				t.Fatalf("closedOrderTrackingCandidates: %v", err)
			}
			if !slices.Equal(sel.ids, wantDue) {
				t.Fatalf("selected = %v, want %v", sel.ids, wantDue)
			}
			calls, gotRows, queries := spy.snapshotCounts()
			if calls > maxListCalls || gotRows > maxRowsRead {
				t.Fatalf("steady-state candidates read %d rows in %d List calls; want <= %d rows and <= %d calls", gotRows, calls, maxRowsRead, maxListCalls)
			}
			for _, entry := range queries {
				if strings.HasPrefix(entry.query.Label, "order-run:") && entry.query.Label != "order-run:order-00" {
					t.Fatalf("untouched order queried: %+v", entry.query)
				}
			}
		})

		t.Run(backend+"/sweep", func(t *testing.T) {
			spy := newRetentionDueTestStore(t, backend, baseRows)
			sweep, err := sweepClosedOrderTrackingRetentionStoreUntil(
				context.Background(), spy, now, policy, nil, orderTrackingRetentionWatchdogDeleteBudget,
			)
			if err != nil {
				t.Fatalf("sweep error: %v", err)
			}
			if sweep.deleted != dueCount {
				t.Fatalf("deleted = %d, want %d", sweep.deleted, dueCount)
			}
			if got := spy.deletedIDs(); !slices.Equal(got, wantDue) {
				t.Fatalf("deleted IDs = %v, want %v", got, wantDue)
			}
			// Filter out live-descendant guard List queries (ParentID / Metadata)
			// and measure only retention List queries (Status=="closed").
			_, _, queries := spy.snapshotCounts()
			retentionCalls := 0
			retentionRows := 0
			for _, entry := range queries {
				q := entry.query
				if q.Status == "closed" && (q.Label == labelOrderTracking || strings.HasPrefix(q.Label, "order-run:")) {
					retentionCalls++
					retentionRows += entry.rows
					if strings.HasPrefix(q.Label, "order-run:") && q.Label != "order-run:order-00" {
						t.Fatalf("untouched order queried: %+v", q)
					}
				}
			}
			if retentionCalls > maxListCalls || retentionRows > maxRowsRead {
				t.Fatalf("steady-state sweep read %d rows across %d retention List calls, want <= %d rows and <= %d calls", retentionRows, retentionCalls, maxRowsRead, maxListCalls)
			}
		})
	}
}

// TestRetentionSelectionOrderIsDeterministicAcrossBuckets verifies that both
// candidate selection and bounded sweep pick due rows in a fixed, repeatable
// order across multiple orders and the legacy unresolvable bucket.
func TestRetentionSelectionOrderIsDeterministicAcrossBuckets(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{
		retainLast:       minClosedOrderTrackingRetained,
		deleteAfterClose: defaultOrderTrackingDeleteAfterClose,
	}
	var seed []beads.Bead
	for g := range 8 {
		name := fmt.Sprintf("order-%c", 'a'+g)
		for i := range 14 {
			at := now.Add(-10*24*time.Hour - time.Duration(i)*time.Minute)
			seed = append(seed, beads.Bead{
				ID:        fmt.Sprintf("%s-%02d", name, i),
				Title:     "order:" + name,
				Status:    "closed",
				Type:      "task",
				CreatedAt: at,
				UpdatedAt: at,
				Labels:    []string{labelOrderTracking, "order-run:" + name},
			})
		}
	}
	// Add legacy unresolvable bucket rows.
	for i := range 14 {
		at := now.Add(-10*24*time.Hour - time.Duration(i)*time.Minute)
		seed = append(seed, beads.Bead{
			ID:        fmt.Sprintf("legacy-%02d", i),
			Title:     "legacy",
			Status:    "closed",
			Type:      "task",
			CreatedAt: at,
			UpdatedAt: at,
			Labels:    []string{labelOrderTracking},
		})
	}

	const runs = 25
	t.Run("candidates", func(t *testing.T) {
		var first []string
		for i := range runs {
			store := beads.NewMemStoreFrom(len(seed), seed, nil)
			sel, err := closedOrderTrackingCandidates(store, now, policy, nil)
			if err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
			if i == 0 {
				first = sel.ids
				continue
			}
			if !slices.Equal(sel.ids, first) {
				t.Fatalf("candidate selection order varied between runs:\nrun 0: %v\nrun %d: %v", first, i, sel.ids)
			}
		}
	})

	t.Run("bounded_sweep", func(t *testing.T) {
		const limit = 7
		var first []string
		for i := range runs {
			spy := &retentionDueSpyStore{Store: beads.NewMemStoreFrom(len(seed), seed, nil)}
			sweep, err := sweepClosedOrderTrackingRetentionStoreUntil(context.Background(), spy, now, policy, nil, limit)
			if err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
			if sweep.deleted != limit {
				t.Fatalf("run %d deleted = %d, want %d", i, sweep.deleted, limit)
			}
			got := spy.deletedIDs()
			if i == 0 {
				first = got
				continue
			}
			if !slices.Equal(got, first) {
				t.Fatalf("bounded sweep deletion order varied between runs:\nrun 0: %v\nrun %d: %v", first, i, got)
			}
		}
	})
}

// TestRetentionWatchdogCleanPassHonorsBackupGateAndBoundsRead verifies the
// watchdog end-to-end: a stale backup still blocks the pass before any list
// call, and a fresh backup on a clean store completes with at most one
// cutoff-filtered list call returning zero rows.
func TestRetentionWatchdogCleanPassHonorsBackupGateAndBoundsRead(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	makeRuntime := func(t *testing.T, backupAge time.Duration, rows []beads.Bead) (*CityRuntime, *retentionDueSpyStore, *bytes.Buffer) {
		t.Helper()
		cityDir := t.TempDir()
		backupDir := filepath.Join(cityDir, ".beads", "backup")
		if err := os.MkdirAll(backupDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		stateJSON := fmt.Sprintf(`{"timestamp":%q}`, now.Add(-backupAge).Format(time.RFC3339))
		if err := os.WriteFile(filepath.Join(backupDir, "backup_state.json"), []byte(stateJSON), 0o644); err != nil {
			t.Fatalf("write backup_state.json: %v", err)
		}
		spy := &retentionDueSpyStore{
			Store:  beads.NewMemStoreFrom(len(rows), rows, nil),
			paging: true,
		}
		var stderr bytes.Buffer
		cr := &CityRuntime{
			cityName:            "test-city",
			cityPath:            cityDir,
			cfg:                 &config.City{Workspace: config.Workspace{Name: "test-city"}},
			standaloneCityStore: spy,
			stdout:              io.Discard,
			stderr:              &stderr,
			logPrefix:           "gc test",
		}
		cr.orderTrackingRetention.fsPressure = retentionLaneNoFSPressure
		return cr, spy, &stderr
	}

	t.Run("stale_backup_blocks_before_list", func(t *testing.T) {
		rows := seedYoungOrderTrackingHistory(now, 5, 100)
		cr, spy, stderr := makeRuntime(t, 48*time.Hour, rows)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
		if !strings.Contains(stderr.String(), "skipping bulk delete") {
			t.Fatalf("stderr = %q, want 'skipping bulk delete'", stderr.String())
		}
		calls, gotRows, _ := spy.snapshotCounts()
		if calls != 0 || gotRows != 0 {
			t.Fatalf("stale backup issued %d calls (%d rows), want 0", calls, gotRows)
		}
	})

	t.Run("fresh_backup_clean_pass_bounded", func(t *testing.T) {
		rows := seedYoungOrderTrackingHistory(now, 10, 250) // 2,500 young closed rows
		cr, spy, stderr := makeRuntime(t, time.Hour, rows)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
		if strings.Contains(stderr.String(), "skipping bulk delete") {
			t.Fatalf("stderr = %q, unexpected backup skip", stderr.String())
		}
		if !strings.Contains(stderr.String(), "deleted=0 cut=none") {
			t.Fatalf("stderr = %q, want clean pass line", stderr.String())
		}
		calls, gotRows, queries := spy.snapshotCounts()
		if calls > 1 || gotRows > 0 {
			t.Fatalf("watchdog clean pass read %d rows across %d List calls; want <= 1 call and 0 rows", gotRows, calls)
		}
		if calls == 1 && queries[0].query.CreatedBefore.IsZero() && queries[0].query.UpdatedBefore.IsZero() {
			t.Fatalf("watchdog clean pass List query carried no cutoff: %+v", queries[0].query)
		}
	})
}
