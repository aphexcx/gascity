//go:build integration

package beads

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

func TestNativeExactPagesCanonicalTiersAgainstRealDolt(t *testing.T) {
	port := startTestDoltServer(t)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "BEADS_") {
			t.Setenv(key, "")
		}
	}
	for key, value := range map[string]string{
		"BEADS_DOLT_SERVER_HOST": "127.0.0.1", "BEADS_DOLT_SERVER_PORT": strconv.Itoa(port),
		"BEADS_DOLT_SERVER_DATABASE": "beads", "BEADS_DOLT_SERVER_USER": "root",
		"BEADS_DOLT_AUTO_START": "0", "BEADS_DOLT_SERVER_MODE": "1",
	} {
		t.Setenv(key, value)
	}
	dir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"backend":"dolt","database":"beads","dolt_database":"beads","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":%d}`, port)
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	storage, err := beadslib.OpenFromConfig(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := storage.SetConfig(context.Background(), "issue_prefix", "page"); err != nil {
		t.Fatal(err)
	}
	store := newNativeDoltStoreWithStorageAndPrefix(storage, "canonical-page-test", "page")
	seed, err := store.Create(Bead{Title: "schema seed", Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(seed.ID); err != nil {
		t.Fatal(err)
	}
	db := storage.(testRawDBGetter).DB()
	now := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	insert := func(table, labelTable, id, status string, created, updated time.Time, meta string) {
		t.Helper()
		if table == "issues" {
			if _, err := store.Create(Bead{ID: id, Title: "order:sample", Status: status, Type: "task", Labels: []string{"order-tracking", "order-run:sample"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE issues SET created_at=?, updated_at=?, metadata=? WHERE id=?", created, updated, meta, id); err != nil {
				t.Fatal(err)
			}
			return
		}
		_, err := db.Exec("INSERT INTO "+table+" (id,title,status,priority,issue_type,created_at,updated_at,ephemeral,metadata) VALUES (?,?,?,2,'task',?,?,?,?)",
			id, "order:sample", status, created, updated, table == "wisps", meta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO "+labelTable+" (issue_id,label) VALUES (?, 'order-tracking'), (?, 'order-run:sample')", id, id); err != nil {
			t.Fatal(err)
		}
	}
	insert("issues", "labels", "page-duplicate", "closed", now.Add(-20*24*time.Hour), now.Add(-20*24*time.Hour), "{}")
	insert("wisps", "wisp_labels", "page-duplicate", "closed", now.Add(-30*24*time.Hour), now.Add(-time.Hour), "{}")
	for i := range 2 {
		insert("wisps", "wisp_labels", fmt.Sprintf("page-run-%04d", i), "closed", now.Add(-21*24*time.Hour), now.Add(-10*24*time.Hour), "{}")
	}
	t.Run("retention_timestamp", func(t *testing.T) {
		q := ListQuery{Status: "closed", Label: "order-tracking", Sort: SortCreatedDesc, TierMode: TierBoth}
		whole, err := store.List(q)
		if err != nil {
			t.Fatal(err)
		}
		want := make(map[string]Bead, len(whole))
		for _, b := range whole {
			want[b.ID] = b
		}
		if !want["page-duplicate"].CreatedAt.Equal(now.Add(-30 * 24 * time.Hour)) {
			t.Fatal("unbounded control did not select canonical wisp")
		}
		q.Sort, q.Limit = SortCreatedDescIDAsc, 2
		seen := map[string]bool{}
		for {
			page, err := store.List(q)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range page {
				if seen[b.ID] || !b.CreatedAt.Equal(want[b.ID].CreatedAt) {
					t.Fatalf("noncanonical or duplicate paged row %s: created=%s want=%s", b.ID, b.CreatedAt, want[b.ID].CreatedAt)
				}
				seen[b.ID] = true
			}
			if len(page) < q.Limit {
				break
			}
			last := page[len(page)-1]
			q.SeekAfter = &SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
		}
		if len(seen) != len(want) {
			t.Fatalf("paged %d rows, want %d", len(seen), len(want))
		}
	})
	t.Run("full_durable_leg", func(t *testing.T) {
		meta := `{"gc.root_bead_id":"durable-scope"}`
		insert("issues", "labels", "page-x", "closed", now.Add(-time.Hour), now, meta)
		insert("issues", "labels", "page-a", "closed", now.Add(-2*time.Hour), now, meta)
		insert("issues", "labels", "page-b", "closed", now.Add(-3*time.Hour), now, meta)
		insert("wisps", "wisp_labels", "page-x", "closed", now.Add(-4*time.Hour), now, meta)
		q := ListQuery{Metadata: map[string]string{"gc.root_bead_id": "durable-scope"}, IncludeClosed: true, TierMode: TierBoth, Sort: SortCreatedDescIDAsc, Limit: 2}
		var ids []string
		for {
			page, err := store.List(q)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range page {
				ids = append(ids, b.ID)
			}
			if len(page) < q.Limit {
				break
			}
			if len(ids) > 3 {
				t.Fatal("page did not advance")
			}
			last := page[len(page)-1]
			q.SeekAfter = &SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
		}
		if fmt.Sprint(ids) != "[page-a page-b page-x]" {
			t.Fatalf("canonical merge skipped a durable row: %v", ids)
		}
	})
	t.Run("closed_canonical_member", func(t *testing.T) {
		meta := `{"gc.root_bead_id":"scope"}`
		insert("issues", "labels", "page-shadow", "open", now, now, meta)
		insert("wisps", "wisp_labels", "page-shadow", "closed", now, now, meta)
		q := ListQuery{Metadata: map[string]string{"gc.root_bead_id": "scope"}, TierMode: TierBoth, Sort: SortCreatedDescIDAsc, Limit: 2}
		rows, err := store.List(q)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("stale durable twin appeared as live work: %v", rows)
		}
	})
}

func TestNativeAssigneesCanonicalWispPrecedenceAndOrderAgainstRealDolt(t *testing.T) {
	port := startTestDoltServer(t)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "BEADS_") {
			t.Setenv(key, "")
		}
	}
	for key, value := range map[string]string{
		"BEADS_DOLT_SERVER_HOST": "127.0.0.1", "BEADS_DOLT_SERVER_PORT": strconv.Itoa(port),
		"BEADS_DOLT_SERVER_DATABASE": "beads", "BEADS_DOLT_SERVER_USER": "root",
		"BEADS_DOLT_AUTO_START": "0", "BEADS_DOLT_SERVER_MODE": "1",
	} {
		t.Setenv(key, value)
	}
	dir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"backend":"dolt","database":"beads","dolt_database":"beads","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":%d}`, port)
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	storage, err := beadslib.OpenFromConfig(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := storage.SetConfig(context.Background(), "issue_prefix", "page"); err != nil {
		t.Fatal(err)
	}
	store := newNativeDoltStoreWithStorageAndPrefix(storage, "canonical-assignee-test", "page")
	seed, err := store.Create(Bead{Title: "schema seed", Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(seed.ID); err != nil {
		t.Fatal(err)
	}
	db := storage.(testRawDBGetter).DB()
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	insertRow := func(table, id, title, status, issueType, assignee string, priority int, created time.Time) {
		t.Helper()
		if table == "issues" {
			if _, err := store.Create(Bead{ID: id, Title: title, Status: status, Type: "task", Assignee: assignee}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE issues SET issue_type=?, priority=?, created_at=?, updated_at=? WHERE id=?", issueType, priority, created, created, id); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := db.Exec(
			"INSERT INTO wisps (id,title,status,priority,issue_type,assignee,created_at,updated_at,ephemeral,metadata) VALUES (?,?,?,?,?,?,?,?,1,'{}')",
			id, title, status, priority, issueType, assignee, created, created,
		); err != nil {
			t.Fatal(err)
		}
	}

	insertRow("issues", "page-mail-dup", "Notice", "open", "message", "human", 2, now.Add(-2*time.Hour))
	insertRow("wisps", "page-mail-dup", "Handoff", "open", "message", "other-recipient", 2, now.Add(-time.Hour))
	insertRow("wisps", "page-mail-third", "Unrelated", "open", "message", "third-recipient", 2, now)

	insertRow("wisps", "page-mol-old", "older molecule", "in_progress", "molecule", "session-alias", 2, now.Add(-2*time.Hour))
	insertRow("wisps", "page-mol-new", "newer molecule", "in_progress", "molecule", "session-id", 2, now.Add(-time.Hour))

	t.Run("single_route_excludes_shadowed_durable_copy", func(t *testing.T) {
		unbounded, err := store.List(ListQuery{Type: "message", Status: "open", TierMode: TierBoth})
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range unbounded {
			if b.ID == "page-mail-dup" && (b.Assignee != "other-recipient" || b.Title != "Handoff") {
				t.Fatalf("unbounded control did not resolve canonical wisp: %+v", b)
			}
		}

		got, err := store.List(ListQuery{Type: "message", Status: "open", TierMode: TierBoth, Assignees: []string{"human"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("single-route Assignees=[human] leaked stale durable copy: %+v", got)
		}

		gotUnread, err := store.List(ListQuery{Type: "message", Status: "open", ExcludeLabels: []string{"read"}, TierMode: TierBoth, Assignees: []string{"human"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotUnread) != 0 {
			t.Fatalf("single-route unread Assignees=[human] leaked stale durable copy: %+v", gotUnread)
		}
	})

	t.Run("reversed_multi_route_preserves_canonical_wisp", func(t *testing.T) {
		for _, assignees := range [][]string{
			{"human", "other-recipient"},
			{"other-recipient", "human"},
		} {
			got, err := store.List(ListQuery{Type: "message", Status: "open", TierMode: TierBoth, Assignees: assignees})
			if err != nil {
				t.Fatalf("List(%v): %v", assignees, err)
			}
			if len(got) != 1 || got[0].ID != "page-mail-dup" || got[0].Assignee != "other-recipient" || got[0].Title != "Handoff" {
				t.Fatalf("List(%v) = %+v, want canonical wisp page-mail-dup (other-recipient, Handoff)", assignees, got)
			}
		}
	})

	t.Run("reversed_multi_route_restores_native_order_before_limit", func(t *testing.T) {
		gotAll, err := store.List(ListQuery{
			Status:    "in_progress",
			Type:      "molecule",
			TierMode:  TierBoth,
			Assignees: []string{"session-alias", "session-id"},
			Limit:     5,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertBeadIDsForTest(t, gotAll, "page-mol-new", "page-mol-old")

		gotOne, err := store.List(ListQuery{
			Status:    "in_progress",
			Type:      "molecule",
			TierMode:  TierBoth,
			Assignees: []string{"session-alias", "session-id"},
			Limit:     1,
		})
		if err != nil {
			t.Fatal(err)
		}
		assertBeadIDsForTest(t, gotOne, "page-mol-new")
	})

	t.Run("preserves_distinct_updated_at_for_conflicting_creation_order", func(t *testing.T) {
		updatedOld := now.Add(2 * time.Hour)
		if _, err := db.Exec("UPDATE wisps SET updated_at=? WHERE id=?", updatedOld, "page-mol-old"); err != nil {
			t.Fatal(err)
		}
		got, err := store.List(ListQuery{
			Status:    "in_progress",
			Type:      "molecule",
			TierMode:  TierBoth,
			Assignees: []string{"session-alias", "session-id"},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertBeadIDsForTest(t, got, "page-mol-new", "page-mol-old")
		if !got[0].UpdatedAt.Equal(now.Add(-time.Hour)) {
			t.Fatalf("page-mol-new UpdatedAt = %s, want %s", got[0].UpdatedAt, now.Add(-time.Hour))
		}
		if !got[1].UpdatedAt.Equal(updatedOld) {
			t.Fatalf("page-mol-old UpdatedAt = %s, want %s", got[1].UpdatedAt, updatedOld)
		}
	})
}
