package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestToolHookOfAHeldSession: a room line that waits when a hold begins belongs to
// the hold. The model gets it once, at the release, whichever hook comes first.
func TestToolHookOfAHeldSession(t *testing.T) {
	for _, event := range []string{"PostToolUse", "PostToolUseFailure", "Stop"} {
		t.Run(event, func(t *testing.T) {
			c := newToolContextCity(t)
			came := time.Now()
			c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: came})
			c.offer(t, "a direct line", runtime.ToolBoundary{})
			// The operator's hold, with a transcript that ends before the line came.
			if err := nudgequeue.SetSessionHoldWithRecovery(c.cityPath, c.target.sessionID, "pause", time.Now(), came.Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			_, during, told := c.hook(t, `{"hook_event_name":"`+event+`"}`)
			if strings.Contains(during, "room turn") || told != "" {
				t.Errorf("the hook of a held session gave %q and told %q", during, told)
			}
			// A direct line is typed into a held session too.
			if !strings.Contains(during, "a direct line") || !strings.Contains(during, "a message arrived") {
				t.Errorf("the hook gave %q, want the direct line alone", during)
			}
			var released []string
			err := nudgequeue.ReleaseSessionHold(c.cityPath, c.target.sessionID, time.Now(), func(turn nudgequeue.ReplayTurn) error {
				released = append(released, turn.Message)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			_, after, _ := c.hook(t, `{"hook_event_name":"`+event+`"}`)
			if n := strings.Count(during+strings.Join(released, "\n")+after, "room turn"); n != 1 {
				t.Errorf("the model got the line %d times: during the hold %q, at the release %q, after it %q", n, during, released, after)
			}
		})
	}
}

// TestToolHookWithoutTheQueueLock: whether a session is held is known only under the
// queue's lock. A hook that does not get it leaves the room line to the next one.
func TestToolHookWithoutTheQueueLock(t *testing.T) {
	c := newToolContextCity(t)
	c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: time.Now()})
	path := nudgequeue.LockPath(c.cityPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck // the test ends
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, first, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
	if waited := time.Since(began); waited > 10*time.Second {
		t.Errorf("the hook took %s; the client ends it after 15 seconds", waited)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	_, second, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
	if n := strings.Count(first+second, "room turn"); n != 1 {
		t.Fatalf("the model got the line %d times: %q, then %q", n, first, second)
	}
}
