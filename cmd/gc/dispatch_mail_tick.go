package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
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

	// Dedup keys of the mail the tick stores: the original's ID follows.
	dispatchForwardedKeyPrefix = "forwarded:"
	dispatchReturnedKeyPrefix  = "returned:"
)

// dispatchMailPasteCodexEnabled gates the 2-minute paste for Codex sessions.
// Kept false until T6's real-screen Codex run settles mid-turn paste behavior;
// Codex mail without acknowledgement is reported overdue at claim_bound (3m).
var dispatchMailPasteCodexEnabled = false

// dispatchMailPasteFunc delivers one immediate paste reminder into a live
// session's pane. Tests inject a stub via dispatchScanOptions.MailPasteFunc.
type dispatchMailPasteFunc func(info sessionpkg.Info, text string) error

// dispatchMailTurnFunc asks for a turn of recipient, a session ID or a lane
// address, for the stored mail messageID from sender. The command wires it
// (loadDispatchCLIOptions); a scan without one cannot ask.
type dispatchMailTurnFunc func(recipient, sender, messageID string) error

// dispatchMailTurn is the turn that a mail the tick stored still has to be
// given. Storing mail reaches nobody by itself: an idle session reads its inbox
// at its next prompt, and nothing else brings one on.
type dispatchMailTurn struct {
	messageID string
	sender    string
	recipient string
	reader    sessionpkg.Info // zero when no live session answers to recipient
}

// runDispatchMailTick executes the mail half of `gc dispatch tick` when
// [dispatch] confirm = "on":
//  1. Ended reader session: forwards unacked notify mail to the live holder of
//     mail.reader_ticket (never back to the sender, and never for a ticket that
//     is not known to be this city's), else sends one RETURNED
//     mail to the sender's live lane address (falling back to
//     session.park_alert_to), marking and archiving the original in the same
//     pass. RETURNED mail is never itself returned.
//  2. Two-minute paste: for an unacked notify mail >= 2m old addressed to a
//     live session, pastes one immediate reminder per incarnation only when
//     the session is non-ACP, belongs to a paste-enabled submit-verify family
//     (Claude now; Codex gated behind dispatchMailPasteCodexEnabled waiting on
//     T6), and the pane is read as idle (idle && known).
//
// It returns the turns to ask for: one for each mail it stored, and one for each
// it stored earlier whose turn was not requested then, because the request
// failed or the check was cut off before it. After claim_bound the health file
// reports such a mail as overdue, and the check stops asking.
func runDispatchMailTick(opts dispatchScanOptions, stderr io.Writer) ([]dispatchMailTurn, error) {
	if opts.Cfg == nil || !opts.Cfg.Dispatch.ConfirmEnabled() {
		return nil, nil
	}
	sessStore := opts.SessionStore
	if sessStore == nil && opts.CityStore != nil {
		sessStore = cliSessionStore(opts.CityStore, opts.Cfg, opts.CityPath)
	}
	mailStore := dispatchMailStore(opts)
	if sessStore == nil || mailStore == nil {
		return nil, nil
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Include closed sessions so ended readers and ended senders are visible.
	sessions, err := sessionFrontDoor(sessStore).List("all", "")
	if err != nil {
		return nil, fmt.Errorf("listing sessions for mail tick: %w", err)
	}

	msgs, err := beads.HandlesFor(mailStore).Live.List(beads.ListQuery{
		Type:     "message",
		Status:   "open",
		TierMode: beads.FederatedReadTier,
	})
	if err != nil {
		return nil, fmt.Errorf("listing open messages for mail tick: %w", err)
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

	var turns []dispatchMailTurn
	for _, m := range msgs {
		if !mailTracksTurn(m) {
			continue
		}
		if mailIsRead(m) || strings.TrimSpace(m.Metadata[mailReturnedAtMetadataKey]) != "" {
			continue
		}

		readerSessID := strings.TrimSpace(m.Metadata[mailReaderSessionMetadataKey])
		readerKey := firstNonEmpty(readerSessID, strings.TrimSpace(m.Assignee))
		readerSess, readerFound := findDispatchSession(sessions, readerKey)

		// A mail the tick stored and got no turn for. The request also wakes a
		// session that sleeps and starts a lane that has none, so only a reader
		// that has ended is left out. Without a reader session the mail is for a
		// lane, and an ended session of that lane says nothing about the next.
		readerEnded := readerFound && mailSessionEnded(readerSess)
		if (!readerEnded || readerSessID == "") && !mailIsCurrentlyAcked(m, readerSess, readerFound) &&
			dispatchMailTurnNotRequested(m) && now.Sub(mailSentTime(m)) < opts.Cfg.Dispatch.ClaimBoundDuration() {
			turn := dispatchMailTurn{messageID: m.ID, sender: m.From, recipient: readerKey}
			if !readerEnded {
				turn.reader = readerSess
			}
			turns = append(turns, turn)
			continue
		}

		// Rule 5: Ended reader session.
		if readerEnded {
			// A RETURNED mail is never itself returned: unread past the bound
			// it stays open and overdue in the health file.
			if strings.TrimSpace(m.Metadata[mailIsReturnMetadataKey]) == "true" {
				continue
			}
			turn, err := handleEndedReaderMail(opts, mp, mailStore, sessStore, rec, sessions, m, readerSess, now)
			if err != nil && stderr != nil {
				fmt.Fprintf(stderr, "gc dispatch tick: ended-reader mail %s: %v\n", m.ID, err) //nolint:errcheck
			}
			if turn.messageID != "" {
				turns = append(turns, turn)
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
		if mailHasAttemptForIncarnation(m.Metadata, readerSess.ID, incarnation, mailAttemptPaste) {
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
			How:         mailAttemptPaste,
		})
		if encoded := encodeMailAttempts(attempts); encoded != "" {
			_ = mailStore.SetMetadata(m.ID, mailAttemptsMetadataKey, encoded)
		}
	}
	return turns, nil
}

func dispatchMailStore(opts dispatchScanOptions) beads.Store {
	if opts.MailStore == nil && opts.CityStore != nil {
		return cliMailStore(opts.CityStore, opts.Cfg, opts.CityPath).Store
	}
	return opts.MailStore
}

// dispatchMailTurnNotRequested reports whether m is a mail the tick stored for
// which no turn has been requested. Other mail is asked for by its sender, who
// is told when that fails.
func dispatchMailTurnNotRequested(m beads.Bead) bool {
	key := m.Metadata[mail.DedupKeyMetadataKey]
	if !strings.HasPrefix(key, dispatchForwardedKeyPrefix) && !strings.HasPrefix(key, dispatchReturnedKeyPrefix) {
		return false
	}
	return !slices.ContainsFunc(parseMailAttempts(m.Metadata[mailAttemptsMetadataKey]), func(a mailAttempt) bool { return a.How == mailAttemptNotify })
}

// askDispatchMailTurns asks for each turn once and records on its mail whether it
// was requested. A request can wait for a busy session, so it runs last in the tick,
// when the health file is written; a mail read or asked for by then needs none.
func askDispatchMailTurns(opts dispatchScanOptions, turns []dispatchMailTurn, stderr io.Writer) {
	mailStore := dispatchMailStore(opts)
	asked := make(map[string]bool, len(turns))
	for _, turn := range turns {
		if asked[turn.messageID] {
			continue
		}
		asked[turn.messageID] = true
		m, err := mailStore.Get(turn.messageID)
		if err != nil {
			fmt.Fprintf(stderr, "gc dispatch tick: reading mail %s to ask for its turn: %v\n", turn.messageID, err) //nolint:errcheck // best-effort stderr
			continue
		}
		if m.Status == "closed" || mailIsRead(m) || !dispatchMailTurnNotRequested(m) {
			continue
		}
		err = errors.New("this check has no way to ask")
		if opts.MailTurnFunc != nil {
			err = opts.MailTurnFunc(turn.recipient, turn.sender, turn.messageID)
		}
		attempt := mailAttempt{
			Session:     turn.reader.ID,
			Incarnation: strings.TrimSpace(turn.reader.ContinuationEpoch),
			At:          time.Now().UTC().Format(time.RFC3339),
			How:         mailAttemptNotify,
		}
		if err != nil {
			attempt.How = mailAttemptNotifyFailed
			fmt.Fprintf(stderr, "gc dispatch tick: mail %s to %s is stored, but no turn could be requested for it: %v\n", turn.messageID, turn.recipient, err) //nolint:errcheck // best-effort stderr
		}
		if err := recordMailAttempt(mailStore, turn.messageID, attempt); err != nil {
			fmt.Fprintf(stderr, "gc dispatch tick: recording the turn of mail %s: %v\n", turn.messageID, err) //nolint:errcheck // best-effort stderr
		}
	}
}

// storeDispatchMail stores a mail once under key and marks it with meta. An
// earlier tick that ended between the two left it unmarked, and nothing would
// follow it up, so it is marked now.
func storeDispatchMail(mp *beadmail.Provider, mailStore beads.Store, from, to, subject, body, key string, meta map[string]string) (mail.Message, error) {
	msg, existed, err := mp.SendDeduped(from, to, subject, body, key)
	if err != nil {
		return mail.Message{}, err
	}
	if existed {
		b, err := mailStore.Get(msg.ID)
		if err != nil {
			return mail.Message{}, err
		}
		if b.Metadata[mailSentAtMetadataKey] != "" {
			return msg, nil
		}
	}
	if err := mailStore.SetMetadataBatch(msg.ID, meta); err != nil {
		return mail.Message{}, fmt.Errorf("marking %s: %w", msg.ID, err)
	}
	return msg, nil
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

// handleEndedReaderMail forwards or returns orig and archives it. The turn it
// returns is owed as soon as the new mail is stored, also when a later step
// fails.
func handleEndedReaderMail(
	opts dispatchScanOptions,
	mp *beadmail.Provider,
	mailStore, sessStore beads.Store,
	rec events.Recorder,
	sessions []sessionpkg.Info,
	orig beads.Bead,
	endedReader sessionpkg.Info,
	now time.Time,
) (dispatchMailTurn, error) {
	senderSessID := firstNonEmpty(strings.TrimSpace(orig.Metadata[mailSenderSessionMetadataKey]), strings.TrimSpace(orig.Metadata[mail.FromSessionIDMetadataKey]))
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
	// forward the mail there, mark & archive the original in the same pass. A
	// ticket of another city has no holder here, and the RETURNED mail says so.
	// While it is in doubt which city holds the ticket, the mail stays as it is.
	var elsewhere *heldElsewhereError
	if readerTicket != "" {
		holder, hasHolder, _, err := findLiveHolderForTicket(
			opts.Cfg,
			opts.CityPath,
			opts.CityStore,
			sessStore,
			opts.RigStores,
			sessions,
			readerTicket,
			senderSessID,
		)
		if err != nil && !errors.As(err, &elsewhere) {
			// Returning the mail would be wrong if the ticket has a holder.
			return dispatchMailTurn{}, fmt.Errorf("looking up the holder of %s: %w", readerTicket, err)
		}
		if elsewhere != nil && elsewhere.inDoubt {
			// So it would be if the live session of that name is the holder.
			return dispatchMailTurn{}, fmt.Errorf("%w. A live session of this city has its assignee's name, so the mail is kept until a label or a new claim says which city holds the ticket", err)
		}
		if hasHolder {
			destAddr := sessionpkg.MailboxAddressFromInfo(holder)
			if destAddr == "" {
				destAddr = holder.ID
			}
			// To the holder's session and from the original's, by ID: either name
			// can be another session's by now.
			fwdMeta := map[string]string{
				mailNotifyMetadataKey:        "true",
				mailReaderSessionMetadataKey: holder.ID,
				mailReaderTicketMetadataKey:  readerTicket,
				mailSentAtMetadataKey:        ts,
				mail.ToSessionIDMetadataKey:  holder.ID,
				mail.ToDisplayMetadataKey:    destAddr,
			}
			if senderSessID != "" {
				fwdMeta[mailSenderSessionMetadataKey] = senderSessID
				fwdMeta[mail.FromSessionIDMetadataKey] = senderSessID
				fwdMeta[mail.FromDisplayMetadataKey] = firstNonEmpty(orig.Metadata[mail.FromDisplayMetadataKey], orig.From)
			}
			if st := strings.TrimSpace(orig.Metadata[mailSenderTicketMetadataKey]); st != "" {
				fwdMeta[mailSenderTicketMetadataKey] = st
			}
			fwdMsg, err := storeDispatchMail(mp, mailStore, orig.From, holder.ID, orig.Title, orig.Description, dispatchForwardedKeyPrefix+orig.ID, fwdMeta)
			if err != nil {
				return dispatchMailTurn{}, fmt.Errorf("forwarding %s to %s: %w", orig.ID, destAddr, err)
			}
			turn := dispatchMailTurn{messageID: fwdMsg.ID, sender: fwdMsg.From, recipient: holder.ID, reader: holder}

			// Mark and archive the original in the same pass so a later session
			// on the same lane address never sees it again.
			if err := mailStore.SetMetadataBatch(orig.ID, map[string]string{
				mailReturnedAtMetadataKey:     ts,
				mailReturnedReasonMetadataKey: "forwarded_to_ticket_holder",
				mailReturnedToMetadataKey:     destAddr,
			}); err != nil {
				return turn, fmt.Errorf("marking forwarded original %s: %w", orig.ID, err)
			}
			if err := mp.Archive(orig.ID); err != nil {
				return turn, fmt.Errorf("archiving forwarded original %s: %w", orig.ID, err)
			}
			if rec != nil {
				rec.Record(events.Event{
					Type:    mailReturnedEventType,
					Actor:   "dispatch",
					Subject: orig.ID,
					Message: fmt.Sprintf("forwarded_to_ticket_holder:%s", destAddr),
				})
			}
			return turn, nil
		}
	}

	// 2. Otherwise return the mail to the sender's live lane address, falling
	// back to session.park_alert_to (same road as sendNudgeDeadLetter).
	returnAddr, returnSess := resolveReturnRecipient(opts.Cfg, sessions, orig, senderSessID)
	if returnAddr == "" {
		return dispatchMailTurn{}, fmt.Errorf("no live sender address and session.park_alert_to is unset")
	}
	retSub := fmt.Sprintf("RETURNED %s: %s", orig.ID, orig.Title)
	retBody := fmt.Sprintf(
		"Original message %s to %s (%s) could not be delivered because session %s ended.\n\nOriginal subject: %s\n",
		orig.ID, orig.Assignee, endedReader.ID, endedReader.ID, orig.Title,
	)
	if elsewhere != nil {
		retBody += fmt.Sprintf("\nIt was not passed on: the reader's ticket %v.\n", elsewhere)
	}
	retMeta := map[string]string{
		mailIsReturnMetadataKey: "true",
		mailSentAtMetadataKey:   ts,
	}
	if !isPersonMailAddress(returnAddr) {
		retMeta[mailNotifyMetadataKey] = "true"
	}
	if returnSess.ID != "" {
		retMeta[mailReaderSessionMetadataKey] = returnSess.ID
	}
	retMsg, err := storeDispatchMail(mp, mailStore, "dispatch", returnAddr, retSub, retBody, dispatchReturnedKeyPrefix+orig.ID, retMeta)
	if err != nil {
		return dispatchMailTurn{}, fmt.Errorf("sending RETURNED mail for %s to %s: %w", orig.ID, returnAddr, err)
	}
	var turn dispatchMailTurn
	if !isPersonMailAddress(returnAddr) {
		turn = dispatchMailTurn{messageID: retMsg.ID, sender: retMsg.From, recipient: firstNonEmpty(returnSess.ID, returnAddr), reader: returnSess}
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
		return turn, fmt.Errorf("marking returned original %s: %w", orig.ID, err)
	}
	if err := mp.Archive(orig.ID); err != nil {
		return turn, fmt.Errorf("archiving returned original %s: %w", orig.ID, err)
	}
	if rec != nil {
		rec.Record(events.Event{
			Type:    mailReturnedEventType,
			Actor:   "dispatch",
			Subject: orig.ID,
			Message: fmt.Sprintf("reader_ended:%s", returnAddr),
		})
	}
	return turn, nil
}

// resolveReturnRecipient chooses where a RETURNED mail goes:
//  1. A live session matching the sender's session ID or lane address.
//  2. A configured fixed-lane address for the sender (so the lane's next
//     session reads it, excluding pool-managed ephemeral workers and "human").
//  3. session.park_alert_to (matching sendNudgeDeadLetter in nudge_dead_letter.go).
//
// reader is the live session that gets it, and is empty when none does yet.
func resolveReturnRecipient(cfg *config.City, sessions []sessionpkg.Info, orig beads.Bead, senderSessID string) (addr string, reader sessionpkg.Info) {
	from := normalizeNamedSessionTarget(orig.From)
	if from != "" && from != "human" {
		// Check if sender's exact session is still live.
		if senderSessID != "" {
			if s, ok := findDispatchSession(sessions, senderSessID); ok && dispatchSessionIsLive(s) {
				if a := sessionpkg.MailboxAddressFromInfo(s); a != "" {
					return a, s
				}
				return s.ID, s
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
					return primary, s
				}
			}
		}
		// If the sender is a configured non-pool fixed lane, return to its lane
		// address so the next session of that lane receives it.
		if cfg != nil {
			if agentCfg := findDispatchAgentConfig(cfg, from); agentCfg != nil && !agentCfg.SupportsInstanceExpansion() {
				return agentCfg.QualifiedName(), sessionpkg.Info{}
			}
		}
	}

	// Fallback: session.park_alert_to (same road as sendNudgeDeadLetter).
	if cfg != nil {
		if alertTo := strings.TrimSpace(cfg.Session.ParkAlertTo); alertTo != "" {
			if s, ok := findDispatchSession(sessions, alertTo); ok && dispatchSessionIsLive(s) {
				if a := sessionpkg.MailboxAddressFromInfo(s); a != "" {
					return a, s
				}
				return alertTo, s
			}
			return alertTo, sessionpkg.Info{}
		}
	}
	return "", sessionpkg.Info{}
}
