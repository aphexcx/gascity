package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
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

const commentReadTimeout = 10 * time.Second

var commentNoticeNudgeFactory = newMailNudgeFunc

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
	workStore := guardStore
	if workStore == nil {
		opened, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg)
		if err != nil {
			return
		}
		workStore = opened
		defer func() { _ = closeBeadStoreHandle(opened) }()
	}
	ticket, err := liveBeadRead(workStore, beadID)
	if err != nil {
		return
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
	holder, hasHolder := findLiveCommentHolder(sessStore, ticket)
	if !hasHolder {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), commentReadTimeout)
	defer cancel()
	comments, err := readBeadCommentsLive(ctx, bdPath, target.ScopeRoot, env, beadID)
	if err != nil || len(comments) == 0 {
		return
	}

	callerSessionID := commentCallerSessionID(env)
	if callerSessionID != "" && callerSessionID == holder.ID {
		// Holder's own comment (judged by GC_SESSION_ID, regardless of
		// BEADS_ACTOR): send no notice, and if no earlier comment was unseen,
		// advance gc.comments_shown so the holder's own comment does not trip
		// its own close guard.
		shown := parseNonNegativeInt(ticket.Metadata[beadmeta.CommentsShownMetadataKey])
		if shown == len(comments)-1 {
			_ = workStore.SetMetadata(beadID, beadmeta.CommentsShownMetadataKey, strconv.Itoa(len(comments)))
		}
		return
	}

	deliverCommentNotice(cityPath, cfg, workStore, cityStore, sessStore, ticket, holder, comments, callerSessionID, explicitAuthor, argText, env, stderr)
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
	_ io.Writer,
) {
	total := len(comments)
	if total == 0 {
		return
	}
	notified := parseNonNegativeInt(ticket.Metadata[beadmeta.CommentsNotifiedMetadataKey])
	if notified >= total {
		return
	}

	last := comments[total-1]
	author := strings.TrimSpace(last.Author)
	if author == "" {
		author = strings.TrimSpace(explicitAuthor)
	}
	if author == "" {
		author = strings.TrimSpace(hookClaimEnvValue(env, "BEADS_ACTOR"))
	}
	if author == "" {
		author = "human"
	}

	body := last.Text
	if body == "" {
		body = argText
	}
	firstLine := commentFirstLine(body)
	subject := fmt.Sprintf("COMMENT on %s (%d of %d)", ticket.ID, total, total)
	if firstLine != "" {
		subject = fmt.Sprintf("COMMENT on %s (%d of %d): %s", ticket.ID, total, total, firstLine)
	}

	holderAddr := sessionpkg.MailboxAddressFromInfo(holder)
	if holderAddr == "" {
		holderAddr = holder.ID
	}

	mailStore := cliMailStore(cityStore, cfg, cityPath).Store
	if mailStore == nil {
		return
	}
	mp := beadmail.New(mailStore)

	commentKey := strings.TrimSpace(string(last.ID))
	if commentKey == "" {
		commentKey = strconv.Itoa(total)
	}
	dedupKey := fmt.Sprintf("comment:%s:%s", ticket.ID, commentKey)

	msg, suppressed, err := mp.SendDeduped(author, holderAddr, subject, body, dedupKey)
	if err != nil {
		return
	}

	now := time.Now().UTC()
	if !suppressed {
		meta := map[string]string{
			mailNotifyMetadataKey:        "true",
			mailSentAtMetadataKey:        now.Format(time.RFC3339),
			mailReaderSessionMetadataKey: holder.ID,
			mailReaderTicketMetadataKey:  ticket.ID,
		}
		if callerSessionID != "" {
			meta[mailSenderSessionMetadataKey] = callerSessionID
			if senderTicket := resolveSessionCurrentTicket(sessStore, callerSessionID); senderTicket != "" {
				meta[mailSenderTicketMetadataKey] = senderTicket
			}
		}
		_ = mailStore.SetMetadataBatch(msg.ID, meta)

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
			Actor:     author,
			Subject:   ticket.ID,
			Message:   fmt.Sprintf("comment %d of %d", total, total),
			SessionID: callerSessionID,
		})

		notice := msg
		notice.To = holderAddr
		nf := commentNoticeNudgeFactory(author)
		notifiedTurn := notifyStoredMail(notice, nf, nil, "gc bd comments add", io.Discard)
		if notifiedTurn && msg.ID != "" {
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

	_ = workStore.SetMetadata(ticket.ID, beadmeta.CommentsNotifiedMetadataKey, strconv.Itoa(total))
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
	if !commentNoticeConfirmEnabled(cfg) || store == nil {
		return false
	}
	if bdArgsHasForceCloseFlag(bdArgs) {
		return false
	}
	callerSessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if callerSessionID == "" {
		return false
	}
	ids, ok := workRecordCloseTargets(bdArgs)
	if !ok || len(ids) == 0 {
		return false
	}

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
	front := sessionFrontDoor(sessStore)
	callerInfo, err := front.Get(callerSessionID)
	if err != nil || !dispatchSessionIsLive(callerInfo) {
		return false
	}
	callerClaim, claimErr := front.CurrentClaimBeadID(callerInfo.ID)
	callerClaim = strings.TrimSpace(callerClaim)

	var (
		bdPath    string
		bdEnv     []string
		bdReady   bool
		bdErrored bool
		block     bool
	)
	ensureBd := func() bool {
		if bdReady {
			return true
		}
		if bdErrored {
			return false
		}
		opts := bdEnvOptions{cityConfig: cfg}
		resolvedPath, pathErr := opts.resolveBdBinaryForScope(cityPath, scopeRoot)
		if pathErr != nil {
			bdErrored = true
			return false
		}
		target := execStoreTarget{ScopeRoot: scopeRoot}
		resolvedEnv, envErr := bdCommandEnvWithOptions(cityPath, cfg, target, opts)
		if envErr != nil {
			bdErrored = true
			return false
		}
		bdPath = resolvedPath
		bdEnv = resolvedEnv
		bdReady = true
		return true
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
		if !strings.EqualFold(strings.TrimSpace(bead.Status), "in_progress") {
			continue
		}
		isHolder := (claimErr == nil && callerClaim == bead.ID) ||
			(callerClaim == "" && (strings.TrimSpace(bead.Metadata[beadmeta.SessionIDMetadataKey]) == callerInfo.ID || strings.TrimSpace(bead.Assignee) == callerInfo.ID))
		if !isHolder {
			continue
		}
		if !ensureBd() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), commentReadTimeout)
		comments, readErr := readBeadCommentsLive(ctx, bdPath, scopeRoot, bdEnv, id)
		cancel()
		if readErr != nil || len(comments) == 0 {
			continue
		}

		total := len(comments)
		shown := parseNonNegativeInt(bead.Metadata[beadmeta.CommentsShownMetadataKey])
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

		tsSummary := formatCommentRefusalTimestamps(unseen)
		noun := "comments"
		if len(unseen) == 1 {
			noun = "comment"
		}
		fmt.Fprintf(stderr, "not closed: %d %s on %s you have not been shown (%s)\n", len(unseen), noun, id, tsSummary) //nolint:errcheck // best-effort stderr
		for _, c := range unseen {
			author := strings.TrimSpace(c.Author)
			if author == "" {
				author = "unknown"
			}
			fmt.Fprintf(stderr, "  [%s] %s: %s\n", formatCommentTimeShort(c.CreatedAt), author, c.Text) //nolint:errcheck // best-effort stderr
		}

		// Record the shown count so the next close passes; only refuse if the
		// stamp succeeded so a lane can never be stuck unable to close.
		if err := store.SetMetadata(id, beadmeta.CommentsShownMetadataKey, strconv.Itoa(total)); err == nil {
			block = true
		}
	}
	return block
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

	prevOverdue := make(map[string]dispatchHealthItem)
	if hadPrev {
		for _, item := range prev.Items {
			if item.State == string(dispatchItemStateOverdue) {
				prevOverdue[item.Kind+":"+item.ID] = item
			}
		}
	}
	currOverdue := make(map[string]dispatchHealthItem)
	for _, item := range curr.Items {
		if item.State == string(dispatchItemStateOverdue) {
			key := item.Kind + ":" + item.ID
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
	if sessStore == nil || strings.TrimSpace(ticket.ID) == "" {
		return sessionpkg.Info{}, false
	}
	front := sessionFrontDoor(sessStore)
	sessions, err := front.List("", "")
	if err != nil {
		return sessionpkg.Info{}, false
	}
	var fallback sessionpkg.Info
	hasFallback := false
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) {
			continue
		}
		claimed, err := front.CurrentClaimBeadID(s.ID)
		if err == nil && strings.TrimSpace(claimed) == ticket.ID {
			return s, true
		}
		if !hasFallback && strings.TrimSpace(claimed) == "" &&
			(strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey]) == s.ID || strings.TrimSpace(ticket.Assignee) == s.ID) {
			fallback = s
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

func readBeadCommentsLive(ctx context.Context, bdPath, dir string, env []string, beadID string) ([]bdCommentRecord, error) {
	if strings.TrimSpace(bdPath) == "" || strings.TrimSpace(beadID) == "" {
		return nil, fmt.Errorf("missing bd path or bead id")
	}
	cmd := exec.CommandContext(ctx, bdPath, "comments", beadID, "--json")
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
	if filePath != "" {
		if data, err := os.ReadFile(filePath); err == nil {
			text = strings.TrimRight(string(data), "\r\n")
		}
	} else if len(pos) > 1 {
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
	if sub != "close" && sub != "update" {
		return false
	}
	valueFlags := bdSubcmdValueFlags(sub)
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--force" || arg == "--force=true" {
			return true
		}
		if sub == "close" && (arg == "-f" || arg == "-f=true") {
			return true
		}
		if !strings.Contains(arg, "=") && valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return false
}

func commentCallerSessionID(env []string) string {
	if v := strings.TrimSpace(hookClaimEnvValue(env, "GC_SESSION_ID")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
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
		holder.Template,
		bead.Assignee,
	}
	for _, c := range candidates {
		if c = strings.TrimSpace(c); c != "" && strings.EqualFold(a, c) {
			return true
		}
	}
	return false
}

func commentFirstLine(text string) string {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			if len(trimmed) > 120 {
				return trimmed[:120]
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
