package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/spf13/cobra"
)

// mailWakeNotListed is the reason a recipient's wake list gives when it does
// not name the sender.
const mailWakeNotListed = "not-listed"

// mailNotifyFailedCode is the JSON error code of a gc mail notify that could
// not hand the request to the wake policy, or whose policy failed to ask.
const mailNotifyFailedCode = "mail_notify_failed"

// mailNotifyResult is gc mail notify's JSON answer: how the receiving city's
// wake policy answered the request.
type mailNotifyResult struct {
	SchemaVersion string `json:"schema_version"`
	OK            bool   `json:"ok"`
	Command       string `json:"command"`
	Action        string `json:"action"`
	ID            string `json:"id"`
	To            string `json:"to"`
	// Outcome is "asked" when a turn was requested and "declined" when the
	// policy's own rules gave none.
	Outcome string `json:"outcome"`
	// Reason is the policy's short word for a decline, or a note on an ask.
	Reason string `json:"reason,omitempty"`
}

func newMailNotifyCmd(stdout, stderr io.Writer) *cobra.Command {
	var peer string
	var jsonOut, requireListed bool
	cmd := &cobra.Command{
		Use:   "notify --peer <city> <message-id>",
		Short: "Request a recipient turn for mail a peer city sent",
		Long: `Request a recipient turn for a stored message that the peer city <city> sent.

The mail relay's agent runs this after it files a mail whose signature it
verified under the peer's pinned key; --peer names that peer, and the message
must be filed as mail from it, its sender starting with <city>/. The request is
decided as the receiving city decides a peer's notify request through its API.
A recipient with a mail_wake_from list is reminded, or started under
mail_wake_start, only when the list names city:<city>, within its budget of
three wakes per peer city in 15 minutes; the sender the mail writes is never
matched against the list. The relay uses --require-listed so a missing or
empty list declines the request. Without that flag a recipient with no list
gets the explicit request that --notify makes. Mail for human requests nothing.

A declined request is not an error: the mail stays in the inbox, the reason
is printed on stderr, and the command exits 0. That covers the list, the
budget, the recipient's settings, and every session state that rules a wake
out. It exits 1 when the message is not the peer's, when the message, the
city or the recipient cannot be read, or when a store read or write, a lookup
or a delivery fails while asking; the error then names the step and its
cause, and says if a turn was still requested in part. With --json the
answer is one JSON object whose outcome is asked or declined, or a JSON error
for an exit of 1.`,
		Example: `  gc mail notify --peer hub gm-abc123
  gc mail notify --json --peer hub gm-abc123`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailNotify(args[0], peer, jsonOut, requireListed, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&peer, "peer", "", "the peer city that sent the mail, as a wake list names it after city:")
	cmd.Flags().BoolVar(&requireListed, "require-listed", false, "decline unless the recipient's wake list names the peer city")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit the policy's answer as one JSON object")
	_ = cmd.MarkFlagRequired("peer")
	return cmd
}

func cmdMailNotify(messageID, peer string, jsonOut, requireListed bool, stdout, stderr io.Writer) int {
	const command = "gc mail notify"
	fail := func(err error) int {
		msg := command + ": " + err.Error()
		if jsonOut {
			return writeJSONError(stdout, stderr, mailNotifyFailedCode, msg, 1)
		}
		fmt.Fprintln(stderr, msg) //nolint:errcheck // best-effort stderr
		return 1
	}
	if !config.ValidVerifyKeyID(peer) {
		return fail(fmt.Errorf("--peer %q is not a peer city id a wake list can name", peer))
	}
	cityPath, err := resolveCity()
	if err != nil {
		return fail(err)
	}
	cfg, err := loadCityConfig(cityPath, stderr)
	if err != nil {
		return fail(err)
	}
	store, err := openStoreAtForCity(cityPath, cityPath)
	if err != nil {
		return fail(err)
	}
	mp, code := openCityMailProvider(stderr, command)
	if mp == nil {
		if jsonOut {
			return writeJSONError(stdout, stderr, mailNotifyFailedCode, command+": the city's mail provider could not be opened", code)
		}
		return code
	}
	message, err := mp.Get(messageID)
	if err != nil {
		return fail(err)
	}
	sessions := cliSessionStore(store, cfg, cityPath)
	policy := localMailWakePolicy{cityPath, cfg, store, sessions, sessionFrontDoor(sessions), mp}
	var explicit nudgeFunc
	if !requireListed {
		explicit = newMailNudgeFunc(config.MailWakePeer(peer))
	}
	result, err := notifyPeerMail(policy, message, peer, time.Now().UTC(), mailWakeHost{}, explicit)
	if err != nil {
		if result.asked {
			err = fmt.Errorf("%w (a turn was requested in part)", err)
		}
		return fail(fmt.Errorf("%s: %w", message.To, err))
	}
	if result.reason != "" {
		fmt.Fprintf(stderr, "%s: %s: %s\n", command, message.To, result.reason) //nolint:errcheck // best-effort stderr
	}
	if jsonOut {
		return writeCLIJSONLineOrExit(stdout, stderr, command, mailNotifyResult{
			SchemaVersion: "1", OK: true, Command: "mail.notify", Action: "notify",
			ID: message.ID, To: message.To, Outcome: result.outcome.String(), Reason: result.reason,
		})
	}
	if result.outcome == mailWakeAsked {
		fmt.Fprintf(stdout, "Requested a turn for %s\n", message.To) //nolint:errcheck // best-effort stdout
		return 0
	}
	fmt.Fprintf(stdout, "No turn requested for %s\n", message.To) //nolint:errcheck // best-effort stdout
	return 0
}

// notifyPeerMail requests a turn as city:<kid> for mail filed from <kid>/.
// A nonempty wake list must name the peer. With no list, only a caller
// that supplied an explicit nudge can request a turn.
//
// It returns the policy's answer, whose outcome says asked, declined or
// failed. A failed answer comes with the error that says what failed: the
// message is not the peer's, the recipient could not be looked up, the
// explicit request failed, or the policy failed to ask. A turn may still have
// been requested in part; the answer's asked says so.
func notifyPeerMail(p localMailWakePolicy, message mail.Message, kid string, now time.Time, host mailWakeHost, explicit nudgeFunc) (mailWakeResult, error) {
	if !strings.HasPrefix(message.From, kid+"/") {
		err := fmt.Errorf("message %s is filed from %q, not as mail from %s", message.ID, message.From, kid)
		return mailWakeFailedAsk(false, "", err), err
	}
	if message.To == "human" {
		return mailWakeDecline(""), nil
	}
	if p.cfg != nil && slices.ContainsFunc(p.cfg.Agents, func(a config.Agent) bool { return len(a.MailWakeFrom) > 0 }) {
		_, list, err := p.recipientWakeList(message)
		if err != nil {
			err = fmt.Errorf("looking up the recipient's wake list: %w", err)
			return mailWakeFailedAsk(false, "", err), err
		}
		if len(list) > 0 {
			peer := config.MailWakePeer(kid)
			if !slices.Contains(list, peer) {
				return mailWakeDecline(mailWakeNotListed), nil
			}
			result := p.request(message, peer, mailWakeSender{peer, peer}, now, host)
			if result.outcome == mailWakeFailed {
				return result, mailWakeFailure(result)
			}
			return result, nil
		}
	}
	if explicit == nil {
		return mailWakeDecline(mailWakeNotListed), nil
	}
	if err := explicit(message.To, message.ID); err != nil {
		return mailWakeFailedAsk(false, "", err), err
	}
	return mailWakeAskedTurn(""), nil
}

// mailWakeFailure is the error for a policy that failed to ask, naming the
// step that failed and its cause when the policy gave them.
func mailWakeFailure(result mailWakeResult) error {
	msg := "asking for the turn failed"
	if result.reason != "" {
		msg += ": " + result.reason
	}
	if result.cause != nil {
		return fmt.Errorf("%s: %w", msg, result.cause)
	}
	return errors.New(msg)
}

// recipientWakeList returns the mail_wake_from list of the agent a stored
// message is addressed to. id is the recipient's session id, empty when the
// recipient is a named session that has none yet. An error means the
// recipient could not be looked up, and no turn may be requested on it.
func (p localMailWakePolicy) recipientWakeList(message mail.Message) (id string, list []string, err error) {
	id = message.ToSessionID
	if id == "" {
		id, err = resolveSessionIDAllowClosedWithConfig(p.cityPath, p.cfg, p.sessions, message.To)
	}
	switch {
	case err == nil:
		info, err := p.front.Get(id)
		if err != nil {
			return "", nil, err
		}
		recipient, _ := p.agent(info)
		return id, recipient.MailWakeFrom, nil
	case errors.Is(err, session.ErrSessionNotFound):
		spec, found, err := findNamedSessionSpecForTarget(p.cfg, loadedCityName(p.cfg, p.cityPath), message.To)
		if err != nil {
			return "", nil, err
		}
		if found && spec.Agent != nil {
			return "", spec.Agent.MailWakeFrom, nil
		}
		return "", nil, nil
	}
	return "", nil, err
}
