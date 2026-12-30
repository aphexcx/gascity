package beads

import (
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
//     from memory. A reader that wants the mail too asks through ListWithMail.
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

// ListWithMail answers query through list, a CachingStore's List or that of a
// store around one, together with the mail that list leaves out when it answers
// from memory. A store that holds its mail answers the same; it is asked twice.
// Mail that cannot be read makes the answer a PartialResultError.
func ListWithMail(list func(ListQuery) ([]Bead, error), query ListQuery) ([]Bead, error) {
	rows, err := list(query)
	if err != nil && !IsPartialResult(err) {
		return rows, err
	}
	if query.Type != "" || query.EmptyType || slices.Contains(query.ExcludeTypes, mailBeadType) ||
		query.Live || query.IncludesClosed() || query.ParentID != "" {
		return rows, err // rows without mail were asked for, or the store itself answered
	}
	mailQuery := query
	mailQuery.Type = mailBeadType
	mail, mailErr := list(mailQuery)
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
