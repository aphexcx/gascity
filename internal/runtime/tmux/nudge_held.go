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

// errNudgeEarlierPasteGone is recovery's report that the earlier paste left
// the composer with no Enter sent for it. Nothing is held: the next delivery
// reads an empty composer.
var errNudgeEarlierPasteGone = fmt.Errorf("%w: earlier paste left the composer with no Enter sent for it", ErrNudgeDraftDeferred)

// lateSubmitConfirmDelay separates the two composer reads that must both be
// empty before a seen paste is recorded as submitted, or given up as gone with
// no Enter sent. One capture can land inside a redraw; a receipt is permanent,
// and so is a paste's lost ownership.
const lateSubmitConfirmDelay = 250 * time.Millisecond

// recordLateNudgeSubmit reads an empty composer against the marks of the last
// paste. When that paste was seen in the composer of the process still running
// in the pane, was sent its Enter, belongs to a retry owner, and no client has
// attached since, the empty composer means that Enter took effect after the
// owner stopped looking. A paste never sent its Enter that leaves the
// composer was not taken, and gets no receipt. Either is read only once a
// second, guarded read finds the composer still empty.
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
	submit, err := mark(nudgeDraftSubmitOption, "submit")
	if err != nil {
		return "", err
	}
	if submit != digest {
		// The caller clears these marks next, and the paste's owner can no
		// longer submit it. The first read may have landed inside a redraw.
		if empty, err := t.confirmComposerStillEmpty(target, digest, read); err != nil || !empty {
			return "", err
		}
		// A pending receipt recovery left for this paste would read as lost
		// ownership once the marks are cleared.
		log.Printf("nudge: paste seen in the composer has left it with no Enter sent for it; no submit recorded target=%q digest=%s", target, digest)
		if err := t.retireUnsentPendingReceipt(target, owner, digest); err != nil {
			return "", fmt.Errorf("%w: retiring pending receipt of a paste never sent its Enter: %w", ErrNudgeDraftDeferred, err)
		}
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
	if empty, err := t.confirmComposerStillEmpty(target, digest, read); err != nil || !empty {
		return "", err
	}
	// Write the receipt only beside the marks that were read, the Enter's
	// among them, in the process that showed the paste, with no client
	// attached.
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},#{pane_pid}},#{==:#{session_attached},0}}}}}}",
			nudgeDraftPayloadOption, digest, nudgeDraftSubmitOption, digest, nudgeDraftShapeOption, shape, nudgeDraftIdentityOption, identity, nudgeDraftProgramOption),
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

// confirmComposerStillEmpty reads the composer a second time,
// lateSubmitConfirmDelay after a read found it empty, under the guard of the
// marks of the paste with this digest. It reports true when the composer is
// still empty. It reports false with no error when a client has attached or
// the paste's mark has changed: the read proves nothing about the paste, and
// its marks are no longer the caller's. Input shown again, a composer that
// cannot be read, or a failed capture is an error: the caller must neither
// clear the marks nor paste.
func (t *Tmux) confirmComposerStillEmpty(target, digest string, read func(string) composerReading) (bool, error) {
	time.Sleep(lateSubmitConfirmDelay)
	lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
	if errors.Is(err, ErrNudgeDraftDeferred) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: confirming empty composer: %w", ErrNudgeDraftDeferred, err)
	}
	if again := read(strings.Join(lines, "\n")); !again.observed || again.draft != "" {
		return false, fmt.Errorf("%w: composer changed between two reads of an empty composer", ErrNudgeDraftDeferred)
	}
	return true, nil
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

// recoverEarlierNudgePaste submits a proven earlier paste once its age and retry
// reservation permit recovery. Activity with the paste still visible is a hold,
// not an acknowledgement, and recoverStagedDraft checks before every Enter.
func (t *Tmux) recoverEarlierNudgePaste(session, target, draft, message, requestedID string, claude bool, read func(string) composerReading) (bool, time.Time, error) {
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
	if id != "" && time.Since(since) < reservationAge {
		return false, since, &runtime.NudgeRetryOwnerError{ID: id, Cause: ErrNudgeDraftDeferred}
	}
	age := t.cfg.NudgeOwnPasteAge
	if age <= 0 {
		age = DefaultConfig().NudgeOwnPasteAge
	}
	if time.Since(since) < age {
		return false, since, fmt.Errorf("%w: own paste is younger than recovery age", ErrNudgeDraftDeferred)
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
		lines, err := t.captureOwnedNudgeDraftInput(target, digest, true)
		if err != nil {
			observeErr = err
			return paneSubmitObservation{}, err
		}
		content := strings.Join(lines, "\n")
		current := read(content)
		if !current.observed || (current.draft != "" && current.draft != draft) {
			observeErr = fmt.Errorf("composer changed during owned paste recovery")
			return paneSubmitObservation{}, observeErr
		}
		return paneSubmitObservation{busy: paneContainsBusyIndicator(strings.Split(runtime.RenderPeek(content).Output, "\n")), drafted: current.draft != ""}, nil
	}
	send := func() error {
		if _, _, err := t.nudgeDraftIdentity(session, target, digest); err != nil {
			observeErr = err
			return err
		}
		_, err := t.sendOwnedNudgeDraftSubmitSequence(target, digest, t.nudgeSubmitKeySequence(target), true)
		observeErr = err
		return err
	}
	outcome := recoverStagedDraft(send, func() { t.WakePaneIfDetached(session) }, observe, time.Sleep)
	// The pending receipt written above covers an Enter that takes effect
	// after recovery stops looking. With none sent for this paste, by its
	// delivery or here, it is retired whatever the outcome.
	sent, sentErr := t.nudgeSubmitSent(target, digest)
	if sentErr == nil && !sent {
		sentErr = t.retireUnsentPendingReceipt(target, id, digest)
	}
	if outcome != stagedDraftCleared && outcome != stagedDraftSubmittedBusy {
		if observeErr != nil {
			if errors.Is(observeErr, runtime.ErrNudgeDraftUnowned) {
				since = time.Time{}
			}
			return false, since, errors.Join(fmt.Errorf("%w: recovering own paste: %w", ErrNudgeDraftDeferred, observeErr), sentErr)
		}
		return false, since, errors.Join(fmt.Errorf("%w: own paste remains held (%s)", ErrNudgeDraftDeferred, outcome), sentErr)
	}
	if sentErr != nil {
		return false, since, fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, sentErr)
	}
	// The composer can empty before recovery sends its first Enter. That is
	// the original Enter taken late only if one was sent for this paste.
	if !sent {
		log.Printf("nudge: earlier paste has left the composer with no Enter sent for it; not recorded as submitted target=%q digest=%s", target, digest)
		return false, time.Time{}, errNudgeEarlierPasteGone
	}
	if id != "" {
		// Expiry may overtake a live queue owner whose retry was delayed. Keep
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
