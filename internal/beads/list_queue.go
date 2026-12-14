package beads

import "context"

// ContextListReader is an optional List capability for callers that propagate
// their context into both read-slot queuing and the backing list read itself.
type ContextListReader interface {
	ListContext(context.Context, ListQuery) ([]Bead, error)
}

// QueuedListReader propagates a caller context into both waiting for a read
// slot and executing the backing list read. Single-flight gate ownership is
// released only after the active backing call returns, so cancellation never
// overlaps two backing reads on the same slot.
type QueuedListReader interface {
	ListWithQueueContext(context.Context, ListQuery) ([]Bead, error)
}

// ListContext forwards caller cancellation and deadlines through a reader's
// optional context-aware list capability. Readers without that capability
// retain their normal List behavior.
func ListContext(ctx context.Context, reader interface {
	List(ListQuery) ([]Bead, error)
}, query ListQuery,
) ([]Bead, error) {
	return ListWithQueueContext(ctx, reader, query)
}

// ListWithQueueContext forwards cancellation through a reader's optional queue
// or context-aware list capability. Wrappers implementing QueuedListReader run
// first so tier/policy transformations stay intact; readers without either
// capability retain their normal List behavior.
func ListWithQueueContext(ctx context.Context, reader interface {
	List(ListQuery) ([]Bead, error)
}, query ListQuery,
) ([]Bead, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if queued, ok := reader.(QueuedListReader); ok {
		return queued.ListWithQueueContext(ctx, query)
	}
	if ctxReader, ok := reader.(ContextListReader); ok {
		return ctxReader.ListContext(ctx, query)
	}
	return reader.List(query)
}

// WithListQueueContext binds cancellation to queued list reads for a scoped
// operation. Other operations and providers without a read queue keep their
// existing behavior. Explicit cached/live handles retain their read semantics.
func WithListQueueContext(ctx context.Context, store Store) Store {
	if store == nil {
		return nil
	}
	return queuedListStore{Store: store, ctx: ctx}
}

type queuedListStore struct {
	Store
	ctx context.Context
}

func (s queuedListStore) List(q ListQuery) ([]Bead, error) {
	return ListWithQueueContext(s.ctx, s.Store, q)
}
func (s queuedListStore) BoundsListPages(q ListQuery) bool { return ReaderBoundsListPages(s.Store, q) }
func (s queuedListStore) Handles() StoreHandles {
	handles := HandlesFor(s.Store)
	handles.Live = queuedLiveReader{LiveReader: handles.Live, ctx: s.ctx}
	return handles
}

type queuedLiveReader struct {
	LiveReader
	ctx context.Context
}

func (r queuedLiveReader) List(q ListQuery) ([]Bead, error) {
	return ListWithQueueContext(r.ctx, r.LiveReader, q)
}

func (r queuedLiveReader) BoundsListPages(q ListQuery) bool {
	return ReaderBoundsListPages(r.LiveReader, q)
}

func (r logicalLiveStoreReader) ListWithQueueContext(ctx context.Context, q ListQuery) ([]Bead, error) {
	q.Live, q.TierMode = true, TierBoth
	return ListWithQueueContext(ctx, r.store, q)
}

func (r liveStoreReader) ListWithQueueContext(ctx context.Context, q ListQuery) ([]Bead, error) {
	q.Live, q.TierMode = true, TierBoth
	return ListWithQueueContext(ctx, r.store.backing, q)
}
