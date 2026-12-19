package orders

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

type boundedRetentionSpy struct{ *listSpyStore }

func TestClosedRetentionBdReadsBoundedHistory(t *testing.T) {
	const count = 2503
	rows := beadstest.RetentionRows(count, 1)
	for i := range rows {
		rows[i].Title = "order:legacy"
		rows[i].UpdatedAt = rows[i].CreatedAt.Add(24 * time.Hour)
	}
	offset := 0
	bd := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		return beadstest.RetentionPage(rows, &offset, args)
	})
	store := beads.NewCachingStoreForTest(bd, nil)
	runs, err := NewStore(beads.OrdersStore{Store: store}).ClosedRunsForRetention()
	if err != nil || len(runs) != count {
		t.Fatalf("history=%d read=%d err=%v", count, len(runs), err)
	}
	for i, run := range runs {
		if run.ID != rows[count-1-i].ID || run.Scoped != "sample-00" || run.UpdatedAt.Day() != 2 {
			t.Fatalf("row %d: %+v", i, run)
		}
	}
}

func (s boundedRetentionSpy) BoundsListPages(beads.ListQuery) bool { return true }

// Retention must visit every row across equal-timestamp page boundaries without
// asking the backing store for an unlimited result.
func TestClosedRetentionReadsBoundedPages(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const count = 2503
	var rows []beads.Bead
	for i := 0; i < count; i++ {
		rows = append(rows, beads.Bead{ID: fmt.Sprintf("test-%05d", i), Title: "order:sample", Status: "closed", CreatedAt: at, UpdatedAt: at, Labels: []string{"order-tracking", "order-run:sample"}, Ephemeral: i%2 == 0})
	}
	mem := beads.NewMemStoreFrom(count, rows, nil)
	spy := boundedRetentionSpy{&listSpyStore{Store: mem}}
	runs, err := NewStore(beads.OrdersStore{Store: spy}).ClosedRunsForRetention()
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, run := range runs {
		if seen[run.ID] {
			t.Fatalf("duplicate %s", run.ID)
		}
		seen[run.ID] = true
	}
	if len(seen) != count {
		t.Fatalf("got %d rows, want %d", len(seen), count)
	}
	for i, q := range spy.queries {
		if q.Limit <= 0 || q.Limit > 1000 {
			t.Fatalf("query %d has unbounded limit %d", i, q.Limit)
		}
	}
}

// cancelingRetentionSpy cancels its context after a set number of page reads,
// standing in for a retention pass whose budget ends while it is listing.
type cancelingRetentionSpy struct {
	boundedRetentionSpy
	cancelAfter int
	cancel      context.CancelFunc
}

func (s cancelingRetentionSpy) List(q beads.ListQuery) ([]beads.Bead, error) {
	page, err := s.boundedRetentionSpy.List(q)
	if len(s.queries) >= s.cancelAfter {
		s.cancel()
	}
	return page, err
}

// A retention read on a store that pages checks its context before each page:
// a cancel during one page read stops the read before the next, and the read
// answers the cancel with no runs.
func TestClosedRetentionStopsBetweenPagesWhenCanceled(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const count = 2503
	var rows []beads.Bead
	for i := 0; i < count; i++ {
		rows = append(rows, beads.Bead{ID: fmt.Sprintf("test-%05d", i), Title: "order:sample", Status: "closed", CreatedAt: at, UpdatedAt: at, Labels: []string{"order-tracking", "order-run:sample"}})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spy := cancelingRetentionSpy{
		boundedRetentionSpy: boundedRetentionSpy{&listSpyStore{Store: beads.NewMemStoreFrom(count, rows, nil)}},
		cancelAfter:         1,
		cancel:              cancel,
	}

	runs, err := NewStore(beads.OrdersStore{Store: spy}).ClosedRunsForRetentionContext(ctx)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(runs) != 0 {
		t.Fatalf("runs = %d, want none from a canceled read", len(runs))
	}
	if got := len(spy.queries); got != 1 {
		t.Fatalf("page reads = %d, want 1 (the read in flight when the cancel landed, and no more)", got)
	}
}

// Without a cancel the context form reads exactly what the plain form reads.
func TestClosedRetentionContextReadsEveryPageUncanceled(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const count = 2503
	var rows []beads.Bead
	for i := 0; i < count; i++ {
		rows = append(rows, beads.Bead{ID: fmt.Sprintf("test-%05d", i), Title: "order:sample", Status: "closed", CreatedAt: at, UpdatedAt: at, Labels: []string{"order-tracking", "order-run:sample"}})
	}
	spy := boundedRetentionSpy{&listSpyStore{Store: beads.NewMemStoreFrom(count, rows, nil)}}
	runs, err := NewStore(beads.OrdersStore{Store: spy}).ClosedRunsForRetentionContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != count {
		t.Fatalf("runs = %d, want %d", len(runs), count)
	}
}
