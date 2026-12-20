//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestRetentionDoltWispPrecedence(t *testing.T) {
	dolt, err := exec.LookPath("dolt")
	if err != nil {
		t.Skip("dolt not found")
	}
	home, dir := doltIdentityHomeDir(t), t.TempDir()
	runner := beads.ExecCommandRunnerWithExactEnvContext(t.Context(), map[string]string{
		"HOME": home, "DOLT_ROOT_PATH": home,
	})
	run := func(args ...string) []byte {
		t.Helper()
		out, err := runner(dir, dolt, args...)
		if err != nil {
			t.Fatalf("dolt %s: %v", args[0], err)
		}
		return out
	}
	run("config", "--global", "--add", "metrics.disabled", "true")
	run("init", "--name=Test", "--email=test@example.com")
	run("sql", "-q", `
CREATE TABLE issues (id VARCHAR(64) PRIMARY KEY, title TEXT, status TEXT, created_at DATETIME, updated_at DATETIME);
CREATE TABLE wisps LIKE issues;
CREATE TABLE labels (issue_id VARCHAR(64), label VARCHAR(64), PRIMARY KEY (issue_id, label));
CREATE TABLE wisp_labels LIKE labels;
INSERT INTO issues VALUES
 ('a', 'order:sample', 'closed', '2026-01-01', '2026-01-01'),
 ('b', 'order:sample', 'closed', '2026-01-01', '2026-01-01'),
 ('c', 'order:stale', 'closed', '2026-01-01', '2026-01-01');
INSERT INTO labels SELECT id, 'order-tracking' FROM issues;
INSERT INTO wisps VALUES
 ('a', 'order:sample', 'open', '2026-01-02', '2026-01-02'),
 ('b', 'order:sample', 'closed', '2026-01-02', '2026-01-02'),
 ('c', 'order:sample', 'closed', '2026-01-02', '2026-01-02');
INSERT INTO wisp_labels VALUES ('a', 'order-tracking'), ('c', 'order-tracking');`)

	var deleted []string
	store := beads.NewBdStore(dir, func(_, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "sql":
			// Execute the exact query sent to bd and unwrap Dolt's result envelope.
			var result struct {
				Rows json.RawMessage `json:"rows"`
			}
			err := json.Unmarshal(run("sql", "-r", "json", "-q", args[1]), &result)
			return result.Rows, err
		case "dep", "list", "query":
			return []byte("[]"), nil // No descendants.
		case "show":
			id := args[len(args)-1]
			status := "closed"
			if id == "a" {
				status = "open"
			}
			return json.Marshal([]beads.Bead{{ID: id, Status: status, Ephemeral: true}})
		case "delete":
			deleted = append(deleted, args[len(args)-1])
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected command %v", args)
		}
	})

	page, err := store.ReadClosedLabelPage(labelOrderTracking, "", 256)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != "c" || page[0].Title != "order:sample" || page[0].CreatedAt.Day() != 2 {
		var ids []string
		for _, row := range page {
			ids = append(ids, row.ID)
		}
		t.Errorf("want only the closed labelled wisp c with its canonical values, got IDs %v", ids)
	}

	// Fill the retention floor so all three stale copies would otherwise be
	// old enough to reach deletion. The closed wisp is the positive control.
	var recent []string
	for i := range 10 {
		recent = append(recent, fmt.Sprintf("('recent-%d', 'order:sample', 'closed', '2026-01-19', '2026-01-19')", i))
	}
	run("sql", "-q", "INSERT INTO issues VALUES "+strings.Join(recent, ",")+
		"; INSERT INTO labels SELECT id, 'order-tracking' FROM issues WHERE id LIKE 'recent-%';")
	now := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	policy := orderTrackingRetentionPolicy{retainLast: 10, deleteAfterClose: 7 * 24 * time.Hour}
	n, err := sweepClosedOrderTrackingRetentionBounded(store, now, policy, nil, 100)
	if err != nil || n != 1 || !slices.Equal(deleted, []string{"c"}) {
		t.Errorf("sweep count=%d delete attempts=%v err=%v, want only c", n, deleted, err)
	}
}
