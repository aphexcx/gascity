package beads

import (
	"context"
	"errors"
	"fmt"

	beadslib "github.com/steveyegge/beads"
)

// StoredRow is a bead as its store holds it, with what a Bead leaves out of that.
type StoredRow struct {
	Bead

	// StoredStatus is the status in the store's own words. On a bd or native Dolt
	// store it can be blocked, deferred, hooked, pinned or a custom one, which
	// Bead.Status all gives as "open".
	StoredStatus string

	// Pinned is bd's pin on the bead. bd takes it off when any status but "pinned"
	// is written, and an UpdateOpts cannot put it back.
	Pinned bool

	// Wakes says that the store itself opens the bead when its DeferUntil has come,
	// if it is deferred then, and clears that date.
	Wakes bool
}

// storedRowReader is implemented by the stores whose Get leaves out what a
// StoredRow has.
type storedRowReader interface {
	readStoredRow(id string) (StoredRow, error)
}

var (
	_ storedRowReader = (*BdStore)(nil)
	_ storedRowReader = (*NativeDoltStore)(nil)
)

// ReadStoredRow reads the bead of id from store itself, behind any cache and any
// wrapper that names its store.
func ReadStoredRow(store Store, id string) (StoredRow, error) {
	store = followConditionalWritesResolveTarget(store)
	if cache, ok := store.(*CachingStore); ok {
		return ReadStoredRow(cache.conditionalBacking(), id)
	}
	if reader, ok := store.(storedRowReader); ok {
		return reader.readStoredRow(id)
	}
	b, err := store.Get(id)
	if err != nil {
		return StoredRow{}, err
	}
	row := StoredRow{Bead: b, StoredStatus: b.Status}
	if b.Status == "open" && b.IndefinitelyDeferred {
		row.StoredStatus = string(beadslib.StatusDeferred)
	}
	return row, nil
}

// UpdateStoredRow applies opts to the bead of row if it is still as row was read. If
// it is not, nothing is written and the answer is false. The guard is the bead's
// revision. Where the store or row has none it is the status, the assignee and the
// deferral, and a store that cannot guard those either is updated without a guard.
func UpdateStoredRow(store Store, row StoredRow, opts UpdateOpts) (bool, error) {
	if writer, ok := ConditionalWriterFor(store); ok && row.Revision != 0 {
		err := writer.UpdateIfMatch(row.ID, row.Revision, opts)
		switch {
		case err == nil:
			return true, nil
		case IsPreconditionFailed(err):
			return false, nil
		case !errors.Is(err, ErrConditionalWriteUnsupported):
			return false, err
		}
	}
	if writer, ok := AssignmentConditionalWriterFor(store); ok {
		updated, err := writer.UpdateIfAssignmentMatches(row.ID, row.Bead, opts)
		if !errors.Is(err, ErrConditionalWriteUnsupported) {
			return updated, err
		}
	}
	if err := store.Update(row.ID, opts); err != nil {
		return false, err
	}
	return true, nil
}

func (s *BdStore) readStoredRow(id string) (StoredRow, error) {
	issue, err := s.assignmentIssue(id)
	if err != nil {
		return StoredRow{}, err
	}
	return StoredRow{
		Bead: issue.toBead(), StoredStatus: issue.Status, Pinned: issue.Pinned, Wakes: issue.DeferUntil != nil,
	}, nil
}

func (s *NativeDoltStore) readStoredRow(id string) (StoredRow, error) {
	var row StoredRow
	err := s.withReadRetry(context.Background(), "get", func(ctx context.Context, storage beadslib.Storage) error {
		issue, err := storage.GetIssue(ctx, id)
		if err != nil {
			return nativeStoreError(id, err)
		}
		if issue == nil {
			return fmt.Errorf("bead %q: %w", id, ErrNotFound)
		}
		b, err := beadFromNativeIssue(issue)
		if err != nil {
			return err
		}
		row = StoredRow{Bead: b, StoredStatus: string(issue.Status), Pinned: issue.Pinned, Wakes: issue.DeferUntil != nil}
		return nil
	})
	return row, err
}
