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

// mailWakeDeclines are the reasons the wake policy gives when it declines a
// turn by its own rules: the list, the budget, the recipient's settings and
// its session state. Any other reason names a failure to ask, which a caller
// must see as an error; a reason added later counts as a failure until it is
// listed here.
var mailWakeDeclines = map[string]bool{
	mailWakeNotListed: true,
	"budget":          true,
	"return-hop":      true,
	"start-disabled":  true,
	"unnamed":         true,
	"unmanaged":       true,
	"sleep-state":     true,
	"suspended":       true,
	"closed":          true,
	"held":            true,
	"quarantine":      true,
	"wait":            true,
	"sleep-intent":    true,
	"state":           true,
	"sleep-reason":    true,
	"wake-refused":    true,
}

func newMailNotifyCmd(stdout, stderr io.Writer) *cobra.Command {
	var peer string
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
matched against the list. A recipient with no list gets the explicit request
that --notify makes. Mail for human requests nothing.

A declined request is not an error: the mail stays in the inbox, the reason
is printed on stderr, and the command exits 0. It exits 1 when the message is
not the peer's, when the message, the city or the recipient cannot be read,
or when asking for the turn fails; stdout then says if a turn was still
requested in part.`,
		Example: `  gc mail notify --peer hub gm-abc123`,
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if cmdMailNotify(args[0], peer, stdout, stderr) != 0 {
				return errExit
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&peer, "peer", "", "the peer city that sent the mail, as a wake list names it after city:")
	_ = cmd.MarkFlagRequired("peer")
	return cmd
}

func cmdMailNotify(messageID, peer string, stdout, stderr io.Writer) int {
	const command = "gc mail notify"
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", command, err) //nolint:errcheck // best-effort stderr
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
		return code
	}
	message, err := mp.Get(messageID)
	if err != nil {
		return fail(err)
	}
	sessions := cliSessionStore(store, cfg, cityPath)
	policy := localMailWakePolicy{cityPath, cfg, store, sessions, sessionFrontDoor(sessions), mp}
	notified, reason, err := notifyPeerMail(policy, message, peer, time.Now().UTC(), mailWakeHost{}, newMailNudgeFunc(config.MailWakePeer(peer)))
	if err != nil {
		if notified {
			fmt.Fprintf(stdout, "Requested a turn for %s, incompletely\n", message.To) //nolint:errcheck // best-effort stdout
		}
		return fail(fmt.Errorf("%s: %w", message.To, err))
	}
	if notified {
		fmt.Fprintf(stdout, "Requested a turn for %s\n", message.To) //nolint:errcheck // best-effort stdout
		return 0
	}
	if reason != "" {
		fmt.Fprintf(stderr, "%s: %s: %s\n", command, message.To, reason) //nolint:errcheck // best-effort stderr
	}
	fmt.Fprintf(stdout, "No turn requested for %s\n", message.To) //nolint:errcheck // best-effort stdout
	return 0
}

// notifyPeerMail requests a recipient turn for a stored message that the peer
// city kid sent, decided as the receiving city decides that peer's notify
// request through its API: a recipient with a wake list is asked only when
// the list names city:<kid>, as that sender; one with no list gets the
// explicit request. The message must be filed as mail from that city, its
// sender starting with <kid>/. It reports whether a turn was requested and
// the policy's reason when it gave one. An error means the request could not
// be made as asked: the message is not the peer's, the recipient could not
// be looked up, the explicit request failed, or the policy failed to ask
// rather than declined; a turn may still have been requested in part.
func notifyPeerMail(p localMailWakePolicy, message mail.Message, kid string, now time.Time, host mailWakeHost, explicit nudgeFunc) (bool, string, error) {
	if !strings.HasPrefix(message.From, kid+"/") {
		return false, "", fmt.Errorf("message %s is filed from %q, not as mail from %s", message.ID, message.From, kid)
	}
	if message.To == "human" {
		return false, "", nil
	}
	if p.cfg != nil && slices.ContainsFunc(p.cfg.Agents, func(a config.Agent) bool { return len(a.MailWakeFrom) > 0 }) {
		_, list, err := p.recipientWakeList(message)
		if err != nil {
			return false, "", fmt.Errorf("looking up the recipient's wake list: %w", err)
		}
		if len(list) > 0 {
			peer := config.MailWakePeer(kid)
			if !slices.Contains(list, peer) {
				return false, mailWakeNotListed, nil
			}
			asked, reason := p.request(message, peer, mailWakeSender{peer, peer}, now, host)
			if reason != "" && !mailWakeDeclines[reason] {
				return asked, reason, fmt.Errorf("asking for the turn failed: %s", reason)
			}
			return asked, reason, nil
		}
	}
	if err := explicit(message.To, message.ID); err != nil {
		return false, "", err
	}
	return true, "", nil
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
