package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// clearReopenedWorkRecords retires the previous round's work record on every
// bead a `gc bd reopen` or `gc bd update --status open` moved from closed back
// to open (beads.ReopenedWorkRecordReset). Without it a ticket
// reopened for a fix round keeps gc.work_outcome=shipped, Ready leaves it out,
// and no lane ever claims the new round.
//
// It clears only the earlier round's own record, never a value set since. A
// command that writes either work-record key itself, in any spelling the write
// guard parses, clears nothing (bdArgsWriteWorkRecord). Otherwise a key is
// cleared only while it still holds the value the write guard read before the
// reopen, by the store's compare-and-set; a store without one clears nothing.
// Each value kept gets one stderr line naming the bead, the key and why.
//
// The prior state is the write guard's own pre-mutation read, so a bead the
// guard could not read is left alone: without it the transition is unknown,
// and releasing an in_progress bead to open must keep its record. Each bead is
// re-read live by the exact-id list (beads.ReadExactID, which never moves
// .beads/last-touched) before the write, so a reopen that did not land never
// loses its closed record; that re-read, not bd's exit code, decides, because
// bd can reopen some ids of a batch and still exit non-zero. Returns the exit
// code to report: bd's own non-zero code, or 1 when a clear failed after bd
// succeeded, after naming the one command that finishes it by hand.
func clearReopenedWorkRecords(code int, bdArgs []string, store beads.Store, prior map[string]beads.Bead, stderr io.Writer) int {
	if store == nil || len(prior) == 0 || !bdArgsReopen(bdArgs) {
		return code
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous {
		return code
	}
	commandWrites := bdArgsWriteWorkRecord(bdArgs)
	reader := beads.HandlesFor(store).Live
	for _, id := range ids {
		before, known := prior[id]
		if !known || beads.ReopenedWorkRecordReset(before) == nil {
			continue
		}
		now, err := beads.ReadExactID(reader, id)
		switch {
		case err != nil && code != 0:
			// bd already reported its own failure and the bead's state is
			// unknown: a closed record is never cleared on a guess.
			continue
		case err != nil && commandWrites:
			// bd succeeded and the command wrote the record itself: there is
			// nothing to clear, so the unreadable value is no failure.
			for _, key := range reopenedWorkRecordKeys {
				reportKeptWorkRecordKey(stderr, id, key, "this command sets the work record itself, so the reopen clears none of it")
			}
			continue
		case err != nil:
			code = reportFailedWorkRecordClear(stderr, id, err, reopenedWorkRecordKeys, code)
			continue
		case now.Status != "open":
			continue
		}
		if failed, err := retireReopenedWorkRecord(store, id, before, now, commandWrites, stderr); err != nil {
			code = reportFailedWorkRecordClear(stderr, id, err, failed, code)
		}
	}
	return code
}

// reopenedWorkRecordKeys are the work-record keys a reopen retires, in the
// order every line and hand command names them.
var reopenedWorkRecordKeys = []string{beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkCommitMetadataKey}

// retireReopenedWorkRecord clears each work-record key of a reopened bead that
// still holds the value its earlier round closed with, by the store's
// compare-and-set, and keeps every other value with one line on stderr. Every
// key is checked even after another key's clear failed; it returns the keys
// whose clear failed and the first such error.
func retireReopenedWorkRecord(store beads.Store, id string, before, now beads.Bead, commandWrites bool, stderr io.Writer) ([]string, error) {
	writer, canCompare := beads.ConditionalWriterFor(store)
	var (
		failed   []string
		firstErr error
	)
	for _, key := range reopenedWorkRecordKeys {
		earlier, live := before.Metadata[key], now.Metadata[key]
		var keep string
		switch {
		case live == "":
			continue
		case commandWrites:
			keep = fmt.Sprintf("%s=%s stays: this command sets the work record itself, so the reopen clears none of it", key, live)
		case live != earlier:
			keep = fmt.Sprintf("%s=%s is not the value its earlier round closed with (%q)", key, live, earlier)
		case !canCompare:
			keep = workRecordKeyWithoutCompare(id, key, live)
		}
		if keep == "" {
			swapped, err := writer.CompareAndSetMetadataKey(id, key, earlier, "")
			switch {
			case err == nil && swapped:
				continue
			case err == nil:
				keep = fmt.Sprintf("it no longer holds %s, the value read before the reopen", earlier)
			case beads.IsConditionalWriteUnsupported(err):
				keep = workRecordKeyWithoutCompare(id, key, live)
			default:
				failed = append(failed, key)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
		}
		reportKeptWorkRecordKey(stderr, id, key, keep)
	}
	return failed, firstErr
}

// workRecordKeyWithoutCompare says why a store without a compare-and-set keeps
// a key, and names the hand command that clears it.
func workRecordKeyWithoutCompare(id, key, live string) string {
	return fmt.Sprintf("this store cannot clear a key only while it is unchanged; clear %s=%s with: %s",
		key, live, reopenedWorkRecordRepairCommand(id, []string{key}))
}

// reportKeptWorkRecordKey prints the one line that says a reopen kept a key.
func reportKeptWorkRecordKey(stderr io.Writer, id, key, why string) {
	fmt.Fprintf(stderr, "gc bd: reopened %s but kept its %s: %s\n", id, key, why) //nolint:errcheck // best-effort stderr
}

// reportFailedWorkRecordClear names a clear that failed and the hand command
// that finishes it for the failed keys, and returns the exit code to report.
func reportFailedWorkRecordClear(stderr io.Writer, id string, err error, keys []string, code int) int {
	fmt.Fprintf(stderr, "gc bd: reopened %s but could not clear the work record of its earlier round: %v; finish it with: %s\n", //nolint:errcheck // best-effort stderr
		id, err, reopenedWorkRecordRepairCommand(id, keys))
	if code == 0 {
		return 1
	}
	return code
}

// bdArgsWriteWorkRecord reports whether a reopening bd command writes either
// work-record key itself, in any spelling the write guard parses
// (parseWorkRecordMetadataEdits): an update's --set-metadata,
// --unset-metadata or --metadata. A --metadata value the guard cannot read
// (an @file, or not a JSON object) counts as writing it. bd reopen takes no
// metadata flags.
func bdArgsWriteWorkRecord(bdArgs []string) bool {
	cmdArgs := bdCommandFirstArgs(bdArgs)
	if len(cmdArgs) == 0 || cmdArgs[0] != "update" {
		return false
	}
	edits, err := parseWorkRecordMetadataEdits(cmdArgs)
	if err != nil {
		return true
	}
	for _, edit := range edits.setMetadata {
		if key, _, _ := strings.Cut(edit, "="); isWorkRecordKey(key) {
			return true
		}
	}
	for _, key := range edits.unsetMetadata {
		if isWorkRecordKey(key) {
			return true
		}
	}
	if !edits.hasMetadataJSON {
		return false
	}
	value := strings.TrimSpace(edits.metadataJSON)
	var object map[string]json.RawMessage
	if strings.HasPrefix(value, "@") || json.Unmarshal([]byte(value), &object) != nil {
		return true
	}
	for key := range object {
		if isWorkRecordKey(key) {
			return true
		}
	}
	return false
}

// isWorkRecordKey reports whether a metadata key is one the reopen retires.
func isWorkRecordKey(key string) bool {
	key = strings.TrimSpace(key)
	return key == beadmeta.WorkOutcomeMetadataKey || key == beadmeta.WorkCommitMetadataKey
}

// reopenedWorkRecordRepairCommand is the hand command that clears the named
// work-record keys on one bead.
func reopenedWorkRecordRepairCommand(id string, keys []string) string {
	var b strings.Builder
	b.WriteString("gc bd update " + id)
	for _, key := range keys {
		b.WriteString(" --unset-metadata " + key)
	}
	return b.String()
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
