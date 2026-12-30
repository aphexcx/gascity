package beads

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CachedReader is the cache-only eventual-consistency read handle for active
// beads. Get may return ErrNotFound for closed-but-existing beads because the
// cache does not retain complete closed history; use Live.Get for closed or
// historical lookups. It holds no mail either: Get does not find one, a List for
// mail is ErrCacheUnavailable, and a List that names no type leaves mail out.
// List reads across both bead tiers regardless of the
// caller's TierMode; use the underlying Store directly for intentionally
// tier-scoped list queries.
type CachedReader interface {
	Get(id string) (Bead, error)
	List(query ListQuery) ([]Bead, error)
	Ready(query ...ReadyQuery) ([]Bead, error)
	DepList(id, direction string) ([]Dep, error)
}

// LiveReader is the authoritative read handle for beads. List reads across both
// bead tiers regardless of the caller's TierMode; use the underlying Store
// directly for intentionally tier-scoped list queries.
type LiveReader interface {
	Get(id string) (Bead, error)
	List(query ListQuery) ([]Bead, error)
	Ready(query ...ReadyQuery) ([]Bead, error)
	DepList(id, direction string) ([]Dep, error)
}

// Writer is the mutation handle for beads.
type Writer interface {
	Create(b Bead) (Bead, error)
	Update(id string, opts UpdateOpts) error
	Close(id string) error
	Reopen(id string) error
	CloseAll(ids []string, metadata map[string]string) (int, error)
	SetMetadata(id, key, value string) error
	SetMetadataBatch(id string, kvs map[string]string) error
	Delete(id string) error
	DepAdd(issueID, dependsOnID, depType string) error
	DepRemove(issueID, dependsOnID string) error
}

// StoreHandles groups explicit bead read and write capabilities.
type StoreHandles struct {
	Cached CachedReader
	Live   LiveReader
	Writer Writer
}

// HandlesFor returns explicit cached/live reader and writer handles for a
// store. Stores with a native handle implementation keep their stronger
// guarantees; plain stores use logical wrappers that hide tier selection from
// callers.
func HandlesFor(store Store) StoreHandles {
	if provider, ok := store.(interface {
		Handles() StoreHandles
	}); ok {
		return provider.Handles()
	}
	return StoreHandles{
		Cached: logicalCachedStoreReader{store: store},
		Live:   logicalLiveStoreReader{store: store},
		Writer: store,
	}
}

// Handles returns explicit cached/live reader and writer handles that share
// this store's cache coordinator.
func (c *CachingStore) Handles() StoreHandles {
	return StoreHandles{
		Cached: cachedStoreReader{store: c},
		Live:   liveStoreReader{store: c},
		Writer: c,
	}
}

type logicalCachedStoreReader struct {
	store Store
}

func (r logicalCachedStoreReader) Get(id string) (Bead, error) {
	return r.store.Get(id)
}

func (r logicalCachedStoreReader) List(query ListQuery) ([]Bead, error) {
	query.Live = false
	query.TierMode = TierBoth
	return r.store.List(query)
}

func (r logicalCachedStoreReader) Ready(query ...ReadyQuery) ([]Bead, error) {
	return r.store.Ready(query...)
}

func (r logicalCachedStoreReader) DepList(id, direction string) ([]Dep, error) {
	return r.store.DepList(id, direction)
}

type logicalLiveStoreReader struct {
	store Store
}

func (r logicalLiveStoreReader) Get(id string) (Bead, error) {
	return r.store.Get(id)
}

func (r logicalLiveStoreReader) List(query ListQuery) ([]Bead, error) {
	query.Live = true
	query.TierMode = TierBoth
	return r.store.List(query)
}

func (r logicalLiveStoreReader) Ready(query ...ReadyQuery) ([]Bead, error) {
	return r.store.Ready(query...)
}

func (r logicalLiveStoreReader) DepList(id, direction string) ([]Dep, error) {
	return r.store.DepList(id, direction)
}

type cachedStoreReader struct {
	store *CachingStore
}

func (r cachedStoreReader) Get(id string) (Bead, error) {
	if err := r.store.ensureFullPrime(context.Background()); err != nil {
		return Bead{}, err
	}
	return r.store.cachedGetOnly(id)
}

func (r cachedStoreReader) List(query ListQuery) ([]Bead, error) {
	if query.Type == mailBeadType { // a full prime would not help
		return nil, fmt.Errorf("listing mail from cache: %w", ErrCacheUnavailable)
	}
	rows, err := r.store.cachedListOnly(logicalCachedListQuery(query))
	if err == nil || !errors.Is(err, ErrCacheUnavailable) {
		return rows, err
	}
	if err := r.store.ensureFullPrime(context.Background()); err != nil {
		return nil, err
	}
	return r.store.cachedListOnly(logicalCachedListQuery(query))
}

func (r cachedStoreReader) Ready(query ...ReadyQuery) ([]Bead, error) {
	if err := r.store.ensureFullPrime(context.Background()); err != nil {
		return nil, err
	}
	return r.store.cachedReadyOnly(readyQueryFromArgs(query))
}

func (r cachedStoreReader) DepList(id, direction string) ([]Dep, error) {
	if err := r.store.ensureFullPrime(context.Background()); err != nil {
		return nil, err
	}
	return r.store.cachedDepListOnly(id, direction)
}

type liveStoreReader struct {
	store *CachingStore
}

func (r liveStoreReader) Get(id string) (Bead, error) {
	return r.store.backing.Get(id)
}

func (r liveStoreReader) List(query ListQuery) ([]Bead, error) {
	query.Live = true
	query.TierMode = TierBoth
	return r.store.backing.List(query)
}

func (r liveStoreReader) Ready(query ...ReadyQuery) ([]Bead, error) {
	return r.store.backing.Ready(query...)
}

func (r liveStoreReader) DepList(id, direction string) ([]Dep, error) {
	return r.store.backing.DepList(id, direction)
}

func logicalCachedListQuery(query ListQuery) ListQuery {
	query.Live = false
	query.TierMode = TierBoth
	return query
}

func (c *CachingStore) cachedGetOnly(id string) (Bead, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if _, deleted := c.deletedSeq[id]; deleted {
		return Bead{}, ErrNotFound
	}
	if _, dirty := c.dirty[id]; dirty {
		return Bead{}, fmt.Errorf("getting bead %q from cache: %w", id, ErrCacheUnavailable)
	}
	b, ok := c.beads[id]
	if !ok {
		return Bead{}, ErrNotFound
	}
	return cloneBead(b), nil
}

func (c *CachingStore) cachedListOnly(query ListQuery) ([]Bead, error) {
	if !query.HasFilter() && !query.AllowScan {
		return nil, fmt.Errorf("listing beads from cache: %w", ErrQueryRequiresScan)
	}
	if query.IncludesClosed() {
		return nil, fmt.Errorf("listing closed beads from cache: %w", ErrCacheUnavailable)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.cacheServableForListQueryLocked(query) || len(c.dirty) > 0 {
		return nil, fmt.Errorf("listing beads from cache: %w", ErrCacheUnavailable)
	}
	rows := make([]Bead, 0, len(c.beads))
	for _, b := range c.beads {
		if !query.Matches(b) {
			continue
		}
		rows = append(rows, cloneBead(b))
	}
	sortBeadsForQuery(rows, query.Sort)
	if query.Limit > 0 && len(rows) > query.Limit {
		rows = rows[:query.Limit]
	}
	return rows, nil
}

func (c *CachingStore) cachedReadyOnly(query ReadyQuery) ([]Bead, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cachedReadyLocked(query)
}

func (c *CachingStore) cachedReadyCompleteOnly(ctx context.Context, query ReadyQuery) ([]Bead, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A cache-only deadline-sensitive read must never wait behind a writer
	// after its caller has returned. A busy cache is a partial observation,
	// not a reason to abandon a goroutine on RLock.
	if !c.mu.TryRLock() {
		return nil, fmt.Errorf("reading complete ready projection from busy cache: %w", ErrCacheUnavailable)
	}
	edgeFree := c.edgeFreeLocked()
	if c.state != cacheLive || (!c.depsComplete && !edgeFree) || c.primePartialErr != nil || len(c.dirty) > 0 ||
		c.readyReadsMustGoLive() {
		c.mu.RUnlock()
		return nil, fmt.Errorf("reading complete ready projection from cache: %w", ErrCacheUnavailable)
	}

	statusByID := make(map[string]string, len(c.beads))
	workOutcomeByID := make(map[string]string, len(c.beads))
	openBeads := make([]Bead, 0, len(c.beads))
	now := time.Now().UTC()
	for _, b := range c.beads {
		if err := ctx.Err(); err != nil {
			c.mu.RUnlock()
			return nil, err
		}
		statusByID[b.ID] = b.Status
		workOutcomeByID[b.ID] = ReadinessWorkOutcome(b.Metadata)
		if !IsReadyCandidateForTier(b, now, query.TierMode) {
			continue
		}
		if query.Assignee != "" && b.Assignee != query.Assignee {
			continue
		}
		held, sure := c.heldBesidesLinksLocked(b, now)
		if c.readyProjectionUnknownLocked(b.ID) || (edgeFree && !held && (!sure || !c.edgeFreeVerdictKnownLocked(b))) {
			// A held row whose verdict is lost counts here too: the rows below it
			// cannot be judged without it.
			c.mu.RUnlock()
			return nil, fmt.Errorf("reading complete ready projection for %s from cache: %w", b.ID, ErrCacheUnavailable)
		}
		if held {
			continue
		}
		openBeads = append(openBeads, cloneBead(b))
	}
	depsByID := make(map[string][]Dep, len(openBeads))
	for _, b := range openBeads {
		if err := ctx.Err(); err != nil {
			c.mu.RUnlock()
			return nil, err
		}
		depsByID[b.ID] = cloneDeps(c.deps[b.ID])
	}
	c.mu.RUnlock()

	// The maps above are a consistent snapshot, so sorting and dependency
	// evaluation need not hold the cache lock or delay writers.
	return cachedReadyRows(ctx, query, statusByID, workOutcomeByID, openBeads, depsByID, true, true)
}

// heldBesidesLinksLocked reports whether bd leaves the open row b out of its ready
// work for another reason than a link: its own status, or a parent put off to a
// later date. sure is false for a status the ledger's users made up, because bd
// offers some of those and not others. Caller must hold c.mu.
func (c *CachingStore) heldBesidesLinksLocked(b Bead, now time.Time) (held, sure bool) {
	if _, overBd := c.backing.(*BdStore); !overBd {
		return false, true
	}
	switch b.CollapsedStatus {
	case bdStatusBlocked, bdStatusHooked, bdStatusPinned:
		return true, true
	}
	for _, dep := range c.deps[b.ID] {
		if dep.Type != "parent-child" {
			continue
		}
		if until := c.beads[dep.DependsOnID].DeferUntil; until != nil && until.After(now) {
			return true, true
		}
	}
	return false, b.CollapsedStatus == ""
}

// cachedCandidateLocked returns the open row b as the reads that hand out work
// judge it: a row bd holds back besides its links counts as blocked, so it is left
// out and every other reason to decline still stands. ok is false when an edge-free
// ledger cannot say whether bd holds the row; any other one keeps the answer it
// gives without this. Caller must hold c.mu.
func (c *CachingStore) cachedCandidateLocked(b Bead, now time.Time) (row Bead, ok bool) {
	row = cloneBead(b)
	held, sure := c.heldBesidesLinksLocked(b, now)
	if held && c.state == cacheLive {
		row.IsBlocked = &held
	}
	return row, sure || !c.edgeFreeLocked()
}

// edgeFreeVerdictKnownLocked reports whether b's readiness is known on an
// edge-free ledger. bd's own verdict settles it. A row bd has not judged since it
// appeared or changed can be blocked through its parent alone, so it is settled
// when the cache knows its edges and each parent is known to be free. A row whose
// blocked verdict was dropped waits for the next reconcile. Caller must hold c.mu.
func (c *CachingStore) edgeFreeVerdictKnownLocked(b Bead) bool {
	if b.IsBlocked != nil && *b.IsBlocked {
		_, edgesKnown := c.edgeFreeDepsLocked(b.ID)
		return edgesKnown
	}
	visits := edgeFreeParentVisits
	return c.edgeFreeRowIsFreeLocked(b.ID, &visits)
}

// edgeFreeParentVisits is how many rows are asked to settle one. Real nesting is a
// few levels deep; a row with more ancestors, or in a cycle, is not settled.
const edgeFreeParentVisits = 64

// edgeFreeRowIsFreeLocked reports whether the row is known not to be blocked on an
// edge-free ledger: by bd's verdict, or by its known edges and free parents. Each
// row it asks costs one of visits. Caller must hold c.mu.
func (c *CachingStore) edgeFreeRowIsFreeLocked(id string, visits *int) bool {
	if *visits == 0 {
		return false
	}
	*visits--
	row, held := c.beads[id]
	deps, edgesKnown := c.edgeFreeDepsLocked(id)
	if _, lost := c.readyProjectionLost[id]; lost || !held || !edgesKnown {
		return false
	}
	if row.IsBlocked != nil {
		return !*row.IsBlocked
	}
	for _, dep := range deps {
		if dep.Type == "parent-child" && !c.edgeFreeRowIsFreeLocked(dep.DependsOnID, visits) {
			return false
		}
	}
	return true
}

// edgeFreeDepsLocked returns the row's edges and whether they are known. Beside
// the cached ones that is a row a live list named without an edge and nothing has
// changed since. Caller must hold c.mu.
func (c *CachingStore) edgeFreeDepsLocked(id string) ([]Dep, bool) {
	deps, known := c.deps[id]
	if !known {
		listedAt, listed := c.listedEdgeless[id]
		known = listed && c.beadSeq[id] <= listedAt
	}
	return deps, known
}

func (c *CachingStore) cachedReadyLocked(query ReadyQuery) ([]Bead, error) {
	if (c.state != cacheLive && c.state != cachePartial) || c.primePartialErr != nil ||
		len(c.dirty) > 0 || c.readyReadsMustGoLive() {
		return nil, fmt.Errorf("reading ready beads from cache: %w", ErrCacheUnavailable)
	}

	statusByID := make(map[string]string, len(c.beads))
	workOutcomeByID := make(map[string]string, len(c.beads))
	openBeads := make([]Bead, 0, len(c.beads))
	now := time.Now().UTC()
	for _, b := range c.beads {
		statusByID[b.ID] = b.Status
		workOutcomeByID[b.ID] = ReadinessWorkOutcome(b.Metadata)
		if !IsReadyCandidateForTier(b, now, query.TierMode) {
			continue
		}
		if query.Assignee != "" && b.Assignee != query.Assignee {
			continue
		}
		if c.readyProjectionUnknownLocked(b.ID) {
			return nil, fmt.Errorf("reading ready beads for %s from cache: %w", b.ID, ErrCacheUnavailable)
		}
		row, ok := c.cachedCandidateLocked(b, now)
		if !ok {
			return nil, fmt.Errorf("reading ready beads for %s with status %q from cache: %w", b.ID, b.CollapsedStatus, ErrCacheUnavailable)
		}
		openBeads = append(openBeads, row)
	}
	return cachedReadyRows(
		context.Background(), query, statusByID, workOutcomeByID, openBeads, c.deps, c.depsComplete, c.state == cacheLive,
	)
}

func cachedReadyRows(
	ctx context.Context,
	query ReadyQuery,
	statusByID map[string]string,
	workOutcomeByID map[string]string,
	openBeads []Bead,
	depsByID map[string][]Dep,
	depsComplete bool,
	nonclosedStatusesComplete bool,
) ([]Bead, error) {
	cancellable := ctx != nil && ctx.Done() != nil
	// Sort candidates before the limit-bounded loop below: the cache source is
	// a map, so without this a Limit cuts an arbitrary subset. The context-aware
	// path remains interruptible throughout this CPU work.
	if !cancellable {
		sortBeadsReadyOrder(openBeads)
	} else if err := sortBeadsReadyOrderContext(ctx, openBeads); err != nil {
		return nil, err
	}

	result := make([]Bead, 0, len(openBeads))
	for _, b := range openBeads {
		if cancellable {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		deps, ok := depsByID[b.ID]
		switch {
		case ok:
		case depsComplete:
			deps = nil
		default:
			return nil, fmt.Errorf("reading ready deps from cache: %w", ErrCacheUnavailable)
		}
		if !nonclosedStatusesComplete && !cachedReadyDependencyStatusesKnown(b, statusByID, deps) {
			return nil, fmt.Errorf("reading ready dependency statuses from cache: %w", ErrCacheUnavailable)
		}
		if !cachedBeadReady(b, statusByID, workOutcomeByID, deps) {
			continue
		}
		result = append(result, cloneBead(b))
		if query.Limit > 0 && len(result) >= query.Limit {
			break
		}
	}
	return result, nil
}

func (c *CachingStore) cachedDepListOnly(id, direction string) ([]Dep, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if (c.state != cacheLive && c.state != cachePartial) || c.primePartialErr != nil || len(c.dirty) > 0 {
		return nil, fmt.Errorf("listing deps from cache: %w", ErrCacheUnavailable)
	}
	if direction == "" || direction == "down" {
		deps, ok := c.deps[id]
		if ok || c.depsComplete {
			return cloneDeps(deps), nil
		}
		return nil, fmt.Errorf("listing deps from cache: %w", ErrCacheUnavailable)
	}
	if direction != "up" {
		return nil, fmt.Errorf("listing deps from cache: unsupported direction %q", direction)
	}
	if !c.depsComplete {
		return nil, fmt.Errorf("listing reverse deps from cache: %w", ErrCacheUnavailable)
	}
	var deps []Dep
	for _, beadDeps := range c.deps {
		for _, dep := range beadDeps {
			if dep.DependsOnID == id {
				deps = append(deps, dep)
			}
		}
	}
	return cloneDeps(deps), nil
}
