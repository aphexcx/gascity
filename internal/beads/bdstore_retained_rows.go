package beads

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

var _ RetainedRowCounter = (*BdStore)(nil)

// retainedRowsSQL counts what a closed-inclusive list over both tiers returns:
// every row of either table, gates and templates included, one that stands in
// both once. bd count has no flag that brings gates and templates in.
const retainedRowsSQL = "select count(*) as retained_rows from (select id from issues union select id from wisps) as ledger"

// CountRetainedRows implements RetainedRowCounter with one bd sql. Listing the
// same rows hydrates every closed order record: on a ledger with 52,000 of them
// that took bd 1.3.1 between twenty and fifty seconds. A scope without the SQL
// door (see readyProjectionDoor) is ErrCountUnsupported.
func (s *BdStore) CountRetainedRows() (int, error) {
	if s.readyProjectionBlockedDoorLatched() || s.readyProjectionBackendRefusal() != nil {
		return 0, fmt.Errorf("counting retained rows: no bd sql on this scope: %w", ErrCountUnsupported)
	}
	out, err := s.runBDTransientRead("sql", retainedRowsSQL, "--json")
	if err != nil {
		return 0, fmt.Errorf("bd sql retained rows: %w", err)
	}
	var rows []struct {
		// A number, or a string from a server that sends every column as text.
		RetainedRows json.RawMessage `json:"retained_rows"`
	}
	if err := json.Unmarshal(extractJSON(out), &rows); err != nil {
		return 0, fmt.Errorf("bd sql retained rows: parsing JSON: %w", err)
	}
	if len(rows) != 1 {
		return 0, fmt.Errorf("bd sql retained rows: %d rows in the answer, want 1", len(rows))
	}
	n, err := strconv.Atoi(strings.Trim(string(rows[0].RetainedRows), `"`))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bd sql retained rows: no count in the answer %.80q", out)
	}
	return n, nil
}
