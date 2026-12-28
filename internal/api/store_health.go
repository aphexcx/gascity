package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/storehealth"
)

// storeHealthCacheTTL is the refresh interval for the /v0/status
// StoreHealth block. Its inputs include a full closed-history row scan
// whose cost grows with store history and can exceed a minute on a
// long-lived city, so keep the interval above the worst observed scan.
const storeHealthCacheTTL = 3 * time.Minute

// ledgerCountTimeout bounds one count of a whole ledger by bd (countLedgerRows). It
// is wider than statusStoreReadTimeout: with 52,000 closed records the count took
// 0.3 to 0.9 seconds and more on a loaded machine. Only the first status build
// waits for it in a request; later ones run in the background, and a count that
// succeeded serves for storeHealthCacheTTL.
var ledgerCountTimeout = 5 * time.Second

// cachedStoreHealth returns the memoized StoreHealth block, refreshing
// when the TTL has elapsed. Concurrent refreshes are coalesced through a
// singleflight group so a single scan serves every waiting caller. Failed
// refreshes are returned to the caller and are not cached. Safe for
// concurrent callers.
func (s *Server) cachedStoreHealth(ctx context.Context, now time.Time) (*StatusStoreHealth, error) {
	if entry := s.cachedStoreHealthEntry(now); entry != nil {
		return entry, nil
	}

	value, err, _ := s.storeHealthFlight.Do("refresh", func() (any, error) {
		// Another refresh may have completed between this caller's initial
		// miss and its election into the singleflight group.
		if entry := s.cachedStoreHealthEntry(time.Now()); entry != nil {
			return entry, nil
		}

		s.storeHealthMu.Lock()
		compute := s.storeHealthComputer
		if compute == nil {
			compute = s.computeStoreHealth
		}
		s.storeHealthMu.Unlock()

		// The refresh is shared by every concurrent status request, so its
		// lifetime must not depend on whichever request won the flight. The
		// store read applies its own bounded timeout downstream.
		health, err := compute(context.WithoutCancel(ctx))
		if err != nil {
			return nil, err
		}
		completedAt := time.Now()

		s.storeHealthMu.Lock()
		s.storeHealthEntry = health
		s.storeHealthExpires = completedAt.Add(storeHealthCacheTTL)
		s.storeHealthMu.Unlock()
		return health, nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*StatusStoreHealth), nil
}

func (s *Server) cachedStoreHealthEntry(now time.Time) *StatusStoreHealth {
	s.storeHealthMu.Lock()
	defer s.storeHealthMu.Unlock()
	if s.storeHealthEntry != nil && now.Before(s.storeHealthExpires) {
		return s.storeHealthEntry
	}
	return nil
}

// computeStoreHealth measures the Dolt store on disk and the latest
// gc.store.maintenance event via the server's State. Returns nil when
// the city path is empty (no state to measure against).
func (s *Server) computeStoreHealth(ctx context.Context) (*StatusStoreHealth, error) {
	cityPath := s.state.CityPath()
	if cityPath == "" {
		return nil, nil
	}
	// WalkSize is a synchronous, uncancellable disk walk; the
	// storeHealthCacheTTL cache bounds how often it runs. Plumbing
	// context/timeout through WalkSize is deferred until it shows up
	// in profiles.
	size := storehealth.WalkSize(storehealth.StorePath(cityPath))
	rows, err := countBeadStoreRows(ctx, s.state, s.state.CityBeadStore())
	if err != nil {
		return nil, err
	}
	lastAt, lastStatus := storehealth.LastMaintenance(s.state.EventProvider())
	// countBeadStoreRows returns an error (handled above) rather than a
	// fabricated count on every failure path, and refuses a zero the store's
	// own row witness contradicts, so rows here is a count this process holds
	// no evidence against. That is what the true below asserts.
	h := storehealth.Compute(cityPath, size, rows, true, lastAt, lastStatus)
	return statusStoreHealthFromDomain(h), nil
}

// statusStoreHealthFromDomain adapts storehealth.Health to the wire
// type StatusStoreHealth, serializing LastGCAt to RFC3339 UTC.
// RowsMeasured is carried across verbatim rather than derived from
// LiveRows: an unmeasured count and a genuinely empty store are both
// zero, and telling them apart is the whole reason the flag exists.
func statusStoreHealthFromDomain(h storehealth.Health) *StatusStoreHealth {
	out := &StatusStoreHealth{
		Path:         h.Path,
		SizeBytes:    h.SizeBytes,
		LiveRows:     h.LiveRows,
		RowsMeasured: h.RowsMeasured,
		RatioMB:      h.RatioMB,
		Warning:      h.Warning,
		ThresholdMB:  h.ThresholdMB,
	}
	if !h.LastGCAt.IsZero() {
		out.LastGCAt = h.LastGCAt.UTC().Format(time.RFC3339)
		out.LastGCStatus = h.LastGCStatus
	}
	return out
}

// countBeadStoreRows returns the number of retained beads in store, including
// open and closed beads. A nil store and measurement failures are returned as
// errors so callers do not mistake an unavailable denominator for zero, and so
// is a zero the store's own beads.RowWitness contradicts (measuredStoreRows
// carries why a zero needs corroborating when the other counts do not). Errors
// name which branch answered: each can produce a zero, they fail for different
// reasons, and after the fact nothing else recovers which one it was.
//
// The closed-inclusive query is never answerable from the in-memory cache, so
// the count prefers the hydration-free beads.Counter path (the #1896
// follow-up): hydrating tens of thousands of closed rows cannot finish inside
// statusStoreReadTimeout on a long-lived city, which left store_health
// permanently absent. A bd-backed store has no Counter and is asked for the
// size of its ledger instead (countLedgerRows). The hydrating List fallback
// remains for the rest; that path is the store-health block's exposure to
// ga-cdmx6x's bd-child leak, covered by statusListStoreWithTimeout's
// state.ScopedStoreLike wiring the same way as the work-count fallback.
func countBeadStoreRows(ctx context.Context, state State, store beads.Store) (int, error) {
	if store == nil {
		return 0, errors.New("counting retained bead rows: store unavailable")
	}
	query := beads.ListQuery{AllowScan: true, IncludeClosed: true}
	if counter, ok := store.(beads.Counter); ok {
		// cachedStoreHealth strips the request deadline, so bound the count
		// here the same way the status handler bounds its store reads.
		reqCtx, cancel := context.WithTimeout(ctx, statusStoreReadTimeout)
		n, err := counter.Count(reqCtx, query)
		cancel()
		if err == nil {
			return measuredStoreRows(store, n, countBranchCounter)
		}
		if !errors.Is(err, beads.ErrCountUnsupported) {
			return 0, fmt.Errorf("counting retained bead rows: %s: %w", countBranchCounter, err)
		}
	}
	n, err := countLedgerRows(ctx, state, store)
	if err == nil {
		return measuredStoreRows(store, n, countBranchLedger)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		// The list reads far more than the count did, so a second budget spent
		// on it could only end the same way.
		return 0, fmt.Errorf("counting retained bead rows: %s: %w", countBranchLedger, err)
	}
	list, err := statusListStoreWithTimeout(ctx, state, store, query)
	if err != nil {
		return 0, fmt.Errorf("counting retained bead rows: %s: %w", countBranchList, err)
	}
	return measuredStoreRows(store, len(list), countBranchList)
}

// countLedgerRows asks a bd-backed store for the size of its ledger as one
// number (beads.RetainedRowCounter). It reads through the clone ScopedStoreLike
// binds to the read budget, so an overrun kills the bd child. Any other store,
// and a bd that cannot count this way, is an error the caller answers with a
// list.
func countLedgerRows(ctx context.Context, state State, store beads.Store) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, ledgerCountTimeout)
	defer cancel()
	ended := func() error {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("count timed out: %w", reqCtx.Err())
		}
		return reqCtx.Err()
	}
	if reqCtx.Err() != nil {
		return 0, ended()
	}
	type countResult struct {
		rows int
		err  error
	}
	done := make(chan countResult, 1)
	go func() {
		// Resolution runs inside the timed goroutine for the reason
		// statusListStoreWithTimeout gives: parts of it do not watch the context.
		scoped, err := state.ScopedStoreLike(reqCtx, store)
		if err != nil {
			done <- countResult{err: fmt.Errorf("resolving scoped store: %w", err)}
			return
		}
		counter, ok := scoped.(beads.RetainedRowCounter)
		if !ok {
			done <- countResult{err: beads.ErrCountUnsupported}
			return
		}
		n, err := counter.CountRetainedRows()
		done <- countResult{rows: n, err: err}
	}()
	select {
	case result := <-done:
		if result.err != nil && reqCtx.Err() != nil {
			return 0, ended()
		}
		return result.rows, result.err
	case <-reqCtx.Done():
		return 0, ended()
	}
}

// The three branches countBeadStoreRows can answer from, as they appear in its
// errors. A zero observed in the field was previously attributable only by
// working out which store the city had open at the time, which is a question
// the status response no longer makes anyone answer.
const (
	countBranchCounter = "counter fast path"
	countBranchLedger  = "ledger count"
	countBranchList    = "hydrating list fallback"
)

// errRowCountContradicted marks a zero row count the store's own row witness
// disproves. It is a sentinel so tests and any later caller can recognize the
// condition without matching message text.
var errRowCountContradicted = errors.New("store answered zero for a whole-ledger read after already returning rows in this process")

// measuredStoreRows passes a row count through when it can stand as a
// measurement, and turns it into an error when it cannot.
//
// Only zero is ever in question. It is the one answer the store-health
// denominator cannot use, since storehealth.Compute already refuses to derive
// the ratio or the warning from it, and it is also what a read that could not
// see its ledger produces, byte-identically to a real empty store.
// beads.RowWitness is the cheap disproof: a store that has already handed this
// process a row is not empty, so a whole-ledger read of it answering zero
// measured nothing.
//
// Returning an error rather than a zero is what routes the outcome into the
// machinery that already exists for an unavailable count: computeStoreHealth
// returns nil, the status handler records a `store health:` partial error, and
// the block is omitted instead of rendering `Live rows: 0` and a ratio derived
// from a count nobody took. The status response still serves, one block lighter
// and with the reason attached.
//
// A store with no witness, or one this process has not yet seen return a row,
// keeps the prior behavior and its zero. That is deliberate: a genuinely
// empty ledger must still report a healthy zero, and RowWitness proves only
// presence, never absence.
func measuredStoreRows(store beads.Store, rows int, branch string) (int, error) {
	if rows > 0 {
		return rows, nil
	}
	witness, ok := store.(beads.RowWitness)
	if !ok || !witness.SawRows() {
		return rows, nil
	}
	return 0, fmt.Errorf("counting retained bead rows: %s: %w", branch, errRowCountContradicted)
}
