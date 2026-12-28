package tmux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

const nudgeDraftIdentityOption = "@gc-nudge-draft-identity"

func recoveredNudgeOption(id string) string {
	return "@gc-nudge-recovered-" + runtime.NudgePayloadDigest(id)
}

// The original caller's proof is revocable on cancellation, unlike a receipt
// for a recovery that has already begun. One-shot deliveries share one slot.
func retainedNudgeOption(id string) string {
	return "@gc-nudge-retained-" + runtime.NudgePayloadDigest(id)
}

// unresolvedNudgePayload is the value a delivery leaves in its recovered-receipt
// slot when a submit key of its own went out, a look refused the re-send, and
// it could hold no retry receipt (a client attached, no reusable rendering).
// Whether the message was submitted cannot be settled from the pane. The value
// grants nothing: it only makes a retry under the same identity end as lost
// ownership before it reads or types anything, so an empty input line after a
// submit that took is never read as leave to paste a second copy.
func unresolvedNudgePayload(digest string) string {
	return "unresolved:" + digest
}

// A reset is evidence for the interrupted delivery only. It never grants
// permission to send Enter, even if someone types the same text again.
func resetNudgePayload(digest, id string) string {
	return "reset:" + digest + ":" + runtime.NudgePayloadDigest(id)
}

// ownedPaste is a nudge's paste as one tmux command list showed it, with the
// marks that make it the nudge's own.
type ownedPaste struct {
	pane, generation, shape, digest, id string
	// draft is the paste's text as the input line showed it (pasteShown).
	draft string
}

// pasteSight is what one reading of the input line says about the paste that
// the pane's marks name.
type pasteSight int

const (
	// pasteGone says that the marks name no paste that was seen in the line, or
	// that the line was read empty: the paste's Enter may have been taken.
	pasteGone pasteSight = iota
	// pasteShown says that the line shows the paste.
	pasteShown
	// pasteUnsure says that the line could not be read, or shows something
	// else: a permission prompt is drawn over it, or the paste is drawn another
	// way than it was recorded. The paste may still be in it.
	pasteUnsure
)

// readOwnedPaste reads the snapshot a command list printed: a capture of the
// pane, then one line with the pane's id and the paste's generation, shape and
// retry identity. Of a blank pane only that line is left. prefix resolves the
// pane's prompt prefix; it is asked only once the marks name a paste.
func readOwnedPaste(out string, prefix func() string) (ownedPaste, pasteSight) {
	screen, marks := "", out
	if last := strings.LastIndexByte(out, '\n'); last >= 0 {
		screen, marks = out[:last], out[last+1:]
	}
	fields := strings.SplitN(marks, "\t", 4)
	if len(fields) != 4 || fields[1] == "" {
		return ownedPaste{}, pasteGone
	}
	digest, id, ok := strings.Cut(fields[3], ":")
	if !ok || strings.HasSuffix(fields[2], ":") {
		return ownedPaste{}, pasteGone
	}
	paste := ownedPaste{pane: fields[0], generation: fields[1], shape: fields[2], digest: digest, id: id}
	line := readNudgeComposer(screen, prefix(), true)
	if line.observed && line.draft == "" {
		return paste, pasteGone
	}
	if _, owned := ownedPasteShape(digest, paste.shape, line.draft); line.observed && owned {
		paste.draft = line.draft
		return paste, pasteShown
	}
	if _, hint := runtime.ComposerHintCandidate(screen); hint >= 0 {
		return paste, pasteGone // the placeholder of an empty line
	}
	return paste, pasteUnsure
}

// ownedPasteSnapshotArgs is the head of a tmux command list that prints what
// readOwnedPaste reads. Commands appended after it run in the same list, so
// nothing can change the input line between the snapshot and those commands.
func ownedPasteSnapshotArgs(pane string) []string {
	format := fmt.Sprintf("#{pane_id}\t#{%s}\t#{%s}\t#{%s}", nudgeDraftGenerationOption, nudgeDraftShapeOption, nudgeDraftIdentityOption)
	return []string{
		"capture-pane", "-p", "-e", "-J", "-t", pane, "-S", fmt.Sprintf("-%d", promptObservationLines), ";",
		"display-message", "-p", "-t", pane, format, ";",
	}
}

// retireDiscardedPaste records that the input line holding paste was discarded
// without a submit: the paste's mark becomes a reset, and its retry receipts
// are cleared, so its owner's retry delivers the message instead of reading
// the emptied line as an Enter that took.
//
// A newer paste, attachment or completed recovery must win. The reset
// value cannot authorize Enter, but tells an in-flight recheck to retry.
//
// A paste with a retry owner is retired whether its owner holds no retry
// receipt, this rendering's or an earlier one's: its marks can prove a late
// submit on their own (recordLateNudgeSubmit), and any receipt under its id
// would. One-shot deliveries share one receipt, which must be this paste's.
func (t *Tmux) retireDiscardedPaste(paste ownedPaste) error {
	pane, digest, id := paste.pane, paste.digest, paste.id
	retained, recovered := retainedNudgeOption(id), recoveredNudgeOption(id)
	receipt := "1"
	if id == "" {
		receipt = fmt.Sprintf("#{==:#{%s},%s}", retained, paste.shape)
	}
	condition := fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{&&:%s,#{||:#{==:#{%s},},#{==:#{%s},pending:%s}}}}}",
		nudgeDraftGenerationOption, paste.generation, nudgeDraftPayloadOption, digest, receipt, recovered, recovered, digest)
	set := func(option, value string) string {
		return shellquote.Join([]string{"set-option", "-p", "-t", pane, option, value})
	}
	_, err := t.run("if-shell", "-F", "-t", pane, condition,
		set(nudgeDraftPayloadOption, resetNudgePayload(digest, id))+" ; "+set(retained, "")+" ; "+set(recovered, ""))
	return err
}

// forgetNudgeSubmit takes back the mark that an Enter went out for paste. gc
// sent keys to an input line it could not read, so the line can be empty
// without that Enter having been taken. The paste stays its owner's: a retry
// that finds it sends its Enter, and one that finds an empty line pastes the
// message again. A retry receipt stands, and still reads that line as a submit.
func (t *Tmux) forgetNudgeSubmit(paste ownedPaste) error {
	_, err := t.run("if-shell", "-F", "-t", paste.pane,
		fmt.Sprintf("#{==:#{%s},%s}", nudgeDraftGenerationOption, paste.generation),
		shellquote.Join([]string{"set-option", "-p", "-t", paste.pane, nudgeDraftSubmitOption, ""}))
	return err
}

// resetPaneInput snapshots the composer and runs the reset in one tmux command
// list. An already empty line could mean a late Enter won the race: that paste
// keeps its marks. A respawn discards the line, so any other paste is retired,
// also one the snapshot could not make out: its message may be delivered twice
// then, but it is never taken for delivered unsent.
func (t *Tmux) resetPaneInput(target string, action ...string) error {
	out, err := t.run(append(ownedPasteSnapshotArgs(exactPaneTarget(target)), action...)...)
	if err != nil {
		return err
	}
	var prefix string
	paste, sight := readOwnedPaste(out, func() string {
		prefix = t.resolveIdlePromptPrefix(target)
		return prefix
	})
	if sight == pasteGone {
		return nil
	}
	// Ctrl-C can stop a turn without clearing the composer. Read the same
	// pane after the key and leave the original retry proof intact only for
	// the unchanged rendering. A respawn cannot preserve the input line.
	if len(action) > 0 && action[0] == "send-keys" {
		if sight == pasteUnsure {
			return t.forgetNudgeSubmit(paste)
		}
		content, err := t.run("capture-pane", "-p", "-e", "-J", "-t", paste.pane, "-S", fmt.Sprintf("-%d", promptObservationLines))
		if err != nil {
			return fmt.Errorf("checking draft after interrupt: %w", err)
		}
		if after := readNudgeComposer(content, prefix, true); after.observed && after.draft == paste.draft {
			return nil
		}
	}
	return t.retireDiscardedPaste(paste)
}

// snapshotOwnedPaste reads, in one tmux command list, whether target's input
// line holds a nudge's own paste, before a clear of the input line (ClearInput)
// deletes it. session names the session the prompt prefix is resolved for.
func (t *Tmux) snapshotOwnedPaste(session, target string) (ownedPaste, pasteSight, error) {
	args := ownedPasteSnapshotArgs(exactPaneTarget(target))
	out, err := t.run(args[:len(args)-1]...)
	if err != nil {
		return ownedPaste{}, pasteGone, err
	}
	paste, sight := readOwnedPaste(out, func() string { return t.resolveIdlePromptPrefix(session) })
	return paste, sight, nil
}

// settleClearedPaste runs after a clear of the input line sent keys that may
// have deleted paste. The paste keeps its marks only when the line is read and
// still shows it unchanged. Otherwise the paste is retired like one an
// interrupt discarded: a clear that removed it, or any part of it, or left a
// line that cannot be read, must not leave a retry receipt that reads the
// emptied line as a submit that took.
//
// A paste that the reading before the clear could not make out only loses the
// mark of its Enter, as at an interrupt (resetPaneInput).
func (t *Tmux) settleClearedPaste(session string, paste ownedPaste, sight pasteSight) error {
	switch sight {
	case pasteGone:
		return nil
	case pasteUnsure:
		return t.forgetNudgeSubmit(paste)
	}
	content, err := t.run("capture-pane", "-p", "-e", "-J", "-t", paste.pane, "-S", fmt.Sprintf("-%d", promptObservationLines))
	if err == nil {
		if after := readNudgeComposer(content, t.resolveIdlePromptPrefix(session), true); after.observed && after.draft == paste.draft {
			return nil
		}
	}
	return errors.Join(err, t.retireDiscardedPaste(paste))
}

// ReleaseNudgeReservation retires only the named caller's reservation. It never
// sends keys or clears input, including when the pane has changed owners.
func (p *Provider) ReleaseNudgeReservation(name, id string, invalidate bool) (err error) {
	defer func() {
		if errors.Is(err, ErrSessionNotFound) || errors.Is(err, ErrNoServer) {
			err = errors.Join(runtime.ErrSessionNotFound, err)
		}
	}()
	if id == "" {
		return nil
	}
	target, err := p.tm.FindAgentPane(name)
	if err != nil {
		return fmt.Errorf("finding reservation pane for %q: %w", name, err)
	}
	if target == "" {
		panes, err := p.tm.run("list-panes", "-s", "-t", exactPaneTarget(name), "-F", "#{pane_id}")
		if err != nil {
			return fmt.Errorf("verifying reservation pane for %q: %w", name, err)
		}
		ids := strings.Fields(panes)
		if len(ids) != 1 {
			return fmt.Errorf("cannot identify reservation pane for %q among %d panes", name, len(ids))
		}
		target = ids[0]
	}
	if !invalidate {
		if _, err := p.tm.run("set-option", "-p", "-u", "-t", exactPaneTarget(target), recoveredNudgeOption(id)); err != nil {
			return err
		}
		if _, err := p.tm.run("set-option", "-p", "-u", "-t", exactPaneTarget(target), retainedNudgeOption(id)); err != nil {
			return err
		}
	}
	value, err := p.tm.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftIdentityOption)
	if err != nil {
		return err
	}
	parts := strings.SplitN(strings.TrimSpace(value), ":", 2)
	var earlier []earlierPaste
	if p.tm.submitVerifyFamily(target) == "claude" {
		// Only a Claude pane has the list. A pane that another provider runs in
		// now can still show the one of the Claude Code before it.
		if earlier, err = p.tm.earlierNudgePastes(context.Background(), target); err != nil {
			return err
		}
	}
	listed := slices.Contains(earlierPasteOwners(earlier), id)
	if len(parts) != 2 || (parts[1] != id && !listed) {
		return nil
	}
	generation, err := p.tm.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftGenerationOption)
	if err != nil {
		return fmt.Errorf("reading reservation paste generation: %w", err)
	}
	if invalidate && p.tm.cfg.NudgeReservationInvalidated != nil {
		// A duplicate processor may arrive after another completed this
		// request. Check after the snapshot; its generation also fences a
		// fresh paste that arrives between this check and the mutation.
		pending, err := p.tm.cfg.NudgeReservationInvalidated(name, id)
		if err != nil {
			return fmt.Errorf("checking reservation cleanup intent: %w", err)
		}
		if !pending {
			return nil
		}
	}
	var release []string
	if parts[1] == id {
		release = append(release, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftIdentityOption, parts[0] + ":"}))
	}
	if listed {
		for i := range earlier {
			if earlier[i].id == id {
				earlier[i].id = ""
			}
		}
		release = append(release, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeEarlierPastesOption, formatEarlierPastes(earlier)}))
	}
	command := strings.Join(release, " ; ")
	if invalidate {
		// A withdrawn batch must not regain submission permission. Preserve
		// both its input and any receipt from recovery that already occurred.
		// One Enter submits a whole row, so the mark goes for all of it.
		command = shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), retainedNudgeOption(id), ""}) + " ; " + command
		command = shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftPayloadOption, ""}) + " ; " + command
	}
	_, err = p.tm.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{==:#{%s},%s}}", nudgeDraftIdentityOption, strings.TrimSpace(value), nudgeDraftGenerationOption, strings.TrimSpace(generation)),
		command)
	return err
}

// recoveredNudgeStatus reads what an earlier delivery under id left behind: a
// completed recovery receipt, or a pending one (a recovery that began, or a
// paste retained after submit verification), which it settles by reading the
// input line.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892). It is taken before the input line is read: a prompt is drawn in
// place of the input line, so a read under one says nothing about the paste
// (it could read as an empty line, which a pending receipt takes for a late
// Enter and acknowledges). A refused look is returned as it is and nothing is
// read; no key is sent on any path of this function.
func (t *Tmux) recoveredNudgeStatus(session, target, id string, look func() error) (runtime.NudgeSubmit, error) {
	if id == "" {
		return "", nil
	}
	value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), recoveredNudgeOption(id))
	if err != nil {
		return "", fmt.Errorf("reading recovered nudge receipt: %w", err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), retainedNudgeOption(id))
		if err != nil {
			return "", fmt.Errorf("reading retained nudge receipt: %w", err)
		}
		if strings.TrimSpace(shape) == "" {
			return "", nil
		}
		// A late original Enter has the same ambiguity as a recovery whose
		// acknowledgement was lost. Only resume a still-visible owned draft.
		digest, _, _ := strings.Cut(strings.TrimSpace(shape), ":")
		value = "pending:" + digest
	}
	if strings.HasPrefix(value, "unresolved:") {
		// An earlier delivery under this identity sent a submit key and ended
		// with no receipt it could hold (see unresolvedNudgePayload). Nothing
		// on the pane can tell a submit that took from a line someone
		// cleared, so the retry is not allowed a fresh paste and the message
		// is not acknowledged: terminal, for an operator to look at.
		return runtime.NudgeSubmitOwnershipLost, nil
	}
	if strings.HasPrefix(value, "pending:") {
		// A crash or failed acknowledgement after Enter cannot license a fresh
		// paste. Only the unchanged owned draft can resume a pending recovery.
		if look != nil {
			if err := look(); err != nil {
				return "", err
			}
		}
		digest := strings.TrimPrefix(value, "pending:")
		content, err := t.run("capture-pane", "-p", "-e", "-J", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines))
		if err != nil {
			return "", fmt.Errorf("observing pending recovery: %w", err)
		}
		prefix, claude := t.resolveIdlePromptPrefix(session), t.submitVerifyFamily(target) == "claude"
		read := func(content string) composerReading { return t.readPaneComposer(target, content, prefix, claude) }
		reading := read(content)
		draft, observed := reading.draft, reading.observed
		if !observed {
			return "", fmt.Errorf("%w: pending recovery composer is unreadable", ErrNudgeDraftDeferred)
		}
		late := false
		if draft == "" {
			if late, err = t.confirmLateSubmit(session, target, digest, read, look); err != nil {
				return "", err
			}
		}
		stored, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
		if err != nil {
			return "", fmt.Errorf("reading pending recovery ownership: %w", err)
		}
		stored = strings.TrimSpace(stored)
		if stored == resetNudgePayload(digest, id) {
			// The pane reset after we read the receipt.
			return "", nil
		}
		if stored != digest && stored != "pending:"+digest {
			return runtime.NudgeSubmitOwnershipLost, nil
		}
		if draft != "" {
			shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
			if err != nil {
				return "", err
			}
			if _, owned := ownedPasteShape(stored, strings.TrimSpace(shape), draft); owned {
				return runtime.NudgeSubmitNotSubmitted, nil
			}
			// Input still present without ownership proof is not evidence of
			// acceptance. Preserve it and require terminal attention instead
			// of acknowledging a reminder whose recovery never submitted.
			return runtime.NudgeSubmitOwnershipLost, nil
		}
		if !late {
			// The marker stands, but an attachment did not or may not have
			// invalidated it. That is the same loss as an invalidated marker.
			return runtime.NudgeSubmitOwnershipLost, nil
		}
		// An intact marker permits a late original Enter. An attachment or
		// withdrawal invalidates that marker, checked above.
		if claude {
			if err := t.settleEarlierPastes(target); err != nil {
				return "", fmt.Errorf("%w: %w", ErrNudgeDraftDeferred, err)
			}
		}
		return runtime.NudgeSubmitUnverified, nil
	}
	// Queue survivors keep their attempted batch's identity even when its
	// payload has shrunk. The original submission already included them.
	return runtime.NudgeSubmitConfirmed, nil
}

// A nonempty identity reserves submission for the caller that owns retries.
// A known empty identity permits recovery of a one-shot delivery. Missing
// provenance is unknown, so a different payload cannot recover it. On a Claude
// pane the earlier pastes on record count too: one Enter submits them all.
func (t *Tmux) nudgeDraftIdentity(session, target, digest string, claude bool) (string, bool, error) {
	value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftIdentityOption)
	if err != nil {
		return "", false, fmt.Errorf("reading draft retry identity: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(value), ":", 2)
	if len(parts) != 2 || parts[0] != digest {
		return "", false, nil
	}
	if t.cfg.NudgeReservationInvalidated == nil {
		return parts[1], true, nil
	}
	var owners []string
	if claude {
		earlier, err := t.earlierNudgePastes(context.Background(), target)
		if err != nil {
			return "", false, fmt.Errorf("%w: %w: %w", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned, err)
		}
		owners = earlierPasteOwners(earlier)
	}
	if parts[1] != "" {
		owners = append(owners, parts[1])
	}
	for _, id := range owners {
		invalid, err := t.cfg.NudgeReservationInvalidated(session, id)
		if err != nil {
			return "", false, fmt.Errorf("%w: %w: reading reservation cancellation: %w", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned, err)
		}
		if invalid {
			return "", false, fmt.Errorf("%w: %w: retry batch was canceled", ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnowned)
		}
	}
	return parts[1], true, nil
}

// releaseNudgeDraftIdentity retires only this delivery's retry reservation.
// Unverified delivery is terminal for retry callers; any remaining owned paste
// must be recoverable without an identity that its caller has acknowledged.
func (t *Tmux) releaseNudgeDraftIdentity(target, message, id string) error {
	digest := runtime.NudgePayloadDigest(message)
	_, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{==:#{%s},%s:%s}", nudgeDraftIdentityOption, digest, id),
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftIdentityOption, digest + ":"}))
	return err
}
