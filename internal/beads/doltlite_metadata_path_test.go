//go:build gascity_native_beads

package beads

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func TestDoltliteMetadataPathPagesPreserveLegacyAndDurableWisps(t *testing.T) {
	store, closeStore := newTestDoltliteReadStore(t)
	defer closeStore()
	writer := openTestDoltliteWriter(t, store.db)
	defer writer.Close() //nolint:errcheck
	for i := 0; i < 520; i++ {
		table, labels, deps := "issues", "labels", "dependencies"
		if i%2 == 1 {
			table, labels, deps = "wisps", "wisp_labels", "wisp_dependencies"
		}
		insertTestDoltliteIssue(t, writer, table, labels, deps, testDoltliteIssue{ID: fmt.Sprintf("owner-%04d", i), Title: "owner", IssueType: "session", Status: "closed", Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "./retired/../shared", "template": "removed"}, NoHistory: i%2 == 1})
	}
	// A row outside this leg must not shadow its durable wisp owner.
	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{ID: "collision", Title: "unrelated", IssueType: "task", Status: "closed"})
	insertTestDoltliteIssue(t, writer, "wisps", "wisp_labels", "wisp_dependencies", testDoltliteIssue{ID: "collision", Title: "owner", IssueType: "session", Status: "closed", Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared"}, NoHistory: true})
	for _, q := range []MetadataPathQuery{{Type: "session"}, {Label: "gc:session"}} {
		q.Keys = []string{"gc.work_dir", "work_dir"}
		q.BaseDir = "/city"
		q.Paths = []string{"/city/shared"}
		count := 0
		for pages := 0; ; pages++ {
			if pages > 4 {
				t.Fatal("paging did not finish")
			}
			page, err := store.ReadMetadataPathPage(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Beads) > 256 {
				t.Fatal("page exceeds cap")
			}
			count += len(page.Beads)
			if page.Complete {
				break
			}
			q.Cursor = page.Next
		}
		if count != 521 {
			t.Fatalf("owners=%d want 521", count)
		}
	}
}

func TestDoltliteMetadataLedgerCrossLegCollisionWithoutCanonicalLabel(t *testing.T) {
	store, closeStore := newTestDoltliteReadStore(t)
	defer closeStore()
	writer := openTestDoltliteWriter(t, store.db)
	defer writer.Close() //nolint:errcheck
	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{ID: "collision", Title: "stale", IssueType: "task", Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "old", "template": "stale"}})
	insertTestDoltliteIssue(t, writer, "wisps", "wisp_labels", "wisp_dependencies", testDoltliteIssue{ID: "collision", Title: "canonical", IssueType: "session", NoHistory: true, Metadata: map[string]string{"work_dir": "actual", "template": "canonical"}})
	if _, err := writer.Exec("UPDATE issues SET issue_type='' WHERE id='collision'"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query MetadataPathQuery
		want  string
	}{{MetadataPathQuery{Label: "gc:session", UntypedOnly: true}, "stale"}, {MetadataPathQuery{Type: "session"}, "canonical"}} {
		q := tc.query
		q.Keys, q.BaseDir, q.Paths = []string{"work_dir"}, "/city", []string{"/city/old", "/city/actual"}
		query := metadataPathLedgerSQL(q, metadataPathCursor{}, true, []metadataPathTable{{"wisps", "wisp_labels", "COALESCE(i.ephemeral,0)"}, {"issues", "labels", "COALESCE(i.ephemeral,0)"}})
		rows, err := store.db.QueryContext(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		page, err := readMetadataPathSQLRows(q, rows, metadataPathCursor{}, nil)
		_ = rows.Close()
		if err != nil || !page.Complete || len(page.Beads) != 1 || page.Beads[0].Metadata["template"] != tc.want {
			t.Fatalf("query=%+v page=%+v err=%v; want %s", q, page, err, tc.want)
		}
	}
}

func TestDoltliteMetadataLedgerPagesResolveCanonicalCollisionsBeforeLimit(t *testing.T) {
	store, closeStore := newTestDoltliteReadStore(t)
	defer closeStore()
	writer := openTestDoltliteWriter(t, store.db)
	defer writer.Close() //nolint:errcheck
	now := time.Now().UTC()
	for i := 0; i < 257; i++ {
		insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{ID: fmt.Sprintf("owner-%04d", i), Title: "owner", IssueType: "session", Status: "closed", CreatedAt: now.Add(-time.Duration(i) * time.Second), Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared"}})
	}
	// A much older canonical wisp must not move the cursor past unread issues.
	insertTestDoltliteIssue(t, writer, "wisps", "wisp_labels", "wisp_dependencies", testDoltliteIssue{ID: "owner-0000", Title: "canonical", IssueType: "session", Status: "closed", CreatedAt: now.Add(-time.Hour), NoHistory: true, Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared", "canonical": "yes"}})
	insertTestDoltliteIssue(t, writer, "wisps", "wisp_labels", "wisp_dependencies", testDoltliteIssue{ID: "ephemeral", Title: "ephemeral", IssueType: "session", Status: "closed", Ephemeral: true, Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared"}})
	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{ID: "repairable", Title: "untyped owner", IssueType: "task", Status: "closed", Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared"}})
	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{ID: "repairable-null", Title: "null type owner", IssueType: "task", Status: "closed", Labels: []string{"gc:session"}, Metadata: map[string]string{"work_dir": "shared"}})
	// Restricting the label leg must not resurrect the stale untyped copy of
	// the typed canonical wisp. The independent repairable row remains visible.
	if _, err := writer.Exec("UPDATE issues SET issue_type='' WHERE id IN ('repairable', 'owner-0000')"); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec("UPDATE issues SET issue_type=NULL WHERE id='repairable-null'"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []MetadataPathQuery{{Type: "session"}, {Label: "gc:session"}, {Type: "session", IncludeEphemeral: true}, {Label: "gc:session", IncludeEphemeral: true}, {Label: "gc:session", UntypedOnly: true}} {
		q.Keys, q.BaseDir, q.Paths = []string{"work_dir"}, "/city", []string{"/city/shared"}
		seen := map[string]Bead{}
		for pageNum := 0; ; pageNum++ {
			if pageNum > 2 {
				t.Fatal("paging did not finish")
			}
			cursor, err := decodeMetadataPathCursor(q.Cursor)
			if err != nil {
				t.Fatal(err)
			}
			query := metadataPathLedgerSQL(q, cursor, true, []metadataPathTable{{"wisps", "wisp_labels", "COALESCE(i.ephemeral,0)"}, {"issues", "labels", "COALESCE(i.ephemeral,0)"}})
			rows, err := store.db.QueryContext(context.Background(), query)
			if err != nil {
				t.Fatal(err)
			}
			page, err := readMetadataPathSQLRows(q, rows, cursor, nil)
			_ = rows.Close()
			if err != nil {
				t.Fatal(err)
			}
			if q.UntypedOnly && !page.Complete {
				t.Fatal("typed rows consumed the repairable backing page")
			}
			for _, b := range page.Beads {
				if _, exists := seen[b.ID]; exists {
					t.Fatalf("duplicate %s", b.ID)
				}
				seen[b.ID] = b
			}
			if page.Complete {
				break
			}
			q.Cursor = page.Next
		}
		if q.UntypedOnly {
			if len(seen) != 2 || seen["repairable"].ID == "" || seen["repairable-null"].ID == "" {
				t.Fatalf("repairable owners=%v; typed canonical row must still shadow its stale untyped copy", seen)
			}
			continue
		}
		want := 257
		if q.Label != "" {
			want += 2
		}
		if q.IncludeEphemeral {
			want++
			if !seen["ephemeral"].Ephemeral {
				t.Fatal("ephemeral owner lost")
			}
		}
		if len(seen) != want || seen["owner-0000"].Metadata["canonical"] != "yes" || seen["owner-0256"].ID == "" {
			t.Fatalf("canonical ownership incomplete: %d owners, first=%+v, last=%+v", len(seen), seen["owner-0000"], seen["owner-0256"])
		}
	}
}

func TestDoltliteEmptyTypeMatchesNullIssueTypeAndIDsFilter(t *testing.T) {
	store, closeStore := newTestDoltliteReadStore(t)
	defer closeStore()
	writer := openTestDoltliteWriter(t, store.db)
	defer writer.Close() //nolint:errcheck

	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{
		ID:        "null-issue-1",
		Title:     "legacy null issue",
		IssueType: "task",
		Status:    "open",
		Labels:    []string{"gc:session"},
		Metadata:  map[string]string{"session_name": "null-legacy"},
	})
	insertTestDoltliteIssue(t, writer, "wisps", "wisp_labels", "wisp_dependencies", testDoltliteIssue{
		ID:        "null-wisp-1",
		Title:     "legacy null wisp",
		IssueType: "task",
		Status:    "open",
		Ephemeral: true,
		Labels:    []string{"gc:session"},
		Metadata:  map[string]string{"session_name": "null-wisp"},
	})
	insertTestDoltliteIssue(t, writer, "issues", "labels", "dependencies", testDoltliteIssue{
		ID:        "other-issue-1",
		Title:     "unrelated issue",
		IssueType: "task",
		Status:    "open",
		Metadata:  map[string]string{"session_name": "other"},
	})
	if _, err := writer.Exec("UPDATE issues SET issue_type=NULL WHERE id='null-issue-1'"); err != nil {
		t.Fatalf("UPDATE issues NULL: %v", err)
	}
	if _, err := writer.Exec("UPDATE wisps SET issue_type=NULL WHERE id='null-wisp-1'"); err != nil {
		t.Fatalf("UPDATE wisps NULL: %v", err)
	}

	gotIssue, err := store.List(ListQuery{
		Status:    "open",
		EmptyType: true,
		Label:     "gc:session",
		TierMode:  TierBoth,
		Metadata:  map[string]string{"session_name": "null-legacy"},
	})
	if err != nil {
		t.Fatalf("List(EmptyType, null-legacy): %v", err)
	}
	if len(gotIssue) != 1 || gotIssue[0].ID != "null-issue-1" {
		t.Fatalf("List(EmptyType, null-legacy) = %+v, want [null-issue-1]", gotIssue)
	}

	gotWisp, err := store.List(ListQuery{
		Status:    "open",
		EmptyType: true,
		Label:     "gc:session",
		TierMode:  TierBoth,
		Metadata:  map[string]string{"session_name": "null-wisp"},
	})
	if err != nil {
		t.Fatalf("List(EmptyType, null-wisp): %v", err)
	}
	if len(gotWisp) != 1 || gotWisp[0].ID != "null-wisp-1" {
		t.Fatalf("List(EmptyType, null-wisp) = %+v, want [null-wisp-1]", gotWisp)
	}

	count, err := store.Count(context.Background(), ListQuery{
		Status:    "open",
		EmptyType: true,
		Label:     "gc:session",
		TierMode:  TierIssues,
	})
	if err != nil {
		t.Fatalf("Count(EmptyType): %v", err)
	}
	if count != 1 {
		t.Fatalf("Count(EmptyType) = %d, want 1 (NULL issue_type included)", count)
	}

	byID, err := store.List(ListQuery{
		IDs:           []string{"null-issue-1"},
		IncludeClosed: true,
		TierMode:      TierBoth,
	})
	if err != nil {
		t.Fatalf("List(IDs): %v", err)
	}
	if len(byID) != 1 || byID[0].ID != "null-issue-1" {
		t.Fatalf("List(IDs=[null-issue-1]) = %+v, want only [null-issue-1]", byID)
	}
}
