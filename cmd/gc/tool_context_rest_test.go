package main

import (
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// TestToolContextSweepLeavesAnUnfinishedTurn: a turn that stands still is not over.
func TestToolContextSweepLeavesAnUnfinishedTurn(t *testing.T) {
	// The tool is approved in the end, and the next hook gives the message.
	t.Run("while a permission dialog is open", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, "[mail] You have mail from writer", runtime.ToolBoundary{Source: "mail", Key: "msg-1", CreatedAt: time.Now()})
		c.pane.Activity = map[string]time.Time{c.target.sessionName: time.Now()}
		c.pane.SetPendingInteraction(c.target.sessionName, &runtime.PendingInteraction{Kind: "approval", Prompt: "Run the tool?"})
		for range 4 {
			c.sweepAfter(t, time.Minute)
		}
		if items := c.queue(t); len(items) != 0 {
			t.Fatalf("queued behind a dialog that somebody still answers: %+v", items)
		}
		c.pane.SetPendingInteraction(c.target.sessionName, nil)
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "You have mail from writer") {
			t.Fatalf("hook gave %q", text)
		}
	})

	// Each message needs its own two looks: one that came between them has had one.
	t.Run("a message that came after the first look", func(t *testing.T) {
		c := newToolContextCity(t)
		c.offer(t, "the old line", runtime.ToolBoundary{})
		c.pane.idle = true
		c.sweepAfter(t, time.Minute)
		c.pane.idle = false
		c.offer(t, "the fresh line", runtime.ToolBoundary{})
		c.pane.idle = true
		c.sweepAfter(t, time.Minute)
		if items := c.queue(t); len(items) != 1 || !strings.Contains(items[0].Message, "the old line") {
			t.Fatalf("queue = %+v, want the old line alone", items)
		}
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); !strings.Contains(text, "the fresh line") || strings.Contains(text, "the old line") {
			t.Fatalf("hook gave %q, want the fresh line alone", text)
		}
	})
}
