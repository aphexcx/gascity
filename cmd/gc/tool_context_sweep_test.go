package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
)

// toolContextPane is a session's runtime with the tool hooks of the tmux one.
type toolContextPane struct {
	*runtime.Fake
	city    string
	id      string
	hooks   bool
	idle    bool
	lookErr error
	asked   int // offers that reached the runtime; each reads the session's environment
	offered int
}

func (p *toolContextPane) SnapshotIdle(string) (bool, error) { return p.idle, p.lookErr }

func (p *toolContextPane) OfferAtToolBoundary(_, text string, about runtime.ToolBoundary, wanted func() error) (bool, error) {
	p.asked++
	if !p.hooks {
		return false, nil
	}
	if err := wanted(); err != nil {
		return false, err
	}
	p.offered++
	return tmux.OfferToolContext(p.city, p.id, tmux.ToolContextMessage{Message: text, ToolBoundary: about}, func() (bool, error) { return p.idle, nil })
}

type toolContextCity struct {
	*toolContextSweeper
	pane    *toolContextPane
	manager *session.Manager
	store   beads.NudgesStore
	target  nudgeTarget
}

func newToolContextCity(t *testing.T) *toolContextCity {
	t.Helper()
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	clearInheritedCityRoutingEnv(t)
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	store := openNudgeBeadStore(dir)
	pane := &toolContextPane{Fake: runtime.NewFake(), city: dir, hooks: true}
	manager := newSessionManagerWithConfig(dir, store.Store, pane, nil)
	info, err := manager.CreateSession(context.Background(), session.CreateOptions{Alias: "desk", Template: "worker", Title: "Worker", Command: "claude", WorkDir: dir, Provider: "claude", Hints: runtime.Config{WorkDir: dir}, ExtraMeta: map[string]string{"configured_named_session": "true", "configured_named_identity": "desk"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(context.Background(), info.ID, "", runtime.Config{WorkDir: dir}); err != nil {
		t.Fatal(err)
	}
	pane.id = info.ID
	pane.WaitForIdleErrors[info.SessionName] = nil
	worker := config.Agent{Name: "worker", Provider: "claude", Env: map[string]string{runtime.ToolContextEnv: "1"}}
	cfg := &config.City{Daemon: config.DaemonConfig{NudgeDispatcher: "supervisor"}, Agents: []config.Agent{worker}}
	openToolContextForTest(t, dir)
	return &toolContextCity{
		toolContextSweeper: &toolContextSweeper{cityPath: dir, cfg: cfg, sessions: store.Store, nudges: store, provider: pane},
		pane:               pane, manager: manager, store: store,
		target: nudgeTarget{
			cityPath: dir, cfg: cfg, alias: "desk", sessionID: info.ID, sessionName: info.SessionName,
			agent: worker, resolved: &config.ResolvedProvider{Name: "claude"},
		},
	}
}

// openToolContextForTest is a controller that looks after waiting messages.
func openToolContextForTest(t *testing.T, city string) {
	t.Helper()
	dir := filepath.Join(city, ".gc", "tool-context")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "open"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// useProvider gives the session another provider, and turns the setting off for
// its agent when on is false.
func (c *toolContextCity) useProvider(name string, spec config.ProviderSpec, on bool) {
	c.cfg.Providers = map[string]config.ProviderSpec{name: spec}
	c.cfg.Agents[0].Provider = name
	if !on {
		c.cfg.Agents[0].Env = nil
	}
	c.target.agent, c.target.resolved = c.cfg.Agents[0], &config.ResolvedProvider{Name: name}
}

func (c *toolContextCity) offer(t *testing.T, text string, about runtime.ToolBoundary) {
	t.Helper()
	if taken, err := c.pane.OfferAtToolBoundary("", text, about, func() error { return nil }); err != nil || !taken {
		t.Fatalf("offer: %t, %v", taken, err)
	}
}

func (c *toolContextCity) queue(t *testing.T) []queuedNudge {
	t.Helper()
	state, err := nudgequeue.LoadState(c.cityPath)
	if err != nil || len(state.Dead) != 0 {
		t.Fatalf("queue: dead=%v err=%v", state.Dead, err)
	}
	return state.Pending
}

func (c *toolContextCity) sweepAfter(t *testing.T, d time.Duration) {
	t.Helper()
	if err := c.sweep(time.Now().Add(d)); err != nil {
		t.Fatal(err)
	}
}

// hook is one run of the shipped hook: what it gave the model, and what it told.
func (c *toolContextCity) hook(t *testing.T, input string) (event, text, told string) {
	t.Helper()
	t.Setenv("GC_CITY_PATH", c.cityPath)
	t.Setenv("GC_SESSION_ID", c.target.sessionID)
	t.Setenv(runtime.ToolContextEnv, "1")
	var out, stderr bytes.Buffer
	cmd := newNudgeDrainCmd(&out, &stderr)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs([]string{"--tool-hook"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("a hook that fails loses its output: %v", err)
	}
	if out.Len() == 0 {
		return "", "", stderr.String()
	}
	var response struct {
		Hook struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.Hook.Event, response.Hook.Context, stderr.String()
}

const toolContextLine = "<system-reminder>\nroom turn\n</system-reminder>"

// TestToolContextSweep: a message that no tool hook takes reaches the session
// through the nudge queue, once, and a session at work keeps it for its hook.
func TestToolContextSweep(t *testing.T) {
	t.Run("a session at work keeps it for its next hook", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		for range 3 {
			c.sweepAfter(t, 30*time.Minute)
		}
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("queued behind a session at work: %+v", items)
		}
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "room turn") {
			t.Fatalf("hook gave %q", text)
		}
	})

	t.Run("an idle session gets it from the queue, once", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		c.pane.idle = true
		c.sweepAfter(t, 0)
		c.sweepAfter(t, 0)
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("a fresh message still belongs to the next hook: %+v", items)
		}
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("one look can fall between two tool calls: %+v", items)
		}
		c.pane.idle = false
		c.sweepAfter(t, time.Minute)
		c.pane.idle = true
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("the two looks must follow one another: %+v", items)
		}
		c.sweepAfter(t, time.Minute)
		c.sweepAfter(t, time.Minute)
		items := c.queue(t)
		if len(items) != 1 || !strings.Contains(items[0].Message, "room turn") || items[0].SessionID != c.target.sessionID {
			t.Fatalf("queue = %+v, want the message once for its session", items)
		}
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); text != "" {
			t.Fatalf("a hook also gave %q", text)
		}
	})

	t.Run("a session that was stopped is not started again", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		if err := c.manager.Suspend(c.target.sessionID); err != nil {
			t.Fatal(err)
		}
		before, err := c.sessions.Get(c.target.sessionID)
		if err != nil {
			t.Fatal(err)
		}
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 1 {
			t.Fatalf("queue = %+v, want the message for when it runs again", items)
		}
		after, err := c.sessions.Get(c.target.sessionID)
		if err != nil || before.Metadata["state"] != after.Metadata["state"] || after.Metadata["wake_request"] != before.Metadata["wake_request"] {
			t.Fatalf("the sweep changed a suspended session: %v -> %v, %v", before.Metadata, after.Metadata, err)
		}
	})

	// The screen can quote what a session at work shows.
	t.Run("a session at rest that looks at work gets it too", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		c.pane.Activity = map[string]time.Time{c.target.sessionName: time.Now().Add(time.Minute)}
		c.sweepAfter(t, time.Minute)
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("queued behind a session that draws: %+v", items)
		}
		c.sweepAfter(t, 2*time.Minute)
		c.sweepAfter(t, 2*time.Minute)
		if items := c.queue(t); len(items) != 1 {
			t.Fatalf("queue = %+v, want the message once the session is quiet", items)
		}
	})

	t.Run("a look that fails leaves it where it is and says so", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		c.pane.idle, c.pane.lookErr = true, errors.New("the pane cannot be read")
		for range 2 {
			if err := c.sweep(time.Now().Add(time.Minute)); !errors.Is(err, c.pane.lookErr) {
				t.Fatalf("sweep = %v, want the failed look", err)
			}
		}
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("queued without a look: %+v", items)
		}
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "room turn") {
			t.Fatalf("hook gave %q", text)
		}
	})

	t.Run("a room line keeps what a hold knows it by", func(t *testing.T) {
		c := newToolContextCity(t)
		came := time.Now().Add(-time.Minute).UTC()
		c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: came})
		if err := c.manager.Close(c.target.sessionID); err != nil {
			t.Fatal(err)
		}
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 1 || items[0].Source != "chat" || items[0].HoldKey != "chat:room:1" || !items[0].CreatedAt.Equal(came) {
			t.Fatalf("queue = %+v", items)
		}
	})

	t.Run("a session that ended leaves it to its successor", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		if err := c.manager.Close(c.target.sessionID); err != nil {
			t.Fatal(err)
		}
		c.sweepAfter(t, time.Minute)
		// The end of a named session frees its alias for the next one.
		if items := c.queue(t); len(items) != 1 || !strings.Contains(items[0].Message, "room turn") || items[0].Agent != "desk" {
			t.Fatalf("queue = %+v, want the message once for whoever holds the desk next", items)
		}
	})

	t.Run("a session without a record leaves it to the queue's end", func(t *testing.T) {
		c := newToolContextCity(t)
		c.pane.id = "gc-404"
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 1 || items[0].Agent != "gc-404" || items[0].ExpiresAt.IsZero() {
			t.Fatalf("queue = %+v, want an item that expires there", items)
		}
	})

	t.Run("a mail's reminder stays one", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, "[mail] You have mail from writer", runtime.ToolBoundary{Source: "mail", Key: "msg-1"})
		if err := c.manager.Close(c.target.sessionID); err != nil {
			t.Fatal(err)
		}
		c.sweepAfter(t, time.Minute)
		items := c.queue(t)
		if len(items) != 1 || items[0].Source != "mail" || items[0].Message != "You have mail from writer" || items[0].Reference == nil || items[0].Reference.ID != "msg-1" {
			t.Fatalf("queue = %+v, want a reminder that is dropped once the mail was read", items)
		}
	})
}

func TestToolHookGivesWaitingMessages(t *testing.T) {
	t.Run("the main turn gets them once, in every event", func(t *testing.T) {
		c := newToolContextCity(t)
		for _, event := range []string{"PostToolUse", "PostToolUseFailure", "Stop"} {
			c.offer(t, "room turn", runtime.ToolBoundary{})
			c.offer(t, "direct message", runtime.ToolBoundary{})
			if _, text, _ := c.hook(t, `{"hook_event_name":"`+event+`","agent_id":"nested"}`); text != "" {
				t.Fatalf("%s: a subagent got %q", event, text)
			}
			got, text, told := c.hook(t, `{"hook_event_name":"`+event+`"}`)
			if got != event || !strings.HasPrefix(text, "While you were working, 2 messages arrived.") || told != "" ||
				!strings.Contains(text, "room turn") || strings.Index(text, "room turn") > strings.Index(text, "direct message") {
				t.Fatalf("%s: event %q, text %q, told %q", event, got, text, told)
			}
			if _, again, _ := c.hook(t, `{"hook_event_name":"`+event+`"}`); again != "" {
				t.Fatalf("%s: given again: %q", event, again)
			}
		}
	})

	// A hold of the session queues the lines again that it was given and never
	// answered. That rests on the record of the hand-over.
	t.Run("a room line is recorded as given", func(t *testing.T) {
		c := newToolContextCity(t)
		came := time.Now().Add(-time.Minute)
		c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: came})
		c.offer(t, "[mail] You have mail", runtime.ToolBoundary{Source: "mail", Key: "msg-1", CreatedAt: came})
		c.offer(t, "a direct line", runtime.ToolBoundary{})
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "3 messages") {
			t.Fatalf("hook gave %q", text)
		}
		if err := nudgequeue.SetSessionHoldWithRecovery(c.cityPath, c.target.sessionID, "usage limit", time.Now(), came); err != nil {
			t.Fatal(err)
		}
		state, err := nudgequeue.LoadState(c.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		held := state.SessionHolds[c.target.sessionID].Pending
		if len(held) != 1 || held[0].Message != toolContextLine || held[0].Key != "chat:room:1" {
			t.Fatalf("recovered %+v, want the room line alone", held)
		}
	})

	t.Run("a record that fails does not take the message back", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: time.Now()})
		path := nudgequeue.StatePath(c.cityPath)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("no state"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, text, told := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
		if !strings.Contains(text, "room turn") || !strings.Contains(told, "not recorded") {
			t.Fatalf("text %q, told %q", text, told)
		}
	})
}

// TestShippedToolHookCommand runs the installed hook in a shell: it starts gc
// only for a session that takes messages between tool calls and has one.
func TestShippedToolHookCommand(t *testing.T) {
	dir := t.TempDir()
	city := filepath.Join(dir, "a city")
	if err := hooks.Install(fsys.OSFS{}, city, city, []string{"claude"}, hooks.ClaudeToolHooks); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(city, ".gc", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	waiting := filepath.Join(city, ".gc", "tool-context")
	if err := os.MkdirAll(waiting, 0o755); err != nil {
		t.Fatal(err)
	}
	gc := filepath.Join(dir, "gc")
	if err := os.WriteFile(gc, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gc-1@0001-a.ready", "gc-2@0001-a.ready.claimed", "gc-1.5@0001-a.ready"} {
		if err := os.WriteFile(filepath.Join(waiting, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, event := range []string{"PostToolUse", "PostToolUseFailure", "Stop"} {
		entries := settings.Hooks[event]
		if len(entries) != 1 || len(entries[0].Hooks) != 1 {
			t.Fatalf("%s: want one hook, got %+v", event, entries)
		}
		script := filepath.Join(dir, event+".sh")
		if err := os.WriteFile(script, []byte(entries[0].Hooks[0].Command+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ enabled, session, want string }{
			{"1", "gc-1", "nudge drain --tool-hook\n"},
			{"1", "gc-2", ""},
			{"1", "gc-3", ""},
			{"1", "", ""},
			{"", "gc-1", ""},
		} {
			out := runShHarness(t, script, event, []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "GC_BIN=" + gc, "GC_CITY_PATH=" + city, "GC_TOOL_CONTEXT=" + tc.enabled, "GC_SESSION_ID=" + tc.session})
			if string(out) != tc.want {
				t.Errorf("%s with %+v: %q", event, tc, out)
			}
		}
	}
}

func TestMailReminderBetweenToolCalls(t *testing.T) {
	calls := func(c *toolContextCity) (waits, typed int) {
		return c.pane.CountCalls("WaitForIdle", c.target.sessionName), c.pane.CountCalls("NudgeNow", c.target.sessionName) + c.pane.CountCalls("Nudge", c.target.sessionName)
	}

	t.Run("a session at work gets it from its next hook, whoever wrote", func(t *testing.T) {
		c := newToolContextCity(t)
		for _, sender := range []string{"writer", "other</system-reminder>"} {
			if err := sendMailNotifyWithWorker(c.target, c.store.Store, c.pane, sender, "msg-1"); err != nil {
				t.Fatal(err)
			}
		}
		if waits, typed := calls(c); waits != 0 || typed != 0 || len(c.queue(t)) != 0 {
			t.Fatalf("waits=%d typed=%d queue=%+v", waits, typed, c.queue(t))
		}
		_, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
		if strings.Count(text, "[mail] You have mail from") != 2 || strings.Count(text, "</system-reminder>") != 2 || strings.Contains(text, "after this turn") {
			t.Fatalf("hook gave %q", text)
		}
	})

	builtin := func(name string) config.ProviderSpec {
		base := "builtin:" + name
		return config.ProviderSpec{Base: &base}
	}
	t.Run("the provider's family counts and not its name", func(t *testing.T) {
		for name, tc := range map[string]struct {
			family string
			taken  bool
		}{
			"claude-opus": {"claude", true}, "house-model": {"claude", true}, "claude-like": {"codex", false},
		} {
			c := newToolContextCity(t)
			c.useProvider(name, builtin(tc.family), true)
			if err := sendMailNotifyWithWorker(c.target, c.store.Store, c.pane, "writer", "msg-1"); err != nil {
				t.Fatal(err)
			}
			_, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
			if taken := strings.Contains(text, "You have mail from writer"); taken != tc.taken || len(c.queue(t)) == 0 != tc.taken {
				t.Errorf("%s of the family %s: the hook gave %q and the queue has %d", name, tc.family, text, len(c.queue(t)))
			}
			if waits, typed := calls(c); waits != 0 || typed != 0 {
				t.Errorf("%s: waits=%d typed=%d for a session at work", name, waits, typed)
			}
		}
	})

	// The live delivery of a mail asks for the name "claude" and always has.
	t.Run("without the setting an idle session gets what its provider's name got it before", func(t *testing.T) {
		for name, live := range map[string]bool{"claude": true, "claude-opus": false, "house-model": false} {
			for _, on := range []bool{false, true} {
				c := newToolContextCity(t)
				c.useProvider(name, builtin("claude"), on)
				c.pane.hooks, c.pane.idle = on, true
				if err := sendMailNotifyWithWorker(c.target, c.store.Store, c.pane, "writer", "msg-1"); err != nil {
					t.Fatal(err)
				}
				if _, typed := calls(c); typed > 0 != live || len(c.queue(t)) == 0 != live {
					t.Errorf("%s, setting %t: typed %d, queue %d; want it live: %t", name, on, typed, len(c.queue(t)), live)
				}
			}
		}
	})

	t.Run("without the setting nothing more is asked than before", func(t *testing.T) {
		c := newToolContextCity(t)
		c.useProvider("claude", builtin("claude"), false)
		checks, waitsBefore := 0, -1
		ctx := runtime.WithNudgeDeliveryCheck(t.Context(), func() error {
			if checks++; waitsBefore < 0 {
				waitsBefore, _ = calls(c)
			}
			return nil
		})
		if _, landed, err := deliverLiveMailReminder(ctx, c.target, c.store.Store, c.pane, mailReminderItem(c.target, "writer", "msg-1", time.Now())); !landed || err != nil {
			t.Fatalf("landed=%t err=%v", landed, err)
		}
		if checks != 1 || waitsBefore != 1 {
			t.Errorf("asked %d times whether the mail is wanted, the first after %d waits; want once, after the wait", checks, waitsBefore)
		}
		if c.pane.asked != 0 {
			t.Errorf("%d reads of the session's environment for a setting that is off", c.pane.asked)
		}
	})

	// What is typed must stay what a retry under the same id types.
	t.Run("an idle session gets what it always got", func(t *testing.T) {
		var typed [2]string
		for i, hooks := range []bool{false, true} {
			c := newToolContextCity(t)
			c.pane.hooks, c.pane.idle = hooks, true
			if err := sendMailNotifyWithWorker(c.target, c.store.Store, c.pane, "writer", "msg-1"); err != nil {
				t.Fatal(err)
			}
			if waits, _ := calls(c); waits != 1 {
				t.Fatalf("hooks=%t: %d waits for an idle session, want 1", hooks, waits)
			}
			for _, call := range c.pane.Calls {
				if call.Method == "NudgeNow" {
					typed[i] += call.Message
				}
			}
		}
		if typed[0] == "" || typed[0] != typed[1] {
			t.Fatalf("typed %q without the hooks and %q with them", typed[0], typed[1])
		}
	})

	t.Run("a mail that is withdrawn is not announced", func(t *testing.T) {
		c := newToolContextCity(t)
		ctx := runtime.WithNudgeDeliveryCheck(t.Context(), func() error { return errMailReminderWithdrawn })
		_, landed, err := deliverLiveMailReminder(ctx, c.target, c.store.Store, c.pane, mailReminderItem(c.target, "writer", "msg-1", time.Now()))
		if landed || !errors.Is(err, errMailReminderWithdrawn) || c.pane.offered != 0 {
			t.Fatalf("landed=%t err=%v offered=%d", landed, err, c.pane.offered)
		}
	})
}
