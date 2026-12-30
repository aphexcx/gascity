package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

var (
	promptBoxPane  = "\n" + strings.Repeat("─", 80) + "\n❯ \n" + strings.Repeat("─", 80) + "\n"
	fullWindowPane = "❯ go on\n  ⎿  Context limit reached · /compact or /clear to continue\n" + promptBoxPane
	idlePane       = "⏺ Done.\n" + promptBoxPane
)

// refusingStore refuses the writes it is told to.
type refusingStore struct {
	beads.Store
	create error
	during func() // what happens while a write goes on
}

func (s *refusingStore) Create(b beads.Bead) (beads.Bead, error) {
	if s.create != nil {
		return beads.Bead{}, s.create
	}
	if s.during != nil {
		s.during()
	}
	return s.Store.Create(b)
}

// fullWindowRuntime is a runtime whose sessions run in terminals, as tmux's do.
type fullWindowRuntime struct {
	*runtime.Fake
	clk         *clock.Fake
	clients     int // the terminals attached
	made        time.Time
	input       runtime.InputState
	terminalErr error
	inputErr    error
	activityErr error
	metaErr     error
}

// IsAttached answers as tmux and ssh do, which know one terminal only.
func (r *fullWindowRuntime) IsAttached(string) bool { return r.clients == 1 }

func (r *fullWindowRuntime) ObserveTerminal(string) (runtime.TerminalObservation, error) {
	return runtime.TerminalObservation{Attached: r.clients > 0, CreatedAt: r.made}, r.terminalErr
}

func (r *fullWindowRuntime) InputState(string) (runtime.InputState, error) {
	return r.input, r.inputErr
}

func (r *fullWindowRuntime) GetLastActivity(name string) (time.Time, error) {
	if r.activityErr != nil {
		return time.Time{}, r.activityErr
	}
	return r.Fake.GetLastActivity(name)
}

func (r *fullWindowRuntime) GetMeta(name, key string) (string, error) {
	if r.metaErr != nil {
		return "", r.metaErr
	}
	return r.Fake.GetMeta(name, key)
}

// Start starts a new conversation: an empty screen in a new terminal.
func (r *fullWindowRuntime) Start(ctx context.Context, name string, cfg runtime.Config) error {
	if err := r.Fake.Start(ctx, name, cfg); err != nil {
		return err
	}
	r.made = r.clk.Now()
	r.SetPeekOutput(name, idlePane)
	for _, key := range []string{"GC_INSTANCE_TOKEN", "GC_SESSION_ID"} {
		if value := cfg.Env[key]; value != "" {
			if err := r.SetMeta(name, key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

type fullWindowFixture struct {
	*restartRequestTestEnv
	t          *testing.T
	session    beads.Bead
	name       string
	rt         *fullWindowRuntime
	mail       *refusingStore // apart from the sessions, as in a city that relocates a class
	alerts     *mail.Fake
	events     *events.Fake
	transcript string // the file of the first conversation
	lane       fullWindowLane
	city       fullWindowCity
	log        bytes.Buffer
}

// newFullWindowFixture is a live session whose window is full. mode is that of a
// named session, or "" for a pool lane that holds a ticket.
func newFullWindowFixture(t *testing.T, mode string, extra map[string]string) *fullWindowFixture {
	t.Helper()
	metadata := map[string]string{"restart_requested": "", "provider": "claude", "work_dir": t.TempDir()}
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
	env.cfg.Session.ParkAlertTo = "desk"
	env.cfg.Daemon.ObservePaths = []string{t.TempDir()}
	f := &fullWindowFixture{
		restartRequestTestEnv: env, t: t, session: session, name: name,
		rt:   &fullWindowRuntime{Fake: env.sp, clk: env.clk, made: env.clk.Now().Add(-time.Hour), input: runtime.InputAtRest},
		mail: &refusingStore{Store: beads.NewMemStore()}, alerts: mail.NewFake(), events: events.NewFake(),
	}
	env.provider = f.rt
	f.city = fullWindowCity{
		path: t.TempDir(), cfg: env.cfg, sp: f.rt, sessions: env.store, mail: f.mail, alerts: f.alerts, drains: env.dt, rec: f.events,
	}
	for key, value := range map[string]string{"GC_CITY_PATH": f.city.path, "GC_INSTANCE_TOKEN": session.Metadata["instance_token"]} {
		if err := env.sp.SetMeta(name, key, value); err != nil {
			t.Fatalf("SetMeta(%s): %v", key, err)
		}
	}
	env.startOptions = append(env.startOptions, withFullWindowRestarts(func(ctx context.Context, id string) string {
		left, err := f.lane.mayStop(ctx, f.city, id, f.clk)
		if err != nil {
			return err.Error()
		}
		return left
	}))
	env.sp.SetActivity(name, env.clk.Now())
	env.sp.SetPeekOutput(name, fullWindowPane)
	key := metadata["session_key"]
	if _, given := extra["session_key"]; !given {
		key = "original-key"
	}
	f.transcript = f.conversation(metadata["work_dir"], key)
	f.write(`{"type":"user","message":{"content":"go on"}}`)
	f.refused()
	return f
}

// conversation is the file that Claude Code keeps a conversation of that key in.
func (f *fullWindowFixture) conversation(workDir, key string) string {
	return filepath.Join(f.cfg.Daemon.ObservePaths[0], sessionlog.ProjectSlug(workDir), firstNonEmpty(key, "of-no-known-key")+".jsonl")
}

// write appends a record to the transcript, with the time.
func (f *fullWindowFixture) write(record string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.transcript), 0o755); err != nil {
		f.t.Fatal(err)
	}
	file, err := os.OpenFile(f.transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = fmt.Fprintf(file, "%s,\"timestamp\":%q}\n", strings.TrimSuffix(record, "}"), f.clk.Now().Format(time.RFC3339))
	if err := errors.Join(err, file.Close()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fullWindowFixture) refused() {
	f.t.Helper()
	f.write(`{"type":"assistant","isApiErrorMessage":true,"apiError":"prompt_too_long","message":{"content":[{"type":"text","text":"Prompt is too long"}]}}`)
}

// answered is a conversation that goes on, after a /compact for example.
func (f *fullWindowFixture) answered() {
	f.t.Helper()
	f.write(`{"type":"assistant","message":{"content":[{"type":"text","text":"Compacted. Going on."}]}}`)
	f.sp.SetPeekOutput(f.name, idlePane)
}

// startsCommand is a background command that began just now, before the refusal.
func (f *fullWindowFixture) startsCommand() {
	f.t.Helper()
	f.write(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"description":"the whole suite","run_in_background":true}}]}}`)
	f.write(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1"}]},"toolUseResult":{"backgroundTaskId":"b1"}}`)
	f.refused()
}

// startsAgent is the same for a background agent.
func (f *fullWindowFixture) startsAgent() {
	f.t.Helper()
	f.write(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_2","name":"Agent","input":{"description":"Long audit"}}]}}`)
	f.refused()
	f.agentNote(`{"toolUseId":"toolu_2"}`)
}

func (f *fullWindowFixture) agentNote(text string) {
	f.t.Helper()
	dir := filepath.Join(strings.TrimSuffix(f.transcript, ".jsonl"), "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-a1.meta.json"), []byte(text), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// cleared is what a /clear does: the session goes on in a new file, and gc is not told.
func (f *fullWindowFixture) cleared() {
	f.t.Helper()
	f.clk.Advance(time.Minute)
	f.transcript = f.conversation(f.row().Metadata["work_dir"], "after-the-clear")
	f.write(`{"type":"user","message":{"content":"<command-name>/clear</command-name>"}}`)
	f.sp.SetPeekOutput(f.name, idlePane)
}

func (f *fullWindowFixture) ends(task string) {
	f.t.Helper()
	f.clk.Advance(time.Second)
	f.write(`{"type":"queue-operation","operation":"enqueue","content":"<task-notification><task-id>` + task + `</task-id><status>completed</status></task-notification>"}`)
}

// round runs a round of the lane and lets the time to the next one pass.
func (f *fullWindowFixture) round() (asked bool) {
	f.t.Helper()
	asked = f.lane.round(context.Background(), f.city, f.clk, func(format string, args ...any) {
		fmt.Fprintf(&f.log, format+"\n", args...)
	})
	f.clk.Advance(fullWindowRoundEvery)
	return asked
}

// tick runs one reconcile pass. The fixture's desired state is less than what a start
// records, and the next pass would restart a named session for the difference.
func (f *fullWindowFixture) tick() {
	f.t.Helper()
	f.reconcileHandoff(f.row())
	f.setMeta("started_config_hash", "")
}

// looks runs rounds, each with a pass after it.
func (f *fullWindowFixture) looks(rounds int) {
	f.t.Helper()
	for range rounds {
		f.round()
		f.tick()
	}
}

func (f *fullWindowFixture) row() beads.Bead {
	f.t.Helper()
	row, err := f.store.Get(f.session.ID)
	if err != nil {
		f.t.Fatalf("Get(%s): %v", f.session.ID, err)
	}
	return row
}

func (f *fullWindowFixture) setMeta(key, value string) {
	f.t.Helper()
	if err := f.store.SetMetadata(f.session.ID, key, value); err != nil {
		f.t.Fatalf("setting %s: %v", key, err)
	}
}

func (f *fullWindowFixture) mails() []beads.Bead {
	f.t.Helper()
	return listOpenMessagesBothTiers(f.t, f.mail.Store)
}

// want checks how often the session was stopped and how many handoff mails it has.
func (f *fullWindowFixture) want(why string, stops, mails int) {
	f.t.Helper()
	methods, _ := restartCalls(f.sp, f.name)
	got := len(slices.DeleteFunc(methods, func(method string) bool { return method != "Stop" }))
	if sent := len(f.mails()); got != stops || sent != mails {
		f.t.Fatalf("%s: %d stops and %d mails, want %d and %d; log:\n%s%s", why, got, sent, stops, mails, f.log.String(), f.stderr.String())
	}
}

func (f *fullWindowFixture) wantLives(why string) {
	f.t.Helper()
	f.want(why, 0, 0)
	if row := f.row(); row.Metadata["restart_requested"] == "true" || row.Metadata["continuation_reset_pending"] == "true" {
		f.t.Fatalf("%s: the record asks for a reset that nobody asked for: %v", why, row.Metadata)
	}
}

// asked reports whether the lane's request stands on the session's record.
func (f *fullWindowFixture) asked() bool { return f.row().Metadata["full_window_restart"] != "" }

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
		"pool lane with a ticket":  {},
		"always named session":     {mode: "always"},
		"pinned named session":     {mode: "always", extra: map[string]string{"pin_awake": "true"}},
		"on-demand named session":  {mode: "on_demand"},
		"session with an alias":    {extra: map[string]string{"alias": "boss"}},
		"a hold that has run out":  {mode: "always", extra: map[string]string{"held_until": "2026-03-08T11:00:00Z"}},
		"a provider of its own":    {extra: map[string]string{"provider": "my-claude", "provider_kind": "claude"}},
		"handed over an hour back": {extra: map[string]string{"full_window_restarted_at": "2026-03-08T11:04:00Z"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, tc.mode, tc.extra)
			if f.round() {
				t.Fatal("asked for a restart at the first look")
			}
			f.tick()
			f.want("first look", 0, 0)
			if !f.round() {
				t.Fatalf("the second look asked for no restart; log:\n%s", f.log.String())
			}
			f.wantLog(1, f.name, "window is full")
			f.want("before the tick", 0, 0)
			f.tick()
			if tc.mode == "on_demand" {
				f.tick()
			}
			f.want("after the tick", 1, 1)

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

			if methods, _ := restartCalls(f.sp, f.name); !slices.Equal(methods, []string{"Stop", "Start"}) {
				t.Fatalf("calls = %v, want a stop and a start; stderr:\n%s", methods, f.stderr.String())
			}
			row := f.row()
			if key := row.Metadata["session_key"]; row.Status == "closed" || key == "" || key == "original-key" {
				t.Fatalf("row is %s with session_key %q, want it open on a new conversation", row.Status, key)
			}
			if f.asked() {
				t.Error("the request outlived the restart")
			}
			for _, work := range f.assignedWork {
				if got, err := f.store.Get(work.ID); err != nil || got.Status != "in_progress" || got.Assignee != f.session.ID {
					t.Errorf("claim = %+v (%v), want it still the session's", got, err)
				}
			}

			f.looks(2)
			f.want("the successor works", 1, 1)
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
			f.sp.Calls = nil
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
			for range 8 {
				f.round()
			}
			f.wantLives(name)
			f.wantLog(0)
			if f.asked() || len(f.alerts.Messages()) != 0 {
				t.Errorf("record %v, alerts %v, want neither a request nor an alert", f.row().Metadata, f.alerts.Messages())
			}
		})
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
	if f.asked() {
		t.Fatal("cleared between two looks, and still asked for")
	}

	f.setMeta("instance_token", "another-runtime")
	if err := f.sp.SetMeta(f.name, "GC_INSTANCE_TOKEN", "another-runtime"); err != nil {
		t.Fatal(err)
	}
	f.round()
	if f.asked() {
		t.Fatal("started anew between two looks, and still asked for")
	}
	f.round()
	if !f.asked() {
		t.Fatalf("full twice in one runtime, and not asked for; log:\n%s", f.log.String())
	}
}

// What speaks against ending a session. Each stands through the rounds and the passes
// for longer than any wait, and the session lives. When it comes only after the
// request, the pass sees it too and takes the request back. Once it has gone, the
// session is handed over.
func TestFullWindowSessionIsLeftAlone(t *testing.T) {
	unread := errors.New("the server is busy")
	meta := func(key, value string) func(f *fullWindowFixture) {
		return func(f *fullWindowFixture) {
			if err := f.sp.SetMeta(f.name, key, value); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		arrange, end func(f *fullWindowFixture)
		log          string
	}{
		"one terminal is attached": {
			func(f *fullWindowFixture) { f.rt.clients = 1 }, func(f *fullWindowFixture) { f.rt.clients = 0 }, "a person has it open",
		},
		"two terminals are attached": {
			func(f *fullWindowFixture) { f.rt.clients = 2 }, func(f *fullWindowFixture) { f.rt.clients = 0 }, "a person has it open",
		},
		"nobody can tell who is attached": {
			func(f *fullWindowFixture) { f.rt.terminalErr = unread }, func(f *fullWindowFixture) { f.rt.terminalErr = nil }, unread.Error(),
		},
		"a draft in the box": {
			func(f *fullWindowFixture) { f.rt.input = runtime.InputHoldsText }, func(f *fullWindowFixture) { f.rt.input = runtime.InputAtRest }, "input box",
		},
		"a paste of gc's own in the box": {
			func(f *fullWindowFixture) { f.rt.input = runtime.InputHoldsOwnPaste }, func(f *fullWindowFixture) { f.rt.input = runtime.InputAtRest }, "input box",
		},
		"no box on the screen": {
			func(f *fullWindowFixture) { f.rt.input = runtime.InputNotShown }, func(f *fullWindowFixture) { f.rt.input = runtime.InputAtRest }, "input box",
		},
		"nobody can read the box": {
			func(f *fullWindowFixture) { f.rt.inputErr = unread }, func(f *fullWindowFixture) { f.rt.inputErr = nil }, unread.Error(),
		},
		"a background command runs": {
			(*fullWindowFixture).startsCommand, func(f *fullWindowFixture) { f.ends("b1") }, "the whole suite",
		},
		"a background agent runs": {
			(*fullWindowFixture).startsAgent, func(f *fullWindowFixture) { f.ends("a1") }, "Long audit",
		},
		"nobody can read which agents run": {
			func(f *fullWindowFixture) { f.agentNote("{") }, func(f *fullWindowFixture) { f.agentNote("{}") }, "a1",
		},
		"it announced a long command": {
			func(f *fullWindowFixture) { f.setMeta("held_until", "2026-03-08T16:00:00Z") }, func(f *fullWindowFixture) { f.clk.Advance(4 * time.Hour) }, "2026-03-08T16:00:00Z",
		},
		"only the screen shows the refusal": {
			func(f *fullWindowFixture) {
				f.write(`{"type":"assistant","message":{"content":[{"type":"text","text":"Context limit reached"}]}}`)
			}, (*fullWindowFixture).refused, "transcript",
		},
		"its own transcript is not there": {
			func(f *fullWindowFixture) {
				if err := os.Rename(f.transcript, filepath.Join(filepath.Dir(f.transcript), "another.jsonl")); err != nil {
					f.t.Fatal(err)
				}
			}, (*fullWindowFixture).refused, "transcript",
		},
		"another session has the runtime": {
			meta("GC_SESSION_ID", "gc-other"), func(f *fullWindowFixture) { meta("GC_SESSION_ID", f.session.ID)(f) }, "gc-other",
		},
		"another city has the runtime": {
			meta("GC_CITY_PATH", "/cities/there"), func(f *fullWindowFixture) { meta("GC_CITY_PATH", f.city.path)(f) }, "/cities/there",
		},
		"the runtime does not say whose it is": {
			meta("GC_SESSION_ID", ""), func(f *fullWindowFixture) { meta("GC_SESSION_ID", f.session.ID)(f) }, "belongs to",
		},
		"the runtime does not say which one it is": {
			meta("GC_INSTANCE_TOKEN", ""), meta("GC_INSTANCE_TOKEN", "test-token"), "not the one on its record",
		},
		"nobody can read whose the runtime is": {
			func(f *fullWindowFixture) { f.rt.metaErr = unread }, func(f *fullWindowFixture) { f.rt.metaErr = nil }, unread.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "always", nil)
			tc.arrange(f)
			const rounds = 12 // an hour
			f.looks(rounds)
			f.wantLives(name)
			f.wantLog(1, f.name, "not handed over", tc.log)
			alerts := f.alerts.Messages()
			if len(alerts) != 1 || alerts[0].To != "desk" || !strings.Contains(alerts[0].Body, tc.log) || !strings.Contains(alerts[0].Body, f.session.ID) {
				t.Errorf("alerts = %+v, want one to the desk that says why", alerts)
			}
			tc.end(f)
			f.looks(2)
			f.want("once it has gone", 1, 1)

			f = newFullWindowFixture(t, "always", nil)
			f.round()
			f.round()
			if !f.asked() {
				t.Fatalf("not asked for; log:\n%s", f.log.String())
			}
			tc.arrange(f)
			f.tick()
			f.wantLives(name + ", after the request")
			if f.asked() {
				t.Error("the request still stands")
			}
			if got := f.stderr.String(); !strings.Contains(got, tc.log) {
				t.Errorf("stderr = %q, want the reason", got)
			}
			tc.end(f)
			f.looks(2)
			f.want("once it has gone, after the request", 1, 1)
		})
	}
}

// The transcript never shows the end of a task that died with an earlier process.
func TestFullWindowHandoverPassesOverTasksOfAnEarlierProcess(t *testing.T) {
	for name, starts := range map[string]func(*fullWindowFixture){
		"command": (*fullWindowFixture).startsCommand,
		"agent":   (*fullWindowFixture).startsAgent,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "", nil)
			starts(f)
			f.clk.Advance(time.Minute)
			f.rt.made = f.clk.Now()
			f.looks(2)
			f.want("the process of the task is gone", 1, 1)
		})
	}
}

// A person can come while the mail is stored. The session is left to them, and gets no
// second mail when it is handed over after all.
func TestFullWindowPersonComesDuringTheMail(t *testing.T) {
	f := newFullWindowFixture(t, "always", nil)
	f.mail.during = func() { f.rt.clients = 2 }
	f.looks(4)
	f.want("a person came", 0, 1)
	draining := func() bool {
		return slices.ContainsFunc(f.events.Events, func(e events.Event) bool { return e.Type == events.SessionDraining })
	}
	if draining() {
		t.Error("a session that is not stopped is on record as draining")
	}
	f.mail.during = nil
	f.rt.clients = 0
	f.looks(2)
	f.want("they have left", 1, 1)
	if !draining() {
		t.Error("the handover is not on record")
	}
}

// After a /clear the record still names the old conversation.
func TestFullWindowAfterAClear(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.cleared()
	f.write(`{"type":"assistant","message":{"content":[{"type":"text","text":"Hello."}]}}`)
	f.sp.SetPeekOutput(f.name, fullWindowPane)
	f.looks(4)
	f.wantLives("only the old conversation was full")
	f.wantLog(1, "/clear", "after-the-clear")

	f.startsCommand()
	f.looks(4)
	f.wantLives("the new one is full too, and has work that runs")
	f.ends("b1")
	f.looks(2)
	f.want("the work has ended", 1, 1)
	if body := f.mails()[0].Description; !strings.Contains(body, "after-the-clear") {
		t.Errorf("mail body %q names another conversation", body)
	}
}

// The one who is told of a full session can be that session, and it reads nothing.
func TestFullWindowAlertReachesSomebody(t *testing.T) {
	f := newFullWindowFixture(t, "", map[string]string{"alias": "boss"})
	f.cfg.Session.ParkAlertTo = "boss"
	f.rt.clients = 1
	f.city.alerts = mail.NewFailFake()
	f.looks(10)
	f.city.alerts = f.alerts
	f.looks(3)
	alerts := f.alerts.Messages()
	if len(alerts) != 1 || alerts[0].To != personMailAddress {
		t.Errorf("alerts = %+v, want one to a person once mail works again", alerts)
	}
}

// Without a recipient the alert is a line in the log, and it is one line.
func TestFullWindowAlertWithoutARecipient(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.cfg.Session.ParkAlertTo = ""
	f.rt.clients = 1
	f.looks(12)
	f.wantLives("attached")
	f.wantLog(2, "a person has it open", "park_alert_to")
}

// A request can wait for long: a session that the configuration no longer wants, but
// that still holds a ticket, is not stopped. When its turn comes, the conversation may
// have been repaired, or the runtime may be another one under the same name.
func TestFullWindowRequestGoesForWhatWasSeen(t *testing.T) {
	for name, happens := range map[string]func(f *fullWindowFixture){
		"a person has compacted it": (*fullWindowFixture).answered,
		"its screen has moved on":   func(f *fullWindowFixture) { f.sp.SetPeekOutput(f.name, idlePane) },
		"it was started anew": func(f *fullWindowFixture) {
			f.setMeta("instance_token", "second")
			if err := f.sp.SetMeta(f.name, "GC_INSTANCE_TOKEN", "second"); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "", nil)
			f.round()
			wanted := f.desiredState[f.name]
			delete(f.desiredState, f.name)
			f.round()
			f.tick()
			f.wantLives("the configuration does not want it")
			if !f.asked() {
				t.Fatalf("the request is gone; log:\n%s%s", f.log.String(), f.stderr.String())
			}
			happens(f)
			f.desiredState[f.name] = wanted
			f.tick()
			f.wantLives(name)
			if f.asked() {
				t.Error("the request still stands")
			}
		})
	}
}

// Nobody is told twice, and a stop that failed is not carried out later over a
// conversation that goes on again.
func TestFullWindowHandoverOverFailures(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.mail.create = errors.New("disk full")
	f.looks(2)
	f.want("no mail, no stop", 0, 0)
	if !strings.Contains(f.stderr.String(), "disk full") {
		t.Errorf("stderr = %q, want the failure", f.stderr.String())
	}

	f.mail.create = nil
	f.sp.StopErrors = map[string]error{f.name: errors.New("no server")}
	f.looks(2)
	f.want("the stop fails", 2, 1)
	f.answered()
	f.sp.StopErrors = nil
	f.looks(2)
	f.want("it goes on by itself", 2, 1)

	f.refused()
	f.sp.SetPeekOutput(f.name, fullWindowPane)
	f.looks(2)
	f.want("full again", 3, 1)
}

// The round's rows come from a cache. Somebody else's restart that it does not show
// yet gets no request beside it.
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
	if f.asked() {
		t.Error("asked for beside somebody else's restart")
	}
}

// A conversation that is full as soon as it starts is not cured by another one.
func TestFullWindowRoundDoesNotHandOverInALoop(t *testing.T) {
	f := newFullWindowFixture(t, "", nil)
	f.looks(2)
	f.want("handed over", 1, 1)
	f.log.Reset()
	f.transcript = f.conversation(f.row().Metadata["work_dir"], f.row().Metadata["session_key"])
	f.refused()
	f.sp.SetPeekOutput(f.name, fullWindowPane)

	f.lane = fullWindowLane{} // a controller that was restarted knows it from the record
	f.looks(11)
	f.want("full again within the hour", 1, 1)
	f.wantLog(1, f.name, "last handed over")
	f.looks(2)
	f.want("an hour on", 2, 2)
}

// Some sessions start without a conversation id that gc knows. The runtime cannot say
// when such a session was last active, and that is no reason to leave it.
func TestFullWindowSessionWithoutAKeyIsHandedOver(t *testing.T) {
	keyless := func(t *testing.T) *fullWindowFixture {
		f := newFullWindowFixture(t, "", map[string]string{"session_key": ""})
		f.rt.activityErr = fmt.Errorf("%w: provider session key or working directory is unknown", runtime.ErrRuntimeUnavailable)
		return f
	}
	f := keyless(t)
	f.looks(3)
	f.want("without a key", 1, 1)

	// With no key gc can only take the newest transcript of the folder for the session's.
	f = keyless(t)
	f.clk.Advance(time.Minute)
	f.rt.made = f.clk.Now()
	f.looks(3)
	f.wantLives("the newest transcript is older than the terminal")

	f = keyless(t)
	other := f.createSessionBead("neighbor")
	f.setSessionMetadata(&other, map[string]string{"provider": "claude", "work_dir": f.row().Metadata["work_dir"]})
	f.looks(3)
	f.wantLives("two sessions share the folder")
}

// The words alone end nothing: a session can show them, and so can another provider.
func TestFullWindowWordsOnAHealthySession(t *testing.T) {
	line := "  ⎿  Context limit reached · /compact or /clear to continue\n"
	for name, tc := range map[string]struct {
		pane, provider string
		log            int // lines: a screen that looks full and a transcript that says otherwise are one
	}{
		"a refusal from elsewhere, as the last thing on the screen": {pane: fullWindowPane, log: 1},
		"the output of a tool":                    {pane: "⏺ Bash(cat line.txt)\n" + line + promptBoxPane},
		"the output of a person's command":        {pane: "!  cat line.txt\n" + line + promptBoxPane},
		"an old box, with other output under it":  {pane: fullWindowPane + "$ make test\nok\n"},
		"another provider that draws such a pane": {pane: fullWindowPane, provider: "codex"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFullWindowFixture(t, "", nil)
			f.write(`{"type":"assistant","message":{"content":[{"type":"text","text":"That is what it looks like."}]}}`)
			f.sp.SetPeekOutput(f.name, tc.pane)
			if tc.provider != "" {
				f.setMeta("provider", tc.provider)
			}
			f.looks(4)
			f.wantLives(name)
			f.wantLog(tc.log)
		})
	}
}

// The loop runs beside the tick, wakes it once a restart is asked for, and ends with
// the city. A config edit closes the city's stores and opens new ones; the loop goes
// on with those that are open.
func TestStartTickDeltaLanesHandsOverFullWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFullWindowFixture(t, "", nil)
		cr := &CityRuntime{
			cityPath: f.city.path, cityName: "window-city", cfg: f.cfg, sp: f.rt, cs: &controllerState{cityBeadStore: beads.NewMemStore()},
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
			t.Errorf("asked for after %s, want two rounds", took)
		}
		if !f.asked() {
			t.Errorf("row %v; want the request on it", f.row().Metadata)
		}
		if left := cr.mayStopFullWindow(t.Context(), f.session.ID); left != "" {
			t.Errorf("the tick may not stop it: %s", left)
		}
		if got := listOpenMessagesBothTiers(t, f.store); len(got) != 1 {
			t.Errorf("%d mails, want one before the stop", len(got))
		}
		<-cr.tickDeltaLanes.cancelLanes()
	})
}
