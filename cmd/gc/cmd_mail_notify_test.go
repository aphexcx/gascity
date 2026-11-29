package main

import (
	"bytes"
	"context"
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

func (c *relayNotifyCity) notify(m mail.Message, peer string) (bool, string, error) {
	policy := localMailWakePolicy{c.dir, c.cfg, c.store, c.store, sessionFrontDoor(c.store), c.mp}
	explicit := func(to, id string) error {
		c.explicit = append(c.explicit, to+" "+id)
		return nil
	}
	return notifyPeerMail(policy, m, peer, c.now, mailWakeHost{}, explicit)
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

// gc mail notify is the command the relay agent runs after it files a mail:
// a list of only human declines the peer and leaves the named session
// uncreated; a list that names the peer city starts it, recorded under the
// peer city. A peer id the wake list could never name is refused.
func TestMailNotifyCommand(t *testing.T) {
	dir := t.TempDir()
	clearGCEnv(t)
	t.Setenv("GC_CITY", dir)
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "beads")
	cfg := `[workspace]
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
[[named_session]]
template = "reader"
[[named_session]]
template = "listener"
`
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
