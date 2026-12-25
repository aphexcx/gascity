package beads

import (
	"encoding/json"
	"fmt"
)

var _ RetainedRowCounter = (*BdStore)(nil)

// CountRetainedRows implements RetainedRowCounter with one bd count over both
// tiers. Listing the same rows hydrates every closed order record: on a ledger
// with 52,000 of them that took bd 1.3.1 twenty seconds and this count under
// one.
func (s *BdStore) CountRetainedRows() (int, error) {
	out, err := s.runBDTransientRead("count", "--include-infra", "--json")
	if err != nil {
		return 0, fmt.Errorf("bd count: %w", err)
	}
	var answer struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(extractJSON(out), &answer); err != nil {
		return 0, fmt.Errorf("bd count: parsing JSON: %w", err)
	}
	if answer.Count == nil || *answer.Count < 0 {
		return 0, fmt.Errorf("bd count: no count in the answer %.80q", out)
	}
	return *answer.Count, nil
}
