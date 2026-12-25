package main

import (
	"context"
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
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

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

	for _, m := range msgs {
		if strings.TrimSpace(m.Metadata[mailNotifyMetadataKey]) != "true" {
			continue
		}
		if mailIsAckedRead(m) || strings.TrimSpace(m.Metadata[mailReturnedAtMetadataKey]) != "" {
			continue
		}

		readerKey := strings.TrimSpace(m.Metadata[mailReaderSessionMetadataKey])
		if readerKey == "" {
			readerKey = strings.TrimSpace(m.Assignee)
		}
		readerSess, readerFound := findDispatchSession(sessions, readerKey)

		// Rule 5: Ended reader session.
		if readerFound && mailSessionEnded(readerSess) {
			// A RETURNED mail is never itself returned: unread past the bound
			// it stays open and overdue in the health file.
			if strings.TrimSpace(m.Metadata[mailIsReturnMetadataKey]) == "true" {
				continue
			}
			if err := handleEndedReaderMail(opts, mp, mailStore, sessStore, rec, sessions, m, readerSess, now); err != nil && stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: ended-reader mail %s: %v\n", m.ID, err) //nolint:errcheck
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
		if mailHasAttemptForIncarnation(m.Metadata, readerSess.ID, incarnation, "paste") {
			continue
		}

		reminder := mailReminderText(opts.Cfg, m.From, m.ID)
		if pasteFn != nil {
			if err := pasteFn(readerSess, reminder); err != nil {
				if stderr != nil {
					fmt.Fprintf(stderr, "gc dispatch tick: paste reminder for %s to %s: %v\n", m.ID, readerSess.ID, err) //nolint:errcheck
				}
				continue
			}
		}
		attempts := parseMailAttempts(m.Metadata[mailAttemptsMetadataKey])
		attempts = append(attempts, mailAttempt{
			Session:     readerSess.ID,
			Incarnation: incarnation,
			At:          now.Format(time.RFC3339),
			How:         "paste",
		})
		if encoded := encodeMailAttempts(attempts); encoded != "" {
			_ = mailStore.SetMetadata(m.ID, mailAttemptsMetadataKey, encoded)
		}
	}
	return nil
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
			return err
		}
		return res.UnconfirmedSubmitError(target.agentKey())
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
) error {
	senderSessID := strings.TrimSpace(orig.Metadata[mailSenderSessionMetadataKey])
	if senderSessID == "" && orig.From != "" && orig.From != "human" {
		if s, ok := findDispatchSession(sessions, orig.From); ok {
			senderSessID = s.ID
		}
	}

	readerTicket := strings.TrimSpace(orig.Metadata[mailReaderTicketMetadataKey])
	if readerTicket == "" {
		readerTicket = resolveSessionCurrentTicket(sessStore, endedReader.ID)
	}

	ts := now.Format(time.RFC3339)

	// 1. If a live non-sender session holds mail.reader_ticket in progress,
	// forward the mail there, mark & archive the original in the same pass.
	if readerTicket != "" {
		holder, hasHolder, _ := findLiveHolderForTicket(
			opts.Cfg,
			opts.CityPath,
			opts.CityStore,
			sessStore,
			opts.RigStores,
			sessions,
			readerTicket,
			senderSessID,
		)
		if hasHolder {
			destAddr := sessionpkg.MailboxAddressFromInfo(holder)
			if destAddr == "" {
				destAddr = holder.ID
			}
			fwdMsg, suppressed, err := mp.SendDeduped(orig.From, destAddr, orig.Title, orig.Description, "forwarded:"+orig.ID)
			if err != nil {
				return fmt.Errorf("forwarding %s to %s: %w", orig.ID, destAddr, err)
			}
			if !suppressed {
				fwdMeta := map[string]string{
					mailNotifyMetadataKey:        "true",
					mailReaderSessionMetadataKey: holder.ID,
					mailReaderTicketMetadataKey:  readerTicket,
					mailSentAtMetadataKey:        ts,
				}
				if senderSessID != "" {
					fwdMeta[mailSenderSessionMetadataKey] = senderSessID
				}
				if st := strings.TrimSpace(orig.Metadata[mailSenderTicketMetadataKey]); st != "" {
					fwdMeta[mailSenderTicketMetadataKey] = st
				}
				_ = mailStore.SetMetadataBatch(fwdMsg.ID, fwdMeta)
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
	var (
		retMsg     mail.Message
		suppressed bool
		err        error
	)
	retMsg, suppressed, err = mp.SendDeduped("dispatch", returnAddr, retSub, retBody, "returned:"+orig.ID)
	if err != nil {
		return fmt.Errorf("sending RETURNED mail for %s to %s: %w", orig.ID, returnAddr, err)
	}
	if !suppressed {
		retMeta := map[string]string{
			mailNotifyMetadataKey:   "true",
			mailIsReturnMetadataKey: "true",
			mailSentAtMetadataKey:   ts,
		}
		if returnSessID != "" {
			retMeta[mailReaderSessionMetadataKey] = returnSessID
		}
		_ = mailStore.SetMetadataBatch(retMsg.ID, retMeta)
	}

	// Mark and archive the original in the same pass: the dedup key
	// returned:<ID> only holds while the RETURNED mail stays open, so the
	// mark + archive on the original is what guarantees RETURNED happens once
	// and prevents the lane's next session from seeing the original.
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
