package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/bdflags"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// commentLedgerTimeout bounds one bd call the comment notice or the close
// guard makes of its own.
const commentLedgerTimeout = 30 * time.Second

// commentLedger is the ledger one `gc bd` command works on, as that command's
// own bd child sees it: the same bd binary, environment and working directory,
// and the same database selection (-C, --db, --database, --global). The comment
// notice and the close guard read and write through it, so they never ask one
// ledger about a ticket the command changes in another.
type commentLedger struct {
	cityPath string
	cfg      *config.City
	city     *ticketCity
	env      map[string]string
	store    *beads.BdStore
	run      func(args ...string) ([]byte, error)
	fetched  map[string]beads.Bead // rows prefetch has read, each used once
	bound    map[string]bool       // tickets ticket found in a class binding of the city
	// otherLedger reports whether the command's own flags took it to a ledger
	// that is not known to be this city's. bd is asked once for a command.
	otherLedger func() (bool, error)
}

// newCommentLedger binds a ledger to a resolved bd invocation. It returns nil,
// on which every method is a no-op, unless [dispatch] confirm is on.
func newCommentLedger(cityPath string, cfg *config.City, target execStoreTarget, bdPath string, bdArgs, env []string) *commentLedger {
	if !commentNoticeConfirmEnabled(cfg) {
		return nil
	}
	env = withEnvValue(workQueryEnvForDir(env, target.ScopeRoot), "BD_JSON_ENVELOPE", "0")
	if filepath.IsAbs(bdPath) {
		env = withEnvValue(env, "BD_BIN", bdPath)
	}
	childEnv := hookClaimEnvMap(env, target.ScopeRoot, "")
	selectors := bdDatabaseSelectors(bdArgs)
	runner := func(dir, name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), commentLedgerTimeout)
		defer cancel()
		return beads.ExecCommandRunnerWithExactEnvContext(ctx, childEnv)(dir, name, slices.Concat(selectors, args)...)
	}
	ledger := &commentLedger{
		cityPath: cityPath,
		cfg:      cfg,
		env:      childEnv,
		store:    beads.NewBdStore(target.ScopeRoot, runner),
		run: func(args ...string) ([]byte, error) {
			return runner(target.ScopeRoot, "bd", args...)
		},
		bound: map[string]bool{},
		otherLedger: sync.OnceValues(func() (bool, error) {
			return bdSelectorsNameAnotherLedger(cityPath, target, bdPath, selectors, env)
		}),
	}
	ledger.city = &ticketCity{cfg: cfg, outside: ledger.outside}
	return ledger
}

// openCommentLedger binds a ledger to a scope no bd invocation was resolved
// for: a tick's retry, or a close the class door serves in process.
func openCommentLedger(cityPath string, cfg *config.City, target execStoreTarget) (*commentLedger, error) {
	opts := bdEnvOptions{cityConfig: cfg, recovery: bdRecoveryWithProvider}
	bdPath, err := opts.resolveBdBinaryForScope(cityPath, target.ScopeRoot)
	if err != nil {
		return nil, err
	}
	env, err := bdCommandEnvWithOptions(cityPath, cfg, target, opts)
	if err != nil {
		return nil, err
	}
	return newCommentLedger(cityPath, cfg, target, bdPath, nil, env), nil
}

// bdDatabaseSelectors returns the global flags of a bd argv that decide which
// database it opens, and how, in the order they were given.
func bdDatabaseSelectors(bdArgs []string) []string {
	verb, args, ok := bdVerbOf(bdArgs)
	if !ok {
		return nil
	}
	var out []string
	walkBdArgs(args, bdValueFlagsOf(verb), func(name, value string) {
		switch name {
		case "-C", "--directory", "--db", "--database", "--dolt-auto-commit":
			out = append(out, name, value)
		case "--global", "--sandbox", "--ignore-schema-skew":
			out = append(out, name+"="+value)
		}
	})
	return out
}

// bdVerbOf splits a bd argv into its verb and everything else. `comments add` is
// one verb here, and bd's alias `done` is told apart from `close`, since bd reads
// their arguments differently.
func bdVerbOf(bdArgs []string) (verb string, args []string, ok bool) {
	i, hidden := bdVerbIndexAfterGlobals(bdArgs)
	if hidden || i < 0 {
		return "", nil, false
	}
	verb, args = bdArgs[i], slices.Delete(slices.Clone(bdArgs), i, i+1)
	if verb == "comments" {
		if i, hidden = bdVerbIndexAfterGlobals(args); !hidden && i >= 0 && args[i] == "add" {
			return "comments add", slices.Delete(args, i, i+1), true
		}
	}
	return verb, args, true
}

// bdValueFlagsOf returns the flags of a verb that take a value. It adds to the
// shared manifest what bd accepts and its help does not print.
func bdValueFlagsOf(verb string) map[string]bool {
	var unlisted []string
	switch verb {
	case "close", "done":
		verb = "close"
		unlisted = []string{"--resolution", "--message", "-m", "--comment", "--if-revision"}
	case "update":
		unlisted = []string{"--acceptance-criteria", "--if-revision"}
	case "comment", "comments add":
		unlisted = []string{"--author", "-a", "--file", "-f"}
	case "duplicate":
		unlisted = []string{"--of"}
	case "supersede":
		unlisted = []string{"--with"}
	}
	values := bdflags.ValueFlags(verb)
	if values == nil {
		values = bdflags.GlobalValueFlags()
	}
	for _, name := range unlisted {
		values[name] = true
	}
	return values
}

// walkBdArgs reads bd arguments the way bd's flag parser does. It calls flag for
// each flag in order, with "true" for one given without a value, and returns
// the positional arguments.
func walkBdArgs(args []string, values map[string]bool, flag func(name, value string)) (positional []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case arg == "--":
			return append(positional, args[i+1:]...)
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			positional = append(positional, arg)
		case strings.HasPrefix(arg, "--"):
			name, value, inline := strings.Cut(arg, "=")
			if !inline {
				value = "true"
				if values[name] {
					value = next()
				}
			}
			flag(name, value)
		default:
			for j := 1; j < len(arg); j++ {
				name, rest := "-"+arg[j:j+1], arg[j+1:]
				inline, hasInline := strings.CutPrefix(rest, "=")
				switch {
				case values[name] && rest == "":
					flag(name, next())
				case values[name] || hasInline:
					flag(name, inline)
				default:
					flag(name, "true")
					continue
				}
				break
			}
		}
	}
	return positional
}

// flagIsOn reads a boolean flag's value. bd rejects one it cannot parse, so
// that reads as on: the flag was meant.
func flagIsOn(value string) bool {
	on, err := strconv.ParseBool(value)
	return err != nil || on
}

// bdComment is one comment as bd prints it with --json.
type bdComment struct {
	ID        bdCommentID `json:"id"`
	IssueID   string      `json:"issue_id"`
	Author    string      `json:"author"`
	Text      string      `json:"text"`
	CreatedAt string      `json:"created_at"`
}

// bdCommentID accepts either a JSON string (UUID) or a JSON number.
type bdCommentID string

// UnmarshalJSON decodes a string or a number into the comment's ID.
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

// comments reads a ticket's comments live, oldest first.
func (l *commentLedger) comments(ticketID string) ([]bdComment, error) {
	out, err := l.run("comments", ticketID, "--json")
	if err != nil {
		return nil, fmt.Errorf("reading the comments on %s: %w", ticketID, err)
	}
	start := bytes.IndexByte(out, '[')
	if start < 0 {
		return nil, fmt.Errorf("reading the comments on %s: bd printed no list", ticketID)
	}
	var comments []bdComment
	if err := json.Unmarshal(out[start:], &comments); err != nil {
		return nil, fmt.Errorf("reading the comments on %s: %w", ticketID, err)
	}
	return comments, nil
}

// bdCloseState is what bd judges a close by and beads.Bead does not carry.
type bdCloseState struct {
	Revision   bdCommentID `json:"revision"` // the optimistic-concurrency token, "" when this bd prints none
	Pinned     bool        `json:"pinned"`
	IsTemplate bool        `json:"is_template"`
	DependsOn  []struct {
		ID   string `json:"id"`
		Type string `json:"dependency_type"`
	} `json:"dependencies"`
}

func (l *commentLedger) closeState(ticketID string) (bdCloseState, error) {
	out, err := l.run("show", "--json", ticketID)
	if err != nil {
		return bdCloseState{}, fmt.Errorf("reading the state of %s: %w", ticketID, err)
	}
	start := bytes.IndexByte(out, '[')
	if start < 0 {
		return bdCloseState{}, nil
	}
	var rows []bdCloseState
	if err := json.Unmarshal(out[start:], &rows); err != nil || len(rows) != 1 {
		return bdCloseState{}, err
	}
	return rows[0], nil
}

// commentTicket is a ticket's live row and the way to write a gc.* key on that
// same row. The notices still owed are kept on the row bd adds comments to,
// which the dispatch check scans. It is the live one too, except for a ticket
// a class binding holds.
type commentTicket struct {
	beads.Bead
	set     func(key, value string) error
	owed    map[string]string
	setOwed func(key, value string) error
}

// ticket reads the row that is live for a ticket. On a city that serves its
// coordination classes from a binding, a ticket the binding holds is live
// there, and the work ledger keeps only the copy bd adds comments to.
func (l *commentLedger) ticket(ticketID string) (commentTicket, error) {
	cliStorageRoutesWithConfig(l.cityPath, l.cfg)
	door, routed, err := openBdByIDClassFrontDoor(l.cityPath)
	if err != nil {
		return commentTicket{}, err
	}
	if routed {
		resolution, err := door.resolve(ticketID)
		if err != nil {
			return commentTicket{}, err
		}
		if resolution.Found {
			ticket := classCommentTicket(door, resolution.Bead)
			l.bound[ticket.ID] = true
			left, err := l.store.Get(ticketID)
			if err != nil && !absentFromLedger(err) {
				return commentTicket{}, err
			}
			ticket.owed, ticket.setOwed = left.Metadata, l.setOn(ticketID)
			return ticket, nil
		}
	}
	bead, ok := l.fetched[ticketID]
	delete(l.fetched, ticketID)
	if !ok {
		if bead, err = l.store.Get(ticketID); err != nil {
			return commentTicket{}, err
		}
	}
	set := l.setOn(bead.ID)
	return commentTicket{Bead: bead, set: set, owed: bead.Metadata, setOwed: set}, nil
}

func (l *commentLedger) setOn(ticketID string) func(key, value string) error {
	return func(key, value string) error { return l.store.SetMetadata(ticketID, key, value) }
}

// absentFromLedger reports whether a read says the ledger has no ticket of that
// exact ID. bd completes an ID it does not know, so "it could be several" says
// that too.
func absentFromLedger(err error) bool {
	return err != nil && (errors.Is(err, beads.ErrNotFound) || strings.Contains(err.Error(), "ambiguous"))
}

// prefetch reads the rows of a close of several tickets in one bd call. A row it
// does not find is left for ticket to read by itself.
func (l *commentLedger) prefetch(ticketIDs []string) {
	if len(ticketIDs) < 2 {
		return
	}
	if found, _, err := l.store.GetExactBatch(ticketIDs); err == nil {
		l.fetched = found
	}
}

func classCommentTicket(door bdByIDClassDoor, row beads.Bead) commentTicket {
	return commentTicket{Bead: row, set: func(key, value string) error {
		return door.Store.SetMetadata(row.ID, key, value)
	}}
}

func (t commentTicket) inProgress() bool {
	return strings.EqualFold(strings.TrimSpace(t.Status), "in_progress")
}

// commentsShown is the value of gc.comments_shown: the comments one session has
// been shown, or wrote itself. It names that session, so a later holder of the
// ticket starts with none.
type commentsShown struct {
	Session string        `json:"session"`
	IDs     []bdCommentID `json:"ids"`
}

func (t commentTicket) shownTo(sessionID string) map[bdCommentID]bool {
	var record commentsShown
	seen := map[bdCommentID]bool{}
	if err := json.Unmarshal([]byte(t.Metadata[beadmeta.CommentsShownMetadataKey]), &record); err != nil || record.Session != sessionID {
		return seen
	}
	for _, id := range record.IDs {
		seen[id] = true
	}
	return seen
}

func (t commentTicket) markShown(sessionID string, comments []bdComment) error {
	seen := t.shownTo(sessionID)
	for _, c := range comments {
		seen[c.ID] = true
	}
	raw, err := json.Marshal(commentsShown{Session: sessionID, IDs: slices.Sorted(maps.Keys(seen))})
	if err != nil {
		return err
	}
	return t.set(beadmeta.CommentsShownMetadataKey, string(raw))
}

// openCommentSessions opens the city's session records. The caller releases the
// handle.
func openCommentSessions(cityPath string, cfg *config.City) (cityStore beads.Store, front *sessionpkg.Store, release func(), err error) {
	cityStore, err = openCityStoreAt(cityPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("opening the session records: %w", err)
	}
	release = func() { _ = closeBeadStoreHandle(cityStore) }
	return cityStore, sessionFrontDoor(cliSessionStore(cityStore, cfg, cityPath)), release, nil
}

// liveTicketHolders returns the live sessions that hold a ticket in progress,
// judged by the ticket's own assignee: what bd's claim writes and a release
// clears, whichever verb claimed it. A session's note of its last claim is not
// asked, since it outlives a release. A name a session had before counts only
// when no live session has it now. If two still answer to one name, the session
// the claim recorded decides, else both count.
func liveTicketHolders(front *sessionpkg.Store, ticket beads.Bead) ([]sessionpkg.Info, error) {
	if strings.TrimSpace(ticket.Assignee) == "" {
		return nil, nil
	}
	sessions, err := front.List("", "")
	if err != nil {
		return nil, fmt.Errorf("listing the sessions: %w", err)
	}
	return ticketHoldersAmong(sessions, ticket), nil
}

// ticketHoldersAmong is liveTicketHolders over sessions already read.
func ticketHoldersAmong(sessions []sessionpkg.Info, ticket beads.Bead) []sessionpkg.Info {
	assignee := strings.TrimSpace(ticket.Assignee)
	if assignee == "" {
		return nil
	}
	var holders, former []sessionpkg.Info
	for _, s := range sessions {
		if !dispatchSessionIsLive(s) {
			continue
		}
		if s.ID == assignee {
			return []sessionpkg.Info{s}
		}
		if !slices.Contains(sessionpkg.AssigneeIdentities(s), assignee) {
			continue
		}
		if slices.Contains([]string{s.SessionNameMetadata, s.ConfiguredNamedIdentity, s.Alias}, assignee) {
			holders = append(holders, s)
		} else {
			former = append(former, s)
		}
	}
	if len(holders) == 0 {
		holders = former
	}
	if len(holders) > 1 {
		claimed := strings.TrimSpace(ticket.Metadata[beadmeta.SessionIDMetadataKey])
		if i := holderIndex(holders, claimed); i >= 0 {
			return holders[i : i+1]
		}
	}
	return holders
}

// commentCaller is the session that runs this command. It opens the session
// records at most once, and only for a ticket its ID alone does not settle.
type commentCaller struct {
	cityPath string
	cfg      *config.City
	city     *ticketCity
	id       string
	front    *sessionpkg.Store
	info     sessionpkg.Info
	known    bool
	release  func()
}

func (c *commentCaller) close() {
	if c.release != nil {
		c.release()
	}
}

// holds reports whether the caller holds the ticket. It is liveTicketHolders'
// answer, except that a session running a command is live whatever its record
// says. The holder of another city's ticket is never the caller, whatever its
// name.
func (c *commentCaller) holds(ticket beads.Bead) (bool, error) {
	assignee := strings.TrimSpace(ticket.Assignee)
	if assignee == "" || assignee == c.id {
		return assignee != "", nil
	}
	if c.city.byLabel(ticket) != nil {
		return false, nil
	}
	if c.front == nil {
		_, front, release, err := openCommentSessions(c.cityPath, c.cfg)
		if err != nil {
			return false, err
		}
		c.front, c.release = front, release
		info, err := front.Get(c.id)
		if err != nil && !errors.Is(err, beads.ErrNotFound) && !errors.Is(err, sessionpkg.ErrSessionNotFound) {
			release()
			c.front, c.release = nil, nil
			return false, fmt.Errorf("reading session %s: %w", c.id, err)
		}
		c.info, c.known = info, err == nil
	}
	if !c.known || !slices.Contains(sessionpkg.AssigneeIdentities(c.info), assignee) {
		return false, nil
	}
	holders, err := liveTicketHolders(c.front, ticket)
	if err != nil {
		return false, err
	}
	if len(holders) > 0 && holderIndex(holders, c.id) < 0 {
		return false, nil
	}
	err = c.city.check(c.front, ticket, append(slices.Clip(holders), c.info)...)
	var elsewhere *heldElsewhereError
	if errors.As(err, &elsewhere) {
		return false, nil
	}
	return err == nil, err
}

func holderIndex(sessions []sessionpkg.Info, id string) int {
	return slices.IndexFunc(sessions, func(s sessionpkg.Info) bool { return s.ID == id })
}

// commentCallerSessionID returns the session of the ticket's city that runs
// this command: GC_SESSION_ID, never the author name, which BEADS_ACTOR can set
// to anything. It is "" for a person, and for a session of another city that
// reached this one with --city, since its ID means nothing here.
func commentCallerSessionID(cityPath string) string {
	id := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if id == "" {
		return ""
	}
	if own, ok := resolveExplicitCityPathEnv(); ok && !samePath(own, cityPath) {
		return ""
	}
	return id
}

// terminalSafe makes stored text safe to print on a terminal: line breaks and
// tabs stay, every other control character, and every mark that reorders text,
// is written out as its code.
func terminalSafe(text string) string {
	var b strings.Builder
	for _, r := range strings.ReplaceAll(text, "\r\n", "\n") {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f),
			r == 0x061c, r == 0x200e, r == 0x200f,
			r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
