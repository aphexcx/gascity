package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// The words gc mail send and gc mail reply report in JSON for the turn a stored
// mail asked for.
const (
	mailTurnAsked  = "asked"
	mailTurnFailed = "failed"
)

// mailExitCodesHelp documents the exit codes of gc mail send and gc mail reply.
const mailExitCodesHelp = `Exit codes for mail in this city: 0 when the mail is stored and every turn
--notify asked for was requested, 4 when the mail is stored but a requested turn
was not, and 1 when the command failed and the mail was not stored (a broadcast
that fails part way has stored the mails before it, and 1 can also mean that the
--json result of a stored mail could not be written). Do not send again on 4:
the recipient has the mail and would get it twice. The last line on standard
error names the mail and the command that asks for the turn alone; with --json,
"notify" is "failed" and "notify_failures" lists each such mail. While the nudge
queue is busy the command keeps trying: up to 40 seconds for one mail, and in a
broadcast 8 seconds for each recipient and 32 more in all. A request that still
finds it busy is kept beside the queue, goes in with its next change, and counts
as made.`

// mailNotifyFailure is a stored mail whose recipient --notify got no turn.
type mailNotifyFailure struct {
	ID    string `json:"id"`
	To    string `json:"to"`
	Error string `json:"error"`
}

func newMailNotifyFailure(id, to string, cause error) mailNotifyFailure {
	// The cause can be several joined errors, one a line. The report is one line.
	return mailNotifyFailure{ID: id, To: to, Error: strings.Join(strings.Fields(cause.Error()), " ")}
}

// withTurn adds to a stored mail's JSON result what became of its turn. asked
// is also true when the recipient's own wake list asked for one.
func (r mailActionResult) withTurn(asked bool, failures []mailNotifyFailure) mailActionResult {
	r.Notified = asked
	r.NotifyFailures = failures
	switch {
	case len(failures) > 0:
		r.Notify = mailTurnFailed
	case asked:
		r.Notify = mailTurnAsked
	}
	return r
}

// gcCommand is how a printed command starts: gc, for the city and the rig this
// command was told to use.
func gcCommand() string {
	words := []string{"gc"}
	if cityFlag != "" {
		words = append(words, "--city", cityFlag)
	}
	if rigFlag != "" {
		words = append(words, "--rig", rigFlag)
	}
	return shellquote.Join(words)
}

// finishStoredMail ends a command that has stored one mail: the JSON result if
// asked for, then, as the last line, the turn that could not be requested. It
// returns the exit code.
func finishStoredMail(command string, result mailActionResult, asked bool, failure *mailNotifyFailure, jsonOut bool, stdout, stderr io.Writer) int {
	var failures []mailNotifyFailure
	if failure != nil {
		failures = []mailNotifyFailure{*failure}
	}
	code := 0
	if jsonOut {
		code = writeCLIJSONLineOrExit(stdout, stderr, command, result.withTurn(asked, failures))
	}
	if failure == nil {
		return code
	}
	fmt.Fprintf(stderr, "%s: nudge failed: %s; mail %s to %s is stored, so do not send it again; to ask for the turn alone: %s session nudge %s\n", //nolint:errcheck // best-effort stderr
		command, failure.Error, failure.ID, failure.To, gcCommand(), shellquote.Join([]string{failure.To, "You have mail: gc mail read " + failure.ID}))
	return mailNotifyFailedExitCode
}

// finishBroadcast is finishStoredMail for gc mail send --all, which has already
// printed each cause as it came.
func finishBroadcast(result mailActionResult, asked bool, failures []mailNotifyFailure, jsonOut bool, stdout, stderr io.Writer) int {
	code := 0
	if jsonOut {
		code = writeCLIJSONLineOrExit(stdout, stderr, "gc mail send", result.withTurn(asked, failures))
	}
	if len(failures) == 0 {
		return code
	}
	names := make([]string, len(failures))
	for i, failure := range failures {
		names[i] = failure.To
	}
	fmt.Fprintf(stderr, "gc mail send --all: all %d mails are stored, so do not send them again; no turn was requested for %d of them: %s; to ask one for its turn alone: %s session nudge <recipient> \"You have mail\"\n", //nolint:errcheck // best-effort stderr
		len(result.Messages), len(failures), strings.Join(names, ", "), gcCommand())
	return mailNotifyFailedExitCode
}

// mailNotifyLockPatience is how much longer than one ordinary wait gc mail send
// --notify and gc mail reply --notify try for the nudge queue's lock, over all
// their recipients, before the request for a turn is set aside.
var mailNotifyLockPatience = 32 * time.Second

// nudgeLockPatience is for a caller that asks for a mail's turn once and has no
// second try of its own. Its request goes on trying for the queue's lock after an
// ordinary wait for it has run out, for left more, and is then set aside
// (nudgequeue.SetAside). One value serves all recipients of a command, so a
// broadcast adds the longer wait once, not once per recipient.
//
// A caller that asks again by itself passes nil, and its request fails: the mail
// relay (gc mail notify --peer) keeps a list of the turns it still has to ask for,
// and the dispatch check asks on its next pass.
type nudgeLockPatience struct {
	left time.Duration
	// notice runs when the ordinary wait has run out, before the longer one.
	notice func(left time.Duration)
	// aside runs when the longer one has run out too and the nudge was set aside.
	aside func()
}

// withState changes the queue as withNudgeQueueState does. A nil or spent
// patience adds nothing to the ordinary wait.
func (p *nudgeLockPatience) withState(cityPath string, fn func(*nudgeQueueState) error) error {
	err := withNudgeQueueState(cityPath, fn)
	if p == nil || p.left <= 0 || !errors.Is(err, nudgequeue.ErrLockTimeout) {
		return err
	}
	if p.notice != nil {
		p.notice(p.left)
	}
	start := time.Now()
	err = withNudgeQueueStateWait(cityPath, p.left, fn)
	p.left -= time.Since(start)
	return err
}

// newSenderNudgeFunc is newMailNudgeFunc for a command that has just stored the
// mail. It keeps trying while the nudge queue is busy, and says so on stderr.
func newSenderNudgeFunc(sender, command string, stderr io.Writer) nudgeFunc {
	patience := &nudgeLockPatience{left: mailNotifyLockPatience}
	return func(recipient, messageID string) error {
		target, err := resolveNudgeTarget(recipient, io.Discard)
		if err != nil {
			return err
		}
		patience.notice = func(left time.Duration) {
			fmt.Fprintf(stderr, "%s: mail %s to %s is stored; the nudge queue is busy, still asking for the turn (up to %s more)\n", //nolint:errcheck // best-effort stderr
				command, messageID, recipient, left.Round(time.Second))
		}
		patience.aside = func() {
			fmt.Fprintf(stderr, "%s: mail %s to %s is stored; the nudge queue is still busy, so the request for the turn waits beside it and goes in with the queue's next change\n", //nolint:errcheck // best-effort stderr
				command, messageID, recipient)
		}
		return sendMailNotify(target, sender, messageID, patience)
	}
}

// noStoreNudgeFunc answers --notify where no city store could be opened: the
// mail provider keeps the mail itself, but nothing can ask for a turn.
func noStoreNudgeFunc(cause error) nudgeFunc {
	return func(string, string) error {
		if cause == nil {
			return errors.New("--notify requested but no city store available; nudge skipped")
		}
		return fmt.Errorf("--notify requested but no city store available; nudge skipped: %w", cause)
	}
}

// configuredAgentWithoutMailbox says why mail for identifier cannot be stored
// when identifier is a configured agent: no session and no [[named_session]]
// answers to that name. The sentence names those that belong to the agent, or
// what keeps the agent without one. It returns "" when no agent has that name.
func configuredAgentWithoutMailbox(cityPath string, cfg *config.City, sessStore beads.Store, identifier string, cache *mailIdentitySessionCache) string {
	if cfg == nil || sessStore == nil {
		return ""
	}
	agent, ok := resolveAgentIdentity(cfg, normalizeNamedSessionTarget(identifier), currentRigContext(cfg))
	if !ok {
		return ""
	}
	sessions, err := listMailIdentitySessions(sessStore, cache)
	if err != nil {
		return ""
	}
	name := agentutil.RoutedToIdentity(&agent)
	// An inline scope = "rig" agent stands in the config once, without a rig,
	// while its sessions and named sessions carry theirs.
	generic := agent.Dir == "" && agent.Scope == "rig"
	belongs := func(identity string) bool {
		if generic {
			_, identity = config.ParseQualifiedName(identity)
		}
		return identity == name
	}
	var addresses []string
	for i := range cfg.NamedSessions {
		if named := &cfg.NamedSessions[i]; belongs(named.TemplateQualifiedName()) {
			addresses = append(addresses, named.QualifiedName())
		}
	}
	for _, info := range sessions {
		if info.Closed || (!belongs(info.Template) && !belongs(info.AgentName)) {
			continue
		}
		if address := session.MailboxAddressFromInfo(info); address != "" {
			addresses = append(addresses, address)
		}
	}
	if len(addresses) > 0 {
		slices.Sort(addresses)
		return fmt.Sprintf("%q is a configured agent, not a mailbox; it can be mailed as: %s", identifier, strings.Join(slices.Compact(addresses), ", "))
	}
	state, start := "has no session", "start a session for it"
	if isAgentEffectivelySuspendedWith(cfg, cityPath, &agent, loadSuspensionStateBestEffort(cityPath)) {
		state, start = "is suspended and has no session", "resume it, its rig or the city, start a session for it"
	}
	return fmt.Sprintf("%q is a configured agent that %s, and no [[named_session]] keeps a mailbox for it; %s, or mail someone else", identifier, state, start)
}
