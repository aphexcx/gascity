package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// relayNotifyCity is a receiving city whose configured agents each run one
// idle session, for mail a peer city sent through the mail relay.
type relayNotifyCity struct {
	t        *testing.T
	dir      string
	cfg      *config.City
	store    beads.Store
	mp       mail.Provider
	sp       *runtime.Fake
	sessions map[string]session.Info
	now      time.Time
	explicit []string
}

func newRelayNotifyCity(t *testing.T, agents ...config.Agent) *relayNotifyCity {
	t.Helper()
	clearGCEnv(t)
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_BEADS", "file")
	oldPoller := startNudgePoller
	startNudgePoller = func(string, string, string) error { return nil }
	t.Cleanup(func() { startNudgePoller = oldPoller })
	fake := runtime.NewFake()
	oldBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return fake, nil
	}
	t.Cleanup(func() { buildSessionProviderByName = oldBuild })
	store := beads.NewMemStore()
	c := &relayNotifyCity{
		t: t, dir: t.TempDir(), store: store, mp: beadmail.New(store), sp: fake,
		cfg:      &config.City{Workspace: config.Workspace{Name: "alpha"}, Agents: agents},
		sessions: make(map[string]session.Info), now: time.Now().UTC(),
	}
	for _, a := range agents {
		mgr := newSessionManagerWithConfig(c.dir, store, fake, c.cfg)
		info, err := mgr.CreateSession(context.Background(), session.CreateOptions{
			Template: a.Name, Title: a.Name, Command: "echo", WorkDir: c.dir, Provider: "claude",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := mgr.Start(context.Background(), info.ID, "", runtime.Config{WorkDir: c.dir}); err != nil {
			t.Fatal(err)
		}
		fake.WaitForIdleErrors[info.SessionName] = nil
		c.sessions[a.Name] = info
	}
	return c
}

// relayed files a mail as the relay agent does: the sender is the peer
// city, a slash and the sender the mail writes.
func (c *relayNotifyCity) relayed(from, to string) mail.Message {
	c.t.Helper()
	m, err := c.mp.Send(from, c.sessions[to].ID, "update", "body")
	if err != nil {
		c.t.Fatal(err)
	}
	return m
}

// answer runs the relay's request through notifyPeerMail.
func (c *relayNotifyCity) answer(m mail.Message, peer string) (mailWakeResult, error) {
	policy := localMailWakePolicy{c.dir, c.cfg, c.store, c.store, sessionFrontDoor(c.store), c.mp}
	explicit := func(to, id string) error {
		c.explicit = append(c.explicit, to+" "+id)
		return nil
	}
	return notifyPeerMail(policy, m, peer, c.now, mailWakeHost{}, explicit)
}

// notify reports whether a turn was requested, the policy's reason, and the
// error of a failed answer.
func (c *relayNotifyCity) notify(m mail.Message, peer string) (bool, string, error) {
	result, err := c.answer(m, peer)
	return result.asked, result.reason, err
}

func (c *relayNotifyCity) typed(name string) []string {
	var messages []string
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "NudgeNow" && call.Name == c.sessions[name].SessionName {
			messages = append(messages, call.Message)
		}
	}
	return messages
}

func (c *relayNotifyCity) history(name string) []string {
	c.t.Helper()
	entries, err := sessionFrontDoor(c.store).MailWakeHistory(c.sessions[name].ID)
	if err != nil {
		c.t.Fatal(err)
	}
	senders := make([]string, 0, len(entries))
	for _, entry := range entries {
		senders = append(senders, entry.Sender)
	}
	return senders
}

func (c *relayNotifyCity) queued() int {
	c.t.Helper()
	items, err := c.store.List(beads.ListQuery{Label: nudgeBeadLabel, TierMode: beads.TierBoth})
	if err != nil {
		c.t.Fatal(err)
	}
	return len(items)
}

// failingStore fails chosen reads and writes of one bead, for the policy's
// failures to ask: every read of the bead after its first n succeed, and every
// update of it.
type failingStore struct {
	beads.Store
	id         string
	readsOK    int
	failUpdate bool
	reads      int
}

func (s *failingStore) Get(id string) (beads.Bead, error) {
	if id == s.id && s.readsOK > 0 {
		s.reads++
		if s.reads > s.readsOK {
			return beads.Bead{}, errors.New("store read failed")
		}
	}
	return s.Store.Get(id)
}

func (s *failingStore) Update(id string, opts beads.UpdateOpts) error {
	if id == s.id && s.failUpdate {
		return errors.New("store write failed")
	}
	return s.Store.Update(id, opts)
}

// decision runs the relay's request and says how the policy answered it:
// asked, declined, or failed, the policy's reason, and a failure's error.
func (c *relayNotifyCity) decision(m mail.Message, peer string) (string, string, error) {
	result, err := c.answer(m, peer)
	if (result.outcome == mailWakeFailed) != (err != nil) {
		c.t.Fatalf("outcome %s with error %v: a failed answer and only a failed answer carries an error", result.outcome, err)
	}
	return result.outcome.String(), result.reason, err
}

// gf-2axm: ONE TABLE of the states a listed recipient can be in and how the
// policy answers a relay mail from the peer it lists. Every state that rules a
// wake out is a decline (exit 0, no tell fault), the eight the gate named
// first; a store read or write that fails is a failure, never a decline.
func TestRelayMailWakeStateTable(t *testing.T) {
	type state struct {
		name   string
		meta   map[string]string // set on the recipient's session before the mail
		setup  func(c *relayNotifyCity, info session.Info)
		want   string // asked, declined or failed
		reason string // the policy's reason, for a decline
		cause  string // what a failure's error names
	}
	block := func(name, key, value, reason string) state {
		return state{name: name, meta: map[string]string{key: value}, want: "declined", reason: reason}
	}
	namedAsleep := func(c *relayNotifyCity, info session.Info) {
		c.cfg.Agents[0].MailWakeStart = true
		c.cfg.NamedSessions = []config.NamedSession{{Template: "listener"}}
		managed, poke := nudgeCityUsesManagedReconciler, nudgePokeController
		nudgeCityUsesManagedReconciler = func(string) bool { return true }
		nudgePokeController = func(string) error { return nil }
		c.t.Cleanup(func() { nudgeCityUsesManagedReconciler, nudgePokeController = managed, poke })
		for key, value := range map[string]string{
			"state": "asleep", "sleep_reason": "idle", "configured_named_session": "true",
			"configured_named_identity": "listener", "configured_named_mode": "on_demand",
		} {
			if err := c.store.SetMetadata(info.ID, key, value); err != nil {
				c.t.Fatal(err)
			}
		}
		if err := c.sp.Stop(info.SessionName); err != nil {
			c.t.Fatal(err)
		}
	}
	for _, tc := range []state{
		// The eight ordinary state blocks the gate and the read named.
		block("drained", "state", "drained", "drained"),
		block("quarantined", "state", "quarantined", "quarantined"),
		block("archived", "state", "archived", "archived"),
		block("closing", "state", "closing", "closing"),
		block("rate_limit", "sleep_reason", "rate_limit", "rate_limit"),
		block("context-churn", "sleep_reason", "context-churn", "context-churn"),
		block("user-hold", "sleep_reason", "user-hold", "user-hold"),
		block("wait-hold", "sleep_reason", "wait-hold", "wait-hold"),
		// The blocks that were already declines stay declines.
		block("suspended", "state", "suspended", "suspended"),
		block("held", "held_until", "later", "held"),
		block("quarantined until", "quarantined_until", "later", "quarantine"),
		block("asleep for quarantine", "sleep_reason", "quarantine", "quarantine"),
		block("asleep drained", "sleep_reason", "drained", "drained"),
		block("waiting", "wait_hold", "true", "wait"),
		block("stopping", "sleep_intent", "idle-stop-pending", "sleep-intent"),
		// A recipient free to take a turn is asked.
		{name: "idle", want: "asked"},
		// Failures to ask.
		{name: "recipient unreadable after its list", want: "failed", cause: "store read failed", setup: func(c *relayNotifyCity, info session.Info) {
			c.store = &failingStore{Store: c.store, id: info.ID, readsOK: 2}
		}},
		{name: "start request not written", want: "failed", cause: "store write failed", setup: func(c *relayNotifyCity, info session.Info) {
			namedAsleep(c, info)
			c.store = &failingStore{Store: c.store, id: info.ID, failUpdate: true}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRelayNotifyCity(t,
				config.Agent{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"city:hub"}},
			)
			info := c.sessions["listener"]
			for key, value := range tc.meta {
				if err := c.store.SetMetadata(info.ID, key, value); err != nil {
					t.Fatal(err)
				}
			}
			m := c.relayed("hub/writer", "listener")
			if tc.setup != nil {
				tc.setup(c, info)
			}
			got, reason, err := c.decision(m, "hub")
			if got != tc.want || (tc.want == "declined" && reason != tc.reason) {
				t.Fatalf("answered %s (reason %q), want %s (reason %q)", got, reason, tc.want, tc.reason)
			}
			if tc.cause != "" && (err == nil || !strings.Contains(err.Error(), tc.cause)) {
				t.Fatalf("failure %v does not name its cause %q", err, tc.cause)
			}
		})
	}
}

// gf-gunk: a recipient whose wake list names only human is not woken by mail
// a pinned peer sent through the relay, whatever sender the mail writes, and
// the mail stays filed.
func TestRelayMailDoesNotWakeAHumanOnlyList(t *testing.T) {
	c := newRelayNotifyCity(t,
		config.Agent{Name: "reader", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"human"}},
		config.Agent{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"human", "city:hub"}},
	)
	for _, from := range []string{"hub/writer", "hub/human"} {
		m := c.relayed(from, "reader")
		notified, reason, err := c.notify(m, "hub")
		if err != nil || notified || reason != mailWakeNotListed {
			t.Fatalf("from %q: notified=%t reason=%q err=%v, want declined as %s", from, notified, reason, err, mailWakeNotListed)
		}
		if stored, err := c.mp.Get(m.ID); err != nil || stored.Read {
			t.Fatalf("from %q: the mail is not left unread: read=%t err=%v", from, stored.Read, err)
		}
	}
	if typed := c.typed("reader"); len(typed) != 0 {
		t.Errorf("typed at the recipient: %q", typed)
	}
	if history := c.history("reader"); len(history) != 0 {
		t.Errorf("wake recorded under %q", history)
	}
	if n := c.queued(); n != 0 {
		t.Errorf("%d reminder(s) queued", n)
	}
	if len(c.explicit) != 0 {
		t.Errorf("a listed recipient took the explicit path: %q", c.explicit)
	}
}

// gf-gunk: a recipient whose wake list names the peer city is woken by that
// city's relay mail. The wake is recorded and announced under the peer city,
// never under the sender the mail writes, and it spends the peer's budget of
// three in the window. Another peer city is not on the list.
func TestRelayMailWakesAListThatNamesThePeerCity(t *testing.T) {
	c := newRelayNotifyCity(t,
		config.Agent{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"human", "city:hub"}},
	)
	for i := range 3 {
		notified, reason, err := c.notify(c.relayed("hub/human", "listener"), "hub")
		if err != nil || !notified || reason != "" {
			t.Fatalf("mail %d: notified=%t reason=%q err=%v", i+1, notified, reason, err)
		}
	}
	if notified, reason, err := c.notify(c.relayed("hub/writer", "listener"), "hub"); err != nil || notified || reason != "budget" {
		t.Fatalf("fourth mail: notified=%t reason=%q err=%v, want declined as budget", notified, reason, err)
	}
	if notified, reason, err := c.notify(c.relayed("beta/writer", "listener"), "beta"); err != nil || notified || reason != mailWakeNotListed {
		t.Fatalf("another peer: notified=%t reason=%q err=%v, want declined as %s", notified, reason, err, mailWakeNotListed)
	}
	if history := c.history("listener"); !slices.Equal(history, []string{"city:hub", "city:hub", "city:hub"}) {
		t.Errorf("wakes recorded under %q, want city:hub three times", history)
	}
	typed := c.typed("listener")
	if len(typed) != 3 {
		t.Fatalf("%d reminder(s) typed, want 3", len(typed))
	}
	for _, message := range typed {
		if !strings.Contains(message, "You have mail from city:hub") || strings.Contains(message, "human") || strings.Contains(message, "writer") {
			t.Errorf("reminder %q does not name the peer city alone", message)
		}
	}
	if len(c.explicit) != 0 {
		t.Errorf("a listed recipient took the explicit path: %q", c.explicit)
	}
}

// A wake list that names the peer, but whose turn cannot be asked for, is a
// failure the caller must see, never a decline: here the recipient's session
// provider cannot be built.
func TestRelayMailWakeFailureIsNotADecline(t *testing.T) {
	c := newRelayNotifyCity(t,
		config.Agent{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"city:hub"}},
	)
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return nil, errors.New("provider unavailable")
	}
	notified, reason, err := c.notify(c.relayed("hub/writer", "listener"), "hub")
	if err == nil || notified || reason != "provider" {
		t.Fatalf("notified=%t reason=%q err=%v, want a provider failure", notified, reason, err)
	}
	if history := c.history("listener"); len(history) != 0 {
		t.Errorf("a failed request recorded a wake: %q", history)
	}
}

// gc mail notify asks for a turn only for mail the named peer city sent, as
// the relay files it: the peer city, a slash and the written sender.
func TestRelayMailNotifyRefusesMailNotFromThePeer(t *testing.T) {
	c := newRelayNotifyCity(t,
		config.Agent{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"city:hub"}},
	)
	for _, from := range []string{"beta/writer", "writer", "hubx/writer", "human"} {
		notified, _, err := c.notify(c.relayed(from, "listener"), "hub")
		if err == nil || notified {
			t.Fatalf("from %q: notified=%t err=%v, want refused", from, notified, err)
		}
	}
	if history := c.history("listener"); len(history) != 0 {
		t.Errorf("mail not from the peer recorded a wake: %q", history)
	}
	if typed := c.typed("listener"); len(typed) != 0 {
		t.Errorf("mail not from the peer typed a reminder: %q", typed)
	}
	if len(c.explicit) != 0 {
		t.Errorf("mail not from the peer took the explicit path: %q", c.explicit)
	}
}

// A recipient with no wake list is asked by the ordinary explicit request, as
// the receiving city answers a peer's API request for it. Mail for human asks
// for nothing.
func TestRelayMailToAnUnlistedRecipientIsAnExplicitRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		agents []config.Agent
	}{
		{"no list in the city", []config.Agent{{Name: "reader", Provider: "claude", StartCommand: "echo"}}},
		{"another agent has a list", []config.Agent{
			{Name: "reader", Provider: "claude", StartCommand: "echo"},
			{Name: "listener", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"human"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRelayNotifyCity(t, tc.agents...)
			m := c.relayed("hub/writer", "reader")
			notified, reason, err := c.notify(m, "hub")
			if err != nil || !notified || reason != "" {
				t.Fatalf("notified=%t reason=%q err=%v", notified, reason, err)
			}
			if want := []string{m.To + " " + m.ID}; !slices.Equal(c.explicit, want) {
				t.Fatalf("explicit requests %q, want %q", c.explicit, want)
			}
			if history := c.history("reader"); len(history) != 0 {
				t.Errorf("an explicit request spent a list wake: %q", history)
			}
			forHuman, err := c.mp.Send("hub/writer", "human", "update", "body")
			if err != nil {
				t.Fatal(err)
			}
			if notified, reason, err := c.notify(forHuman, "hub"); err != nil || notified || reason != "" {
				t.Fatalf("mail for human: notified=%t reason=%q err=%v", notified, reason, err)
			}
			if len(c.explicit) != 1 {
				t.Fatalf("mail for human asked for a turn: %q", c.explicit)
			}
		})
	}
}

// newMailNotifyCLICity is a city on disk with two named recipients: reader,
// whose list names only human, and listener, whose list names city:hub; both
// may be started by listed mail. notify runs gc mail notify with the args.
func newMailNotifyCLICity(t *testing.T) (string, beads.Store, mail.Provider, func(args ...string) (int, string, string)) {
	t.Helper()
	return mailNotifyCLIWithConfig(t, `[workspace]
name = "alpha"
[[agent]]
name = "reader"
provider = "codex"
start_command = "echo"
mail_wake_from = ["human"]
mail_wake_start = true
[[agent]]
name = "listener"
provider = "codex"
start_command = "echo"
mail_wake_from = ["human", "city:hub"]
mail_wake_start = true
[[agent]]
name = "quiet"
provider = "codex"
start_command = "echo"
mail_wake_start = true
[[named_session]]
template = "quiet"
[[named_session]]
template = "reader"
[[named_session]]
template = "listener"
`)
}

func mailNotifyCLIWithConfig(t *testing.T, cfg string) (string, beads.Store, mail.Provider, func(args ...string) (int, string, string)) {
	t.Helper()
	dir := t.TempDir()
	clearGCEnv(t)
	t.Setenv("GC_CITY", dir)
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "beads")
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	startSessionResetTestController(t, dir)
	store := openNudgeBeadStore(dir).Store
	mp := beadmail.New(store)
	notify := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := run(append([]string{"mail", "notify"}, args...), &out, &stderr)
		return code, out.String(), stderr.String()
	}
	return dir, store, mp, notify
}

// gc mail notify is the command the relay agent runs after it files a mail:
// a list of only human declines the peer and leaves the named session
// uncreated; a list that names the peer city starts it, recorded under the
// peer city. A peer id the wake list could never name is refused.
func TestMailNotifyCommand(t *testing.T) {
	dir, store, mp, notify := newMailNotifyCLICity(t)
	city, err := loadCityConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	toReader, err := mp.Send("hub/human", "reader", "update", "body")
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr := notify("--peer=hub", "--", toReader.ID)
	if code != 0 || !strings.Contains(stderr, "reader: "+mailWakeNotListed) || !strings.Contains(out, "No turn requested for reader") {
		t.Fatalf("human-only list: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if _, err := resolveSessionIDWithConfig(dir, city, store, "reader"); err == nil {
		t.Fatal("a declined peer created the recipient's session")
	}

	toListener, err := mp.Send("hub/writer", "listener", "update", "body")
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr = notify("--peer=hub", "--", toListener.ID)
	if code != 0 || !strings.Contains(out, "Requested a turn for listener") {
		t.Fatalf("listed peer: code=%d stdout=%q stderr=%q", code, out, stderr)
	}
	id, err := resolveSessionIDWithConfig(dir, city, store, "listener")
	if err != nil {
		t.Fatalf("the listed peer did not start the named session: %v", err)
	}
	b, err := store.Get(id)
	if err != nil || b.Metadata["state"] != "start-pending" {
		t.Fatalf("listener session: %+v (%v)", b.Metadata, err)
	}
	history, err := sessionFrontDoor(store).MailWakeHistory(id)
	if err != nil || len(history) != 1 || history[0].Sender != "city:hub" {
		t.Fatalf("listener wake history = %v, %v", history, err)
	}

	for _, peer := range []string{"", "city:hub", " hub", "hub,beta"} {
		if code, out, stderr := notify("--peer="+peer, "--", toListener.ID); code == 0 {
			t.Errorf("peer %q: code=0 stdout=%q stderr=%q", peer, out, stderr)
		}
	}
	if code, out, stderr := notify("--", toListener.ID); code == 0 {
		t.Errorf("no peer: code=0 stdout=%q stderr=%q", out, stderr)
	}
	if code, out, stderr := notify("--peer=hub", "--", "gc-missing"); code == 0 {
		t.Errorf("missing mail: code=0 stdout=%q stderr=%q", out, stderr)
	}
}

// gf-2axm: with --json the command answers how the policy decided, the relay
// agent's typed record of the wake: declined, with the policy's reason, for a
// list that does not name the peer; asked for one that does; a JSON error and
// exit 1 for a failure.
func TestMailNotifyRequiresListedPeer(t *testing.T) {
	_, _, mp, notify := newMailNotifyCLICity(t)
	for _, tc := range []struct{ to, outcome, reason string }{
		{"quiet", "declined", mailWakeNotListed},
		{"reader", "declined", mailWakeNotListed},
		{"listener", "asked", ""},
	} {
		m, err := mp.Send("hub/human", tc.to, "update", "body")
		if err != nil {
			t.Fatal(err)
		}
		code, out, stderr := notify("--json", "--require-listed", "--peer=hub", "--", m.ID)
		var result mailNotifyResult
		if err := json.Unmarshal([]byte(out), &result); err != nil || code != 0 || result.ID != m.ID ||
			result.Outcome != tc.outcome || result.Reason != tc.reason {
			t.Fatalf("%s: code=%d stdout=%q stderr=%q err=%v", tc.to, code, out, stderr, err)
		}
	}
}

// TestMailNotifyFailsOnABusyNudgeQueue pins what the mail relay is answered while
// another process holds the nudge queue's lock: a failure, and nothing is laid
// beside the queue. The relay keeps the request in its own list and asks again,
// so a request that waited beside the queue too would be made twice.
func TestMailNotifyFailsOnABusyNudgeQueue(t *testing.T) {
	dir, _, mp, notify := newMailNotifyCLICity(t)
	wait := nudgeQueueLockWait
	nudgeQueueLockWait = 10 * time.Millisecond
	t.Cleanup(func() { nudgeQueueLockWait = wait })
	holdNudgeQueueLock(t, dir)
	const busy = "locking nudge queue: timed out waiting 10ms for lock"
	for _, tt := range []struct {
		name, to, want string
		args           []string
	}{
		{"as the relay asks", "listener", "gc mail notify: listener: asking for the turn failed: queue: " + busy + " (a turn was requested in part)", []string{"--json", "--require-listed"}},
		{"a recipient without a list", "quiet", "gc mail notify: quiet: " + busy, []string{"--json"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, err := mp.Send("hub/writer", tt.to, "update", "body")
			if err != nil {
				t.Fatal(err)
			}
			code, out, stderr := notify(append(tt.args, "--peer=hub", "--", m.ID)...)
			var answer struct {
				OK    bool
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal([]byte(out), &answer); err != nil || code != 1 || answer.OK ||
				answer.Error.Code != mailNotifyFailedCode || answer.Error.Message != tt.want {
				t.Errorf("code=%d answer=%+v err=%v stderr=%q; want 1 and %q", code, answer, err, stderr, tt.want)
			}
			entries, err := os.ReadDir(filepath.Dir(nudgequeue.StatePath(dir)))
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(nudgequeue.LockPath(dir)) {
				t.Errorf("files of the queue = %v, %v; want its lock alone", entries, err)
			}
		})
	}
}

func TestMailNotifyRequiresListedPeerWithoutAnyLists(t *testing.T) {
	_, _, mp, notify := mailNotifyCLIWithConfig(t, `[workspace]
name = "alpha"
[[agent]]
name = "quiet"
provider = "codex"
start_command = "echo"
mail_wake_start = true
[[named_session]]
template = "quiet"
`)
	m, err := mp.Send("hub/writer", "quiet", "update", "body")
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr := notify("--json", "--require-listed", "--peer=hub", "--", m.ID)
	var result mailNotifyResult
	if err := json.Unmarshal([]byte(out), &result); err != nil || code != 0 || result.ID != m.ID ||
		result.Outcome != "declined" || result.Reason != mailWakeNotListed {
		t.Fatalf("code=%d stdout=%q stderr=%q err=%v", code, out, stderr, err)
	}
}

func TestMailNotifyCommandAnswersInJSON(t *testing.T) {
	_, _, mp, notify := newMailNotifyCLICity(t)
	answer := func(id string) (int, map[string]any) {
		t.Helper()
		code, out, stderr := notify("--json", "--peer=hub", "--", id)
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("answer is not one JSON object: %q (stderr %q): %v", out, stderr, err)
		}
		return code, got
	}
	toReader, err := mp.Send("hub/writer", "reader", "update", "body")
	if err != nil {
		t.Fatal(err)
	}
	if code, got := answer(toReader.ID); code != 0 || got["ok"] != true || got["command"] != "mail.notify" || got["action"] != "notify" ||
		got["id"] != toReader.ID || got["to"] != "reader" || got["outcome"] != "declined" || got["reason"] != mailWakeNotListed {
		t.Fatalf("human-only list: code=%d answer=%v", code, got)
	}
	toListener, err := mp.Send("hub/writer", "listener", "update", "body")
	if err != nil {
		t.Fatal(err)
	}
	if code, got := answer(toListener.ID); code != 0 || got["ok"] != true || got["outcome"] != "asked" || got["to"] != "listener" {
		t.Fatalf("listed peer: code=%d answer=%v", code, got)
	}
	if code, got := answer("gc-missing"); code != 1 || got["ok"] != false || got["error"] == nil {
		t.Fatalf("missing mail: code=%d answer=%v", code, got)
	}
}
