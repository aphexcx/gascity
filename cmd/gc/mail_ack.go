package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

	// Acknowledgement kinds. "read" is final; shown kinds ("injected",
	// "rendered_transcript") belong to one incarnation of the reader session.
	mailAckKindRead               = "read"
	mailAckKindInjected           = "injected"
	mailAckKindRenderedTranscript = "rendered_transcript"

	// Event types emitted under [dispatch] confirm = "on".
	// T4 registers these constants in internal/events.KnownEventTypes + OpenAPI.
	mailAckedEventType    = "mail.acked"
	mailReturnedEventType = "mail.returned"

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

func mailIsAckedRead(b beads.Bead) bool {
	return strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]) == mailAckKindRead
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
	if strings.TrimSpace(meta[mailAckKindMetadataKey]) == mailAckKindRead {
		return true
	}
	if strings.TrimSpace(meta[mailAckAtMetadataKey]) == "" {
		return false
	}
	return strings.TrimSpace(meta[mailAckSessionMetadataKey]) == sessionID &&
		strings.TrimSpace(meta[mailAckIncarnationMetadataKey]) == incarnation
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

// isSessionRecipientOfMail reports whether callerSessionID owns a mailbox
// address matching mailTo, using the canonical MailboxAddresses codec in
// internal/session/mailbox_address.go.
func isSessionRecipientOfMail(sessStore beads.Store, callerSessionID, mailTo string) (sessionpkg.Info, bool) {
	if sessStore == nil {
		return sessionpkg.Info{}, false
	}
	callerSessionID = strings.TrimSpace(callerSessionID)
	mailTo = normalizeNamedSessionTarget(mailTo)
	if callerSessionID == "" || mailTo == "" {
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

// resolveCallerSessionForMail resolves the currently invoking session from
// environment variables ($GC_SESSION_ID first, then $GC_ALIAS / $GC_AGENT).
// Returns (info, true) if a session bead is resolved, or (Info{}, false) for
// a human / non-session caller.
func resolveCallerSessionForMail(cityPath string, cfg *config.City, sessStore beads.Store) (sessionpkg.Info, bool) {
	if sessStore == nil {
		return sessionpkg.Info{}, false
	}
	front := sessionFrontDoor(sessStore)
	if rawID := strings.TrimSpace(os.Getenv("GC_SESSION_ID")); rawID != "" {
		if info, err := front.Get(rawID); err == nil {
			return info, true
		}
		if id, err := sessionpkg.ResolveSessionIDByExactID(sessStore, rawID); err == nil {
			if info, err := front.Get(id); err == nil {
				return info, true
			}
		}
	}
	for _, cand := range defaultMailIdentityCandidates() {
		if cand == "" || cand == "human" {
			continue
		}
		if id, err := resolveSessionIDWithConfig(cityPath, cfg, sessStore, cand); err == nil {
			if info, err := front.Get(id); err == nil {
				return info, true
			}
		}
	}
	return sessionpkg.Info{}, false
}

// recordMailAck records an acknowledgement on a message bead and emits one
// mail.acked event. "read" is final and never downgraded. Repeating an identical
// shown acknowledgement for the same (session, incarnation, kind) is a no-op so
// no duplicate event is emitted.
func recordMailAck(mailStore beads.Store, rec events.Recorder, msgID, sessionID, incarnation, kind string, now time.Time) error {
	if mailStore == nil || strings.TrimSpace(msgID) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	b, err := mailStore.Get(msgID)
	if err != nil {
		return err
	}
	if mailIsAckedRead(b) {
		return nil
	}
	incarnation = strings.TrimSpace(incarnation)
	if kind != mailAckKindRead &&
		strings.TrimSpace(b.Metadata[mailAckKindMetadataKey]) == kind &&
		strings.TrimSpace(b.Metadata[mailAckSessionMetadataKey]) == sessionID &&
		strings.TrimSpace(b.Metadata[mailAckIncarnationMetadataKey]) == incarnation &&
		strings.TrimSpace(b.Metadata[mailAckAtMetadataKey]) != "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.UTC().Format(time.RFC3339)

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
	if err := mailStore.SetMetadataBatch(msgID, batch); err != nil {
		return err
	}
	if rec != nil {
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
// Fix 2 T3 (rule 3) and Fix 1 (gf-yv4z). When [dispatch] confirm is off it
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

// prepareHookRunMailAck names the temp manifest path used by a wrapped
// `gc mail check --inject` command to report which messages it previewed.
// Returns nil when the wrapped command is not `mail check --inject`.
//
// It reads no config and creates no file. Every prompt waits for this, and the
// hook's time limit can stop only the child. The child has the config, and
// writes the manifest only when [dispatch] confirm is on.
func prepareHookRunMailAck(args []string, cmd *exec.Cmd) *hookRunMailAckPlan {
	if cmd == nil || !hookArgsRunMailCheckInject(args) {
		return nil
	}
	path := filepath.Join(os.TempDir(), "gc-hook-mail-ack-"+rand.Text()+".json")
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
		info, ok := isSessionRecipientOfMail(sessStore, manifest.SessionID, b.Assignee)
		if !ok {
			continue
		}
		inc := strings.TrimSpace(info.ContinuationEpoch)
		if inc == "" {
			inc = strings.TrimSpace(manifest.Incarnation)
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
		if _, isRecip := isSessionRecipientOfMail(sessStore, caller.ID, m.To); isRecip {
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
		// Fall through to doMailReadWithJSON so missing-message diagnostics stay identical.
		return 0, false
	}

	caller, isSess := resolveCallerSessionForMail(cityPath, cfg, sessStore)
	isRecipient := false
	if isSess {
		_, isRecipient = isSessionRecipientOfMail(sessStore, caller.ID, msg.To)
	} else {
		// Non-session caller (human operator): recipient only if mail is addressed to "human".
		isRecipient = normalizeNamedSessionTarget(msg.To) == "human"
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
	if code == 0 && isSess && mailStore != nil {
		_ = recordMailAck(mailStore, rec, id, caller.ID, strings.TrimSpace(caller.ContinuationEpoch), mailAckKindRead, time.Now().UTC())
	}
	return code, true
}

// mailSendConfirmState carries dispatch-confirmation metadata and redirect info
// across the store + notify steps of `gc mail send` and `gc mail reply`.
type mailSendConfirmState struct {
	enabled           bool
	mailStore         beads.Store
	notify            bool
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

// lookupTicketBead finds ticketID across the city store and any non-suspended
// rig stores (or preloaded rigStores). Uses resolveOwningStoreDir when rigStores
// is nil and falls back to scanning collectDispatchWorkStores for in-memory tests.
func lookupTicketBead(cfg *config.City, cityPath string, cityStore beads.Store, rigStores map[string]beads.Store, ticketID string) (beads.Bead, bool) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return beads.Bead{}, false
	}
	for _, ws := range collectDispatchWorkStores(cityStore, rigStores) {
		if b, err := ws.Get(ticketID); err == nil {
			return b, true
		}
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
		if err == nil && ownerStore != nil {
			if b, err := ownerStore.Get(ticketID); err == nil {
				return b, true
			}
		}
	}
	return beads.Bead{}, false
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
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" || sessStore == nil {
		return sessionpkg.Info{}, false, false
	}
	ticketBead, ok := lookupTicketBead(cfg, cityPath, cityStore, rigStores, ticketID)
	if !ok {
		return sessionpkg.Info{}, false, false
	}
	if strings.EqualFold(strings.TrimSpace(ticketBead.Status), "closed") {
		return sessionpkg.Info{}, false, true
	}
	if !strings.EqualFold(strings.TrimSpace(ticketBead.Status), "in_progress") {
		return sessionpkg.Info{}, false, false
	}
	front := sessionFrontDoor(sessStore)
	if sessions == nil {
		var err error
		sessions, err = front.List("", "")
		if err != nil {
			return sessionpkg.Info{}, false, false
		}
	}
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) {
			continue
		}
		if excludeSessionID != "" && s.ID == excludeSessionID {
			continue
		}
		claimed, err := front.CurrentClaimBeadID(s.ID)
		if err == nil && strings.TrimSpace(claimed) == ticketID {
			return s, true, false
		}
		// Secondary check: ticket's own assignee/session_id points to this live
		// session and the session row hasn't moved on to a different claim.
		if claimed == "" && (strings.TrimSpace(ticketBead.Metadata[beadmeta.SessionIDMetadataKey]) == s.ID || strings.TrimSpace(ticketBead.Assignee) == s.ID) {
			return s, true, false
		}
	}
	return sessionpkg.Info{}, false, false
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
	to string,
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
		return state, 0
	}

	readerInfo, found := resolveSessionInfoForMailTarget(sessStore, to)
	if !found {
		// Configured lane with no current live/open session: pending wake.
		return state, 0
	}
	if mailSessionEnded(readerInfo) {
		endedAt := formatEndedTimestamp(readerInfo)
		readerTicket := resolveSessionCurrentTicket(sessStore, readerInfo.ID)
		if readerTicket == "" {
			msg := fmt.Sprintf("not sent: %s ended %s and held no ticket", readerInfo.ID, endedAt)
			writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
			return nil, 1
		}
		holder, hasHolder, closed := findLiveHolderForTicket(cfg, cityPath, cityStore, sessStore, nil, nil, readerTicket, state.senderSessionID)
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
	state.readerTicket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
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
	var origSenderSession, origSenderTicket string
	if mailStore != nil && original.ID != "" {
		if origBead, err := mailStore.Get(original.ID); err == nil {
			origSenderSession = strings.TrimSpace(origBead.Metadata[mailSenderSessionMetadataKey])
			origSenderTicket = strings.TrimSpace(origBead.Metadata[mailSenderTicketMetadataKey])
		}
	}

	targetKey := origSenderSession
	if targetKey == "" {
		targetKey = original.From
	}
	if normalizeNamedSessionTarget(targetKey) != "human" {
		if readerInfo, found := resolveSessionInfoForMailTarget(sessStore, targetKey); found {
			if mailSessionEnded(readerInfo) {
				endedAt := formatEndedTimestamp(readerInfo)
				ticket := origSenderTicket
				if ticket == "" {
					ticket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
				}
				if ticket == "" {
					msg := fmt.Sprintf("not sent: %s ended %s and held no ticket", readerInfo.ID, endedAt)
					writeMailConfirmRefusal("gc mail reply", msg, jsonOut, stdout, stderr)
					return nil, 1
				}
				holder, hasHolder, closed := findLiveHolderForTicket(cfg, cityPath, cityStore, sessStore, nil, nil, ticket, state.senderSessionID)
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
			} else {
				state.readerTicket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
			}
		} else if origSenderTicket != "" {
			state.readerTicket = origSenderTicket
		}
	}
	return state, 0
}

// onStored stamps dispatch-confirmation metadata onto the newly stored message
// bead and prints any ended-session redirect notice on stdout (non-JSON mode).
func (s *mailSendConfirmState) onStored(m mail.Message, stdout io.Writer, jsonOut bool) {
	if s == nil || !s.enabled || s.mailStore == nil || m.ID == "" {
		return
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
	_ = s.mailStore.SetMetadataBatch(m.ID, meta)
	if !jsonOut && s.redirectNotice != "" {
		fmt.Fprintln(stdout, s.redirectNotice) //nolint:errcheck // best-effort stdout
	}
}

// onNotifyResult records a successful notify attempt on the message bead and
// returns mailNotifyFailedExitCode (4) when --notify was requested and no turn
// could be asked for.
func (s *mailSendConfirmState) onNotifyResult(m mail.Message, notified bool) int {
	if s == nil || !s.enabled {
		return 0
	}
	if !s.notify {
		return 0
	}
	if notified && s.mailStore != nil && m.ID != "" {
		if b, err := s.mailStore.Get(m.ID); err == nil {
			attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
			attempts = append(attempts, mailAttempt{
				Session:     s.readerSessionID,
				Incarnation: s.readerIncarnation,
				At:          time.Now().UTC().Format(time.RFC3339),
				How:         "notify",
			})
			if encoded := encodeMailAttempts(attempts); encoded != "" {
				_ = s.mailStore.SetMetadata(m.ID, mailAttemptsMetadataKey, encoded)
			}
		}
		return 0
	}
	if !notified {
		return mailNotifyFailedExitCode
	}
	return 0
}

// cmdMailSendByTicket implements `gc mail send --ticket <id> ...`, routing the
// message to the live session currently holding that ticket in progress.
// Refuses before storing anything when the ticket is closed or unheld.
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
		writeMailConfirmRefusal("gc mail send", "not sent: --ticket needs [dispatch] confirm on", jsonOut, stdout, stderr)
		return 1
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail send: %v\n", err) //nolint:errcheck
		return 1
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	holder, found, closed := findLiveHolderForTicket(cfg, cityPath, cityStore, sessStore, nil, nil, ticketID, "")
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
	return cmdMailSendJSON(args, notify, false, from, addr, subject, message, dedupKey, jsonOut, stdout, stderr)
}

// sendRedirectedReplyMessage sends a reply to a live ticket holder when the
// original sender's session has ended.
func sendRedirectedReplyMessage(mp mail.Provider, rec events.Recorder, original mail.Message, sender, subject, body string, nudgeFn nudgeFunc, list localMailWake, confirm *mailSendConfirmState, jsonOut bool, stdout, stderr io.Writer) int {
	if confirm == nil || confirm.overrideTo == "" {
		return -1
	}
	replySub := mail.ReplySubject(subject, original.Subject, body)
	m, err := mp.Send(sender, confirm.overrideTo, replySub, body)
	if err != nil {
		fmt.Fprintf(stderr, "gc mail reply: %v\n", err) //nolint:errcheck
		return 1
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
	confirm.onStored(m, stdout, jsonOut)
	notice := m
	notice.To = confirm.overrideTo
	notified := notifyStoredMail(notice, nudgeFn, list, "gc mail reply", stderr)
	notifyExit := confirm.onNotifyResult(m, notified)
	if jsonOut {
		summary := summarizeMailMessage(m)
		code := writeCLIJSONLineOrExit(stdout, stderr, "gc mail reply", mailActionResult{
			SchemaVersion: "1",
			OK:            true,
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
