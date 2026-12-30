package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/worker"
)

var (
	promptBoxPane  = "\n" + strings.Repeat("─", 80) + "\n❯ \n" + strings.Repeat("─", 80) + "\n"
	fullWindowPane = "❯ go on\n  ⎿  Context limit reached · /compact or /clear to continue\n" + promptBoxPane
	idlePane       = "⏺ Done.\n" + promptBoxPane
)

// refusingStore refuses the writes it is told to.
type refusingStore struct {
	beads.Store
	create, setMeta error
}

func (s *refusingStore) Create(b beads.Bead) (beads.Bead, error) {
	if s.create != nil {
		return beads.Bead{}, s.create
	}
	return s.Store.Create(b)
}

func (s *refusingStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if s.setMeta != nil {
		return s.setMeta
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

type fullWindowFixture struct {
	*restartRequestTestEnv
	t       *testing.T
	session beads.Bead
	name    string
	mail    *refusingStore // apart from the sessions, as in a city that relocates a class
	events  *events.Fake
	lane    fullWindowLane
	city    fullWindowCity
	log     bytes.Buffer
}

// newFullWindowFixture is a live session whose window is full. mode is that of a
// named session, or "" for a pool lane that holds a ticket.
func newFullWindowFixture(t *testing.T, mode string, extra map[string]string) *fullWindowFixture {
	t.Helper()
	metadata := map[string]string{"restart_requested": ""}
	if mode != "" {
		metadata[namedSessionModeMetadata] = mode
	}
	for key, value := range extra {
		metadata[key] = value
	}
	env, session, name := newHandoffScenario(t, mode != "", metadata)
	if mode != "" {
		env.cfg.NamedSessions[0].Mode = mode
	}
	if err := env.sp.RemoveMeta(name, "GC_RESTART_REQUESTED"); err != nil {
		t.Fatalf("RemoveMeta: %v", err)
	}
	inProgress := "in_progress"
	for _, work := range env.assignedWork {
		if err := env.store.Update(work.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
			t.Fatalf("claiming %s: %v", work.ID, err)
		}
	}
	env.sp.SetActivity(name, env.clk.Now())
	env.sp.SetPeekOutput(name, fullWindowPane)
	f := &fullWindowFixture{
		restartRequestTestEnv: env, t: t, session: session, name: name,
		mail: &refusingStore{Store: beads.NewMemStore()}, events: events.NewFake(),
	}
	f.city = fullWindowCity{
		path: t.TempDir(), cfg: env.cfg, sp: env.sp, sessions: env.store, mail: f.mail, drains: env.dt, rec: f.events,
	}
	return f
}

// round runs a round and lets the time to the next one pass.
func (f *fullWindowFixture) round() (asked bool) {
	f.t.Helper()
	asked = f.lane.round(context.Background(), f.city, f.clk, func(format string, args ...any) {
		fmt.Fprintf(&f.log, format+"\n", args...)
	})
	f.clk.Advance(fullWindowRoundEvery)
	return asked
}

func (f *fullWindowFixture) row() beads.Bead {
	f.t.Helper()
	row, err := f.store.Get(f.session.ID)
	if err != nil {
		f.t.Fatalf("Get(%s): %v", f.session.ID, err)
	}
	return row
}

func (f *fullWindowFixture) mails() []beads.Bead {
	f.t.Helper()
	return listOpenMessagesBothTiers(f.t, f.mail.Store)
}

// want checks how many mails the session has and whether its restart is asked for.
func (f *fullWindowFixture) want(why string, mails int, restart bool) {
	f.t.Helper()
	if got := len(f.mails()); got != mails {
		f.t.Fatalf("%s: %d mails, want %d; log:\n%s", why, got, mails, f.log.String())
	}
	if got := f.row().Metadata["restart_requested"] == "true"; got != restart {
		f.t.Fatalf("%s: restart requested = %v, want %v; log:\n%s", why, got, restart, f.log.String())
	}
}

func (f *fullWindowFixture) wantLog(lines int, parts ...string) {
	f.t.Helper()
	got := f.log.String()
	if strings.Count(got, "\n") != lines {
		f.t.Fatalf("log = %q, want %d lines", got, lines)
	}
	for _, part := range parts {
		if !strings.Contains(got, part) {
			f.t.Fatalf("log = %q, want %q in it", got, part)
		}
	}
}

// From the full window to the successor, for each kind of session: one mail, and a
// new conversation on the same row, which keeps the claim. A plain kill would
// resume the old conversation with its full window.
func TestFullWindowSessionIsHandedOver(t *testing.T) {
	for name, tc := range map[string]struct {
		mode  string
		extra map[string]string
	}{
		"pool lane with a ticket": {},
		"always named session":    {mode: "always"},
		"pinned named session":    {mode: "always", extra: map[string]string{"pin_awake": "true"}},
		"on-demand named session": {mode: "on_demand"},
		"session with an alias":   {extra: map[string]string{"alias": "boss"}},
		"held lane with a ticket": {extra: map[string]string{"held_until": "2027-01-01T00:00:00Z"}},
		"held named session":      {mode: "always", extra: map[string]string{"held_until": "2027-01-01T00:00:00Z"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, tc.mode, tc.extra)
			if f.round() {
				t.Fatal("asked for a restart at the first look")
			}
			f.want("first look", 0, false)
			if !f.round() {
				t.Fatalf("the second look asked for no restart; log:\n%s", f.log.String())
			}
			f.want("second look", 1, true)
			f.wantLog(1, f.name, "window is full")

			mail := f.mails()[0]
			to := f.session.ID
			if alias := tc.extra["alias"]; alias != "" {
				to = alias
			}
			if mail.Assignee != to || mail.From != controllerMailIdentity || !slices.Contains(mail.Labels, "priority:1") {
				t.Errorf("mail to %q from %q with %q, want a handoff to %q from the controller", mail.Assignee, mail.From, mail.Labels, to)
			}
			if !strings.Contains(mail.Description, "original-key") {
				t.Errorf("mail body %q does not name the old conversation", mail.Description)
			}
			var types []string
			for _, e := range f.events.Events {
				types = append(types, e.Type)
			}
			if !slices.Equal(types, []string{events.MailSent, events.SessionDraining}) {
				t.Errorf("events = %q, want those of a handoff", types)
			}

			if f.round() { // a slow tick has not come to it yet
				t.Error("asked again while the restart was pending")
			}
			f.want("pending", 1, true)

			f.reconcileHandoff(f.row())
			if tc.mode == "on_demand" {
				f.reconcileHandoff(f.row())
			}
			if methods, _ := restartCalls(f.sp, f.name); !slices.Equal(methods, []string{"Stop", "Start"}) {
				t.Fatalf("calls = %v, want a stop and a start; stderr:\n%s", methods, f.stderr.String())
			}
			row := f.row()
			if key := row.Metadata["session_key"]; row.Status == "closed" || key == "" || key == "original-key" {
				t.Fatalf("row is %s with session_key %q, want it open on a new conversation", row.Status, key)
			}
			for _, work := range f.assignedWork {
				if got, err := f.store.Get(work.ID); err != nil || got.Status != "in_progress" || got.Assignee != f.session.ID {
					t.Errorf("claim = %+v (%v), want it still the session's", got, err)
				}
			}

			f.sp.SetPeekOutput(f.name, idlePane)
			f.round()
			f.round()
			f.want("the successor works", 1, false)
		})
	}
}

func TestFullWindowRoundLeavesOtherSessionsAlone(t *testing.T) {
	for name, arrange := range map[string]func(f *fullWindowFixture){
		"idle": func(f *fullWindowFixture) { f.sp.SetPeekOutput(f.name, idlePane) },
		"quiet for days": func(f *fullWindowFixture) {
			f.sp.SetPeekOutput(f.name, idlePane)
			f.clk.Advance(72 * time.Hour)
		},
		"no runtime": func(f *fullWindowFixture) {
			if err := f.sp.Stop(f.name); err != nil {
				f.t.Fatalf("Stop: %v", err)
			}
		},
		"being suspended":   func(f *fullWindowFixture) { f.setMeta("state", "suspended") },
		"put to sleep":      func(f *fullWindowFixture) { f.setMeta("sleep_intent", "user-hold") },
		"in a wait":         func(f *fullWindowFixture) { f.setMeta("wait_hold", "true") },
		"in quarantine":     func(f *fullWindowFixture) { f.setMeta("quarantined_until", "2027-01-01T00:00:00Z") },
		"draining":          func(f *fullWindowFixture) { f.setMeta("state", "draining") },
		"drained by a tick": func(f *fullWindowFixture) { f.dt.set(f.session.ID, &drainState{}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "", nil)
			arrange(f)
			for range 3 {
				f.round()
			}
			f.want(name, 0, false)
			f.wantLog(0)
		})
	}
}

func (f *fullWindowFixture) setMeta(key, value string) {
	f.t.Helper()
	if err := f.store.SetMetadata(f.session.ID, key, value); err != nil {
		f.t.Fatalf("setting %s: %v", key, err)
	}
}

// Two looks at one runtime, so that a window somebody is clearing, or a session that
// was restarted in between, is not taken away.
func TestFullWindowRoundLooksTwice(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.round()
	f.sp.SetPeekOutput(f.name, idlePane)
	f.round()
	f.sp.SetPeekOutput(f.name, fullWindowPane)
	f.round()
	f.want("cleared between two looks", 0, false)

	f.setMeta("instance_token", "another-runtime")
	f.round()
	f.want("started anew between two looks", 0, false)
	f.round()
	f.want("full twice in one runtime", 1, true)
}

// A person who has the session open can compact or clear it.
func TestFullWindowRoundLeavesAnAttachedSessionToThePerson(t *testing.T) {
	f := newFullWindowFixture(t, "on_demand", nil)
	f.sp.SetAttached(f.name, true)
	for range 4 {
		f.round()
	}
	f.want("attached", 0, false)
	f.wantLog(1, f.name, "a person has it open")

	f.sp.SetAttached(f.name, false)
	f.round()
	f.want("detached", 1, true)
}

// A runtime's name can be taken by another session, and a restart ends whatever runs
// under it.
func TestFullWindowRoundLeavesTheRuntimeOfAnother(t *testing.T) {
	for name, tc := range map[string]struct{ key, value string }{
		"another session's": {"GC_SESSION_ID", "gc-other"},
		"another city's":    {"GC_CITY_PATH", "/cities/there"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "", nil)
			if err := f.sp.SetMeta(f.name, tc.key, tc.value); err != nil {
				t.Fatalf("SetMeta: %v", err)
			}
			for range 3 {
				f.round()
			}
			f.want(name, 0, false)
			f.wantLog(1, f.name, tc.value)
		})
	}
}

func TestFullWindowRoundWaitsForBackgroundAgents(t *testing.T) {
	old := liveSubagentsForKill
	t.Cleanup(func() { liveSubagentsForKill = old })
	live := []worker.InFlightSubagent{{AgentID: "a1", Description: "Long audit"}, {AgentID: "a2"}}
	liveSubagentsForKill = func(context.Context, worker.Handle) ([]worker.InFlightSubagent, error) { return live, nil }

	f := newFullWindowFixture(t, "", nil)
	f.round()
	f.round()
	f.want("agents run", 0, false)
	f.wantLog(1, "Long audit", "a2")
	live = nil
	f.round()
	f.want("agents done", 1, true)
	if body := f.mails()[0].Description; strings.Contains(body, "background agent") {
		t.Errorf("mail body %q speaks of agents that were done", body)
	}

	// The transcript never shows the end of an agent that died with an earlier
	// process, so the wait has a limit, and the successor is told.
	live = []worker.InFlightSubagent{{AgentID: "a1", Description: "Long audit"}}
	f = newFullWindowFixture(t, "", nil)
	for range int(fullWindowSubagentWait / fullWindowRoundEvery) {
		f.round()
	}
	f.want("within the limit", 0, false)
	f.round()
	f.want("past the limit", 1, true)
	if body := f.mails()[0].Description; !strings.Contains(body, "Long audit") {
		t.Errorf("mail body %q does not name the agent that ended with the session", body)
	}
}

func TestFullWindowRoundSendsOneMailOverFailures(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	sessions := &refusingStore{Store: f.store, setMeta: errors.New("connection refused")}
	f.city.sessions = sessions
	f.mail.create = errors.New("disk full")
	f.round()
	if f.round() {
		t.Error("a handover without its mail was asked for")
	}
	f.want("no mail, no restart", 0, false)
	f.wantLog(1, "disk full")

	f.mail.create = nil
	if f.round() {
		t.Error("a refused restart was reported as asked for")
	}
	f.want("the restart was refused", 1, false)
	f.wantLog(2, "connection refused")

	sessions.setMeta = nil
	f.round()
	f.want("the restart went through", 1, true)
}

// The round's rows come from a cache. Somebody else's restart that it does not show
// yet gets no second mail.
func TestFullWindowRoundReadsTheRowAgain(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	cache := beads.NewCachingStoreForTest(f.store, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	f.city.sessions = cache
	f.round()
	f.setMeta("restart_requested", "true")
	f.round()
	f.want("restarted by somebody else", 0, true)
}

// A conversation that is full as soon as it starts is not cured by another one.
func TestFullWindowRoundDoesNotHandOverInALoop(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.round()
	f.round()
	f.want("handed over", 1, true)
	f.reconcileHandoff(f.row())
	f.log.Reset()

	passed := fullWindowRoundEvery // since the handover
	for ; passed < fullWindowHandoffEvery; passed += fullWindowRoundEvery {
		f.round()
	}
	f.want("full again within the hour", 1, false)
	f.wantLog(1, f.name, "last handed over")
	f.round()
	f.want("an hour on", 2, true)
}

// The loop runs beside the tick, wakes it once a restart is asked for, and ends with
// the city. A config edit closes the city's stores and opens new ones; the loop goes
// on with those that are open.
func TestStartTickDeltaLanesHandsOverFullWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFullWindowFixture(t, "", nil)
		cr := &CityRuntime{
			cityPath: t.TempDir(), cityName: "window-city", cfg: f.cfg, sp: f.sp, cs: &controllerState{cityBeadStore: beads.NewMemStore()},
			sessionDrains: f.dt, rec: f.events, stdout: io.Discard, stderr: io.Discard, pokeCh: make(chan struct{}, 1),
		}
		cr.startTickDeltaLanes(t.Context(), nil)
		<-time.After(fullWindowRoundEvery + time.Second)
		cr.cs.mu.Lock()
		cr.cs.cityBeadStore = f.store
		cr.cs.mu.Unlock()
		start := time.Now()
		select {
		case <-cr.pokeCh:
		case <-time.After(time.Hour):
			t.Fatal("the tick was not woken")
		}
		if took := time.Since(start); took > 2*fullWindowRoundEvery {
			t.Errorf("handed over after %s, want two rounds", took)
		}
		if got := listOpenMessagesBothTiers(t, f.store); len(got) != 1 || f.row().Metadata["restart_requested"] != "true" {
			t.Errorf("%d mails, row %v; want one mail and a restart", len(got), f.row().Metadata)
		}
		<-cr.tickDeltaLanes.cancelLanes()
	})
}
