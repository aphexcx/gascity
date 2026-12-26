package orders

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

func bdRetentionStore(t *testing.T, rows []beads.Bead) (*Store, *beadstest.BDStandIn) {
	t.Helper()
	bd := beadstest.NewBDStandIn(rows)
	return NewStore(beads.OrdersStore{Store: beads.NewBdStore(t.TempDir(), bd.Run)}), bd
}

// bdRetentionRows returns young runs spread over ten jobs, one a minute, and
// due runs of the first jobs just past the cutoff.
func bdRetentionRows(now, cutoff time.Time, young, due int) []beads.Bead {
	rows := make([]beads.Bead, 0, young+due)
	add := func(id string, job int, at time.Time) {
		name := fmt.Sprintf("job-%d", job%10)
		rows = append(rows, beads.Bead{
			ID: id, Title: "order:" + name, Status: "closed", Type: "task", Ephemeral: true,
			CreatedAt: at, UpdatedAt: at.Add(time.Second), Labels: []string{labelOrderTracking, labelOrderRunPrefix + name},
		})
	}
	for i := range young {
		add(fmt.Sprintf("young-%05d", i), i, now.Add(-time.Duration(i)*time.Minute))
	}
	for i := range due {
		add(fmt.Sprintf("due-%05d", i), i, cutoff.Add(-time.Duration(i+1)*time.Minute))
	}
	return rows
}

// A store behind bd is charged for every row bd sends, whatever gc then keeps.
func TestRetentionDueReadThroughBdRowBudget(t *testing.T) {
	const (
		young      = 2500
		retainLast = 10
	)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)

	read := func(t *testing.T, rows []beads.Bead) (selected []string, bd *beadstest.BDStandIn) {
		t.Helper()
		store, bd := bdRetentionStore(t, rows)
		runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: retainLast})
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		for _, call := range bd.Calls() {
			t.Logf("%6d rows for: bd %s", len(call.Sent), strings.Join(call.Args, " "))
		}
		t.Logf("%d calls, %d rows sent by bd, %d runs kept by gc", len(bd.Calls()), bd.RowsSent(), len(runs))
		return runIDs(SelectRetentionEligibleRuns(runs, cutoff, retainLast, nil)), bd
	}

	t.Run("nothing_due", func(t *testing.T) {
		selected, bd := read(t, bdRetentionRows(now, cutoff, young, 0))
		if len(selected) != 0 {
			t.Fatalf("selected %v, want none", selected)
		}
		if got := bd.RowsSent(); got != 0 {
			t.Fatalf("bd sent %d rows, want 0: no young row is due", got)
		}
	})

	t.Run("five_due", func(t *testing.T) {
		const due = 5
		selected, bd := read(t, bdRetentionRows(now, cutoff, young, due))
		if want := []string{"due-00000", "due-00001", "due-00002", "due-00003", "due-00004"}; !slices.Equal(selected, want) {
			t.Fatalf("selected %v, want %v", selected, want)
		}
		// bd list and bd query are asked for the due rows, and each job concerned
		// costs one read of its keep floor. Four more commands list the IDs in
		// both planes, before and after each of the two steps, and find none.
		if got, limit := bd.RowsSent(), 2*due+due*retainLast; got > limit {
			t.Fatalf("bd sent %d rows, want at most %d: the due rows and the floor of %d jobs", got, limit, due)
		}
		if got, limit := len(bd.Calls()), 2+due+4; got > limit {
			t.Fatalf("%d bd commands, want at most %d", got, limit)
		}
	})

	t.Run("one_daily_job", func(t *testing.T) {
		rows := bdRetentionRows(now, cutoff, young, 0)
		const runs = 12 // 7 young, 5 due: the floor of ten keeps 3 of the due runs.
		for i := range runs {
			at := now.Add(-time.Duration(i)*24*time.Hour - time.Hour)
			rows = append(rows, beads.Bead{
				ID: fmt.Sprintf("daily-%02d", i), Title: "order:daily", Status: "closed", Type: "task", Ephemeral: true,
				CreatedAt: at, UpdatedAt: at.Add(time.Second), Labels: []string{labelOrderTracking, "order-run:daily"},
			})
		}
		selected, bd := read(t, rows)
		if want := []string{"daily-10", "daily-11"}; !slices.Equal(selected, want) {
			t.Fatalf("selected %v, want %v", selected, want)
		}
		// 5 due rows from bd list and bd query each, the job's own 12 rows after a
		// first read of ten, and one bounded look for rows that carry no job
		// label.
		if got, limit := bd.RowsSent(), 2*5+retainLast+runs+retainLast*retentionGrowth; got > limit {
			t.Fatalf("bd sent %d rows, want at most %d: the floor of one job must not cost a second whole read", got, limit)
		}
	})
}

// Rows without a job label count toward the floor of the job their title
// names. They are found without the rows of the other jobs, wherever they lie.
func TestRetentionDueReadThroughBdFindsUnlabeledFloorRows(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	for _, odd := range []string{"", "order-run:a,b", `order-run:"q"`, "order-run: padded "} {
		t.Run(fmt.Sprintf("other_job_label_%q", odd), func(t *testing.T) {
			rows := bdRetentionRows(now, cutoff, 2500, 0)
			for i := range 300 {
				if odd == "" {
					break
				}
				rows = append(rows, beads.Bead{
					ID: fmt.Sprintf("odd-%03d", i), Title: "order:odd", Status: "closed", CreatedAt: now, UpdatedAt: now,
					Labels: []string{labelOrderTracking, odd},
				})
			}
			for i := range 9 { // Older than every other young row.
				at := cutoff.Add(time.Duration(i+1) * time.Minute)
				rows = append(rows, beads.Bead{
					ID: fmt.Sprintf("title-only-%d", i), Title: "order:weekly", Status: "closed", CreatedAt: at, UpdatedAt: at,
					Labels: []string{labelOrderTracking}, Ephemeral: i%2 == 0,
				})
			}
			for i := range 3 {
				at := cutoff.Add(-time.Duration(i+1) * time.Hour)
				rows = append(rows, beads.Bead{
					ID: fmt.Sprintf("weekly-due-%d", i), Title: "order:weekly", Status: "closed", CreatedAt: at, UpdatedAt: at,
					Labels: []string{labelOrderTracking, "order-run:weekly"},
				})
			}
			store, _ := bdRetentionStore(t, rows)
			runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
			if err != nil {
				t.Fatal(err)
			}
			got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, 10, nil))
			if want := []string{"weekly-due-1", "weekly-due-2"}; !slices.Equal(got, want) {
				t.Fatalf("selected %v, want %v: nine unlabeled runs and the newest due run fill the floor", got, want)
			}
		})
	}
}

// bd drops the fraction of a bound before it compares, so a run that ended in
// the cutoff's own second must still reach gc.
func TestRetentionDueReadThroughBdKeepsTheCutoffSecond(t *testing.T) {
	second := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var rows []beads.Bead
	for i := range 12 {
		at := second.Add(time.Duration(i-11) * time.Second) // The newest run ends at the second itself.
		rows = append(rows, beads.Bead{
			ID: fmt.Sprintf("run-%02d", i), Title: "order:job", Status: "closed", CreatedAt: at, UpdatedAt: at,
			Labels: []string{labelOrderTracking, "order-run:job"}, Ephemeral: i%2 == 0,
		})
	}
	zone := time.FixedZone("west", -7*60*60)
	for _, cutoff := range []time.Time{
		second, second.Add(time.Nanosecond), second.Add(300 * time.Millisecond), second.Add(time.Second),
		second.Add(300 * time.Millisecond).In(zone),
	} {
		for _, retainLast := range []int{0, 1, 11} {
			t.Run(fmt.Sprintf("%s_keep_%d", cutoff.Format(time.RFC3339Nano), retainLast), func(t *testing.T) {
				old, _ := bdRetentionStore(t, rows)
				all, err := old.ClosedRunsForRetentionContext(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				store, _ := bdRetentionStore(t, rows)
				runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: retainLast})
				if err != nil {
					t.Fatal(err)
				}
				want := runIDs(SelectRetentionEligibleRuns(all, cutoff, retainLast, nil))
				if got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, retainLast, nil)); !slices.Equal(got, want) {
					t.Fatalf("selected %v, want %v", got, want)
				}
			})
		}
	}
}

// A bd that does not know a filter must fail the read. An empty answer would
// read as a store with nothing due, or as a job with no other runs.
func TestRetentionDueReadThroughBdFailsOnAnUnknownFilter(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	var rows []beads.Bead
	for i := range 12 {
		at := cutoff.Add(-time.Duration(i+1) * time.Hour)
		rows = append(rows, beads.Bead{
			ID: fmt.Sprintf("run-%02d", i), Title: "order:job", Status: "closed", CreatedAt: at, UpdatedAt: at,
			Labels: []string{labelOrderTracking, "order-run:job"}, Ephemeral: true,
		})
	}
	for _, filter := range []string{"--updated-before", "updated<", "--exclude-label"} {
		t.Run(filter, func(t *testing.T) {
			bd := beadstest.NewBDStandIn(rows)
			refused := false
			store := NewStore(beads.OrdersStore{Store: beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
				if strings.Contains(strings.Join(args, " "), filter) {
					refused = true
					return nil, errors.New("exit status 1: Error: unknown flag or field: " + filter)
				}
				return bd.Run(dir, name, args...)
			})})
			runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
			if !refused {
				t.Fatalf("the read never asked bd with %s", filter)
			}
			if err == nil || len(runs) != 0 {
				t.Fatalf("got %d runs and error %v, want no runs and an error", len(runs), err)
			}
		})
	}
}

// Without the answer that proves each ID to be in one plane only, the read asks
// for the whole history as before. The selection stays the same.
func TestRetentionDueReadThroughBdWithoutSQLReadsTheWholeHistory(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	rows := bdRetentionRows(now, cutoff, 200, 5)
	for name, answer := range map[string]func() ([]byte, error){
		"embedded mode": func() ([]byte, error) {
			return nil, errors.New("exit status 1: Error: 'bd sql' is not yet supported in embedded mode")
		},
		"query error": func() ([]byte, error) {
			return nil, errors.New("exit status 1: Error: query error: table not found: wisps")
		},
		"no answer": func() ([]byte, error) { return nil, nil },
		"null":      func() ([]byte, error) { return []byte("null"), nil },
		"a status":  func() ([]byte, error) { return []byte(`{"status":"OK"}`), nil },
	} {
		t.Run(name, func(t *testing.T) {
			bd := beadstest.NewBDStandIn(rows)
			store := NewStore(beads.OrdersStore{Store: beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
				if args[0] == "sql" {
					return answer()
				}
				return bd.Run(dir, name, args...)
			})})
			runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != len(rows) {
				t.Errorf("read %d runs, want all %d", len(runs), len(rows))
			}
			got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, 10, nil))
			if want := []string{"due-00000", "due-00001", "due-00002", "due-00003", "due-00004"}; !slices.Equal(got, want) {
				t.Fatalf("selected %v, want %v", got, want)
			}
		})
	}
}

// bd splits a label flag at its commas, so bd list cannot name this job. The
// floor read must then still find the runs that bd query finds.
func TestRetentionDueReadThroughBdCountsRunsOfAJobWithACommaInItsName(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	var rows []beads.Bead
	add := func(id string, at time.Time) {
		rows = append(rows, beads.Bead{
			ID: id, Title: "order:nightly,full", Status: "closed", CreatedAt: at, UpdatedAt: at, Ephemeral: true,
			Labels: []string{labelOrderTracking, "order-run:nightly,full"},
		})
	}
	for i := range 12 {
		add(fmt.Sprintf("young-%02d", i), now.Add(-time.Duration(i)*time.Hour))
	}
	for i := range 2 {
		add(fmt.Sprintf("due-%d", i), cutoff.Add(-time.Duration(i+1)*time.Hour))
	}
	store, _ := bdRetentionStore(t, rows)
	runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
	if err != nil {
		t.Fatal(err)
	}
	got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, 10, nil))
	if want := []string{"due-0", "due-1"}; !slices.Equal(got, want) {
		t.Fatalf("selected %v, want %v: twelve young runs fill the floor", got, want)
	}
}

// A replicated merge can leave one ID in both of bd's planes, with two different
// copies. A filter or a limit then changes which copy bd answers with, and the
// due read must still judge the one a whole read judges.
func TestRetentionDueReadThroughBdJudgesTheCopyOfAWholeRead(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	run := func(id string, updated time.Time, priority int, labels ...string) beads.Bead {
		return beads.Bead{
			ID: id, Title: "order:job", Status: "closed", Type: "task", NoHistory: true, Priority: &priority,
			CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: updated, Labels: append([]string{labelOrderTracking}, labels...),
		}
	}
	const label = "order-run:job"
	runs := func(prefix string, n int, newest time.Time, labels ...string) []beads.Bead {
		rows := make([]beads.Bead, n)
		for i := range rows {
			rows[i] = run(fmt.Sprintf("%s-%02d", prefix, i), newest.Add(-time.Duration(i)*time.Second), 2, labels...)
		}
		return rows
	}
	due := func(n int) []beads.Bead { return runs("due", n, cutoff.Add(-time.Minute), label) }
	roots := func(n int) []beads.Bead {
		rows := make([]beads.Bead, n)
		for i := range rows {
			rows[i] = run(fmt.Sprintf("root-%d", i), now, 0)
			rows[i].Title, rows[i].Labels = "root", []string{label}
		}
		return rows
	}
	message := func(b beads.Bead) beads.Bead {
		b.Type, b.NoHistory = "message", false
		return b
	}
	ephemeral := func(b beads.Bead) beads.Bead {
		b.Ephemeral, b.NoHistory = true, false
		return b
	}

	for _, tc := range []struct {
		name string
		rows []beads.Bead // Of two rows with one ID, the last is the wisp copy.
		want []string
	}{
		{
			// The date hides the young wisp copy from bd.
			name: "old copy of a young run",
			rows: slices.Concat(runs("young", 10, now, label), due(1), []beads.Bead{run("both", cutoff.Add(-time.Hour), 2, label), run("both", now, 2, label)}),
			want: []string{"due-00"},
		},
		{
			// The young wisp copy is the tenth young run.
			name: "young copy counts for the floor",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{run("both", cutoff.Add(-time.Hour), 2, label), run("both", now, 2, label)}),
			want: []string{"due-00", "due-01"},
		},
		{
			// The limit of the floor read cuts between the two copies.
			name: "limit hides the old wisp copy",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{run("both", now, 0, label), run("both", cutoff.Add(-time.Hour), 4, label)}),
			want: []string{"due-01", "both"},
		},
		{
			// The wisp copy is another job's run, so nine young runs are left.
			name: "limit hides a wisp copy of another job",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{run("both", now, 0, label), run("both", now, 4, "order-run:another", label)}),
			want: []string{"due-01"},
		},
		{
			// bd reads the label of this job as two others, which only the
			// issues copy carries. Nine young runs are left.
			name: "job label that bd list cannot name",
			rows: oddJobRows(now, cutoff, ",x", "order-run:", "x"),
			want: []string{"due-01"},
		},
		{
			name: "job label that bd list trims",
			rows: oddJobRows(now, cutoff, " ", "order-run:"),
			want: []string{"due-01"},
		},
		{
			// gc lets an ephemeral row of bd query win over the row of bd list,
			// and in bd's direct mode that row can come from the issues plane.
			name: "young ephemeral issues copy",
			rows: slices.Concat(runs("young", 10, now, label), []beads.Bead{ephemeral(run("both", now, 2, label)), run("both", cutoff.Add(-time.Hour), 2, label)}),
			want: nil,
		},
		{
			name: "ephemeral issues copy of another job, wisp copy without a label",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{ephemeral(run("both", now, 2, "order-run:other")), run("both", now, 2)}),
			want: []string{"due-01"},
		},
		{
			name: "ephemeral issues copy of another job",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{ephemeral(run("both", now, 2, "order-run:other")), run("both", now, 2, label)}),
			want: []string{"due-01"},
		},
		{
			// bd leaves such a type out of a list that does not ask for it.
			name: "old issues copy of an infra type",
			rows: slices.Concat(runs("young", 10, now, label), due(1), []beads.Bead{message(run("both", cutoff.Add(-time.Hour), 2, label)), run("both", now, 2, label)}),
			want: []string{"due-00"},
		},
		{
			// The pairs are no runs, so only the length of bd's answer tells that
			// it left rows behind.
			name: "roots in both planes shorten a floor read that has more rows",
			rows: slices.Concat(roots(5), roots(5), runs("young", 10, now, label), due(2)),
			want: []string{"due-00", "due-01"},
		},
		{
			// Each collapsed pair makes bd's answer shorter than its limit.
			name: "pairs shorten a floor read that has more rows",
			rows: slices.Concat(runs("young", 9, now, label), runs("young", 9, now, label), due(2), runs("late", 3, now, label)),
			want: []string{"due-00", "due-01"},
		},
		{
			// The excluded label is on the wisp copy alone.
			name: "excluded label hides the wisp copy",
			rows: slices.Concat(runs("young", 9, now, label), due(2), []beads.Bead{
				run("both", now, 2), run("both", now, 2, "order-run:other"),
			}, runs("other", 50, now, "order-run:other")),
			want: []string{"due-01"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, whole := bdRetentionSelections(t, t.TempDir(), tc.rows, cutoff, 10)
			if !slices.Equal(whole, tc.want) {
				t.Fatalf("a whole read selects %v, want %v (test setup wrong)", whole, tc.want)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("selected %v, want %v", got, tc.want)
			}
		})
	}
}

// oddJobRows returns nine young runs and two due runs of job, and a run in both
// planes: its issues copy also carries extra and belongs to job, its wisp copy to
// another job.
func oddJobRows(now, cutoff time.Time, job string, extra ...string) []beads.Bead {
	row := func(id, job string, at time.Time, wisp bool, extra ...string) beads.Bead {
		return beads.Bead{
			ID: id, Title: "order:" + job, Status: "closed", Type: "task", Ephemeral: wisp, CreatedAt: at, UpdatedAt: at,
			Labels: append([]string{labelOrderTracking, labelOrderRunPrefix + job}, extra...),
		}
	}
	var rows []beads.Bead
	for i := range 9 {
		rows = append(rows, row(fmt.Sprintf("young-%02d", i), job, now.Add(-time.Duration(i+1)*time.Hour), true))
	}
	for i := range 2 {
		rows = append(rows, row(fmt.Sprintf("due-%02d", i), job, cutoff.Add(-time.Duration(i+1)*time.Hour), true))
	}
	other := row("both", "other", now, false)
	other.NoHistory = true
	return append(rows, row("both", job, now, false, extra...), other)
}

// A copy of a run can come or go between any two bd commands of a pass. The pass
// then selects what a whole read selects before the change or after it.
func TestRetentionDueReadThroughBdWhileACopyComesOrGoes(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	run := func(id, job string, updated time.Time, priority int) beads.Bead {
		return beads.Bead{
			ID: id, Title: "order:" + job, Status: "closed", Type: "task", NoHistory: true, Priority: &priority,
			CreatedAt: cutoff.Add(-time.Hour), UpdatedAt: updated, Labels: []string{labelOrderTracking, "order-run:job"},
		}
	}
	other := run("both", "job", now, 4)
	other.Labels = []string{labelOrderTracking, "order-run:another", "order-run:job"}
	unlabeled := run("both", "job", now, 0)
	unlabeled.Labels = unlabeled.Labels[:1]
	elsewhere := run("both", "elsewhere", now, 0)
	elsewhere.Labels = []string{labelOrderTracking, "order-run:elsewhere"}
	for _, tc := range []struct {
		name          string
		young         int
		issues, wisps beads.Bead // The two copies of one run.
	}{
		{"old issues copy, young wisp copy", 10, run("both", "job", cutoff.Add(-time.Hour), 2), run("both", "job", now, 2)},
		{"issues copy counts for the floor, wisp copy of another job", 9, run("both", "job", now, 0), other},
		{"issues copy without a label, wisp copy of another job", 9, unlabeled, elsewhere},
	} {
		var rows []beads.Bead
		for i := range tc.young {
			rows = append(rows, run(fmt.Sprintf("young-%02d", i), "job", now.Add(-time.Duration(i+1)*time.Minute), 2))
		}
		for i := range 2 {
			rows = append(rows, run(fmt.Sprintf("due-%02d", i), "job", cutoff.Add(-time.Duration(i+1)*time.Minute), 2))
		}
		stores := map[string][]beads.Bead{
			"both copies": slices.Concat(rows, []beads.Bead{tc.issues, tc.wisps}),
			"issues copy": slices.Concat(rows, []beads.Bead{tc.issues}),
			"wisp copy":   slices.Concat(rows, []beads.Bead{tc.wisps}),
		}
		for _, change := range [][2]string{
			{"both copies", "wisp copy"}, {"both copies", "issues copy"}, {"wisp copy", "both copies"}, {"issues copy", "both copies"},
		} {
			t.Run(fmt.Sprintf("%s/%s then %s", tc.name, change[0], change[1]), func(t *testing.T) {
				_, before := bdRetentionSelections(t, t.TempDir(), stores[change[0]], cutoff, 10)
				_, after := bdRetentionSelections(t, t.TempDir(), stores[change[1]], cutoff, 10)
				for commands, moment := 1, 0; moment <= commands; moment++ {
					first, second := beadstest.NewBDStandIn(stores[change[0]]), beadstest.NewBDStandIn(stores[change[1]])
					commands = 0
					store := NewStore(beads.OrdersStore{Store: beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
						commands++
						if commands <= moment {
							return first.Run(dir, name, args...)
						}
						return second.Run(dir, name, args...)
					})})
					runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
					if err != nil {
						t.Fatal(err)
					}
					got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, 10, nil))
					if !slices.Equal(got, before) && !slices.Equal(got, after) {
						t.Errorf("change after command %d of %d: selected %v, want %v or %v", moment, commands, got, before, after)
					}
				}
			})
		}
	}
}

// bd list cannot name the label of these jobs, so their floor finds no young run
// that bd query does not find. That keeps more runs than a whole read would. A
// cheaper read must not start to delete them.
func TestRetentionDueReadThroughBdDeletesNoMoreOfAJobBdCannotName(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	for _, tc := range []struct {
		job, wantErr string
		want         []string
	}{
		{job: "job", want: []string{"due-00", "due-01", "due-02", "due-03", "due-04", "due-05", "due-06", "due-07", "due-08", "due-09", "due-10", "due-11"}},
		{job: "nightly,full", want: []string{"due-10", "due-11"}},
		{job: "padded ", want: []string{"due-10", "due-11"}},
		{job: `"quoted"`, wantErr: "invalid argument"},
	} {
		for _, sql := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/sql_%v", tc.job, sql), func(t *testing.T) {
				var rows []beads.Bead
				add := func(id, job string, at time.Time) {
					rows = append(rows, beads.Bead{
						ID: id, Title: "order:" + job, Status: "closed", CreatedAt: at, UpdatedAt: at, NoHistory: true,
						Labels: []string{labelOrderTracking, labelOrderRunPrefix + job},
					})
				}
				for i := range 12 {
					add(fmt.Sprintf("young-%02d", i), tc.job, now.Add(-time.Duration(i)*time.Hour))
					add(fmt.Sprintf("due-%02d", i), tc.job, cutoff.Add(-time.Duration(i+1)*time.Hour))
				}
				// bd cuts the floor of this job, which asks for the proof.
				add("other-young", "other", now)
				add("other-due", "other", cutoff.Add(-time.Hour))
				bd := beadstest.NewBDStandIn(rows)
				store := NewStore(beads.OrdersStore{Store: beads.NewBdStore(t.TempDir(), func(dir, name string, args ...string) ([]byte, error) {
					if args[0] == "sql" && !sql {
						return nil, errors.New("exit status 1: Error: 'bd sql' is not yet supported in embedded mode")
					}
					return bd.Run(dir, name, args...)
				})})
				runs, err := store.ClosedRunsForRetentionDueContext(context.Background(), RetentionReadOptions{Cutoff: cutoff, RetainLast: 10})
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(runs) != 0 {
						t.Fatalf("got %d runs and error %v, want bd's refusal", len(runs), err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := runIDs(SelectRetentionEligibleRuns(runs, cutoff, 10, nil)); !slices.Equal(got, tc.want) {
					t.Fatalf("selected %v, want %v", got, tc.want)
				}
			})
		}
	}
}

// Random stores with runs in both planes: the due read selects what a whole read
// selects, to the row. It may keep a run more when the two copies of a run differ
// in their labels too, since bd may answer one question with one copy and the next
// with the other, and for a job that bd list cannot name. It must never select one
// more.
func TestRetentionDueReadThroughBdParityWithRunsInBothPlanes(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-7 * 24 * time.Hour)
	names := []string{"alpha", "beta", "gamma:rig:x", "a,b", ",x", "pad "}
	dir := t.TempDir()
	rng := rand.New(rand.NewSource(retentionParitySeed))
	differ, selected := 0, 0
	for trial := range 400 {
		// In some stores no wisp is ephemeral, as with gc's own order records.
		sameLabels, noHistory, use := trial%2 == 0, trial%3 == 0, names[:3+trial%4]
		var rows []beads.Bead
		row := func(id string) beads.Bead {
			name, priority := use[rng.Intn(len(use))], rng.Intn(4)
			at := cutoff.Add(time.Duration(rng.Intn(120)-60) * time.Minute)
			b := beads.Bead{
				ID: id, Title: "order:" + name, Status: "closed", Type: "task", Priority: &priority, CreatedAt: at, UpdatedAt: at,
				Ephemeral: rng.Intn(3) == 0, Labels: []string{labelOrderTracking, "order-run:" + name},
			}
			switch rng.Intn(8) {
			case 0:
				b.Labels = b.Labels[:1]
			case 1:
				b.Labels = b.Labels[1:]
			case 2:
				b.Status = "open"
			case 3:
				b.UpdatedAt = now
			}
			return b
		}
		for i := range 5 + rng.Intn(60) {
			id := fmt.Sprintf("run-%03d", i)
			rows = append(rows, row(id))
			only := &rows[len(rows)-1]
			if noHistory {
				only.Ephemeral, only.NoHistory = false, true
			}
			if rng.Intn(4) == 0 {
				only.Ephemeral, only.NoHistory = rng.Intn(2) == 0, false
				other := row(id)
				if sameLabels {
					other.Title, other.Labels = rows[len(rows)-1].Title, rows[len(rows)-1].Labels
				}
				if noHistory {
					other.Ephemeral, other.NoHistory = false, true
				}
				rows = append(rows, other)
				differ++
			}
		}
		retainLast := rng.Intn(12)
		got, whole := bdRetentionSelections(t, dir, rows, cutoff, retainLast)
		if sameLabels && len(use) == 3 && !slices.Equal(got, whole) {
			t.Fatalf("trial %d, keep %d: selected %v, a whole read selects %v", trial, retainLast, got, whole)
		}
		for _, id := range got {
			if !slices.Contains(whole, id) {
				t.Fatalf("trial %d, keep %d: selected %s, which a whole read keeps", trial, retainLast, id)
			}
		}
		selected += len(got)
	}
	if differ == 0 || selected == 0 {
		t.Fatalf("%d runs sat in both planes and %d were selected, want some of each", differ, selected)
	}
}

// bdRetentionSelections returns the runs selected from the due read of a store
// behind bd and from a whole read of it.
func bdRetentionSelections(t *testing.T, dir string, rows []beads.Bead, cutoff time.Time, retainLast int) (due, whole []string) {
	t.Helper()
	store := NewStore(beads.OrdersStore{Store: beads.NewBdStore(dir, beadstest.NewBDStandIn(rows).Run)})
	selected := func(runs []OrderRun, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return runIDs(SelectRetentionEligibleRuns(runs, cutoff, retainLast, nil))
	}
	return selected(store.ClosedRunsForRetentionDue(RetentionReadOptions{Cutoff: cutoff, RetainLast: retainLast})),
		selected(store.ClosedRunsForRetention())
}
