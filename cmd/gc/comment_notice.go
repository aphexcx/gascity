package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// bdCommentID accepts either a JSON string (UUID) or a JSON number from
// `bd comments <id> --json`.
type bdCommentID string

func (id *bdCommentID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*id = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*id = bdCommentID(s)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return err
	}
	*id = bdCommentID(num.String())
	return nil
}

// bdCommentRecord decodes one entry from `bd comments <id> --json`.
type bdCommentRecord struct {
	ID        bdCommentID `json:"id"`
	IssueID   string      `json:"issue_id"`
	Author    string      `json:"author"`
	Text      string      `json:"text"`
	CreatedAt string      `json:"created_at"`
}

const (
	commentReadTimeout       = 10 * time.Second
	maxCommentRefusalDisplay = 20
)

var (
	ansiCSIPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
)

var commentNoticeNudgeFactory func(sender string) nudgeFunc

func commentNoticeConfirmEnabled(cfg *config.City) bool {
	return cfg != nil && cfg.Dispatch.ConfirmEnabled()
}

// maybeNotifyBdCommentAdded runs after `gc bd comments add ...` exits 0 when
// [dispatch] confirm = "on". For a comment made by a session other than the
// ticket's live holder (judged by GC_SESSION_ID, never BEADS_ACTOR), it sends
// one notify mail to the holder and records one bead.commented event. Safe to
// run twice for the same saved comment.
func maybeNotifyBdCommentAdded(
	code int,
	bdPath string,
	bdArgs []string,
	cfg *config.City,
	cityPath string,
	target execStoreTarget,
	env []string,
	guardStore beads.Store,
	stderr io.Writer,
) {
	if code != 0 || !commentNoticeConfirmEnabled(cfg) {
		return
	}
	beadID, argText, explicitAuthor, ok := parseBdCommentAddArgs(bdArgs)
	if !ok || beadID == "" {
		return
	}
	scopeBinding, scopeErr := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath: cityPath,
		ScopeRoot:      target.ScopeRoot,
		Cfg:            cfg,
		BDArgs:         bdArgs,
	})
	if scopeErr != nil {
		return
	}
	selectorFlags := scopeBinding.SelectorFlags
	workStore := guardStore
	if workStore == nil {
		opened, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
		if err != nil {
			return
		}
		workStore = opened
		defer func() { _ = closeBeadStoreHandle(opened) }()
	}
	var (
		comments    []bdCommentRecord
		commentsErr error
		commentsGot bool
	)
	loadComments := func(id string) ([]bdCommentRecord, error) {
		if commentsGot {
			return comments, commentsErr
		}
		ctx, cancel := context.WithTimeout(context.Background(), commentReadTimeout)
		defer cancel()
		comments, commentsErr = readBeadCommentsLiveWithFlags(ctx, bdPath, target.ScopeRoot, env, selectorFlags, id)
		commentsGot = true
		return comments, commentsErr
	}
	ticket, err := liveBeadRead(workStore, beadID)
	if err != nil {
		// Abbreviated or prefix-omitted IDs may resolve inside `bd comments`
		// even when exact `store.Get` fails; resolve canonical issue_id from
		// the saved comment record and re-read the ticket.
		cs, cErr := loadComments(beadID)
		if cErr != nil || len(cs) == 0 {
			return
		}
		canonicalID := ""
		for i := len(cs) - 1; i >= 0; i-- {
			if cid := strings.TrimSpace(cs[i].IssueID); cid != "" {
				canonicalID = cid
				break
			}
		}
		if canonicalID == "" || canonicalID == beadID {
			return
		}
		ticket, err = liveBeadRead(workStore, canonicalID)
		if err != nil {
			return
		}
	}
	canonicalID := strings.TrimSpace(ticket.ID)
	if canonicalID == "" {
		canonicalID = beadID
	}
	if !strings.EqualFold(strings.TrimSpace(ticket.Status), "in_progress") {
		return
	}
	cityStore := workStore
	if !sameCleanPath(target.ScopeRoot, cityPath) {
		openedCity, err := openCityStoreAt(cityPath)
		if err != nil {
			return
		}
		cityStore = openedCity
		defer func() { _ = closeBeadStoreHandle(openedCity) }()
	}
	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	identBinding, identErr := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath: cityPath,
		ScopeRoot:      target.ScopeRoot,
		Cfg:            cfg,
		WorkStore:      workStore,
		SessionStore:   sessStore,
		ResolveCaller:  true,
		Env:            env,
		ResolveHolder:  true,
		Ticket:         &ticket,
	})
	if identErr != nil || !identBinding.HasHolderSession || !identBinding.HolderSessionLive {
		return
	}
	holder := identBinding.HolderSession

	comments, err = loadComments(canonicalID)
	if err != nil || len(comments) == 0 {
		return
	}

	callerSessionID := ""
	if identBinding.HasCallerSession {
		callerSessionID = identBinding.CallerSession.ID
	}
	if callerSessionID != "" && callerSessionID == holder.ID {
		// Holder's own comment (judged by bound caller session ID, never
		// BEADS_ACTOR): send no notice, advance gc.comments_shown when no
		// earlier comment was unseen for this holder session, and advance
		// gc.comments_notified past pre-claim and holder-authored comments so a
		// later reviewer comment does not re-scan them.
		batch := make(map[string]string, 3)
		shown := holderCommentsShown(ticket, holder.ID)
		if shown == len(comments)-1 {
			batch[beadmeta.CommentsShownMetadataKey] = strconv.Itoa(len(comments))
			batch[beadmeta.CommentsShownSessionMetadataKey] = holder.ID
		}
		notified := parseNonNegativeInt(ticket.Metadata[beadmeta.CommentsNotifiedMetadataKey])
		claimedAt := parseCommentNoticeTime(ticket.Metadata[beadmeta.ClaimedAtMetadataKey])
		if newNotified := advanceNotifiedPastSkippableComments(comments, notified, claimedAt, holder, ticket, len(comments)-1); newNotified > notified {
			batch[beadmeta.CommentsNotifiedMetadataKey] = strconv.Itoa(newNotified)
		}
		if len(batch) > 0 {
			_ = workStore.SetMetadataBatch(canonicalID, batch)
		}
		return
	}

	deliverCommentNoticeScoped(cityPath, target.ScopeRoot, cfg, workStore, cityStore, sessStore, ticket, holder, comments, callerSessionID, explicitAuthor, argText, env, stderr)
}

func deliverCommentNotice(
	cityPath string,
	cfg *config.City,
	workStore, cityStore, sessStore beads.Store,
	ticket beads.Bead,
	holder sessionpkg.Info,
	comments []bdCommentRecord,
	callerSessionID, explicitAuthor, argText string,
	env []string,
	stderr io.Writer,
) {
	deliverCommentNoticeScoped(cityPath, "", cfg, workStore, cityStore, sessStore, ticket, holder, comments, callerSessionID, explicitAuthor, argText, env, stderr)
}

func deliverCommentNoticeScoped(
	cityPath, scopeRoot string,
	cfg *config.City,
	workStore, cityStore, sessStore beads.Store,
	ticket beads.Bead,
	holder sessionpkg.Info,
	comments []bdCommentRecord,
	callerSessionID, explicitAuthor, argText string,
	env []string,
	stderr io.Writer,
) {
	total := len(comments)
	if total == 0 {
		return
	}
	notified := parseNonNegativeInt(ticket.Metadata[beadmeta.CommentsNotifiedMetadataKey])
	if notified >= total {
		return
	}
	claimedAt := parseCommentNoticeTime(ticket.Metadata[beadmeta.ClaimedAtMetadataKey])

	holderAddr := sessionpkg.MailboxAddressFromInfo(holder)
	if holderAddr == "" {
		holderAddr = holder.ID
	}

	providerName := commentNoticeMailProviderName(cfg)
	storeless := isStorelessMailProviderName(providerName)
	var mailStore beads.Store
	if !storeless {
		mailStore = cliMailStore(cityStore, cfg, cityPath).Store
		if mailStore == nil {
			return
		}
	}
	var (
		beadMP    *beadmail.Provider
		genericMP mail.Provider
	)
	if storeless {
		genericMP = newMailProviderNamedWithSessionStore(cityPath, providerName, mailStore, sessStore, false)
	} else {
		beadMP = beadmail.NewWithStores(mailStore, sessStore)
	}

	// Lazily resolve caller and per-author session metadata only when a notice
	// actually needs to be sent, avoiding redundant session-store reads.
	var (
		callerResolved     bool
		callerMailFrom     string
		callerSenderSessID string
		callerSenderTicket string

		sessionsLoaded bool
		citySessions   []sessionpkg.Info
	)
	resolveCaller := func() (string, string, string) {
		if !callerResolved {
			callerResolved = true
			callerMailFrom, callerSenderSessID = resolveCommentNoticeSenderForCity(cityPath, cfg, sessStore, callerSessionID)
			if callerSenderSessID != "" {
				callerSenderTicket = resolveSessionCurrentTicket(sessStore, callerSenderSessID)
			}
		}
		return callerMailFrom, callerSenderSessID, callerSenderTicket
	}
	resolveBacklogAuthor := func(author string) (string, string, string) {
		author = strings.TrimSpace(author)
		if author == "" || strings.EqualFold(author, "human") || sessStore == nil {
			return "human", "", ""
		}
		if !sessionsLoaded {
			sessionsLoaded = true
			if listed, err := sessionFrontDoor(sessStore).List("", ""); err == nil {
				for _, s := range listed {
					if !sessionBelongsToForeignCity(s, cityPath, cfg) {
						citySessions = append(citySessions, s)
					}
				}
			}
		}
		var matched sessionpkg.Info
		matches := 0
		for _, s := range citySessions {
			if sessionMatchesCommentAuthor(s, author) {
				matched = s
				matches++
			}
		}
		if matches == 1 {
			addr := strings.TrimSpace(sessionpkg.MailboxAddressFromInfo(matched))
			if addr == "" {
				addr = matched.ID
			}
			return addr, matched.ID, resolveSessionCurrentTicket(sessStore, matched.ID)
		}
		return "human", "", ""
	}

	delivered := notified
	for idx := notified; idx < total; idx++ {
		c := comments[idx]
		pos := idx + 1

		if !claimedAt.IsZero() {
			if commentTime := parseCommentNoticeTime(c.CreatedAt); !commentTime.IsZero() && commentTime.Before(claimedAt) {
				delivered = pos
				continue
			}
		}
		if idx == total-1 && callerSessionID != "" {
			if callerSessionID == holder.ID {
				delivered = pos
				continue
			}
		} else if isCommentAuthoredByHolder(c.Author, holder, ticket) {
			delivered = pos
			continue
		}

		author := strings.TrimSpace(c.Author)
		if author == "" && idx == total-1 {
			author = strings.TrimSpace(explicitAuthor)
		}
		if author == "" && idx == total-1 {
			author = strings.TrimSpace(hookClaimEnvValue(env, "BEADS_ACTOR"))
		}
		if author == "" {
			author = "human"
		}

		var mailFrom, senderSessID, senderTicket string
		if idx == total-1 {
			mailFrom, senderSessID, senderTicket = resolveCaller()
		} else {
			mailFrom, senderSessID, senderTicket = resolveBacklogAuthor(author)
		}

		rawText := c.Text
		if rawText == "" && idx == total-1 {
			rawText = argText
		}
		body := formatCommentNoticeBody(mailFrom, author, rawText)
		firstLine := commentFirstLine(rawText)
		subject := fmt.Sprintf("COMMENT on %s (%d of %d)", ticket.ID, pos, total)
		if firstLine != "" {
			subject = fmt.Sprintf("COMMENT on %s (%d of %d): %s", ticket.ID, pos, total, firstLine)
		}

		commentKey := strings.TrimSpace(string(c.ID))
		if commentKey == "" {
			commentKey = strconv.Itoa(pos)
		}
		dedupKey := commentNoticeRecoveryKey(cityPath, scopeRoot, cfg, workStore, cityStore, holder, ticket, commentKey)

		var (
			msg        mail.Message
			suppressed bool
			sendErr    error
		)
		if storeless {
			msg, sendErr = genericMP.Send(mailFrom, holderAddr, subject, body)
		} else {
			// Check archived/closed recovery key too so a retry after an already
			// archived comment notice does not send a duplicate.
			if _, exists, lookupErr := lookupRecoveryMail(mailStore, dedupKey); lookupErr == nil && exists {
				suppressed = true
			} else {
				msg, suppressed, sendErr = beadMP.SendDeduped(mailFrom, holderAddr, subject, body, dedupKey)
			}
		}
		if sendErr != nil {
			if stderr != nil {
				fmt.Fprintf(stderr, "gc bd comments add: comment saved on %s, but notice delivery failed: %v\n", ticket.ID, sendErr) //nolint:errcheck // best-effort stderr
			}
			break
		}

		now := time.Now().UTC()
		if !suppressed {
			if !storeless && msg.ID != "" {
				meta := map[string]string{
					mailNotifyMetadataKey:        "true",
					mailSentAtMetadataKey:        now.Format(time.RFC3339),
					mailReaderSessionMetadataKey: holder.ID,
					mailReaderTicketMetadataKey:  ticket.ID,
					mailRecoveryKeyMetadataKey:   dedupKey,
				}
				if senderSessID != "" {
					meta[mailSenderSessionMetadataKey] = senderSessID
					if senderTicket != "" {
						meta[mailSenderTicketMetadataKey] = senderTicket
					}
				}
				_ = mailStore.SetMetadataBatch(msg.ID, meta)
			}

			rec := cliFactoryEventsRecorder(cityPath, cfg)
			rec.Record(events.Event{
				Type:    events.MailSent,
				Actor:   msg.From,
				Subject: msg.ID,
				Message: holderAddr,
				Payload: mailEventPayload(&msg),
			})
			rec.Record(events.Event{
				Type:      events.BeadCommented,
				Actor:     mailFrom,
				Subject:   ticket.ID,
				Message:   fmt.Sprintf("comment %d of %d", pos, total),
				SessionID: senderSessID,
			})

			notice := msg
			notice.To = holderAddr
			var nf nudgeFunc
			if commentNoticeNudgeFactory != nil {
				nf = commentNoticeNudgeFactory(mailFrom)
			} else {
				nf = newBoundMailNudgeFunc(cityPath, cfg, cityStore, holder, mailFrom)
			}
			notifiedTurn := notifyStoredMail(notice, nf, nil, "gc bd comments add", io.Discard)
			if !storeless && notifiedTurn && msg.ID != "" {
				if b, err := mailStore.Get(msg.ID); err == nil {
					attempts := parseMailAttempts(b.Metadata[mailAttemptsMetadataKey])
					attempts = append(attempts, mailAttempt{
						Session:     holder.ID,
						Incarnation: strings.TrimSpace(holder.ContinuationEpoch),
						At:          time.Now().UTC().Format(time.RFC3339),
						How:         "notify",
					})
					if encoded := encodeMailAttempts(attempts); encoded != "" {
						_ = mailStore.SetMetadata(msg.ID, mailAttemptsMetadataKey, encoded)
					}
				}
			}
		}
		delivered = pos
	}

	if delivered > notified {
		_ = workStore.SetMetadata(ticket.ID, beadmeta.CommentsNotifiedMetadataKey, strconv.Itoa(delivered))
	}
}

// runUnseenCommentCloseGate runs inside runWorkRecordCloseGate for `gc bd close`
// and `gc bd update --status=closed` when [dispatch] confirm = "on".
//
// It reads comments live at close time (leaning on neither the mail road nor
// the periodic check). Only the live holder's own non-forced close is guarded:
// any unseen comment by another refuses the first close, prints those comments,
// and updates gc.comments_shown so the next close passes.
func runUnseenCommentCloseGate(
	bdArgs []string,
	scopeRoot, cityPath string,
	cfg *config.City,
	store beads.Store,
	preFetched map[string]beads.Bead,
	stderr io.Writer,
) bool {
	return runUnseenCommentCloseGateBound(bdArgs, scopeRoot, cityPath, cfg, store, preFetched, false, stderr)
}

func runUnseenCommentCloseGateBound(
	bdArgs []string,
	scopeRoot, cityPath string,
	cfg *config.City,
	store beads.Store,
	preFetched map[string]beads.Bead,
	requireBdStoreAtScope bool,
	stderr io.Writer,
) bool {
	if !commentNoticeConfirmEnabled(cfg) || store == nil {
		return false
	}
	if bdArgsHasForceCloseFlag(bdArgs) || bdArgsHasReadOnlyFlag(bdArgs) {
		return false
	}
	if strings.TrimSpace(os.Getenv("GC_SESSION_ID")) == "" {
		return false
	}
	ids, ok := commentCloseTargets(bdArgs)
	if !ok || len(ids) == 0 {
		return false
	}
	ifStatus, hasIfStatus := bdArgsIfStatusFlag(bdArgs)

	cityStore := store
	if !sameCleanPath(scopeRoot, cityPath) {
		openedCity, err := openCityStoreAt(cityPath)
		if err != nil {
			return false
		}
		cityStore = openedCity
		defer func() { _ = closeBeadStoreHandle(openedCity) }()
	}
	sessStore := cliSessionStore(cityStore, cfg, cityPath)
	if sessStore == nil {
		return false
	}
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath:        cityPath,
		ScopeRoot:             scopeRoot,
		Cfg:                   cfg,
		WorkStore:             store,
		SessionStore:          sessStore,
		BDArgs:                bdArgs,
		RequireBdStoreAtScope: requireBdStoreAtScope,
		ResolveCaller:         true,
	})
	if err != nil || !binding.HasCallerSession || !dispatchSessionIsLive(binding.CallerSession) {
		return false
	}
	selectorFlags := binding.SelectorFlags
	front := sessionFrontDoor(sessStore)
	callerInfo := binding.CallerSession
	callerClaim, claimErr := front.CurrentClaimBeadID(callerInfo.ID)
	callerClaim = strings.TrimSpace(callerClaim)

	var (
		bdPath    string
		bdEnv     []string
		bdReady   bool
		bdErr     error
		bdErrored bool
		block     bool
	)
	ensureBd := func() (bool, error) {
		if bdReady {
			return true, nil
		}
		if bdErrored {
			return false, bdErr
		}
		opts := bdEnvOptions{cityConfig: cfg}
		resolvedPath, pathErr := opts.resolveBdBinaryForScope(cityPath, scopeRoot)
		if pathErr != nil {
			bdErrored = true
			bdErr = pathErr
			return false, pathErr
		}
		target := reconstructExecStoreTarget(scopeRoot, cityPath, cfg)
		resolvedEnv, envErr := bdCommandEnvWithOptions(cityPath, cfg, target, opts)
		if envErr != nil {
			bdErrored = true
			bdErr = envErr
			return false, envErr
		}
		bdPath = resolvedPath
		bdEnv = resolvedEnv
		bdReady = true
		return true, nil
	}

	for _, id := range ids {
		bead, cached := preFetched[id]
		if !cached {
			var getErr error
			bead, getErr = store.Get(id)
			if getErr != nil {
				continue
			}
		}
		if hasIfStatus && !strings.EqualFold(strings.TrimSpace(bead.Status), strings.TrimSpace(ifStatus)) {
			// Let native bd evaluate --if-status and return its own refusal without mutating state.
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(bead.Status), "in_progress") {
			continue
		}
		if ticketBelongsToForeignCity(bead, cityPath, cfg) {
			continue
		}
		if !isLiveCommentHolder(callerInfo, callerClaim, claimErr, bead) {
			continue
		}
		if okBd, envErr := ensureBd(); !okBd {
			if stderr != nil {
				fmt.Fprintf(stderr, "gc bd close: unseen-comment check skipped for %s (comment read failed: %v)\n", id, envErr) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), commentReadTimeout)
		comments, readErr := readBeadCommentsLiveWithFlags(ctx, bdPath, scopeRoot, bdEnv, selectorFlags, id)
		cancel()
		if readErr != nil {
			if stderr != nil {
				fmt.Fprintf(stderr, "gc bd close: unseen-comment check skipped for %s (comment read failed: %v)\n", id, readErr) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		if len(comments) == 0 {
			continue
		}

		total := len(comments)
		shown := holderCommentsShown(bead, callerInfo.ID)
		if shown >= total {
			continue
		}
		notified := parseNonNegativeInt(bead.Metadata[beadmeta.CommentsNotifiedMetadataKey])

		var unseen []bdCommentRecord
		for idx, c := range comments[shown:] {
			pos := shown + idx + 1
			if pos <= notified || !isCommentAuthoredByHolder(c.Author, callerInfo, bead) {
				unseen = append(unseen, c)
			}
		}
		if len(unseen) == 0 {
			continue
		}

		// Record the shown count for this holder session BEFORE printing any
		// refusal line so a lane can never be stuck unable to close and stderr
		// never prints a contradictory "not closed:" when the close passes.
		stampID := strings.TrimSpace(bead.ID)
		if stampID == "" {
			stampID = id
		}
		stampErr := store.SetMetadataBatch(stampID, map[string]string{
			beadmeta.CommentsShownMetadataKey:        strconv.Itoa(total),
			beadmeta.CommentsShownSessionMetadataKey: callerInfo.ID,
		})
		if stampErr != nil {
			if stderr != nil {
				fmt.Fprintf(stderr, "gc bd close: could not record shown comments for %s (%v); allowing close\n", id, stampErr) //nolint:errcheck // best-effort stderr
			}
			continue
		}
		block = true

		display := unseen
		omitted := 0
		if len(unseen) > maxCommentRefusalDisplay {
			display = unseen[:maxCommentRefusalDisplay]
			omitted = len(unseen) - maxCommentRefusalDisplay
		}
		tsSummary := formatCommentRefusalTimestamps(display)
		if omitted > 0 {
			tsSummary += fmt.Sprintf(", +%d more", omitted)
		}
		noun := "comments"
		if len(unseen) == 1 {
			noun = "comment"
		}
		if stderr != nil {
			fmt.Fprintf(stderr, "not closed: %d %s on %s you have not been shown (%s)\n", len(unseen), noun, id, tsSummary) //nolint:errcheck // best-effort stderr
			for _, c := range display {
				author := sanitizeTerminalCommentText(strings.TrimSpace(c.Author))
				if author == "" {
					author = "unknown"
				}
				bodyText := sanitizeTerminalCommentText(c.Text)
				fmt.Fprintf(stderr, "  [%s] %s: %s\n", formatCommentTimeShort(c.CreatedAt), author, bodyText) //nolint:errcheck // best-effort stderr
			}
			if omitted > 0 {
				fmt.Fprintf(stderr, "  ... and %d more unseen comment(s) (run 'gc bd comments %s' to read all)\n", omitted, id) //nolint:errcheck // best-effort stderr
			}
		}
	}
	return block
}

// runUnseenCommentCloseGateForExtraCloseVerbs guards close aliases such as
// `gc bd done` that bypass workRecordCloseTargets in runWorkRecordCloseGate.
func runUnseenCommentCloseGateForExtraCloseVerbs(
	bdArgs []string,
	scopeRoot, cityPath string,
	cfg *config.City,
	preOpened beads.Store,
	preFetched map[string]beads.Bead,
	stderr io.Writer,
) bool {
	if !commentNoticeConfirmEnabled(cfg) {
		return false
	}
	if _, ok := commentExtraCloseTargets(bdArgs); !ok {
		return false
	}
	store := preOpened
	if store == nil {
		opened, err := openStoreAtForCityWithConfig(scopeRoot, cityPath, cfg)
		if err != nil {
			return false
		}
		store = opened
		defer func() { _ = closeBeadStoreHandle(opened) }()
	}
	return runUnseenCommentCloseGate(bdArgs, scopeRoot, cityPath, cfg, store, preFetched, stderr)
}

// runUnseenCommentCloseGateForClassDoor runs the unseen-comment close guard
// inside the by-ID coordination-class door (cmd_bd_by_id.go) when [dispatch]
// confirm = "on".
func runUnseenCommentCloseGateForClassDoor(
	door bdByIDClassDoor,
	bdArgs []string,
	preFetched map[string]beads.Bead,
	stderr io.Writer,
) bool {
	if strings.TrimSpace(door.CityPath) == "" || door.Store == nil {
		return false
	}
	cfg, loaded := lookupDispatchLoadedConfig(door.CityPath)
	if !loaded {
		var err error
		cfg, err = loadCityConfigWithoutBuiltinPackRefresh(door.CityPath, io.Discard)
		if err != nil {
			return false
		}
	}
	if !commentNoticeConfirmEnabled(cfg) {
		return false
	}
	return runUnseenCommentCloseGateBound(bdArgs, door.CityPath, door.CityPath, cfg, door.Store, preFetched, true, stderr)
}

// resolveHookClaimCommentCount populates CommentCount on gc hook --claim --json
// when [dispatch] confirm = "on", returning nil when the switch is off so
// switch-off claim JSON output is byte-identical to base.
func resolveHookClaimCommentCount(bead beads.Bead, opts hookClaimOptions, dir string) *int {
	if !commentNoticeConfirmEnabled(opts.WorkspaceConfig) || !opts.JSON || strings.TrimSpace(bead.ID) == "" {
		return nil
	}
	bdPath := ""
	cityPath := strings.TrimSpace(hookClaimEnvValue(opts.Env, "GC_CITY"))
	if cityPath == "" {
		cityPath = strings.TrimSpace(hookClaimEnvValue(opts.Env, "GC_CITY_PATH"))
	}
	if cityPath != "" {
		if pinned, err := (bdEnvOptions{cityConfig: opts.WorkspaceConfig}).workspacePinnedBdBinary(cityPath); err == nil {
			if pinned = strings.TrimSpace(pinned); filepath.IsAbs(pinned) {
				bdPath = pinned
			}
		}
	}
	if bdPath == "" {
		bdPath = lookPathInEnv(opts.Env, "bd")
	}
	if bdPath == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commentReadTimeout)
	defer cancel()
	comments, err := readBeadCommentsLive(ctx, bdPath, dir, opts.Env, bead.ID)
	if err != nil {
		return nil
	}
	n := len(comments)
	return &n
}

// preserveSkippedScopeOverdueItems carries forward previously overdue items
// whose scope was skipped in the current tick so transient rig outages do not
// clear overdue state or trigger false clear/re-overdue event churn.
func preserveSkippedScopeOverdueItems(cfg *config.City, prev dispatchHealth, hadPrev bool, curr dispatchHealth) dispatchHealth {
	if !hadPrev || len(curr.SkippedScopes) == 0 {
		return curr
	}
	skipped := make(map[string]bool, len(curr.SkippedScopes))
	for _, s := range curr.SkippedScopes {
		skipped[s] = true
	}
	present := make(map[string]bool, len(curr.Items))
	for _, item := range curr.Items {
		present[dispatchHealthItemKey(cfg, item)] = true
	}
	added := false
	for _, item := range prev.Items {
		if item.State != string(dispatchItemStateOverdue) {
			continue
		}
		key := dispatchHealthItemKey(cfg, item)
		if present[key] {
			continue
		}
		scope := dispatchHealthItemScope(cfg, item)
		if !skipped[scope] {
			continue
		}
		if item.Scope == "" {
			item.Scope = scope
		}
		curr.Items = append(curr.Items, item)
		curr.OverdueCount++
		present[key] = true
		added = true
	}
	if added {
		curr.State = dispatchHealthStateOverdue
		sort.Slice(curr.Items, func(i, j int) bool {
			if curr.Items[i].Kind != curr.Items[j].Kind {
				return curr.Items[i].Kind < curr.Items[j].Kind
			}
			si := dispatchHealthItemScope(cfg, curr.Items[i])
			sj := dispatchHealthItemScope(cfg, curr.Items[j])
			if si != sj {
				return si < sj
			}
			return curr.Items[i].ID < curr.Items[j].ID
		})
	}
	return curr
}

func dispatchHealthItemKey(cfg *config.City, item dispatchHealthItem) string {
	return item.Kind + "\x00" + dispatchHealthItemScope(cfg, item) + "\x00" + item.ID
}

func dispatchHealthItemScope(cfg *config.City, item dispatchHealthItem) string {
	if s := strings.TrimSpace(item.Scope); s != "" {
		return s
	}
	if item.Kind == "mail" {
		return "city"
	}
	if rig, _, qualified := strings.Cut(strings.TrimSpace(item.Target), "/"); qualified && rig != "" {
		return "rig " + rig
	}
	if cfg != nil {
		if rig, ok := bdRigForArg(cfg, item.ID); ok && strings.TrimSpace(rig.Name) != "" {
			return "rig " + rig.Name
		}
	}
	return "city"
}

// emitDispatchOverdueTransitions records one dispatch.overdue event when an
// item enters overdue state or clears back from overdue, preventing per-tick
// event spam while preserving transition history in the event log.
func emitDispatchOverdueTransitions(opts dispatchScanOptions, prev dispatchHealth, hadPrev bool, curr dispatchHealth) {
	if opts.Cfg == nil || !opts.Cfg.Dispatch.ConfirmEnabled() {
		return
	}
	rec := opts.Events
	if rec == nil && opts.CityPath != "" {
		rec = cliFactoryEventsRecorder(opts.CityPath, opts.Cfg)
	}
	if rec == nil {
		return
	}

	skipped := make(map[string]bool, len(curr.SkippedScopes))
	for _, s := range curr.SkippedScopes {
		skipped[s] = true
	}

	prevOverdue := make(map[string]dispatchHealthItem)
	if hadPrev {
		for _, item := range prev.Items {
			if item.State == string(dispatchItemStateOverdue) {
				prevOverdue[dispatchHealthItemKey(opts.Cfg, item)] = item
			}
		}
	}
	currOverdue := make(map[string]dispatchHealthItem)
	for _, item := range curr.Items {
		if item.State == string(dispatchItemStateOverdue) {
			key := dispatchHealthItemKey(opts.Cfg, item)
			currOverdue[key] = item
			if _, wasOverdue := prevOverdue[key]; !wasOverdue {
				rec.Record(events.Event{
					Type:    events.DispatchOverdue,
					Actor:   "dispatch",
					Subject: item.ID,
					Message: fmt.Sprintf("overdue:%s:%s", item.Kind, item.Reason),
				})
			}
		}
	}
	for key, item := range prevOverdue {
		if _, stillOverdue := currOverdue[key]; !stillOverdue {
			if skipped[dispatchHealthItemScope(opts.Cfg, item)] {
				continue
			}
			rec.Record(events.Event{
				Type:    events.DispatchOverdue,
				Actor:   "dispatch",
				Subject: item.ID,
				Message: fmt.Sprintf("cleared:%s", item.Kind),
			})
		}
	}
}

func findLiveCommentHolder(sessStore beads.Store, ticket beads.Bead) (sessionpkg.Info, bool) {
	binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
		SessionStore:  sessStore,
		ResolveHolder: true,
		Ticket:        &ticket,
	})
	if err != nil || !binding.HasHolderSession || !binding.HolderSessionLive {
		return sessionpkg.Info{}, false
	}
	return binding.HolderSession, true
}

func isLiveCommentHolder(callerInfo sessionpkg.Info, callerClaim string, claimErr error, bead beads.Bead) bool {
	ticketSession := strings.TrimSpace(bead.Metadata[beadmeta.SessionIDMetadataKey])
	if ticketSession != "" {
		return ticketSession == callerInfo.ID
	}
	if claimErr == nil && callerClaim == bead.ID && ticketOwnerMatchesSession(bead, callerInfo) {
		return true
	}
	if strings.TrimSpace(bead.Assignee) != "" && ticketOwnerMatchesSession(bead, callerInfo) {
		return true
	}
	return false
}

func readBeadCommentsLive(ctx context.Context, bdPath, dir string, env []string, beadID string) ([]bdCommentRecord, error) {
	return readBeadCommentsLiveWithFlags(ctx, bdPath, dir, env, nil, beadID)
}

func readBeadCommentsLiveWithFlags(ctx context.Context, bdPath, dir string, env, selectorFlags []string, beadID string) ([]bdCommentRecord, error) {
	if strings.TrimSpace(bdPath) == "" || strings.TrimSpace(beadID) == "" {
		return nil, fmt.Errorf("missing bd path or bead id")
	}
	cmdArgs := make([]string, 0, len(selectorFlags)+3)
	cmdArgs = append(cmdArgs, selectorFlags...)
	cmdArgs = append(cmdArgs, "comments", beadID, "--json")
	cmd := exec.CommandContext(ctx, bdPath, cmdArgs...)
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("bd comments %s --json: %w (%s)", beadID, err, strings.TrimSpace(errBuf.String()))
	}
	raw := bytes.TrimSpace(out.Bytes())
	if len(raw) == 0 {
		return nil, nil
	}
	// Strip any non-JSON preamble lines before the JSON array.
	if idx := bytes.IndexByte(raw, '['); idx > 0 {
		raw = raw[idx:]
	}
	var comments []bdCommentRecord
	if err := json.Unmarshal(raw, &comments); err != nil {
		return nil, fmt.Errorf("parsing bd comments %s: %w", beadID, err)
	}
	return comments, nil
}

func parseBdCommentAddArgs(bdArgs []string) (beadID, text, explicitAuthor string, ok bool) {
	globalVals := bdflags.GlobalValueFlags()
	globalBools := bdflags.GlobalBoolFlags()

	// Locate the `comments` subcommand skipping leading global flags.
	verbIdx := -1
	for i := 0; i < len(bdArgs); i++ {
		arg := bdArgs[i]
		if arg == "--" {
			return "", "", "", false
		}
		if strings.HasPrefix(arg, "-") {
			if strings.Contains(arg, "=") {
				if v, matched := strings.CutPrefix(arg, "--actor="); matched {
					explicitAuthor = v
				}
				continue
			}
			if arg == "--actor" && i+1 < len(bdArgs) {
				explicitAuthor = bdArgs[i+1]
				i++
				continue
			}
			if globalVals[arg] && i+1 < len(bdArgs) {
				i++
				continue
			}
			if globalBools[arg] {
				continue
			}
			continue
		}
		verbIdx = i
		break
	}
	if verbIdx < 0 || bdArgs[verbIdx] != "comments" {
		return "", "", "", false
	}

	// Scan tokens after `comments` to find `add` and parse its flags/args.
	addSeen := false
	positionalOnly := false
	var pos []string
	var filePath string
	for i := verbIdx + 1; i < len(bdArgs); i++ {
		arg := bdArgs[i]
		if positionalOnly {
			pos = append(pos, arg)
			continue
		}
		if arg == "--" {
			positionalOnly = true
			continue
		}
		if arg == "-h" || arg == "--help" {
			return "", "", "", false
		}
		if v, matched := strings.CutPrefix(arg, "--author="); matched {
			explicitAuthor = v
			continue
		}
		if v, matched := strings.CutPrefix(arg, "-a="); matched {
			explicitAuthor = v
			continue
		}
		if v, matched := strings.CutPrefix(arg, "--actor="); matched {
			if explicitAuthor == "" {
				explicitAuthor = v
			}
			continue
		}
		if v, matched := strings.CutPrefix(arg, "--file="); matched {
			filePath = v
			continue
		}
		if v, matched := strings.CutPrefix(arg, "-f="); matched {
			filePath = v
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if strings.Contains(arg, "=") {
				continue
			}
			switch arg {
			case "-a", "--author":
				if i+1 < len(bdArgs) {
					explicitAuthor = bdArgs[i+1]
					i++
				}
			case "--actor":
				if i+1 < len(bdArgs) {
					if explicitAuthor == "" {
						explicitAuthor = bdArgs[i+1]
					}
					i++
				}
			case "-f", "--file":
				if i+1 < len(bdArgs) {
					filePath = bdArgs[i+1]
					i++
				}
			default:
				if globalVals[arg] && i+1 < len(bdArgs) {
					i++
				}
			}
			continue
		}
		if !addSeen {
			if arg != "add" {
				return "", "", "", false
			}
			addSeen = true
			continue
		}
		pos = append(pos, arg)
	}
	if !addSeen || len(pos) == 0 {
		return "", "", "", false
	}
	beadID = strings.TrimSpace(pos[0])
	// Never reopen -f/--file paths (which may be FIFOs or process substitutions);
	// the comment body is read from the persisted `bd comments <id> --json` output.
	if filePath == "" && len(pos) > 1 {
		text = strings.Join(pos[1:], " ")
	}
	return beadID, text, explicitAuthor, beadID != ""
}

func bdArgsHasForceCloseFlag(bdArgs []string) bool {
	args := bdCommandFirstArgs(bdArgs)
	if len(args) == 0 {
		return false
	}
	sub := args[0]
	if sub != "close" && sub != "done" && sub != "update" {
		return false
	}
	valueFlags := bdSubcmdValueFlags(sub)
	if sub == "done" {
		valueFlags = bdSubcmdValueFlags("close")
	}
	force := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch arg {
		case "--force", "--force=true", "--force=1":
			force = true
			continue
		case "--force=false", "--force=0":
			force = false
			continue
		}
		if sub == "close" || sub == "done" {
			switch arg {
			case "-f", "-f=true", "-f=1":
				force = true
				continue
			case "-f=false", "-f=0":
				force = false
				continue
			}
		}
		if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return force
}

func bdArgsHasReadOnlyFlag(bdArgs []string) bool {
	globalVals := bdflags.GlobalValueFlags()
	readOnly := false
	for i := 0; i < len(bdArgs); i++ {
		arg := bdArgs[i]
		if arg == "--" {
			break
		}
		switch arg {
		case "--readonly", "--readonly=true", "--readonly=1":
			readOnly = true
			continue
		case "--readonly=false", "--readonly=0":
			readOnly = false
			continue
		}
		if !strings.Contains(arg, "=") && globalVals[arg] && i+1 < len(bdArgs) {
			i++
		}
	}
	return readOnly
}

func bdArgsIfStatusFlag(bdArgs []string) (string, bool) {
	args := bdCommandFirstArgs(bdArgs)
	if len(args) == 0 {
		return "", false
	}
	sub := args[0]
	valueFlags := bdSubcmdValueFlags(sub)
	var (
		val  string
		seen bool
	)
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if v, ok := strings.CutPrefix(arg, "--if-status="); ok {
			val, seen = v, true
			continue
		}
		if arg == "--if-status" {
			if i+1 < len(args) {
				i++
				val, seen = args[i], true
			}
			continue
		}
		if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return val, seen
}

func commentCloseTargets(bdArgs []string) ([]string, bool) {
	if ids, ok := workRecordCloseTargets(bdArgs); ok {
		return ids, true
	}
	return commentExtraCloseTargets(bdArgs)
}

func commentExtraCloseTargets(bdArgs []string) ([]string, bool) {
	args := bdCommandFirstArgs(bdArgs)
	if len(args) == 0 || args[0] != "done" {
		return nil, false
	}
	valueFlags := bdSubcmdValueFlags("close")
	if valueFlags == nil {
		valueFlags = bdflags.GlobalValueFlags()
	}
	var ids []string
	positional := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if positional {
			if arg != "" {
				ids = append(ids, arg)
			}
			continue
		}
		if arg == "--" {
			positional = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
				i++
			}
			continue
		}
		if arg != "" {
			ids = append(ids, arg)
		}
	}
	if len(ids) == 0 {
		return nil, false
	}
	return ids, true
}

func reconstructExecStoreTarget(scopeRoot, cityPath string, cfg *config.City) execStoreTarget {
	if cfg != nil {
		for _, rig := range cfg.Rigs {
			if strings.TrimSpace(rig.Path) == "" {
				continue
			}
			if sameCleanPath(resolveStoreScopeRoot(cityPath, rig.Path), scopeRoot) {
				return bdRigScopeTarget(cityPath, rig)
			}
		}
		if sameCleanPath(cityPath, scopeRoot) {
			return bdCityScopeTarget(cityPath, cfg)
		}
	}
	return execStoreTarget{ScopeRoot: scopeRoot, ScopeKind: "city"}
}

func commentNoticeMailProviderName(cfg *config.City) string {
	if v := strings.TrimSpace(os.Getenv("GC_MAIL")); v != "" {
		return v
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.Mail.Provider)
	}
	return ""
}

func resolveCommentNoticeSenderForCity(cityPath string, cfg *config.City, sessStore beads.Store, callerSessionID string) (mailFrom, senderSessID string) {
	callerSessionID = strings.TrimSpace(callerSessionID)
	if callerSessionID == "" {
		return "human", ""
	}
	if sessStore != nil {
		if info, err := sessionFrontDoor(sessStore).Get(callerSessionID); err == nil && !sessionBelongsToForeignCity(info, cityPath, cfg) {
			addr := strings.TrimSpace(sessionpkg.MailboxAddressFromInfo(info))
			if addr == "" {
				addr = info.ID
			}
			return addr, info.ID
		}
	}
	return "human", ""
}

func parseCommentNoticeTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func advanceNotifiedPastSkippableComments(comments []bdCommentRecord, notified int, claimedAt time.Time, holder sessionpkg.Info, ticket beads.Bead, uptoIdx int) int {
	cur := notified
	for idx := notified; idx <= uptoIdx && idx < len(comments); idx++ {
		c := comments[idx]
		isPreClaim := !claimedAt.IsZero() && func() bool {
			t := parseCommentNoticeTime(c.CreatedAt)
			return !t.IsZero() && t.Before(claimedAt)
		}()
		if idx == uptoIdx || isPreClaim || isCommentAuthoredByHolder(c.Author, holder, ticket) {
			cur = idx + 1
			continue
		}
		// Stop advancing if an earlier unnotified post-claim comment by another
		// actor is still pending delivery.
		break
	}
	return cur
}

func sessionMatchesCommentAuthor(s sessionpkg.Info, author string) bool {
	if s.ID == author {
		return true
	}
	for _, cand := range []string{
		sessionpkg.MailboxAddressFromInfo(s),
		s.Alias,
		s.Template,
		s.AgentName,
		s.SessionName,
	} {
		if strings.TrimSpace(cand) != "" && strings.EqualFold(strings.TrimSpace(cand), author) {
			return true
		}
	}
	return false
}

func commentNoticeRecoveryKey(
	cityPath, scopeRoot string,
	cfg *config.City,
	workStore, cityStore beads.Store,
	holder sessionpkg.Info,
	ticket beads.Bead,
	commentKey string,
) string {
	scope := ""
	if scopeRoot != "" && !sameCleanPath(scopeRoot, cityPath) {
		if rig := rigNameForStoreDir(cfg, cityPath, scopeRoot); rig != "" {
			scope = "rig:" + rig
		} else {
			scope = canonicalizeDispatchScopePath(scopeRoot)
		}
	} else if workStore != nil && cityStore != nil && workStore != cityStore {
		if bdStore, ok := unwrapDispatchStore(workStore).(*beads.BdStore); ok {
			if dir := bdStore.Dir(); dir != "" && !sameCleanPath(dir, cityPath) {
				if rig := rigNameForStoreDir(cfg, cityPath, dir); rig != "" {
					scope = "rig:" + rig
				} else {
					scope = canonicalizeDispatchScopePath(dir)
				}
			}
		}
		if scope == "" && cfg != nil {
			for _, candidate := range []string{
				holder.Template,
				holder.Alias,
				holder.AgentName,
				ticket.Assignee,
				ticket.Metadata[beadmeta.RoutedToMetadataKey],
			} {
				if rig, _, qualified := strings.Cut(strings.TrimSpace(candidate), "/"); qualified && rig != "" {
					for _, r := range cfg.Rigs {
						if r.Name == rig {
							scope = "rig:" + rig
							break
						}
					}
					if scope != "" {
						break
					}
				}
			}
		}
		if scope == "" {
			scope = fmt.Sprintf("store:%p", unwrapDispatchStore(workStore))
		}
	}
	if scope == "" {
		return fmt.Sprintf("comment:%s:%s", ticket.ID, commentKey)
	}
	return fmt.Sprintf("comment:%s:%s:%s", scope, ticket.ID, commentKey)
}

func formatCommentNoticeBody(mailFrom, author, rawText string) string {
	author = strings.TrimSpace(author)
	if author == "" || strings.EqualFold(author, strings.TrimSpace(mailFrom)) {
		return rawText
	}
	if strings.EqualFold(mailFrom, "human") && strings.EqualFold(author, "human") {
		return rawText
	}
	if rawText == "" {
		return fmt.Sprintf("[comment by %s]", author)
	}
	return fmt.Sprintf("[comment by %s]\n\n%s", author, rawText)
}

func holderCommentsShown(bead beads.Bead, holderSessionID string) int {
	shownSess := strings.TrimSpace(bead.Metadata[beadmeta.CommentsShownSessionMetadataKey])
	if shownSess != "" && holderSessionID != "" && shownSess != holderSessionID {
		return 0
	}
	return parseNonNegativeInt(bead.Metadata[beadmeta.CommentsShownMetadataKey])
}

func sanitizeTerminalCommentText(s string) string {
	if s == "" {
		return ""
	}
	s = ansiOSCPattern.ReplaceAllString(s, "")
	s = ansiCSIPattern.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isCommentAuthoredByHolder(author string, holder sessionpkg.Info, bead beads.Bead) bool {
	a := strings.TrimSpace(author)
	if a == "" {
		return false
	}
	candidates := []string{
		holder.ID,
		holder.SessionName,
		holder.Alias,
		bead.Assignee,
	}
	if strings.TrimSpace(holder.Alias) == "" {
		candidates = append(candidates, holder.Template)
	}
	for _, c := range candidates {
		if c = strings.TrimSpace(c); c != "" && strings.EqualFold(a, c) {
			return true
		}
	}
	return false
}

func commentFirstLine(text string) string {
	cleaned := sanitizeTerminalCommentText(text)
	for _, line := range strings.Split(strings.ReplaceAll(cleaned, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			runes := []rune(trimmed)
			if len(runes) > 120 {
				return string(runes[:120])
			}
			return trimmed
		}
	}
	return ""
}

func formatCommentTimeShort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown"
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC().Format("15:04Z")
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC().Format("15:04Z")
	}
	return raw
}

func formatCommentRefusalTimestamps(comments []bdCommentRecord) string {
	parts := make([]string, 0, len(comments))
	for _, c := range comments {
		parts = append(parts, formatCommentTimeShort(c.CreatedAt))
	}
	return strings.Join(parts, ", ")
}

func parseNonNegativeInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func sameCleanPath(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func lookPathInEnv(env []string, name string) string {
	pathVal := hookClaimEnvValue(env, "PATH")
	if pathVal == "" {
		p, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		return p
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

// newBoundMailNudgeFunc builds a nudgeFunc bound strictly to an already-resolved
// cityPath, city config, city store, and target session Info so cross-city calls
// (e.g. `gc bd --city /path/to/B comments add ...` invoked from city A) can never
// re-resolve a shared alias in the ambient city.
func newBoundMailNudgeFunc(
	cityPath string,
	cfg *config.City,
	cityStore beads.Store,
	holder sessionpkg.Info,
	sender string,
) nudgeFunc {
	return func(_, messageID string) error {
		if strings.TrimSpace(cityPath) == "" || strings.TrimSpace(holder.ID) == "" {
			return fmt.Errorf("missing target city or session for bound mail notify")
		}
		target := resolveNudgeTargetFromSessionInfo(cityPath, cfg, holder)
		ctx := sessionProviderContextForCity(cfg, cityPath, os.Getenv("GC_SESSION"))
		var sessionBeads *sessionBeadSnapshot
		if cityStore != nil {
			sessStore := cliSessionStore(cityStore, cfg, cityPath)
			if infos, listErr := sessionpkg.NewStore(beads.SessionStore{Store: sessStore}).ListLabeledSessionInfosUnfiltered(); listErr == nil {
				sessionBeads = newSessionBeadSnapshotFromInfos(infos)
			}
		} else {
			sessionBeads = loadProviderSessionSnapshot(ctx)
		}
		sp, err := resolveSessionTransportProvider(ctx, sessionBeads)
		if err != nil {
			return err
		}
		store := cityStore
		if store == nil {
			opened, openErr := openNudgeBeadStoreErr(cityPath)
			if openErr != nil {
				return openErr
			}
			if opened.Store == nil {
				return fmt.Errorf("opening the nudge store for %q returned no store", target.agentKey())
			}
			store = opened.Store
			defer func() { _ = closeBeadStoreHandle(opened.Store) }()
		}
		return sendBoundMailNotifyWithWorker(target, store, sp, sender, messageID)
	}
}

func sendBoundMailNotifyWithWorker(target nudgeTarget, store beads.Store, sp runtime.Provider, sender, messageID string) error {
	item := mailReminderItem(target, sender, messageID, time.Now())
	sessStore := cliSessionStore(store, target.cfg, target.cityPath)
	obs, err := workerObserveNudgeTarget(target, sessStore, sp)
	if err != nil {
		return err
	}
	if obs.Running {
		var landed bool
		item, landed, err = deliverLiveMailReminder(context.Background(), target, sessStore, sp, item)
		if err != nil {
			return err
		}
		if landed {
			var sessFront *sessionpkg.Store
			if store != nil {
				sessFront = sessionFrontDoor(sessStore)
			}
			stampLastNudgeDeliveredAt(sessFront, target.sessionID, time.Now())
			return nil
		}
	}
	if !obs.Running && canRequestManagedNudgeWake(target, store) {
		if err := enqueueManagedNudgeThenWake(target, store, item); err != nil {
			return err
		}
		if err := nudgePokeController(target.cityPath); err != nil {
			if nudgeWarningWriter != nil {
				fmt.Fprintf(nudgeWarningWriter, "gc mail notify: warning: poke failed after managed wake: %v\n", err) //nolint:errcheck
			}
		}
		return nil
	}
	var enqueueErr error
	if store != nil {
		enqueueErr = enqueueQueuedNudgeWithStore(target.cityPath, beads.NudgesStore{Store: store}, item)
	} else {
		enqueueErr = enqueueQueuedNudge(target.cityPath, item)
	}
	if enqueueErr != nil {
		return errors.Join(enqueueErr, releaseLiveNudgeReservation(target, sp, item.ID))
	}
	if obs.Running {
		maybeStartNudgePoller(target)
	}
	return nil
}
