package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestToolContextClosesWithTheController: once nobody looks after the messages, no
// sender leaves one.
func TestToolContextClosesWithTheController(t *testing.T) {
	c := newToolContextCity(t)
	open := filepath.Join(c.cityPath, ".gc", "tool-context", "open")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var stderr lockedOutput
		cs := &controllerState{cityPath: c.cityPath, cfg: c.cfg, sp: c.pane, cityBeadStore: c.store.Store}
		cs.startToolContextSweep(ctx, &stderr)
		synctest.Wait()
		if _, err := os.Stat(open); err != nil {
			t.Fatal(err)
		}
		cancel()
		synctest.Wait()
		if _, err := os.Stat(open); !os.IsNotExist(err) || stderr.String() != "" {
			t.Fatalf("still open: %v, told %q", err, stderr.String())
		}
	})
}

// TestToolContextSweepFollowsTheConfiguration: a reload that sets the setting lets
// senders leave messages, and one that takes it away ends that and the looks.
func TestToolContextSweepFollowsTheConfiguration(t *testing.T) {
	c := newToolContextCity(t)
	open := filepath.Join(c.cityPath, ".gc", "tool-context", "open")
	if err := os.Remove(open); err != nil {
		t.Fatal(err)
	}
	isOpen := func() bool {
		_, err := os.Stat(open)
		return err == nil
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stderr lockedOutput
		cs := &controllerState{cityPath: c.cityPath, cfg: &config.City{}, sp: c.pane, cityBeadStore: c.store.Store, toolContextConfig: make(chan struct{}, 1)}
		cs.startToolContextSweep(ctx, &stderr)
		synctest.Wait()
		if isOpen() {
			t.Fatal("open without the setting")
		}
		cs.updateConfigAndProviderOnly(c.cfg, c.pane)
		synctest.Wait()
		if !isOpen() {
			t.Fatal("not open with the setting")
		}
		c.offer(t, toolContextLine, runtime.ToolBoundary{})
		cs.updateConfigAndProviderOnly(&config.City{}, c.pane)
		synctest.Wait()
		if isOpen() {
			t.Fatal("still open after the setting was taken away")
		}
		// The message that waits stays with the session at work, and its next hook
		// takes it. From then on there is nothing to look at.
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); text == "" {
			t.Fatal("the hook of a session that still runs with the setting gave nothing")
		}
		time.Sleep(time.Minute)
		if err := os.RemoveAll(filepath.Dir(open)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Dir(open), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if told := stderr.String(); told != "" {
			t.Fatalf("looked again: %s", told)
		}
	})
}
