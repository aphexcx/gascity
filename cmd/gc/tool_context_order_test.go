package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestToolContextKeepsItsOrderInTheQueue: a mail, a direct message and a room line
// that waited together come out of the queue as they were sent.
func TestToolContextKeepsItsOrderInTheQueue(t *testing.T) {
	c := newToolContextCity(t)
	c.offer(t, "[mail] first, a mail", runtime.ToolBoundary{Source: "mail", Key: "msg-1", CreatedAt: time.Now()})
	c.offer(t, "second, a direct line", runtime.ToolBoundary{})
	c.offer(t, "third, a room line", runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: time.Now()})
	if err := c.manager.Suspend(c.target.sessionID); err != nil {
		t.Fatal(err)
	}
	c.sweepAfter(t, time.Minute)
	var got []string
	for _, item := range c.claims(t, c.target.sessionID) {
		got = append(got, item.Message)
	}
	if want := "first, a mail | second, a direct line | third, a room line"; strings.Join(got, " | ") != want {
		t.Fatalf("the queue gives %q, want %q", got, want)
	}
}

// TestToolContextAgeInTheQueue: a message can have waited for hours beside one long
// tool call. The queue counts its own time from the moment it got the message: the
// lifetime begins then, and so does the hour after which a nudge is a backlog.
func TestToolContextAgeInTheQueue(t *testing.T) {
	for _, about := range []runtime.ToolBoundary{{Source: "chat", Key: "chat:room:1"}, {Source: "mail", Key: "msg-1"}, {}} {
		t.Run("source "+about.Source, func(t *testing.T) {
			c := newToolContextCity(t)
			c.cfg.Session.ParkAlertTo = "somebody"
			about.CreatedAt = time.Now().Add(-26 * time.Hour)
			c.offer(t, "sent long ago", about)
			if err := c.manager.Suspend(c.target.sessionID); err != nil {
				t.Fatal(err)
			}
			swept := time.Now().Add(time.Minute)
			if err := c.sweep(swept); err != nil {
				t.Fatal(err)
			}
			items := c.queue(t)
			if len(items) != 1 {
				t.Fatalf("queue = %+v", items)
			}
			if left := items[0].ExpiresAt.Sub(swept); left < defaultQueuedNudgeTTL-time.Second {
				t.Errorf("it expires in %s, want the whole %s", left, defaultQueuedNudgeTTL)
			}
			// One refused try, and the queue asks whether the session has a backlog.
			state := nudgequeue.State{Pending: items}
			state.Pending[0].FirstAttemptAt, state.Pending[0].LastAttemptAt, state.Pending[0].Attempts = swept, swept, 1
			for after, want := range map[time.Duration]bool{10 * time.Minute: false, 61 * time.Minute: true} {
				state.BacklogNotices = nil
				if got := reserveBacklogNotice(&state, c.target, swept.Add(after)) != nil; got != want {
					t.Errorf("a backlog %s after the queue got it: %t, want %t", after, got, want)
				}
			}
		})
	}
}

// leftByTheFirstRelease puts a waiting message down as the first release of the tool
// hooks wrote it: the name has the time in nanoseconds in nineteen digits, and the
// content has a time only for a mail and for a line that came in from a room.
func (c *toolContextCity) leftByTheFirstRelease(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(c.cityPath, ".gc", "tool-context", c.target.sessionID+"@"+name+".ready")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestToolContextOfTheFirstRelease: a message without a time of its own has that of
// its file's name, wherever the file is read, and keeps its place among the others.
// The names and the contents are those that the first release's own OfferToolContext
// left in a folder.
func TestToolContextOfTheFirstRelease(t *testing.T) {
	const (
		mail   = `{"message":"[mail] first, a mail","source":"mail","key":"msg-1","created_at":"2026-12-27T13:46:37.400823-06:00"}`
		direct = `{"message":"second, a direct line"}`
		peer   = `{"message":"third, a peer's line","source":"chat","key":"chat:room:1"}`
		room   = `{"message":"fourth, a room line","source":"chat","key":"chat:room:2","created_at":"2026-12-27T13:46:37.473266-06:00"}`

		inOrder = "first, a mail | second, a direct line | third, a peer's line | fourth, a room line"
	)
	// stopped is a session that ended before a hook gave it the messages.
	stopped := func(t *testing.T) *toolContextCity {
		t.Helper()
		c := newToolContextCity(t)
		c.leftByTheFirstRelease(t, "1798400797403606000-1252432387", mail)
		if err := c.manager.Suspend(c.target.sessionID); err != nil {
			t.Fatal(err)
		}
		return c
	}
	others := func(t *testing.T, c *toolContextCity) {
		t.Helper()
		c.leftByTheFirstRelease(t, "1798400797426208000-1375727994", direct)
		c.leftByTheFirstRelease(t, "1798400797451624000-1044761859", peer)
		c.leftByTheFirstRelease(t, "1798400797473334000-2174108160", room)
	}
	claimed := func(t *testing.T, c *toolContextCity) (texts string, items []queuedNudge) {
		t.Helper()
		items = c.claims(t, c.target.sessionID)
		var got []string
		for _, item := range items {
			got = append(got, item.Message)
		}
		return strings.Join(got, " | "), items
	}

	t.Run("one sweep", func(t *testing.T) {
		c := stopped(t)
		others(t, c)
		swept := time.Now().Add(time.Minute)
		if err := c.sweep(swept); err != nil {
			t.Fatal(err)
		}
		got, items := claimed(t, c)
		if got != inOrder {
			t.Fatalf("the queue gives %q, want %q", got, inOrder)
		}
		for i, at := range []int64{1798400797400823000, 1798400797426208000, 1798400797451624000, 1798400797473266000} {
			if sent := time.Unix(0, at); !items[i].CreatedAt.Equal(sent) {
				t.Errorf("%q counts as sent at %s, want %s", items[i].Message, items[i].CreatedAt, sent)
			}
			if left := items[i].ExpiresAt.Sub(swept); left < defaultQueuedNudgeTTL-time.Second {
				t.Errorf("%q expires in %s, want the whole %s from the sweep on", items[i].Message, left, defaultQueuedNudgeTTL)
			}
		}
		if items[1].Source != "session" || items[1].HoldKey != "" {
			t.Errorf("the direct line is now one of %q with the key %q", items[1].Source, items[1].HoldKey)
		}
	})

	t.Run("with the setting taken away and the controller started again", func(t *testing.T) {
		c := stopped(t)
		others(t, c)
		c.useProvider("claude", config.ProviderSpec{Command: "claude"}, false)
		c.toolContextSweeper = &toolContextSweeper{cityPath: c.cityPath, cfg: c.cfg, sessions: c.sessions, nudges: c.nudges, provider: c.provider}
		if needed, err := c.needed(c.cfg.ToolContextOn()); err != nil || !needed || c.cfg.ToolContextOn() {
			t.Fatalf("needed=%t err=%v, the setting is on: %t", needed, err, c.cfg.ToolContextOn())
		}
		c.sweepAfter(t, time.Minute)
		if got, _ := claimed(t, c); got != inOrder {
			t.Fatalf("the queue gives %q, want %q", got, inOrder)
		}
		if needed, err := c.needed(false); err != nil || needed {
			t.Fatalf("still needed: %t, %v", needed, err)
		}
	})

	for _, name := range []string{"a-name", "1798400797-1", "-", "000000000000000000x-1", "-798400797426208000-1", "9999999999999999999-1"} {
		t.Run("a name without a time: "+name, func(t *testing.T) {
			c := stopped(t)
			c.leftByTheFirstRelease(t, name, direct)
			began := time.Now()
			c.sweepAfter(t, time.Minute)
			got, items := claimed(t, c)
			if want := "first, a mail | second, a direct line"; got != want {
				t.Fatalf("the queue gives %q, want %q: nobody knows that it is older", got, want)
			}
			if at := items[1].CreatedAt; at.Before(began) || at.After(time.Now()) {
				t.Errorf("it counts as sent at %s, want the time at which it was read", at)
			}
		})
	}

	// A line of a peer has no time either, and a release gives nothing that is older
	// than two days.
	for name, move := range map[string]func(*testing.T, *toolContextCity){
		"by the hook":    func(t *testing.T, c *toolContextCity) { c.hook(t, `{"hook_event_name":"PostToolUse"}`) },
		"by the release": func(*testing.T, *toolContextCity) {},
		"by the sweep": func(t *testing.T, c *toolContextCity) {
			c.pane.idle = true
			c.sweepAfter(t, time.Minute)
			c.sweepAfter(t, time.Minute)
		},
	} {
		t.Run("into a hold "+name, func(t *testing.T) {
			c := newToolContextCity(t)
			sent := time.Now().Add(-time.Hour)
			if err := nudgequeue.SetSessionHold(c.cityPath, c.target.sessionID, "pause", sent); err != nil {
				t.Fatal(err)
			}
			c.arrives(t, "before it", sent.Add(-time.Second))
			c.arrives(t, "after it", sent.Add(time.Second))
			c.leftByTheFirstRelease(t, fmt.Sprintf("%019d-1044761859", sent.UnixNano()), peer)
			move(t, c)
			_, given, err := c.release(t, nil)
			if got, want := strings.Join(given, " | "), "before it | third, a peer's line | after it"; err != nil || got != want {
				t.Fatalf("the release gave %q, %v, want %q", got, err, want)
			}
		})
	}

	// The time that a direct line has now does not make it a room line, which a later
	// hold would give again.
	t.Run("a direct line is not recorded as given", func(t *testing.T) {
		c := newToolContextCity(t)
		c.leftByTheFirstRelease(t, "1798400797426208000-1375727994", direct)
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "second, a direct line") {
			t.Fatalf("hook gave %q", text)
		}
		if state, err := nudgequeue.LoadState(c.cityPath); err != nil || len(state.Deliveries) != 0 {
			t.Fatalf("recorded: %+v, %v", state.Deliveries, err)
		}
	})
}
