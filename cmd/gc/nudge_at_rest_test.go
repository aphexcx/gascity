package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// movingScreen is a session whose screen changes every second, so its last
// activity never grows old. look is one look at its input line.
type movingScreen struct {
	*runtime.Fake
	look  func() (runtime.InputState, error)
	quiet bool // the screen has not changed for a minute
}

func (p *movingScreen) InputState(string) (runtime.InputState, error) { return p.look() }

func atRest() (runtime.InputState, error) { return runtime.InputAtRest, nil }

func (p *movingScreen) GetLastActivity(string) (time.Time, error) {
	if p.quiet {
		return time.Now().Add(-time.Minute), nil
	}
	return time.Now(), nil
}

// pollMovingScreen starts such a session in a new city and returns one poll of
// its queue, as the poller and the supervisor's dispatcher make it.
func pollMovingScreen(t *testing.T, look func() (runtime.InputState, error)) (sp *movingScreen, target nudgeTarget, poll func() (bool, error)) {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	dir := t.TempDir()
	sp = &movingScreen{Fake: runtime.NewFake(), look: look}
	if err := sp.Start(t.Context(), "worker-session", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	target = nudgeTarget{
		cityPath: dir, agent: config.Agent{Name: "worker"}, sessionName: "worker-session", sessionID: "gc-1",
		resolved: &config.ResolvedProvider{Name: "claude"},
	}
	store := openNudgeBeadStore(dir)
	return sp, target, func() (bool, error) {
		now := time.Now()
		return tryDeliverQueuedNudgesByPoller(target, store, nil, sp, defaultNudgePollQuiescence, worker.LiveObservation{Running: true, LastActivity: &now})
	}
}

func queueForMovingScreen(t *testing.T, target nudgeTarget, messages ...string) {
	t.Helper()
	for i, message := range messages {
		at := time.Now().Add(time.Duration(i) * time.Millisecond)
		if err := enqueueQueuedNudge(target.cityPath, newQueuedNudgeWithOptions("worker", message, "session", at, queuedNudgeOptions{SessionID: target.sessionID})); err != nil {
			t.Fatal(err)
		}
	}
}

func nudgeTexts(sp *movingScreen) string {
	var texts []string
	for _, call := range sp.Calls {
		if call.Method == "Nudge" {
			texts = append(texts, call.Message)
		}
	}
	return strings.Join(texts, "\n")
}

// The case of gf-ha4ov. The first try meets a prompt's hooks and is refused.
// Then the session falls idle while a background agent's row goes on counting,
// so its last activity is never older than a second. The refused nudge and the
// two behind it arrive within a minute, and until then the queue says why not.
func TestPollerReachesSessionAtRestBehindAMovingScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp, target, poll := pollMovingScreen(t, atRest)
		queueForMovingScreen(t, target, "the first")
		pollFor := func(limit time.Duration, until func() bool) time.Duration {
			start := time.Now()
			for time.Since(start) < limit && !until() {
				if _, err := poll(); err != nil && !errors.Is(err, tmux.ErrNudgeDraftDeferred) && !errors.Is(err, errNudgeSessionAtWork) {
					t.Fatalf("poll after %s: %v", time.Since(start), err)
				}
				<-time.After(defaultNudgePollInterval)
			}
			return time.Since(start)
		}

		sp.NudgeErrors = map[string]error{target.sessionName: fmt.Errorf("%w: target %q", tmux.ErrNudgePromptHookPhase, "%0")}
		queueForMovingScreen(t, target, "the second", "the third")
		pollFor(40*time.Second, func() bool { return false })
		pending, _, dead, err := listQueuedNudgesForTarget(target.cityPath, target, time.Now())
		if err != nil || len(pending) != 3 || len(dead) != 0 {
			t.Fatalf("while the hooks run: %d pending, %d dead, %v, want all three waiting", len(pending), len(dead), err)
		}

		// The provider keeps a call that it refuses too, so only the calls from
		// here on, where it refuses none, are deliveries.
		sp.NudgeErrors, sp.Calls = nil, nil
		took := pollFor(10*time.Minute, func() bool {
			pending, inFlight, dead, err := listQueuedNudgesForTarget(target.cityPath, target, time.Now())
			if err != nil || len(dead) != 0 {
				t.Fatalf("the queue: %d dead, %v", len(dead), err)
			}
			return len(pending)+len(inFlight) == 0
		})
		if took > time.Minute {
			t.Fatalf("the queue of the idle session was empty after %s, want within a minute", took)
		}
		for _, want := range []string{"the first", "the second", "the third"} {
			if n := strings.Count(nudgeTexts(sp), want); n != 1 {
				t.Errorf("%q was delivered %d times, want once", want, n)
			}
		}
	})
}

// A look at the input line counts as rest only when the line stays at rest for
// the whole quiescence, and a session at work is never typed into.
func TestPollerWaitsUntilTheInputLineHasRested(t *testing.T) {
	for name, tc := range map[string]struct {
		looks string // one look per poll: r at rest, p with a paste of gc's own in it, w at work, e unreadable
		want  int    // the poll that delivers, 0 for none
	}{
		"at rest":                       {looks: "rrrr", want: 3},
		"at rest over an earlier paste": {looks: "pppp", want: 3},
		"a tool gap that looks like it": {looks: "wrwrrwwrw"},
		"rest starts again after work":  {looks: "rrwrrr", want: 6},
		"an unreadable pane":            {looks: "reerrr", want: 6},
		"at work":                       {looks: strings.Repeat("w", 200)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				look := byte('w')
				_, target, poll := pollMovingScreen(t, func() (runtime.InputState, error) {
					switch look {
					case 'e':
						return runtime.InputAtRest, errors.New("the server is busy")
					case 'r':
						return runtime.InputAtRest, nil
					case 'p':
						return runtime.InputHoldsOwnPaste, nil
					}
					return runtime.InputTurnRuns, nil
				})
				queueForMovingScreen(t, target, "a message")
				got := 0
				for i := range len(tc.looks) {
					look = tc.looks[i]
					delivered, err := poll()
					var refusal nudgequeue.Refusal
					if err != nil && !errors.As(err, &refusal) {
						t.Fatal(err)
					}
					if delivered {
						got = i + 1
						break
					}
					<-time.After(defaultNudgePollInterval)
				}
				if got != tc.want {
					t.Fatalf("delivered at poll %d, want %d", got, tc.want)
				}
			})
		})
	}
}

// Looks count as one row only while every pass takes one. A delivery by last
// activity ends the row, and so does a pass with nothing due: the first look
// after it may meet the moment between two tool calls.
func TestARowOfLooksEndsWithoutALook(t *testing.T) {
	settle := func(t *testing.T, target nudgeTarget, end func(ids []string) error) {
		t.Helper()
		pending, _, _, err := listQueuedNudgesForTarget(target.cityPath, target, time.Now())
		if err := errors.Join(err, end(queuedNudgeIDs(pending))); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := func(t *testing.T, target nudgeTarget, sp *movingScreen) {
		t.Helper()
		cfg := &config.City{Daemon: config.DaemonConfig{NudgeDispatcher: "supervisor"}}
		if _, err := dispatchAllQueuedNudges(target.cityPath, cfg, nil, nil, sp, newSessionBeadSnapshot(nil), nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, between := range map[string]func(t *testing.T, target nudgeTarget, sp *movingScreen){
		"a delivery by last activity": func(t *testing.T, target nudgeTarget, sp *movingScreen) {
			quiet := time.Now().Add(-time.Minute)
			if delivered, err := tryDeliverQueuedNudgesByPoller(target, nil, nil, sp, defaultNudgePollQuiescence, worker.LiveObservation{Running: true, LastActivity: &quiet}); !delivered || err != nil {
				t.Fatalf("delivered = %t, %v, want the quiet session reached", delivered, err)
			}
		},
		"a dispatcher's pass over an empty queue": func(t *testing.T, target nudgeTarget, sp *movingScreen) {
			settle(t, target, func(ids []string) error { return ackQueuedNudges(target.cityPath, ids) })
			dispatch(t, target, sp)
		},
		"a dispatcher's pass with nothing due yet": func(t *testing.T, target nudgeTarget, sp *movingScreen) {
			settle(t, target, func(ids []string) error {
				return recordQueuedNudgeFailure(target.cityPath, ids, tmux.ErrNudgePromptHookPhase, time.Now())
			})
			dispatch(t, target, sp)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sp, target, poll := pollMovingScreen(t, atRest)
				queueForMovingScreen(t, target, "a message")
				if delivered, err := poll(); delivered || !errors.Is(err, errNudgeSessionAtWork) {
					t.Fatalf("the first look: delivered = %t, %v", delivered, err)
				}
				between(t, target, sp)
				<-time.After(10 * time.Minute)
				queueForMovingScreen(t, target, "a later message")
				if delivered, err := poll(); delivered || !errors.Is(err, errNudgeSessionAtWork) {
					t.Fatalf("one look after ten minutes: delivered = %t, %v, want a new row of looks", delivered, err)
				}
			})
		})
	}
}

// unreadableRows is a store whose rows cannot be read.
type unreadableRows struct{ beads.Store }

func (unreadableRows) Get(string) (beads.Bead, error) {
	return beads.Bead{}, errors.New("the store is busy")
}

// A try that gc itself could not finish is on record too, else a queue whose
// every pass fails that way looks like one that nobody has come for.
func TestPollerRecordsATryItCouldNotFinish(t *testing.T) {
	sp, target, _ := pollMovingScreen(t, nil)
	item := newQueuedNudgeWithOptions("worker", "the wait is over", "wait", time.Now(), queuedNudgeOptions{SessionID: target.sessionID, Reference: &nudgeReference{Kind: "bead", ID: "gc-9"}})
	if err := enqueueQueuedNudge(target.cityPath, item); err != nil {
		t.Fatal(err)
	}
	store := unreadableRows{openNudgeBeadStore(target.cityPath).Store}
	quiet := time.Now().Add(-time.Minute)
	if delivered, err := tryDeliverQueuedNudgesByPoller(target, store, store, sp, defaultNudgePollQuiescence, worker.LiveObservation{Running: true, LastActivity: &quiet}); delivered || err == nil || !strings.Contains(err.Error(), "the store is busy") {
		t.Fatalf("delivered = %t, %v, want the store's error", delivered, err)
	}
	pending, _, _, err := listQueuedNudgesForTarget(target.cityPath, target, time.Now())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %d, %v, want 1", len(pending), err)
	}
	if got := pending[0]; got.RefusedTries != 1 || got.LastRefusal != nudgequeue.RefusedUnfinished || got.Attempts != 0 {
		t.Fatalf("refused %d times for %q, %d attempts, want once for %q and none", got.RefusedTries, got.LastRefusal, got.Attempts, nudgequeue.RefusedUnfinished)
	}
}

// gc nudge status tells three waiting queues apart: one that nobody has come
// for, one whose session is at work, and one that is tried and refused. The
// refusals, however many, do not bring the dead letter nearer.
func TestNudgeStatusSaysWhetherAnybodyTried(t *testing.T) {
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	dir := t.TempDir()
	writeNamedSessionCityTOML(t, dir)
	t.Setenv("GC_CITY", dir)
	store, err := openCityStoreAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.Create(beads.Bead{
		Title: "Session: worker", Type: session.BeadType, Status: "open", Labels: []string{session.LabelSession},
		Metadata: map[string]string{"session_name": "worker-session", "agent_name": "worker", "template": "worker", "state": string(session.StateActive)},
	})
	if err != nil {
		t.Fatal(err)
	}
	target := nudgeTarget{cityPath: dir, agent: config.Agent{Name: "worker"}, sessionID: created.ID, sessionName: "worker-session"}
	now := time.Now()
	item := newQueuedNudgeWithOptions("worker", "a message", "session", now.Add(-time.Hour), queuedNudgeOptions{SessionID: created.ID})
	if err := enqueueQueuedNudge(dir, item); err != nil {
		t.Fatal(err)
	}
	status := func() (queuedNudge, string) {
		t.Helper()
		var jsonOut, text, diag bytes.Buffer
		if cmdNudgeStatus([]string{created.ID}, true, &jsonOut, &diag) != 0 || cmdNudgeStatus([]string{created.ID}, false, &text, &diag) != 0 {
			t.Fatalf("gc nudge status: %s", diag.String())
		}
		var result nudgeStatusJSON
		if err := json.Unmarshal(jsonOut.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Pending) != 1 {
			t.Fatalf("pending = %d, dead = %d, want the one nudge pending", len(result.Pending), len(result.Dead))
		}
		for line := range strings.Lines(text.String()) {
			if strings.HasPrefix(line, "pending ") {
				return result.Pending[0], strings.TrimSpace(line)
			}
		}
		t.Fatalf("no pending line in %q", text.String())
		return queuedNudge{}, ""
	}

	got, line := status()
	if got.RefusedTries != 0 || !got.LastRefusedAt.IsZero() || !strings.Contains(line, "  attempts=0  refused=0  a message") {
		t.Errorf("a queue nobody came for: %+v, %q", got, line)
	}

	atWork := fmt.Errorf("%w: %w", errNudgeSessionAtWork, nudgequeue.RefusedTurn)
	if err := recordNudgeDispatchSkips(dir, map[string]int64{"not-delivered": 1}, undeliveredNudges{target: target, cause: atWork}); err != nil {
		t.Fatal(err)
	}
	got, line = status()
	if got.RefusedTries != 0 || got.LastRefusedAt.Before(now.Add(-time.Second)) || got.LastRefusal != nudgequeue.RefusedTurn || !strings.Contains(line, "refused=0  last=") || !strings.Contains(line, `reason="a turn runs"`) {
		t.Errorf("a queue whose session is at work: %+v, %q", got, line)
	}

	const refusals = 3 * defaultQueuedNudgeMaxAttempts
	cause := fmt.Errorf("%w: target %q", tmux.ErrNudgePromptHookPhase, "%0")
	last := now
	for i := range refusals {
		last = now.Add(time.Duration(i) * defaultQueuedNudgeRetryDelay)
		if err := recordQueuedNudgeFailure(dir, []string{item.ID}, cause, last); err != nil {
			t.Fatal(err)
		}
	}
	got, line = status()
	if got.RefusedTries != refusals || !got.LastRefusedAt.Equal(last) || got.LastRefusal != nudgequeue.RefusedPromptHooks {
		t.Errorf("a refused queue: %d tries, last at %s for %q, want %d, %s, %q", got.RefusedTries, got.LastRefusedAt, got.LastRefusal, refusals, last, nudgequeue.RefusedPromptHooks)
	}
	if got.Attempts != 0 || !got.DeadAt.IsZero() || !got.FirstAttemptAt.Equal(now) {
		t.Errorf("after %d refusals: %d attempts, dead at %s, first try at %s, want none, never, %s", refusals, got.Attempts, got.DeadAt, got.FirstAttemptAt, now)
	}
	if want := fmt.Sprintf("refused=%d  last=%s", refusals, last.UTC().Format(time.RFC3339)); !strings.Contains(line, want) || !strings.Contains(line, `reason="a prompt's hooks run"`) {
		t.Errorf("text status %q, want %q and the reason", line, want)
	}
}

// The other roads by which a claimed nudge goes back unsent are on the record
// too: a permission prompt, a session that went away, and a runtime that gives
// no reason.
//
// The refusal at a permission prompt quotes the command that Claude Code asks
// about, and every user of the machine can read the queue file. So the poller and
// the dispatcher keep one fixed word for each kind of refusal, and neither the
// record nor the trace has anything that stood on the screen.
func TestARefusalOnRecordIsAFixedWord(t *testing.T) {
	const marker = "marker-4711"
	for name, tc := range map[string]struct {
		cause error
		want  nudgequeue.Refusal
	}{
		"a permission prompt": {
			cause: fmt.Errorf("%w: session %q is waiting on a permission prompt (Bash: deploy --token %s, request tmux-1); answer it with respond (approve or deny) before sending text", runtime.ErrPendingInteraction, "worker-session", marker),
			want:  "a permission prompt waits for an answer",
		},
		"a dialog":       {cause: fmt.Errorf("%w: %w: %s", runtime.ErrPendingInteraction, runtime.ErrDialogUnanswered, marker), want: "a dialog waits for an answer"},
		"a session gone": {cause: fmt.Errorf("%w: %s", runtime.ErrSessionNotFound, marker), want: "the session is gone"},
	} {
		check := func(t *testing.T, sp *movingScreen, target nudgeTarget, trace string) {
			t.Helper()
			if !strings.Contains(nudgeTexts(sp), "a message") {
				t.Fatal("no delivery was tried")
			}
			pending, _, _, err := listQueuedNudgesForTarget(target.cityPath, target, time.Now())
			if err != nil || len(pending) != 1 {
				t.Fatalf("pending = %d, %v, want 1", len(pending), err)
			}
			if got := pending[0]; got.RefusedTries != 1 || got.LastRefusedAt.IsZero() || got.LastRefusal != tc.want || got.Attempts != 0 {
				t.Errorf("refused %d times, last %s for %q, %d attempts, want once for %q and none", got.RefusedTries, got.LastRefusedAt, got.LastRefusal, got.Attempts, tc.want)
			}
			file, err := os.ReadFile(nudgequeue.StatePath(target.cityPath))
			if err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"the queue file": string(file), "the status line": formatNudgeTries(pending[0]), "the trace": trace} {
				if strings.Contains(text, marker) {
					t.Errorf("%s has what stood on the screen: %s", where, text)
				}
			}
		}
		t.Run(name+", the poller", func(t *testing.T) {
			sp, target, _ := pollMovingScreen(t, nil)
			queueForMovingScreen(t, target, "a message")
			sp.NudgeErrors = map[string]error{target.sessionName: tc.cause}
			quiet := time.Now().Add(-time.Minute)
			if delivered, err := tryDeliverQueuedNudgesByPoller(target, nil, nil, sp, defaultNudgePollQuiescence, worker.LiveObservation{Running: true, LastActivity: &quiet}); delivered || err != nil {
				t.Fatalf("delivered = %t, %v, want the claim released", delivered, err)
			}
			check(t, sp, target, "")
		})
		t.Run(name+", the dispatcher", func(t *testing.T) {
			sp, target, dispatch := dispatchMovingScreen(t, nil)
			queueForMovingScreen(t, target, "a message")
			sp.NudgeErrors = map[string]error{target.sessionName: tc.cause}
			sp.quiet = true
			trace, err := dispatch()
			if err != nil {
				t.Fatalf("the dispatcher reports %v, want the claim released", err)
			}
			if !strings.Contains(trace, "not-delivered") {
				t.Errorf("the trace %q does not name the pass", trace)
			}
			check(t, sp, target, trace)
		})
	}
}

// dispatchMovingScreen starts such a session in a new city whose supervisor
// delivers the queue. dispatch makes one pass and returns its trace.
func dispatchMovingScreen(t *testing.T, look func() (runtime.InputState, error)) (sp *movingScreen, target nudgeTarget, dispatch func() (string, error)) {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_DEBUG", "1") // the trace is written only with it
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte("[workspace]\nname = \"test\"\n\n[beads]\nprovider = \"file\"\n\n[daemon]\nnudge_dispatcher = \"supervisor\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := openNudgeBeadStore(dir)
	created, err := store.Create(beads.Bead{
		Title: "Session: worker", Type: session.BeadType, Status: "open", Labels: []string{session.LabelSession},
		Metadata: map[string]string{"session_name": "worker-session", "agent_name": "worker", "template": "worker", "state": string(session.StateActive), "provider": "claude"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sp = &movingScreen{Fake: runtime.NewFake(), look: look}
	if err := sp.Start(t.Context(), "worker-session", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	sessions, err := loadSessionBeadSnapshot(store)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.City{Agents: []config.Agent{{Name: "worker"}}, Daemon: config.DaemonConfig{NudgeDispatcher: "supervisor"}}
	return sp, nudgeTarget{cityPath: dir, agent: config.Agent{Name: "worker"}, sessionName: "worker-session", sessionID: created.ID}, func() (string, error) {
		t.Helper()
		var trace bytes.Buffer
		delivered, err := dispatchAllQueuedNudges(dir, cfg, store, store, sp, sessions, &trace)
		if delivered != 0 {
			t.Fatalf("%d sessions had a delivery, want none", delivered)
		}
		return trace.String(), err
	}
}

// A session at work is an ordinary state, so neither loop reports it as an
// error, and a look that failed is one. Either way the look is on the record of
// the nudges that wait for that session, by one fixed word for what it found.
func TestDispatcherRecordsALook(t *testing.T) {
	unread := errors.New("the server is busy")
	for want, tc := range map[nudgequeue.Refusal]struct {
		state runtime.InputState
		err   error
	}{
		"a permission prompt waits for an answer": {state: runtime.InputPermissionPrompt},
		"a turn runs":                               {state: runtime.InputTurnRuns},
		"a turn's stop hooks run":                   {state: runtime.InputStopHooksRun},
		"the input line is not free":                {state: runtime.InputHoldsText},
		"no input line is on the screen":            {state: runtime.InputNotShown},
		"the input line has only just come to rest": {state: runtime.InputAtRest},
		"the session is active":                     {err: runtime.ErrInteractionUnsupported},
		"the look at the screen failed":             {err: unread},
	} {
		t.Run(string(want), func(t *testing.T) {
			_, target, dispatch := dispatchMovingScreen(t, func() (runtime.InputState, error) { return tc.state, tc.err })
			for _, sessionID := range []string{target.sessionID, "gc-another"} {
				if err := enqueueQueuedNudge(target.cityPath, newQueuedNudgeWithOptions("worker", "for "+sessionID, "session", time.Now().Add(-time.Minute), queuedNudgeOptions{SessionID: sessionID})); err != nil {
					t.Fatal(err)
				}
			}
			trace, err := dispatch()
			if errors.Is(err, unread) != errors.Is(tc.err, unread) || err != nil && !errors.Is(err, unread) {
				t.Errorf("the dispatcher reports %v", err)
			}
			if !strings.Contains(trace, string(want)) {
				t.Errorf("the trace %q does not say %q", trace, want)
			}
			pending, _, _, err := listQueuedNudges(target.cityPath, "worker", time.Now())
			if err != nil || len(pending) != 2 {
				t.Fatalf("pending = %d, %v, want 2", len(pending), err)
			}
			for _, item := range pending {
				wantItem := want
				if item.SessionID != target.sessionID {
					wantItem = ""
				}
				if item.LastRefusal != wantItem || item.RefusedTries != 0 {
					t.Errorf("the nudge for %s says %q after %d tries, want %q and none", item.SessionID, item.LastRefusal, item.RefusedTries, wantItem)
				}
			}
		})
	}
}
