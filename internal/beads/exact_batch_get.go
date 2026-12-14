package beads

import "errors"

// ExactBatchGetter is the optional capability of a store that can read many
// beads by exact ID in one round trip. Mutation guards and cache reconciliation
// use it to verify a bulk id list in batches instead of one Get per id.
//
// GetExactBatch returns the beads whose ID matched a requested id exactly.
// Every requested id the batch could not settle authoritatively is listed in
// unresolved, in input order; the caller resolves those one at a time with Get,
// which is what distinguishes an absent bead from a substring collision (for
// bd-backed stores) or surfaces per-row decode errors.
//
// A requested id absent from both found and unresolved was authoritatively
// proven not to exist (equivalent to Get returning ErrNotFound). Stores that
// cannot distinguish absence from a substring collision or alternate-tier row
// (such as BdStore) list all non-found ids in unresolved.
//
// An empty ids slice must return an empty map, nil unresolved, and nil error
// without issuing any backing call.
type ExactBatchGetter interface {
	GetExactBatch(ids []string) (found map[string]Bead, unresolved []string, err error)
}

// ErrExactBatchGetUnsupported is returned by a wrapping store whose inner
// store has no exact batch read. Callers fall back to per-id Get.
var ErrExactBatchGetUnsupported = errors.New("exact batch get unsupported by this store")

var (
	_ ExactBatchGetter = (*BdStore)(nil)
	_ ExactBatchGetter = (*NativeDoltStore)(nil)
	_ ExactBatchGetter = (*SQLiteStore)(nil)
)

// dedupeBatchIDs returns non-empty deduplicated IDs preserving input order
// alongside a membership set for exact-match filtering.
func dedupeBatchIDs(ids []string) ([]string, map[string]bool) {
	unique := make([]string, 0, len(ids))
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || requested[id] {
			continue
		}
		requested[id] = true
		unique = append(unique, id)
	}
	return unique, requested
}
