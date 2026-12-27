package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// lockedOutput is a stderr that a test reads while it is written.
type lockedOutput struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *lockedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *lockedOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// passBubbleTime lets d pass on the fake clock of a synctest bubble, and what it
// started come to rest. It takes no real time.
func passBubbleTime(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

// TestNoToolContextSweepWithoutTheSetting: with the setting on nowhere and nothing
// left waiting the controller does not look at the folder again and again. A file
// in the folder's place shows a look, because it is reported.
func TestNoToolContextSweepWithoutTheSetting(t *testing.T) {
	city := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stderr lockedOutput
		cs := &controllerState{cityPath: city, cfg: &config.City{}}
		cs.startToolContextSweep(ctx, &stderr)
		synctest.Wait()
		if err := os.MkdirAll(filepath.Join(city, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(city, ".gc", "tool-context"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		passBubbleTime(time.Hour)
		if told := stderr.String(); told != "" {
			t.Fatalf("the folder was looked at with the setting off: %s", told)
		}
	})
}

// TestToolContextLeftWhenTheSettingIsTakenAway: messages that wait when a controller
// starts without the setting go to the nudge queue, once.
func TestToolContextLeftWhenTheSettingIsTakenAway(t *testing.T) {
	c := newToolContextCity(t)
	c.offer(t, toolContextLine, runtime.ToolBoundary{})
	if err := c.manager.Suspend(c.target.sessionID); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// The bubble's clock begins long before the file was written.
		ready, err := filepath.Glob(filepath.Join(c.cityPath, ".gc", "tool-context", "*.ready"))
		if err != nil || len(ready) != 1 {
			t.Fatalf("waiting = %v, %v", ready, err)
		}
		if err := os.Chtimes(ready[0], time.Now(), time.Now()); err != nil {
			t.Fatal(err)
		}
		var stderr lockedOutput
		cs := &controllerState{cityPath: c.cityPath, cfg: &config.City{}, sp: c.pane, cityBeadStore: c.store.Store}
		cs.startToolContextSweep(ctx, &stderr)
		passBubbleTime(time.Hour)
		if told := stderr.String(); told != "" {
			t.Fatal(told)
		}
	})
	if items := c.queue(t); len(items) != 1 || !strings.Contains(items[0].Message, "room turn") {
		t.Fatalf("queue = %+v, want the message once", items)
	}
	if left, err := filepath.Glob(filepath.Join(c.cityPath, ".gc", "tool-context", "*@*")); err != nil || len(left) != 0 {
		t.Fatalf("left behind %v, %v", left, err)
	}
}
