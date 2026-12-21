package beads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-sql-driver/mysql"
	beadslib "github.com/steveyegge/beads"
)

// Grouping the matching label IDs before the join lets Dolt use the label
// index instead of probing labels for every record. Keep the same top row
// per table as SearchIssues, including its ascending ID tie break.
const nativeLastRunSQL = `
SELECT id FROM (
    SELECT * FROM (
        SELECT i.id, i.created_at FROM (SELECT issue_id FROM labels WHERE label = ? GROUP BY issue_id) l
        JOIN issues i ON i.id = l.issue_id
        ORDER BY i.created_at DESC, i.id ASC LIMIT 1
    ) durable
    UNION ALL
    SELECT * FROM (
        SELECT w.id, w.created_at FROM (SELECT issue_id FROM wisp_labels WHERE label = ? GROUP BY issue_id) l
        JOIN wisps w ON w.id = l.issue_id
        ORDER BY w.created_at DESC, w.id ASC LIMIT 1
    ) transient
) candidates ORDER BY created_at DESC, id ASC`

func nativeListIssues(ctx context.Context, storage beadslib.Storage, q ListQuery, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	// Only LastRun can take this shortcut. Any other predicate must be
	// applied before LIMIT, including any added to ListQuery in the future.
	if !strings.HasPrefix(q.Label, "order-run:") || !reflect.DeepEqual(q, ListQuery{
		Label: q.Label, IncludeClosed: true, TierMode: TierBoth, Live: q.Live,
		Sort: SortCreatedDesc, Limit: 1, AllowBackingCreatedLimit: true,
	}) {
		return storage.SearchIssues(ctx, "", filter)
	}
	accessor, ok := storage.(interface{ DB() *sql.DB })
	if !ok || accessor.DB() == nil {
		return storage.SearchIssues(ctx, "", filter)
	}
	ids, err := nativeLastRunIDs(ctx, accessor.DB(), q.Label)
	if err != nil {
		// SearchIssues handles databases without the optional wisp tables.
		var dbErr *mysql.MySQLError
		if errors.As(err, &dbErr) && dbErr.Number == 1146 {
			return storage.SearchIssues(ctx, "", filter)
		}
		return nil, fmt.Errorf("selecting latest run IDs: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// Keep the original label and limit so the library still owns tier
	// precedence, merging and hydration. A concurrent removal can invalidate
	// the selection between reads. If the winner disappeared, repeat the
	// original search so the runner-up in its table can still win.
	narrow := filter
	narrow.IDs = ids
	issues, err := storage.SearchIssues(ctx, "", narrow)
	if err == nil && (len(issues) == 0 || issues[0].ID != ids[0]) {
		return storage.SearchIssues(ctx, "", filter)
	}
	return issues, err
}

func nativeLastRunIDs(ctx context.Context, db *sql.DB, label string) ([]string, error) {
	rows, err := db.QueryContext(ctx, nativeLastRunSQL, label, label)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
