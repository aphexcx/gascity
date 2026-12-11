package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

var errDispatchMailPasteNotDelivered = errors.New("live-only mail paste was not delivered")

const (
	// dispatchMailPasteDelay is the elapsed time after which gc dispatch tick
	// pastes one immediate reminder for an unacknowledged notify mail into an
	// eligible idle pane (matches upstream's 2-minute starved-reminder figure).
	dispatchMailPasteDelay = 2 * time.Minute
)

// dispatchMailPasteCodexEnabled gates the 2-minute paste for Codex sessions.
// Kept false until T6's real-screen Codex run settles mid-turn paste behavior;
// Codex mail without acknowledgement is reported overdue at claim_bound (3m).
var dispatchMailPasteCodexEnabled = false

// dispatchMailPasteFunc delivers one immediate paste reminder into a live
// session's pane. Tests inject a stub via dispatchScanOptions.MailPasteFunc.
type dispatchMailPasteFunc func(info sessionpkg.Info, text string) error

// runDispatchMailTick executes the mail half of `gc dispatch tick` when
// [dispatch] confirm = "on":
//  1. Ended reader session: forwards unacked notify mail to the live holder of
//     mail.reader_ticket (never back to the sender), else sends one RETURNED
//     mail to the sender's live lane address (falling back to
//     session.park_alert_to), marking and archiving the original in the same
//     pass. RETURNED mail is never itself returned.
//  2. Two-minute paste: for an unacked notify mail >= 2m old addressed to a
//     live session, pastes one immediate reminder per incarnation only when
//     the session is non-ACP, belongs to a paste-enabled submit-verify family
//     (Claude now; Codex gated behind dispatchMailPasteCodexEnabled waiting on
//     T6), and the pane is read as idle (idle && known).
func runDispatchMailTick(opts dispatchScanOptions, stderr io.Writer) error {
	if opts.Cfg == nil || !opts.Cfg.Dispatch.ConfirmEnabled() {
		return nil
	}
	sessStore := opts.SessionStore
	if sessStore == nil && opts.CityStore != nil {
		sessStore = cliSessionStore(opts.CityStore, opts.Cfg, opts.CityPath)
	}
	mailStore := opts.MailStore
	if mailStore == nil && opts.CityStore != nil {
		mailStore = cliMailStore(opts.CityStore, opts.Cfg, opts.CityPath).Store
	}
	if sessStore == nil || mailStore == nil {
		return nil
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Include closed sessions so ended readers and ended senders are visible.
	sessions, err := sessionFrontDoor(sessStore).List("all", "")
	if err != nil {
		return fmt.Errorf("listing sessions for mail tick: %w", err)
	}

	msgs, err := beads.HandlesFor(mailStore).Live.List(beads.ListQuery{
		Type:     "message",
		Status:   "open",
		TierMode: beads.FederatedReadTier,
	})
	if err != nil {
		return fmt.Errorf("listing open messages for mail tick: %w", err)
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })

	mp := beadmail.New(mailStore)
	rec := opts.Events
	if rec == nil && opts.CityPath != "" {
		rec = cliFactoryEventsRecorder(opts.CityPath, opts.Cfg)
	}
	pasteFn := opts.MailPasteFunc
	if pasteFn == nil {
		pasteFn = buildDefaultDispatchMailPasteFunc(opts, sessStore)
	}

	var tickErrs []error
	for _, m := range msgs {
		if strings.TrimSpace(m.Metadata[mailNotifyMetadataKey]) != "true" {
			continue
		}
		if mailIsAckedRead(m) {
			continue
		}
		// Resume archiving an original whose prior tick marked mail.returned_at
		// before failing on mp.Archive.
		if strings.TrimSpace(m.Metadata[mailReturnedAtMetadataKey]) != "" {
			if err := mp.Archive(m.ID); err != nil {
				if stderr != nil {
					fmt.Fprintf(stderr, "gc dispatch tick: resume archive %s: %v\n", m.ID, err) //nolint:errcheck
				}
				tickErrs = append(tickErrs, fmt.Errorf("resuming archive of %s: %w", m.ID, err))
			}
			continue
		}

		readerSess, readerFound := findDispatchMailReaderSession(sessions, m)

		// Rule 5: Ended reader session.
		if readerFound && mailSessionEnded(readerSess) {
			// A RETURNED mail is never itself returned: unread past the bound
			// it stays open and overdue in the health file.
			if strings.TrimSpace(m.Metadata[mailIsReturnMetadataKey]) == "true" {
				continue
			}
			if err := handleEndedReaderMail(opts, mp, mailStore, sessStore, rec, sessions, m, readerSess, now, stderr); err != nil {
				if stderr != nil {
					fmt.Fprintf(stderr, "gc dispatch tick: ended-reader mail %s: %v\n", m.ID, err) //nolint:errcheck
				}
				tickErrs = append(tickErrs, fmt.Errorf("ended-reader mail %s: %w", m.ID, err))
			}
			continue
		}

		// Rule 4: 2-minute immediate paste into an eligible idle pane.
		if !readerFound || !dispatchSessionIsLive(readerSess) {
			continue
		}
		if mailIsCurrentlyAcked(m, readerSess, true) {
			continue
		}
		sentAt := mailSentTime(m)
		if now.Sub(sentAt) < dispatchMailPasteDelay {
			continue
		}
		if !dispatchSessionEligibleForMailPaste(readerSess, opts.Cfg) {
			continue
		}
		if opts.SessionIdleProbe == nil {
			continue
		}
		idle, known := opts.SessionIdleProbe(readerSess)
		if !known || !idle {
			continue
		}
		incarnation := strings.TrimSpace(readerSess.ContinuationEpoch)
		if mailHasPasteClaimForIncarnation(m.Metadata, readerSess.ID, incarnation) {
			continue
		}

		// Atomically claim the paste slot before calling pasteFn so concurrent
		// ticks cannot double-paste into the same live pane.
		claimAt := now.Format(time.RFC3339)
		claimed, claimErr := claimMailPasteSlotCAS(mailStore, m.ID, readerSess.ID, incarnation, claimAt)
		if claimErr != nil {
			if stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: claiming paste slot for %s: %v\n", m.ID, claimErr) //nolint:errcheck
			}
			continue
		}
		if !claimed {
			continue
		}

		reminder := mailReminderText(opts.Cfg, m.From, m.ID)
		var pasteErr error
		if pasteFn != nil {
			pasteErr = pasteFn(readerSess, reminder)
		}
		switch {
		case pasteErr == nil || errors.Is(pasteErr, tmux.ErrNudgeSubmitDeliveredUnobserved):
			// Delivered (or submit Enter delivered unobserved): finalize paste mark.
			_ = finalizeMailPasteSlotCAS(mailStore, m.ID, readerSess.ID, incarnation, claimAt)
		case errors.Is(pasteErr, runtime.ErrNudgeNotSubmitted):
			// Reminder text remained unsubmitted in the input buffer: release
			// the claimed paste slot so a future tick can retry in this incarnation.
			if stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: paste reminder for %s to %s: %v\n", m.ID, readerSess.ID, pasteErr) //nolint:errcheck
			}
			_ = releaseMailPasteSlotCAS(mailStore, m.ID, readerSess.ID, incarnation, claimAt)
		case errors.Is(pasteErr, runtime.ErrNudgeSubmitUnconfirmed):
			// Paste reached the pane even if submit could not be confirmed: keep
			// finalized paste mark so we never double-paste the same reminder.
			if stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: paste reminder for %s to %s: %v\n", m.ID, readerSess.ID, pasteErr) //nolint:errcheck
			}
			_ = finalizeMailPasteSlotCAS(mailStore, m.ID, readerSess.ID, incarnation, claimAt)
		default:
			// Delivery failed before landing (or live-only returned not delivered):
			// release the claimed slot so a future tick can retry once idle.
			if stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: paste reminder for %s to %s: %v\n", m.ID, readerSess.ID, pasteErr) //nolint:errcheck
			}
			_ = releaseMailPasteSlotCAS(mailStore, m.ID, readerSess.ID, incarnation, claimAt)
		}
	}
	return errors.Join(tickErrs...)
}

func claimMailPasteSlotCAS(mailStore beads.Store, msgID, sessionID, incarnation, claimAt string) (bool, error) {
	return updateMailMetadataCAS(mailStore, msgID, func(b beads.Bead) (map[string]string, bool, error) {
		if mailIsAckedRead(b) || mailHasPasteClaimForIncarnation(b.Metadata, sessionID, incarnation) {
			return nil, false, nil
		}
		attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
		attempts = append(attempts, mailAttempt{
			Session:     sessionID,
			Incarnation: incarnation,
			At:          claimAt,
			How:         "paste_claiming",
		})
		encoded := encodeMailAttempts(attempts)
		if encoded == "" {
			return nil, false, nil
		}
		return map[string]string{mailAttemptsMetadataKey: encoded}, true, nil
	})
}

func finalizeMailPasteSlotCAS(mailStore beads.Store, msgID, sessionID, incarnation, claimAt string) error {
	_, err := updateMailMetadataCAS(mailStore, msgID, func(b beads.Bead) (map[string]string, bool, error) {
		attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
		replaced := false
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].How == "paste_claiming" &&
				attempts[i].Session == sessionID &&
				attempts[i].Incarnation == incarnation &&
				attempts[i].At == claimAt {
				attempts[i].How = "paste"
				replaced = true
				break
			}
		}
		if !replaced {
			attempts = append(attempts, mailAttempt{
				Session:     sessionID,
				Incarnation: incarnation,
				At:          claimAt,
				How:         "paste",
			})
		}
		encoded := encodeMailAttempts(attempts)
		if encoded == "" {
			return nil, false, nil
		}
		return map[string]string{mailAttemptsMetadataKey: encoded}, true, nil
	})
	return err
}

func releaseMailPasteSlotCAS(mailStore beads.Store, msgID, sessionID, incarnation, claimAt string) error {
	_, err := updateMailMetadataCAS(mailStore, msgID, func(b beads.Bead) (map[string]string, bool, error) {
		attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
		idx := -1
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].How == "paste_claiming" &&
				attempts[i].Session == sessionID &&
				attempts[i].Incarnation == incarnation &&
				attempts[i].At == claimAt {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, false, nil
		}
		attempts = append(attempts[:idx], attempts[idx+1:]...)
		return map[string]string{mailAttemptsMetadataKey: encodeMailAttempts(attempts)}, true, nil
	})
	return err
}

// dispatchSessionEligibleForMailPaste enforces rule 4:
//   - ACP sessions are never pasted (only their owning process can prompt them;
//     see cmd_nudge.go ACP refusal).
//   - Only submit-verify families whose prompt pane gc can read cleanly may be
//     pasted: Claude is enabled; Codex is gated by dispatchMailPasteCodexEnabled
//     waiting on T6's real-screen run; Neon/Gemini and other providers are never
//     pasted until gc can read their panes.
func dispatchSessionEligibleForMailPaste(info sessionpkg.Info, cfg *config.City) bool {
	if strings.EqualFold(strings.TrimSpace(info.Transport), config.SessionTransportACP) {
		return false
	}
	var fallback string
	if agentCfg := sessionAgentConfigInfo(cfg, info); agentCfg != nil {
		fallback = agentCfg.Provider
	}
	family := strings.ToLower(strings.TrimSpace(sessionpkg.ProviderFamilyFromInfo(info, fallback)))
	switch family {
	case "claude":
		return true
	case "codex":
		return dispatchMailPasteCodexEnabled
	default:
		return false
	}
}

func buildDefaultDispatchMailPasteFunc(opts dispatchScanOptions, sessStore beads.Store) dispatchMailPasteFunc {
	if opts.Cfg == nil || opts.CityPath == "" {
		return nil
	}
	return func(info sessionpkg.Info, text string) error {
		target, err := resolveNudgeTarget(info.ID, io.Discard)
		if err != nil {
			return err
		}
		providerName := strings.TrimSpace(os.Getenv("GC_SESSION"))
		if providerName == "" {
			providerName = strings.TrimSpace(opts.Cfg.Session.Provider)
		}
		sp, err := newSessionProviderForCityByName(opts.Cfg, providerName, opts.Cfg.Session, loadedCityName(opts.Cfg, opts.CityPath), opts.CityPath)
		if err != nil {
			return err
		}
		handle, err := workerHandleForNudgeTarget(target, sessStore, sp)
		if err != nil {
			return err
		}
		res, err := handle.Nudge(context.Background(), worker.NudgeRequest{
			Text:     text,
			Delivery: worker.NudgeDeliveryImmediate,
			Source:   "mail",
			Wake:     worker.NudgeWakeLiveOnly,
		})
		if err != nil {
			if errors.Is(err, tmux.ErrNudgeSubmitDeliveredUnobserved) {
				return tmux.ErrNudgeSubmitDeliveredUnobserved
			}
			return err
		}
		if unconfirmed := res.UnconfirmedSubmitError(target.agentKey()); unconfirmed != nil {
			return unconfirmed
		}
		if !res.Landed() {
			return errDispatchMailPasteNotDelivered
		}
		return nil
	}
}

func lookupRecoveryMail(mailStore beads.Store, recoveryKey string) (beads.Bead, bool, error) {
	if mailStore == nil || strings.TrimSpace(recoveryKey) == "" {
		return beads.Bead{}, false, nil
	}
	matches, err := mailStore.List(beads.ListQuery{
		Type:          "message",
		Metadata:      map[string]string{mailRecoveryKeyMetadataKey: recoveryKey},
		IncludeClosed: true,
		TierMode:      beads.FederatedReadTier,
	})
	if err != nil {
		return beads.Bead{}, false, err
	}
	if len(matches) == 0 {
		return beads.Bead{}, false, nil
	}
	return matches[0], true, nil
}

func copyConversationLabels(mailStore beads.Store, orig beads.Bead, newMsg mail.Message) error {
	if mailStore == nil || newMsg.ID == "" {
		return nil
	}
	var origThread, origReplyTo string
	for _, l := range orig.Labels {
		if strings.HasPrefix(l, "thread:") && origThread == "" {
			origThread = strings.TrimPrefix(l, "thread:")
		} else if strings.HasPrefix(l, "reply-to:") && origReplyTo == "" {
			origReplyTo = strings.TrimPrefix(l, "reply-to:")
		}
	}
	var addLabels, removeLabels []string
	if origThread != "" && origThread != newMsg.ThreadID {
		addLabels = append(addLabels, "thread:"+origThread)
		if newMsg.ThreadID != "" {
			removeLabels = append(removeLabels, "thread:"+newMsg.ThreadID)
		}
	}
	if origReplyTo != "" {
		addLabels = append(addLabels, "reply-to:"+origReplyTo)
	}
	if len(addLabels) == 0 && len(removeLabels) == 0 {
		return nil
	}
	return mailStore.Update(newMsg.ID, beads.UpdateOpts{
		Labels:       addLabels,
		RemoveLabels: removeLabels,
	})
}

func notifyRecoveredMail(
	opts dispatchScanOptions,
	mailStore beads.Store,
	sessions []sessionpkg.Info,
	msg mail.Message,
	targetAddr, targetSessID, sender string,
	now time.Time,
	stderr io.Writer,
) {
	if opts.Cfg == nil || opts.CityPath == "" || msg.ID == "" {
		return
	}
	if normalizeNamedSessionTarget(targetAddr) == "human" {
		return
	}
	var (
		targetSess    sessionpkg.Info
		hasTargetSess bool
	)
	if targetSessID != "" {
		if s, ok := findDispatchSession(sessions, targetSessID); ok && dispatchSessionIsLive(s) {
			targetSess = s
			hasTargetSess = true
		}
	}
	if !hasTargetSess {
		if s, ok := findDispatchMailReaderSession(sessions, beads.Bead{Assignee: targetAddr}); ok && dispatchSessionIsLive(s) {
			targetSess = s
			hasTargetSess = true
		}
	}
	if !hasTargetSess {
		return
	}
	nudgeFn := newBoundMailNudgeFunc(opts.CityPath, opts.Cfg, opts.CityStore, targetSess, sender)
	notice := msg
	notice.To = targetAddr
	if notifyStoredMail(notice, nudgeFn, nil, "gc dispatch tick", stderr) {
		_ = appendMailAttemptCAS(mailStore, msg.ID, mailAttempt{
			Session:     targetSess.ID,
			Incarnation: strings.TrimSpace(targetSess.ContinuationEpoch),
			At:          now.Format(time.RFC3339),
			How:         "notify",
		})
	}
}

func handleEndedReaderMail(
	opts dispatchScanOptions,
	mp *beadmail.Provider,
	mailStore, sessStore beads.Store,
	rec events.Recorder,
	sessions []sessionpkg.Info,
	orig beads.Bead,
	endedReader sessionpkg.Info,
	now time.Time,
	stderr io.Writer,
) error {
	senderSessID := strings.TrimSpace(orig.Metadata[mailSenderSessionMetadataKey])
	if senderSessID == "" {
		senderSessID = strings.TrimSpace(orig.Metadata[mail.FromSessionIDMetadataKey])
	}
	if senderSessID == "" && orig.From != "" && orig.From != "human" {
		if s, ok := findDispatchSession(sessions, orig.From); ok {
			senderSessID = s.ID
		}
	}

	origWasConfirmStamped := strings.TrimSpace(orig.Metadata[mailSentAtMetadataKey]) != "" ||
		strings.TrimSpace(orig.Metadata[mailReaderSessionMetadataKey]) != ""
	readerTicket := strings.TrimSpace(orig.Metadata[mailReaderTicketMetadataKey])
	if readerTicket == "" && !origWasConfirmStamped {
		readerTicket = resolveSessionCurrentTicket(sessStore, endedReader.ID)
	}

	ts := now.Format(time.RFC3339)

	// 1. If a live non-sender session holds mail.reader_ticket in progress,
	// forward the mail there, mark & archive the original in the same pass.
	if readerTicket != "" {
		holder, hasHolder, _, lookupErr := findLiveHolderForTicketWithErr(
			opts.Cfg,
			opts.CityPath,
			opts.CityStore,
			sessStore,
			opts.RigStores,
			sessions,
			readerTicket,
			senderSessID,
		)
		if lookupErr != nil {
			// Leave the original open and pending when ticket resolution hit a
			// transient store error.
			return fmt.Errorf("looking up holder for ticket %s: %w", readerTicket, lookupErr)
		}
		if hasHolder {
			destAddr := sessionpkg.MailboxAddressFromInfo(holder)
			if destAddr == "" {
				destAddr = holder.ID
			}
			recoveryKey := "forwarded:" + orig.ID
			existing, alreadySent, err := lookupRecoveryMail(mailStore, recoveryKey)
			if err != nil {
				return fmt.Errorf("checking existing forward for %s: %w", orig.ID, err)
			}
			var fwdMsg mail.Message
			if alreadySent {
				fwdMsg = mail.Message{ID: existing.ID, From: existing.From, To: existing.Assignee}
			} else {
				fwdMsg, err = mp.Send(orig.From, destAddr, orig.Title, orig.Description)
				if err != nil {
					return fmt.Errorf("forwarding %s to %s: %w", orig.ID, destAddr, err)
				}
				if err := copyConversationLabels(mailStore, orig, fwdMsg); err != nil {
					return fmt.Errorf("preserving thread links on forward %s: %w", fwdMsg.ID, err)
				}
			}
			fwdMeta := map[string]string{
				mailNotifyMetadataKey:        "true",
				mailReaderSessionMetadataKey: holder.ID,
				mailReaderTicketMetadataKey:  readerTicket,
				mailSentAtMetadataKey:        ts,
				mailRecoveryKeyMetadataKey:   recoveryKey,
			}
			if senderSessID != "" {
				fwdMeta[mailSenderSessionMetadataKey] = senderSessID
			}
			if st := strings.TrimSpace(orig.Metadata[mailSenderTicketMetadataKey]); st != "" {
				fwdMeta[mailSenderTicketMetadataKey] = st
			}
			if err := mailStore.SetMetadataBatch(fwdMsg.ID, fwdMeta); err != nil {
				return fmt.Errorf("stamping forwarded mail %s: %w", fwdMsg.ID, err)
			}
			if !alreadySent {
				notifyRecoveredMail(opts, mailStore, sessions, fwdMsg, destAddr, holder.ID, orig.From, now, stderr)
			}

			// Mark and archive the original in the same pass so a later session
			// on the same lane address never sees it again.
			if err := mailStore.SetMetadataBatch(orig.ID, map[string]string{
				mailReturnedAtMetadataKey:     ts,
				mailReturnedReasonMetadataKey: "forwarded_to_ticket_holder",
				mailReturnedToMetadataKey:     destAddr,
			}); err != nil {
				return fmt.Errorf("marking forwarded original %s: %w", orig.ID, err)
			}
			if err := mp.Archive(orig.ID); err != nil {
				return fmt.Errorf("archiving forwarded original %s: %w", orig.ID, err)
			}
			if rec != nil {
				rec.Record(events.Event{
					Type:    mailReturnedEventType,
					Actor:   "dispatch",
					Subject: orig.ID,
					Message: fmt.Sprintf("forwarded_to_ticket_holder:%s", destAddr),
				})
			}
			return nil
		}
	}

	// 2. Otherwise return the mail to the sender's live lane address, falling
	// back to session.park_alert_to (same road as sendNudgeDeadLetter).
	returnAddr, returnSessID := resolveReturnRecipient(opts.Cfg, sessions, orig, senderSessID)
	if returnAddr == "" {
		return fmt.Errorf("no live sender address and session.park_alert_to is unset")
	}
	retSub := fmt.Sprintf("RETURNED %s: %s", orig.ID, orig.Title)
	retBody := fmt.Sprintf(
		"Original message %s to %s (%s) could not be delivered because session %s ended.\n\nOriginal subject: %s\n",
		orig.ID, orig.Assignee, endedReader.ID, endedReader.ID, orig.Title,
	)
	recoveryKey := "returned:" + orig.ID
	existing, alreadySent, err := lookupRecoveryMail(mailStore, recoveryKey)
	if err != nil {
		return fmt.Errorf("checking existing RETURNED mail for %s: %w", orig.ID, err)
	}
	var retMsg mail.Message
	if alreadySent {
		retMsg = mail.Message{ID: existing.ID, From: existing.From, To: existing.Assignee}
	} else {
		retMsg, err = mp.Send("dispatch", returnAddr, retSub, retBody)
		if err != nil {
			return fmt.Errorf("sending RETURNED mail for %s to %s: %w", orig.ID, returnAddr, err)
		}
	}
	retMeta := map[string]string{
		mailNotifyMetadataKey:      "true",
		mailIsReturnMetadataKey:    "true",
		mailSentAtMetadataKey:      ts,
		mailRecoveryKeyMetadataKey: recoveryKey,
	}
	if returnSessID != "" {
		retMeta[mailReaderSessionMetadataKey] = returnSessID
	}
	if err := mailStore.SetMetadataBatch(retMsg.ID, retMeta); err != nil {
		return fmt.Errorf("stamping RETURNED mail %s: %w", retMsg.ID, err)
	}
	if !alreadySent {
		notifyRecoveredMail(opts, mailStore, sessions, retMsg, returnAddr, returnSessID, "dispatch", now, stderr)
	}

	// Mark and archive the original in the same pass: mail.recovery_key prevents
	// duplicate RETURNED mail across retries even if archive fails mid-pass, and
	// archiving prevents the lane's next session from seeing the original.
	if err := mailStore.SetMetadataBatch(orig.ID, map[string]string{
		mailReturnedAtMetadataKey:     ts,
		mailReturnedReasonMetadataKey: "reader_ended",
		mailReturnedToMetadataKey:     returnAddr,
	}); err != nil {
		return fmt.Errorf("marking returned original %s: %w", orig.ID, err)
	}
	if err := mp.Archive(orig.ID); err != nil {
		return fmt.Errorf("archiving returned original %s: %w", orig.ID, err)
	}
	if rec != nil {
		rec.Record(events.Event{
			Type:    mailReturnedEventType,
			Actor:   "dispatch",
			Subject: orig.ID,
			Message: fmt.Sprintf("reader_ended:%s", returnAddr),
		})
	}
	return nil
}

// resolveReturnRecipient chooses where a RETURNED mail goes:
//  1. A live session matching the sender's session ID or lane address.
//  2. A configured fixed-lane address for the sender (so the lane's next
//     session reads it, excluding pool-managed ephemeral workers and "human").
//  3. session.park_alert_to (matching sendNudgeDeadLetter in nudge_dead_letter.go).
func resolveReturnRecipient(cfg *config.City, sessions []sessionpkg.Info, orig beads.Bead, senderSessID string) (addr string, readerSessID string) {
	from := normalizeNamedSessionTarget(orig.From)
	if from != "" && from != "human" {
		// Check if sender's exact session is still live.
		if senderSessID != "" {
			if s, ok := findDispatchSession(sessions, senderSessID); ok && dispatchSessionIsLive(s) {
				if a := sessionpkg.MailboxAddressFromInfo(s); a != "" {
					return a, s.ID
				}
				return s.ID, s.ID
			}
		}
		// Check if any live session currently holds the sender's lane address.
		for _, s := range sessions {
			if !dispatchSessionIsLive(s) {
				continue
			}
			for _, a := range sessionpkg.MailboxAddressesFromInfo(s) {
				if normalizeNamedSessionTarget(a) == from {
					primary := sessionpkg.MailboxAddressFromInfo(s)
					if primary == "" {
						primary = s.ID
					}
					return primary, s.ID
				}
			}
		}
		// If the sender is a configured non-pool fixed lane, return to its lane
		// address so the next session of that lane receives it.
		if cfg != nil {
			if agentCfg := findDispatchAgentConfig(cfg, from); agentCfg != nil && !agentCfg.SupportsInstanceExpansion() {
				return agentCfg.QualifiedName(), ""
			}
		}
	}

	// Fallback: session.park_alert_to (same road as sendNudgeDeadLetter).
	if cfg != nil {
		if alertTo := strings.TrimSpace(cfg.Session.ParkAlertTo); alertTo != "" {
			if s, ok := findDispatchSession(sessions, alertTo); ok && dispatchSessionIsLive(s) {
				if a := sessionpkg.MailboxAddressFromInfo(s); a != "" {
					return a, s.ID
				}
				return alertTo, s.ID
			}
			return alertTo, ""
		}
	}
	return "", ""
}
