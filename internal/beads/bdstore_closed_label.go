package beads

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/fsys"
)

// ClosedLabelPager reads a live, two-tier projection for retention. Pages are
// ordered by bytewise ID and contain ID, title, status, timestamps and labels.
// An incomplete page means the end of history.
type ClosedLabelPager interface {
	ReadClosedLabelPage(label, after string, limit int) ([]Bead, error)
}

// LiveClosedLabelPager returns the backing pager, or nil for stores that use
// ordinary List for retention.
func LiveClosedLabelPager(store Store) ClosedLabelPager {
	// Scope wrappers preserve their read handle while replacing the writer.
	return closedLabelPagerFor(HandlesFor(store).Live)
}

func closedLabelPagerFor(reader LiveReader) ClosedLabelPager {
	switch live := reader.(type) {
	case interface{ UnwrapLiveReader() LiveReader }:
		return closedLabelPagerFor(live.UnwrapLiveReader())
	case logicalLiveStoreReader:
		reader = live.store
	case liveStoreReader:
		// The backing store may itself have decorated live handles.
		return LiveClosedLabelPager(live.store.backing)
	}
	// Several providers embed BdStore but use a different read dialect.
	// Only the Dolt server backend supports this bd sql projection.
	if bd, ok := reader.(interface{ supportsClosedLabelSQL() bool }); ok && !bd.supportsClosedLabelSQL() {
		return nil
	}
	pager, _ := reader.(ClosedLabelPager)
	return pager
}

func (s *BdStore) supportsClosedLabelSQL() bool {
	meta, _, err := contract.LoadMetadataState(fsys.OSFS{}, filepath.Join(s.dir, ".beads", "metadata.json"))
	return err == nil && !isDoltliteMetadata(meta.Backend, meta.Database) && !strings.EqualFold(strings.TrimSpace(meta.DoltMode), "embedded")
}

// ReadClosedLabelPage pushes the limit below label hydration. bd list and
// bd query cannot both express a stable seek across the two physical tiers.
func (s *BdStore) ReadClosedLabelPage(label, after string, limit int) ([]Bead, error) {
	if label == "" || limit <= 0 {
		return nil, fmt.Errorf("invalid closed label page: label %q, limit %d", label, limit)
	}
	out, err := s.runBDTransientRead("sql", closedLabelPageSQL(label, after, limit), "--json")
	if err != nil {
		return nil, fmt.Errorf("reading closed label page: %w", err)
	}
	var rows []struct {
		Bead
		LabelsJSON string `json:"labels_json"`
	}
	if err := json.Unmarshal(extractJSON(out), &rows); err != nil {
		return nil, fmt.Errorf("decoding closed label page: %w", err)
	}
	if rows == nil || len(rows) > limit {
		return nil, fmt.Errorf("invalid closed label page: got %d rows for limit %d", len(rows), limit)
	}
	s.noteServerRows(len(rows))
	page := make([]Bead, 0, len(rows))
	for _, row := range rows {
		if row.ID <= after || row.CreatedAt.IsZero() {
			return nil, fmt.Errorf("invalid closed label row %q after %q", row.ID, after)
		}
		if err := json.Unmarshal([]byte(row.LabelsJSON), &row.Labels); err != nil {
			return nil, fmt.Errorf("decoding labels for %q: %w", row.ID, err)
		}
		if !slices.Contains(row.Labels, label) {
			return nil, fmt.Errorf("closed row %q missing label %q", row.ID, label)
		}
		row.Status = "closed"
		page = append(page, row.Bead)
		after = row.ID
	}
	return page, nil
}

// A wisp owns its ID even when its status or labels exclude it from the page.
// HEX keeps ID ordering bytewise under case-insensitive collations.
func closedLabelPageSQL(label, after string, limit int) string {
	const query = `SELECT p.id, p.title,
 DATE_FORMAT(p.created_at, '%%Y-%%m-%%dT%%H:%%i:%%s.%%fZ') AS created_at,
 DATE_FORMAT(p.updated_at, '%%Y-%%m-%%dT%%H:%%i:%%s.%%fZ') AS updated_at,
 CAST(CASE WHEN p.wisp = 1 THEN
   (SELECT JSON_ARRAYAGG(l.label) FROM wisp_labels l WHERE l.issue_id = p.id)
 ELSE
   (SELECT JSON_ARRAYAGG(l.label) FROM labels l WHERE l.issue_id = p.id)
 END AS CHAR) AS labels_json
FROM (
 SELECT w.id, w.title, w.created_at, w.updated_at, HEX(w.id) AS page_id, 1 AS wisp
 FROM wisps w JOIN wisp_labels wl ON wl.issue_id = w.id
 WHERE w.status = 'closed' AND wl.label = %[1]s AND HEX(w.id) > '%[2]X'
 UNION ALL
 SELECT i.id, i.title, i.created_at, i.updated_at, HEX(i.id) AS page_id, 0 AS wisp
 FROM issues i JOIN labels il ON il.issue_id = i.id
 WHERE i.status = 'closed' AND il.label = %[1]s AND HEX(i.id) > '%[2]X'
 AND NOT EXISTS (SELECT 1 FROM wisps w WHERE w.id = i.id)
 ORDER BY page_id LIMIT %[3]d
) p ORDER BY p.page_id`
	return fmt.Sprintf(query, metadataSQLLiteral(label, false), after, limit)
}
