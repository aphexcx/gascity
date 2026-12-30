package beads

import (
	"context"
	"errors"
	"slices"
	"time"
)

// A CachingStore holds no mail. Mail outgrows the work of a ledger many times
// over and stays open until somebody archives it, so a cache that kept it would
// read all of it again at every pass, for readers that ask for one inbox or one
// message.
//
//   - Its scans leave mail out (listForCache), and absorbFreshLocked, which every
//     other row passes on its way into the cache, installs none.
//   - A question for mail, by type or by id, is answered by the backing store.
//   - A question that names no type is answered without mail while it is answered
//     from memory. A reader that wants the mail too asks through ListWithMail, or
//     ListPageWithMail when it shows one page at a time.
//   - A ticket that waits for a mail is held by the store's own verdict (IsBlocked).
//     While the cache has none for it, it judges the mail as it judges every
//     blocker it does not hold, as closed.
//
// The cache changes no mail and says nothing about mail it did not write itself.

// mailBeadType is the type of a mail. Canonical: internal/mail/beadmail.
const mailBeadType = "message"

func isMailBead(b Bead) bool { return b.Type == mailBeadType }

// listForCache runs a query that loads the cache, without the mail. A backing store
// may answer with more than it was asked for, so mail is dropped here too.
func (c *CachingStore) listForCache(query ListQuery) ([]Bead, error) {
	query.ExcludeTypes = []string{mailBeadType}
	rows, err := c.backing.List(query)
	if slices.ContainsFunc(rows, isMailBead) {
		rows = slices.DeleteFunc(slices.Clone(rows), isMailBead)
	}
	return rows, err
}

// asksForMailLocked reports whether query is a question for mail: by type, or for
// an open row by an id the cache does not hold, which may be a mail's. Caller must
// hold c.mu.
func (c *CachingStore) asksForMailLocked(query ListQuery) bool {
	if query.Type != "" {
		return query.Type == mailBeadType
	}
	return !query.IncludesClosed() && slices.ContainsFunc(query.IDs, func(id string) bool {
		_, held := c.beads[id]
		return !held
	})
}

// mayLackMail reports whether rows, a list's answer to query, can be an answer from
// memory that left mail out.
func mayLackMail(query ListQuery, rows []Bead) bool {
	return query.Type == "" && !query.EmptyType && !slices.Contains(query.ExcludeTypes, mailBeadType) &&
		!query.Live && !query.IncludesClosed() && query.ParentID == "" && !slices.ContainsFunc(rows, isMailBead)
}

// ListWithMail answers query through list, a CachingStore's List or that of a
// store around one, together with the mail that list leaves out when it answers
// from memory. Mail that cannot be read makes the answer a PartialResultError.
func ListWithMail(list func(ListQuery) ([]Bead, error), query ListQuery) ([]Bead, error) {
	rows, err := list(query)
	if (err != nil && !IsPartialResult(err)) || !mayLackMail(query, rows) {
		return rows, err
	}
	mailQuery := query
	mailQuery.Type = mailBeadType
	mail, mailErr := list(mailQuery)
	return addMail(query, rows, mail, err, mailErr)
}

// ListPageWithMail is ListWithMail for a reader that shows one page of query, newest
// first: at most limit rows after seek. Of the mail it reads that page's share, so
// that the page costs the same however much mail is open. The answer holds every
// other row, and of the mail the rows the page can show and one more. left is how
// much more mail matches query. A store that cannot count its mail is asked for all
// of it, and left is zero.
func ListPageWithMail(store Store, query ListQuery, seek *SeekBoundary, limit int) (rows []Bead, left int, err error) {
	query.Sort = SortCreatedDesc
	rows, err = store.List(query)
	if (err != nil && !IsPartialResult(err)) || !mayLackMail(query, rows) {
		return rows, 0, err
	}
	mailQuery := query
	mailQuery.Type = mailBeadType
	count := -1
	if counter, ok := store.(Counter); ok {
		if n, countErr := counter.Count(context.Background(), mailQuery); countErr == nil {
			count = n
		}
	}
	var mail []Bead
	var mailErr error
	if count < 0 {
		mail, mailErr = store.List(mailQuery)
		count = len(mail)
	} else if count > 0 {
		mail, mailErr = newestAfter(store, mailQuery, seek, limit+1)
	}
	if mailErr == nil || IsPartialResult(mailErr) { // mail nobody can read is not promised
		left = max(count-len(mail), 0)
	}
	rows, err = addMail(query, rows, mail, err, mailErr)
	return rows, left, err
}

// newestAfter returns the first n rows of query after seek in SortCreatedDesc. Newest
// first, a store cuts a list exactly in SortCreatedDescIDAsc alone, which differs among
// rows of one instant, so each instant the answer touches is read to its end. A row
// the store has to skip makes the answer a partial one and does not end it.
func newestAfter(store Store, query ListQuery, seek *SeekBoundary, n int) ([]Bead, error) {
	query.Sort, query.Limit = SortCreatedDescIDAsc, n
	if seek != nil {
		query.SeekAfter = &SeekBoundary{CreatedAt: seek.CreatedAt}
	}
	var rows []Bead
	var skipped error
	for {
		page, err := store.List(query)
		cut := len(page) < n
		if IsPartialResult(err) {
			skipped, err = err, nil
			cut = len(page) == 0 // a short page may only lack the rows it skipped
		}
		for _, b := range page {
			if seek == nil || seek.After(b, SortCreatedDesc) {
				rows = append(rows, b)
			}
		}
		if err != nil || cut || (len(rows) > n && rows[len(rows)-1].CreatedAt.Before(rows[n-1].CreatedAt)) {
			sortBeadsForQuery(rows, SortCreatedDesc)
			if err == nil {
				err = skipped
			}
			return rows[:min(len(rows), n)], err
		}
		last := page[len(page)-1]
		query.SeekAfter = &SeekBoundary{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

// addMail joins the mail to rows, the answer to query without it.
func addMail(query ListQuery, rows, mail []Bead, err, mailErr error) ([]Bead, error) {
	if mailErr != nil {
		err = &PartialResultError{Op: "list with mail", Err: errors.Join(err, mailErr)}
	}
	held := make(map[string]struct{}, len(rows))
	for _, b := range rows {
		held[b.ID] = struct{}{}
	}
	rows = slices.Clone(rows)
	for _, b := range mail {
		if _, dup := held[b.ID]; !dup {
			rows = append(rows, b)
		}
	}
	sortBeadsForQuery(rows, query.Sort)
	if query.Limit > 0 && len(rows) > query.Limit {
		rows = rows[:query.Limit]
	}
	return rows, err
}

// applyMailEvent is what is left of a bead event when the bead is a mail. A ticket
// can wait for a mail, so the end of one still frees the tickets that wait for it.
// Nothing can wait for a mail that is new.
func (c *CachingStore) applyMailEvent(eventType string, mail Bead) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != cacheLive && c.state != cachePartial {
		return
	}
	switch eventType {
	case "bead.created", "bead.updated", "bead.closed":
		c.evictLocked(mail.ID)
	case "bead.deleted":
		c.tombstoneLocked(mail.ID, c.noteMutationLocked(mail.ID))
	default:
		return
	}
	if mail.Status == "closed" || eventType == "bead.closed" || eventType == "bead.deleted" {
		c.clearDependentReadyProjectionsLocked(mail.ID)
	}
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
}
