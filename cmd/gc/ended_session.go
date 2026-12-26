package main

import (
	"maps"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	endedByOperatorClose  = "closed by gc session close"
	endedByDrainAck       = "session acknowledged its drain while it held this work"
	endedWithNoOpenHolder = "no open session holds this work any more"
)

// endedSession is what a release writes on in_progress work about the session it
// takes that work from, so the next claimant learns that somebody was at it. The
// record rides the release's own write and `gc hook --claim` clears it with the
// claim's own stamp, so it costs no write and is told once.
type endedSession struct {
	id     string
	reason string
}

// endedSessionOf reads the record off a session bead that carries its
// close_reason (see closedFor).
func endedSessionOf(sessionBead beads.Bead) endedSession {
	return endedSession{id: sessionBead.ID, reason: sessionBead.Metadata["close_reason"]}
}

// closedFor returns sessionBead, read before its close, with the reason that
// close was made for.
func closedFor(sessionBead beads.Bead, reason string) beads.Bead {
	metadata := maps.Clone(sessionBead.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	metadata["close_reason"] = session.CanonicalCloseReason(reason)
	sessionBead.Metadata = metadata
	return sessionBead
}

// endedHolderOf is the record for work whose holder has no open session bead
// left to read: the session that last claimed it, or else its assignee.
func endedHolderOf(work beads.Bead) endedSession {
	id := strings.TrimSpace(work.Metadata[beadmeta.SessionIDMetadataKey])
	if id == "" {
		id = strings.TrimSpace(work.Assignee)
	}
	return endedSession{id: id, reason: endedWithNoOpenHolder}
}

// recordOn adds the record to the metadata of the write that releases work. Work
// that was only assigned, never begun, gets none.
func (e endedSession) recordOn(metadata map[string]string, work beads.Bead) {
	if work.Status != "in_progress" || e.id == "" {
		return
	}
	metadata[beadmeta.EndedSessionIDMetadataKey] = e.id
	metadata[beadmeta.EndedSessionReasonMetadataKey] = e.reason
}

// previousSessionOfClaim returns the session that ended while it held work, and
// why it ended, for the session currentID now claiming it. Work adopted with its
// assignee still on it was never released, so it carries no record; the session
// that last claimed it is named instead, with no reason.
func previousSessionOfClaim(work beads.Bead, adopted bool, currentID string) (id, reason string) {
	id = strings.TrimSpace(work.Metadata[beadmeta.EndedSessionIDMetadataKey])
	reason = strings.TrimSpace(work.Metadata[beadmeta.EndedSessionReasonMetadataKey])
	if id == "" && adopted && currentID != "" {
		id = strings.TrimSpace(work.Metadata[beadmeta.SessionIDMetadataKey])
	}
	if id == "" || id == currentID {
		return "", ""
	}
	return id, reason
}
