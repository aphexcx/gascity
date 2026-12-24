package tmux

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

const (
	nudgeDraftShapeOption = "@gc-nudge-draft-shape"
	nudgeHeldOption       = "@gc-nudge-held"
)

// holdForUnseenNudgePaste holds delivery to an empty composer while the mark of
// a full paste that Claude never showed still stands: until that paste renders,
// an empty composer cannot tell a late paste from a lost one. The hold is
// bounded. Once the composer has been read empty for NudgeUnseenPasteAge with
// no client attached, the mark is retired, the paste counts as lost, and the
// caller delivers. A nil receipt with a nil error means no such hold applies.
func (t *Tmux) holdForUnseenNudgePaste(target string, now time.Time) (*runtime.NudgeHeld, error) {
	payload, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
	if err != nil {
		return nil, fmt.Errorf("%w: checking unrendered paste ownership: %w", ErrNudgeDraftDeferred, err)
	}
	digest := strings.TrimSpace(payload)
	if len(digest) != len(runtime.NudgePayloadDigest("")) {
		return nil, nil
	}
	shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return nil, fmt.Errorf("%w: checking unrendered paste shape: %w", ErrNudgeDraftDeferred, err)
	}
	shape = strings.TrimSpace(shape)
	if parts := strings.Split(shape, ":"); len(parts) != 5 || parts[0] != digest || parts[4] != "" {
		return nil, nil
	}
	waiting := fmt.Errorf("%w: %w: %w: waiting for earlier paste to render", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched, runtime.ErrNudgePasteUnseen)
	// The shape carries this paste's digest and time, so the recorded first
	// sighting of the empty composer belongs to this paste alone.
	held, err := t.nudgeHeldReceipt(target, shape, "own_paste", time.Time{}, now)
	if err != nil {
		return held, errors.Join(waiting, err)
	}
	limit := t.cfg.NudgeUnseenPasteAge
	if limit <= 0 {
		limit = DefaultConfig().NudgeUnseenPasteAge
	}
	if time.Duration(held.AgeMS)*time.Millisecond < limit {
		return held, waiting
	}
	// Retire only the mark that was read, and only while no client is attached.
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{==:#{session_attached},0}}}", nudgeDraftPayloadOption, digest, nudgeDraftShapeOption, shape),
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftPayloadOption, ""}),
		"display-message -p draft-ownership-changed")
	if err != nil {
		return held, errors.Join(waiting, fmt.Errorf("retiring unseen paste: %w", err))
	}
	if strings.TrimSpace(out) != "" {
		return held, waiting
	}
	log.Printf("nudge: paste never shown, composer empty since %s; treating it as lost and resuming delivery target=%q", held.Since.Format(time.RFC3339Nano), target)
	return nil, nil
}

// lateSubmitConfirmDelay separates the two composer reads that must both be
// empty before a seen paste is recorded as submitted. One capture can land
// inside a redraw; a receipt is permanent.
const lateSubmitConfirmDelay = 250 * time.Millisecond

// recordLateNudgeSubmit reads an empty composer against the marks of the last
// paste. When that paste was seen in the composer of the process still running
// in the pane, belongs to a retry owner, and no client has attached since, the
// empty composer means its Enter took effect after the owner stopped looking.
// The owner's receipt is written before any caller clears those marks, so the
// owner's retry reports the submit and pastes nothing, whichever delivery reads
// the composer first. It returns the owner whose receipt it wrote, or "" when
// the marks prove no such submit. A mark or composer that cannot be read is an
// error: the caller must neither clear the marks nor paste.
func (t *Tmux) recordLateNudgeSubmit(session, target string, read func(string) composerReading) (string, error) {
	mark := func(option, what string) (string, error) {
		value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), option)
		if err != nil {
			return "", fmt.Errorf("%w: reading seen paste %s: %w", ErrNudgeDraftDeferred, what, err)
		}
		return strings.TrimSpace(value), nil
	}
	// An attachment empties this mark, and a pending or attached stage is prefixed.
	digest, err := mark(nudgeDraftPayloadOption, "ownership")
	if err != nil || len(digest) != len(runtime.NudgePayloadDigest("")) {
		return "", err
	}
	shape, err := mark(nudgeDraftShapeOption, "shape")
	if err != nil {
		return "", err
	}
	if parts := strings.Split(shape, ":"); len(parts) != 5 || parts[0] != digest || parts[4] == "" {
		return "", nil
	}
	// The receipt records a submit that happened. It is owed to a batch that
	// has since lost members as well: its survivors ran in that submit.
	identity, err := mark(nudgeDraftIdentityOption, "retry owner")
	if err != nil {
		return "", err
	}
	owner, owned := strings.CutPrefix(identity, digest+":")
	if !owned || owner == "" {
		return "", nil
	}
	program, err := mark(nudgeDraftProgramOption, "process")
	if err != nil {
		return "", err
	}
	if pid, err := strconv.ParseUint(program, 10, 64); err != nil || pid == 0 {
		return "", nil
	}
	if _, err := t.nudgeDraftOwnershipHook(session, target, false); errors.Is(err, errNudgeDraftHookNotFirst) {
		log.Printf("nudge: seen paste cannot be read as submitted target=%q: %v", target, err)
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("%w: checking seen paste ownership: %w", ErrNudgeDraftDeferred, err)
	}
	time.Sleep(lateSubmitConfirmDelay)
	lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
	if errors.Is(err, ErrNudgeDraftDeferred) {
		return "", nil // a client attached or the mark changed: nothing is proven
	}
	if err != nil {
		return "", fmt.Errorf("%w: confirming empty composer: %w", ErrNudgeDraftDeferred, err)
	}
	if again := read(strings.Join(lines, "\n")); !again.observed || again.draft != "" {
		return "", fmt.Errorf("%w: composer changed while reading a late submit", ErrNudgeDraftDeferred)
	}
	// Write the receipt only beside the marks that were read, in the process
	// that showed the paste, with no client attached.
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},#{pane_pid}},#{==:#{session_attached},0}}}}}",
			nudgeDraftPayloadOption, digest, nudgeDraftShapeOption, shape, nudgeDraftIdentityOption, identity, nudgeDraftProgramOption),
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), recoveredNudgeOption(owner), digest}),
		"display-message -p draft-ownership-changed")
	if err != nil {
		return "", fmt.Errorf("%w: recording late submit: %w", ErrNudgeDraftDeferred, err)
	}
	if strings.TrimSpace(out) != "" {
		return "", nil
	}
	log.Printf("nudge: paste seen in the composer has left it; recording its late submit target=%q digest=%s", target, digest)
	return owner, nil
}

// ownedPasteShape checks the recorded rendering. Until the first observation,
// only a confirmed full paste matches: shown as a single placeholder of its
// staged count, or inline as rows that read back as its text.
func ownedPasteShape(stored, shape, draft string) (time.Time, bool) {
	parts := strings.Split(shape, ":")
	pending := strings.HasPrefix(stored, "pending:")
	stored = strings.TrimPrefix(stored, "pending:")
	if len(parts) != 5 || parts[0] != stored || len(stored) != len(runtime.NudgePayloadDigest("")) {
		return time.Time{}, false
	}
	if _, err := strconv.ParseUint(stored, 16, 64); err != nil {
		return time.Time{}, false
	}
	at, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || at <= 0 {
		return time.Time{}, false
	}
	lines, err := strconv.Atoi(parts[2])
	if err != nil || lines < 0 {
		return time.Time{}, false
	}
	if parts[4] == "" {
		if _, err := strconv.ParseUint(parts[3], 16, 64); pending || len(parts[3]) != len(stored) || err != nil {
			return time.UnixMilli(at), false
		}
		if strings.Contains(draft, "[Pasted text #") {
			return time.UnixMilli(at), collapsedPasteHasLines(draft, lines)
		}
		return time.UnixMilli(at), lateInlineRenderingIs(draft, lines, parts[3])
	}
	if strings.Contains(draft, "[Pasted text #") {
		return time.UnixMilli(at), claudeCollapsedPaste.MatchString(draft) && runtime.NudgePayloadDigest(draft) == parts[4]
	}
	return time.UnixMilli(at), normalizedNudgeDigest(draft) == parts[3]
}

// retryRetainedPaste records a timestamped rendering whose departure could
// not be verified. An empty status means no retry receipt was established.
// Fence the owner's retry before waiting because Enter can still land.
//
// The rendering was either read still in the input line after submit
// verification, or it could not be read at all (hidden): after a submit that
// an idle pane answered by turning busy, a redraw drew over the input line.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892). It is taken three times: beside the retained mark, after the wait
// and immediately before the read of the input line that can acknowledge the
// message, and immediately before the one Enter this recheck may send. The
// reads after that Enter take no look: an Enter that was sent makes an emptied
// line evidence of a submit. A refused look sends no key and is returned as it
// is: a prompt it found ends the delivery as a pending interaction
// (deliverNudge).
//
// receiptFirst says the mark is owed as a retry receipt: a submit key of this
// delivery may still take, and without the receipt its owner's retry would
// find an empty line and paste a second copy. That is so for a hidden paste,
// and for a paste read in the line when the delivery has a retry owner and a
// submit key of its own went out (an Enter can be taken late, after the last
// read that showed the paste). The mark then comes first and the look after
// it. Recording it reads nothing from the line and sends no key, so a prompt
// cannot mislead it.
//
// Otherwise the first look comes before the mark, and refused it records
// none: nobody would read a receipt, and the mark would only hand the paste to
// the next delivery as "last seen in the line" while a prompt hides the line.
// That paste keeps its place behind the prompt and the retry finds it there.
//
// Refused after the mark, the paste keeps its mark, which the next delivery
// reads only after a look of its own (recoveredNudgeStatus).
func (t *Tmux) retryRetainedPaste(session, target, message, id, draft, prefix string, receiptFirst bool, look func() error) (runtime.NudgeSubmit, error) {
	digest := runtime.NudgePayloadDigest(message)
	var lookBeforeMark func() error
	if !receiptFirst {
		lookBeforeMark = look
	}
	if recorded, err := t.recordRetainedPaste(target, digest, id, draft, lookBeforeMark); err != nil || !recorded {
		return "", err
	}
	if look != nil && receiptFirst {
		// The receipt is in. A prompt that is already up ends the recheck
		// here, before its wait: nothing was read and no key is sent.
		if err := look(); err != nil {
			return runtime.NudgeSubmitUnconfirmed, err
		}
	}

	// A one-shot caller may never come back. Give the pane one chance to
	// settle while we still hold the session lock. Never re-paste.
	time.Sleep(submitDraftRecoveryBackoff)
	if _, err := t.nudgeDraftOwnershipHook(session, target, false); err != nil {
		return runtime.NudgeSubmitUnconfirmed, err
	}
	// The read below settles the delivery: a line read empty counts as a late
	// Enter and acknowledges the message. A prompt that came up during the
	// wait is drawn in place of the input line, so the look is taken again
	// immediately before that read. The receipt stands, so a refusal reports
	// the submit unconfirmed.
	if look != nil {
		if err := look(); err != nil {
			return runtime.NudgeSubmitUnconfirmed, err
		}
	}
	read := func(content string) composerReading { return t.readPaneComposer(target, content, prefix, true) }
	before, err := t.observeOwnedPaste(target, digest, draft, read)
	if err != nil {
		return runtime.NudgeSubmitUnconfirmed, err
	}
	if !before.drafted {
		return runtime.NudgeSubmitUnverified, nil
	}
	if before.busy {
		return runtime.NudgeSubmitNotSubmitted, nil
	}
	if err := t.submitOwnedPaste(session, target, digest, id, look); err != nil {
		return runtime.NudgeSubmitNotSubmitted, err
	}
	t.WakePaneIfDetached(session)
	time.Sleep(submitProofPollInterval)
	after, err := t.observeOwnedPaste(target, digest, draft, read)
	if err != nil {
		return runtime.NudgeSubmitUnconfirmed, err
	}
	if after.drafted {
		return runtime.NudgeSubmitNotSubmitted, nil
	}
	if after.busy {
		return runtime.NudgeSubmitConfirmed, nil
	}
	return runtime.NudgeSubmitUnverified, nil
}

// recordRetainedPaste records the retained mark of the paste whose recorded
// rendering is draft, under the retry identity id. It reports whether the mark
// is in. It is not when the pane's recorded shape is not that rendering of this
// payload, or when the paste's shape, retry owner or payload mark changed or a
// client is attached: the mark is set by one tmux command that checks all four.
//
// It reads nothing from the input line and sends no key. look, when set, is
// taken once the shape is known to be the paste's and before the mark; its
// refusal is returned as it is and records nothing.
func (t *Tmux) recordRetainedPaste(target, digest, id, draft string, look func() error) (bool, error) {
	shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return false, fmt.Errorf("reading retained paste shape: %w", err)
	}
	shape = strings.TrimSpace(shape)
	if _, owned := ownedPasteShape(digest, shape, draft); !owned || strings.HasSuffix(shape, ":") {
		return false, nil
	}
	if look != nil {
		if err := look(); err != nil {
			return false, err
		}
	}
	pane := exactPaneTarget(target)
	mark := shellquote.Join([]string{"set-option", "-p", "-t", pane, retainedNudgeOption(id), shape})
	condition := fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s:%s},#{&&:#{==:#{%s},%s},#{==:#{session_attached},0}}}}",
		nudgeDraftShapeOption, shape, nudgeDraftIdentityOption, digest, id, nudgeDraftPayloadOption, digest)
	out, err := t.run("if-shell", "-F", "-t", pane, condition, mark, "display-message -p draft-ownership-changed")
	if err != nil {
		return false, fmt.Errorf("recording retained paste: %w", err)
	}
	return strings.TrimSpace(out) == "", nil
}

func (t *Tmux) observeOwnedPaste(target, digest, draft string, read func(string) composerReading) (paneSubmitObservation, error) {
	lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
	if err != nil {
		return paneSubmitObservation{}, err
	}
	content := strings.Join(lines, "\n")
	current := read(content)
	if !current.observed || (current.draft != "" && current.draft != draft) {
		return paneSubmitObservation{}, fmt.Errorf("composer changed during owned paste recovery")
	}
	visible := strings.Split(runtime.RenderPeek(content).Output, "\n")
	return paneSubmitObservation{busy: paneContainsBusyIndicator(visible), drafted: current.draft != ""}, nil
}

// submitOwnedPaste sends the submit keys for an owned paste that is still in
// the input line, once the paste's retry owner is confirmed unchanged.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892). Enter on a permission prompt picks its highlighted option, so these
// keys get the look every other submit of the delivery gets: after the read of
// the retry owner, which can block on the reservation callback, and
// immediately before each key (sendOwnedNudgeDraftSubmitSequence). A look that
// finds a prompt, or cannot read the pane, returns its refusal and sends no
// further key.
func (t *Tmux) submitOwnedPaste(session, target, digest, id string, look func() error) error {
	owner, known, err := t.nudgeDraftIdentity(session, target, digest)
	if err != nil {
		return err
	}
	if !known || owner != id {
		return fmt.Errorf("%w: paste retry owner changed", runtime.ErrNudgeDraftUnowned)
	}
	keys := t.nudgeSubmitKeySequence(target)
	_, err = t.sendOwnedNudgeDraftSubmitSequence(target, digest, keys, true, look)
	return err
}

// recoverEarlierNudgePaste submits a proven earlier paste once its age and retry
// reservation permit recovery. Activity with the paste still visible is a hold,
// not an acknowledgement, and recoverStagedDraft checks before every Enter.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892). It is taken immediately before each Enter this recovery sends: a
// look that finds a prompt, or cannot read the pane, sends no key, and the
// paste stays held with the refusal as the reason.
func (t *Tmux) recoverEarlierNudgePaste(session, target, draft, message, requestedID string, claude bool, read func(string) composerReading, look func() error) (bool, time.Time, error) {
	stored, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: reading paste ownership: %w", ErrNudgeDraftDeferred, err)
	}
	stored = strings.TrimSpace(stored)
	shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: reading paste shape: %w", ErrNudgeDraftDeferred, err)
	}
	shape = strings.TrimSpace(shape)
	since, owned := ownedPasteShape(stored, shape, draft)
	// Only a Claude pane binds a rendering it did not record; on any other
	// pane an unrecorded shape is not this caller's to recover.
	late := strings.HasSuffix(shape, ":")
	if !owned || (late && !claude) {
		return false, time.Time{}, nil
	}
	digest := strings.TrimPrefix(stored, "pending:")
	if _, err := t.nudgeDraftOwnershipHook(session, target, false); err != nil {
		return false, time.Time{}, fmt.Errorf("%w: %w: checking earlier paste ownership: %w", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned, err)
	}
	attached, err := t.run("display-message", "-t", exactPaneTarget(session), "-p", "#{session_attached}")
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: reading earlier paste attachment state: %w", ErrNudgeDraftDeferred, err)
	}
	if strings.TrimSpace(attached) != "0" {
		return false, time.Time{}, fmt.Errorf("%w: %w: earlier paste is not confirmed detached", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned)
	}
	id, known, err := t.nudgeDraftIdentity(session, target, digest)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
	}
	if !known {
		return false, since, fmt.Errorf("%w: earlier paste has another or unknown retry owner", ErrNudgeDraftDeferred)
	}
	if late {
		// The initial composer read preceded the mark reads. Confirm that
		// rendering under the detached ownership guard before binding it.
		lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
		if err != nil {
			return false, time.Time{}, fmt.Errorf("%w: observing late paste: %w", ErrNudgeDraftDeferred, err)
		}
		if current := read(strings.Join(lines, "\n")); !current.observed || current.draft != draft {
			return false, time.Time{}, fmt.Errorf("%w: %w: late paste rendering changed", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched)
		}
		observed := observedNudgeShape(strings.Split(shape, ":"), draft, strings.Contains(draft, "[Pasted text #"))
		if err := t.saveNudgeDraftShape(context.Background(), target, shape, stored, observed); err != nil {
			return false, time.Time{}, fmt.Errorf("%w: recording late paste rendering: %w", ErrNudgeDraftDeferred, err)
		}
	}
	if strings.HasPrefix(stored, "pending:") {
		if err := t.confirmNudgeDraftDigest(target, digest); err != nil {
			return false, since, fmt.Errorf("%w: promoting pending paste: %w", ErrNudgeDraftDeferred, err)
		}
	}
	if digest == runtime.NudgePayloadDigest(message) && (id == "" || requestedID == id) {
		return false, since, nil
	}
	reservationAge := t.cfg.NudgeReservationAge
	if reservationAge <= 0 {
		reservationAge = DefaultConfig().NudgeReservationAge
	}
	age := t.cfg.NudgeOwnPasteAge
	if age <= 0 {
		age = DefaultConfig().NudgeOwnPasteAge
	}
	reserved := id != "" && time.Since(since) < reservationAge
	if reserved || time.Since(since) < age {
		// A lost caller normally has exclusive use until expiry. An explicit
		// failed submit handed off this rendering with its retry receipt.
		unsent, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), retainedNudgeOption(id))
		if err != nil {
			return false, since, fmt.Errorf("%w: reading retained paste: %w", ErrNudgeDraftDeferred, err)
		}
		if strings.TrimSpace(unsent) != shape {
			if reserved {
				return false, since, &runtime.NudgeRetryOwnerError{ID: id, Cause: ErrNudgeDraftDeferred}
			}
			return false, since, fmt.Errorf("%w: own paste is younger than recovery age", ErrNudgeDraftDeferred)
		}
	}
	if id != "" {
		// The original Enter may take effect before recovery's first
		// observation. Persist intent before observing acceptance as well
		// as before sending another key.
		if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(target), recoveredNudgeOption(id), "pending:"+digest); err != nil {
			return false, since, fmt.Errorf("%w: recording pending recovery: %w", ErrNudgeDraftDeferred, err)
		}
	}
	var observeErr error
	observe := func() (paneSubmitObservation, error) {
		obs, err := t.observeOwnedPaste(target, digest, draft, read)
		observeErr = err
		return obs, err
	}
	send := func() error {
		observeErr = t.submitOwnedPaste(session, target, digest, id, look)
		return observeErr
	}
	outcome := recoverStagedDraft(send, func() { t.WakePaneIfDetached(session) }, observe, time.Sleep)
	if outcome != stagedDraftCleared && outcome != stagedDraftSubmittedBusy {
		if observeErr != nil {
			if errors.Is(observeErr, runtime.ErrNudgeDraftUnowned) {
				since = time.Time{}
			}
			return false, since, fmt.Errorf("%w: recovering own paste: %w", ErrNudgeDraftDeferred, observeErr)
		}
		return false, since, fmt.Errorf("%w: own paste remains held (%s)", ErrNudgeDraftDeferred, outcome)
	}
	if id != "" {
		// Recovery may overtake a live queue owner whose retry was delayed. Keep
		// its acknowledgement until that owner terminalizes, so it cannot paste
		// again after another caller recovered its input.
		if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(target), recoveredNudgeOption(id), digest); err != nil {
			return false, since, fmt.Errorf("%w: recording recovered owner receipt: %w", ErrNudgeDraftDeferred, err)
		}
	}
	log.Printf("nudge: own paste held since %s submitted target=%q", since.UTC().Format(time.RFC3339Nano), target)
	if err := t.clearNudgeDraftProvenance(target, digest); err != nil {
		return false, since, fmt.Errorf("%w: clearing recovered paste: %w", ErrNudgeDraftDeferred, err)
	}
	return true, since, nil
}

func (t *Tmux) nudgeHeldReceipt(target, draft, state string, since, now time.Time) (*runtime.NudgeHeld, error) {
	now = now.UTC().Truncate(time.Millisecond)
	receipt := func() *runtime.NudgeHeld {
		observedSince := since
		if observedSince.IsZero() || observedSince.After(now) {
			observedSince = now
		}
		return &runtime.NudgeHeld{State: state, Since: observedSince.UTC(), AgeMS: max(0, now.Sub(observedSince).Milliseconds())}
	}
	key := state + ":" + runtime.NudgePayloadDigest(draft)
	prior, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeHeldOption)
	if err != nil {
		return receipt(), fmt.Errorf("reading composer hold age: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(prior), ":")
	unchanged := len(parts) == 3 && strings.Join(parts[:2], ":") == key
	if unchanged {
		at, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || at <= 0 || time.UnixMilli(at).After(now) {
			unchanged = false
		} else if since.IsZero() {
			since = time.UnixMilli(at)
		}
	}
	if since.IsZero() || since.After(now) {
		since = now
	}
	since = since.UTC()
	if !unchanged {
		if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(target), nudgeHeldOption, key+":"+strconv.FormatInt(since.UnixMilli(), 10)); err != nil {
			return receipt(), fmt.Errorf("recording composer hold age: %w", err)
		}
		log.Printf("nudge: %s holds composer since %s, delivery held target=%q", state, since.UTC().Format(time.RFC3339Nano), target)
	}
	return receipt(), nil
}
