package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/sessionlog"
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

// TestHeldRoomLinesKeepTheirOrder: a line that waited for a tool hook when the hold
// began was sent before the lines that came during it, and the release gives it
// first. Who moves it does not matter: the hook, or the sweep of a session at rest.
func TestHeldRoomLinesKeepTheirOrder(t *testing.T) {
	for name, move := range map[string]func(*testing.T, *toolContextCity){
		"by the hook": func(t *testing.T, c *toolContextCity) { c.hook(t, `{"hook_event_name":"PostToolUse"}`) },
		"by the sweep": func(t *testing.T, c *toolContextCity) {
			c.pane.idle = true
			c.sweepAfter(t, time.Minute)
			c.sweepAfter(t, time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newToolContextCity(t)
			came := time.Now()
			c.offer(t, "first: deploy it", runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: came})
			if err := nudgequeue.SetSessionHoldWithRecovery(c.cityPath, c.target.sessionID, "pause", time.Now(), came.Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			held, err := nudgequeue.HoldDelivery(c.cityPath, nudgequeue.HeldDelivery{SessionID: c.target.sessionID, Source: "chat", Key: "chat:room:2", Message: "second: no, stop", CreatedAt: came.Add(time.Second)})
			if err != nil || !held {
				t.Fatalf("held=%t err=%v", held, err)
			}
			move(t, c)
			var released []string
			if err := nudgequeue.ReleaseSessionHold(c.cityPath, c.target.sessionID, time.Now(), func(turn nudgequeue.ReplayTurn) error {
				if !turn.Header {
					released = append(released, turn.Message)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(released, " | "); got != "first: deploy it | second: no, stop" || len(c.queue(t)) != 0 {
				t.Fatalf("the release gave %q and the queue still has %d", got, len(c.queue(t)))
			}
		})
	}
}

// TestToolHookWithoutTheQueueLock: whether a session is held is known only under the
// queue's lock. A hook that does not get it leaves the room line to the next one.
func TestToolHookWithoutTheQueueLock(t *testing.T) {
	c := newToolContextCity(t)
	c.offer(t, toolContextLine, runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: time.Now()})
	c.offer(t, "a direct line", runtime.ToolBoundary{})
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
	if !strings.Contains(first, "a direct line") {
		t.Errorf("the hook gave %q; a direct line needs no lock", first)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	_, second, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`)
	if n := strings.Count(first+second, "room turn"); n != 1 {
		t.Fatalf("the model got the line %d times: %q, then %q", n, first, second)
	}
}

// releasePane is the runtime of a held session as the real release sees it: it waits
// for the end of a turn, types, and the model answers at once. waits is called at
// each wait with the number of turns that were typed before it.
type releasePane struct {
	*toolContextPane
	transcript string
	typed      []string
	waits      func(typed int)
}

func (p *releasePane) WaitForIdle(ctx context.Context, name string, timeout time.Duration) error {
	if p.waits != nil {
		p.waits(len(p.typed))
	}
	return p.toolContextPane.WaitForIdle(ctx, name, timeout)
}

func (p *releasePane) Nudge(_ string, content []runtime.ContentBlock) error {
	p.typed = append(p.typed, runtime.FlattenText(content))
	var lines []byte
	for i, text := range p.typed {
		question, err := json.Marshal(text)
		if err != nil {
			return err
		}
		lines = fmt.Appendf(lines, `{"type":"user","uuid":"q%d","message":{"role":"user","content":%s}}`+"\n", i, question)
		lines = fmt.Appendf(lines, `{"type":"assistant","uuid":"a%d","parentUuid":"q%d","message":{"role":"assistant","content":[{"type":"text","text":"read"}]}}`+"\n", i, i)
	}
	return os.WriteFile(p.transcript, lines, 0o600)
}

// release is gc session hold --release: its header, and the lines it typed after it.
func (c *toolContextCity) release(t *testing.T, waits func(typed int)) (header string, given []string, err error) {
	t.Helper()
	home := t.TempDir() // holds the only transcript that can be found
	t.Setenv("HOME", home)
	t.Setenv("GC_CITY", c.cityPath)
	info, err := c.manager.Get(c.target.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".claude", "projects", sessionlog.ProjectSlug(info.WorkDir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pane := &releasePane{toolContextPane: c.pane, transcript: filepath.Join(dir, info.SessionKey+".jsonl"), waits: waits}
	build := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return pane, nil
	}
	defer func() { buildSessionProviderByName = build }()
	err = releaseSessionHold(t.Context(), c.target)
	if len(pane.typed) == 0 {
		return "", nil, err
	}
	return pane.typed[0], pane.typed[1:], err
}

// heldWithTwoLines is a session at work with one line that waits for its tool hook,
// sent before the hold, and one that was sent during the hold.
func heldWithTwoLines(t *testing.T) *toolContextCity {
	t.Helper()
	c := newToolContextCity(t)
	came := time.Now().Add(-time.Minute)
	c.offer(t, "first: deploy it", runtime.ToolBoundary{Source: "chat", Key: "chat:room:1", CreatedAt: came})
	if err := nudgequeue.SetSessionHoldWithRecovery(c.cityPath, c.target.sessionID, "pause", time.Now(), came.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	c.arrives(t, "second: no, stop", came.Add(time.Second))
	return c
}

func (c *toolContextCity) arrives(t *testing.T, text string, at time.Time) {
	t.Helper()
	held, err := nudgequeue.HoldDelivery(c.cityPath, nudgequeue.HeldDelivery{SessionID: c.target.sessionID, Source: "chat", Key: "chat:" + text, Message: text, CreatedAt: at})
	if err != nil || !held {
		t.Fatalf("%s: held=%t err=%v", text, held, err)
	}
}

// TestReleaseDuringATool: a release that begins while a tool runs gives the line that
// waits for the tool's hook before the line that came during the hold, each once,
// whoever moves it into the hold, and leaves what is sent from then on.
func TestReleaseDuringATool(t *testing.T) {
	const both = "first: deploy it | second: no, stop"
	hook := func(t *testing.T, c *toolContextCity) {
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); text != "" {
			t.Errorf("the hook gave %q past the hold", text)
		}
	}
	// finished is what is left when the release is over: nothing, for anybody.
	finished := func(t *testing.T, c *toolContextCity) {
		t.Helper()
		if held, err := nudgequeue.SessionHeld(c.cityPath, c.target.sessionID); err != nil || held {
			t.Errorf("still held: %t, %v", held, err)
		}
		if _, text, _ := c.hook(t, `{"hook_event_name":"PostToolUse"}`); text != "" || len(c.queue(t)) != 0 {
			t.Errorf("the next hook gave %q, the queue has %d", text, len(c.queue(t)))
		}
	}

	// What runs beside the release while it waits for the tool's end. It has looked for
	// waiting lines before.
	for name, move := range map[string]func(*testing.T, *toolContextCity){
		"its hook runs": hook,
		"the sweep runs": func(t *testing.T, c *toolContextCity) {
			c.pane.idle = true
			c.sweepAfter(t, time.Minute)
			c.sweepAfter(t, time.Minute)
		},
		"nothing else runs": func(*testing.T, *toolContextCity) {},
		"a line comes during the release": func(t *testing.T, c *toolContextCity) {
			c.arrives(t, "third: too late", time.Now())
			hook(t, c)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := heldWithTwoLines(t)
			moved := false
			header, given, err := c.release(t, func(typed int) {
				if typed == 0 && !moved { // the tool ends while the release waits to send its header
					moved = true
					move(t, c)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(given, " | "); got != both {
				t.Errorf("the release gave %q, want %q", got, both)
			}
			if !strings.Contains(header, "2 held, 2 to replay") {
				t.Errorf("the header says %q, want both lines counted", header)
			}
			if name == "a line comes during the release" {
				if _, given, err = c.release(t, nil); err != nil || strings.Join(given, " | ") != "third: too late" {
					t.Errorf("the next release gave %q, %v", given, err)
				}
			}
			finished(t, c)
		})
	}

	// The hook, or the sweep, has the line in its hands when the release looks for it.
	for name, claim := range map[string]func(c *toolContextCity, holding func() error) error{
		"claimed by a hook": func(c *toolContextCity, holding func() error) error {
			hook := toolContextHook{id: c.target.sessionID}
			return tmux.ConsumeToolContext(c.cityPath, c.target.sessionID, func(_ string, given []tmux.ToolContextMessage) error {
				if err := holding(); err != nil {
					return err
				}
				_, err := nudgequeue.HoldWaiting(c.cityPath, c.target.sessionID, hook.deliveries(given), time.Second)
				return err
			})
		},
		"claimed by the sweep": func(c *toolContextCity, holding func() error) error {
			hook := toolContextHook{id: c.target.sessionID}
			return tmux.ReturnToolContext(c.cityPath, c.target.sessionID, func(_ string, msg tmux.ToolContextMessage) error {
				if err := holding(); err != nil {
					return err
				}
				_, err := nudgequeue.HoldWaiting(c.cityPath, c.target.sessionID, hook.deliveries([]tmux.ToolContextMessage{msg}), time.Second)
				return err
			})
		},
	} {
		for _, lock := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, which gets the lock: %t", name, lock), func(t *testing.T) {
				c := heldWithTwoLines(t)
				claimed, begun, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				go func() {
					ended <- claim(c, func() error {
						close(claimed)
						<-begun
						if !lock {
							return nudgequeue.ErrLockTimeout
						}
						return nil
					})
				}()
				<-claimed
				waited := false
				_, given, err := c.release(t, func(typed int) {
					if typed == 0 && !waited {
						waited = true
						close(begun)
						if err := <-ended; (err != nil) == lock {
							t.Errorf("the claim ended with %v", err)
						}
					}
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(given, " | "); got != both {
					t.Errorf("the release gave %q, want %q", got, both)
				}
				finished(t, c)
			})
		}
	}
}
