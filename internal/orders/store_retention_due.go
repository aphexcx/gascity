package orders

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// LegacyRetentionBucket is the retention bucket key used for closed tracking
// beads whose order name cannot be resolved from either an order-run label or a
// legacy order:<name> title.
const LegacyRetentionBucket = "\x00legacy-unscoped-order-tracking"

const retentionDuePageLimit = 1000

// RetentionReadOptions configures ClosedRunsForRetentionDueContext.
type RetentionReadOptions struct {
	// Cutoff is the exclusive upper bound on a run's retention reference time
	// (UpdatedAt when non-zero, otherwise CreatedAt). Runs whose reference time
	// is strictly before Cutoff are past TTL; runs at or after Cutoff are young.
	// A zero Cutoff falls back to ClosedRunsForRetentionContext.
	Cutoff time.Time
	// RetainLast is the per-order keep floor: the newest RetainLast closed runs
	// of each order bucket are retained regardless of age.
	RetainLast int
	// OnlyOrders, when non-empty, restricts selection to the listed scoped order
	// names and skips unresolvable-name legacy runs.
	OnlyOrders map[string]struct{}
}

// RetentionReferenceTime returns the timestamp retention uses to rank a closed
// tracking run within its order bucket and compare it against the TTL cutoff:
// UpdatedAt when recorded, falling back to CreatedAt.
func RetentionReferenceTime(run OrderRun) time.Time {
	if !run.UpdatedAt.IsZero() {
		return run.UpdatedAt
	}
	return run.CreatedAt
}

// SelectRetentionEligibleRuns applies the closed-tracking retention selection
// rules (bucketing, per-order keep floor, legacy bucket, optional order filter,
// and exclusive TTL cutoff) in deterministic order: sorted bucket key, then
// reference time descending, then ID descending within each bucket.
func SelectRetentionEligibleRuns(runs []OrderRun, cutoff time.Time, retainLast int, onlyOrders map[string]struct{}) []OrderRun {
	if retainLast < 0 {
		retainLast = 0
	}
	byBucket := make(map[string][]OrderRun)
	for _, run := range runs {
		bucket := run.Scoped
		if len(onlyOrders) > 0 {
			if bucket == "" {
				continue
			}
			if _, ok := onlyOrders[bucket]; !ok {
				continue
			}
		} else if bucket == "" {
			bucket = LegacyRetentionBucket
		}
		byBucket[bucket] = append(byBucket[bucket], run)
	}
	buckets := make([]string, 0, len(byBucket))
	for bucket := range byBucket {
		buckets = append(buckets, bucket)
	}
	sort.Strings(buckets)

	var eligible []OrderRun
	for _, bucket := range buckets {
		group := byBucket[bucket]
		sort.Slice(group, func(i, j int) bool {
			left := RetentionReferenceTime(group[i])
			right := RetentionReferenceTime(group[j])
			if left.Equal(right) {
				return group[i].ID > group[j].ID
			}
			return left.After(right)
		})
		if len(group) <= retainLast {
			continue
		}
		for _, run := range group[retainLast:] {
			if !RetentionReferenceTime(run).Before(cutoff) {
				continue
			}
			eligible = append(eligible, run)
		}
	}
	return eligible
}

// ClosedRunsForRetentionDue is ClosedRunsForRetentionDueContext with
// context.Background().
func (s *Store) ClosedRunsForRetentionDue(opts RetentionReadOptions) ([]OrderRun, error) {
	return s.ClosedRunsForRetentionDueContext(context.Background(), opts)
}

// ClosedRunsForRetentionDueContext lists the closed tracking beads needed to
// compute retention eligibility for opts without hydrating young history for
// orders that have no due rows.
//
// First, it asks the store only for closed tracking beads before opts.Cutoff;
// if none are returned (a clean pass), it returns immediately without reading
// any young history. Second, only for orders that actually have due rows, it
// fetches up to opts.RetainLast newest closed rows for that order's
// order-run:<name> label to determine how many young rows satisfy the keep
// floor. Third, only for due buckets (including the unresolvable legacy bucket)
// that still have fewer than opts.RetainLast young rows, it reads unlabeled
// legacy order-tracking rows while excluding labeled orders.
//
// Neither floor read needs the order of a store's rows: a run is deleted for the
// number of young runs beside it, so a read may stop at opts.RetainLast young
// rows or when no further row exists, and nowhere else.
//
// ctx is checked before every backing List call; a canceled read returns no
// runs and ctx's error. Identified row-decoding warnings accompany usable runs.
func (s *Store) ClosedRunsForRetentionDueContext(ctx context.Context, opts RetentionReadOptions) ([]OrderRun, error) {
	if s.store.Store == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Cutoff.IsZero() {
		return s.ClosedRunsForRetentionContext(ctx)
	}
	if opts.RetainLast < 0 {
		opts.RetainLast = 0
	}

	reader := beads.HandlesFor(s.store.Store).Live
	baseQuery := beads.ListQuery{
		Status:           "closed",
		Label:            labelOrderTracking,
		Sort:             beads.SortCreatedDescIDAsc,
		TierMode:         beads.TierBoth,
		Limit:            retentionDuePageLimit,
		SkipDependencies: true,
	}
	probeUpdated := baseQuery
	probeUpdated.UpdatedBefore = opts.Cutoff
	probeCreated := baseQuery
	probeCreated.CreatedBefore = opts.Cutoff

	pagesUpdated := beads.ReaderBoundsListPages(reader, probeUpdated)
	pagesCreated := beads.ReaderBoundsListPages(reader, probeCreated)
	pagesFloor := beads.ReaderBoundsListPages(reader, baseQuery)

	step1Query := baseQuery
	step1Paged := false
	step1UsedCreatedBefore := false
	switch {
	case !pagesUpdated && pagesCreated:
		// NativeDoltStore pages by creation time but also returns UpdatedAt.
		// A row created before the cutoff may have closed recently, so use
		// its reference time below to decide whether it is due.
		step1Query.CreatedBefore = opts.Cutoff
		step1Paged = true
		step1UsedCreatedBefore = true
	case pagesUpdated:
		step1Query.UpdatedBefore = opts.Cutoff
		step1Paged = true
	default:
		step1Query.UpdatedBefore = opts.Cutoff
		step1Query.Limit = 0
	}

	var warnings error
	var out []OrderRun
	seen := make(map[string]bool)
	dueBuckets := make(map[string]bool)
	youngCounts := make(map[string]int)

	acceptBucket := func(name string) bool {
		if len(opts.OnlyOrders) == 0 {
			return true
		}
		if name == "" {
			return false
		}
		_, ok := opts.OnlyOrders[name]
		return ok
	}

	recordRun := func(b beads.Bead) {
		if seen[b.ID] || !IsTrackingBead(b) {
			return
		}
		name, _ := NameFromTrackingBead(b)
		if !acceptBucket(name) {
			return
		}
		seen[b.ID] = true
		run := decodeRun(name, b)
		out = append(out, run)
		if RetentionReferenceTime(run).Before(opts.Cutoff) {
			dueBuckets[name] = true
		} else {
			youngCounts[name]++
		}
	}

	var cutRows []beads.Bead // The rows of runs known from results that bd cut.
	var proof *beads.SinglePlaneProof
	bdCannotName := make(map[string]bool) // Due jobs whose label no bd flag can carry.
	recordCutRun := func(b beads.Bead) {
		known := len(out)
		recordRun(b)
		if len(out) > known {
			cutRows = append(cutRows, b)
		}
	}
	finish := func() ([]OrderRun, error) {
		if len(cutRows) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !proof.Holds(cutRows) {
				// A run may sit in both of bd's planes, with two copies. Only a
				// whole read settles which one counts. It also finds young runs
				// that a label bd cannot name misses. Counting them would delete
				// runs that the floor of such a job keeps today.
				found := make(map[string]string)
				for _, run := range out {
					if !RetentionReferenceTime(run).Before(opts.Cutoff) {
						found[run.ID] = run.Scoped
					}
				}
				whole, err := s.ClosedRunsForRetentionContext(ctx)
				return slices.DeleteFunc(whole, func(run OrderRun) bool {
					return bdCannotName[run.Scoped] && !RetentionReferenceTime(run).Before(opts.Cutoff) && found[run.ID] != run.Scoped
				}), err
			}
		}
		sortRetentionRuns(out)
		return out, warnings
	}

	// Step 1: read only closed tracking beads past the cutoff.
	visitedStep1 := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := reader.List(step1Query)
		if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
			return nil, err
		}
		warnings = errors.Join(warnings, err)
		for _, b := range page {
			recordRun(b)
		}
		if !step1Paged || len(page) < step1Query.Limit {
			break
		}
		for _, b := range page {
			for _, label := range b.Labels {
				if !strings.HasPrefix(label, labelOrderRunPrefix) || visitedStep1[label] {
					continue
				}
				orderQuery := step1Query
				orderQuery.Label = label
				orderQuery.SeekAfter = nil
				orderQuery.ExcludeLabels = nil
				if err := s.walkClosedRetentionPages(ctx, orderQuery, recordRun); err != nil {
					if len(beads.SkippedListRowIDs(err)) == 0 {
						if ctx.Err() != nil {
							return nil, err
						}
						return nil, fmt.Errorf("reading due retention label %q: %w", label, err)
					}
					warnings = errors.Join(warnings, err)
				}
				visitedStep1[label] = true
				step1Query.ExcludeLabels = append(step1Query.ExcludeLabels, label)
			}
		}
		last := page[len(page)-1]
		next := &beads.SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
		if step1Query.SeekAfter != nil && *next == *step1Query.SeekAfter {
			return nil, errors.New("retention due discovery page did not advance")
		}
		step1Query.SeekAfter = next
	}

	if len(dueBuckets) == 0 || opts.RetainLast == 0 {
		return finish()
	}

	// Deterministic bucket order for per-order keep-floor probes.
	dueNames := make([]string, 0, len(dueBuckets))
	for name := range dueBuckets {
		if name != "" {
			dueNames = append(dueNames, name)
		}
	}
	sort.Strings(dueNames)

	_, bdCuts := growingRetentionQuery(reader, beads.ListQuery{Status: "closed", Label: labelOrderTracking, TierMode: beads.TierBoth, Limit: 1})
	bdCuts = bdCuts && !pagesFloor
	if bdCuts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		proof = beads.StartSinglePlaneProof(reader)
	}

	// Step 2A: for each named order that has due rows, read only enough newest
	// closed order-run:<name> beads to establish whether opts.RetainLast young
	// rows already cover the keep floor.
	for _, name := range dueNames {
		if youngCounts[name] >= opts.RetainLast {
			continue
		}
		label := labelOrderRunPrefix + name
		if pagesFloor {
			floorLimit := opts.RetainLast
			if floorLimit > retentionDuePageLimit {
				floorLimit = retentionDuePageLimit
			}
			q := beads.ListQuery{
				Status:           "closed",
				Label:            label,
				Sort:             beads.SortCreatedDescIDAsc,
				TierMode:         beads.TierBoth,
				Limit:            floorLimit,
				SkipDependencies: true,
			}
			for {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				page, err := reader.List(q)
				if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
					return nil, fmt.Errorf("reading retention keep floor for %q: %w", name, err)
				}
				warnings = errors.Join(warnings, err)
				hitOldCreated := false
				for _, b := range page {
					if step1UsedCreatedBefore && b.CreatedAt.Before(opts.Cutoff) {
						hitOldCreated = true
					}
					if !IsTrackingBead(b) {
						continue
					}
					resolved, _ := NameFromTrackingBead(b)
					if resolved != name {
						continue
					}
					recordRun(b)
				}
				if youngCounts[name] >= opts.RetainLast || len(page) < q.Limit {
					break
				}
				if step1UsedCreatedBefore && hitOldCreated {
					break
				}
				last := page[len(page)-1]
				next := &beads.SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
				if q.SeekAfter != nil && *next == *q.SeekAfter {
					return nil, fmt.Errorf("retention floor page for %q did not advance", name)
				}
				q.SeekAfter = next
				q.Limit = retentionDuePageLimit
			}
			continue
		}

		// Non-paging store: try a bounded top-N probe first; if it returns a full
		// page without yet reaching RetainLast young tracking rows for this order
		// (e.g. non-tracking wisp roots, multi-label rows, or rows whose UpdatedAt
		// is newer than CreatedAt), fall back to one unpaged read for this label.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		probeQ := beads.ListQuery{
			Status:                   "closed",
			Label:                    label,
			Sort:                     beads.SortCreatedDesc,
			AllowBackingCreatedLimit: true,
			TierMode:                 beads.TierBoth,
			Limit:                    opts.RetainLast,
			SkipDependencies:         true,
		}
		if growing, ok := growingRetentionQuery(reader, probeQ); ok {
			warned, err := walkGrowingRetentionRead(ctx, reader, growing, func(page []beads.Bead) ([]string, bool) {
				for _, b := range page {
					if resolved, _ := NameFromTrackingBead(b); resolved == name {
						recordCutRun(b)
					}
				}
				return nil, youngCounts[name] >= opts.RetainLast
			})
			if err != nil {
				return nil, fmt.Errorf("reading retention keep floor for %q: %w", name, err)
			}
			warnings = errors.Join(warnings, warned)
			continue
		}
		recordFloorRun := recordRun
		if bdCuts {
			// bd reads this job's label as other labels. Its answer may miss runs
			// of the job, which keeps more of them, and it may hold one copy of a
			// run and miss the other.
			recordFloorRun = recordCutRun
			bdCannotName[name] = true
		}
		page, err := reader.List(probeQ)
		if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
			return nil, fmt.Errorf("reading retention keep floor for %q: %w", name, err)
		}
		warnings = errors.Join(warnings, err)
		for _, b := range page {
			if !IsTrackingBead(b) {
				continue
			}
			resolved, _ := NameFromTrackingBead(b)
			if resolved != name {
				continue
			}
			recordFloorRun(b)
		}
		if youngCounts[name] >= opts.RetainLast || len(page) < probeQ.Limit {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fullQ := beads.ListQuery{
			Status:           "closed",
			Label:            label,
			Sort:             beads.SortCreatedDescIDAsc,
			TierMode:         beads.TierBoth,
			SkipDependencies: true,
		}
		fullPage, err := reader.List(fullQ)
		if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
			return nil, fmt.Errorf("reading retention keep floor for %q: %w", name, err)
		}
		warnings = errors.Join(warnings, err)
		for _, b := range fullPage {
			if !IsTrackingBead(b) {
				continue
			}
			resolved, _ := NameFromTrackingBead(b)
			if resolved != name {
				continue
			}
			recordFloorRun(b)
		}
	}

	// Step 2B: only for due buckets (named or unresolvable "") whose keep floor
	// is still below opts.RetainLast after Step 2A, check unlabeled legacy
	// order-tracking beads (which carry no non-empty order-run:<name> label).
	needLegacy := make(map[string]bool)
	for name := range dueBuckets {
		if youngCounts[name] < opts.RetainLast {
			needLegacy[name] = true
		}
	}
	if len(needLegacy) == 0 {
		return finish()
	}

	excludeSet := make(map[string]bool, len(dueNames))
	excludeLabels := make([]string, 0, len(dueNames))
	for _, name := range dueNames {
		label := labelOrderRunPrefix + name
		excludeSet[label] = true
		excludeLabels = append(excludeLabels, label)
	}

	if pagesFloor {
		limit := len(needLegacy) * opts.RetainLast
		if limit < opts.RetainLast {
			limit = opts.RetainLast
		}
		if limit > retentionDuePageLimit {
			limit = retentionDuePageLimit
		}
		q := beads.ListQuery{
			Status:           "closed",
			Label:            labelOrderTracking,
			ExcludeLabels:    excludeLabels,
			Sort:             beads.SortCreatedDescIDAsc,
			TierMode:         beads.TierBoth,
			Limit:            limit,
			SkipDependencies: true,
		}
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			page, err := reader.List(q)
			if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
				return nil, fmt.Errorf("reading legacy retention keep floor: %w", err)
			}
			warnings = errors.Join(warnings, err)
			hitOldCreated := false
			newExcluded := 0
			for _, b := range page {
				if step1UsedCreatedBefore && b.CreatedAt.Before(opts.Cutoff) {
					hitOldCreated = true
				}
				hasRunLabel := false
				for _, label := range b.Labels {
					if _, ok := ScopedFromRunLabel(label); ok {
						hasRunLabel = true
						if !excludeSet[label] {
							excludeSet[label] = true
							q.ExcludeLabels = append(q.ExcludeLabels, label)
							newExcluded++
						}
					}
				}
				if hasRunLabel || !IsTrackingBead(b) {
					continue
				}
				resolved, _ := NameFromTrackingBead(b)
				if !needLegacy[resolved] {
					continue
				}
				recordRun(b)
				if youngCounts[resolved] >= opts.RetainLast {
					delete(needLegacy, resolved)
				}
			}
			if len(needLegacy) == 0 || len(page) < q.Limit {
				break
			}
			if step1UsedCreatedBefore && hitOldCreated {
				break
			}
			last := page[len(page)-1]
			next := &beads.SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
			if q.SeekAfter != nil && *next == *q.SeekAfter {
				return nil, errors.New("legacy retention floor page did not advance")
			}
			q.SeekAfter = next
			if newExcluded == 0 {
				q.Limit = retentionDuePageLimit
			}
		}
	} else if growing, ok := growingRetentionQuery(reader, beads.ListQuery{
		Status:           "closed",
		Label:            labelOrderTracking,
		ExcludeLabels:    excludeLabels,
		TierMode:         beads.TierBoth,
		Limit:            opts.RetainLast * retentionGrowth,
		SkipDependencies: true,
	}); ok {
		warned, err := walkGrowingRetentionRead(ctx, reader, growing, func(page []beads.Bead) ([]string, bool) {
			var newLabels []string
			for _, b := range page {
				hasRunLabel := false
				for _, label := range b.Labels {
					if _, ok := ScopedFromRunLabel(label); ok {
						hasRunLabel = true
						if !excludeSet[label] {
							excludeSet[label] = true
							newLabels = append(newLabels, label)
						}
					}
				}
				resolved, _ := NameFromTrackingBead(b)
				if hasRunLabel || !needLegacy[resolved] {
					continue
				}
				recordCutRun(b)
				if youngCounts[resolved] >= opts.RetainLast {
					delete(needLegacy, resolved)
				}
			}
			return newLabels, len(needLegacy) == 0
		})
		if err != nil {
			return nil, fmt.Errorf("reading legacy retention keep floor: %w", err)
		}
		warnings = errors.Join(warnings, warned)
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q := beads.ListQuery{
			Status:           "closed",
			Label:            labelOrderTracking,
			ExcludeLabels:    excludeLabels,
			Sort:             beads.SortCreatedDescIDAsc,
			TierMode:         beads.TierBoth,
			SkipDependencies: true,
		}
		page, err := reader.List(q)
		if err != nil && len(beads.SkippedListRowIDs(err)) == 0 {
			return nil, fmt.Errorf("reading legacy retention keep floor: %w", err)
		}
		warnings = errors.Join(warnings, err)
		for _, b := range page {
			hasRunLabel := false
			for _, label := range b.Labels {
				if _, ok := ScopedFromRunLabel(label); ok {
					hasRunLabel = true
					break
				}
			}
			if hasRunLabel || !IsTrackingBead(b) {
				continue
			}
			resolved, _ := NameFromTrackingBead(b)
			if !needLegacy[resolved] {
				continue
			}
			recordRun(b)
		}
	}

	return finish()
}

func sortRetentionRuns(out []OrderRun) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
}
