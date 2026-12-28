package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

// TestReportWaitingMessages looks at one queued message in passes a minute apart. Each
// letter of passes is one pass: r the session runs, a it is asleep, c it is being
// created, - there is none, ? the sessions could not be read.
func TestReportWaitingMessages(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		source string
		agent  string
		passes string
		want   int
	}{
		{"no session for less than five minutes", "session", "rig/seat", "-----", 0},
		{"no session for five minutes", "session", "rig/seat", "------", 1},
		{"named once", "session", "rig/seat", "----------------", 1},
		{"asleep", "session", "rig/seat", "aaaaaa", 1},
		{"one failed create after another", "session", "rig/seat", "c-c-c-", 1},
		{"runs and is busy", "session", "rig/seat", "rrrrrrrrrr", 0},
		{"runs in between", "session", "rig/seat", "aaaaaraaaaa", 0},
		{"stops after it ran", "session", "rig/seat", "rrrrrraaaaaa", 1},
		{"sessions not read", "session", "rig/seat", "??????????", 0},
		{"sessions not read in between", "session", "rig/seat", "--???-", 1},
		{"line that a tool hook gave back", "slack", "rig/seat", "------", 1},
		{"nudge of an order", "order", "rig/seat", "------", 1},
		{"reminder of a mail", "mail", "rig/seat", "----------", 0},
		{"reminder of a wait", "wait", "rig/seat", "----------", 0},
		{"reminder of a sling", "sling", "rig/seat", "----------", 0},
		{"name not configured", "session", "rig/other", "----------", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			cr := &CityRuntime{cityPath: t.TempDir(), stderr: &log}
			until := start.Add(24 * time.Hour)
			if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
				queue.Pending = []nudgequeue.Item{{
					ID: "nudge-1", Agent: tc.agent, SessionID: "gc-1", Source: tc.source, Message: "a private word", CreatedAt: start, ExpiresAt: until,
				}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			states := map[rune]session.State{'r': session.StateActive, 'a': session.StateAsleep, 'c': session.StateCreating}
			for minute, pass := range []rune(tc.passes) {
				// An archived row of the name stays open for good.
				open := []session.Info{{ID: "gc-0", ConfiguredNamedIdentity: tc.agent, State: session.StateArchived}}
				if state, ok := states[pass]; ok {
					open = append(open, session.Info{ID: "gc-1", ConfiguredNamedIdentity: tc.agent, State: state})
				}
				sessions := newSessionBeadSnapshotFromInfos(open)
				if pass == '?' {
					sessions = newSessionBeadSnapshotWithError(errors.New("the store is away"))
				}
				cr.reportWaitingMessages(map[string]bool{"rig/seat": true}, sessions, start.Add(time.Duration(minute)*time.Minute))
			}
			inactive := start.Add(time.Duration(strings.LastIndex(tc.passes, "r")+1) * time.Minute)
			entry := `message nudge-1 for "rig/seat" is queued since 2026-01-02T03:04:05Z, nominal expiry 2026-01-03T03:04:05Z; no active record of a session of that name was seen since ` + inactive.Format(time.RFC3339) + "\n"
			if got := log.String(); strings.Count(got, entry) != tc.want || strings.Count(got, "\n") != tc.want || strings.Contains(got, "private") {
				t.Errorf("the city's log names the message %d times, want %d:\n%s", strings.Count(got, entry), tc.want, got)
			}
		})
	}
}

// TestReportWaitingMessagesForgetsOneThatLeftTheQueue keeps the controller's memory to
// the messages that still wait.
func TestReportWaitingMessagesForgetsOneThatLeftTheQueue(t *testing.T) {
	cr := &CityRuntime{cityPath: t.TempDir(), stderr: &strings.Builder{}}
	for _, waiting := range [][]nudgequeue.Item{{{ID: "nudge-1", Agent: "seat", Source: "session"}}, nil} {
		if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
			queue.Pending = waiting
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cr.reportWaitingMessages(map[string]bool{"seat": true}, newSessionBeadSnapshotFromInfos(nil), time.Now())
		if len(cr.messageWaits) != len(waiting) {
			t.Errorf("the controller remembers %d messages, want the %d in the queue", len(cr.messageWaits), len(waiting))
		}
	}
}

// queueMessages makes items the messages that wait in a city's queue, beside dead
// letters of old bytes.
func queueMessages(t *testing.T, cityPath string, old int, items ...nudgequeue.Item) {
	t.Helper()
	if err := nudgequeue.WithState(cityPath, func(queue *nudgequeue.State) error {
		queue.Pending, queue.Dead = items, nil
		if old > 0 {
			queue.Dead = []nudgequeue.Item{{ID: "nudge-old", Agent: "runner", Source: "session", Message: strings.Repeat("x", old), CreatedAt: time.Now(), DeadAt: time.Now()}}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func messageQueuedAt(id, agent string, at time.Time) nudgequeue.Item {
	return nudgequeue.Item{ID: id, Agent: agent, Source: "session", Message: "a private word", CreatedAt: at, ExpiresAt: at.Add(24 * time.Hour)}
}

// lookEveryMinute runs one look a minute from start on, each with the session rig/seat
// in the next of states.
func lookEveryMinute(cr *CityRuntime, start time.Time, states ...session.State) {
	for minute, state := range states {
		sessions := newSessionBeadSnapshotFromInfos([]session.Info{{ID: "gc-1", ConfiguredNamedIdentity: "rig/seat", State: state}})
		cr.reportWaitingMessages(map[string]bool{"rig/seat": true}, sessions, start.Add(time.Duration(minute)*time.Minute))
	}
}

// TestLooksForWaitingMessagesHaveABound runs ten whole ticks and counts the ones that
// read the queue for the messages that wait: every tick finds another message there, and
// the controller remembers what it read.
func TestLooksForWaitingMessagesHaveABound(t *testing.T) {
	for _, tc := range []struct {
		name  string
		every time.Duration // from one tick to the next
		old   int           // bytes of dead letters in the queue
		want  int
	}{
		{"half a minute between ticks", 30 * time.Second, 0, 5},
		{"a second between ticks", time.Second, 0, 1},
		{"a queue of 2.5 MiB", time.Minute, 5 << 19, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			synctest.Test(t, func(t *testing.T) {
				c, reads := newSeatCity(t, "on_demand", ""), 0
				for tick := range 10 {
					id := fmt.Sprintf("nudge-%d", tick)
					queueMessages(t, c.cityPath, tc.old, messageQueuedAt(id, "runner", time.Now()))
					c.pass()
					if _, read := c.cr.messageWaits[id]; read {
						reads++
					}
					<-time.After(tc.every)
				}
				if reads != tc.want {
					t.Errorf("%d of ten ticks read the queue for waiting messages, want %d", reads, tc.want)
				}
			})
		})
	}
}

// TestLooksOpenTheQueueFileWithinTheBound counts how often ten ticks half a minute apart
// open the queue's file. The file is a named pipe: it lets a reader in only together with
// the writer that counts.
func TestLooksOpenTheQueueFileWithinTheBound(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		configured map[string]bool
		want       int32
	}{
		{"no named session", nil, 0},
		{"one named session", map[string]bool{"rig/seat": true}, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := &CityRuntime{cityPath: t.TempDir(), stderr: &strings.Builder{}}
			path := nudgequeue.StatePath(cr.cityPath)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			var opened atomic.Int32
			served := make(chan error)
			serve := func() {
				pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					served <- err
					return
				}
				opened.Add(1)
				_, err = pipe.WriteString("{}")
				served <- errors.Join(err, pipe.Close())
			}
			go serve()
			reads := int32(0)
			for tick := range 10 {
				cr.lookForWaitingMessages(tc.configured, newSessionBeadSnapshotFromInfos(nil), start.Add(time.Duration(tick)*30*time.Second))
				if opened.Load() > reads {
					reads++
					if err := <-served; err != nil {
						t.Fatal(err)
					}
					go serve()
				}
			}
			if reads != tc.want {
				t.Errorf("ten ticks opened the queue's file %d times, want %d", reads, tc.want)
			}
			// The last writer still waits for a reader.
			reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-served, reader.Close()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestWaitingMessageIsNamedAtMostOneLookLate queues a message right after a look, the
// longest way to the look that names it.
func TestWaitingMessageIsNamedAtMostOneLookLate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		old   int           // bytes of dead letters in the queue
		look  time.Duration // from one look to the next
		stops bool          // the session is active at the look and stops right after it
	}{
		{"short queue", 0, time.Minute, false},
		{"a queue of 2.5 MiB", 5 << 19, 3 * time.Minute, false},
		{"a queue of 2.5 MiB, the session stops after the look", 5 << 19, 3 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			synctest.Test(t, func(t *testing.T) {
				c := newSeatCity(t, "on_demand", "")
				if tc.stops {
					c.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
					c.pass()
				}
				queueMessages(t, c.cityPath, tc.old)
				<-time.After(tc.look)
				c.pass()
				<-time.After(time.Second)
				if tc.stops {
					c.sleep(t)
				}
				item := messageQueuedAt("nudge-1", "runner", time.Now())
				queueMessages(t, c.cityPath, tc.old, item)
				<-time.After(30*time.Second - time.Second)
				for c.logged(item) == 0 && time.Since(item.CreatedAt) <= time.Hour {
					c.pass()
					<-time.After(30 * time.Second)
				}
				waited := time.Since(item.CreatedAt) - 30*time.Second
				if waited < messageWaitReportedAfter || waited > messageWaitReportedAfter+tc.look {
					t.Errorf("the message was named after %s, want between %s and one look of %s later", waited, messageWaitReportedAfter, tc.look)
				}
			})
		})
	}
}

// TestWaitingMessageLinePromisesNoDelivery looks at a message whose session starts
// before the expiry and is busy until then, and at one that expired before anybody
// looked: neither was delivered.
func TestWaitingMessageLinePromisesNoDelivery(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		expires time.Time
		want    string
	}{
		{"starts before the expiry and is busy until then", start.Add(10 * time.Minute), "nominal expiry 2026-01-02T03:14:05Z"},
		{"expired before the first look", start.Add(-time.Minute), "past its nominal expiry 2026-01-02T03:03:05Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			cr := &CityRuntime{cityPath: t.TempDir(), cityName: "alpha", logPrefix: "gc supervisor", stderr: &log}
			item := messageQueuedAt("nudge-1", "rig/seat", start.Add(-time.Hour))
			item.ExpiresAt = tc.expires
			queueMessages(t, cr.cityPath, 0, item)
			asleep := slices.Repeat([]session.State{session.StateAsleep}, 6)
			lookEveryMinute(cr, start, append(asleep, slices.Repeat([]session.State{session.StateActive}, 6)...)...)
			want := `gc supervisor: city 'alpha': message nudge-1 for "rig/seat" is queued since 2026-01-02T02:04:05Z, ` + tc.want + "; no active record of a session of that name was seen since 2026-01-02T03:04:05Z\n"
			if got := log.String(); got != want {
				t.Errorf("the city's log = %q, want %q", got, want)
			}
		})
	}
}

// TestWaitingMessageLineNamesNoCause queues a message on purpose for a sleeping session,
// as `gc session nudge --delivery=queue` does: nobody asks for a start and none is tried.
func TestWaitingMessageLineNamesNoCause(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	synctest.Test(t, func(t *testing.T) {
		c := newSeatCity(t, "on_demand", "")
		c.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
		for range 2 {
			c.pass() // the second one finds the session active
			<-time.After(time.Second)
		}
		c.sleep(t)
		info, starts := c.seat(t), c.sp.CountCalls("Start", "runner")
		inactive := time.Now().Add(seatPassEvery) // the next pass

		target := nudgeTarget{
			cityPath: c.cityPath, cfg: c.cfg, agent: config.Agent{Name: "runner"}, sessionID: info.ID, sessionName: info.SessionName, alias: info.Alias,
			continuationEpoch: info.ContinuationEpoch, resolved: &config.ResolvedProvider{Name: "codex"},
		}
		var stdout, stderr strings.Builder
		if code := deliverSessionNudgeWithWorker(target, c.store, c.sp, "a private word", nudgeDeliveryQueue, false, &stdout, &stderr); code != 0 {
			t.Fatalf("gc session nudge = %d: %s", code, stderr.String())
		}
		queue, err := nudgequeue.LoadState(c.cityPath)
		if err != nil || len(queue.Pending) != 1 {
			t.Fatalf("the queue holds %+v, %v, want the one message", queue.Pending, err)
		}
		c.passes()
		if got := c.sp.CountCalls("Start", "runner"); got != starts {
			t.Fatalf("%d starts were tried, want none", got-starts)
		}
		item := queue.Pending[0]
		want := fmt.Sprintf("gc start: city 'wake-city': message %s for \"runner\" is queued since %s, nominal expiry %s; no active record of a session of that name was seen since %s\n",
			item.ID, item.CreatedAt.Format(time.RFC3339), item.ExpiresAt.Format(time.RFC3339), inactive.UTC().Format(time.RFC3339))
		if got := c.log.String(); strings.Count(got, want) != 1 || strings.Count(got, item.ID) != 1 {
			t.Errorf("the city's log does not hold one time %q:\n%s", want, got)
		}
	})
}

// TestWaitingMessageLinesNameTheirCity runs two cities that configure a session of the
// same name and share the supervisor's log.
func TestWaitingMessageLinesNameTheirCity(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var log strings.Builder
	for _, city := range []string{"alpha", "beta"} {
		cr := &CityRuntime{cityPath: t.TempDir(), cityName: city, logPrefix: "gc supervisor", stderr: &log}
		queueMessages(t, cr.cityPath, 0, messageQueuedAt("nudge-1", "rig/seat", start))
		lookEveryMinute(cr, start, slices.Repeat([]session.State{session.StateAsleep}, 6)...)
		if err := os.WriteFile(nudgequeue.StatePath(cr.cityPath), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		lookEveryMinute(cr, start.Add(6*time.Minute), session.StateAsleep)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("the log has %d lines, want two of each city:\n%s", len(lines), log.String())
	}
	for i, line := range lines {
		city, kind := []string{"alpha", "beta"}[i/2], []string{"message nudge-1 ", "looking for waiting messages: "}[i%2]
		if want := fmt.Sprintf("gc supervisor: city '%s': %s", city, kind); !strings.HasPrefix(line, want) {
			t.Errorf("line %d = %q, want it to start with %q", i, line, want)
		}
	}
}

// awayLog is a city's log whose destination can go away. It counts the lines about a
// message that were tried in the meantime.
type awayLog struct {
	*lockedBuffer
	away  bool
	tries int
}

func (l *awayLog) Write(p []byte) (int, error) {
	if !l.away {
		return l.lockedBuffer.Write(p)
	}
	if strings.Contains(string(p), "message nudge-1 ") {
		l.tries++
	}
	return 0, errors.New("no space left on device")
}

// TestWaitingMessageIsNamedOnceItsLineIsWritten lets the log's destination fail when the
// message is first named and for four minutes more, with a tick every ten seconds.
func TestWaitingMessageIsNamedOnceItsLineIsWritten(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	synctest.Test(t, func(t *testing.T) {
		c := newSeatCity(t, "on_demand", "")
		log := &awayLog{lockedBuffer: c.log, away: true}
		c.cr.stderr = log
		item := messageQueuedAt("nudge-1", "runner", time.Now())
		queueMessages(t, c.cityPath, 0, item)
		ticks := func(n int, every time.Duration) {
			for range n {
				c.pass()
				<-time.After(every)
			}
		}
		ticks(5, time.Minute)
		ticks(24, 10*time.Second)
		if log.tries < 2 || log.tries > 4 {
			t.Errorf("the line was tried %d times in four minutes and 24 ticks without a log, want one try a minute at most, and more than one", log.tries)
		}
		log.away = false
		ticks(12, 10*time.Second)
		if got := c.logged(item); got != 1 {
			t.Errorf("the city's log names the message %d times after it came back, want once", got)
		}
	})
}

// TestWaitingMessageIsNamedAgainAfterItsSessionRan has the session run for one tick, half
// a minute after a look and half a minute before the next, and leave the message in the
// queue.
func TestWaitingMessageIsNamedAgainAfterItsSessionRan(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var log strings.Builder
	cr := &CityRuntime{cityPath: t.TempDir(), stderr: &log}
	queueMessages(t, cr.cityPath, 0, messageQueuedAt("nudge-1", "rig/seat", start))
	for tick := range 40 {
		info := session.Info{ID: "gc-1", ConfiguredNamedIdentity: "rig/seat", State: session.StateAsleep}
		if tick == 13 {
			info.State = session.StateActive
		}
		cr.lookForWaitingMessages(map[string]bool{"rig/seat": true}, newSessionBeadSnapshotFromInfos([]session.Info{info}), start.Add(time.Duration(tick)*30*time.Second))
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "seen since 2026-01-02T03:04:05Z") || !strings.HasSuffix(lines[1], "seen since 2026-01-02T03:11:05Z") {
		t.Errorf("the city's log = %q, want one line for each time without an active session", lines)
	}
}

// TestWaitingMessageThatAClaimGaveBackIsNamedOnce has a claim that fails take a named
// message off the waiting ones for one look.
func TestWaitingMessageThatAClaimGaveBackIsNamedOnce(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var log strings.Builder
	cr := &CityRuntime{cityPath: t.TempDir(), stderr: &log}
	item := messageQueuedAt("nudge-1", "rig/seat", start)
	asleep := slices.Repeat([]session.State{session.StateAsleep}, 6)
	queueMessages(t, cr.cityPath, 0, item)
	lookEveryMinute(cr, start, asleep...)
	if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
		queue.Pending, queue.InFlight = nil, queue.Pending
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lookEveryMinute(cr, start.Add(6*time.Minute), session.StateAsleep)
	if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
		queue.Pending, queue.InFlight = queue.InFlight, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lookEveryMinute(cr, start.Add(7*time.Minute), asleep...)
	if got := strings.Count(log.String(), "message nudge-1 "); got != 1 {
		t.Errorf("the city's log names the message %d times, want once:\n%s", got, log.String())
	}
}

// TestQueueErrorIsLoggedOnceItsLineIsWritten breaks the queue while the log's
// destination is away.
func TestQueueErrorIsLoggedOnceItsLineIsWritten(t *testing.T) {
	log := &awayLog{lockedBuffer: &lockedBuffer{}, away: true}
	cr := &CityRuntime{cityPath: t.TempDir(), stderr: log}
	queueMessages(t, cr.cityPath, 0)
	if err := os.WriteFile(nudgequeue.StatePath(cr.cityPath), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookEveryMinute(cr, time.Now(), session.StateAsleep)
	log.away = false
	lookEveryMinute(cr, time.Now(), session.StateAsleep, session.StateAsleep)
	if got := strings.Count(log.String(), "looking for waiting messages"); got != 1 {
		t.Errorf("the city's log has %d lines about the queue after it came back, want 1", got)
	}
}

// TestUnreadableQueueIsLoggedOnce breaks the queue, mends it for one look and breaks it
// again.
func TestUnreadableQueueIsLoggedOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named bool
		want  int // lines each time that the queue breaks
	}{
		{"no named session", false, 0},
		{"one named session", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			synctest.Test(t, func(t *testing.T) {
				c := newSeatCity(t, "on_demand", "")
				if !tc.named {
					c.cfg.NamedSessions = nil
				}
				for broken := 1; broken <= 2; broken++ {
					queueMessages(t, c.cityPath, 0)
					c.pass()
					if err := os.WriteFile(nudgequeue.StatePath(c.cityPath), []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
					for range 10 {
						<-time.After(30 * time.Second)
						c.pass()
					}
					if got := strings.Count(c.log.String(), "looking for waiting messages"); got != broken*tc.want {
						t.Errorf("break %d: ten ticks later the city's log has %d lines about the queue, want %d", broken, got, broken*tc.want)
					}
					if err := os.WriteFile(nudgequeue.StatePath(c.cityPath), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					<-time.After(time.Minute)
				}
			})
		})
	}
}
