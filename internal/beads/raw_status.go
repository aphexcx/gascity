package beads

import (
	"context"
	"fmt"

	beadslib "github.com/steveyegge/beads"
)

// rawStatusReader is implemented by stores whose reads fold a richer status
// (blocked, deferred, review and others) into Gas City's three.
type rawStatusReader interface {
	rawStatus(id string) (string, error)
}

var (
	_ rawStatusReader = (*BdStore)(nil)
	_ rawStatusReader = (*NativeDoltStore)(nil)
)

// RawStatus returns the status that store itself holds for b, which Bead.Status
// folds to "open" on a bd or native Dolt store when it is blocked, deferred or
// another of bd's richer statuses. Such a store is read again, behind any cache or
// declared wrapper; every other store keeps the status b was read with. A write
// guarded with b's revision fails when the status has changed since b was read. A
// write guarded with b's assignment does not see a change among the folded statuses.
func RawStatus(store Store, b Bead) (string, error) {
	store = followConditionalWritesResolveTarget(store)
	if cache, ok := store.(*CachingStore); ok {
		return RawStatus(cache.conditionalBacking(), b)
	}
	if reader, ok := store.(rawStatusReader); ok {
		return reader.rawStatus(b.ID)
	}
	if b.Status == "open" && b.IndefinitelyDeferred {
		return string(beadslib.StatusDeferred), nil
	}
	return b.Status, nil
}

func (s *BdStore) rawStatus(id string) (string, error) {
	issue, err := s.assignmentIssue(id)
	return issue.Status, err
}

func (s *NativeDoltStore) rawStatus(id string) (string, error) {
	var status string
	err := s.withReadRetry(context.Background(), "get", func(ctx context.Context, storage beadslib.Storage) error {
		issue, err := storage.GetIssue(ctx, id)
		if err != nil {
			return nativeStoreError(id, err)
		}
		if issue == nil {
			return fmt.Errorf("bead %q: %w", id, ErrNotFound)
		}
		status = string(issue.Status)
		return nil
	})
	return status, err
}
