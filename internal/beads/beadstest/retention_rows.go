package beadstest

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// RetentionPage answers one bd closed-history SQL read from ID-sorted rows.
// It verifies the exclusive cursor before accounting for the rows fetched.
func RetentionPage(rows []beads.Bead, fetched *int, args []string) ([]byte, error) {
	if len(args) != 3 || args[0] != "sql" || args[2] != "--json" {
		return nil, fmt.Errorf("unexpected history command %v", args)
	}
	after := ""
	if *fetched > 0 {
		after = rows[*fetched-1].ID
	}
	for _, fragment := range []string{"FROM issues", "FROM wisps", "wisp_labels", "ORDER BY page_id LIMIT 256", fmt.Sprintf(" > '%X'", after)} {
		if !strings.Contains(args[1], fragment) {
			return nil, fmt.Errorf("history page missing %q", fragment)
		}
	}
	type row struct {
		ID        string    `json:"id"`
		Title     string    `json:"title"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		Labels    string    `json:"labels_json"`
	}
	selected := rows[*fetched:min(*fetched+256, len(rows))]
	page := make([]row, len(selected))
	for i, b := range selected {
		labels, err := json.Marshal(b.Labels)
		if err != nil {
			return nil, err
		}
		page[i] = row{b.ID, b.Title, b.CreatedAt, b.UpdatedAt, string(labels)}
	}
	*fetched += len(page)
	return json.Marshal(page)
}

// RetentionRows supplies the shared small, equal-timestamp, and skewed-history
// fixtures used to compare backing fetch cost across adapters and callers.
func RetentionRows(n, groups int) []beads.Bead {
	counts := make([]int, groups)
	for i := 0; i < n; i++ {
		counts[i%groups]++
	}
	if n == 61988 && groups == 67 {
		copy(counts, []int{4957, 3432, 1719, 1624, 1392})
		remaining := n
		for _, count := range counts[:5] {
			remaining -= count
		}
		for i := 5; i < groups; i++ {
			counts[i] = min(800, remaining)
			remaining -= counts[i]
		}
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]beads.Bead, 0, n)
	for group, count := range counts {
		name := fmt.Sprintf("sample-%02d", group)
		for i := 0; i < count; i++ {
			created := at
			if groups > 1 {
				created = at.Add(-time.Duration(i) * time.Hour)
			}
			rows = append(rows, beads.Bead{ID: fmt.Sprintf("sample-%06d", len(rows)), Title: "order:" + name, Status: "closed", Type: "task", CreatedAt: created, Ephemeral: true, Labels: []string{"order-tracking", "order-run:" + name}})
		}
	}
	return rows
}
