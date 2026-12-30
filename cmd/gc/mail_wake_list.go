package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

type mailWakeSender struct {
	agent string
	key   string
}

type mailWakeFacts struct {
	recipientID string
	human       bool
	running     bool
	named       bool
	managed     bool
	block       string
	ordinary    bool
}

type mailWakeAction int

const (
	mailWakeNone mailWakeAction = iota
	mailWakeRemind
	mailWakeStart
	mailWakeCreate
)

func decideMailWake(agent config.Agent, sender mailWakeSender, facts mailWakeFacts, incoming, outgoing []session.MailWakeEntry, now time.Time) (mailWakeAction, string) {
	if facts.human || sender.key == "" || !slices.Contains(agent.MailWakeFrom, sender.agent) {
		return mailWakeNone, ""
	}
	if facts.block != "" {
		return mailWakeNone, facts.block
	}
	action := mailWakeRemind
	if !facts.running {
		switch {
		case !agent.MailWakeStart:
			return mailWakeNone, "start-disabled"
		case !facts.named:
			return mailWakeNone, "unnamed"
		case !facts.managed:
			return mailWakeNone, "unmanaged"
		case facts.recipientID == "":
			action = mailWakeCreate
		case !facts.ordinary:
			return mailWakeNone, "sleep-state"
		default:
			action = mailWakeStart
		}
	}
	cutoff := now.Add(-session.MailWakeWindow)
	for _, entry := range outgoing {
		if entry.Sender == facts.recipientID && entry.At.After(cutoff) {
			return mailWakeNone, "return-hop"
		}
	}
	count := 0
	for _, entry := range incoming {
		if entry.Sender == sender.key && entry.At.After(cutoff) {
			count++
		}
	}
	if count >= 3 {
		return mailWakeNone, "budget"
	}
	return action, ""
}

// mailWakeOutcome is how the wake policy answered one request.
type mailWakeOutcome int

const (
	// mailWakeDeclined: the policy's own rules give no turn. The sender is
	// not listed, the budget is spent, a return hop would follow, or the
	// recipient's settings or session state rule a wake out.
	mailWakeDeclined mailWakeOutcome = iota
	// mailWakeAsked: a turn was requested.
	mailWakeAsked
	// mailWakeFailed: a read or write of a store, a lookup or a delivery
	// failed, so the policy could not finish deciding or asking.
	mailWakeFailed
)

// String names the outcome as gc mail notify reports it.
func (o mailWakeOutcome) String() string {
	switch o {
	case mailWakeAsked:
		return "asked"
	case mailWakeFailed:
		return "failed"
	}
	return "declined"
}

// mailWakeResult is the policy's answer to one request. Each place the policy
// answers sets its outcome; no caller reads the reason to learn it. asked
// reports whether a turn was requested, in full or in part (a named session
// created before a later step failed or declined); reason is the short word
// a diagnostic prints, and may be empty. A request that created the
// recipient's named session before a block or a spent budget stopped it is
// asked, with that reason as a note: the session will start.
type mailWakeResult struct {
	outcome mailWakeOutcome
	asked   bool
	reason  string
	// cause is the error behind a failed answer, when there was one.
	cause error
}

func mailWakeDecline(reason string) mailWakeResult {
	return mailWakeResult{outcome: mailWakeDeclined, reason: reason}
}

func mailWakeAskedTurn(reason string) mailWakeResult {
	return mailWakeResult{outcome: mailWakeAsked, asked: true, reason: reason}
}

func mailWakeFailedAsk(asked bool, reason string, cause error) mailWakeResult {
	return mailWakeResult{outcome: mailWakeFailed, asked: asked, reason: reason, cause: cause}
}

// mailWakeRecordAttempts bounds how often one request reads the wake history
// again after a concurrent request for the same recipient recorded first.
const mailWakeRecordAttempts = 5

// mailWakeHost is what a receiving controller already holds for a turn
// request that arrived through its API: its open session provider, the nudge
// store its storage routes resolve to, the lock under which it reads the wake
// history, decides and records, and whether another live delivery to the
// same recipient is in flight. A local command leaves these at zero, opens
// its own provider, queues through its own store and takes no lock.
type mailWakeHost struct {
	provider  runtime.Provider
	nudges    beads.NudgesStore
	reserve   sync.Locker
	queueOnly bool
	patience  *nudgeLockPatience // nil for a caller that asks again by itself
}

// localMailWake runs after a successful send or reply.
type localMailWake func(mail.Message) bool

var errMailReminderWithdrawn = errors.New("mail reminder withdrawn")

// notifyStoredMail asks for the turn a stored mail wants: the one explicit
// requests, else the one the recipient's wake list allows. failure is set when
// an explicit request got no turn; human has no session to give one.
func notifyStoredMail(message mail.Message, explicit nudgeFunc, list localMailWake) (asked bool, failure *mailNotifyFailure) {
	if message.To == "human" {
		return false, nil
	}
	if explicit != nil {
		if err := explicit(message.To, message.ID); err != nil {
			failed := newMailNotifyFailure(message.ID, message.To, err)
			return false, &failed
		}
		return true, nil
	}
	return list != nil && list(message), nil
}

type localMailWakePolicy struct {
	cityPath string
	cfg      *config.City
	work     beads.Store
	sessions beads.Store
	front    *session.Store
	mail     mail.Provider
}

func newLocalMailWake(cityPath string, cfg *config.City, store, sessions beads.Store, mp mail.Provider, sender, senderID, command string, stderr io.Writer, now func() time.Time) localMailWake {
	if cfg == nil || store == nil || sessions == nil || !slices.ContainsFunc(cfg.Agents, func(a config.Agent) bool { return len(a.MailWakeFrom) > 0 }) {
		return nil
	}
	p := localMailWakePolicy{cityPath, cfg, store, sessions, sessionFrontDoor(sessions), mp}
	return func(message mail.Message) bool {
		identity := p.sender(sender, senderID, message.FromSessionID)
		if identity.key == "" || message.To == "human" {
			return false
		}
		result := p.request(message, sender, identity, now().UTC(), mailWakeHost{patience: &nudgeLockPatience{}})
		if result.reason != "" {
			fmt.Fprintf(stderr, "%s: %s: %s\n", command, message.To, result.reason) //nolint:errcheck // best-effort stderr
		}
		return result.asked
	}
}

func (p localMailWakePolicy) agent(info session.Info) (config.Agent, bool) {
	for _, name := range []string{info.AgentName, info.Template} {
		if name == "" {
			continue
		}
		a, ok := resolveAgentIdentity(p.cfg, name, "")
		if !ok {
			continue
		}
		identity := agentutil.RoutedToIdentity(&a)
		for _, configured := range p.cfg.Agents {
			if configured.QualifiedName() == identity {
				return configured, true
			}
		}
		// A generic rig template is stored once in config. Its sessions
		// carry a rig-qualified identity synthesized by the resolver.
		_, template := config.ParseQualifiedName(identity)
		if generic := config.FindAgent(p.cfg, template); generic != nil && generic.Dir == "" && generic.Scope == "rig" {
			return *generic, true
		}
	}
	return config.Agent{}, false
}

func (p localMailWakePolicy) sender(address, resolved, stamped string) mailWakeSender {
	if address == controllerMailIdentity {
		return mailWakeSender{}
	}
	// An order of the city is no agent a list can name. Its mail counts as a
	// local command's, which a list names with human. When the orders cannot be
	// read, the sender stays unknown and asks for no turn.
	order, _ := isCityOrderSender(p.cityPath, p.cfg, address)
	if (address == "human" || order) && resolved == "" {
		return mailWakeSender{"human", "human"}
	}
	id := firstNonEmpty(resolved, stamped)
	if id == "" {
		return mailWakeSender{}
	}
	info, err := p.front.Get(id)
	if err != nil {
		return mailWakeSender{}
	}
	a, ok := p.agent(info)
	if !ok {
		return mailWakeSender{}
	}
	// A rig name is free text, so a qualified name can start like a peer
	// entry. Only a verified key is a peer city: such an agent sends no wake.
	if _, peer := config.MailWakePeerKid(a.QualifiedName()); peer {
		return mailWakeSender{}
	}
	return mailWakeSender{a.QualifiedName(), id}
}

func (p localMailWakePolicy) request(message mail.Message, address string, sender mailWakeSender, now time.Time, host mailWakeHost) mailWakeResult {
	sp := host.provider
	city := loadedCityName(p.cfg, p.cityPath)
	id := message.ToSessionID
	var err error
	if id == "" {
		id, err = resolveSessionIDAllowClosedWithConfig(p.cityPath, p.cfg, p.sessions, message.To)
	}
	var info session.Info
	var a config.Agent
	var facts mailWakeFacts
	if err == nil {
		info, err = p.front.Get(id)
		if err != nil {
			return mailWakeFailedAsk(false, "", err)
		}
		var ok bool
		a, ok = p.agent(info)
		if !ok {
			return mailWakeDecline("")
		}
		facts.recipientID = id
		facts.named = configuredNamedSessionBeadHasSpecInfo(info, p.cfg, city)
	} else {
		if !errors.Is(err, session.ErrSessionNotFound) {
			return mailWakeFailedAsk(false, "", err)
		}
		spec, ok, lookupErr := findNamedSessionSpecForTarget(p.cfg, city, message.To)
		if lookupErr != nil {
			return mailWakeFailedAsk(false, "", lookupErr)
		}
		if !ok || spec.Agent == nil {
			return mailWakeDecline("")
		}
		a = *spec.Agent
		if !slices.Contains(a.MailWakeFrom, sender.agent) {
			return mailWakeDecline("")
		}
		closed, lookupErr := session.HasClosedOrArchivedNamedSession(p.sessions, spec.Identity)
		if lookupErr != nil {
			return mailWakeFailedAsk(false, "lookup", lookupErr)
		}
		if closed {
			return mailWakeDecline("closed")
		}
		facts.named = true
	}
	if !slices.Contains(a.MailWakeFrom, sender.agent) {
		return mailWakeDecline("")
	}
	// Generic rig templates share one configured sender-list identity. Bind
	// the recipient copy to its concrete rig for the controller's predicate.
	if a.Scope == "rig" && a.Dir == "" {
		for _, identity := range []string{info.Template, info.ConfiguredNamedIdentity, info.AgentName} {
			if dir, _ := config.ParseQualifiedName(identity); dir != "" {
				a.Dir = dir
				break
			}
		}
	}
	if isAgentEffectivelySuspendedWith(p.cfg, p.cityPath, &a, loadSuspensionStateBestEffort(p.cityPath)) {
		return mailWakeDecline("suspended")
	}
	var target nudgeTarget
	if facts.recipientID != "" {
		wait, waitErr := p.front.HasOpenMailWakeWait(id)
		if waitErr != nil {
			return mailWakeFailedAsk(false, "wait-lookup", waitErr)
		}
		if block := session.MailWakeBlock(info, wait, false); block != "" {
			return mailWakeDecline(block)
		}
		target = resolveNudgeTargetFromSessionInfo(p.cityPath, p.cfg, info)
		if sp == nil {
			ctx := sessionProviderContextForCity(p.cfg, p.cityPath, os.Getenv("GC_SESSION"))
			sp, err = newSessionProviderFromContext(ctx, newSessionBeadSnapshotFromInfos([]session.Info{info}))
			if err != nil {
				return mailWakeFailedAsk(false, "provider", err)
			}
		}
		obs, observeErr := workerObserveNudgeTarget(target, p.sessions, sp)
		if observeErr != nil {
			return mailWakeFailedAsk(false, "observe", observeErr)
		}
		facts.running = obs.Running
		facts.ordinary = session.MailWakeBlock(info, wait, true) == ""
	}
	if !facts.running && a.MailWakeStart && facts.named {
		facts.managed = p.cityPath != "" && nudgeCityUsesManagedReconciler(p.cityPath)
	}
	action, reason := decideMailWake(a, sender, facts, nil, nil, now)
	if action == mailWakeNone {
		return mailWakeDecline(reason)
	}
	var incoming, outgoing []session.MailWakeEntry
	if id != "" {
		incoming, err = p.front.MailWakeHistory(id)
		if err != nil {
			return mailWakeFailedAsk(false, "history", err)
		}
	}
	// Only a local session has a history of its own to check for a return
	// hop. A peer city's lives in the other city.
	if _, peer := config.MailWakePeerKid(sender.agent); !peer && sender.key != "human" {
		outgoing, err = p.front.MailWakeHistory(sender.key)
		if err != nil {
			return mailWakeFailedAsk(false, "history", err)
		}
	}
	action, reason = decideMailWake(a, sender, facts, incoming, outgoing, now)
	if action == mailWakeNone {
		return mailWakeDecline(reason)
	}
	// A request the history refuses was answered above without waiting. One
	// that may proceed is counted one at a time by its controller: under the
	// lock it reads the history again, decides again and records. The lock
	// is released before any delivery.
	reserved := func() {}
	if host.reserve != nil {
		host.reserve.Lock()
		reserved = sync.OnceFunc(host.reserve.Unlock)
	}
	defer reserved()
	if host.reserve != nil && id != "" {
		if incoming, err = p.front.MailWakeHistory(id); err != nil {
			return mailWakeFailedAsk(false, "history", err)
		}
		if action, reason = decideMailWake(a, sender, facts, incoming, outgoing, now); action == mailWakeNone {
			return mailWakeDecline(reason)
		}
	}
	created := action == mailWakeCreate
	if created {
		id, err = resolveSessionIDWithOptions(p.cityPath, p.cfg, p.sessions, message.To, namedSessionResolveOptions{materialize: true, provider: sp})
		if err != nil {
			return mailWakeFailedAsk(false, "create", err)
		}
		info, err = p.front.Get(id)
		if err != nil {
			return mailWakeFailedAsk(true, "lookup", err)
		}
		wait, err := p.front.HasOpenMailWakeWait(id)
		if err != nil {
			return mailWakeFailedAsk(true, "wait-lookup", err)
		}
		if block := session.MailWakeBlock(info, wait, false); block != "" {
			// The session is created, so a turn is requested in part; the block
			// is a note, as the API reports it.
			return mailWakeAskedTurn(block)
		}
		target = resolveNudgeTargetFromSessionInfo(p.cityPath, p.cfg, info)
	}
	for attempt := 1; ; attempt++ {
		err = p.front.RecordMailWake(id, incoming, session.MailWakeEntry{Sender: sender.key, At: now})
		if err == nil {
			break
		}
		if !errors.Is(err, session.ErrMailWakeHistoryChanged) || attempt == mailWakeRecordAttempts {
			return mailWakeFailedAsk(created, "history-write", err)
		}
		// A concurrent request for this recipient recorded first. Count the
		// budget against what it wrote, then reserve again.
		if incoming, err = p.front.MailWakeHistory(id); err != nil {
			return mailWakeFailedAsk(created, "history", err)
		}
		if again, reason := decideMailWake(a, sender, facts, incoming, outgoing, now); again == mailWakeNone {
			if created {
				return mailWakeAskedTurn(reason)
			}
			return mailWakeDecline(reason)
		}
	}
	reserved()
	item := mailReminderItem(target, address, message.ID, now)
	if action == mailWakeRemind && !host.queueOnly {
		var landed bool
		ctx := runtime.WithNudgeDeliveryCheck(context.Background(), func() error {
			_, blocked, err := blockedQueuedMailNudgeReason(p.mail, item)
			if err != nil {
				return err
			}
			if blocked {
				return errMailReminderWithdrawn
			}
			return nil
		})
		item, landed, err = deliverLiveMailReminder(ctx, target, p.sessions, sp, item)
		if errors.Is(err, errMailReminderWithdrawn) {
			return mailWakeDecline("")
		}
		if errors.Is(err, errMailAlreadyListed) {
			return mailWakeAskedTurn("")
		}
		if err != nil {
			return mailWakeFailedAsk(false, "delivery", err)
		}
		if landed {
			return mailWakeAskedTurn("")
		}
	}
	nudges := host.nudges
	if nudges.Store == nil {
		nudges = cliNudgesStore(p.work, p.cfg, p.cityPath)
	}
	if err := enqueueQueuedNudgePatiently(p.cityPath, nudges, item, clock.Real{}, host.patience); err != nil {
		if action == mailWakeRemind {
			_ = releaseLiveNudgeReservation(target, sp, item.ID)
		}
		return mailWakeFailedAsk(created, "queue", err)
	}
	switch action {
	case mailWakeStart:
		asked, err := p.front.RequestMailWake(id, now)
		if err != nil || !asked {
			if err := rollbackQueuedNudge(p.cityPath, nudgeFrontDoor(nudges), item, "mail wake refused"); err != nil {
				return mailWakeFailedAsk(false, "rollback", err)
			}
			if err != nil {
				return mailWakeFailedAsk(false, "wake-request", err)
			}
			return mailWakeDecline("wake-refused")
		}
		if err := nudgePokeController(p.cityPath); err != nil {
			return mailWakeAskedTurn("poke")
		}
	case mailWakeRemind:
		maybeStartNudgePoller(target)
	}
	return mailWakeAskedTurn("")
}
