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

	// noRevision says that the store named no revision for the bead. A Revision of
	// zero alone does not say so: on some stores a new bead has that one.
	noRevision bool
}

// storedRowReader is implemented by the stores whose Get leaves out what a
// StoredRow has.
type storedRowReader interface {
	storedRow(id string) (StoredRow, error)
}

// storedStatusWriter is implemented by the stores that can update a bead only while
// it has a given assignee and, in the store's own words, a given status. A false
// answer means that it has not, and that nothing was written.
type storedStatusWriter interface {
	updateIfStoredStatus(id, status, assignee string, opts UpdateOpts) (bool, error)
}

var (
	_ storedRowReader    = (*BdStore)(nil)
	_ storedRowReader    = (*NativeDoltStore)(nil)
	_ storedStatusWriter = (*BdStore)(nil)
	_ storedStatusWriter = (*CachingStore)(nil)
)

// updateAsStoredAttempts is how often UpdateAsStored looks at a bead that changes
// between its look and its write, or whose write fails in passing.
const updateAsStoredAttempts = 3

// UpdateAsStored writes to the bead of id what change returns for it, if that is
// anything. change sees the bead as store itself holds it, behind any cache and any
// wrapper that names its store. The write is guarded, so that it is made only while
// the bead is as change saw it: by the revision, or on a bd without revisions by the
// status and the assignee. A store with no such guard is updated without one.
//
// If the bead has changed, or the write has failed in passing, change is asked again
// for the bead as it is by then. So a write that was made after all is not repeated.
// Labels and the parent cannot be guarded, and an update of them is refused.
func UpdateAsStored(store Store, id string, change func(StoredRow) UpdateOpts) error {
	var err error
	for attempt := 1; attempt <= updateAsStoredAttempts; attempt++ {
		if attempt > 1 {
			conditionalWriteSleep(conditionalWriteBackoff(attempt - 1))
		}
		var row StoredRow
		if row, err = readStoredRow(store, id); err != nil {
			return err
		}
		opts := change(row)
		if isEmptyUpdateOpts(opts) {
			return nil
		}
		if err := validateConditionalUpdateOpts(opts); err != nil {
			return fmt.Errorf("updating bead %q: %w", id, err)
		}
		var written bool
		written, err = updateStoredRow(store, row, opts)
		switch {
		case written:
			return nil
		case err == nil:
			err = fmt.Errorf("bead %q changed before it could be updated", id)
		case !isBdTransientWriteError(err):
			return err
		}
	}
	return fmt.Errorf("after %d attempts: %w", updateAsStoredAttempts, err)
}

func readStoredRow(store Store, id string) (StoredRow, error) {
	store = followConditionalWritesResolveTarget(store)
	if cache, ok := store.(*CachingStore); ok {
		return readStoredRow(cache.conditionalBacking(), id)
	}
	if reader, ok := store.(storedRowReader); ok {
		return reader.storedRow(id)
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

// updateStoredRow applies opts to the bead of row if it is still as row was read, and
// answers false if it is not.
func updateStoredRow(store Store, row StoredRow, opts UpdateOpts) (bool, error) {
	if writer, ok := ConditionalWriterFor(store); ok && !row.noRevision {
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
	if writer, ok := followConditionalWritesResolveTarget(store).(storedStatusWriter); ok {
		updated, err := writer.updateIfStoredStatus(row.ID, row.StoredStatus, row.Assignee, opts)
		if !errors.Is(err, ErrConditionalWriteUnsupported) {
			return updated, err
		}
	}
	if err := store.Update(row.ID, opts); err != nil {
		return false, err
	}
	return true, nil
}

func (s *BdStore) storedRow(id string) (StoredRow, error) {
	issue, err := s.assignmentIssue(id)
	if err != nil {
		return StoredRow{}, err
	}
	return StoredRow{
		Bead: issue.toBead(), StoredStatus: issue.Status, Pinned: issue.Pinned,
		Wakes: issue.DeferUntil != nil, noRevision: issue.Revision == 0,
	}, nil
}

func (s *NativeDoltStore) storedRow(id string) (StoredRow, error) {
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
