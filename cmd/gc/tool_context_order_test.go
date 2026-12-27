package main

import (
	"strings"
	"testing"
	"time"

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
