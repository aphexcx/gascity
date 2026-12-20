package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// clearReopenedWorkRecords retires the previous round's work record on every
// bead a successful `gc bd reopen` or `gc bd update --status open` moved from
// closed back to open (beads.ReopenedWorkRecordReset). Without it a ticket
// reopened for a fix round keeps gc.work_outcome=shipped, Ready leaves it out,
// and no lane ever claims the new round.
//
// The prior state is the write guard's own pre-mutation read, so a bead the
// guard could not read is left alone: without it the transition is unknown,
// and releasing an in_progress bead to open must keep its record. Each bead is
// re-read live before the write, so a reopen that did not land never loses its
// closed record; that re-read, not bd's exit code, decides, because bd can
// reopen some ids of a batch and still exit non-zero. Returns the exit code to
// report: bd's own non-zero code, or 1 when a clear failed after bd succeeded,
// after naming the one command that finishes it by hand.
func clearReopenedWorkRecords(code int, bdArgs []string, store beads.Store, prior map[string]beads.Bead, stderr io.Writer) int {
	if store == nil || len(prior) == 0 || !bdArgsReopen(bdArgs) {
		return code
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous {
		return code
	}
	for _, id := range ids {
		before, known := prior[id]
		if !known {
			continue
		}
		reset := beads.ReopenedWorkRecordReset(before)
		if reset == nil {
			continue
		}
		now, err := liveBeadRead(store, id)
		if err != nil && code != 0 {
			// bd already reported its own failure and the bead's state is
			// unknown: a closed record is never cleared on a guess.
			continue
		}
		if err == nil && now.Status != "open" {
			continue
		}
		if err == nil {
			err = store.SetMetadataBatch(id, reset)
		}
		if err != nil {
			fmt.Fprintf(stderr, "gc bd: reopened %s but could not clear the work record of its earlier round: %v; finish it with: %s\n", //nolint:errcheck // best-effort stderr
				id, err, reopenedWorkRecordRepairCommand(id))
			if code == 0 {
				code = 1
			}
		}
	}
	return code
}

// reopenedWorkRecordRepairCommand is the hand command that clears a stale work
// record on one bead.
func reopenedWorkRecordRepairCommand(id string) string {
	return "gc bd update " + id +
		" --unset-metadata " + beadmeta.WorkOutcomeMetadataKey +
		" --unset-metadata " + beadmeta.WorkCommitMetadataKey
}

// bdArgsReopen reports whether a bd invocation moves its beads to open: the
// reopen verb, or an update whose last status assignment is open.
func bdArgsReopen(bdArgs []string) bool {
	cmdArgs := bdCommandFirstArgs(bdArgs)
	if len(cmdArgs) == 0 {
		return false
	}
	switch cmdArgs[0] {
	case "reopen":
		return true
	case "update":
		status, seen := bdUpdateStatus(cmdArgs)
		return seen && strings.EqualFold(strings.TrimSpace(status), "open")
	default:
		return false
	}
}
