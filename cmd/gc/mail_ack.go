package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	mailexec "github.com/gastownhall/gascity/internal/mail/exec"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/telemetry"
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

	// What a mailAttempt records having been tried.
	mailAttemptAck          = "ack"
	mailAttemptPaste        = "paste"
	mailAttemptNotify       = "notify"        // a turn was requested
	mailAttemptNotifyFailed = "notify_failed" // a turn was to be requested, and could not be

	// personMailAddress is the mailbox of the person who runs the city. No
	// session reads it, so its mail is never tracked for a turn.
	personMailAddress = "human"

	// Event types emitted under [dispatch] confirm = "on".
	mailAckedEventType    = events.MailAcked
	mailReturnedEventType = events.MailReturned

	// Exit code of `gc mail send --notify` and `gc mail reply --notify` when the
	// message was stored but no turn could be asked for. It is not 1: a caller
	// that sends again after a failed send would store the message twice.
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

// recordMailAttempt appends attempt to the message's mail.attempts.
func recordMailAttempt(mailStore beads.Store, msgID string, attempt mailAttempt) error {
	b, err := mailStore.Get(msgID)
	if err != nil {
		return err
	}
	attempts := append(parseMailAttempts(b.Metadata[mailAttemptsMetadataKey]), attempt)
	return mailStore.SetMetadata(msgID, mailAttemptsMetadataKey, encodeMailAttempts(attempts))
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

// mailIsRead reports whether b was read. Most reads leave an acknowledgement.
// One from before confirmation was switched on, gc mail mark-read and the API
// leave only the read mark, and that is as final.
func mailIsRead(b beads.Bead) bool {
	return mailIsAckedRead(b) || beadmail.IsRead(b)
}

func isPersonMailAddress(address string) bool {
	return normalizeNamedSessionTarget(address) == personMailAddress
}

// mailTracksTurn reports whether b asks for a turn of a session that reads it.
func mailTracksTurn(b beads.Bead) bool {
	return strings.TrimSpace(b.Metadata[mailNotifyMetadataKey]) == "true" && !isPersonMailAddress(b.Assignee)
}

// mailIsCurrentlyAcked reports whether m is acknowledged with respect to the
// current state of its reader session. A read is final; a shown acknowledgement
// ("injected", "rendered_transcript") holds only while the exact acknowledged
// session and incarnation remain live.
func mailIsCurrentlyAcked(b beads.Bead, reader sessionpkg.Info, readerFound bool) bool {
	if mailIsRead(b) {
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

// mailIsForSession reports whether a mail is for the session info. A mail that
// names its recipient's session is for that one alone, whatever name another
// session has. Any other mail is for a session with the address it was sent to,
// among those whose mail gc mail inbox lists for it, but never the person's: a
// session can have that as its runtime name. The inbox can list more with
// [dispatch] confirm off: when another session has a former name of this one now,
// also the mail to that session's ID, which is for that session alone.
func mailIsForSession(info sessionpkg.Info, toSessionID, to string) bool {
	if toSessionID = strings.TrimSpace(toSessionID); toSessionID != "" {
		return toSessionID == info.ID
	}
	to = normalizeNamedSessionTarget(to)
	return to != "" && to != personMailAddress &&
		slices.ContainsFunc(sessionpkg.RecipientRoutesFromInfo(info), func(address string) bool {
			return normalizeNamedSessionTarget(address) == to
		})
}

// resolveCallerSessionForMail resolves the currently invoking session from
// environment variables ($GC_SESSION_ID first, then $GC_ALIAS / $GC_AGENT).
// The next one counts only when the name before it is neither a session's nor a
// configured seat's, as in resolveMailTargetCandidates: it can be another
// session's name by now.
// Returns (info, true) if a session bead is resolved, or (Info{}, false) for
// a human / non-session caller.
func resolveCallerSessionForMail(cityPath string, cfg *config.City, sessStore beads.Store) (sessionpkg.Info, bool) {
	info, err := lookUpCallerSessionForMail(cityPath, cfg, sessStore)
	return info, err == nil
}

// lookUpCallerSessionForMail is resolveCallerSessionForMail with the reason why
// there is no session: ErrSessionNotFound when no name is a session's, ErrAmbiguous
// when one is several sessions', anything else when the store could not tell.
func lookUpCallerSessionForMail(cityPath string, cfg *config.City, sessStore beads.Store) (sessionpkg.Info, error) {
	if sessStore == nil {
		return sessionpkg.Info{}, sessionpkg.ErrSessionNotFound
	}
	front := sessionFrontDoor(sessStore)
	if rawID := strings.TrimSpace(os.Getenv("GC_SESSION_ID")); rawID != "" {
		if info, err := front.Get(rawID); err == nil {
			return info, nil
		}
		if id, err := sessionpkg.ResolveSessionIDByExactID(sessStore, rawID); err == nil {
			if info, err := front.Get(id); err == nil {
				return info, nil
			}
		}
	}
	for _, cand := range defaultMailIdentityCandidates() {
		if cand == "" || cand == "human" {
			continue
		}
		id, err := resolveSessionIDWithConfig(cityPath, cfg, sessStore, cand)
		if errors.Is(err, sessionpkg.ErrSessionNotFound) {
			if _, isSeat := configuredMailboxAddressWithConfig(cityPath, cfg, cand); !isSeat {
				continue
			}
		}
		if err != nil {
			return sessionpkg.Info{}, err
		}
		return front.Get(id)
	}
	return sessionpkg.Info{}, sessionpkg.ErrSessionNotFound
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
		How:         mailAttemptAck,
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

// mailConfirmCity returns the city this command runs in, and its config, when
// [dispatch] confirm is on there. It writes nothing: a prompt hook asks.
func mailConfirmCity() (cityPath string, cfg *config.City, on bool) {
	cityPath, err := resolveCity()
	if err != nil {
		return "", nil, false
	}
	cfg, err = loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	if err != nil || !mailConfirmEnabledForConfig(cfg) {
		return "", nil, false
	}
	return cityPath, cfg, true
}

// orderMailForPrompt puts unread mail in the order `gc mail check --inject`
// previews it: by priority and, with [dispatch] confirm on, behind the notified
// mail this session has not acknowledged (orderMailForInject). Every prompt
// block, plain or hook_text = "new", chooses its previews from this order.
func orderMailForPrompt(messages []mail.Message) []mail.Message {
	if len(messages) == 0 || isStorelessMailProvider() {
		return sortMailByPriority(messages)
	}
	cityPath, cfg, on := mailConfirmCity()
	if !on {
		return sortMailByPriority(messages)
	}
	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return sortMailByPriority(messages)
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	var callerID, callerInc string
	if caller, ok := resolveCallerSessionForMail(cityPath, cfg, cliSessionStore(cityStore, cfg, cityPath)); ok {
		callerID = caller.ID
		callerInc = strings.TrimSpace(caller.ContinuationEpoch)
	}
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store
	if mailStore == nil {
		return sortMailByPriority(messages)
	}
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
	}
	// One read for all of them: a prompt waits for this. Without IncludeClosed bd
	// lists its whole store to answer it.
	rows, err := mailStore.List(beads.ListQuery{IDs: ids, IncludeClosed: true, TierMode: beads.TierBoth, Live: true})
	if err != nil {
		return sortMailByPriority(messages)
	}
	metaByID := make(map[string]map[string]string, len(rows))
	for _, b := range rows {
		metaByID[b.ID] = b.Metadata
	}
	return orderMailForInject(messages, metaByID, callerID, callerInc, true)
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
	info, err := sessionFrontDoor(sessStore).Get(manifest.SessionID)
	if err != nil {
		return
	}
	inc := firstNonEmpty(strings.TrimSpace(info.ContinuationEpoch), strings.TrimSpace(manifest.Incarnation))
	rec := cliFactoryEventsRecorder(manifest.CityPath, cfg)
	now := time.Now().UTC()
	for _, id := range manifest.MessageIDs {
		b, err := mailStore.Get(id)
		if err != nil || !mailIsForSession(info, b.Metadata[mail.ToSessionIDMetadataKey], b.Assignee) {
			continue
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
	cityPath, cfg, on := mailConfirmCity()
	if !on {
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
		if mailIsForSession(caller, m.ToSessionID, m.To) {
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

// mailRecipientRoute is where m is delivered: the recipient's session when the
// provider stored one, as it does for a reply, else the address m names. The
// address of a reply is only a name, which another session may have by now.
func mailRecipientRoute(m mail.Message) string {
	return firstNonEmpty(strings.TrimSpace(m.ToSessionID), m.To)
}

// tryMailReadForCaller answers `gc mail read` where it matters who runs it. A
// session that is not a recipient, such as the mail's sender, is served via
// mp.Get (the same read-only peek path `gc mail peek` uses) and marks nothing:
// `gc mail inbox` lists unread mail alone, so a mail that somebody else marked
// would be gone from its recipient's list and reminders. The same goes for a
// session when it cannot be told whose the mail is. With [dispatch] confirm = "on"
// it holds for a person too, unless the mail is for "human", and a recipient's
// read records a final "read" ack. It returns (0, false) when the read is an
// ordinary one, which the base path runs untouched.
func tryMailReadForCaller(mp mail.Provider, rec events.Recorder, args []string, jsonOut bool, stdout, stderr io.Writer) (int, bool) {
	if len(args) < 1 {
		return 0, false
	}
	var cfg *config.City
	cityPath, cfgErr := resolveCity()
	if cfgErr == nil {
		cfg, cfgErr = loadCityConfig(cityPath, io.Discard)
	}
	// Acknowledgements are kept in the city's store, which a mail script does without.
	storeless := isStorelessMailProvider()
	confirmOn := !storeless && mailConfirmEnabledForConfig(cfg)
	callers := defaultMailIdentityCandidates()
	// A person's environment names no session.
	isPerson := !slices.ContainsFunc(callers, func(name string) bool { return !isPersonMailAddress(name) })
	if !confirmOn && isPerson {
		return 0, false
	}

	id := args[0]
	msg, err := mp.Get(id)
	if errors.Is(err, mailexec.ErrGetUnsupported) {
		// The script has no way to show a mail but to read it.
		return 0, false
	}
	if err != nil {
		// Read could succeed where Get failed, and would mark a mail of anybody's.
		telemetry.RecordMailOp(context.Background(), "read", err)
		fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1, true
	}
	leaveUnread := func(why string) (int, bool) {
		return showMailLeftUnread(id, msg, why, jsonOut, stdout, stderr), true
	}
	unproved := func(err error) (int, bool) {
		return leaveUnread(fmt.Sprintf("whether it is for you cannot be told: %v", err))
	}
	forSomebodyElse := fmt.Sprintf("it is for %s, not for you", msg.To)
	// A mail that names the caller's own session, as a reply does, needs no store.
	if !confirmOn && msg.ToSessionID != "" && msg.ToSessionID == strings.TrimSpace(os.Getenv("GC_SESSION_ID")) {
		return 0, false
	}
	if mailRecipientRoute(msg) == "" {
		return unproved(errors.New("it names no recipient"))
	}
	if isPerson && !isPersonMailAddress(msg.To) {
		return leaveUnread(forSomebodyElse)
	}
	if storeless && cityPath == "" {
		// Outside a city no session has a record, and each name is an address of its own.
		if !isPersonMailAddress(msg.To) && slices.Contains(callers, msg.To) {
			return 0, false
		}
		return leaveUnread(forSomebodyElse)
	}
	if cfgErr != nil {
		return unproved(cfgErr)
	}

	cityStore, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		if isPerson {
			// The mail is the person's. Only its acknowledgement needs the store.
			return 0, false
		}
		return unproved(err)
	}
	defer closeBeadStoreHandle(cityStore) //nolint:errcheck // best-effort cleanup

	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	mailStore := cliMailStore(cityStore, cfg, cityPath).Store

	caller, err := lookUpCallerSessionForMail(cityPath, cfg, sessStore)
	isSess, noSession := err == nil, errors.Is(err, sessionpkg.ErrSessionNotFound)
	isRecipient := isPerson
	switch {
	case isPerson:
	case isSess:
		isRecipient = mailIsForSession(caller, msg.ToSessionID, msg.To)
	case !noSession && !errors.Is(err, sessionpkg.ErrAmbiguous):
		return unproved(err)
	case !confirmOn && !isPersonMailAddress(msg.To):
		// A configured seat can have mail before its first session has a record. With
		// confirmation on, a read is acknowledged by a session, and it has none.
		seat, isSeat := resolveMailTargetCandidates(cityPath, cfg, sessStore, callers, io.Discard, "gc mail read")
		if isSeat {
			isRecipient = slices.Contains(seat.recipients, mailRecipientRoute(msg))
		} else if storeless && noSession {
			// A script has mail for names that the city knows nothing of.
			isRecipient = slices.Contains(callers, msg.To)
		}
	}
	if !isRecipient {
		return leaveUnread(forSomebodyElse)
	}
	if !confirmOn {
		return 0, false
	}

	code := doMailReadWithJSON(mp, rec, args, jsonOut, stdout, stderr)
	if code == 0 && mailStore != nil {
		reader, incarnation := personMailAddress, ""
		if isSess {
			reader, incarnation = caller.ID, strings.TrimSpace(caller.ContinuationEpoch)
		}
		_ = recordMailAck(mailStore, rec, id, reader, incarnation, mailAckKindRead, time.Now().UTC())
	}
	return code, true
}

// showMailLeftUnread shows msg, which mp.Get has fetched, and says why the caller
// does not mark it: nothing is marked read, no mail.read event recorded, no
// acknowledgement written.
func showMailLeftUnread(id string, msg mail.Message, why string, jsonOut bool, stdout, stderr io.Writer) int {
	if !msg.Read {
		fmt.Fprintf(stderr, "gc mail read: %s stays unread: %s\n", id, why) //nolint:errcheck // best-effort stderr
	}
	if !jsonOut {
		printMessage(msg, stdout)
		return 0
	}
	if err := writeCLIJSONLine(stdout, mailMessageJSONResult{SchemaVersion: "1", Message: msg}); err != nil {
		fmt.Fprintf(stderr, "gc mail read: %v\n", err) //nolint:errcheck // best-effort stderr
		return 1
	}
	return 0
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
	overrideTo        string // the session the message goes to instead of the one named
	overrideName      string // that session's mailbox address
	redirectNotice    string
	now               time.Time
}

// setReader records the session that is to read the message, and the ticket
// the message is about.
func (s *mailSendConfirmState) setReader(reader sessionpkg.Info, ticket string) {
	s.readerSessionID = reader.ID
	s.readerIncarnation = strings.TrimSpace(reader.ContinuationEpoch)
	s.readerTicket = ticket
}

// sendToHolder addresses the message to holder, the session found to hold
// ticket. It goes to that session and not to its name: another session can have
// had the name before, or have it next, and would get the mail as its own.
func (s *mailSendConfirmState) sendToHolder(holder sessionpkg.Info, ticket string) {
	s.overrideTo = holder.ID
	s.overrideName = sessionpkg.MailboxAddressFromInfo(holder)
	s.setReader(holder, ticket)
}

// showRecipient puts the recipient into m, a message just stored for a holder, as
// a later read of the message shows it: the session's name, and its ID as route.
func (s *mailSendConfirmState) showRecipient(m *mail.Message) {
	if s == nil || s.overrideTo == "" {
		return
	}
	m.To = s.overrideName
	m.ToSessionID = s.overrideTo
}

// turnRecipient is whose turn a stored message asks for: with confirmation on
// the session it is stored for, else the address it names.
func (s *mailSendConfirmState) turnRecipient(m mail.Message) string {
	if s == nil || !s.enabled {
		return m.To
	}
	return mailRecipientRoute(m)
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

// foundTicket is a ticket and the store of the city that answered for it.
type foundTicket struct {
	beads.Bead
	bound     bool        // a class binding of the city has it
	asked     beads.Store // the store that was asked, nil for one the lookup opened and has closed
	scopeRoot string      // where that store is
}

// lookupTicketBead finds ticketID in the city's class bindings, then in the city
// store and the rigStores already open, then by opening the store that owns it.
// A graph step lives in the binding of its class on a split city, which is none
// of the work stores, and the city store can still hold a copy from before the
// split, so the binding is asked first. A ticket in none of the open stores can
// be in a rig that is suspended or did not open, so that rig is asked last.
//
// found is false only when no store has the ticket. A store that could not be
// read leaves that open, and is an error.
func lookupTicketBead(cfg *config.City, cityPath string, cityStore beads.Store, rigStores map[string]beads.Store, ticketID string) (ticket foundTicket, found bool, err error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return foundTicket{}, false, nil
	}
	if cityPath != "" {
		owner, bound, err := cliByIDBindingOwner(cityPath, ticketID)
		if err != nil {
			return foundTicket{}, false, err
		}
		if bound {
			b, err := beadForOwner(owner, ticketID)
			return foundTicket{Bead: b, bound: true}, err == nil, err
		}
	}
	var unread error
	for _, ws := range collectDispatchWorkStores(cityStore, rigStores) {
		b, err := ws.Get(ticketID)
		if err == nil {
			return foundTicket{Bead: b, asked: ws, scopeRoot: rootOfWorkStore(cfg, cityPath, ws, cityStore, rigStores)}, true, nil
		}
		if !errors.Is(err, beads.ErrNotFound) {
			unread = errors.Join(unread, err)
		}
	}
	if unread != nil || cfg == nil || cityPath == "" {
		return foundTicket{}, false, unread
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	var opened []beads.Store
	defer func() {
		for _, s := range opened {
			_ = closeBeadStoreHandle(s)
		}
	}()
	owner, root, err := resolveOwningStoreDir(ticketID, cfg, cityPath, func(path string) (beads.Store, error) {
		s, err := openStoreAtForCityWithConfig(path, cityPath, cfg)
		if err == nil {
			opened = append(opened, s)
		}
		return s, err
	})
	if err == nil {
		ticket.scopeRoot = root
		ticket.Bead, err = owner.Get(ticketID)
	}
	if errors.Is(err, beads.ErrNotFound) {
		return foundTicket{}, false, nil
	}
	return ticket, err == nil, err
}

// rootOfWorkStore returns the scope root of one of collectDispatchWorkStores'
// stores, "" for a rig the configuration does not have.
func rootOfWorkStore(cfg *config.City, cityPath string, store, cityStore beads.Store, rigStores map[string]beads.Store) string {
	if store == cityStore {
		return cityPath
	}
	if cfg != nil {
		for _, rig := range cfg.Rigs {
			if rigStores[rig.Name] == store {
				return resolveStoreScopeRoot(cityPath, rig.Path)
			}
		}
	}
	return ""
}

// outsideCityStores is ticketCity's outside for a ticket read from the city's own
// stores. A store that has the ticket itself has answered for it. For any other the
// store that bd's route leads to has, which can be another city's.
func outsideCityStores(cfg *config.City, cityPath string, ticket foundTicket) func(beads.Bead) (string, error) {
	return func(beads.Bead) (string, error) {
		if ticket.bound {
			return "", nil
		}
		store := ticket.asked
		if store == nil {
			var err error
			if store, err = openStoreAtForCityWithConfig(ticket.scopeRoot, cityPath, cfg); err != nil {
				return "", fmt.Errorf("opening the store at %s to look for %s: %w", ticket.scopeRoot, ticket.ID, err)
			}
			defer func() { _ = closeBeadStoreHandle(store) }()
		}
		_, here, unread := rowOf(store, ticket.ID)
		if here {
			return "", nil
		}
		home, err := routedHome(cfg, cityPath, ticket)
		if home {
			return "", nil // whichever of the two answered is this city's
		}
		if err = errors.Join(unread, err); err != nil {
			return "", err
		}
		return reachedByRoute, nil
	}
}

// routedHome reports whether a route of the store that was asked for a ticket leads
// to a store of this city.
func routedHome(cfg *config.City, cityPath string, ticket foundTicket) (bool, error) {
	scopes := cityScopes(cityPath, cfg, "")
	i := slices.IndexFunc(scopes, func(s execStoreTarget) bool { return samePath(s.ScopeRoot, ticket.scopeRoot) })
	if i < 0 {
		return false, fmt.Errorf("the store that answered for %s is none the configuration names", ticket.ID)
	}
	scope, err := openBdScope(cityPath, cfg, scopes[i])
	if err != nil {
		return false, err
	}
	routes := ticketRoutes{cfg: cfg, asked: scope}
	return routes.leadHome(ticket.ID)
}

// findLiveHolderForTicket finds a live session currently holding ticketID in
// progress (excluding excludeSessionID so mail never routes back to its sender).
// The ticket's own record says who holds it (ticketHoldersAmong). A session's note
// of its last claim is not asked: it outlives a release and the end of the work,
// and a claim made without gc leaves none. An error means the ticket or the
// sessions could not be read, which is not the same as nobody holding it, or it is
// a *heldElsewhereError: the ticket is not known to be this city's, so whoever has
// its assignee's name here does not hold it.
func findLiveHolderForTicket(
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
	lookedUp, ok, err := lookupTicketBead(cfg, cityPath, cityStore, rigStores, ticketID)
	ticket := lookedUp.Bead
	if err != nil {
		return sessionpkg.Info{}, false, false, fmt.Errorf("reading ticket %s: %w", ticketID, err)
	}
	if !ok {
		return sessionpkg.Info{}, false, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(ticket.Status), "closed") {
		return sessionpkg.Info{}, false, true, nil
	}
	if !strings.EqualFold(strings.TrimSpace(ticket.Status), "in_progress") {
		return sessionpkg.Info{}, false, false, nil
	}
	if strings.TrimSpace(ticket.Assignee) == "" {
		return sessionpkg.Info{}, false, false, nil
	}
	city := &ticketCity{cfg: cfg, outside: outsideCityStores(cfg, cityPath, lookedUp)}
	if err := city.byLabel(ticket); err != nil {
		return sessionpkg.Info{}, false, false, err
	}
	front := sessionFrontDoor(sessStore)
	if sessions == nil {
		sessions, err = front.List("", "")
		if err != nil {
			return sessionpkg.Info{}, false, false, fmt.Errorf("listing the sessions: %w", err)
		}
	}
	holders := ticketHoldersAmong(sessions, ticket)
	if err := city.check(front, ticket, holders...); err != nil {
		var elsewhere *heldElsewhereError
		if errors.As(err, &elsewhere) && elsewhere.inDoubt {
			// Its facts disagree only about a ticket that lies here.
			why, unread := city.outside(ticket)
			elsewhere.inDoubt = why == "" || unread != nil
			if unread != nil {
				err = fmt.Errorf("%w; nor is it known where the ticket lies: %w", err, unread)
			}
		}
		return sessionpkg.Info{}, false, false, err
	}
	for _, s := range holders {
		if excludeSessionID != "" && s.ID == excludeSessionID {
			continue
		}
		return s, true, false, nil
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
	return mailSessionAt(all, target)
}

// mailSessionAt returns the session among sessions that has not ended and gets
// mail at address. An address one session has now goes before the same address
// that another had earlier.
func mailSessionAt(sessions []sessionpkg.Info, address string) (sessionpkg.Info, bool) {
	var former sessionpkg.Info
	for _, s := range sessions {
		if mailSessionEnded(s) {
			continue
		}
		for _, addr := range sessionpkg.MailboxAddressesFromInfo(s) {
			if normalizeNamedSessionTarget(addr) != address {
				continue
			}
			if addr == s.ID || addr == sessionpkg.MailboxAddressFromInfo(s) {
				return s, true
			}
			if former.ID == "" {
				former = s
			}
		}
	}
	return former, former.ID != ""
}

func writeMailConfirmRefusal(verb, msg string, jsonOut bool, stdout, stderr io.Writer) {
	if jsonOut {
		writeJSONError(stdout, stderr, "mail_not_sent", msg, 1)
		return
	}
	fmt.Fprintf(stderr, "%s: %s\n", verb, msg) //nolint:errcheck // best-effort stderr
}

// newMailSendConfirm starts the confirmation record of a message from sender: who
// sends it, and for which ticket. It is nil when [dispatch] confirm is off.
func newMailSendConfirm(cityPath string, cfg *config.City, cityStore, sessStore beads.Store, sender, senderID string, notify bool) *mailSendConfirmState {
	if !mailConfirmEnabledForConfig(cfg) || cityStore == nil || sessStore == nil {
		return nil
	}
	state := &mailSendConfirmState{
		enabled:         true,
		mailStore:       cliMailStore(cityStore, cfg, cityPath).Store,
		notify:          notify,
		senderSessionID: strings.TrimSpace(senderID),
		now:             time.Now().UTC(),
	}
	if state.senderSessionID == "" && sender != "" && sender != personMailAddress {
		if info, ok := resolveSessionInfoForMailTarget(sessStore, sender); ok {
			state.senderSessionID = info.ID
		}
	}
	if state.senderSessionID != "" {
		state.senderTicket = resolveSessionCurrentTicket(sessStore, state.senderSessionID)
	}
	return state
}

// broadcastTo returns what gives each recipient of a broadcast its own record,
// once its mail is stored: s with that recipient as the reader, and the time of
// that mail. sessions are the city's sessions.
func (s *mailSendConfirmState) broadcastTo(sessStore beads.Store, sessions []sessionpkg.Info) func(to string) *mailSendConfirmState {
	return func(to string) *mailSendConfirmState {
		state := *s
		state.now = time.Now().UTC()
		if reader, ok := mailSessionAt(sessions, normalizeNamedSessionTarget(to)); ok {
			state.setReader(reader, resolveSessionCurrentTicket(sessStore, reader.ID))
		}
		return &state
	}
}

// redirectToTicketHolder points the message at the live session that now holds
// ticket, because its reader has ended. When there is none it returns the reason
// the message is not sent, "" otherwise.
func (s *mailSendConfirmState) redirectToTicketHolder(cityPath string, cfg *config.City, cityStore, sessStore beads.Store, ended sessionpkg.Info, ticket string) (refusal string) {
	endedAt := formatEndedTimestamp(ended)
	if ticket == "" {
		return fmt.Sprintf("not sent: %s ended %s and held no ticket", ended.ID, endedAt)
	}
	holder, held, closed, err := findLiveHolderForTicket(cfg, cityPath, cityStore, sessStore, nil, nil, ticket, s.senderSessionID)
	var elsewhere *heldElsewhereError
	switch {
	case errors.As(err, &elsewhere):
		return fmt.Sprintf("not sent: %s ended %s, and its ticket %v", ended.ID, endedAt, elsewhere)
	case err != nil:
		return fmt.Sprintf("not sent: %s ended %s, and the holder of its ticket could not be looked up: %v", ended.ID, endedAt, err)
	case closed:
		return fmt.Sprintf("not sent: %s ended %s and its ticket %s is closed", ended.ID, endedAt, ticket)
	case !held:
		return fmt.Sprintf("not sent: %s ended %s and no live session holds its ticket %s", ended.ID, endedAt, ticket)
	}
	s.sendToHolder(holder, ticket)
	s.redirectNotice = fmt.Sprintf("sent to %s, which now holds %s (%s ended %s)", holder.ID, ticket, ended.ID, endedAt)
	return ""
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
	notify, jsonOut bool,
	stdout, stderr io.Writer,
) (*mailSendConfirmState, int) {
	state := newMailSendConfirm(cityPath, cfg, cityStore, sessStore, sender, senderID, notify)
	if state == nil || isPersonMailAddress(to) {
		return state, 0
	}
	readerInfo, found := resolveSessionInfoForMailTarget(sessStore, to)
	if !found {
		// Configured lane with no current live/open session: pending wake.
		return state, 0
	}
	readerTicket := resolveSessionCurrentTicket(sessStore, readerInfo.ID)
	if !mailSessionEnded(readerInfo) {
		state.setReader(readerInfo, readerTicket)
		return state, 0
	}
	if refusal := state.redirectToTicketHolder(cityPath, cfg, cityStore, sessStore, readerInfo, readerTicket); refusal != "" {
		writeMailConfirmRefusal("gc mail send", refusal, jsonOut, stdout, stderr)
		return nil, 1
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
	state := newMailSendConfirm(cityPath, cfg, cityStore, sessStore, sender, senderID, notify)
	if state == nil {
		return nil, 0
	}

	// Read the original message bead to extract mail.sender_ticket and
	// mail.sender_session stamped when the original was sent.
	var origSenderSession, origSenderTicket string
	if state.mailStore != nil && original.ID != "" {
		if origBead, err := state.mailStore.Get(original.ID); err == nil {
			origSenderSession = strings.TrimSpace(origBead.Metadata[mailSenderSessionMetadataKey])
			origSenderTicket = strings.TrimSpace(origBead.Metadata[mailSenderTicketMetadataKey])
		}
	}

	// Mail from before confirmation was switched on has no such stamp, but the
	// provider recorded the session it came from. The written sender is a name
	// another session may have by now, so it is asked last.
	target := firstNonEmpty(origSenderSession, strings.TrimSpace(original.FromSessionID), original.From)
	if isPersonMailAddress(target) {
		return state, 0
	}
	readerInfo, found := resolveSessionInfoForMailTarget(sessStore, target)
	if !found {
		state.readerTicket = origSenderTicket
		return state, 0
	}
	ticket := origSenderTicket
	if ticket == "" {
		ticket = resolveSessionCurrentTicket(sessStore, readerInfo.ID)
	}
	if !mailSessionEnded(readerInfo) {
		state.setReader(readerInfo, ticket)
		return state, 0
	}
	if refusal := state.redirectToTicketHolder(cityPath, cfg, cityStore, sessStore, readerInfo, ticket); refusal != "" {
		writeMailConfirmRefusal("gc mail reply", refusal, jsonOut, stdout, stderr)
		return nil, 1
	}
	return state, 0
}

// onStored stamps dispatch-confirmation metadata onto the newly stored message
// bead and prints any ended-session redirect notice on stdout (non-JSON mode).
// The message is stored either way; without the record nothing follows it up,
// which stderr says.
func (s *mailSendConfirmState) onStored(m mail.Message, stdout, stderr io.Writer, jsonOut bool) {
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
	if s.notify && !isPersonMailAddress(m.To) {
		meta[mailNotifyMetadataKey] = "true"
	}
	if s.overrideTo != "" {
		meta[mail.ToSessionIDMetadataKey] = s.overrideTo
		meta[mail.ToDisplayMetadataKey] = s.overrideName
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
		fmt.Fprintf(stderr, "gc mail: mail %s is stored, so do not send it again, but its confirmation record is not: nothing will follow it up if it is not read: %v\n", m.ID, err) //nolint:errcheck // best-effort stderr
	}
	if !jsonOut && s.redirectNotice != "" {
		fmt.Fprintln(stdout, s.redirectNotice) //nolint:errcheck // best-effort stdout
	}
}

// onNotifyResult records a successful notify attempt on the message bead.
func (s *mailSendConfirmState) onNotifyResult(m mail.Message, notified bool) {
	if s == nil || !s.enabled || !s.notify || !notified || s.mailStore == nil || m.ID == "" {
		return
	}
	_ = recordMailAttempt(s.mailStore, m.ID, mailAttempt{
		Session:     s.readerSessionID,
		Incarnation: s.readerIncarnation,
		At:          time.Now().UTC().Format(time.RFC3339),
		How:         mailAttemptNotify,
	})
}

// mailTicketHolder is the recipient of `gc mail send --ticket`: the session found
// to hold the ticket, and the ticket.
type mailTicketHolder struct {
	session  sessionpkg.Info
	ticketID string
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
	holder, found, closed, err := findLiveHolderForTicket(cfg, cityPath, cityStore, sessStore, nil, nil, ticketID, "")
	if !found {
		var msg string
		var elsewhere *heldElsewhereError
		switch {
		case errors.As(err, &elsewhere):
			msg = fmt.Sprintf("not sent: ticket %v", elsewhere)
		case err != nil:
			msg = fmt.Sprintf("not sent: the holder of ticket %s could not be looked up: %v", ticketID, err)
		case closed:
			msg = fmt.Sprintf("not sent: ticket %s is closed", ticketID)
		default:
			msg = fmt.Sprintf("not sent: no live session holds ticket %s", ticketID)
		}
		writeMailConfirmRefusal("gc mail send", msg, jsonOut, stdout, stderr)
		return 1
	}
	return cmdMailSendToHolder(args, notify, false, from, holder.ID, subject, message, dedupKey, jsonOut, stdout, stderr, &mailTicketHolder{session: holder, ticketID: ticketID})
}

// sendRedirectedReplyMessage sends a reply to a live ticket holder when the
// original sender's session has ended.
func sendRedirectedReplyMessage(mp mail.Provider, rec events.Recorder, original mail.Message, sender, subject, body string, nudgeFn nudgeFunc, list localMailWake, confirm *mailSendConfirmState, jsonOut bool, stdout, stderr io.Writer) int {
	if confirm == nil || confirm.overrideTo == "" {
		return -1
	}
	var (
		m   mail.Message
		err error
	)
	if replier, ok := mp.(mail.RedirectedReplier); ok {
		m, err = replier.ReplyTo(original.ID, sender, confirm.overrideTo, subject, body)
	} else {
		m, err = mp.Send(sender, confirm.overrideTo, mail.ReplySubject(subject, original.Subject, body), body)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc mail reply: %v\n", err) //nolint:errcheck
		return 1
	}
	confirm.showRecipient(&m)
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
	confirm.onStored(m, stdout, stderr, jsonOut)
	notice := m
	notice.To = confirm.overrideTo
	asked, failure := notifyStoredMail(notice, nudgeFn, list)
	confirm.onNotifyResult(m, asked)
	summary := summarizeMailMessage(m)
	return finishStoredMail("gc mail reply", mailActionResult{
		SchemaVersion: "1",
		OK:            true,
		Command:       "mail.reply",
		Action:        "reply",
		ID:            m.ID,
		Message:       &summary,
		Messages:      []mailMessageSummary{summary},
		Count:         intRef(1),
	}, asked, failure, jsonOut, stdout, stderr)
}
