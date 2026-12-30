package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func commentNoticeConfirmEnabled(cfg *config.City) bool {
	return cfg != nil && cfg.Dispatch.ConfirmEnabled()
}

// commentAdd follows one `gc bd comments add` (or `gc bd comment`) from before
// bd runs until the ticket's holder has been told of it.
type commentAdd struct {
	ledger  *commentLedger
	request bdCommentRequest
	before  map[bdCommentID]bool // the comments bd had before the add, nil when unread
	output  bytes.Buffer         // what bd printed, when the caller asked for JSON
}

// watchCommentAdd returns the follower of a bd invocation that adds a comment,
// and nil, on which every method is a no-op, for any other. bd names the
// comment it saved only in its JSON output. For its text output the comments
// already there are read first, so the new one can be told from them and from
// one another session adds at the same moment.
func (l *commentLedger) watchCommentAdd(bdArgs []string) *commentAdd {
	if l == nil {
		return nil
	}
	request, ok := parseBdCommentRequest(bdArgs)
	if !ok {
		return nil
	}
	add := &commentAdd{ledger: l, request: request}
	if request.json {
		return add
	}
	if existing, err := l.comments(request.ticketID); err == nil {
		add.before = map[bdCommentID]bool{}
		for _, c := range existing {
			add.before[c.ID] = true
		}
	}
	return add
}

// savedOutput is where bd's stdout is copied for finish, nil for nowhere.
func (a *commentAdd) savedOutput() io.Writer {
	if a == nil || !a.request.json {
		return nil
	}
	return &a.output
}

// finish runs after bd. The comment is saved by then, so nothing here changes
// the command's exit code: what fails is said on stderr, beside what succeeded.
func (a *commentAdd) finish(bdCode int, stderr io.Writer) {
	if a == nil || bdCode != 0 {
		return
	}
	if err := a.tellHolders(stderr); err != nil {
		fmt.Fprintf(stderr, "gc bd: the comment on %s is saved, but the session that holds the ticket may not have been told: %s\n", a.request.ticketID, terminalSafe(err.Error())) //nolint:errcheck // best-effort stderr
	}
}

func (a *commentAdd) tellHolders(stderr io.Writer) error {
	saved, all, err := a.savedComments()
	if err != nil {
		return err
	}
	ticketID := firstNonEmpty(saved[0].IssueID, a.request.ticketID)
	ticket, err := a.ledger.ticket(ticketID)
	if err != nil {
		ticket.setOwed = a.ledger.setOn(ticketID)
	} else if !ticket.inProgress() {
		return nil
	}
	caller := commentCallerSessionID(a.ledger.cityPath)
	keep := func(cause error) error {
		for _, c := range saved {
			cause = ticket.keepOwed(c.ID, caller, cause)
		}
		return cause
	}
	if err != nil {
		return keep(err)
	}
	if err := a.ledger.city.byLabel(ticket.Bead); err != nil {
		return noNoticeElsewhere(err) // whatever the session records would say
	}
	cityStore, front, release, err := openCommentSessions(a.ledger.cityPath, a.ledger.cfg)
	if err != nil {
		return keep(err)
	}
	defer release()
	holders, err := a.ledger.holders(front, ticket.Bead)
	var elsewhere *heldElsewhereError
	if errors.As(err, &elsewhere) {
		return err // nothing is kept either: this city has nobody to send it to
	}
	if err != nil {
		return keep(err)
	}
	if len(holders) == 0 {
		return nil
	}
	if caller != "" && holderIndex(holders, caller) >= 0 {
		if len(saved) > 1 {
			return nil // another add landed beside this one: the close guard shows the holder both
		}
		if err := ticket.markShown(caller, saved); err != nil {
			fmt.Fprintf(stderr, "gc bd: could not record that you wrote this comment, so your first close of %s will show it to you: %s\n", ticket.ID, terminalSafe(err.Error())) //nolint:errcheck // best-effort stderr
		}
		return nil
	}
	notices := commentNotices{ledger: a.ledger, cityStore: cityStore, front: front, ticket: ticket, holders: holders, all: all, stderr: stderr}
	var failed error
	for _, c := range saved {
		if err := notices.send(c, caller); err != nil {
			failed = errors.Join(failed, ticket.keepOwed(c.ID, caller, err))
		}
	}
	return errors.Join(failed, notices.sendOwed(saved))
}

// savedComments returns what this add saved, and every comment on the ticket.
// It is one comment unless two adds by one author landed together and nothing
// tells them apart; each is then treated as saved, and the mail's key keeps a
// holder from being told of one twice.
func (a *commentAdd) savedComments() (saved, all []bdComment, err error) {
	if a.request.json {
		c, err := decodeSavedComment(a.output.Bytes())
		if err != nil {
			return nil, nil, err
		}
		all, err = a.ledger.comments(firstNonEmpty(c.IssueID, a.request.ticketID))
		if err != nil {
			all = nil // the notice then goes without its "n of m"
		}
		return []bdComment{c}, all, nil
	}
	all, err = a.ledger.comments(a.request.ticketID)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range all {
		if !a.before[c.ID] {
			saved = append(saved, c)
		}
	}
	saved = a.request.narrow(saved, a.ledger.env["BEADS_ACTOR"])
	if a.before == nil && len(saved) > 1 {
		saved = saved[len(saved)-1:]
	}
	if len(saved) == 0 {
		return nil, nil, errors.New("bd does not list the comment it just saved")
	}
	return saved, all, nil
}

func decodeSavedComment(out []byte) (bdComment, error) {
	var printed struct {
		bdComment
		Data *bdComment `json:"data"` // bd's opt-in JSON envelope
	}
	start := bytes.IndexByte(out, '{')
	if start < 0 {
		return bdComment{}, errors.New("bd printed no JSON for the comment it saved")
	}
	if err := json.NewDecoder(bytes.NewReader(out[start:])).Decode(&printed); err != nil {
		return bdComment{}, fmt.Errorf("reading the comment bd saved: %w", err)
	}
	c := printed.bdComment
	if printed.Data != nil {
		c = *printed.Data
	}
	if c.ID == "" {
		return bdComment{}, errors.New("bd named no ID for the comment it saved")
	}
	return c, nil
}

// bdCommentRequest is what a bd argv says about the comment it adds.
type bdCommentRequest struct {
	ticketID string
	author   string
	text     string
	textRead bool // the text is not in the argv: bd reads it from a file or stdin
	json     bool
}

// narrow keeps the comments that can be this request's, by the author and the
// text it names. A field the argv does not settle narrows nothing.
func (r bdCommentRequest) narrow(comments []bdComment, actor string) []bdComment {
	if len(comments) < 2 {
		return comments
	}
	author := strings.TrimSpace(firstNonEmpty(r.author, actor))
	var out []bdComment
	for _, c := range comments {
		if author != "" && strings.TrimSpace(c.Author) != author {
			continue
		}
		if !r.textRead && strings.TrimSpace(c.Text) != strings.TrimSpace(r.text) {
			continue
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return comments
	}
	return out
}

// parseBdCommentRequest reads an argv that adds a comment: `comments add ID
// text...` or its short form `comment ID text...`. A file the argv names is
// never opened: it may be a pipe bd is the one reader of.
func parseBdCommentRequest(bdArgs []string) (bdCommentRequest, bool) {
	verb, args, ok := bdVerbOf(bdArgs)
	if !ok || (verb != "comment" && verb != "comments add") {
		return bdCommentRequest{}, false
	}
	var request bdCommentRequest
	actor, help := "", false
	positional := walkBdArgs(args, bdValueFlagsOf(verb), func(name, value string) {
		switch name {
		case "--author", "-a":
			request.author = value
		case "--actor":
			actor = value
		case "--file", "-f":
			request.textRead = true
		case "--stdin":
			request.textRead = request.textRead || flagIsOn(value)
		case "--json":
			request.json = flagIsOn(value)
		case "--format":
			request.json = strings.EqualFold(value, "json")
		case "--help", "-h":
			help = flagIsOn(value)
		}
	})
	if help || len(positional) == 0 || strings.TrimSpace(positional[0]) == "" {
		return bdCommentRequest{}, false
	}
	request.ticketID = strings.TrimSpace(positional[0])
	request.text = strings.Join(positional[1:], " ")
	request.author = firstNonEmpty(request.author, actor)
	return request, true
}

// commentNotices tells the live holders of one ticket about comments on it.
type commentNotices struct {
	ledger    *commentLedger
	cityStore beads.Store
	front     *sessionpkg.Store
	ticket    commentTicket
	holders   []sessionpkg.Info
	all       []bdComment // every comment on the ticket, for "n of m"
	stderr    io.Writer
}

// send mails one comment to every holder, with notify. It is safe to repeat:
// the mail's key names the comment, so a holder has one mail for it.
func (n commentNotices) send(c bdComment, senderSession string) error {
	var failed error
	for _, holder := range n.holders {
		if err := n.sendTo(holder, c, senderSession); err != nil {
			failed = errors.Join(failed, fmt.Errorf("mailing %s: %w", holder.ID, err))
		}
	}
	return failed
}

func (n commentNotices) sendTo(holder sessionpkg.Info, c bdComment, senderSession string) error {
	cfg, cityPath := n.ledger.cfg, n.ledger.cityPath
	mailStore := cliMailStore(n.cityStore, cfg, cityPath).Store
	if mailStore == nil {
		return errors.New("the city has no mail store")
	}
	sessStore := cliSessionStore(n.cityStore, cfg, cityPath)

	// A reply goes to the session that ran the command, and that same session
	// is the one a confirmation is tracked for. The comment's author is only a
	// name, so it is shown and never resolved to an address.
	from, byline := "human", ""
	author := strings.Join(strings.Fields(terminalSafe(c.Author)), " ")
	sender, err := n.front.Get(senderSession)
	switch {
	case senderSession != "" && err == nil:
		from = sender.ID
		if author != "" && !slices.Contains(sessionpkg.AssigneeIdentities(sender), author) {
			byline = " by " + author
		}
	case senderSession != "" && !errors.Is(err, beads.ErrNotFound) && !errors.Is(err, sessionpkg.ErrSessionNotFound):
		return fmt.Errorf("reading the sender's session: %w", err)
	default:
		senderSession = ""
		if author != "" && author != from {
			byline = " by " + author
		}
	}
	subject := "COMMENT on " + n.ticket.ID
	if i := slices.IndexFunc(n.all, func(o bdComment) bool { return o.ID == c.ID }); i >= 0 {
		subject += fmt.Sprintf(" (%d of %d)", i+1, len(n.all))
	}
	subject += byline
	if line := commentFirstLine(terminalSafe(c.Text)); line != "" {
		subject += ": " + line
	}

	// To the holder's session by ID: its name can have been another session's,
	// which still reads the mail for it. A notice an earlier gc stored under the
	// name is found by the same key.
	to := firstNonEmpty(sessionpkg.MailboxAddressFromInfo(holder), holder.ID)
	key := fmt.Sprintf("comment:%s:%s", n.ticket.ID, c.ID)
	msg, existed, err := beadmail.NewWithStores(mailStore, sessStore).SendDedupedIncludingArchived(from, holder.ID, subject, c.Text, key)
	if err != nil {
		return err
	}
	if existed {
		stored, err := mailStore.Get(msg.ID)
		if err != nil {
			return err
		}
		if stored.Metadata[mailNotifyMetadataKey] == "true" {
			return nil // an earlier run finished this one
		}
	}
	meta := map[string]string{
		mailNotifyMetadataKey:        "true",
		mailSentAtMetadataKey:        time.Now().UTC().Format(time.RFC3339),
		mailReaderSessionMetadataKey: holder.ID,
		mailReaderTicketMetadataKey:  n.ticket.ID,
		mail.ToSessionIDMetadataKey:  holder.ID,
		mail.ToDisplayMetadataKey:    to,
	}
	if senderSession != "" {
		meta[mailSenderSessionMetadataKey] = senderSession
		if held := resolveSessionCurrentTicket(sessStore, senderSession); held != "" {
			meta[mailSenderTicketMetadataKey] = held
		}
	}
	if err := mailStore.SetMetadataBatch(msg.ID, meta); err != nil {
		return fmt.Errorf("marking mail %s for notify: %w", msg.ID, err)
	}

	msg.To, msg.ToSessionID = to, holder.ID // as the stored message now reads
	rec := cliFactoryEventsRecorder(cityPath, cfg)
	rec.Record(events.Event{
		Type:    events.MailSent,
		Actor:   msg.From,
		Subject: msg.ID,
		Message: to,
		Payload: mailEventPayload(&msg),
	})
	rec.Record(events.Event{
		Type:      events.BeadCommented,
		Actor:     firstNonEmpty(author, from),
		Subject:   n.ticket.ID,
		Message:   "comment " + string(c.ID),
		SessionID: senderSession,
	})

	if err := commentNoticeWake(cityPath, cfg, holder, msg.From, msg.ID); err != nil {
		// The mail is stored and marked for notify, so the dispatch check
		// follows it up from here like any other.
		fmt.Fprintf(n.stderr, "gc bd: %s has mail %s about the comment on %s, but could not be woken for it: %s\n", holder.ID, msg.ID, n.ticket.ID, terminalSafe(err.Error())) //nolint:errcheck // best-effort stderr
		return nil
	}
	// The holder may have read its mail while the wake was under way.
	if err := recordMailAttempt(mailStore, msg.ID, mailAttempt{
		Session:     holder.ID,
		Incarnation: strings.TrimSpace(holder.ContinuationEpoch),
		At:          time.Now().UTC().Format(time.RFC3339),
		How:         mailAttemptNotify,
	}); err != nil {
		fmt.Fprintf(n.stderr, "gc bd: could not record the wake for mail %s: %s\n", msg.ID, terminalSafe(err.Error())) //nolint:errcheck // best-effort stderr
	}
	return nil
}

// commentNoticeWake asks for a turn of the session a notice was mailed to. The
// session and its city are the ones the ticket was read in: resolving the
// mailbox name again would use the city of the shell the command ran in, where
// the same name can be another session's.
var commentNoticeWake = wakeCommentHolder

func wakeCommentHolder(cityPath string, cfg *config.City, holder sessionpkg.Info, sender, messageID string) error {
	once := &nudgeLockPatience{} // no later dispatch check asks for a notice's turn again
	return askMailTurnInCity(cityPath, cfg, sender, messageID, once, func(beads.Store, runtime.Provider) (nudgeTarget, error) {
		return resolveNudgeTargetFromSessionInfo(cityPath, cfg, holder), nil
	})
}

// askMailTurnInCity asks for the turn the stored mail messageID wants, in the
// city the caller names and not the one its shell is in. recipient answers from
// that city's session records and runtime. A caller that asks again by itself
// passes no patience.
func askMailTurnInCity(cityPath string, cfg *config.City, sender, messageID string, patience *nudgeLockPatience, recipient func(beads.Store, runtime.Provider) (nudgeTarget, error)) error {
	store, opened, err := openNudgeBeadStoreOwned(cityPath)
	if err != nil {
		return err
	}
	defer func() { _ = closeBeadStoreHandle(opened) }()
	if store.Store == nil {
		return errors.New("the city has no nudge store")
	}
	sp, err := newSessionProviderForCity(cfg, cityPath)
	if err != nil {
		return err
	}
	target, err := recipient(cliSessionStore(store.Store, cfg, cityPath), sp)
	if err != nil {
		return err
	}
	return sendMailNotifyWithWorkerPatiently(target, store.Store, sp, sender, messageID, patience)
}

// pendingCommentNotice is the value of one gc.comment_notice_pending.* key: a
// comment whose notice could not be sent. Each has a key of its own, so two
// commands that fail at once do not overwrite each other's.
type pendingCommentNotice struct {
	Comment bdCommentID `json:"comment"`
	Sender  string      `json:"sender,omitempty"`
}

var notInMetadataKey = regexp.MustCompile(`[^a-zA-Z0-9_]`)

func pendingCommentNoticeKey(id bdCommentID) string {
	return beadmeta.CommentNoticePendingMetadataPrefix + notInMetadataKey.ReplaceAllString(string(id), "_")
}

// keepOwed records a notice that could not be sent, for the next comment on the
// ticket or the next dispatch check to send, and returns what the caller is
// told.
func (t commentTicket) keepOwed(id bdCommentID, sender string, cause error) error {
	raw, err := json.Marshal(pendingCommentNotice{Comment: id, Sender: sender})
	if err == nil {
		err = t.setOwed(pendingCommentNoticeKey(id), string(raw))
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("and the notice could not be kept for a later try: %w", err))
	}
	return fmt.Errorf("%w; gc tries again at the next comment on the ticket and at each dispatch check", cause)
}

// sendOwed sends the notices earlier commands could not, except for the comments
// in handled, and clears the record of each one sent.
func (n commentNotices) sendOwed(handled []bdComment) error {
	var failed error
	for _, key := range slices.Sorted(maps.Keys(n.ticket.owed)) {
		if !isPendingCommentNotice(key, n.ticket.owed[key]) {
			continue
		}
		var pending pendingCommentNotice
		if err := json.Unmarshal([]byte(n.ticket.owed[key]), &pending); err != nil {
			failed = errors.Join(failed, fmt.Errorf("reading %s on %s: %w", key, n.ticket.ID, err))
			continue
		}
		sameID := func(c bdComment) bool { return c.ID == pending.Comment }
		if slices.ContainsFunc(handled, sameID) {
			continue
		}
		if n.all == nil {
			all, err := n.ledger.comments(n.ticket.ID)
			if err != nil {
				return errors.Join(failed, err)
			}
			n.all = all
		}
		// A comment that is gone, or that the holder wrote before it took the
		// ticket, has nobody left to tell.
		if i := slices.IndexFunc(n.all, sameID); i >= 0 && holderIndex(n.holders, pending.Sender) < 0 {
			if err := n.send(n.all[i], pending.Sender); err != nil {
				failed = errors.Join(failed, fmt.Errorf("comment %s: %w", pending.Comment, err))
				continue
			}
		}
		if err := n.ticket.setOwed(key, ""); err != nil {
			failed = errors.Join(failed, fmt.Errorf("clearing %s on %s: %w", key, n.ticket.ID, err))
		}
	}
	return failed
}

// dropOwed clears the notices still owed on a ticket that has closed.
func (t commentTicket) dropOwed() error {
	var failed error
	for _, key := range slices.Sorted(maps.Keys(t.owed)) {
		if isPendingCommentNotice(key, t.owed[key]) {
			failed = errors.Join(failed, t.setOwed(key, ""))
		}
	}
	return failed
}

func isPendingCommentNotice(key, value string) bool {
	return strings.HasPrefix(key, beadmeta.CommentNoticePendingMetadataPrefix) && strings.TrimSpace(value) != ""
}

// pendingCommentTicket is a ticket the dispatch check read that still owes its
// holder a notice.
type pendingCommentTicket struct {
	target execStoreTarget
	bead   beads.Bead
}

// collectPendingCommentNotices returns a visitor for the work the dispatch
// check reads anyway, so finding the owed notices costs no read of its own.
func collectPendingCommentNotices(opts dispatchScanOptions, owed *[]pendingCommentTicket) func(beads.Store, beads.Bead) {
	return func(store beads.Store, b beads.Bead) {
		for key, value := range b.Metadata {
			if !isPendingCommentNotice(key, value) {
				continue
			}
			target := bdCityScopeTarget(opts.CityPath, opts.Cfg)
			for _, rig := range opts.Cfg.Rigs {
				if rs, ok := opts.RigStores[rig.Name]; ok && rs == store {
					target = bdRigScopeTarget(opts.CityPath, rig)
				}
			}
			*owed = append(*owed, pendingCommentTicket{target: target, bead: b})
			return
		}
	}
}

// sendPendingCommentNotices sends the notices the dispatch check found owed.
func sendPendingCommentNotices(opts dispatchScanOptions, owed []pendingCommentTicket, stderr io.Writer) {
	for _, item := range owed {
		if err := sendPendingNoticesOf(opts, item, stderr); err != nil {
			fmt.Fprintf(stderr, "gc dispatch tick: comment notices of %s: %s\n", item.bead.ID, terminalSafe(err.Error())) //nolint:errcheck // best-effort stderr
		}
	}
}

func sendPendingNoticesOf(opts dispatchScanOptions, item pendingCommentTicket, stderr io.Writer) error {
	ledger, err := openCommentLedger(opts.CityPath, opts.Cfg, item.target)
	if err != nil {
		return err
	}
	ticket, err := ledger.ticket(item.bead.ID)
	if err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(ticket.Status), "closed") {
		return ticket.dropOwed()
	}
	if !ticket.inProgress() {
		return nil
	}
	cityStore, front, release, err := openCommentSessions(opts.CityPath, opts.Cfg)
	if err != nil {
		return err
	}
	defer release()
	holders, err := ledger.holders(front, ticket.Bead)
	if err != nil || len(holders) == 0 {
		return err
	}
	notices := commentNotices{ledger: ledger, cityStore: cityStore, front: front, ticket: ticket, holders: holders, stderr: stderr}
	return notices.sendOwed(nil)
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
	ledger := newCommentLedger(cityPath, opts.WorkspaceConfig, execStoreTarget{ScopeRoot: dir}, bdPath, nil, opts.Env)
	comments, err := ledger.comments(bead.ID)
	if err != nil {
		return nil
	}
	n := len(comments)
	return &n
}

// dispatchOverdueKey tells one overdue item from another: two stores can each
// hold a ticket of one id.
type dispatchOverdueKey struct{ kind, store, id string }

func dispatchOverdueKeyOf(item dispatchHealthItem) dispatchOverdueKey {
	return dispatchOverdueKey{kind: item.Kind, store: item.Store, id: item.ID}
}

// dispatchOverdueEvent is the event of an item that became overdue or was cleared.
// One outside the city's own store names its store.
func dispatchOverdueEvent(item dispatchHealthItem, message string) events.Event {
	if item.Store != "" {
		message += " [" + item.Store + "]"
	}
	return events.Event{Type: events.DispatchOverdue, Actor: "dispatch", Subject: item.ID, Message: message}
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

	overdue := func(health dispatchHealth) map[dispatchOverdueKey]bool {
		keys := make(map[dispatchOverdueKey]bool)
		for _, item := range health.Items {
			if item.State == string(dispatchItemStateOverdue) {
				keys[dispatchOverdueKeyOf(item)] = true
			}
		}
		return keys
	}
	if !hadPrev {
		prev = dispatchHealth{}
	}
	was, is := overdue(prev), overdue(curr)
	for _, item := range curr.Items {
		if key := dispatchOverdueKeyOf(item); is[key] && !was[key] {
			rec.Record(dispatchOverdueEvent(item, fmt.Sprintf("overdue:%s:%s", item.Kind, item.Reason)))
		}
	}
	for _, item := range prev.Items {
		if key := dispatchOverdueKeyOf(item); was[key] && !is[key] {
			was[key] = false
			rec.Record(dispatchOverdueEvent(item, "cleared:"+item.Kind))
		}
	}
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
