package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// These tests hold what one start that dies does to a named session's
// conversation. They drive whole controller passes, and the conversation lies in
// a real file where its provider keeps it.

// The words with which Claude Code 2.1.358 and Codex 0.170.0 refuse a
// conversation they cannot find or read. Both then end with 1.
const (
	claudeRefusal = "No conversation found with session ID: " + hookRollConversation
	codexRefusal  = "ERROR: No saved session found with ID " + hookRollConversation + ". Run `codex resume` without an ID to choose from existing sessions."
)

// dyingRuntime brings up a program that dies at once whenever dies says so, with
// its last words on the screen: during the start, or right after it.
type dyingRuntime struct {
	*runtime.Fake
	rightAfter bool
	atLook     bool // it dies later still: the test's last look at the start ends it
	doomed     bool // it is to die at the last look
	dies       func(start int, command string) (dead bool, words string)
	refuses    func(start int) error // why a start ends before its launch
	leaves     func(start int) error // what a start ends with although its program lives on
	outlives   bool                  // no program can be ended
	commands   []string
}

// runtimeNames are what gc knows a runtime by: whose it is and of which start.
var runtimeNames = []string{"GC_SESSION_ID", "GC_INSTANCE_TOKEN", "GC_RUNTIME_EPOCH"}

func (d *dyingRuntime) Start(ctx context.Context, name string, cfg runtime.Config) error {
	d.commands = append(d.commands, cfg.Command)
	if d.refuses != nil {
		if err := d.refuses(len(d.commands)); err != nil {
			return err
		}
	}
	dead, words := d.dies(len(d.commands), cfg.Command)
	if err := d.Fake.Start(ctx, name, cfg); err != nil {
		return err
	}
	// tmux keeps these with the pane, also with a dead one.
	for _, key := range runtimeNames {
		if err := d.SetMeta(name, key, cfg.Env[key]); err != nil {
			return err
		}
	}
	if d.doomed = dead && d.atLook; d.doomed || !dead {
		if d.leaves != nil {
			return d.leaves(len(d.commands))
		}
		return nil
	}
	if err := d.Fake.Stop(name); err != nil {
		return err
	}
	if d.rightAfter {
		d.SetPeekOutput(name, words)
		return nil
	}
	// tmux blacks the key out in the error, as it does with every value of the environment.
	return fmt.Errorf("%w: session %q; last pane output:\n%s", runtime.ErrSessionDiedDuringStartup, name, strings.ReplaceAll(words, hookRollConversation, runtime.RedactedValue))
}

// Stop ends the session with its pane, and the names go with it.
func (d *dyingRuntime) Stop(name string) error {
	if d.outlives {
		return errors.New("operation not permitted")
	}
	err := d.Fake.Stop(name)
	for _, key := range runtimeNames {
		err = errors.Join(err, d.RemoveMeta(name, key))
	}
	return err
}

func (d *dyingRuntime) resumed() (n int) {
	for _, command := range d.commands {
		if strings.Contains(command, hookRollConversation) {
			n++
		}
	}
	return n
}

// survivorRuntime finds an old process of every session that it cannot end.
type survivorRuntime struct{ *dyingRuntime }

func (s *survivorRuntime) FindRuntimesBySessionID(id string) ([]runtime.LiveRuntime, error) { //nolint:unparam // runtime.ProcessTableScanner sets the signature
	return []runtime.LiveRuntime{{SessionID: id, City: s.LastStartConfig("worker").Env["GC_CITY_PATH"], PID: 99999999, ProviderName: "old"}}, nil
}

func (s *survivorRuntime) TerminateRuntime(runtime.LiveRuntime) error {
	return errors.New("operation not permitted")
}

// corpseRuntime holds a dead session of the name that it cannot remove.
type corpseRuntime struct{ *dyingRuntime }

func (*corpseRuntime) IsRunning(string) bool              { return true }
func (*corpseRuntime) ProcessAlive(string, []string) bool { return false }
func (*corpseRuntime) Stop(string) error                  { return errors.New("operation not permitted") }

// dying puts the city's sessions on a runtime whose programs die as dies says.
func (c *updatedCity) dying(rightAfter bool, dies func(start int, command string) (bool, string)) *dyingRuntime {
	d := &dyingRuntime{Fake: c.env.sp, rightAfter: rightAfter, dies: dies}
	c.runtime = d
	return d
}

// said runs do and returns what gc wrote to its log meanwhile.
func said(t *testing.T, do func() string) string {
	t.Helper()
	var buf bytes.Buffer
	before := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(before)
	return do() + buf.String()
}

// wantRunning checks that the session runs on the old conversation, or
// on a new one.
func (c *updatedCity) wantRunning(t *testing.T, d *dyingRuntime, old bool, log string) {
	t.Helper()
	if !c.env.sp.IsRunning(c.name) {
		t.Fatalf("the session is down after the starts %q: %s", d.commands, log)
	}
	if got := strings.Contains(c.env.sp.LastStartConfig(c.name).Command, hookRollConversation); got != old {
		t.Errorf("the session runs on its old conversation: %v, want %v; starts %q: %s", got, old, d.commands, log)
	}
	if got := c.metadata("session_key") == hookRollConversation; got != old {
		t.Errorf("session_key = %q, want the old conversation: %v: %s", c.metadata("session_key"), old, log)
	}
}

// One start that dies for a passing reason costs the session nothing: the next
// start takes the same conversation up again.
func TestFailedStartKeepsTheConversation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*updatedCity)
	}{
		{name: "always", change: func(*updatedCity) {}},
		{name: "on demand, woken once by hand", change: func(c *updatedCity) {
			c.env.cfg.NamedSessions[0].Mode = "on_demand"
			c.set(map[string]string{"wake_request": "explicit"})
		}},
		{name: "a closed row that was opened again", change: func(c *updatedCity) {
			if c.env.cfg.Providers["seat"].ResumeCommand == "" { // Codex starts afresh there in any case
				c.set(map[string]string{"started_config_hash": ""})
			}
			c.set(map[string]string{
				"state": "start-pending", "sleep_reason": "", "pending_create_claim": "true",
				"pending_create_started_at": c.env.clk.Now().UTC().Format(time.RFC3339),
			})
		}},
		{name: "after failures before the launch", change: func(c *updatedCity) {
			c.set(map[string]string{"wake_attempts": "4"})
		}},
	} {
		for _, provider := range []string{"claude", "codex"} {
			for _, rightAfter := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/right after=%v", tc.name, provider, rightAfter), func(t *testing.T) {
					c := newUpdatedCity(t, provider)
					tc.change(c)
					d := c.dying(rightAfter, func(start int, _ string) (bool, string) {
						return start == 1, "Error: ENOSPC: no space left on device, write"
					})
					log := said(t, func() string {
						log, _, _ := c.passes(2)
						return log
					})
					c.wantRunning(t, d, true, log)
					if len(d.commands) != 2 || d.resumed() != 2 {
						t.Errorf("starts = %q, want two, both in the old conversation: %s", d.commands, log)
					}
					if got := c.metadata("quarantined_until"); got != "" {
						t.Errorf("the session is quarantined until %s: %s", got, log)
					}
					if more, _, _ := c.passes(4); c.metadata("failed_resumes") != "" || len(d.commands) != 2 {
						t.Errorf("failed_resumes = %q after the session lived, starts = %q: %s", c.metadata("failed_resumes"), d.commands, more)
					}
				})
			}
		}
	}
}

// A conversation that cannot be resumed keeps the session down no longer than
// before: the same pass starts a new one, and gc says which rule dropped the old.
func TestConversationThatCannotBeResumedIsDroppedAtOnce(t *testing.T) {
	refuses := func(words string) func(int, string) (bool, string) {
		return func(_ int, command string) (bool, string) {
			return strings.Contains(command, hookRollConversation), words
		}
	}
	for _, tc := range []struct {
		name, provider, words, rule string
		gone                        bool
		resumed, kept               int
	}{
		{name: "claude, its file is gone", provider: "claude", gone: true, words: claudeRefusal, rule: "its file is not there or not readable"},
		{name: "claude refuses it", provider: "claude", words: claudeRefusal, rule: "the program refused it", resumed: 1, kept: 1},
		{name: "codex, its file is gone", provider: "codex", gone: true, words: codexRefusal, rule: "its file is not there or not readable", resumed: 1},
		{name: "codex refuses it", provider: "codex", words: codexRefusal, rule: "the program refused it", resumed: 1, kept: 1},
	} {
		for _, rightAfter := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/right after=%v", tc.name, rightAfter), func(t *testing.T) {
				c := newUpdatedCity(t, tc.provider)
				if tc.gone {
					if err := os.RemoveAll(c.home); err != nil {
						t.Fatal(err)
					}
				}
				d := c.dying(rightAfter, refuses(tc.words))
				log := said(t, func() string { return c.pass() })
				c.wantRunning(t, d, false, log)
				if d.resumed() != tc.resumed || len(d.commands) != tc.resumed+1 {
					t.Errorf("starts = %q, want %d in the old conversation and one in a new: %s", d.commands, tc.resumed, log)
				}
				want := fmt.Sprintf("dropped the conversation of %s: %s (failed starts in a row: %d, old=%s)", c.name, tc.rule, tc.resumed, hookRollConversation)
				if strings.Count(log, "dropped the conversation of ") != 1 || !strings.Contains(log, want) {
					t.Errorf("gc did not say once %q: %s", want, log)
				}
				if got := strings.Count(c.metadata("given_up_conversations"), hookRollConversation); got != tc.kept {
					t.Errorf("given_up_conversations = %q, want the old key %d times", c.metadata("given_up_conversations"), tc.kept)
				}
			})
		}
	}
}

// A conversation whose starts all die without a word is dropped at the third in
// a row, and that same pass starts a new one. Nothing before it holds the session
// back for longer.
func TestConversationThatDiesInEveryStartIsDroppedAtTheThird(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, rightAfter := range []bool{false, true} {
			for _, earlier := range []string{"0", "4"} {
				t.Run(fmt.Sprintf("%s/right after=%v/%s failures before", provider, rightAfter, earlier), func(t *testing.T) {
					c := newUpdatedCity(t, provider)
					c.set(map[string]string{"wake_attempts": earlier})
					d := c.dying(rightAfter, func(_ int, command string) (bool, string) {
						return strings.Contains(command, hookRollConversation), ""
					})
					log := said(t, func() string {
						log, _, _ := c.passes(2)
						return log
					})
					if c.env.sp.IsRunning(c.name) || d.resumed() != 2 || len(d.commands) != 2 || c.metadata("failed_resumes") != hookRollConversation+":2" {
						t.Fatalf("starts = %q, failed_resumes = %q, want two in the old conversation and a count of two: %s", d.commands, c.metadata("failed_resumes"), log)
					}
					log += said(t, func() string { return c.pass() })
					c.wantRunning(t, d, false, log)
					if d.resumed() != 3 || len(d.commands) != 4 {
						t.Errorf("starts = %q, want three in the old conversation and one in a new: %s", d.commands, log)
					}
					if want := "dropped the conversation of " + c.name + ": every start died on it, and a new conversation lives (failed starts in a row: 3, old=" + hookRollConversation + ")"; strings.Count(log, want) != 1 {
						t.Errorf("gc did not say once %q: %s", want, log)
					}
					if got := c.metadata("given_up_conversations"); strings.Count(got, `session_key="`+hookRollConversation+`"`) != 1 {
						t.Errorf("given_up_conversations = %q, want the old key once", got)
					}
				})
			}
		}
	}
}

// A cause that outlasts the limit kills a new conversation too, so it is not the
// old one's fault. The old one is up when the cause is over, whenever that is.
func TestConversationOutlivesACauseThatLasts(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, rightAfter := range []bool{false, true} {
			for _, mode := range []string{"always", "on_demand"} {
				for _, passes := range []int{3, 4, 5, 9} {
					t.Run(fmt.Sprintf("%s/right after=%v/%s/%d passes", provider, rightAfter, mode, passes), func(t *testing.T) {
						c := newUpdatedCity(t, provider)
						c.env.cfg.NamedSessions[0].Mode = mode
						wake := func() { c.set(map[string]string{"wake_request": "explicit"}) }
						wake()
						outage := true
						d := c.dying(rightAfter, func(int, string) (bool, string) { return outage, "Error: ENOSPC: no space left on device, write" })
						var log string
						for range passes {
							log += said(t, func() string {
								if until, err := time.Parse(time.RFC3339, c.metadata("quarantined_until")); err == nil {
									c.env.clk.Time = until.Add(time.Second)
								}
								if mode == "on_demand" && c.metadata("wake_request") == "" {
									wake() // nobody waits for a session that not even a new conversation brings up
								}
								more, _, _ := c.passes(1)
								return more
							})
						}
						if want := passes + passes/3; len(d.commands) != want || d.resumed() != passes {
							t.Errorf("starts = %q, want %d in the old conversation and %d in a new one: %s", d.commands, passes, passes/3, log)
						}
						if c.metadata("session_key") != hookRollConversation || c.metadata("given_up_conversations") != "" || c.metadata("started_config_hash") != c.started {
							t.Errorf("session_key = %q, given_up_conversations = %q, started_config_hash = %q, want the conversation as it was: %s",
								c.metadata("session_key"), c.metadata("given_up_conversations"), c.metadata("started_config_hash"), log)
						}
						if want := fmt.Sprintf("kept the conversation of %s: a new conversation died as well (failed starts in a row: 3, key=%s)", c.name, hookRollConversation); strings.Count(log, want) != passes/3 || strings.Contains(log, "dropped the conversation") {
							t.Errorf("gc did not say %d times %q: %s", passes/3, want, log)
						}
						outage = false
						if until, err := time.Parse(time.RFC3339, c.metadata("quarantined_until")); err == nil {
							c.env.clk.Time = until.Add(time.Second)
						}
						wake()
						c.wantRunning(t, d, true, log+said(t, func() string { return c.pass() }))
					})
				}
			}
		}
	}
}

// The hook of a new program stores the program's own conversation before the
// program dies, past the cache that the controller reads through. The old one
// comes back all the same.
func TestConversationComesBackOverTheKeyThatTheDeadProgramStored(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, rightAfter := range []bool{false, true} {
			for _, passes := range []int{3, 6} {
				t.Run(fmt.Sprintf("%s/right after=%v/%d passes", provider, rightAfter, passes), func(t *testing.T) {
					c := newUpdatedCity(t, provider)
					backing := c.env.store.(*beads.MemStore)
					cache := beads.NewCachingStore(backing, nil)
					if err := cache.Prime(t.Context()); err != nil {
						t.Fatal(err)
					}
					c.env.store = cache
					outage, stored := true, 0
					d := c.dying(rightAfter, func(_ int, command string) (bool, string) {
						if !strings.Contains(command, hookRollConversation) {
							// gc prime --hook stores a key only where none is.
							swapped, err := backing.CompareAndSetMetadataKey(c.id, "session_key", "", "conversation-of-the-dead")
							if err != nil {
								t.Error(err)
							}
							if swapped {
								stored++
							}
						}
						return outage, "Error: ENOSPC: no space left on device, write"
					})
					var log string
					for range passes {
						if until, err := time.Parse(time.RFC3339, c.metadata("quarantined_until")); err == nil {
							c.env.clk.Time = until.Add(time.Second)
						}
						log += said(t, func() string { more, _, _ := c.passes(1); return more })
					}
					if stored != passes/3 {
						t.Fatalf("the hook stored its key %d times, want %d; starts %q: %s", stored, passes/3, d.commands, log)
					}
					row, err := backing.Get(c.id)
					if err != nil {
						t.Fatal(err)
					}
					if row.Metadata["session_key"] != hookRollConversation || c.metadata("session_key") != hookRollConversation || row.Metadata["given_up_conversations"] != "" {
						t.Errorf("session_key = %q, in the cache %q, given_up_conversations = %q, want the conversation as it was: %s",
							row.Metadata["session_key"], c.metadata("session_key"), row.Metadata["given_up_conversations"], log)
					}
					outage = false
					if until, err := time.Parse(time.RFC3339, c.metadata("quarantined_until")); err == nil {
						c.env.clk.Time = until.Add(time.Second)
					}
					c.wantRunning(t, d, true, log+said(t, func() string { return c.pass() }))
				})
			}
		}
	}
}

// startByHand starts the session as gc session attach does, beside the controller.
func (c *updatedCity) startByHand(t *testing.T) error {
	t.Helper()
	handle, err := workerHandleForSessionWithStaleKeyDetectionWaiter(c.path, c.env.store, c.runtime, c.env.cfg, c.id, immediateSessionStaleKeyDetectionWaiter)
	if err != nil {
		t.Fatal(err)
	}
	return handle.Start(t.Context())
}

// A start by hand that is seen to live ends the count of the dead ones before it.
// A later update finds nothing left to hold against the conversation.
func TestStartByHandThatLivesEndsTheCount(t *testing.T) {
	managed, poke := nudgeCityUsesManagedReconciler, nudgePokeController
	nudgeCityUsesManagedReconciler, nudgePokeController = func(string) bool { return true }, func(string) error { return nil }
	t.Cleanup(func() { nudgeCityUsesManagedReconciler, nudgePokeController = managed, poke })
	for _, provider := range []string{"claude", "codex"} {
		for _, mode := range []string{"always", "on_demand"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				c := newUpdatedCity(t, provider)
				c.env.cfg.NamedSessions[0].Mode = mode
				d := c.dying(false, func(start int, _ string) (bool, string) { return start == 1, "" })
				if err := c.startByHand(t); !errors.Is(err, sessionpkg.ErrConversationKept) || c.metadata("failed_resumes") != hookRollConversation+":1" {
					t.Fatalf("the first start: %v, failed_resumes = %q, want a kept conversation and a count of one", err, c.metadata("failed_resumes"))
				}
				if err := c.startByHand(t); err != nil {
					t.Fatal(err)
				}
				log := said(t, func() string { log, _, _ := c.passes(3); return log })
				c.wantRunning(t, d, true, log)
				c.sleep()
				c.changeSkill(t)
				c.set(map[string]string{"wake_request": "explicit"})
				log += said(t, func() string { log, _, _ := c.passes(2); return log })
				c.wantRunning(t, d, true, log)
				if len(d.commands) != 3 {
					t.Errorf("starts = %q, want two by hand and one after the update: %s", d.commands, log)
				}
			})
		}
	}
}

// A resume command of the city's own can fail for good, on a profile that is
// gone. The third start then runs what the agent launches with, and the session
// is up, whoever starts it.
func TestNewConversationRunsTheAgentsLaunchCommand(t *testing.T) {
	for _, tc := range []struct{ provider, resume string }{
		{provider: "claude", resume: "/bin/echo --resume {{.SessionKey}} --profile retired FLAGS"},
		{provider: "codex", resume: "/bin/echo resume {{.SessionKey}} --profile retired FLAGS"},
		{provider: "codex", resume: "/bin/echo resume --profile retired {{.SessionKey}} FLAGS"},
	} {
		for _, byHand := range []bool{false, true} {
			for _, rightAfter := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/by hand=%v/right after=%v", tc.resume, byHand, rightAfter), func(t *testing.T) {
					c := newUpdatedCity(t, tc.provider)
					launch := c.metadata("command")
					seat := c.env.cfg.Providers["seat"]
					seat.ResumeCommand = strings.ReplaceAll(tc.resume, "FLAGS", strings.TrimPrefix(launch, "/bin/echo "))
					c.env.cfg.Providers["seat"] = seat
					d := c.dying(rightAfter, func(_ int, command string) (bool, string) {
						return strings.Contains(command, "--profile retired"), "Error: config profile `retired` not found"
					})
					log := said(t, func() string {
						if !byHand {
							log, _, _ := c.passes(3)
							return log
						}
						return fmt.Sprintln(c.startByHand(t), c.startByHand(t), c.startByHand(t))
					})
					c.wantRunning(t, d, false, log)
					if len(d.commands) != 4 || d.resumed() != 3 || !strings.HasPrefix(d.commands[3], launch) {
						t.Errorf("starts = %q, want three in the old conversation and then %q: %s", d.commands, launch, log)
					}
				})
			}
		}
	}
}

// The screen of a program that took a conversation up can hold the talk of last
// week. Words there that make gc hold a session back count only once a new
// conversation has died with them, and the old one is there when the hold ends.
func TestLastWordsHoldASessionBackOnlyAfterANewConversationDied(t *testing.T) {
	for _, tc := range []struct{ name, words, held string }{
		{name: "a usage limit", words: "You've hit your limit", held: "rate_limit"},
		{name: "a quota", words: "API Error: insufficient_quota", held: "provider-terminal-error"},
	} {
		for _, provider := range []string{"claude", "codex"} {
			t.Run(tc.name+"/"+provider, func(t *testing.T) {
				c := newUpdatedCity(t, provider)
				d := c.dying(false, func(int, string) (bool, string) { return true, tc.words })
				c.env.sp.SetPeekOutput(c.name, tc.words)
				log := said(t, func() string {
					log, _, _ := c.passes(2)
					return log
				})
				if len(d.commands) != 2 || d.resumed() != 2 || c.metadata("sleep_reason") == tc.held {
					t.Fatalf("starts = %q, sleep_reason = %q, want two in the old conversation and no hold: %s", d.commands, c.metadata("sleep_reason"), log)
				}
				log += said(t, func() string { return c.pass() })
				if len(d.commands) != 4 || d.resumed() != 3 || c.metadata("sleep_reason") != tc.held {
					t.Errorf("starts = %q, sleep_reason = %q, want a new conversation in the third start and %q: %s", d.commands, c.metadata("sleep_reason"), tc.held, log)
				}
				if c.metadata("session_key") != hookRollConversation || c.metadata("given_up_conversations") != "" {
					t.Errorf("session_key = %q, given_up_conversations = %q, want the conversation as it was: %s", c.metadata("session_key"), c.metadata("given_up_conversations"), log)
				}
			})
			t.Run(tc.name+" on the old conversation's screen/"+provider, func(t *testing.T) {
				c := newUpdatedCity(t, provider)
				d := c.dying(false, func(start int, _ string) (bool, string) { return start == 1, tc.words })
				c.env.sp.SetPeekOutput(c.name, tc.words)
				c.wantRunning(t, d, true, said(t, func() string {
					log, _, _ := c.passes(2)
					return log
				}))
			})
		}
	}
}

// A start can fail before it reaches the provider: an old process of the session
// cannot be ended. That says nothing about the conversation either.
func TestConversationOutlivesAStartThatNeverReachedTheProvider(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   func(*dyingRuntime) runtime.Provider
	}{
		{name: "an old process lives on", on: func(d *dyingRuntime) runtime.Provider { return &survivorRuntime{d} }},
		{name: "a dead session cannot be removed", on: func(d *dyingRuntime) runtime.Provider { return &corpseRuntime{d} }},
	} {
		for _, provider := range []string{"claude", "codex"} {
			for _, mode := range []string{"always", "on_demand"} {
				t.Run(tc.name+"/"+provider+"/"+mode, func(t *testing.T) {
					c := newUpdatedCity(t, provider)
					c.env.cfg.NamedSessions[0].Mode = mode
					c.set(map[string]string{"wake_request": "explicit"})
					d := c.dying(false, func(int, string) (bool, string) { return false, "" })
					c.runtime = tc.on(d)
					log := said(t, func() string {
						log, _, _ := c.passes(3)
						return log
					})
					if len(d.commands) != 0 || c.metadata("session_key") != hookRollConversation || c.metadata("failed_resumes") != "" || c.metadata("wake_attempts") == "0" {
						t.Fatalf("starts = %q, session_key = %q, failed_resumes = %q, wake_attempts = %q, want a counted wake, no start and the conversation: %s",
							d.commands, c.metadata("session_key"), c.metadata("failed_resumes"), c.metadata("wake_attempts"), log)
					}
					c.runtime = d
					c.set(map[string]string{"wake_request": "explicit"})
					c.wantRunning(t, d, true, log+c.pass())
				})
			}
		}
	}
}

// Where an older rule drops a conversation, the log names it too.
func TestOlderRulesSayWhichConversationTheyDrop(t *testing.T) {
	for _, tc := range []struct {
		name, mode, provider, rule string
		after                      time.Duration
	}{
		{name: "on demand, ten seconds", mode: "on_demand", provider: "claude", after: 10 * time.Second, rule: "the session ended and nobody had stopped it (failed starts in a row: 1,"},
		{name: "on demand, an hour", mode: "on_demand", provider: "claude", after: time.Hour, rule: "the session ended and nobody had stopped it (failed starts in a row: 0,"},
		{name: "codex, ten seconds", mode: "always", provider: "codex", after: 10 * time.Second, rule: "it is dropped at the first such end with codex (failed starts in a row: 1,"},
		{name: "two minutes", mode: "always", provider: "claude", after: 2 * time.Minute, rule: "the session ended before it had worked for a while (failed starts in a row: 0,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUpdatedCity(t, tc.provider)
			c.env.cfg.NamedSessions[0].Mode = tc.mode
			c.set(map[string]string{"wake_request": "explicit"})
			d := c.dying(false, func(int, string) (bool, string) { return false, "" })
			c.wantRunning(t, d, true, c.pass())
			if err := c.env.sp.Stop(c.name); err != nil {
				t.Fatal(err)
			}
			c.env.clk.Time = c.env.clk.Time.Add(tc.after - 10*time.Second)
			log := said(t, func() string { return c.pass() })
			if key := c.metadata("session_key"); key == hookRollConversation {
				t.Errorf("session_key = %q, want it dropped", key)
			}
			if want := "dropped the conversation of " + c.name + ": " + tc.rule; strings.Count(log, want) != 1 || strings.Count(log, "dropped the conversation") != 1 || !strings.Contains(log, "old="+hookRollConversation) {
				t.Errorf("gc did not say once %q: %s", want, log)
			}
		})
	}
}

// An error that the provider did not mark as one before the launch can come from
// a program that ran. Nothing counts it, so a Codex conversation is not tried
// again and again on it.
func TestCodexConversationIsNotTriedForGoodOnAnUnknownError(t *testing.T) {
	c := newUpdatedCity(t, "codex")
	c.changeSkill(t)
	resumed, fresh, log := c.starts(t, 4, errors.New("sending startup nudge: target pane has exited"), false)
	if resumed != 1 || fresh == nil {
		t.Errorf("%d starts resumed, then %+v, want one and then a new conversation: %s", resumed, fresh, log)
	}
}

// after is a road by which one start of a session fails.
type after string

const (
	beforeItsLaunch after = "before its launch"
	duringTheStart  after = "during the start"
	rightAfterIt    after = "right after it"
	atTheLastLook   after = "at the last look" // gc has the start in hand still and looks once more
)

// quietSession is a session that runs in its conversation and has nothing to do,
// and starts on the runtime d. How its starts die is up to the test.
func quietSession(t *testing.T, provider, mode string, dies after) (*updatedCity, *dyingRuntime) {
	t.Helper()
	c := newUpdatedCity(t, provider)
	c.env.cfg.NamedSessions[0].Mode = mode
	d := c.dying(dies == rightAfterIt, func(int, string) (bool, string) { return false, "" })
	d.atLook = dies == atTheLastLook
	c.env.startOptions = append(slices.Clone(c.env.startOptions), withStartStabilityWaiter(func(context.Context, string) bool {
		if d.doomed {
			d.doomed = false
			if err := d.Fake.Stop(c.name); err != nil {
				t.Error(err)
			}
		}
		return true
	}))
	c.set(map[string]string{"wake_request": "explicit"})
	c.wantRunning(t, d, true, c.pass())
	d.commands = nil
	return c, d
}

// A session that is woken on demand and whose start ends before its launch is
// wanted as before: that start had used up what asked for it. It comes up when the
// cause is over, also after a quarantine, and nobody has to ask again. A session
// without a conversation to go on with is no different.
func TestOnDemandSessionKeepsItsWakeOverAStartThatLaunchedNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refusal  error
		failures int
		passes   int
		fresh    bool // every wake of the session starts a new conversation
	}{
		{name: "a full disk", refusal: errsBeforeLaunch["a full disk"], failures: 1, passes: 3},
		{name: "refused in pre_start", refusal: errsBeforeLaunch["refused in pre_start"], failures: 3, passes: 5},
		{name: "a preparation takes long", refusal: runtime.PreStartFailed(fmt.Errorf("%w: exit status 75", runtime.ErrPreStartPending)), failures: 1, passes: 3},
		{name: "a full disk until a quarantine", refusal: errsBeforeLaunch["a full disk"], failures: 6, passes: 14},
		{name: "a full disk and a new conversation at every wake", refusal: errsBeforeLaunch["a full disk"], failures: 3, passes: 5, fresh: true},
	} {
		for _, provider := range []string{"claude", "codex"} {
			for _, asked := range []string{"its settings changed", "woken by hand"} {
				t.Run(fmt.Sprintf("%s/%s/%s", tc.name, provider, asked), func(t *testing.T) {
					c, d := quietSession(t, provider, "on_demand", duringTheStart)
					if tc.fresh {
						c.env.cfg.Agents[0].WakeMode = "fresh"
					}
					d.refuses = func(start int) error {
						if start <= tc.failures {
							return tc.refusal
						}
						return nil
					}
					if asked == "its settings changed" {
						c.changeSkill(t)
					} else {
						c.sleep()
						c.set(map[string]string{"wake_request": "explicit"})
					}
					log, _, _ := c.passes(tc.passes)
					c.wantRunning(t, d, !tc.fresh, log)
					if len(d.commands) != tc.failures+1 || c.metadata("failed_resumes") != "" {
						t.Errorf("starts = %q, failed_resumes = %q, want %d that launched nothing, one that lives and no count: %s", d.commands, c.metadata("failed_resumes"), tc.failures, log)
					}
					if c.metadata("wake_request") != "" || c.metadata("pending_create_claim") != "" {
						t.Errorf("wake_request = %q, pending_create_claim = %q, want the wake used up: %s", c.metadata("wake_request"), c.metadata("pending_create_claim"), log)
					}
				})
			}
		}
	}
}

// A session whose row names no conversation has only the wish to start, and keeps
// it as well.
func TestStartWithoutAConversationIsTriedAgainAfterAFullDisk(t *testing.T) {
	c, d := quietSession(t, "codex", "on_demand", duringTheStart)
	c.sleep()
	c.set(map[string]string{"session_key": "", "started_config_hash": "", "wake_request": "explicit"})
	d.refuses = func(start int) error {
		if start == 1 {
			return errsBeforeLaunch["a full disk"]
		}
		return nil
	}
	log, _, _ := c.passes(3)
	c.wantRunning(t, d, false, log)
	if len(d.commands) != 2 {
		t.Errorf("starts = %q, want two: %s", d.commands, log)
	}
}

// What wants a session from outside its row is asked anew by every pass. A start
// that such a wish alone brought about, and that failed, writes no wake down for
// it: the session comes up while the wish stands, and stays down once it is gone.
// Somebody's wake by hand beside it is kept.
func TestFailedStartWritesDownNoWakeThatNobodyAskedFor(t *testing.T) {
	ticket := beads.Bead{ID: "gc-ticket", Type: "task", Status: "in_progress"}
	wishes := []struct {
		name      string
		come, end func(*updatedCity)
	}{
		{
			name: "a pin",
			come: func(c *updatedCity) { c.set(map[string]string{"pin_awake": "true"}) },
			end:  func(c *updatedCity) { c.set(map[string]string{"pin_awake": ""}) },
		},
		{
			name: "a ticket that is closed",
			come: func(c *updatedCity) { ticket.Assignee = c.name; c.work = []beads.Bead{ticket} },
			end:  func(c *updatedCity) { c.work = nil },
		},
		{
			name: "a ticket that goes to another lane",
			come: func(c *updatedCity) { ticket.Assignee = c.name; c.work = []beads.Bead{ticket} },
			end: func(c *updatedCity) {
				other := ticket
				other.Assignee = "another-lane"
				c.work = []beads.Bead{other}
			},
		},
		{
			name: "routed work",
			come: func(c *updatedCity) { c.routed = true },
			end:  func(c *updatedCity) { c.routed = false },
		},
	}
	for _, wish := range wishes {
		for _, fails := range []after{beforeItsLaunch, duringTheStart, rightAfterIt, atTheLastLook} {
			for _, tc := range []struct {
				name         string
				ends, byHand bool
			}{{name: "it ends"}, {name: "it stands"}, {name: "it ends and a wake by hand stands", byHand: true}} {
				tc.ends = tc.name != "it stands"
				t.Run(fmt.Sprintf("%s/%s/%s", wish.name, fails, tc.name), func(t *testing.T) {
					c, d := quietSession(t, "claude", "on_demand", fails)
					c.sleep()
					wish.come(c)
					if tc.byHand {
						c.set(map[string]string{"wake_request": "explicit"})
					}
					end := func() {
						if tc.ends {
							wish.end(c)
						}
					}
					if fails == beforeItsLaunch {
						d.refuses = func(start int) error {
							if start > 1 {
								return nil
							}
							end()
							return runtime.PreStartFailed(fmt.Errorf("%w: exit status 75", runtime.ErrPreStartPending))
						}
					} else {
						d.dies = func(start int, _ string) (bool, string) {
							if start == 1 {
								end()
							}
							return start == 1, ""
						}
					}
					log, _, _ := c.passes(4)
					if !tc.ends || tc.byHand {
						c.wantRunning(t, d, true, log)
						if len(d.commands) != 2 {
							t.Errorf("starts = %q, want one that fails and one that lives: %s", d.commands, log)
						}
						return
					}
					if len(d.commands) != 1 || c.env.sp.IsRunning(c.name) || c.metadata("wake_request") != "" || c.metadata("pending_create_claim") != "" {
						t.Errorf("starts = %q, wake_request = %q, pending_create_claim = %q, want one start and nothing that asks for the next: %s",
							d.commands, c.metadata("wake_request"), c.metadata("pending_create_claim"), log)
					}
					if c.metadata("session_key") != hookRollConversation {
						t.Errorf("session_key = %q, want the conversation: %s", c.metadata("session_key"), log)
					}
				})
			}
		}
	}
}

// The next pass wants a session that is always up by itself, so its failed start
// writes no wake down either: gc would announce it as refused in a quarantine.
func TestFailedStartOfASessionThatIsAlwaysUpWritesDownNoWake(t *testing.T) {
	c, d := quietSession(t, "claude", "always", duringTheStart)
	d.refuses = func(int) error { return errsBeforeLaunch["a full disk"] }
	c.changeSkill(t)
	log := c.pass()
	if len(d.commands) != 1 || c.metadata("wake_request") != "" || c.metadata("pending_create_claim") != "" {
		t.Errorf("starts = %q, wake_request = %q, pending_create_claim = %q, want one start and no request: %s",
			d.commands, c.metadata("wake_request"), c.metadata("pending_create_claim"), log)
	}
}

// A reset asks for a start on the row as well, and the start uses it up. It leaves
// a new key on the row for Claude Code and none for Codex, whose row then has
// nothing else that would bring the session up.
func TestResetOutlivesAStartThatLaunchedNothing(t *testing.T) {
	for provider, key := range map[string]string{"claude": "conversation-2", "codex": ""} {
		t.Run(provider, func(t *testing.T) {
			c, d := quietSession(t, provider, "on_demand", duringTheStart)
			c.sleep()
			reset := sessionpkg.RestartRequestPatch(key, c.env.clk.Now())
			reset["session_key"] = key
			c.set(reset)
			d.refuses = func(start int) error {
				if start == 1 {
					return errsBeforeLaunch["a full disk"]
				}
				return nil
			}
			log, _, _ := c.passes(3)
			c.wantRunning(t, d, false, log)
			if len(d.commands) != 2 {
				t.Errorf("starts = %q, want one that launched nothing and one that lives: %s", d.commands, log)
			}
		})
	}
}

// A named session that has been up before keeps its row when one start of it
// fails, also when it has no conversation to go on with: the row still is its
// identity. The next start brings it up in the same row.
func TestFailedStartKeepsTheRowOfASessionThatWasUp(t *testing.T) {
	for _, without := range []struct {
		name string
		take func(*testing.T, *updatedCity)
	}{
		{name: "every wake starts a new conversation", take: func(t *testing.T, c *updatedCity) {
			c.env.cfg.Agents[0].WakeMode = "fresh"
			c.changeSkill(t)
		}},
		{name: "the file of its conversation is gone", take: func(t *testing.T, c *updatedCity) {
			if err := os.Remove(c.claudeConversation(c.workDir)); err != nil {
				t.Fatal(err)
			}
			c.changeSkill(t)
		}},
		{name: "its conversation was dropped", take: func(_ *testing.T, c *updatedCity) {
			c.sleep()
			c.set(map[string]string{"session_key": "", "started_config_hash": "", "wake_request": "explicit"})
		}},
	} {
		for _, mode := range []string{"always", "on_demand"} {
			for _, fails := range []after{beforeItsLaunch, duringTheStart, rightAfterIt, atTheLastLook} {
				for _, async := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/async=%v", without.name, mode, fails, async), func(t *testing.T) {
						c, d := quietSession(t, "claude", mode, fails)
						c.async = async
						// The session layer tries a conversation anew within the same start, so
						// the test counts the starts of the first pass and not the first one alone.
						first := true
						d.dies = func(int, string) (bool, string) { return first, "" }
						if fails == beforeItsLaunch {
							d.refuses = func(int) error {
								if first {
									return errsBeforeLaunch["a full disk"]
								}
								return nil
							}
						}
						without.take(t, c)
						log := c.pass()
						if len(d.commands) == 0 || c.env.sp.IsRunning(c.name) {
							t.Fatalf("starts = %q, want some and none that lives: %s", d.commands, log)
						}
						first = false
						log += c.pass() // the very next one: no claim has to run out first
						c.wantRunning(t, d, false, log)
						rows, err := loadSessionBeads(c.env.store)
						if err != nil {
							t.Fatal(err)
						}
						if len(rows) != 1 || rows[0].ID != c.id || rows[0].Status == "closed" {
							t.Errorf("session rows = %+v, want the row %s alone and open: %s", rows, c.id, log)
						}
					})
				}
			}
		}
	}
}

// A start can end in ways that say neither that nothing was launched nor that the
// program died: gc ends the program itself, at a question that nobody answers,
// when the time is over, or because the controller stops. The row, the wish to
// start and the conversation outlive one such start as well. Codex alone loses its
// conversation when it was woken by hand and gc cannot tell what went wrong.
func TestStartThatGcEndedItselfIsTriedAgain(t *testing.T) {
	for name, failure := range map[string]error{
		"a question nobody answers": errors.New("the startup dialog waits for an answer"),
		"the time is over":          fmt.Errorf("starting session: %w", context.DeadlineExceeded),
		"the controller stops":      fmt.Errorf("starting session: %w", context.Canceled),
	} {
		for _, provider := range []string{"claude", "codex"} {
			for _, mode := range []string{"always", "on_demand"} {
				for _, byHand := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/by hand=%v", name, provider, mode, byHand), func(t *testing.T) {
						c, d := quietSession(t, provider, mode, duringTheStart)
						stops := errors.Is(failure, context.Canceled)
						ctx, stop := context.WithCancel(t.Context())
						defer stop()
						c.async, c.ctx = true, ctx
						d.refuses = func(start int) error {
							if start > 1 {
								return nil
							}
							if stops {
								stop()
							}
							return failure
						}
						if byHand {
							c.sleep()
							c.set(map[string]string{"wake_request": "explicit"})
						} else {
							c.changeSkill(t)
						}
						log := c.pass()
						if len(d.commands) != 1 {
							t.Fatalf("starts = %q, want one that failed: %s", d.commands, log)
						}
						c.ctx = nil
						// One pass sees that the settings still differ and the next one starts the
						// session: no claim has to run out first.
						log += c.pass() + c.pass()
						c.wantRunning(t, d, provider == "claude" || stops || !byHand, log)
						if row, err := c.env.store.Get(c.id); err != nil || row.Status == "closed" || len(d.commands) != 2 {
							t.Errorf("starts = %q, the row is %q (%v), want two starts in one open row: %s", d.commands, row.Status, err, log)
						}
					})
				}
			}
		}
	}
}

// Changed settings start the session anew, and the controller stops just when the
// program has come up: gc ends the program with it. The next controller goes on in
// the same row and the same conversation.
func TestStartUnderAStoppingControllerCostsNoRow(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, mode := range []string{"always", "on_demand"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				c, d := quietSession(t, provider, mode, duringTheStart)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				c.async, c.ctx = true, ctx
				options := c.env.startOptions
				c.env.startOptions = append(slices.Clone(options), withStartStabilityWaiter(func(context.Context, string) bool {
					stop()
					return false
				}))
				c.changeSkill(t)
				log := c.pass()
				if len(d.commands) != 1 || c.env.sp.IsRunning(c.name) {
					t.Fatalf("starts = %q, want one that ended with the controller: %s", d.commands, log)
				}
				c.ctx, c.env.startOptions = nil, options
				more, _, _ := c.passes(4)
				log += more
				c.wantRunning(t, d, true, log)
				if row, err := c.env.store.Get(c.id); err != nil || row.Status == "closed" || len(d.commands) != 2 {
					t.Errorf("starts = %q, the row is %q (%v), want two starts in one open row: %s", d.commands, row.Status, err, log)
				}
			})
		}
	}
}

// killedInAStart changes the session's settings and leaves its row as a controller
// does that is killed while it starts the session anew: the start writes nothing
// more. It returns what gc wrote.
func (c *updatedCity) killedInAStart(t *testing.T, d *dyingRuntime) string {
	t.Helper()
	var left map[string]string
	refuses := d.refuses
	d.refuses = func(int) error {
		row, err := c.env.store.Get(c.id)
		if err != nil {
			return err
		}
		left = maps.Clone(row.Metadata)
		return errsBeforeLaunch["a full disk"]
	}
	c.changeSkill(t)
	log := c.pass()
	d.refuses = refuses
	if len(d.commands) != 1 || left["pending_create_claim"] != "true" || left["last_woke_at"] == "" {
		t.Fatalf("starts = %q, the row in the start is %v, want one start with its claim: %s", d.commands, left, log)
	}
	c.set(left)
	return log
}

// The controller is killed while it starts the session anew for changed settings.
// The claim of that start runs out, and the next controller goes on in the same row
// and the same conversation.
func TestKilledControllerCostsNoRow(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, mode := range []string{"always", "on_demand"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				c, d := quietSession(t, provider, mode, duringTheStart)
				log := c.killedInAStart(t, d)
				more, _, _ := c.passes(4)
				log += more
				c.wantRunning(t, d, true, log)
				if row, err := c.env.store.Get(c.id); err != nil || row.Status == "closed" || len(d.commands) != 2 {
					t.Errorf("starts = %q, the row is %q (%v), want two starts in one open row: %s", d.commands, row.Status, err, log)
				}
			})
		}
	}
}

// After the kill the starts fail again and again. That is the ordinary road of a
// failed start: five of them, then the quarantine, and the session comes up when
// the cause is over.
func TestStartsThatFailAfterAKilledControllerReachTheQuarantine(t *testing.T) {
	c, d := quietSession(t, "claude", "on_demand", duringTheStart)
	full := true
	d.refuses = func(int) error {
		if full {
			return errsBeforeLaunch["a full disk"]
		}
		return nil
	}
	log := c.killedInAStart(t, d)
	c.env.clk.Time = c.env.clk.Time.Add(2 * time.Minute) // the claim runs out
	for range defaultMaxWakeAttempts + 3 {
		log += c.pass()
	}
	if tried := len(d.commands) - 1; tried != defaultMaxWakeAttempts || c.metadata("quarantined_until") == "" {
		t.Fatalf("%d starts after the kill, quarantined_until = %q, want %d and a quarantine: %s", tried, c.metadata("quarantined_until"), defaultMaxWakeAttempts, log)
	}
	full = false
	c.env.clk.Time = c.env.clk.Time.Add(2 * defaultQuarantineDuration)
	more, _, _ := c.passes(3)
	c.wantRunning(t, d, true, log+more)
}

// A session that never was up has no identity to lose: when the controller is
// killed in its very first start, the row is rolled back as a create that failed.
func TestKilledControllerRollsAFirstCreateBack(t *testing.T) {
	for _, state := range []string{"creating", "asleep"} {
		t.Run(state, func(t *testing.T) {
			c, d := quietSession(t, "claude", "on_demand", duringTheStart)
			log := c.killedInAStart(t, d)
			c.set(map[string]string{"creation_complete_at": "", "started_config_hash": "", "state": state})
			more, _, _ := c.passes(4)
			row, err := c.env.store.Get(c.id)
			if err != nil {
				t.Fatal(err)
			}
			if row.Status != "closed" || row.Metadata["state"] != "failed-create" {
				t.Errorf("the row is %q in state %q, want it rolled back as a failed create: %s", row.Status, row.Metadata["state"], log+more)
			}
		})
	}
}

// The controller goes down and leaves the programs up, as at an update of gc. The
// start that it cut short has a program that lives, in a new conversation. The row
// keeps that conversation's key, and the next controller starts nothing.
func TestControllerThatLeavesTheProgramUpTakesNoKey(t *testing.T) {
	c, d := quietSession(t, "claude", "on_demand", duringTheStart)
	c.sleep()
	c.set(map[string]string{"session_key": "", "started_config_hash": "", "wake_request": "explicit"})
	ctx, stop := context.WithCancel(t.Context())
	c.async, c.ctx = true, ctx
	d.leaves = func(int) error {
		stop()
		return fmt.Errorf("starting session: %w", context.Canceled)
	}
	log := c.pass()
	key := c.metadata("session_key")
	if len(d.commands) != 1 || key == "" || !strings.Contains(d.commands[0], key) {
		t.Fatalf("starts = %q, session_key = %q, want one start and its key: %s", d.commands, key, log)
	}
	c.ctx, d.leaves = nil, nil
	more, _, _ := c.passes(3)
	if len(d.commands) != 1 || !c.env.sp.IsRunning(c.name) || c.metadata("session_key") != key {
		t.Errorf("starts = %q, session_key = %q, want the program of the first start and its key %q: %s", d.commands, c.metadata("session_key"), key, log+more)
	}
}

// Changed settings start the session anew, and its old program outlives the kill,
// so the start finds the name taken. The row stays, and the next passes bring the
// session up on the new settings, in the same conversation.
func TestProgramThatOutlivesItsKillCostsNoRow(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			c, d := quietSession(t, "claude", "on_demand", duringTheStart)
			c.async, d.outlives = async, true
			c.changeSkill(t)
			log := c.pass()
			if len(d.commands) != 0 || !c.env.sp.IsRunning(c.name) {
				t.Fatalf("starts = %q, want none beside the old program: %s", d.commands, log)
			}
			d.outlives = false
			for range 5 {
				log += c.pass()
			}
			c.wantRunning(t, d, true, log)
			if row, err := c.env.store.Get(c.id); err != nil || row.Status == "closed" || len(d.commands) != 1 {
				t.Errorf("starts = %q, the row is %q (%v), want one start in the open row: %s", d.commands, row.Status, err, log)
			}
		})
	}
}

// Somebody wakes the session by hand while a start of it runs, and that start
// fails. The wake is the newer one and stands, and the row with it.
func TestWakeThatComesDuringAFailedStartStands(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("a new conversation at every wake=%v", fresh), func(t *testing.T) {
			c, d := quietSession(t, "claude", "on_demand", duringTheStart)
			c.async = true
			if fresh {
				c.env.cfg.Agents[0].WakeMode = "fresh"
			}
			d.refuses = func(start int) error {
				if start > 1 {
					return nil
				}
				c.set(sessionpkg.RequestExplicitWakePatch("explicit", c.env.clk.Now()))
				return errsBeforeLaunch["a full disk"]
			}
			c.changeSkill(t)
			log, _, _ := c.passes(4)
			c.wantRunning(t, d, !fresh, log)
			if row, err := c.env.store.Get(c.id); err != nil || row.Status == "closed" || len(d.commands) != 2 {
				t.Errorf("starts = %q, the row is %q (%v), want two starts in one open row: %s", d.commands, row.Status, err, log)
			}
		})
	}
}

// A session with no conversation to go on with, whose program dies in every start,
// is tried until the quarantine and then waits for somebody to ask. Its row stays.
func TestSessionThatDiesInEveryStartIsNotTriedForGood(t *testing.T) {
	for _, dies := range []after{duringTheStart, rightAfterIt, atTheLastLook} {
		t.Run(string(dies), func(t *testing.T) {
			c, d := quietSession(t, "claude", "on_demand", dies)
			c.env.cfg.Agents[0].WakeMode = "fresh"
			d.dies = func(int, string) (bool, string) { return true, "" }
			c.changeSkill(t)
			var log string
			for range defaultMaxWakeAttempts {
				tried := len(d.commands)
				log += c.pass()
				if len(d.commands) == tried {
					t.Fatalf("a pass before the quarantine tried no start after %q: %s", d.commands, log)
				}
			}
			tried := len(d.commands)
			for range 3 {
				c.env.clk.Time = c.env.clk.Time.Add(2 * defaultQuarantineDuration)
				more, _, _ := c.passes(3)
				log += more
			}
			row, err := c.env.store.Get(c.id)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.commands) != tried || row.Status == "closed" || c.metadata("wake_request") != "" {
				t.Errorf("%d starts after the quarantine, the row is %s, wake_request = %q, want none, the row open and nothing that asks: %s",
					len(d.commands)-tried, row.Status, c.metadata("wake_request"), log)
			}
		})
	}
}

// The controller stops while a session that somebody woke is made ready for its
// start. The next controller brings it up in its conversation.
func TestWakeByHandOutlivesTheEndOfTheController(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			c, d := quietSession(t, provider, "on_demand", duringTheStart)
			c.sleep()
			c.set(map[string]string{"wake_request": "explicit"})
			ctx, stop := context.WithCancel(t.Context())
			c.async, c.ctx = true, ctx
			d.refuses = func(int) error {
				stop()
				return runtime.PreStartFailed(context.Canceled)
			}
			log := c.pass()
			if len(d.commands) != 1 {
				t.Fatalf("starts = %q, want one that was cut off: %s", d.commands, log)
			}
			c.ctx, d.refuses = nil, nil
			c.env.clk.Time = c.env.clk.Time.Add(2 * time.Minute)
			more, _, _ := c.passes(2)
			c.wantRunning(t, d, true, log+more)
		})
	}
}

// A program that is gone by the end of its start leaves its pane with the names of
// the session on it. That is no session that came up: gc announces no wake for it,
// and the next start is the one that counts.
func TestDeadPaneIsNoWake(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, dies := range []after{duringTheStart, rightAfterIt, atTheLastLook} {
			for _, async := range []bool{false, true} {
				if provider == "codex" && dies == atTheLastLook {
					continue // Codex loses its conversation at the first such end
				}
				t.Run(fmt.Sprintf("%s/%s/async=%v", provider, dies, async), func(t *testing.T) {
					c, d := quietSession(t, provider, "on_demand", dies)
					d.dies = func(start int, _ string) (bool, string) { return start == 1, "" }
					rec := events.NewFake()
					c.env.rec = rec
					woke := func() (n int) {
						for _, e := range rec.Events {
							if e.Type == events.SessionWoke {
								n++
							}
						}
						return n
					}
					c.async = async
					came := c.metadata("creation_complete_at")
					c.changeSkill(t)
					log := said(t, func() string { return c.pass() })
					if len(d.commands) != 1 || c.env.sp.IsRunning(c.name) {
						t.Fatalf("starts = %q, want one that died: %s", d.commands, log)
					}
					if woke() != 0 || c.metadata("creation_complete_at") != came || c.metadata("state") == "active" {
						t.Errorf("%d wakes announced, creation_complete_at = %q, state = %q, want no wake for a dead pane: %s", woke(), c.metadata("creation_complete_at"), c.metadata("state"), log)
					}
					for range 3 {
						log += said(t, func() string { return c.pass() })
					}
					c.wantRunning(t, d, true, log)
					if len(d.commands) != 2 || woke() != 1 {
						t.Errorf("starts = %q, %d wakes announced, want a second start and its wake: %s", d.commands, woke(), log)
					}
				})
			}
		}
	}
}

// Somebody woke the session by hand, and the program was gone at the last look at
// its start. The session comes up without a second request: in its conversation, or
// in a new one with Codex, which loses it at such an end.
func TestWakeByHandOutlivesADeathAtTheLastLook(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			c, d := quietSession(t, provider, "on_demand", atTheLastLook)
			c.sleep()
			d.dies = func(start int, _ string) (bool, string) { return start == 1, "" }
			c.set(map[string]string{"wake_request": "explicit"})
			log := said(t, func() string { log, _, _ := c.passes(3); return log })
			c.wantRunning(t, d, provider == "claude", log)
			if len(d.commands) != 2 {
				t.Errorf("starts = %q, want two: %s", d.commands, log)
			}
		})
	}
}

// blindRuntime cannot tell for a while whether a program lives.
type blindRuntime struct {
	*dyingRuntime
	blind bool
}

func (b *blindRuntime) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if b.blind {
		return runtime.Liveness{}, runtime.ErrRuntimeUnavailable
	}
	return runtime.ObserveLiveness(b.dyingRuntime, name, processNames), nil
}

// When nobody can tell whether the program of a failed start lives, gc neither
// announces a wake nor rolls the start back. The next pass looks again.
func TestFailedStartThatNobodyCanJudgeIsTriedAgain(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			c, d := quietSession(t, "claude", "on_demand", rightAfterIt)
			c.async = async
			b := &blindRuntime{dyingRuntime: d}
			c.runtime = b
			d.dies = func(start int, _ string) (bool, string) {
				b.blind = start == 1
				return start == 1, ""
			}
			came := c.metadata("creation_complete_at")
			c.changeSkill(t)
			log := said(t, func() string { return c.pass() })
			if len(d.commands) != 1 || c.metadata("creation_complete_at") != came || c.metadata("pending_create_claim") != "true" {
				t.Fatalf("starts = %q, creation_complete_at = %q, pending_create_claim = %q, want one start and its claim as before: %s",
					d.commands, c.metadata("creation_complete_at"), c.metadata("pending_create_claim"), log)
			}
			b.blind = false
			log += said(t, func() string { log, _, _ := c.passes(2); return log })
			c.wantRunning(t, d, true, log)
			if len(d.commands) != 2 {
				t.Errorf("starts = %q, want two: %s", d.commands, log)
			}
		})
	}
}

// Changed settings start a quiet session anew. The start that dies on them is one
// failed try of three, as any other, and the passes after it do not take the same
// settings for a further change. Codex alone loses its conversation when a program
// ends at the last look, and the session is up in a new one.
func TestChangedSettingsLeaveTheConversationItsThreeTries(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, mode := range []string{"always", "on_demand"} {
			for _, dies := range []after{duringTheStart, rightAfterIt, atTheLastLook} {
				for deaths, again := range map[int]bool{1: false, 3: true} {
					kept, tries := deaths < 3, min(deaths+1, 3)
					if provider == "codex" && dies == atTheLastLook {
						kept, tries = false, 1
					}
					t.Run(fmt.Sprintf("%s/%s/%s/%d deaths/changed again=%v", provider, mode, dies, deaths, again), func(t *testing.T) {
						c, d := quietSession(t, provider, mode, dies)
						d.dies = func(start int, command string) (bool, string) {
							return start <= deaths && strings.Contains(command, hookRollConversation), ""
						}
						c.changeSkill(t)
						log := said(t, func() string { log, _, _ := c.passes(1); return log })
						if again {
							c.changeSkill(t)
						}
						log += said(t, func() string { log, _, _ := c.passes(8); return log })
						c.wantRunning(t, d, kept, log)
						if d.resumed() != tries {
							t.Errorf("starts = %q, want %d in the old conversation: %s", d.commands, tries, log)
						}
					})
				}
			}
		}
	}
}

// refusingStore takes no write of a row's metadata.
type refusingStore struct{ beads.Store }

func (refusingStore) SetMetadataBatch(string, map[string]string) error {
	return errors.New("the store is away")
}

// The log names a dropped conversation when the row has lost it, not when the
// write failed and the row still holds it.
func TestConversationThatStaysOnTheRowIsNotCalledDropped(t *testing.T) {
	for name, drop := range map[string]func(sessionpkg.Info, *sessionpkg.Store){
		"a failed wake": func(info sessionpkg.Info, front *sessionpkg.Store) {
			recordWakeFailure(info, front, &clock.Fake{}, "worker", false)
		},
		"a session that ended early": func(info sessionpkg.Info, front *sessionpkg.Store) {
			recordChurn(info, front, &clock.Fake{}, "worker")
		},
	} {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/the write failed=%v", name, refused), func(t *testing.T) {
				var store beads.Store = beads.NewMemStore()
				row, err := store.Create(beads.Bead{Type: sessionpkg.BeadType, Labels: []string{sessionpkg.LabelSession}, Metadata: map[string]string{
					"session_name": "worker", "session_key": "key-1", "started_config_hash": "hash-1",
				}})
				if err != nil {
					t.Fatal(err)
				}
				info, err := sessionFrontDoor(store).Get(row.ID)
				if err != nil {
					t.Fatal(err)
				}
				if refused {
					store = refusingStore{store}
				}
				log := said(t, func() string { drop(info, sessionFrontDoor(store)); return "" })
				if got := strings.Contains(log, "dropped the conversation of worker"); got == refused {
					t.Errorf("gc called the conversation dropped: %v, the write failed: %v: %s", got, refused, log)
				}
			})
		}
	}
}
