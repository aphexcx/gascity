//go:build integration

package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestRetentionKeepsOtherRecordAgainstRealBd puts ids into both tables of a
// throwaway bd store: an old closed copy in issues beside another record in
// wisps. bd delete takes the wisps record, so a sweep that trusts the closed
// copy deletes a record it never read.
func TestRetentionKeepsOtherRecordAgainstRealBd(t *testing.T) {
	bdPath := requireBlockedRepairTools(t)
	dir, run := newEmbeddedBdWorkspace(t, bdPath, "rt")
	db := embeddedDoltDir(t, dir)
	sql := func(t *testing.T, statements ...string) string {
		t.Helper()
		out, err := run(db, "dolt", "sql", "-r", "csv", "-q", strings.Join(statements, ";\n"))
		if err != nil {
			t.Fatalf("dolt sql: %v\n%s", err, out)
		}
		return strings.Join(strings.Fields(string(out)), " ")
	}

	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	const recent, expired = "2026-01-19", "2025-12-20"
	row := func(table, labelTable, id, status, at string, ephemeral bool, labels ...string) []string {
		statements := []string{fmt.Sprintf(
			"INSERT INTO %s (id,title,description,design,acceptance_criteria,notes,status,priority,issue_type,created_at,updated_at,ephemeral,metadata)"+
				" VALUES ('%s','order:sample','','','','','%s',2,'task','%s','%s',%t,'{}')", table, id, status, at, at, ephemeral)}
		for _, label := range labels {
			statements = append(statements, fmt.Sprintf("INSERT INTO %s (issue_id,label) VALUES ('%s','%s')", labelTable, id, label))
		}
		return statements
	}
	tracked := []string{labelOrderTracking, "order-run:sample"}
	plant := []string{"DELETE FROM labels", "DELETE FROM wisp_labels", "DELETE FROM issues", "DELETE FROM wisps"}
	for i := range minClosedOrderTrackingRetained {
		plant = append(plant, row("issues", "labels", fmt.Sprintf("rt-recent%d", i), "closed", recent, false, tracked...)...)
	}
	for _, id := range []string{"rt-expired", "rt-open", "rt-nohistory", "rt-recentwisp", "rt-unlabeled"} {
		plant = append(plant, row("issues", "labels", id, "closed", expired, false, tracked...)...)
	}
	plant = append(plant, row("wisps", "wisp_labels", "rt-open", "open", recent, true, tracked...)...)
	plant = append(plant, row("wisps", "wisp_labels", "rt-nohistory", "in_progress", recent, false, tracked...)...)
	plant = append(plant, row("wisps", "wisp_labels", "rt-recentwisp", "closed", recent, true, tracked...)...)
	plant = append(plant, row("wisps", "wisp_labels", "rt-unlabeled", "closed", recent, true)...)

	policy := orderTrackingRetentionPolicy{retainLast: minClosedOrderTrackingRetained, deleteAfterClose: 7 * 24 * time.Hour}
	for name, sweep := range map[string]func(beads.Store) (int, error){
		"lane": func(s beads.Store) (int, error) {
			return sweepClosedOrderTrackingRetentionBounded(s, now, policy, nil, 100)
		},
		"manual": func(s beads.Store) (int, error) { return sweepClosedOrderTrackingRetention(s, now, policy, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			sql(t, plant...)
			if deleted, err := sweep(beads.NewBdStore(dir, run)); err != nil || deleted != 1 {
				t.Errorf("deleted = %d, err = %v, want only rt-expired", deleted, err)
			}
			if got, want := sql(t, "SELECT id FROM wisps ORDER BY id"), "id rt-nohistory rt-open rt-recentwisp rt-unlabeled"; got != want {
				t.Errorf("wisps after the sweep: %q, want %q", got, want)
			}
			if got := sql(t, "SELECT COUNT(*) AS n FROM issues WHERE id = 'rt-expired'"); got != "n 0" {
				t.Errorf("rt-expired, an expired run with no other record, was kept: %q", got)
			}
		})
	}
}
