package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// bdLastTouchedFallbackEnv is bd's own switch for a close that names no ticket:
// "0" makes bd refuse it and ask for one.
const bdLastTouchedFallbackEnv = "BD_LAST_TOUCHED_FALLBACK"

// bdExitMigrationFrozen is bd's exit code for a write it refuses because a
// migration has frozen the ledger.
const bdExitMigrationFrozen = 14

// What a holder can do when the guard itself fails. The class door serves no
// --force, so there the way on is the ledger's return.
const (
	closeAgainOrForce = "Run the close again; gc bd close --force passes this check."
	closeAgainLater   = "Run the close again when the work ledger answers."
)

// guardClose runs before bd closes a ticket: for `gc bd close`, its alias
// `done`, `gc bd update --status=closed`, and `gc bd duplicate` and `supersede`,
// which close the ticket they name. The holder's own close is refused while a
// comment on the ticket has not been shown to it. The refusal prints those
// comments and records them as shown, so the next close passes.
//
// A close that completes a molecule closes its root too, so the same is asked
// about the root.
//
// The comments are read live, so the guard leans on neither the notice nor the
// periodic check. Any other close passes as before: one by a session that does
// not hold the ticket or by a person, a forced one, one of a ticket nobody
// holds, and one bd itself is about to refuse (bdCloseRules), whose answer and
// exit code stay bd's. When the guard cannot read the comments, or cannot record that it
// showed them, it refuses and says so; --force is the way past it.
//
// It returns the environment bd must run with, and whether the close is refused.
func (l *commentLedger) guardClose(bdArgs, env []string, stderr io.Writer) ([]string, bool) {
	if l == nil {
		return env, false
	}
	closing, ok := parseGuardedClose(bdArgs, l.env)
	callerID := commentCallerSessionID(l.cityPath)
	if !ok || callerID == "" {
		return env, false
	}
	if len(closing.ids) == 0 {
		// bd would pick the ticket last touched in this ledger, by any session.
		// gc cannot know which one that will be, so bd is told not to guess.
		return withEnvValue(env, bdLastTouchedFallbackEnv, "0"), false
	}
	if closing.malformed {
		return env, false
	}
	l.prefetch(closing.ids)
	caller := commentCaller{cityPath: l.cityPath, cfg: l.cfg, city: l.city, id: callerID}
	defer caller.close()
	refused := false
	closed := map[string]beads.Bead{}
	var tickets []commentTicket
	for _, id := range closing.ids {
		ticket, err := l.ticket(id)
		var short *beads.IDCollisionError
		if errors.As(err, &short) {
			ticket, err = l.ticket(short.Resolved) // bd closes what it completes the ID to
		}
		if absentFromLedger(err) {
			continue // bd reports it
		}
		if err == nil {
			var met bool
			if met, err = closing.preconditionsHold(l, ticket); err == nil && !met {
				continue // bd refuses it, with its own answer and exit code
			}
		}
		if err != nil {
			printUnverifiedClose(id, err, closeAgainOrForce, stderr)
			refused = true
			continue
		}
		if _, twice := closed[ticket.ID]; !twice {
			closed[ticket.ID] = ticket.Bead
			tickets = append(tickets, ticket)
		}
	}
	rules := &bdCloseRules{ledger: l, closing: closing, tickets: closed, answers: map[string]bool{}}
	for _, ticket := range tickets {
		read := func() ([]bdComment, error) { return l.comments(ticket.ID) }
		refuses := func() (bool, error) { return rules.refuse(ticket.Bead) }
		if caller.refuseUnseen(ticket, read, refuses, closeAgainOrForce, stderr) {
			refused = true
		}
	}
	if l.refuseCompletedRoots(rules, &caller, stderr) {
		refused = true
	}
	return env, refused
}

// bdCloseRules answers ahead of bd whether bd will refuse the close of a ticket,
// so that a refused close does not use up a comment. It knows bd's rules on what
// is still open, on pins and on the assignee, and is asked only when there is a
// comment to show. Where it cannot know, it says no, and the comment is shown.
type bdCloseRules struct {
	ledger  *commentLedger
	closing guardedClose
	tickets map[string]beads.Bead // what the command closes
	answers map[string]bool
	blocked map[string][]string // the open blockers of each blocked ticket, nil until read
}

// refuse is the answer for a ticket the command names.
func (r *bdCloseRules) refuse(ticket beads.Bead) (bool, error) {
	if answer, ok := r.answers[ticket.ID]; ok {
		return answer, nil
	}
	answer, err := r.judge(ticket)
	if err == nil {
		r.answers[ticket.ID] = answer
	}
	return answer, err
}

func (r *bdCloseRules) judge(ticket beads.Bead) (bool, error) {
	if !r.closing.policy {
		return false, nil
	}
	state, err := r.ledger.closeState(ticket.ID)
	if err != nil {
		return false, err
	}
	if r.closing.byClose {
		actor := firstNonEmpty(r.closing.actor, r.ledger.env["BEADS_ACTOR"], r.ledger.env["BD_ACTOR"])
		if state.Pinned || state.IsTemplate || (ticket.Assignee != "" && actor != "" && !mayBeOneActor(ticket.Assignee, actor)) {
			return true, nil
		}
	}
	if blocked, err := r.isBlocked(ticket.ID, state); blocked || err != nil {
		return blocked, err
	}
	return r.hasOpenChild(ticket.ID)
}

// mayBeOneActor reports whether bd can take two names for one actor. bd writes
// some separators as others before it compares; here all of them are alike.
func mayBeOneActor(a, b string) bool {
	parts := func(name string) []string {
		return strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune("._-/", r) })
	}
	return slices.Equal(parts(a), parts(b))
}

// isBlocked reports whether a ticket has an open blocker that this command does
// not close. bd lists a ticket below a blocked parent too, with that parent as its
// blocker, and yet closes it: only what the ticket itself waits for counts.
func (r *bdCloseRules) isBlocked(ticketID string, state bdCloseState) (bool, error) {
	if len(state.DependsOn) == 0 {
		return false, nil
	}
	if r.blocked == nil {
		out, err := r.ledger.run("blocked", "--json")
		if err != nil {
			return false, fmt.Errorf("reading what is blocked: %w", err)
		}
		var rows []struct {
			ID string   `json:"id"`
			By []string `json:"blocked_by"`
		}
		if err := json.Unmarshal(out[max(bytes.IndexByte(out, '['), 0):], &rows); err != nil {
			return false, fmt.Errorf("reading what is blocked: %w", err)
		}
		r.blocked = make(map[string][]string, len(rows))
		for _, row := range rows {
			r.blocked[row.ID] = row.By
		}
	}
	for _, on := range state.DependsOn {
		_, closing := r.tickets[on.ID]
		waits := on.Type == "blocks" || on.Type == "waits-for" || on.Type == "conditional-blocks"
		if waits && !closing && slices.Contains(r.blocked[ticketID], on.ID) {
			return true, nil
		}
	}
	return false, nil
}

// hasOpenChild reports whether a ticket has an open child that this command does
// not close.
func (r *bdCloseRules) hasOpenChild(ticketID string) (bool, error) {
	children, err := r.ledger.store.List(beads.ListQuery{ParentID: ticketID, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		return false, fmt.Errorf("reading the children of %s: %w", ticketID, err)
	}
	return slices.ContainsFunc(children, func(child beads.Bead) bool {
		_, closing := r.tickets[child.ID]
		return !closing && child.Status != "closed"
	}), nil
}

// landing returns the tickets of the command that bd does not refuse to close.
func (r *bdCloseRules) landing() (map[string]beads.Bead, error) {
	landing := map[string]beads.Bead{}
	for id, ticket := range r.tickets {
		refuses, err := r.refuse(ticket)
		if err != nil {
			return nil, err
		}
		if !refuses {
			landing[id] = ticket
		}
	}
	return landing, nil
}

// bdIsFrozen reports whether an error is bd's refusal to write while a migration
// has frozen the ledger.
func bdIsFrozen(err error) bool {
	var run *exec.ExitError
	var probe *bdExitError
	return (errors.As(err, &run) && run.ExitCode() == bdExitMigrationFrozen) || (errors.As(err, &probe) && probe.code == bdExitMigrationFrozen)
}

// refuseUnseen refuses the caller's close of one ticket when the caller holds it
// and has not been shown all of its comments, which it reads only then. When there
// are such comments it asks refuses, which may be nil, whether bd refuses the
// close itself. That answer stays bd's, and nothing is shown or recorded.
func (c *commentCaller) refuseUnseen(ticket commentTicket, read func() ([]bdComment, error), refuses func() (bool, error), wayOn string, stderr io.Writer) bool {
	if !ticket.inProgress() {
		return false
	}
	holds, err := c.holds(ticket.Bead)
	if err == nil && !holds {
		return false
	}
	var comments []bdComment
	if err == nil {
		comments, err = read()
	}
	seen := ticket.shownTo(c.id)
	unseen := slices.DeleteFunc(slices.Clone(comments), func(comment bdComment) bool { return seen[comment.ID] })
	if err == nil && len(unseen) > 0 && refuses != nil {
		var bds bool
		if bds, err = refuses(); bds {
			return false
		}
	}
	if bdIsFrozen(err) {
		return false // bd refuses the close too, with the exit code that says why
	}
	if err != nil {
		printUnverifiedClose(ticket.ID, err, wayOn, stderr)
		return true
	}
	if len(unseen) == 0 {
		return false
	}
	printUnseenComments(ticket.ID, unseen, stderr)
	if err := ticket.markShown(c.id, comments); err != nil {
		if bdIsFrozen(err) {
			return false
		}
		fmt.Fprintf(stderr, "gc bd: could not record that you have been shown them: %s\n%s\n", terminalSafe(err.Error()), wayOn) //nolint:errcheck // best-effort stderr
	}
	return true
}

// refuseClassOwnedClose is the guard for a close the class door serves in
// process. The door's row is the live one; the comments are those on the copy
// the migration left in the work ledger, which is where bd adds them. gc
// refuses a comment on an ID of the class's own namespace that the binding
// holds, so the close of one never waits for the work ledger.
func refuseClassOwnedClose(door bdByIDClassDoor, bdArgs []string, row beads.Bead, stderr io.Writer) bool {
	cfg := door.Config
	if !commentNoticeConfirmEnabled(cfg) {
		return false
	}
	closing, ok := parseGuardedClose(bdArgs, nil)
	callerID := commentCallerSessionID(door.CityPath)
	if !ok || len(closing.ids) == 0 || callerID == "" {
		return false
	}
	if bdIDIsClassReserved(row.ID) { // residency:allow — the door has resolved the row; this only skips a read
		return false
	}
	caller := commentCaller{cityPath: door.CityPath, cfg: cfg, id: callerID}
	defer caller.close()
	read := func() ([]bdComment, error) {
		ledger, err := workLedgerOfClassTicket(door.CityPath, cfg, row.ID)
		if err != nil {
			return nil, err
		}
		if _, err := ledger.store.Get(row.ID); absentFromLedger(err) {
			return nil, nil // no copy was left, so bd has nowhere to add a comment
		} else if err != nil {
			return nil, err
		}
		if why, err := ledger.outside(row); err != nil || why != "" {
			return nil, err // another city's ticket of that ID, so no comment on this one
		}
		return ledger.comments(row.ID)
	}
	return caller.refuseUnseen(classCommentTicket(door, row), read, nil, closeAgainLater, stderr)
}

func workLedgerOfClassTicket(cityPath string, cfg *config.City, ticketID string) (*commentLedger, error) {
	target, err := resolveBdScopeTarget(cfg, cityPath, "", []string{"show", ticketID}, false, io.Discard)
	if err != nil {
		return nil, err
	}
	return openCommentLedger(cityPath, cfg, target)
}

// guardedClose is a bd invocation that closes tickets, as bd would run it.
type guardedClose struct {
	ids        []string
	byClose    bool // `bd close`, and not another verb that closes
	policy     bool // the verb refuses what still has something open
	malformed  bool // bd refuses the arguments, whatever the tickets are
	actor      string
	ifStatus   *string
	ifAssignee *string
	ifRevision *string
}

// parseGuardedClose reads a close the way bd does. ok is false for anything
// else, and for a close that is forced, that only asks for help, or that bd
// refuses because it is read-only.
func parseGuardedClose(bdArgs []string, env map[string]string) (closing guardedClose, ok bool) {
	verb, args, ok := bdVerbOf(bdArgs)
	if !ok {
		return guardedClose{}, false
	}
	readonly, _ := strconv.ParseBool(strings.TrimSpace(env["BD_READONLY"]))
	force, help, reason, status := false, false, false, ""
	reasons, aliased, fromFile, single, claimNext := 0, false, false, false, false
	ids := walkBdArgs(args, bdValueFlagsOf(verb), func(name, value string) {
		switch name {
		case "--force", "-f":
			force = flagIsOn(value)
		case "--help", "-h":
			help = flagIsOn(value)
		case "--readonly":
			readonly = flagIsOn(value)
		case "--status", "-s":
			status = value
		case "--if-status":
			closing.ifStatus = &value
		case "--if-assignee":
			closing.ifAssignee = &value
		case "--if-revision":
			closing.ifRevision = &value
		case "--actor":
			closing.actor = value
		case "--continue", "--suggest-next":
			single = single || flagIsOn(value)
		case "--claim-next":
			claimNext = flagIsOn(value)
		case "--reason", "-r", "--reason-file", "--resolution", "--message", "-m", "--comment":
			reason = reason || value != ""
			switch {
			case name == "--reason-file":
				fromFile = true
			case value == "":
			case name == "--reason" || name == "-r":
				reasons++
			default:
				aliased = true
			}
		}
	})
	if verb == "done" && !reason && len(ids) > 1 {
		ids = ids[:len(ids)-1] // `done ID "what was done"`
	}
	several, revision := len(ids) > 1, closing.ifRevision != nil
	closing.ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
	switch verb {
	case "close", "done":
		closing.byClose, closing.policy = true, true
		closing.malformed = (several && (single || revision)) || (revision && (single || claimNext)) ||
			(reasons > 1 && reasons != len(ids)) || (fromFile && (reasons > 0 || aliased))
	case "update":
		if !strings.EqualFold(strings.TrimSpace(status), "closed") {
			return guardedClose{}, false
		}
		closing.policy, closing.malformed = true, several && revision
	case "duplicate", "supersede":
		if len(closing.ids) == 0 {
			return guardedClose{}, false // bd wants an ID here, whoever asks
		}
		closing.ids = closing.ids[:1]
	default:
		return guardedClose{}, false
	}
	return closing, !force && !help && !readonly
}

// preconditionsHold evaluates bd's compare-and-set guards against the live row.
// bd refuses a stale one before it writes, with an answer callers switch on.
func (c guardedClose) preconditionsHold(l *commentLedger, ticket commentTicket) (bool, error) {
	if c.ifStatus != nil && strings.TrimSpace(*c.ifStatus) != strings.TrimSpace(ticket.Status) {
		return false, nil
	}
	if c.ifAssignee != nil && strings.TrimSpace(*c.ifAssignee) != strings.TrimSpace(ticket.Assignee) {
		return false, nil
	}
	if c.ifRevision != nil {
		state, err := l.closeState(ticket.ID)
		if err != nil {
			return false, err
		}
		return state.Revision == "" || string(state.Revision) == strings.TrimSpace(*c.ifRevision), nil
	}
	return true, nil
}

func printUnverifiedClose(ticketID string, err error, wayOn string, stderr io.Writer) {
	fmt.Fprintf(stderr, "not closed: gc could not check %s for comments you have not been shown: %s\n%s\n", ticketID, terminalSafe(err.Error()), wayOn) //nolint:errcheck // best-effort stderr
}

func printUnseenComments(ticketID string, unseen []bdComment, stderr io.Writer) {
	noun := "comments"
	if len(unseen) == 1 {
		noun = "comment"
	}
	times := make([]string, 0, len(unseen))
	for _, c := range unseen {
		times = append(times, formatCommentTimeShort(c.CreatedAt))
	}
	fmt.Fprintf(stderr, "not closed: %d %s on %s you have not been shown (%s)\n", len(unseen), noun, ticketID, strings.Join(times, ", ")) //nolint:errcheck // best-effort stderr
	for i, c := range unseen {
		author := firstNonEmpty(strings.TrimSpace(c.Author), "unknown")
		// The indent keeps a line of the comment from passing for one of gc's.
		text := strings.ReplaceAll(terminalSafe(strings.TrimRight(c.Text, "\r\n")), "\n", "\n    ")
		fmt.Fprintf(stderr, "  [%s] %s: %s\n", times[i], strings.ReplaceAll(terminalSafe(author), "\n", " "), text) //nolint:errcheck // best-effort stderr
	}
}
