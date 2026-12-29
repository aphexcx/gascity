package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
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
	dies       func(start int, command string) (dead bool, words string)
	commands   []string
}

func (d *dyingRuntime) Start(ctx context.Context, name string, cfg runtime.Config) error {
	d.commands = append(d.commands, cfg.Command)
	dead, words := d.dies(len(d.commands), cfg.Command)
	if err := d.Fake.Start(ctx, name, cfg); err != nil || !dead {
		return err
	}
	if err := d.Stop(name); err != nil {
		return err
	}
	if d.rightAfter {
		d.SetPeekOutput(name, words)
		return nil
	}
	// tmux blacks the key out in the error, as it does with every value of the environment.
	return fmt.Errorf("%w: session %q; last pane output:\n%s", runtime.ErrSessionDiedDuringStartup, name, strings.ReplaceAll(words, hookRollConversation, runtime.RedactedValue))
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

// A session that is woken on demand can lie for a while after a start that
// failed. Its conversation is there when it is wanted again, and the count of a
// bad one goes on.
func TestOnDemandSessionKeepsItsConversationUntilItIsWantedAgain(t *testing.T) {
	onDemand := func(t *testing.T, provider string) *updatedCity {
		c := newUpdatedCity(t, provider)
		c.env.cfg.NamedSessions[0].Mode = "on_demand"
		return c
	}
	for _, provider := range []string{"claude", "codex"} {
		t.Run("it failed before the launch/"+provider, func(t *testing.T) {
			c := onDemand(t, provider)
			d := c.dying(false, func(int, string) (bool, string) { return false, "" })
			c.env.sp.StartErrors[c.name] = errsBeforeLaunch["a full disk"]
			c.set(map[string]string{"wake_request": "explicit"})
			log, _, _ := c.passes(3)
			if len(d.commands) != 1 || c.metadata("session_key") != hookRollConversation {
				t.Fatalf("starts = %q, session_key = %q, want one start and the conversation: %s", d.commands, c.metadata("session_key"), log)
			}
			delete(c.env.sp.StartErrors, c.name)
			c.set(map[string]string{"wake_request": "explicit"})
			c.wantRunning(t, d, true, log+c.pass())
		})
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
