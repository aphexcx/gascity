package orders

import (
	"context"
	"errors"

	"github.com/gastownhall/gascity/internal/beads"
)

// retentionGrowth is the factor between the limits of two reads of one floor. It
// weighs rows bd sends for nothing against bd processes started.
const retentionGrowth = 4

// growingRetentionQuery returns query in the form a store behind bd cuts at the
// query's limit, and reports whether reader is such a store. bd resumes a list
// after no row, so walkGrowingRetentionRead raises the limit where a store with
// exact pages would take the next page.
func growingRetentionQuery(reader beads.LiveReader, query beads.ListQuery) (beads.ListQuery, bool) {
	query.Sort = beads.SortCreatedDesc
	query.AllowBackingCreatedLimit = true
	query.BDListOnly = true
	return query, beads.ReaderBoundsListPages(reader, query)
}

// walkGrowingRetentionRead hands visit one result of query after another, each
// with a higher limit, until visit reports that it is done or a result holds
// every row that matches. visit returns the labels whose rows the next read may
// leave out. The results overlap, so visit must accept a row twice.
//
// bd merges the two copies of an ID after its cut, which can halve a result that
// left rows behind. Only a result below half its limit proves the end.
//
// A label bd cannot exclude leaves nothing for bd to cut; the walk then ends
// with one read without a limit. warnings holds the identified row-decoding
// errors of usable results.
func walkGrowingRetentionRead(ctx context.Context, reader beads.LiveReader, query beads.ListQuery, visit func([]beads.Bead) (exclude []string, done bool)) (warnings, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := reader.List(query)
		skipped := beads.SkippedListRowIDs(err)
		if err != nil && len(skipped) == 0 {
			return nil, err
		}
		warnings = errors.Join(warnings, err)
		exclude, done := visit(page)
		if done || query.Limit == 0 || 2*(len(page)+len(skipped)) < query.Limit {
			return warnings, nil
		}
		query.ExcludeLabels = append(query.ExcludeLabels, exclude...)
		query.Limit *= retentionGrowth
		if !beads.ReaderBoundsListPages(reader, query) {
			query.Limit = 0
		}
	}
}
