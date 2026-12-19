package orders

import (
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

// Count physical rows across every page, including the skewed history.
func TestClosedRetentionFallbackBackingCost(t *testing.T) {
	for _, shape := range []struct{ n, orders int }{{500, 5}, {10001, 1}, {61988, 67}} {
		t.Run(fmt.Sprintf("%d_rows_%d_orders", shape.n, shape.orders), func(t *testing.T) {
			rows := beadstest.RetentionRows(shape.n, shape.orders)
			fetched, calls := 0, 0
			store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
				calls++
				return beadstest.RetentionPage(rows, &fetched, args)
			})
			runs, err := NewStore(beads.OrdersStore{Store: store}).ClosedRunsForRetention()
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, run := range runs {
				if seen[run.ID] {
					t.Fatalf("duplicate %s", run.ID)
				}
				seen[run.ID] = true
			}
			if len(seen) != len(rows) {
				t.Fatalf("got %d runs, want %d", len(seen), len(rows))
			}
			t.Logf("backing rows=%d N=%d calls=%d", fetched, shape.n, calls)
			if fetched != shape.n || calls != shape.n/256+1 {
				t.Fatalf("backing fetch: rows=%d calls=%d; want %d rows in %d pages", fetched, calls, shape.n, shape.n/256+1)
			}
		})
	}
}

func TestClosedRetentionRejectsBdPartialResults(t *testing.T) {
	store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		return nil, &beads.PartialResultError{Op: args[0], Err: fmt.Errorf("incomplete history")}
	})
	runs, err := NewStore(beads.OrdersStore{Store: store}).ClosedRunsForRetention()
	if len(runs) != 0 || !beads.IsPartialResult(err) {
		t.Fatalf("unclassified bd partial result must not authorize retention: runs=%v err=%v", runs, err)
	}
}
