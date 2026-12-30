package tmux

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

const (
	nudgeDraftShapeOption = "@gc-nudge-draft-shape"
	nudgeHeldOption       = "@gc-nudge-held"
	// nudgeDraftShownOption holds the digest of a paste's shape once the input
	// line has shown that paste (noteShownPaste). The shape has the paste's time
	// in it, so the value says nothing about any other paste.
	nudgeDraftShownOption = "@gc-nudge-draft-shown"
)

// holdForUnseenNudgePaste holds delivery to an empty composer while the mark of
// a full paste that Claude never showed still stands: until that paste renders,
// an empty composer cannot tell a late paste from a lost one. The hold is
// bounded, and its error says what it waits for and when it ends. Once the
// composer has been read empty for NudgeUnseenPasteAge with no client attached,
// the caller delivers: the receipt then comes with a nil error. The mark stands
// until the next paste is staged over it (keepUnshownPaste), because the paste
// can still show.
//
// A client that draws nothing (lookAtClient) may not have read the paste yet. It
// keeps the hold for runtime.NudgeQuietClientFactor times that age and no
// longer: gc cannot tell it from one that reads its input and has nothing to draw.
// Only for another message, though. A retry of a message that is among the unseen
// pastes, under its retry identity id, waits until the client draws: another copy
// of it would leave a row that gc cannot submit without running the message twice.
//
// A composer that has shown the paste (noteShownPaste) and is empty again was
// cleared, and the wait ends at once. Empty readings alone do not say that, a
// redraw can hide the input: the client must have drawn again on gc's request,
// and the caller reads the line once more after it. Other input that a delivery
// met in the line says nothing about this paste.
//
// With no room to keep the paste on record (maxEarlierPastesBytes), nothing is pasted
// over it. That hold ends when the client shows its input or somebody attaches.
//
// A nil receipt with a nil error means no such hold applies.
func (t *Tmux) holdForUnseenNudgePaste(target, id string, now time.Time) (*runtime.NudgeHeld, error) {
	mark := func(option, what string) (string, error) {
		value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), option)
		if err != nil {
			return "", fmt.Errorf("%w: checking %s: %w", ErrNudgeDraftDeferred, what, err)
		}
		return strings.TrimSpace(value), nil
	}
	digest, err := mark(nudgeDraftPayloadOption, "unrendered paste ownership")
	if err != nil || len(digest) != len(runtime.NudgePayloadDigest("")) {
		return nil, err
	}
	shape, err := mark(nudgeDraftShapeOption, "unrendered paste shape")
	if err != nil {
		return nil, err
	}
	if parts := strings.Split(shape, ":"); len(parts) != 5 || parts[0] != digest || parts[4] != "" {
		return nil, nil
	}
	shown, err := mark(nudgeDraftShownOption, "what the composer showed since the paste")
	if err != nil {
		return nil, err
	}
	wasShown := shown == runtime.NudgePayloadDigest(shape)
	waiting := func(why string) error {
		return fmt.Errorf("%w: %w: %w: %s", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched, runtime.ErrNudgePasteUnseen, why)
	}
	// The shape carries this paste's digest and time, so the recorded first
	// sighting of the empty composer belongs to this paste alone.
	held, err := t.nudgeHeldReceipt(target, shape, "own_paste", time.Time{}, now)
	if err != nil {
		return held, errors.Join(waiting("waiting for earlier paste to render"), err)
	}
	limit := t.cfg.NudgeUnseenPasteAge
	if limit <= 0 {
		limit = DefaultConfig().NudgeUnseenPasteAge
	}
	age := time.Duration(held.AgeMS) * time.Millisecond
	overdue := age >= limit
	ends := "the hold ends at " + held.Since.Add(limit).Format(time.RFC3339)
	unseen, err := t.unseenPastes(target, digest, shape)
	if err != nil {
		return held, errors.Join(waiting(ends), err)
	}
	quietEnd := "at " + held.Since.Add(runtime.NudgeQuietClientFactor*limit).Format(time.RFC3339)
	repeated := id != "" && slices.Contains(earlierPasteOwners(unseen), id)
	if repeated {
		quietEnd = "when it draws again, or when somebody attaches to the session; until then gc adds no second copy of this message, which may wait unread there"
	}
	ends += "; if gc sees by then that the client draws nothing, it ends " + quietEnd
	if !t.cfg.DisableOpaquePasteRecovery && len(formatEarlierPastes(unseen)) > maxEarlierPastesBytes {
		return held, waiting("no room is left to keep one more unshown paste on record; the hold ends when the client shows its input, or when somebody attaches to the session")
	}
	if !overdue && !wasShown {
		return held, waiting("waiting for earlier paste to render; " + ends)
	}
	// Only for the mark that was read, and only while no client is attached.
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{==:#{session_attached},0}}}", nudgeDraftPayloadOption, digest, nudgeDraftShapeOption, shape),
		"", "display-message -p draft-ownership-changed")
	if err != nil {
		return held, errors.Join(waiting(ends), fmt.Errorf("checking an unseen paste: %w", err))
	}
	if strings.TrimSpace(out) != "" {
		return held, waiting("the earlier paste changed meanwhile, or a client is attached")
	}
	reason := "paste never shown, composer empty since " + held.Since.Format(time.RFC3339Nano)
	switch look := t.lookAtClient(target, !overdue); {
	case !overdue && look != clientDrew:
		return held, waiting("the composer showed the earlier paste and reads empty now, but nothing shows that it was cleared; " + ends)
	case !overdue:
		reason = "composer showed the paste and is empty after a redraw"
		time.Sleep(lateSubmitConfirmDelay) // the caller's next look must not meet the middle of that redraw
	case look == clientStill && (repeated || age < runtime.NudgeQuietClientFactor*limit):
		return held, waiting("the client draws nothing and may not have read the earlier paste yet; the hold ends " + quietEnd)
	}
	log.Printf("nudge: %s; resuming delivery target=%q", reason, target)
	return held, nil
}

// noteShownPaste records that the input line shows the current paste, in a line
// that gc does not submit: with a person's text beside it, say. When the line is
// empty later, the paste has left it (holdForUnseenNudgePaste). Of a paste that
// is shown as text beside other text, gc has no more than a digest and cannot
// find it there.
func (t *Tmux) noteShownPaste(target, draft string) error {
	shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return fmt.Errorf("reading the shape of a shown paste: %w", err)
	}
	shape = strings.TrimSpace(shape)
	parts := strings.Split(shape, ":")
	if len(parts) != 5 || parts[4] != "" {
		return nil // no paste, or one whose rendering is on record
	}
	lines, err := strconv.Atoi(parts[2])
	if err != nil {
		return fmt.Errorf("reading the line count of a shown paste: %w", err)
	}
	_, shown := lateInlineRenderingIs(draft, lines, parts[3])
	for _, placeholder := range claudePlaceholder.FindAllString(draft, -1) {
		shown = shown || collapsedPasteHasLines(strings.ReplaceAll(placeholder, "\n", " "), lines)
	}
	if !shown {
		return nil
	}
	if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftShownOption, runtime.NudgePayloadDigest(shape)); err != nil {
		return fmt.Errorf("recording a shown paste: %w", err)
	}
	return nil
}

// lateSubmitConfirmDelay separates the two reads of an input line that must
// both find it empty before the line counts as a seen paste's submit. One
// capture can land inside a redraw, and a delivery that is told its message was
// delivered never comes back for a paste that is still there.
const lateSubmitConfirmDelay = 250 * time.Millisecond

// confirmLateSubmit settles an input line that was read empty although a paste
// of this digest was seen in it. It reads the line a second time, under the
// paste's mark and with no client attached. True means that the line is still
// empty and that nobody else is known to have emptied it, so an Enter that was
// sent took effect after its delivery stopped looking. False means that the
// pane cannot show this: the mark changed, a client is attached, or the hook
// that voids the mark at an attachment is not first. A line that shows input
// again, or cannot be read, settles nothing and is an error: the caller leaves
// the marks as they are and pastes nothing.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892), taken immediately before the second read: a prompt is drawn in place
// of the input line. Its refusal is returned as it is.
func (t *Tmux) confirmLateSubmit(session, target, digest string, read func(string) composerReading, look func() error) (bool, error) {
	if len(digest) != len(runtime.NudgePayloadDigest("")) {
		return false, nil // a voided, reset or attached mark
	}
	if _, err := t.nudgeDraftOwnershipHook(session, target, false); errors.Is(err, errNudgeDraftHookNotFirst) {
		log.Printf("nudge: an empty input line cannot be read as a submit target=%q: %v", target, err)
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("%w: checking seen paste ownership: %w", ErrNudgeDraftDeferred, err)
	}
	time.Sleep(lateSubmitConfirmDelay)
	if look != nil {
		if err := look(); err != nil {
			return false, err
		}
	}
	lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
	if errors.Is(err, ErrNudgeDraftDeferred) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: confirming empty composer: %w", ErrNudgeDraftDeferred, err)
	}
	if again := read(strings.Join(lines, "\n")); !again.observed || again.draft != "" {
		return false, fmt.Errorf("%w: composer changed while reading a late submit", ErrNudgeDraftDeferred)
	}
	return true, nil
}

// recordLateNudgeSubmit writes the completed receipt of a paste that got its
// Enter and that a delivery finds gone from the input line, before that
// delivery clears the paste's marks. The paste's retry owner is then told that
// its message was delivered, whichever delivery reads the line first, and also
// when the paste's own delivery left no retry receipt (gc died inside it, the
// write failed, or paste recovery is off). The owners of earlier pastes that
// were in the line with it (nudgeEarlierPastesOption) are told the same. It
// returns the owners whose receipts it wrote, or none when the marks prove no
// late submit (see confirmLateSubmit). A mark that cannot be read is an error:
// the caller must neither clear the marks nor paste.
func (t *Tmux) recordLateNudgeSubmit(session, target string, read func(string) composerReading, look func() error) ([]string, error) {
	mark := func(option, what string) (string, error) {
		value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), option)
		if err != nil {
			return "", fmt.Errorf("%w: reading earlier paste %s: %w", ErrNudgeDraftDeferred, what, err)
		}
		return strings.TrimSpace(value), nil
	}
	// An attachment empties this mark, a discard makes it a reset, and a
	// pending or attached stage is prefixed.
	digest, err := mark(nudgeDraftPayloadOption, "ownership")
	if err != nil || len(digest) != len(runtime.NudgePayloadDigest("")) {
		return nil, err
	}
	// Without an Enter the paste left the line some other way: nothing ran.
	if submit, err := mark(nudgeDraftSubmitOption, "submit"); err != nil || submit != digest {
		return nil, err
	}
	// The receipt is owed to a batch that has since lost members as well: its
	// survivors ran in that submit.
	identity, err := mark(nudgeDraftIdentityOption, "retry owner")
	if err != nil {
		return nil, err
	}
	owner, owned := strings.CutPrefix(identity, digest+":")
	if !owned {
		return nil, nil
	}
	earlier, err := t.earlierNudgePastes(context.Background(), target)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
	}
	owners := earlierPasteOwners(earlier)
	var receipts []string
	if len(earlier) > 0 {
		receipts = earlierPasteReceipts(target, earlier)
	}
	// Write the receipts only beside the marks that were read, with no client
	// attached, and never over an unresolved one (unresolvedNudgePayload).
	resolvable := "1"
	if owner != "" {
		receipt := recoveredNudgeOption(owner)
		resolvable = fmt.Sprintf("#{||:#{==:#{%s},},#{==:#{%s},pending:%s}}", receipt, receipt, digest)
		owners = append(owners, owner)
		receipts = append(receipts, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), receipt, digest}))
	}
	if len(owners) == 0 {
		return nil, nil
	}
	if late, err := t.confirmLateSubmit(session, target, digest, read, look); err != nil || !late {
		return nil, err
	}
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:%s,#{==:#{session_attached},0}}}}}",
			nudgeDraftPayloadOption, digest, nudgeDraftSubmitOption, digest, nudgeDraftIdentityOption, identity, resolvable),
		strings.Join(receipts, " ; "),
		"display-message -p draft-ownership-changed")
	if err != nil {
		return nil, fmt.Errorf("%w: recording late submit: %w", ErrNudgeDraftDeferred, err)
	}
	if strings.TrimSpace(out) != "" {
		return nil, nil
	}
	log.Printf("nudge: an earlier paste has left the composer after its Enter; recording its late submit target=%q digest=%s", target, digest)
	return owners, nil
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
		if showsCollapsedPaste(draft) {
			return time.UnixMilli(at), collapsedPasteHasLines(draft, lines)
		}
		_, shown := lateInlineRenderingIs(draft, lines, parts[3])
		return time.UnixMilli(at), shown
	}
	if showsCollapsedPaste(draft) {
		return time.UnixMilli(at), runtime.NudgePayloadDigest(draft) == parts[4]
	}
	return time.UnixMilli(at), normalizedNudgeDigest(draft) == parts[3]
}

// errNudgeTurnRuns accompanies a not-submitted paste that retryRetainedPaste
// read unchanged in the input line of a pane with a running turn
// (paneShowsRunningTurn).
var errNudgeTurnRuns = errors.New("a turn runs and the paste is still in the input line")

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
		if before.turnRuns {
			return runtime.NudgeSubmitNotSubmitted, errNudgeTurnRuns
		}
		return runtime.NudgeSubmitNotSubmitted, nil
	}
	if err := t.submitOwnedPaste(session, target, digest, id, true, look); err != nil {
		return runtime.NudgeSubmitNotSubmitted, err
	}
	t.WakePaneIfDetached(session)
	time.Sleep(submitProofPollInterval)
	after, err := t.observeOwnedPaste(target, digest, draft, read)
	if err != nil {
		return runtime.NudgeSubmitUnconfirmed, err
	}
	if after.drafted {
		if before.turnRuns || after.turnRuns {
			return runtime.NudgeSubmitNotSubmitted, errNudgeTurnRuns
		}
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
	return paneSubmitObservation{busy: paneContainsBusyIndicator(visible), drafted: current.draft != "", turnRuns: paneShowsRunningTurn(visible)}, nil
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
func (t *Tmux) submitOwnedPaste(session, target, digest, id string, claude bool, look func() error) error {
	owner, known, err := t.nudgeDraftIdentity(session, target, digest, claude)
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
	var earlier []earlierPaste
	together := false
	if late && claude {
		if earlier, err = t.earlierNudgePastes(context.Background(), target); err != nil {
			return false, time.Time{}, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
		}
		if at, all := showsOwnPastes(draft, stored, shape, earlier); all {
			since, owned, together = at, true, true
		}
	}
	// The line shows the current paste and none of the earlier ones on record.
	alone := len(earlier) > 0 && !together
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
	id, known, err := t.nudgeDraftIdentity(session, target, digest, claude)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
	}
	if !known {
		return false, since, fmt.Errorf("%w: earlier paste has another or unknown retry owner", ErrNudgeDraftDeferred)
	}
	if late {
		// The initial composer read preceded the mark reads. Confirm that
		// rendering under the detached ownership guard before binding it. An
		// earlier paste shows first: give the current one time to follow it.
		if alone {
			time.Sleep(earlierPasteGrace)
		}
		lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
		if err != nil {
			return false, time.Time{}, fmt.Errorf("%w: observing late paste: %w", ErrNudgeDraftDeferred, err)
		}
		if current := read(strings.Join(lines, "\n")); !current.observed || current.draft != draft {
			return false, time.Time{}, fmt.Errorf("%w: %w: late paste rendering changed", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched)
		}
		observed := observedNudgeShape(strings.Split(shape, ":"), draft, !together && showsCollapsedPaste(draft))
		if err := t.saveNudgeDraftShape(context.Background(), target, shape, stored, observed, alone); err != nil {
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
		observeErr = t.submitOwnedPaste(session, target, digest, id, claude, look)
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
	if claude {
		if err := t.settleEarlierPastes(target); err != nil {
			return false, since, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
		}
	}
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
