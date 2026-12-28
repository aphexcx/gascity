package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// newSession starts another session of the city. named is its configured name; a
// session without one was made by hand.
func (c *toolContextCity) newSession(t *testing.T, alias, named string) string {
	t.Helper()
	meta := map[string]string{"session_origin": "manual"}
	if named != "" {
		meta = map[string]string{"configured_named_session": "true", "configured_named_identity": named}
	}
	info, err := c.manager.CreateSession(context.Background(), session.CreateOptions{Alias: alias, Template: "worker", Title: "Worker", Command: "claude", WorkDir: c.cityPath, Provider: "claude", Hints: runtime.Config{WorkDir: c.cityPath}, ExtraMeta: meta})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.manager.Start(context.Background(), info.ID, "", runtime.Config{WorkDir: c.cityPath}); err != nil {
		t.Fatal(err)
	}
	return info.ID
}

// claims is what the nudge queue gives the session.
func (c *toolContextCity) claims(t *testing.T, id string) []queuedNudge {
	t.Helper()
	info, err := sessionFrontDoor(c.sessions).Get(id)
	if err != nil {
		t.Fatal(err)
	}
	items, err := claimDueQueuedNudgesForTarget(c.cityPath, resolveNudgeTargetFromSessionInfo(c.cityPath, c.cfg, info), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// TestToolContextStaysWithItsSeat: what a session leaves behind reaches that session
// or the next one of the same configured name, and never one that only has a name
// the first one had.
func TestToolContextStaysWithItsSeat(t *testing.T) {
	alias := func(c *toolContextCity, id, alias string) error {
		return c.manager.UpdatePresentation(id, nil, &alias)
	}
	step := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		// ends brings the first session to its end around the sweep and returns the
		// session that asks the queue.
		ends func(t *testing.T, c *toolContextCity, first string) (asks string)
		gets bool
	}{
		{"its alias was cleared and given to another", func(t *testing.T, c *toolContextCity, first string) string {
			step(t, alias(c, first, ""))
			other := c.newSession(t, "scribe", "")
			step(t, c.manager.Close(first))
			c.sweepAfter(t, time.Minute)
			return other
		}, false},
		{"its alias was reused after its end", func(t *testing.T, c *toolContextCity, first string) string {
			step(t, c.manager.Close(first))
			c.sweepAfter(t, time.Minute)
			return c.newSession(t, "scribe", "")
		}, false},
		{"its alias was reused after it had only been suspended", func(t *testing.T, c *toolContextCity, first string) string {
			step(t, c.manager.Suspend(first))
			c.sweepAfter(t, time.Minute)
			step(t, c.manager.Close(first))
			return c.newSession(t, "scribe", "")
		}, false},
		{"it was suspended and runs again", func(t *testing.T, c *toolContextCity, first string) string {
			step(t, c.manager.Suspend(first))
			c.sweepAfter(t, time.Minute)
			return first
		}, true},
	} {
		t.Run("made by hand/"+tc.name, func(t *testing.T) {
			c := newToolContextCity(t)
			first := c.newSession(t, "scribe", "")
			c.pane.id = first
			c.offer(t, toolContextLine, runtime.ToolBoundary{})
			items := c.claims(t, tc.ends(t, c, first))
			if got := len(items) == 1 && strings.Contains(items[0].Message, "room turn"); got != tc.gets {
				t.Fatalf("the queue gave %+v, want the message: %t", items, tc.gets)
			}
			if left := len(c.queue(t)); !tc.gets && left != 1 {
				t.Fatalf("%d messages wait, want the one that nobody may have", left)
			}
		})
	}

	for named, gets := range map[string]bool{"desk": true, "desk-2": false, "": false} {
		t.Run("configured name/next is "+named, func(t *testing.T) {
			c := newToolContextCity(t)
			c.offer(t, toolContextLine, runtime.ToolBoundary{})
			step(t, c.manager.Close(c.target.sessionID))
			c.sweepAfter(t, time.Minute)
			// The name's alias is free again, so a session of another name can have it.
			items := c.claims(t, c.newSession(t, "desk", named))
			if got := len(items) == 1 && strings.Contains(items[0].Message, "room turn"); got != gets {
				t.Fatalf("the queue gave %+v, want the message: %t", items, gets)
			}
		})
	}
}
