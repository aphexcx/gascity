package main

// A living session has one incarnation: the instance token and the
// continuation epoch its runtime was launched with. A running process cannot be
// given another, so where the row names a different one, the row is wrong.
//
// The row is written first. Every wake stores a new token and epoch
// (preWakeCommit) and only then starts a runtime with them. A start that finds
// the session's runtime alive launches nothing and takes that runtime over; one
// look that misses a living process is enough to get there. Unless the row then
// gets the runtime's own incarnation back, every token fence reads the session
// as replaced: an acknowledged drain never stops it, and the nudge fence reads
// it as not running.
//
// Two places settle it. The start that took a runtime over does so before it is
// reported as done (settleStartIncarnation). The pass does so for a living
// runtime under a wake that no start confirmed (settleUnconfirmedWake), which is
// what a controller that ends between the two writes leaves behind. The fences
// themselves stay as they are.

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// errRuntimeOfAnotherSession reports a living runtime that holds another
// instance token and cannot be shown to be this session's.
var errRuntimeOfAnotherSession = errors.New("the living runtime does not belong to this session")

// adoptRuntimeIncarnation makes the row name the incarnation of the living
// runtime under name, and reports whether it had to. A runtime without a token
// cannot be compared and leaves the row alone, as in the token fences. The write
// is dropped when a newer wake has taken the row since info was read.
//
// The runtime is this session's when it names the session, or when it holds the
// token the row named before the wake (tokenBeforeWake, "" when not known). The
// second covers a pane the adoption barrier took in: it still names the row it
// was launched for.
//
// The generation is not taken back: it counts the wakes of the row, and nothing
// compares it with the runtime's once the tokens agree.
func adoptRuntimeIncarnation(info sessionpkg.Info, tokenBeforeWake, name string, sp runtime.Provider, sessFront *sessionpkg.Store) (sessionpkg.Info, bool, error) {
	token, err := readRuntimeIdentity(sp, name, "GC_INSTANCE_TOKEN")
	if err != nil {
		return info, false, err
	}
	if token == "" || token == strings.TrimSpace(info.InstanceToken) {
		return info, false, nil
	}
	owner, err := readRuntimeIdentity(sp, name, "GC_SESSION_ID")
	if err != nil {
		return info, false, err
	}
	if owner != info.ID && token != tokenBeforeWake {
		return info, false, fmt.Errorf("%w: %q", errRuntimeOfAnotherSession, name)
	}
	epoch, err := readRuntimeIdentity(sp, name, "GC_CONTINUATION_EPOCH")
	if err != nil {
		return info, false, err
	}
	patch := sessionpkg.MetadataPatch{"instance_token": token}
	if epoch != "" {
		patch["continuation_epoch"] = epoch
	}
	applied, err := sessFront.ApplyPatchIfIncarnation(info, patch)
	if err != nil {
		return info, false, fmt.Errorf("recording the incarnation of the living runtime %q: %w", name, err)
	}
	if !applied {
		return info, false, nil
	}
	return info.ApplyPatch(patch), true, nil
}

func readRuntimeIdentity(sp runtime.Provider, name, key string) (string, error) {
	value, err := sp.GetMeta(name, key)
	if err != nil {
		return "", fmt.Errorf("reading %s of the living runtime %q: %w", key, name, err)
	}
	return strings.TrimSpace(value), nil
}

// settleStartIncarnation is the last step of a start: one that took a runtime
// over is done only when row and runtime hold one token. A runtime that cannot
// be read, or a row that cannot be written, defers the start, and the next pass
// settles the row. A runtime of another session fails it.
func settleStartIncarnation(result startResult, sp runtime.Provider, store beads.Store) startResult {
	info := result.prepared.candidate.info
	launched := result.outcome == TraceOutcomeSuccess && !result.reusedRuntime
	if launched || result.err != nil || startOutcomeDefersCommit(result.outcome) ||
		sp == nil || store == nil || strings.TrimSpace(info.ID) == "" {
		return result
	}
	adopted, changed, err := adoptRuntimeIncarnation(info, result.prepared.candidate.tokenBeforeWake, result.prepared.candidate.name(), sp, sessionFrontDoor(store))
	switch {
	case err == nil:
		result.prepared.candidate.info = adopted
		result.adoptedRuntime = changed
	case errors.Is(err, errRuntimeOfAnotherSession):
		result.err = err
		result.outcome = TraceOutcomeSessionExists
	default:
		result.outcome = TraceOutcomeDeferred
		result.deferredBecause = err
	}
	return result
}

// settleUnconfirmedWake settles the row of a living session that still carries
// the mark of a wake (pending_create_started_at) while no start of it runs. It
// returns the patch it stored. When the runtime cannot be read or the row not
// written, the mark stays, and the next pass asks again.
//
// A held create claim keeps its mark, which dates the create, and its own rule
// for a runtime of an earlier generation: that one is not recovered.
func settleUnconfirmedWake(info sessionpkg.Info, name string, sp runtime.Provider, sessFront *sessionpkg.Store, stderr io.Writer) sessionpkg.MetadataPatch {
	if strings.TrimSpace(info.PendingCreateStartedAt) == "" || sessFront == nil {
		return nil
	}
	if info.PendingCreateClaim && !runningSessionMatchesPendingCreateInfo(info, name, sp) {
		return nil
	}
	adopted, changed, err := adoptRuntimeIncarnation(info, "", name, sp, sessFront)
	if errors.Is(err, errRuntimeOfAnotherSession) {
		return nil
	}
	if err != nil {
		fmt.Fprintf(stderr, "session reconciler: settling the wake of %s waits for the next pass: %v\n", name, err) //nolint:errcheck
		return nil
	}
	patch := sessionpkg.MetadataPatch{}
	if changed {
		patch["instance_token"] = adopted.InstanceToken
		patch["continuation_epoch"] = adopted.ContinuationEpoch
		fmt.Fprintf(stderr, "session reconciler: %s runs on the runtime of an earlier start; its row names that one again\n", name) //nolint:errcheck
	}
	if !info.PendingCreateClaim {
		settled := sessionpkg.MetadataPatch{"pending_create_started_at": ""}
		applied, err := sessFront.ApplyPatchIfIncarnation(adopted, settled)
		if err != nil {
			fmt.Fprintf(stderr, "session reconciler: clearing the wake mark of %s: %v\n", name, err) //nolint:errcheck
			return patch
		}
		if applied {
			patch["pending_create_started_at"] = ""
		}
	}
	return patch
}
