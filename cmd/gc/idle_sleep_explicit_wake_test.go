package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/suspensionstate"
)

// seatQuietTime is the idle sleep of the seats below. A pass runs every minute.
const seatQuietTime = "2m"

func agentSleepsAfterIdle(cfg *config.City) { cfg.Agents[0].SleepAfterIdle = seatQuietTime }

func agentWithoutAttachSleepsAfterIdle(cfg *config.City) {
	cfg.Agents[0].SleepAfterIdle, cfg.Agents[0].Attach = seatQuietTime, boolPtr(false)
}

func agentSleepsAtOnce(cfg *config.City) { cfg.Agents[0].SleepAfterIdle = "0s" }

func citySleepsAfterIdle(cfg *config.City) { cfg.SessionSleep.InteractiveResume = seatQuietTime }

// seatWake is a way to ask for a session that sleeps, through the entry point
// that its command or route uses. message marks one that brings words, which the
// session has to get.
type seatWake struct {
	name    string
	message bool
	ask     func(t *testing.T, c *seatCity, words string)
}

// seatWakes begin with the three that write the request in ways of their own.
var seatWakes = []seatWake{
	{"chat post", true, func(t *testing.T, c *seatCity, words string) {
		answer := c.say(t, testRoom("bound"), words).Delivery
		if len(answer.Members) != 1 || answer.Members[0].Status != extmsg.InboundDeliveryPending {
			t.Fatalf("answer = %+v, want one that waits for the session", answer)
		}
	}},
	{"session wake", false, func(t *testing.T, c *seatCity, _ string) { c.wake(t) }},
	{"sling that asks for its lane", false, func(t *testing.T, c *seatCity, _ string) {
		if res, err := sessionFrontDoor(c.store).RequestWakeOnly(c.seat(t).ID, time.Now()); err != nil || !res.Recorded {
			t.Fatalf("RequestWakeOnly = %+v, %v, want a recorded wake", res, err)
		}
	}},
	{"mail --notify", true, func(t *testing.T, c *seatCity, words string) {
		if err := sendMailNotifyWithWorker(c.nudgeTarget(t), c.store, c.sp, words, ""); err != nil {
			t.Fatal(err)
		}
	}},
	{"session nudge", true, func(t *testing.T, c *seatCity, words string) {
		var stdout, stderr bytes.Buffer
		if code := deliverSessionNudgeWithWorker(c.nudgeTarget(t), c.store, c.sp, words, nudgeDeliveryWaitIdle, false, &stdout, &stderr); code != 0 {
			t.Fatalf("gc session nudge = %d: %s", code, stderr.String())
		}
	}},
	{"wake over the API", false, func(t *testing.T, c *seatCity, _ string) {
		req := httptest.NewRequest(http.MethodPost, "/v0/city/wake-city/session/"+c.seat(t).ID+"/wake", nil)
		req.Header.Set("X-GC-Request", "true")
		rec := httptest.NewRecorder()
		c.server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("wake = %d %s", rec.Code, rec.Body.String())
		}
	}},
}

func (c *seatCity) nudgeTarget(t *testing.T) nudgeTarget {
	t.Helper()
	info := c.seat(t)
	return nudgeTarget{
		cityPath: c.cityPath, cfg: c.cfg, agent: c.cfg.Agents[0], sessionID: info.ID, sessionName: info.SessionName, alias: info.Alias,
		continuationEpoch: info.ContinuationEpoch, resolved: &config.ResolvedProvider{Name: "codex"},
	}
}

// wake is `gc session wake runner`.
func (c *seatCity) wake(t *testing.T) {
	t.Helper()
	if code, said := c.askToWake(t); code != 0 {
		t.Fatalf("gc session wake = %d: %s", code, said)
	}
}

// askToWake returns the exit status of `gc session wake runner` and what it says
// on standard error.
func (c *seatCity) askToWake(t *testing.T) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := doSessionWake(c.seat(t).ID, &stdout, &stderr, false, sessionWakeDeps{
		store: c.store, cfg: c.cfg, cityPath: c.cityPath, cityResolved: true, now: time.Now,
		withdrawQueuedWaitNudges:  func(string, []string) error { return nil },
		cityUsesManagedReconciler: func(string) bool { return true },
		pokeController:            func(string) error { return nil },
	})
	return code, stderr.String()
}

// suspendOverAPI is a suspend of the one session, as the dashboard asks for it.
func (c *seatCity) suspendOverAPI(t *testing.T) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v0/city/wake-city/session/"+c.seat(t).ID+"/suspend", nil)
	req.Header.Set("X-GC-Request", "true")
	rec := httptest.NewRecorder()
	c.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", rec.Code, rec.Body.String())
	}
}

// suspendAfterDirectStart suspends a seat in a run that began past the
// controller, as with `gc session attach`: the drain that ended the run before is
// still on the row.
func suspendAfterDirectStart(t *testing.T, c *seatCity) {
	t.Helper()
	c.sleep(t)
	if err := session.NewManagerWithOptions(c.store, c.sp, session.WithCityPath(c.cityPath)).Start(t.Context(), c.seat(t).ID, "echo", runtime.Config{Command: "echo"}); err != nil {
		t.Fatal(err)
	}
	if row := c.seat(t); !c.sp.IsRunning("runner") || row.DrainAt == "" {
		t.Fatalf("running = %v, drain_at = %q, want a seat that runs with an old drain on its row", c.sp.IsRunning("runner"), row.DrainAt)
	}
	<-time.After(10 * time.Second)
	c.wake(t)
	<-time.After(10 * time.Second)
	c.suspendOverAPI(t)
}

// got counts the pastes into the session that carry the words of a person.
func (c *seatCity) got() (n int) {
	for _, call := range c.sp.SnapshotCalls() {
		if call.Method == "Nudge" && strings.Contains(call.Message, "words-of-a-person") {
			n++
		}
	}
	return n
}

// minute lets a minute go by and runs the pass at its end.
func (c *seatCity) minute() {
	<-time.After(seatPassEvery)
	c.pass()
}

// newIdleSleepCity returns a city whose on-demand seat runs, is bound to a room
// and sleeps after seatQuietTime.
func newIdleSleepCity(t *testing.T, set func(*config.City)) *seatCity {
	t.Helper()
	managed, poke := nudgeCityUsesManagedReconciler, nudgePokeController
	nudgeCityUsesManagedReconciler = func(string) bool { return true }
	nudgePokeController = func(string) error { return nil }
	t.Cleanup(func() { nudgeCityUsesManagedReconciler, nudgePokeController = managed, poke })
	c := newSeatCity(t, "on_demand", "")
	set(c.cfg)
	c.sp.WaitForIdleErrors["runner"] = nil // the pane shows an empty prompt
	c.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
	c.pass()
	if !c.sp.IsRunning("runner") {
		t.Fatal("the seat did not start")
	}
	bindRoom(t, c.rooms, testRoom("bound"), c.seat(t).ID)
	return c
}

// untilStopped runs passes until the seat's runtime is gone and returns how many.
func (c *seatCity) untilStopped(t *testing.T) (passes int) {
	t.Helper()
	for c.sp.IsRunning("runner") {
		if passes++; passes > 12 {
			t.Fatalf("the seat did not fall asleep: %+v", c.seat(t))
		}
		c.minute()
	}
	return passes
}

// sleep runs passes until the seat's idle sleep is complete, and shows that the
// seat sleeps on by itself. It returns the passes until its runtime was gone.
func (c *seatCity) sleep(t *testing.T) int {
	t.Helper()
	passes := c.untilStopped(t)
	for range 3 {
		c.minute()
	}
	if row := c.seat(t); c.sp.IsRunning("runner") || row.MetadataState != "asleep" || row.SleepReason != "idle" || row.SleepPolicyFingerprint == "" {
		t.Fatalf("running = %v, row %s/%s, want the seat asleep by its own idle sleep", c.sp.IsRunning("runner"), row.MetadataState, row.SleepReason)
	}
	return passes
}

// sameQuietTime compares the passes that two idle sleeps took. The look whether
// the pane is idle runs beside the pass that asks for it and answers in that
// pass or the next.
func sameQuietTime(t *testing.T, first, again int) {
	t.Helper()
	if again < first-1 || again > first+1 {
		t.Errorf("the seat slept after %d passes, want %d as the first time", again, first)
	}
}

// inIdleSleepCity runs test in a city of its own, on a clock of its own.
func inIdleSleepCity(t *testing.T, set func(*config.City), test func(*testing.T, *seatCity)) {
	t.Setenv("GC_BEADS", "file")
	synctest.Test(t, func(t *testing.T) { test(t, newIdleSleepCity(t, set)) })
}

// TestEveryWakeStartsASeatThatFellAsleepByItself: a seat's own idle sleep holds
// back the wakes that its configuration alone would give it, never one that
// somebody asks for. The seat then sleeps again after the same quiet time.
func TestEveryWakeStartsASeatThatFellAsleepByItself(t *testing.T) {
	type city struct {
		name string
		set  func(*config.City)
		seatWake
	}
	cases := []city{
		{"session_sleep of the city", citySleepsAfterIdle, seatWakes[0]},
		{"agent nobody attaches to", agentWithoutAttachSleepsAfterIdle, seatWakes[0]},
	}
	for _, wake := range seatWakes {
		cases = append(cases, city{"sleep_after_idle of the agent", agentSleepsAfterIdle, wake})
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+tc.seatWake.name, func(t *testing.T) {
			inIdleSleepCity(t, tc.set, func(t *testing.T, c *seatCity) {
				first := c.sleep(t)
				tc.ask(t, c, "words-of-a-person")
				c.minute()
				if !c.sp.IsRunning("runner") {
					t.Fatalf("the seat sleeps on; row = %+v", c.seat(t))
				}
				if got := c.got(); tc.message && got != 1 {
					t.Errorf("the session got the words %d times, want once", got)
				}
				sameQuietTime(t, first, c.sleep(t))
			})
		})
	}
}

// TestWakeWhileASeatFallsAsleepStartsIt: the runtime of a seat ends before its
// row says that it sleeps. A wake in between asks for a session that is gone
// already, although the row's sleep is stamped after it. That holds between two
// passes, and inside the pass that finds the runtime gone: it records the end of
// the drain first and the sleep some time later, from what it read before.
func TestWakeWhileASeatFallsAsleepStartsIt(t *testing.T) {
	for _, wake := range seatWakes[:3] {
		for _, moment := range []string{"between two passes", "inside the pass"} {
			t.Run(moment+"/"+wake.name, func(t *testing.T) {
				inIdleSleepCity(t, agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
					c.untilStopped(t)
					if state := c.seat(t).MetadataState; state != string(session.StateDraining) {
						t.Fatalf("state = %s, want the row to say that the session still stops", state)
					}
					ask := func() {
						<-time.After(10 * time.Second)
						wake.ask(t, c, "words-of-a-person")
						<-time.After(10 * time.Second)
					}
					if moment == "between two passes" {
						ask()
					} else {
						c.events.onStopped = ask
					}
					c.minute() // finds the runtime gone
					if !c.sp.IsRunning("runner") {
						c.minute()
					}
					if got := c.got(); !c.sp.IsRunning("runner") || wake.message && got != 1 {
						t.Fatalf("running = %v, words %d times, want the seat up and the words once; row = %+v", c.sp.IsRunning("runner"), got, c.seat(t))
					}
				})
			})
		}
	}
}

// TestWakeOfARunningSeatDoesNotChangeItsIdleSleep: a wake that finds the seat
// running has what it asked for, but stays on the row until the next start. It
// neither keeps the seat awake nor brings it back, and it does not stand in for
// the next wake.
func TestWakeOfARunningSeatDoesNotChangeItsIdleSleep(t *testing.T) {
	for _, wake := range seatWakes[:3] {
		t.Run(wake.name, func(t *testing.T) {
			inIdleSleepCity(t, agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
				first := c.sleep(t)
				c.wake(t)
				c.minute()
				c.wake(t)
				if c.seat(t).WakeRequest == "" {
					t.Fatal("the row lost the wake of the running seat, so this case shows nothing")
				}
				sameQuietTime(t, first, c.sleep(t))
				wake.ask(t, c, "words-of-a-person")
				c.minute()
				if got := c.got(); !c.sp.IsRunning("runner") || wake.message && got != 1 {
					t.Fatalf("running = %v, words %d times, want the seat up and the words once; row = %+v", c.sp.IsRunning("runner"), got, c.seat(t))
				}
			})
		})
	}
}

// TestWakeOfASleepingSeatWithAPendingReset: `gc session reset` of a sleeping
// seat promises a fresh conversation at the next wake and wakes nobody. A
// message that comes then has to ask for the session itself.
func TestWakeOfASleepingSeatWithAPendingReset(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			inIdleSleepCity(t, agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
				c.sleep(t)
				if err := session.NewManagerWithOptions(c.store, c.sp, session.WithCityPath(c.cityPath)).RequestFreshRestart(c.seat(t).ID); err != nil {
					t.Fatal(err)
				}
				if committed {
					c.minute()
					c.minute()
				}
				if row := c.seat(t); c.sp.IsRunning("runner") || (row.ResetCommittedAt != "") != committed {
					t.Fatalf("running = %v, reset committed at %q, want a sleeping seat and committed = %v", c.sp.IsRunning("runner"), row.ResetCommittedAt, committed)
				}
				starts := c.sp.CountCalls("Start", "runner")
				seatWakes[0].ask(t, c, "words-of-a-person")
				c.minute()
				c.minute()
				if got, n := c.got(), c.sp.CountCalls("Start", "runner")-starts; !c.sp.IsRunning("runner") || got != 1 || n != 1 {
					t.Fatalf("running = %v, words %d times, %d starts, want one start and the words once; row = %+v", c.sp.IsRunning("runner"), got, n, c.seat(t))
				}
			})
		})
	}
}

// TestSuspendedOrDrainedSeatStaysDownWithoutAWake: a seat that a person
// suspended or drained does not come back by itself, and `gc session wake`
// brings it back.
func TestSuspendedOrDrainedSeatStaysDownWithoutAWake(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*config.City)
		do   func(*testing.T, *seatCity)
	}{
		{"suspended", agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
			c.wake(t) // of the running seat: the suspend counts more
			if err := sessionFrontDoor(c.store).ApplyPatch(c.seat(t).ID, map[string]string{
				"held_until": time.Now().Add(indefiniteHoldDuration).UTC().Format(time.RFC3339), "sleep_intent": "user-hold", "state": "suspended",
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{"suspended over the API, sleeps at once", agentSleepsAtOnce, func(t *testing.T, c *seatCity) {
			c.wake(t) // of the running seat
			<-time.After(10 * time.Second)
			c.suspendOverAPI(t)
		}},
		{"suspended over the API after a drain and a direct start, sleeps at once", agentSleepsAtOnce, suspendAfterDirectStart},
		{"suspended over the API after a drain and a direct start", agentSleepsAfterIdle, suspendAfterDirectStart},
		{"drained", agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
			if err := newDrainOps(c.sp).setDrainAck("runner"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inIdleSleepCity(t, tc.set, func(t *testing.T, c *seatCity) {
				tc.do(t, c)
				starts := c.sp.CountCalls("Start", "runner")
				c.passes()
				if c.sp.IsRunning("runner") || c.sp.CountCalls("Start", "runner") != starts {
					t.Fatalf("the seat came back by itself; row = %+v", c.seat(t))
				}
				c.wake(t)
				c.minute()
				if !c.sp.IsRunning("runner") {
					t.Fatalf("gc session wake did not start the seat; row = %+v", c.seat(t))
				}
			})
		})
	}
}

// TestAMessageDoesNotLiftTheHoldOfAnAgentOrACity: a message counts more than a
// session's own idle sleep and than the suspension of that one session, never more
// than that of its agent or its city. A sleeping session can have reasons of its
// own to start, which the idle sleep holds back: they must not ride on the message.
// Whoever asks hears of the suspension at once. gc keeps what they asked for, and
// the session starts for it after the resume.
func TestAMessageDoesNotLiftTheHoldOfAnAgentOrACity(t *testing.T) {
	holds := []struct {
		name string
		set  func(*testing.T, *seatCity, bool)
	}{
		{"agent", func(_ *testing.T, c *seatCity, on bool) { c.cfg.Agents[0].Suspended = on }},
		{"city", func(t *testing.T, c *seatCity, on bool) {
			t.Helper()
			if err := suspensionstate.SetCitySuspended(fsys.OSFS{}, c.cityPath, &on); err != nil {
				t.Fatal(err)
			}
		}},
	}
	seat := func(t *testing.T, c *seatCity) (session.Info, extmsg.ConversationRef) {
		c.sleep(t)
		return c.seat(t), testRoom("bound")
	}
	seatWithReset := func(t *testing.T, c *seatCity) (session.Info, extmsg.ConversationRef) {
		c.sleep(t)
		if err := session.NewManagerWithOptions(c.store, c.sp, session.WithCityPath(c.cityPath)).RequestFreshRestart(c.seat(t).ID); err != nil {
			t.Fatal(err)
		}
		c.minute()
		c.minute()
		if row := c.seat(t); c.sp.IsRunning("runner") || row.ResetCommittedAt == "" {
			t.Fatalf("running = %v, reset committed at %q, want a sleeping seat with a committed reset", c.sp.IsRunning("runner"), row.ResetCommittedAt)
		}
		return c.seat(t), testRoom("bound")
	}
	// Each of the following asks for the session and returns what the sender hears.
	post := func(t *testing.T, c *seatCity, room extmsg.ConversationRef) string {
		answer := c.say(t, room, "words-of-a-person").Delivery
		if len(answer.Members) != 1 || len(c.queued(t, "words-of-a-person")) != 1 {
			t.Fatalf("answer = %+v, %d copies wait, want one of each", answer, len(c.queued(t, "words-of-a-person")))
		}
		return answer.Members[0].Error
	}
	send := func(wake seatWake) func(*testing.T, *seatCity, extmsg.ConversationRef) string {
		return func(t *testing.T, c *seatCity, _ extmsg.ConversationRef) string {
			wake.ask(t, c, "words-of-a-person")
			return c.log.String()
		}
	}
	wake := func(t *testing.T, c *seatCity, _ extmsg.ConversationRef) string {
		code, said := c.askToWake(t)
		if code != 1 {
			t.Errorf("gc session wake = %d, want 1", code)
		}
		return said
	}
	mail, nudge := seatWakes[3], seatWakes[4]
	for _, tc := range []struct {
		name  string
		sleep func(*testing.T, *seatCity) (session.Info, extmsg.ConversationRef)
		ask   func(*testing.T, *seatCity, extmsg.ConversationRef) string
		words int // copies that the seat gets; the test's poller serves no other session
	}{
		{"seat/chat post", seat, post, 1},
		{"seat with a pending reset/chat post", seatWithReset, post, 1},
		{"manual session/chat post", manualSessionAsleep, post, 0},
		{"seat with a pending reset/" + mail.name, seatWithReset, send(mail), 1},
		{"seat with a pending reset/" + nudge.name, seatWithReset, send(nudge), 1},
		{"seat with a pending reset/session wake", seatWithReset, wake, 0},
	} {
		for _, hold := range holds {
			t.Run(hold.name+"/"+tc.name, func(t *testing.T) {
				inIdleSleepCity(t, agentSleepsAfterIdle, func(t *testing.T, c *seatCity) {
					row, room := tc.sleep(t, c)
					hold.set(t, c, true)
					c.minute()
					starts := c.sp.CountCalls("Start", row.SessionName)
					if said := tc.ask(t, c, room); !strings.Contains(said, "suspended") {
						t.Errorf("the answer does not name the suspension: %q", said)
					}
					c.passes()
					if now := c.sp.CountCalls("Start", row.SessionName); c.sp.IsRunning(row.SessionName) || now != starts {
						t.Fatalf("a session of a suspended %s started; row = %+v", hold.name, c.seatRow(t, row.ID))
					}
					hold.set(t, c, false)
					c.minute()
					c.minute()
					if now := c.sp.CountCalls("Start", row.SessionName); !c.sp.IsRunning(row.SessionName) || now != starts+1 {
						t.Fatalf("running = %v, %d starts after the resume, want one; row = %+v", c.sp.IsRunning(row.SessionName), now-starts, c.seatRow(t, row.ID))
					}
					if got := c.got(); got != tc.words {
						t.Errorf("the seat got the words %d times after the resume, want %d", got, tc.words)
					}
				})
			})
		}
	}
}

// manualSessionAsleep starts a session of the seat's agent by hand, as `gc
// session new` does, binds it to a room and lets it fall asleep. The seat sleeps
// from before.
func manualSessionAsleep(t *testing.T, c *seatCity) (session.Info, extmsg.ConversationRef) {
	t.Helper()
	c.sleep(t)
	info, err := session.NewManagerWithOptions(c.store, c.sp, session.WithCityPath(c.cityPath)).CreateSession(t.Context(), session.CreateOptions{
		Template: "runner", Title: "by hand", Command: "echo", WorkDir: c.cityPath, Provider: "catalog-provider",
		ExtraMeta: map[string]string{"session_origin": "manual"},
	})
	if err != nil {
		t.Fatal(err)
	}
	name, room := info.SessionName, testRoom("by-hand")
	c.sp.Activity[name], c.sp.WaitForIdleErrors[name] = time.Now().Add(-time.Hour), nil
	bindRoom(t, c.rooms, room, info.ID)
	for passes := 0; c.sp.IsRunning(name) || c.seatRow(t, info.ID).MetadataState != "asleep"; passes++ {
		if passes > 12 {
			t.Fatalf("the session did not fall asleep: %+v", c.seatRow(t, info.ID))
		}
		c.minute()
	}
	return c.seatRow(t, info.ID), room
}
