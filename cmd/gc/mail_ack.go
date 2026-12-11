package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/mail"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

const (
	// Metadata keys stored on message beads when [dispatch] confirm = "on".
	// None of these keys are written when the switch is absent/off.
	mailNotifyMetadataKey         = "mail.notify"
	mailReaderSessionMetadataKey  = "mail.reader_session"
	mailReaderTicketMetadataKey   = "mail.reader_ticket"
	mailSenderSessionMetadataKey  = "mail.sender_session"
	mailSenderTicketMetadataKey   = "mail.sender_ticket"
	mailSentAtMetadataKey         = "mail.sent_at"
	mailAttemptsMetadataKey       = "mail.attempts"
	mailAckAtMetadataKey          = "mail.ack_at"
	mailAckSessionMetadataKey     = "mail.ack_session"
	mailAckIncarnationMetadataKey = "mail.ack_incarnation"
	mailAckKindMetadataKey        = "mail.ack_kind"
	mailReturnedAtMetadataKey     = "mail.returned_at"
	mailReturnedReasonMetadataKey = "mail.returned_reason"
	mailReturnedToMetadataKey     = "mail.returned_to"
	mailIsReturnMetadataKey       = "mail.is_return"
	mailRecoveryKeyMetadataKey    = "mail.recovery_key"

	// Acknowledgement kinds. "read" is final; shown kinds ("injected",
	// "rendered_transcript") belong to one incarnation of the reader session.
	mailAckKindRead               = "read"
	mailAckKindInjected           = "injected"
	mailAckKindRenderedTranscript = "rendered_transcript"

	// Event types emitted under [dispatch] confirm = "on".
	mailAckedEventType    = events.MailAcked
	mailReturnedEventType = events.MailReturned

	// Exit code returned by `gc mail send --notify` and `gc mail reply --notify`
	// when [dispatch] confirm = "on" and the message was stored but no turn
	// could be asked for.
	mailNotifyFailedExitCode = 4

	// Environment variable passed by `gc hook run` to a wrapped
	// `gc mail check --inject` child so the child reports previewed message IDs
	// back to the runner. The runner commits acknowledgements only after
	// flushing the child's stdout on a clean exit, and commits none on timeout.
	hookMailAckFileEnv = "GC_HOOK_MAIL_ACK_FILE"
)

// mailAttempt records one delivery or acknowledgement attempt on a message
// bead's mail.attempts JSON array. Keeping prior attempts across incarnations
// preserves full delivery history when a reader hands off or restarts.
type mailAttempt struct {
	Session     string `json:"session,omitempty"`
	Incarnation string `json:"incarnation,omitempty"`
	At          string `json:"at"`
	How         string `json:"how"`
	Kind        string `json:"kind,omitempty"`
}

func parseMailAttempts(raw string) []mailAttempt {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []mailAttempt
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func encodeMailAttempts(attempts []mailAttempt) string {
	if len(attempts) == 0 {
		return ""
	}
	b, err := json.Marshal(attempts)
	if err != nil {
		return ""
	}
	return string(b)
}

func mailHasAttemptForIncarnation(meta map[string]string, sessionID, incarnation, how string) bool {
	for _, a := range parseMailAttempts(meta[mailAttemptsMetadataKey]) {
		if a.How != how {
			continue
		}
		if a.Session == sessionID && a.Incarnation == incarnation {
			return true
		}
	}
	return false
}

func mailHasPasteClaimForIncarnation(meta map[string]string, sessionID, incarnation string) bool {
	for _, a := range parseMailAttempts(meta[mailAttemptsMetadataKey]) {
		if a.How != "paste" && a.How != "paste_claiming" {
			continue
		}
		if a.Session == sessionID && a.Incarnation == incarnation {
			return true
		}
	}
	return false
}

func mailIsAckedRead(b beads.Bead) bool {
	if strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]) == mailAckKindRead {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(b.Metadata["mail.read"]), "true") {
		return true
	}
	return slices.Contains(b.Labels, "read") && !strings.EqualFold(strings.TrimSpace(b.Metadata["mail.read"]), "false")
}

// mailIsCurrentlyAcked reports whether m is acknowledged with respect to the
// current state of its reader session. A "read" acknowledgement is final; a
// shown acknowledgement ("injected", "rendered_transcript") holds only while
// the exact acknowledged session and incarnation remain live.
func mailIsCurrentlyAcked(b beads.Bead, reader sessionpkg.Info, readerFound bool) bool {
	if mailIsAckedRead(b) {
		return true
	}
	if strings.TrimSpace(b.Metadata[mailAckAtMetadataKey]) == "" {
		return false
	}
	if !readerFound || !dispatchSessionIsLive(reader) {
		return false
	}
	ackSess := strings.TrimSpace(b.Metadata[mailAckSessionMetadataKey])
	ackInc := strings.TrimSpace(b.Metadata[mailAckIncarnationMetadataKey])
	return ackSess == reader.ID && ackInc == strings.TrimSpace(reader.ContinuationEpoch)
}

func mailIsAckedForSessionIncarnation(meta map[string]string, sessionID, incarnation string) bool {
	if strings.TrimSpace(meta[mailAckKindMetadataKey]) == mailAckKindRead || strings.EqualFold(strings.TrimSpace(meta["mail.read"]), "true") {
		return true
	}
	if strings.TrimSpace(meta[mailAckAtMetadataKey]) == "" {
		return false
	}
	return strings.TrimSpace(meta[mailAckSessionMetadataKey]) == sessionID &&
		strings.TrimSpace(meta[mailAckIncarnationMetadataKey]) == incarnation
}

// findDispatchMailReaderSession resolves the reader session for a message bead.
// When the message names a concrete session (mail.reader_session or
// mail.to_session_id), that exact session is resolved across open and closed
// sessions so ended-session recovery works. When no concrete session is
// stamped (e.g. mail addressed to a lane name with no session running at send
// time), only a live session matching the lane address is returned — never an
// older closed session that previously held the same lane alias.
func findDispatchMailReaderSession(sessions []sessionpkg.Info, b beads.Bead) (sessionpkg.Info, bool) {
	if rs := strings.TrimSpace(b.Metadata[mailReaderSessionMetadataKey]); rs != "" {
		return findDispatchSession(sessions, rs)
	}
	if toSess := strings.TrimSpace(b.Metadata[mail.ToSessionIDMetadataKey]); toSess != "" {
		return findDispatchSession(sessions, toSess)
	}
	target := normalizeNamedSessionTarget(b.Assignee)
	if target == "" || target == "human" {
		return sessionpkg.Info{}, false
	}
	// Exact session ID match (if b.Assignee itself is a session ID).
	for _, s := range sessions {
		if normalizeNamedSessionTarget(s.ID) == target {
			return s, true
		}
	}
	// Pass 1: live session whose current alias/name/template matches.
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) {
			continue
		}
		if sessionMatchesCurrentMailAddress(s, target) {
			return s, true
		}
	}
	// Pass 2: live session matching via historical alias.
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) {
			continue
		}
		for _, addr := range sessionpkg.MailboxAddressesFromInfo(s) {
			if normalizeNamedSessionTarget(addr) == target {
				return s, true
			}
		}
	}
	return sessionpkg.Info{}, false
}

func sessionMatchesCurrentMailAddress(s sessionpkg.Info, normalizedTarget string) bool {
	if normalizedTarget == "" {
		return false
	}
	for _, cand := range []string{s.ID, s.Alias, s.SessionName, s.Template, s.ConfiguredNamedIdentity} {
		if normalizeNamedSessionTarget(cand) == normalizedTarget {
			return true
		}
	}
	return false
}

func mailSentTime(b beads.Bead) time.Time {
	if ts, ok := parseRFC3339Metadata(b.Metadata[mailSentAtMetadataKey]); ok {
		return ts
	}
	if !b.CreatedAt.IsZero() {
		return b.CreatedAt.UTC()
	}
	return b.UpdatedAt.UTC()
}

func mailConfirmEnabledForConfig(cfg *config.City) bool {
	return cfg != nil && cfg.Dispatch.ConfirmEnabled()
}

// mailReminderText formats the reminder text for mailReminderItem in
// cmd_nudge.go. When [dispatch] confirm = "on" and a message ID is present,
// it names the mail ID and the read command so the reader can read it directly;
// otherwise it preserves the exact base text.
func mailReminderText(cfg *config.City, sender, messageID string) string {
	if mailConfirmEnabledForConfig(cfg) && strings.TrimSpace(messageID) != "" {
		return fmt.Sprintf("You have mail %s from %s: gc mail read %s", messageID, sender, messageID)
	}
	return fmt.Sprintf("You have mail from %s", sender)
}

// isSessionRecipientOfMailWithToSessionID enforces stable session-ID addressing
// when a message carries mail.to_session_id: only the addressed session ID is a
// recipient, even if another live session later reuses the same lane alias.
func isSessionRecipientOfMailWithToSessionID(sessStore beads.Store, callerSessionID, mailTo, toSessionID string) (sessionpkg.Info, bool) {
	if sessStore == nil {
		return sessionpkg.Info{}, false
	}
	callerSessionID = strings.TrimSpace(callerSessionID)
	toSessionID = strings.TrimSpace(toSessionID)
	mailTo = normalizeNamedSessionTarget(mailTo)
	if callerSessionID == "" {
		return sessionpkg.Info{}, false
	}
	if toSessionID != "" {
		if callerSessionID != toSessionID {
			return sessionpkg.Info{}, false
		}
		info, err := sessionFrontDoor(sessStore).Get(callerSessionID)
		if err != nil {
			return sessionpkg.Info{}, false
		}
		return info, true
	}
	if mailTo == "" {
		return sessionpkg.Info{}, false
	}
	b, err := sessStore.Get(callerSessionID)
	if err != nil {
		return sessionpkg.Info{}, false
	}
	info, err := sessionFrontDoor(sessStore).Get(callerSessionID)
	if err != nil {
		return sessionpkg.Info{}, false
	}
	for _, addr := range sessionpkg.MailboxAddresses(b) {
		if normalizeNamedSessionTarget(addr) == mailTo {
			return info, true
		}
	}
	return sessionpkg.Info{}, false
}

// resolveCallerSessionForMail resolves the currently invoking session strictly
// bound to cityPath through resolveBoundDispatchScope. An ambient session from
// another city or an unknown GC_SESSION_ID is treated as a non-session caller
// with no alias fallback.
func resolveCallerSessionForMail(cityPath string, cfg *config.City, sessStore beads.Store) (sessionpkg.Info, bool) {
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath: cityPath,
		Cfg:            cfg,
		SessionStore:   sessStore,
		ResolveCaller:  true,
	})
	if err != nil || !binding.HasCallerSession {
		return sessionpkg.Info{}, false
	}
	return binding.CallerSession, true
}

const mailCASMaxAttempts = 4

// updateMailMetadataCAS applies mutate(bead) -> batch atomically via
// ConditionalWriter.UpdateIfMatch when supported by mailStore and allowed by
// the conditional-write policy, retrying on revision conflicts. Under
// conditional-write require mode, incapable stores fail closed.
func updateMailMetadataCAS(mailStore beads.Store, msgID string, mutate func(beads.Bead) (map[string]string, bool, error)) (bool, error) {
	if mailStore == nil || strings.TrimSpace(msgID) == "" {
		return false, nil
	}
	cw, diag, resolveErr := beads.ResolveConditionalWriter(mailStore)
	if resolveErr != nil {
		return false, resolveErr
	}
	allowUnsupportedFallback := false
	if cw == nil && diag == nil {
		if fallbackCW, ok := beads.ConditionalWriterFor(mailStore); ok {
			cw = fallbackCW
			allowUnsupportedFallback = true
		}
	}
	for attempt := 0; attempt < mailCASMaxAttempts; attempt++ {
		b, err := mailStore.Get(msgID)
		if err != nil {
			return false, err
		}
		batch, proceed, err := mutate(b)
		if err != nil {
			return false, err
		}
		if !proceed || len(batch) == 0 {
			return false, nil
		}
		if cw != nil {
			err = cw.UpdateIfMatch(msgID, b.Revision, beads.UpdateOpts{Metadata: batch})
			if err == nil {
				return true, nil
			}
			var pre *beads.PreconditionFailedError
			if errors.As(err, &pre) {
				continue
			}
			if errors.Is(err, beads.ErrConditionalWriteUnsupported) && allowUnsupportedFallback {
				if err := mailStore.SetMetadataBatch(msgID, batch); err != nil {
					return false, err
				}
				return true, nil
			}
			return false, err
		}
		if err := mailStore.SetMetadataBatch(msgID, batch); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("updating mail %s metadata: concurrent modification conflict", msgID)
}

func appendMailAttemptCAS(mailStore beads.Store, msgID string, item mailAttempt) error {
	_, err := updateMailMetadataCAS(mailStore, msgID, func(b beads.Bead) (map[string]string, bool, error) {
		attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
		attempts = append(attempts, item)
		encoded := encodeMailAttempts(attempts)
		if encoded == "" {
			return nil, false, nil
		}
		return map[string]string{mailAttemptsMetadataKey: encoded}, true, nil
	})
	return err
}

// recordMailAck records an acknowledgement on a message bead and emits one
// mail.acked event. "read" is final and never downgraded. Repeating an identical
// shown acknowledgement for the same (session, incarnation, kind) is a no-op so
// no duplicate event is emitted. Uses conditional writes (CAS) when supported
// so concurrent shown acks cannot overwrite a final "read" ack or drop attempts.
func recordMailAck(mailStore beads.Store, rec events.Recorder, msgID, sessionID, incarnation, kind string, now time.Time) error {
	if mailStore == nil || strings.TrimSpace(msgID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	incarnation = strings.TrimSpace(incarnation)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Format(time.RFC3339)

	wrote, err := updateMailMetadataCAS(mailStore, msgID, func(b beads.Bead) (map[string]string, bool, error) {
		if strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]) == mailAckKindRead {
			return nil, false, nil
		}
		if kind != mailAckKindRead && mailIsAckedRead(b) {
			return nil, false, nil
		}
		if kind != mailAckKindRead &&
			strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]) == kind &&
			strings.TrimSpace(b.Metadata[mailAckSessionMetadataKey]) == sessionID &&
			strings.TrimSpace(b.Metadata[mailAckIncarnationMetadataKey]) == incarnation &&
			strings.TrimSpace(b.Metadata[mailAckAtMetadataKey]) != "" {
			return nil, false, nil
		}
		attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
		attempts = append(attempts, mailAttempt{
			Session:     sessionID,
			Incarnation: incarnation,
			At:          ts,
			How:         "ack",
			Kind:        kind,
		})
		batch := map[string]string{
			mailAckAtMetadataKey:          ts,
			mailAckSessionMetadataKey:     sessionID,
			mailAckIncarnationMetadataKey: incarnation,
			mailAckKindMetadataKey:        kind,
		}
		if encoded := encodeMailAttempts(attempts); encoded != "" {
			batch[mailAttemptsMetadataKey] = encoded
		}
		return batch, true, nil
	})
	if err != nil {
		return err
	}
	if wrote && rec != nil {
		rec.Record(events.Event{
			Type:    mailAckedEventType,
			Actor:   sessionID,
			Subject: msgID,
			Message: fmt.Sprintf("%s:%s", kind, incarnation),
		})
	}
	return nil
}

// orderMailForInject is the single shared prompt-block ordering function for
// mail check --inject and SessionStart prime. When [dispatch] confirm is off it
// delegates directly to sortMailByPriority, preserving base order identically.
// When confirm is on, unacknowledged notify mail is placed first (oldest first
// by CreatedAt, tie-broken by ID), followed by remaining unread mail in
// sortMailByPriority order.
func orderMailForInject(messages []mail.Message, metaByID map[string]map[string]string, sessionID, incarnation string, confirmOn bool) []mail.Message {
	if !confirmOn || len(messages) == 0 {
		return sortMailByPriority(messages)
	}
	var unackedNotify []mail.Message
	var rest []mail.Message
	for _, m := range messages {
		meta := metaByID[m.ID]
		if strings.TrimSpace(meta[mailNotifyMetadataKey]) == "true" &&
			!mailIsAckedForSessionIncarnation(meta, sessionID, incarnation) {
			unackedNotify = append(unackedNotify, m)
			continue
		}
		rest = append(rest, m)
	}
	sort.SliceStable(unackedNotify, func(i, j int) bool {
		if !unackedNotify[i].CreatedAt.Equal(unackedNotify[j].CreatedAt) {
			return unackedNotify[i].CreatedAt.Before(unackedNotify[j].CreatedAt)
		}
		return unackedNotify[i].ID < unackedNotify[j].ID
	})
	orderedRest := sortMailByPriority(rest)
	out := make([]mail.Message, 0, len(messages))
	out = append(out, unackedNotify...)
	out = append(out, orderedRest...)
	return out
}

// formatInjectOutputOrdered formats an already-ordered message slice into the
// canonical <system-reminder> prompt block, byte-identical to formatInjectOutput.
func formatInjectOutputOrdered(messages []mail.Message) string {
	var sb strings.Builder
	sb.WriteString("<system-reminder>\n")
	fmt.Fprintf(&sb, "You have %d unread message(s).\n\n", len(messages))
	limit := len(messages)
	if limit > mailInjectMaxMessages {
		limit = mailInjectMaxMessages
		fmt.Fprintf(&sb, "Showing the first %d message(s) here; run 'gc mail inbox' for the full list.\n\n", limit)
	}
	for _, m := range messages[:limit] {
		from := extmsg.SanitizeForSystemReminder(m.From)
		rawSubject, subjectTruncated := mailInjectSubjectPreview(m.Subject)
		subject := extmsg.SanitizeForSystemReminder(rawSubject)
		rawBody, bodyTruncated := mailInjectBodyPreview(m.Body)
		body := extmsg.SanitizeForSystemReminder(rawBody)
		if body == "" {
			body, bodyTruncated = subject, subjectTruncated
		}
		if subject != "" && subject != body {
			fmt.Fprintf(&sb, "- %s from %s [%s", m.ID, from, subject)
			if subjectTruncated {
				sb.WriteString(" ... [subject truncated]")
			}
			fmt.Fprintf(&sb, "]: %s", body)
		} else {
			fmt.Fprintf(&sb, "- %s from %s: %s", m.ID, from, body)
		}
		if bodyTruncated {
			sb.WriteString(" ... [preview truncated]")
		}
		sb.WriteByte('\n')
	}
	sb.WriteString("\nRun 'gc mail read <id>' for full details, or 'gc mail inbox' to see all.\n")
	sb.WriteString("</system-reminder>\n")
	return sb.String()
}

// prepareMailCheckInjectWithConfirm orders messages for `gc mail check --inject`
// and renders the <system-reminder> block. When [dispatch] confirm is off it
// returns the exact base formatInjectOutput result and preview slice.
func prepareMailCheckInjectWithConfirm(messages []mail.Message) (string, []mail.Message) {
	cityPath, cfg := ambientMailTargetConfig()
	if !mailConfirmEnabledForConfig(cfg) || isStorelessMailProvider() {
		sorted := sortMailByPriority(messages)
		if len(sorted) > mailInjectMaxMessages {
			sorted = sorted[:mailInjectMaxMessages]
		}
		return formatInjectOutput(messages), sorted
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		sorted := sortMailByPriority(messages)
		if len(sorted) > mailInjectMaxMessages {
			sorted = sorted[:mailInjectMaxMessages]
		}
		return formatInjectOutput(messages), sorted
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store

	var callerID, callerInc string
	if caller, ok := resolveCallerSessionForMail(cityPath, cfg, sessStore); ok {
		callerID = caller.ID
		callerInc = strings.TrimSpace(caller.ContinuationEpoch)
	}
	metaByID := make(map[string]map[string]string, len(messages))
	if mailStore != nil {
		for _, m := range messages {
			if b, err := mailStore.Get(m.ID); err == nil {
				metaByID[m.ID] = b.Metadata
			}
		}
	}
	ordered := orderMailForInject(messages, metaByID, callerID, callerInc, true)
	previewed := ordered
	if len(previewed) > mailInjectMaxMessages {
		previewed = previewed[:mailInjectMaxMessages]
	}
	return formatInjectOutputOrdered(ordered), previewed
}

// preparePrimeMailInjectWithConfirm orders unread mail for SessionStart prime
// using the same shared orderMailForInject function as `gc mail check --inject`
// and returns a post-delivery hook that records "rendered_transcript" acks once
// the prompt block has been emitted to stdout. When [dispatch] confirm is off
// it returns formatInjectOutput(messages) and a nil callback.
func preparePrimeMailInjectWithConfirm(messages []mail.Message) (string, func()) {
	cityPath, cfg, loaded := lookupAmbientDispatchLoadedConfig()
	if !loaded {
		cityPath, cfg = ambientMailTargetConfig()
	}
	if !mailConfirmEnabledForConfig(cfg) || isStorelessMailProvider() {
		return formatInjectOutput(messages), nil
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return formatInjectOutput(messages), nil
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store

	caller, hasCaller := resolveCallerSessionForMail(cityPath, cfg, sessStore)
	callerID := ""
	callerInc := ""
	if hasCaller {
		callerID = caller.ID
		callerInc = strings.TrimSpace(caller.ContinuationEpoch)
	}
	metaByID := make(map[string]map[string]string, len(messages))
	if mailStore != nil {
		for _, m := range messages {
			if b, err := mailStore.Get(m.ID); err == nil {
				metaByID[m.ID] = b.Metadata
			}
		}
	}
	ordered := orderMailForInject(messages, metaByID, callerID, callerInc, true)
	previewed := ordered
	if len(previewed) > mailInjectMaxMessages {
		previewed = previewed[:mailInjectMaxMessages]
	}
	var ackIDs []string
	if hasCaller {
		for _, m := range previewed {
			toSessID := strings.TrimSpace(m.ToSessionID)
			if toSessID == "" && metaByID[m.ID] != nil {
				toSessID = strings.TrimSpace(metaByID[m.ID][mail.ToSessionIDMetadataKey])
			}
			if _, isRecip := isSessionRecipientOfMailWithToSessionID(sessStore, callerID, m.To, toSessID); isRecip {
				ackIDs = append(ackIDs, m.ID)
			}
		}
	}
	var afterDelivery func()
	if hasCaller && len(ackIDs) > 0 {
		pinnedCityPath := cityPath
		pinnedSessionID := callerID
		pinnedInc := callerInc
		pinnedIDs := append([]string(nil), ackIDs...)
		afterDelivery = func() {
			reloadCfg, err := loadCityConfigWithoutBuiltinPackRefresh(pinnedCityPath, io.Discard)
			if err != nil || !mailConfirmEnabledForConfig(reloadCfg) {
				return
			}
			store, err := openStoreAtForCity(pinnedCityPath, pinnedCityPath)
			if err != nil {
				return
			}
			defer closeBeadStoreHandle(store) //nolint:errcheck // best-effort cleanup
			sStore := cliSessionStore(store, reloadCfg, pinnedCityPath)
			mStore := cliMailStore(store, reloadCfg, pinnedCityPath).Store
			if mStore == nil {
				return
			}
			if info, err := sessionFrontDoor(sStore).Get(pinnedSessionID); err == nil {
				curInc := strings.TrimSpace(info.ContinuationEpoch)
				if pinnedInc != "" && curInc != "" && curInc != pinnedInc {
					return
				}
			}
			rec := cliFactoryEventsRecorder(pinnedCityPath, reloadCfg)
			now := time.Now().UTC()
			for _, id := range pinnedIDs {
				_ = recordMailAck(mStore, rec, id, pinnedSessionID, pinnedInc, mailAckKindRenderedTranscript, now)
			}
		}
	}
	return formatInjectOutputOrdered(ordered), afterDelivery
}

type hookMailAckManifest struct {
	CityPath    string   `json:"city_path"`
	SessionID   string   `json:"session_id"`
	Incarnation string   `json:"incarnation"`
	MessageIDs  []string `json:"message_ids"`
}

type hookRunMailAckPlan struct {
	path string
}

func hookArgsRunMailCheckInject(args []string) bool {
	hasMail := false
	hasCheck := false
	hasInject := false
	for _, a := range args {
		switch a {
		case "mail":
			hasMail = true
		case "check":
			hasCheck = true
		case "--inject":
			hasInject = true
		}
	}
	return hasMail && hasCheck && hasInject
}

// prepareHookRunMailAck sets up the temp manifest path used by a wrapped
// `gc mail check --inject` command to report which messages it previewed.
// Returns nil when the wrapped command is not `mail check --inject` or when
// [dispatch] confirm is off.
func prepareHookRunMailAck(args []string, cmd *exec.Cmd) *hookRunMailAckPlan {
	if cmd == nil || !hookArgsRunMailCheckInject(args) {
		return nil
	}
	_, cfg := ambientMailTargetConfig()
	if !mailConfirmEnabledForConfig(cfg) {
		return nil
	}
	f, err := os.CreateTemp("", "gc-hook-mail-ack-*.json")
	if err != nil {
		return nil
	}
	path := f.Name()
	_ = f.Close()
	cmd.Env = append(cmd.Env, hookMailAckFileEnv+"="+path)
	return &hookRunMailAckPlan{path: path}
}

func (p *hookRunMailAckPlan) Cleanup() {
	if p == nil || p.path == "" {
		return
	}
	_ = os.Remove(p.path)
}

// Commit records "injected" acknowledgements for the previewed messages listed
// by the child `gc mail check --inject` process. Called only by `gc hook run`
// after the child's stdout has been written to the provider on a clean exit.
func (p *hookRunMailAckPlan) Commit() {
	if p == nil || p.path == "" {
		return
	}
	raw, err := os.ReadFile(p.path)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return
	}
	var manifest hookMailAckManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return
	}
	if manifest.CityPath == "" || manifest.SessionID == "" || len(manifest.MessageIDs) == 0 {
		return
	}
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(manifest.CityPath, io.Discard)
	if err != nil || !mailConfirmEnabledForConfig(cfg) {
		return
	}
	cityStore, err := openStoreAtForCity(manifest.CityPath, manifest.CityPath)
	if err != nil {
		return
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, manifest.CityPath)
	mailStore := cliMailStore(cityStore, cfg, manifest.CityPath).Store
	if mailStore == nil {
		return
	}
	rec := cliFactoryEventsRecorder(manifest.CityPath, cfg)
	now := time.Now().UTC()
	for _, id := range manifest.MessageIDs {
		b, err := mailStore.Get(id)
		if err != nil {
			continue
		}
		info, ok := isSessionRecipientOfMailWithToSessionID(sessStore, manifest.SessionID, b.Assignee, b.Metadata[mail.ToSessionIDMetadataKey])
		if !ok {
			continue
		}
		inc := strings.TrimSpace(manifest.Incarnation)
		curInc := strings.TrimSpace(info.ContinuationEpoch)
		if inc != "" && curInc != "" && inc != curInc {
			// The session handed off to a new incarnation between preview and
			// commit; do not credit the new incarnation for the older preview.
			continue
		}
		if inc == "" {
			inc = curInc
		}
		_ = recordMailAck(mailStore, rec, id, info.ID, inc, mailAckKindInjected, now)
	}
}

// recordHookMailAckCandidates writes the previewed message IDs to the manifest
// path supplied by `gc hook run` via GC_HOOK_MAIL_ACK_FILE. It writes nothing
// to the bead store or event log; only the runner commits acks once output is
// handed to the provider.
func recordHookMailAckCandidates(previewed []mail.Message) {
	ackFile := strings.TrimSpace(os.Getenv(hookMailAckFileEnv))
	if ackFile == "" || len(previewed) == 0 || isStorelessMailProvider() {
		return
	}
	cityPath, cfg := ambientMailTargetConfig()
	if !mailConfirmEnabledForConfig(cfg) {
		return
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	caller, ok := resolveCallerSessionForMail(cityPath, cfg, sessStore)
	if !ok {
		return
	}
	var ids []string
	for _, m := range previewed {
		if _, isRecip := isSessionRecipientOfMailWithToSessionID(sessStore, caller.ID, m.To, m.ToSessionID); isRecip {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	manifest := hookMailAckManifest{
		CityPath:    cityPath,
		SessionID:   caller.ID,
		Incarnation: strings.TrimSpace(caller.ContinuationEpoch),
		MessageIDs:  ids,
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return
	}
	_ = os.WriteFile(ackFile, data, 0o600)
}

// tryMailReadWithConfirm enforces rule 1 on `gc mail read` when [dispatch]
// confirm = "on": a session that is not a recipient is served via mp.Get (the
// same read-only peek path `gc mail peek` uses) without marking read or writing
// any acknowledgement. A recipient marks read and records a final "read" ack.
// When confirm is off, returns (0, false) so the base path runs untouched.
func tryMailReadWithConfirm(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) (int, bool) {
	if len(args) < 1 || isStorelessMailProvider() {
		return 0, false
	}
	cityPath, cfg := ambientMailTargetConfig()
	if !mailConfirmEnabledForConfig(cfg) {
		return 0, false
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return 0, false
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store

	id := args[0]
	msg, err := mp.Get(id)
	if err != nil {
		// Fail closed on read lookup error: never fall through to mutating mp.Read
		// when recipient verification could not inspect the message.
		if jsonOut {
			writeJSONError(stdout, stderr, "mail_read_failed", err.Error(), 1)
		} else {
			fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck
		}
		return 1, true
	}

	toSessID := strings.TrimSpace(msg.ToSessionID)
	if toSessID == "" && mailStore != nil {
		if b, getErr := mailStore.Get(id); getErr == nil {
			toSessID = strings.TrimSpace(b.Metadata[mail.ToSessionIDMetadataKey])
		}
	}

	caller, isSess := resolveCallerSessionForMail(cityPath, cfg, sessStore)
	isRecipient := false
	if isSess {
		_, isRecipient = isSessionRecipientOfMailWithToSessionID(sessStore, caller.ID, msg.To, toSessID)
	} else {
		// Non-session caller (human operator): recipient only if mail is addressed to "human"
		// and not pinned to a concrete session ID.
		isRecipient = toSessID == "" && normalizeNamedSessionTarget(msg.To) == "human"
	}

	if !isRecipient {
		// Serve through the peek path (mp.Get already fetched msg): mark nothing read,
		// record no mail.read event, write no acknowledgement.
		if jsonOut {
			if err := writeCLIJSONLine(stdout, mailMessageJSONResult{
				SchemaVersion: "1",
				Message:       msg,
			}); err != nil {
				fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck
				return 1, true
			}
		} else {
			printMessage(msg, stdout)
		}
		return 0, true
	}

	code := doMailReadWithJSON(mp, rec, args, jsonOut, stdout, stderr)
	if code == 0 && mailStore != nil {
		ackActor := "human"
		ackInc := ""
		if isSess {
			ackActor = caller.ID
			ackInc = strings.TrimSpace(caller.ContinuationEpoch)
		}
		if err := recordMailAck(mailStore, rec, id, ackActor, ackInc, mailAckKindRead, time.Now().UTC()); err != nil {
			fmt.Fprintf(stderr, "gc mail read: confirmation ack write failed for %s: %v\n", id, err) //nolint:errcheck
			return 1, true
		}
	}
	return code, true
}

// mailSendConfirmState carries dispatch-confirmation metadata and redirect info
// across the store + notify steps of `gc mail send` and `gc mail reply`.
type mailSendConfirmState struct {
	enabled           bool
	mailStore         beads.Store
	notify            bool
	recipientIsPerson bool
	readerSessionID   string
	readerIncarnation string
	readerTicket      string
	senderSessionID   string
	senderTicket      string
	overrideTo        string
	redirectNotice    string
	now               time.Time
}

func (s *mailSendConfirmState) applyRecipientOverride(args []string, validRecipients map[string]bool) {
	if s == nil || s.overrideTo == "" || len(args) == 0 {
		return
	}
	args[0] = s.overrideTo
	if validRecipients != nil {
		validRecipients[s.overrideTo] = true
	}
}

func finalizeMailConfirmJSONExit(writeCode, notifyExit int) int {
	if writeCode != 0 {
		return writeCode
	}
	return notifyExit
}

func mailSessionEnded(info sessionpkg.Info) bool {
	if info.Closed {
		return true
	}
	switch info.State {
	case sessionpkg.StateClosed, sessionpkg.StateArchived:
		return true
	default:
		return false
	}
}

func formatEndedTimestamp(info sessionpkg.Info) string {
	if !info.LastActive.IsZero() {
		return info.LastActive.UTC().Format(time.RFC3339)
	}
	if !info.CreatedAt.IsZero() {
		return info.CreatedAt.UTC().Format(time.RFC3339)
	}
	return "earlier"
}

// lookupTicketBeadWithErr finds ticketID across the city store and any
// non-suspended rig stores (or preloaded rigStores). Uses resolveOwningStoreDir
// when rigStores is nil and falls back to scanning collectDispatchWorkStores
// for in-memory tests.
func lookupTicketBeadWithErr(cfg *config.City, cityPath string, cityStore beads.Store, rigStores map[string]beads.Store, ticketID string) (beads.Bead, bool, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return beads.Bead{}, false, nil
	}
	var (
		matched  beads.Bead
		found    bool
		firstErr error
	)
	for _, ws := range collectDispatchWorkStores(cityStore, rigStores) {
		b, err := ws.Get(ticketID)
		if err == nil {
			if found {
				return beads.Bead{}, false, fmt.Errorf("ticket %s matched multiple stores", ticketID)
			}
			matched = b
			found = true
			continue
		}
		if !errors.Is(err, beads.ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if found {
		return matched, true, nil
	}
	if firstErr != nil {
		return beads.Bead{}, false, firstErr
	}
	if cfg != nil && cityPath != "" && len(rigStores) == 0 {
		resolveRigPaths(cityPath, cfg.Rigs)
		var opened []beads.Store
		defer func() {
			for _, s := range opened {
				_ = closeBeadStoreHandle(s)
			}
		}()
		ownerStore, _, err := resolveOwningStoreDir(ticketID, cfg, cityPath, func(path string) (beads.Store, error) {
			s, err := openStoreAtForCityWithConfig(path, cityPath, cfg)
			if err == nil {
				opened = append(opened, s)
			}
			return s, err
		})
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				return beads.Bead{}, false, nil
			}
			return beads.Bead{}, false, err
		}
		if ownerStore != nil {
			b, err := ownerStore.Get(ticketID)
			if err == nil {
				return b, true, nil
			}
			if !errors.Is(err, beads.ErrNotFound) {
				return beads.Bead{}, false, err
			}
		}
	}
	return beads.Bead{}, false, nil
}

func ticketOwnerMatchesSession(ticketBead beads.Bead, s sessionpkg.Info) bool {
	ticketSession := strings.TrimSpace(ticketBead.Metadata[beadmeta.SessionIDMetadataKey])
	if ticketSession != "" {
		return ticketSession == s.ID
	}
	assignee := normalizeNamedSessionTarget(ticketBead.Assignee)
	if assignee == "" {
		return true
	}
	if assignee == normalizeNamedSessionTarget(s.ID) {
		return true
	}
	for _, addr := range sessionpkg.MailboxAddressesFromInfo(s) {
		if normalizeNamedSessionTarget(addr) == assignee {
			return true
		}
	}
	return false
}

// findLiveHolderForTicket finds a live session currently holding ticketID in
// progress (excluding excludeSessionID so mail never routes back to its sender).
func findLiveHolderForTicket(
	cfg *config.City,
	cityPath string,
	cityStore, sessStore beads.Store,
	rigStores map[string]beads.Store,
	sessions []sessionpkg.Info,
	ticketID string,
	excludeSessionID string,
) (holder sessionpkg.Info, found bool, ticketClosed bool) {
	h, ok, closed, err := findLiveHolderForTicketWithErr(cfg, cityPath, cityStore, sessStore, rigStores, sessions, ticketID, excludeSessionID)
	if err != nil {
		return sessionpkg.Info{}, false, false
	}
	return h, ok, closed
}

func findLiveHolderForTicketWithErr(
	cfg *config.City,
	cityPath string,
	cityStore, sessStore beads.Store,
	rigStores map[string]beads.Store,
	sessions []sessionpkg.Info,
	ticketID string,
	excludeSessionID string,
) (holder sessionpkg.Info, found bool, ticketClosed bool, err error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" || sessStore == nil {
		return sessionpkg.Info{}, false, false, nil
	}
	ticketBead, ok, err := lookupTicketBeadWithErr(cfg, cityPath, cityStore, rigStores, ticketID)
	if err != nil {
		return sessionpkg.Info{}, false, false, err
	}
	if !ok {
		return sessionpkg.Info{}, false, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(ticketBead.Status), "closed") {
		return sessionpkg.Info{}, false, true, nil
	}
	if !strings.EqualFold(strings.TrimSpace(ticketBead.Status), "in_progress") {
		return sessionpkg.Info{}, false, false, nil
	}
	if ticketBelongsToForeignCity(ticketBead, cityPath, cfg) {
		return sessionpkg.Info{}, false, false, nil
	}
	front := sessionFrontDoor(sessStore)
	if sessions == nil {
		sessions, err = front.List("", "")
		if err != nil {
			return sessionpkg.Info{}, false, false, err
		}
	}
	for _, s := range sessions {
		if sessionBelongsToForeignCity(s, cityPath, cfg) || !dispatchSessionIsLive(s) {
			continue
		}
		if excludeSessionID != "" && s.ID == excludeSessionID {
			continue
		}
		if !ticketOwnerMatchesSession(ticketBead, s) {
			continue
		}
		claimed, claimErr := front.CurrentClaimBeadID(s.ID)
		if claimErr != nil && !errors.Is(claimErr, beads.ErrNotFound) {
			return sessionpkg.Info{}, false, false, claimErr
		}
		if claimErr == nil && strings.TrimSpace(claimed) == ticketID {
			return s, true, false, nil
		}
		// Secondary check: ticket's own assignee/session_id points to this live
		// session and the session row hasn't moved on to a different claim.
		if claimed == "" && (strings.TrimSpace(ticketBead.Metadata[beadmeta.SessionIDMetadataKey]) == s.ID || strings.TrimSpace(ticketBead.Assignee) == s.ID) {
			return s, true, false, nil
		}
	}
	return sessionpkg.Info{}, false, false, nil
}

func resolveSessionCurrentTicket(sessStore beads.Store, sessionID string) string {
	if sessStore == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	id, err := sessionFrontDoor(sessStore).CurrentClaimBeadID(sessionID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

func resolveSessionInfoForMailTarget(sessStore beads.Store, target string) (sessionpkg.Info, bool) {
	if sessStore == nil {
		return sessionpkg.Info{}, false
	}
	target = normalizeNamedSessionTarget(target)
	if target == "" || target == "human" {
		return sessionpkg.Info{}, false
	}
	front := sessionFrontDoor(sessStore)
	if exactID, err := sessionpkg.ResolveSessionIDByExactID(sessStore, target); err == nil {
		if info, err := front.Get(exactID); err == nil {
			return info, true
		}
	}
	all, err := front.List("", "")
	if err != nil {
		return sessionpkg.Info{}, false
	}
	// Pass 1: live session whose current alias/name/template matches target.
	for _, s := range all {
		if mailSessionEnded(s) {
			continue
		}
		if sessionMatchesCurrentMailAddress(s, target) {
			return s, true
		}
	}
	// Pass 2: live session matching via historical alias.
	for _, s := range all {
		if mailSessionEnded(s) {
			continue
		}
		for _, addr := range sessionpkg.MailboxAddressesFromInfo(s) {
			if normalizeNamedSessionTarget(addr) == target {
				return s, true
			}
		}
	}
	return sessionpkg.Info{}, false
}

func writeMailConfirmRefusal(verb, msg string, jsonOut bool, stdout, stderr io.Writer) {
	if jsonOut {
		writeJSONError(stdout, stderr, "mail_not_sent", msg, 1)
		return
	}
	fmt.Fprintf(stderr, "%s: %s\n", verb, msg) //nolint:errcheck // best-effort stderr
}

// prepareMailSendConfirm runs before storing a message in `gc mail send`.
// When [dispatch] confirm is off it returns (nil, 0) immediately.
// When confirm is on it:
//   - detects an ended reader session and either redirects to the live holder
//     of that reader's ticket (never back to the sender) or refuses before storing
//   - captures reader_session, reader_ticket (from the READER's row via
//     CurrentClaimBeadID), sender_session, and sender_ticket for post-store stamping.
func prepareMailSendConfirm(
	cityPath string,
	cfg *config.City,
	cityStore, sessStore beads.Store,
	sender, senderID string,
	to, explicitTicket string,
	all, notify, jsonOut bool,
	stdout, stderr io.Writer,
) (*mailSendConfirmState, int) {
	if all || !mailConfirmEnabledForConfig(cfg) || cityStore == nil || sessStore == nil {
		return nil, 0
	}
	state := &mailSendConfirmState{
		enabled:         true,
		mailStore:       cliMailStore(cityStore, cfg, cityPath).Store,
		notify:          notify,
		senderSessionID: strings.TrimSpace(senderID),
		now:             time.Now().UTC(),
	}
	if state.senderSessionID == "" && sender != "" && sender != "human" {
		if info, ok := resolveSessionInfoForMailTarget(sessStore, sender); ok {
			state.senderSessionID = info.ID
		}
	}
	if state.senderSessionID != "" {
		state.senderTicket = resolveSessionCurrentTicket(sessStore, state.senderSessionID)
	}

	if normalizeNamedSessionTarget(to) == "human" {
		state.recipientIsPerson = true
		return state, 0
	}

	explicitTicket = strings.TrimSpace(explicitTicket)
	readerInfo, found := resolveSessionInfoForMailTarget(sessStore, to)
	if !found {
		// Configured lane with no current live/open session: pending wake.
		if explicitTicket != "" {
			state.readerTicket = explicitTicket
		}
		return state, 0
	}
	if mailSessionEnded(readerInfo) {
		endedAt := formatEndedTimestamp(readerInfo)
		readerTicket := explicitTicket
		if readerTicket == "" {
			readerTicket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
		}
		if readerTicket == "" {
			msg := fmt.Sprintf("not sent: %s ended %s and held no ticket", readerInfo.ID, endedAt)
			writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
			return nil, 1
		}
		holder, hasHolder, closed, lookupErr := findLiveHolderForTicketWithErr(cfg, cityPath, cityStore, sessStore, nil, nil, readerTicket, state.senderSessionID)
		if lookupErr != nil {
			msg := fmt.Sprintf("not sent: could not resolve ticket %s for ended session %s: %v", readerTicket, readerInfo.ID, lookupErr)
			writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
			return nil, 1
		}
		if !hasHolder {
			var msg string
			if closed {
				msg = fmt.Sprintf("not sent: %s ended %s and its ticket %s is closed", readerInfo.ID, endedAt, readerTicket)
			} else {
				msg = fmt.Sprintf("not sent: %s ended %s and no live session holds its ticket %s", readerInfo.ID, endedAt, readerTicket)
			}
			writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
			return nil, 1
		}
		newAddr := sessionpkg.MailboxAddressFromInfo(holder)
		if newAddr == "" {
			newAddr = holder.ID
		}
		state.overrideTo = newAddr
		state.readerSessionID = holder.ID
		state.readerIncarnation = strings.TrimSpace(holder.ContinuationEpoch)
		state.readerTicket = readerTicket
		state.redirectNotice = fmt.Sprintf("sent to %s, which now holds %s (%s ended %s)", holder.ID, readerTicket, readerInfo.ID, endedAt)
		return state, 0
	}

	state.readerSessionID = readerInfo.ID
	state.readerIncarnation = strings.TrimSpace(readerInfo.ContinuationEpoch)
	if explicitTicket != "" {
		state.readerTicket = explicitTicket
	} else {
		state.readerTicket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
	}
	return state, 0
}

// prepareMailReplyConfirm runs before storing a reply in `gc mail reply`.
// Per rule 6, the reply's mail.reader_ticket is the ticket the original's
// sender held when it wrote (from the original's mail.sender_ticket stamp),
// never the replier's own ticket.
func prepareMailReplyConfirm(
	cityPath string,
	cfg *config.City,
	cityStore, sessStore beads.Store,
	original mail.Message,
	sender, senderID string,
	notify, jsonOut bool,
	stdout, stderr io.Writer,
) (*mailSendConfirmState, int) {
	if !mailConfirmEnabledForConfig(cfg) || cityStore == nil || sessStore == nil {
		return nil, 0
	}
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store
	state := &mailSendConfirmState{
		enabled:         true,
		mailStore:       mailStore,
		notify:          notify,
		senderSessionID: strings.TrimSpace(senderID),
		now:             time.Now().UTC(),
	}
	if state.senderSessionID == "" && sender != "" && sender != "human" {
		if info, ok := resolveSessionInfoForMailTarget(sessStore, sender); ok {
			state.senderSessionID = info.ID
		}
	}
	if state.senderSessionID != "" {
		state.senderTicket = resolveSessionCurrentTicket(sessStore, state.senderSessionID)
	}

	// Read the original message bead to extract mail.sender_ticket and
	// mail.sender_session stamped when the original was sent.
	var (
		origSenderSession     string
		origSenderTicket      string
		origWasConfirmStamped bool
	)
	if mailStore != nil && original.ID != "" {
		if origBead, err := mailStore.Get(original.ID); err == nil {
			origSenderSession = strings.TrimSpace(origBead.Metadata[mailSenderSessionMetadataKey])
			origSenderTicket = strings.TrimSpace(origBead.Metadata[mailSenderTicketMetadataKey])
			origWasConfirmStamped = strings.TrimSpace(origBead.Metadata[mailSentAtMetadataKey]) != "" || origSenderSession != ""
		}
	}

	targetKey := origSenderSession
	if targetKey == "" {
		targetKey = strings.TrimSpace(original.FromSessionID)
	}
	if targetKey == "" {
		targetKey = original.From
	}
	if normalizeNamedSessionTarget(targetKey) == "human" {
		state.recipientIsPerson = true
		return state, 0
	}

	if readerInfo, found := resolveSessionInfoForMailTarget(sessStore, targetKey); found {
		if mailSessionEnded(readerInfo) {
			endedAt := formatEndedTimestamp(readerInfo)
			ticket := origSenderTicket
			if ticket == "" && !origWasConfirmStamped {
				ticket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
			}
			if ticket == "" {
				msg := fmt.Sprintf("not sent: %s ended %s and held no ticket", readerInfo.ID, endedAt)
				writeMailConfirmRefusal("gc mail reply", msg, jsonOut, stdout, stderr)
				return nil, 1
			}
			holder, hasHolder, closed, lookupErr := findLiveHolderForTicketWithErr(cfg, cityPath, cityStore, sessStore, nil, nil, ticket, state.senderSessionID)
			if lookupErr != nil {
				msg := fmt.Sprintf("not sent: could not resolve ticket %s for ended session %s: %v", ticket, readerInfo.ID, lookupErr)
				writeMailConfirmRefusal("gc mail reply", msg, jsonOut, stdout, stderr)
				return nil, 1
			}
			if !hasHolder {
				var msg string
				if closed {
					msg = fmt.Sprintf("not sent: %s ended %s and its ticket %s is closed", readerInfo.ID, endedAt, ticket)
				} else {
					msg = fmt.Sprintf("not sent: %s ended %s and no live session holds its ticket %s", readerInfo.ID, endedAt, ticket)
				}
				writeMailConfirmRefusal("gc mail reply", msg, jsonOut, stdout, stderr)
				return nil, 1
			}
			newAddr := sessionpkg.MailboxAddressFromInfo(holder)
			if newAddr == "" {
				newAddr = holder.ID
			}
			state.overrideTo = newAddr
			state.readerSessionID = holder.ID
			state.readerIncarnation = strings.TrimSpace(holder.ContinuationEpoch)
			state.readerTicket = ticket
			state.redirectNotice = fmt.Sprintf("sent to %s, which now holds %s (%s ended %s)", holder.ID, ticket, readerInfo.ID, endedAt)
			return state, 0
		}
		state.readerSessionID = readerInfo.ID
		state.readerIncarnation = strings.TrimSpace(readerInfo.ContinuationEpoch)
		if origSenderTicket != "" {
			state.readerTicket = origSenderTicket
		} else if !origWasConfirmStamped {
			state.readerTicket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
		}
	} else if origSenderTicket != "" {
		state.readerTicket = origSenderTicket
	}
	return state, 0
}

// onStored stamps dispatch-confirmation metadata onto the newly stored message
// bead and prints any ended-session redirect notice on stdout (non-JSON mode).
// If the metadata write fails, the failure is reported on stderr naming the
// stored message ID and returned so callers do not report silent success.
func (s *mailSendConfirmState) onStored(m mail.Message, stdout, stderr io.Writer, jsonOut bool) error {
	if s == nil || !s.enabled || s.mailStore == nil || m.ID == "" {
		return nil
	}
	ts := s.now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	meta := map[string]string{
		mailSentAtMetadataKey: ts.Format(time.RFC3339),
	}
	if s.notify {
		meta[mailNotifyMetadataKey] = "true"
	}
	if s.readerSessionID != "" {
		meta[mailReaderSessionMetadataKey] = s.readerSessionID
	}
	if s.readerTicket != "" {
		meta[mailReaderTicketMetadataKey] = s.readerTicket
	}
	if s.senderSessionID != "" {
		meta[mailSenderSessionMetadataKey] = s.senderSessionID
	}
	if s.senderTicket != "" {
		meta[mailSenderTicketMetadataKey] = s.senderTicket
	}
	if err := s.mailStore.SetMetadataBatch(m.ID, meta); err != nil {
		if stderr != nil {
			fmt.Fprintf(stderr, "confirmation metadata write failed for stored message %s: %v\n", m.ID, err) //nolint:errcheck
		}
		return err
	}
	if !jsonOut && s.redirectNotice != "" {
		fmt.Fprintln(stdout, s.redirectNotice) //nolint:errcheck // best-effort stdout
	}
	return nil
}

// onNotifyResult records a successful notify attempt on the message bead and
// returns mailNotifyFailedExitCode (4) when --notify was requested and no turn
// could be asked for. Person addressees ("human") cannot take a turn, so
// notifying them exits 0 after storing.
func (s *mailSendConfirmState) onNotifyResult(m mail.Message, notified bool) int {
	if s == nil || !s.enabled {
		return 0
	}
	if !s.notify {
		return 0
	}
	if s.recipientIsPerson || normalizeNamedSessionTarget(m.To) == "human" {
		return 0
	}
	if notified && s.mailStore != nil && m.ID != "" {
		_ = appendMailAttemptCAS(s.mailStore, m.ID, mailAttempt{
			Session:     s.readerSessionID,
			Incarnation: s.readerIncarnation,
			At:          time.Now().UTC().Format(time.RFC3339),
			How:         "notify",
		})
		return 0
	}
	if !notified {
		return mailNotifyFailedExitCode
	}
	return 0
}

// recordPeerMailNotifyConfirm persists dispatch-confirmation metadata on a
// peer-relayed message after `gc mail notify --peer` successfully asks for a
// recipient turn under [dispatch] confirm = "on".
func recordPeerMailNotifyConfirm(
	cityPath string,
	cfg *config.City,
	cityStore, sessStore beads.Store,
	m mail.Message,
	result mailWakeResult,
	now time.Time,
) {
	if cfg == nil || !cfg.Dispatch.ConfirmEnabled() || result.outcome != mailWakeAsked || cityStore == nil || strings.TrimSpace(m.ID) == "" {
		return
	}
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store
	if mailStore == nil {
		return
	}
	ts := now.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	var readerID, readerEpoch string
	if sessStore != nil && strings.TrimSpace(m.To) != "" {
		if sessions, err := sessionFrontDoor(sessStore).List("", ""); err == nil {
			if info, found := findDispatchSession(sessions, m.To); found {
				readerID = info.ID
				readerEpoch = strings.TrimSpace(info.ContinuationEpoch)
			}
		}
	}
	_, _ = updateMailMetadataCAS(mailStore, m.ID, func(existing beads.Bead) (map[string]string, bool, error) {
		meta := map[string]string{
			mailNotifyMetadataKey: "true",
		}
		if strings.TrimSpace(existing.Metadata[mailSentAtMetadataKey]) == "" {
			meta[mailSentAtMetadataKey] = ts.Format(time.RFC3339)
		}
		if readerID != "" && strings.TrimSpace(existing.Metadata[mailReaderSessionMetadataKey]) == "" {
			meta[mailReaderSessionMetadataKey] = readerID
		}
		attempts := parseMailAttempts(existing.Metadata[mailAttemptsMetadataKey])
		attempts = append(attempts, mailAttempt{
			Session:     readerID,
			Incarnation: readerEpoch,
			At:          ts.Format(time.RFC3339),
			How:         "notify",
		})
		if encoded := encodeMailAttempts(attempts); encoded != "" {
			meta[mailAttemptsMetadataKey] = encoded
		}
		return meta, true, nil
	})
}

// cmdMailSendByTicket implements `gc mail send --ticket <id> ...`, routing the
// message to the live session currently holding that ticket in progress.
// Requires [dispatch] confirm = "on" and refuses before storing anything when
// the ticket is closed, unheld, or unreadable.
func cmdMailSendByTicket(args []string, notify bool, from, ticketID, subject, message, dedupKey string, jsonOut bool, stdout, stderr io.Writer) int {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		writeMailConfirmRefusal("gc mail send", "not sent: --ticket requires a ticket id", jsonOut, stdout, stderr)
		return 1
	}
	cityPath, err := resolveCity()
	if err != nil {
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck
		return 1
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck
		return 1
	}
	if !mailConfirmEnabledForConfig(cfg) {
		writeMailConfirmRefusal("gc mail send", `not sent: --ticket requires [dispatch] confirm = "on"`, jsonOut, stdout, stderr)
		return 1
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck
		return 1
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	holder, found, closed, lookupErr := findLiveHolderForTicketWithErr(cfg, cityPath, cityStore, sessStore, nil, nil, ticketID, "")
	if lookupErr != nil {
		writeMailConfirmRefusal("gc mail send", fmt.Sprintf("not sent: could not resolve ticket %s: %v", ticketID, lookupErr), jsonOut, stdout, stderr)
		return 1
	}
	if !found {
		var msg string
		if closed {
			msg = fmt.Sprintf("not sent: ticket %s is closed", ticketID)
		} else {
			msg = fmt.Sprintf("not sent: no live session holds ticket %s", ticketID)
		}
		writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
		return 1
	}
	addr := sessionpkg.MailboxAddressFromInfo(holder)
	if addr == "" {
		addr = holder.ID
	}
	return cmdMailSendJSONWithTicket(args, notify, false, from, addr, subject, message, dedupKey, ticketID, jsonOut, stdout, stderr)
}

// doMailSendAllWithConfirm handles `gc mail send --all` under
// [dispatch] confirm = "on", applying per-recipient confirmation metadata,
// ended-reader redirection, and exit-4 notify accounting.
func doMailSendAllWithConfirm(
	cityPath string,
	cfg *config.City,
	cityStore, sessStore beads.Store,
	mp mail.Provider,
	rec events.Recorder,
	validRecipients map[string]bool,
	sender, senderID string,
	args []string,
	nudgeFn nudgeFunc,
	notify, jsonOut bool,
	stdout, stderr io.Writer,
) int {
	if len(args) < 1 {
		fmt.Fprintln(stderr, "gc mail send --all: usage: gc mail send --all <body>") //nolint:errcheck // best-effort stderr
		return 1
	}
	var subject, body string
	if len(args) >= 2 {
		subject = args[0]
		body = args[1]
	} else {
		body = args[0]
	}

	var recipients []string
	for r := range validRecipients {
		if r == sender || r == "human" {
			continue
		}
		recipients = append(recipients, r)
	}
	sort.Strings(recipients)
	if len(recipients) == 0 {
		fmt.Fprintln(stderr, "gc mail send --all: no recipients (all live sessions excluded)") //nolint:errcheck // best-effort stderr
		return 1
	}

	var (
		sent             []mailMessageSummary
		anyNotified      bool
		hadError         bool
		hadNotifyFailure bool
	)
	for _, to := range recipients {
		confirm, preCode := prepareMailSendConfirm(cityPath, cfg, cityStore, sessStore, sender, senderID, to, "", false, notify, false, stdout, stderr)
		if preCode != 0 {
			hadError = true
			continue
		}
		destTo := to
		if confirm != nil && confirm.overrideTo != "" {
			destTo = confirm.overrideTo
		}
		m, err := mp.Send(sender, destTo, subject, body)
		if err != nil {
			fmt.Fprintf(stderr, "gc mail send --all: sending to %s: %v\n", destTo, err) //nolint:errcheck // best-effort stderr
			hadError = true
			continue
		}
		rec.Record(events.Event{
			Type:    events.MailSent,
			Actor:   m.From,
			Subject: m.ID,
			Message: destTo,
			Payload: mailEventPayload(&m),
		})
		sent = append(sent, summarizeMailMessage(m))
		if !jsonOut {
			fmt.Fprintf(stdout, "Sent message %s to %s\n", m.ID, destTo) //nolint:errcheck // best-effort stdout
		}
		if err := confirm.onStored(m, stdout, stderr, jsonOut); err != nil {
			hadError = true
		}
		notice := m
		notice.To = destTo
		notified := notifyStoredMail(notice, nudgeFn, nil, "gc mail send --all", stderr)
		if notified {
			anyNotified = true
		}
		if confirm.onNotifyResult(m, notified) == mailNotifyFailedExitCode {
			hadNotifyFailure = true
		}
	}

	exitCode := 0
	if hadError {
		exitCode = 1
	} else if hadNotifyFailure {
		exitCode = mailNotifyFailedExitCode
	}
	if jsonOut {
		return finalizeMailConfirmJSONExit(writeCLIJSONLineOrExit(stdout, stderr, "gc mail send", mailActionResult{
			SchemaVersion: "1",
			OK:            !hadError,
			Command:       "mail.send",
			Action:        "send",
			Messages:      sent,
			Count:         intRef(len(sent)),
			Notified:      anyNotified,
		}), exitCode)
	}
	return exitCode
}

// sendRedirectedReplyMessage sends a reply to a live ticket holder when the
// original sender's session has ended, preserving the original thread and
// reply-to links on the stored message bead.
func sendRedirectedReplyMessage(mp mail.Provider, rec events.Recorder, original mail.Message, sender, subject, body string, nudgeFn nudgeFunc, list localMailWake, confirm *mailSendConfirmState, routeWarnings string, jsonOut bool, stdout, stderr io.Writer) int {
	if confirm == nil || confirm.overrideTo == "" {
		return -1
	}
	replySub := mail.ReplySubject(subject, original.Subject, body)
	m, err := mp.Send(sender, confirm.overrideTo, replySub, body)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail reply: %v\n", err) //nolint:errcheck
		return 1
	}
	var linkErr error
	if confirm.mailStore != nil && m.ID != "" && (original.ThreadID != "" || original.ID != "") {
		var addLabels, removeLabels []string
		if original.ThreadID != "" && original.ThreadID != m.ThreadID {
			addLabels = append(addLabels, "thread:"+original.ThreadID)
			if m.ThreadID != "" {
				removeLabels = append(removeLabels, "thread:"+m.ThreadID)
			}
		}
		if original.ID != "" {
			addLabels = append(addLabels, "reply-to:"+original.ID)
		}
		if len(addLabels) > 0 || len(removeLabels) > 0 {
			linkErr = confirm.mailStore.Update(m.ID, beads.UpdateOpts{
				Labels:       addLabels,
				RemoveLabels: removeLabels,
			})
			if linkErr != nil {
				fmt.Fprintf(stderr, "gc mail reply: preserving thread links on stored message %s: %v\n", m.ID, linkErr) //nolint:errcheck
			} else {
				if original.ThreadID != "" {
					m.ThreadID = original.ThreadID
				}
				if original.ID != "" {
					m.ReplyTo = original.ID
				}
			}
		}
	}
	rec.Record(events.Event{
		Type:    events.MailReplied,
		Actor:   m.From,
		Subject: m.ID,
		Message: m.To,
		Payload: mailEventPayload(&m),
	})
	if !jsonOut {
		fmt.Fprintf(stdout, "Replied to %s — sent message %s to %s\n", original.ID, m.ID, m.To) //nolint:errcheck
	}
	stampErr := confirm.onStored(m, stdout, stderr, jsonOut)
	notice := m
	notice.To = confirm.overrideTo
	notified := notifyStoredMail(notice, nudgeFn, list, "gc mail reply", stderr)
	notifyExit := confirm.onNotifyResult(m, notified)
	if stampErr != nil || linkErr != nil {
		notifyExit = 1
	}
	if notifyExit == 0 && routeWarnings != "" {
		_, _ = io.WriteString(stderr, routeWarnings)
	}
	if jsonOut {
		summary := summarizeMailMessage(m)
		code := writeCLIJSONLineOrExit(stdout, stderr, "gc mail reply", mailActionResult{
			SchemaVersion: "1",
			OK:            stampErr == nil && linkErr == nil,
			Command:       "mail.reply",
			Action:        "reply",
			ID:            m.ID,
			Message:       &summary,
			Messages:      []mailMessageSummary{summary},
			Count:         intRef(1),
			Notified:      notified,
		})
		if code != 0 {
			return code
		}
		return notifyExit
	}
	return notifyExit
}
