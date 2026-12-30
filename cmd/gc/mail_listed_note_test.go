package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// listedMailPane is a session's runtime that keeps what is typed into it. The
// test says what happens while a delivery waits for the pane to be idle, and
// while it waits behind another delivery to the same pane.
type listedMailPane struct {
	*runtime.Fake
	waiting, behind func()
	// unsent, when set, runs once the poller's text stands in the input line, and
	// says why it could not be submitted.
	unsent func() error
}

func (p *listedMailPane) WaitForIdle(context.Context, string, time.Duration) error { //nolint:unparam // runtime.IdleWaitProvider sets the signature
	if p.waiting != nil {
		p.waiting()
	}
	return nil
}

// NudgeNow asks the caller's check when the other delivery is over, as the tmux
// runtime does under the pane's lock.
func (p *listedMailPane) NudgeNow(name string, content []runtime.ContentBlock) error {
	if p.behind != nil {
		p.behind()
	}
	if stillDue := runtime.NudgeStillDue(content); stillDue != nil {
		if err := stillDue(); err != nil {
			return err
		}
	}
	return p.Fake.NudgeNow(name, content)
}

// Nudge is how the poller types.
func (p *listedMailPane) Nudge(name string, content []runtime.ContentBlock) error {
	if err := p.Fake.Nudge(name, content); err != nil || p.unsent == nil {
		return err
	}
	return p.unsent()
}

// typed returns the texts that were typed into the pane.
func (p *listedMailPane) typed() []string {
	var texts []string
	for _, call := range p.Calls {
		if call.Method == "NudgeNow" || call.Method == "Nudge" {
			texts = append(texts, call.Message)
		}
	}
	return texts
}

// listedMailSeat is a running session with a mailbox, its prompt hook, and
// senders who ask for a turn of it.
type listedMailSeat struct {
	store  beads.Store
	mails  *beadmail.Provider
	pane   *listedMailPane
	target nudgeTarget
}

const listedMailConversation = "5f0c8f6e-conversation"

func newListedMailSeat(t *testing.T) *listedMailSeat {
	t.Helper()
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	clearInheritedCityRoutingEnv(t)
	t.Setenv("GC_BEADS", "file")
	city := t.TempDir()
	writeNamedSessionCityTOML(t, city)
	t.Setenv("GC_CITY", city)
	noPoller := startNudgePoller
	startNudgePoller = func(string, string, string) error { return nil }
	t.Cleanup(func() { startNudgePoller = noPoller })

	store := openNudgeBeadStore(city).Store
	pane := &listedMailPane{Fake: runtime.NewFake()}
	manager := newSessionManagerWithConfig(city, store, pane, nil)
	info, err := manager.CreateSession(t.Context(), session.CreateOptions{Alias: "desk", Template: "worker", Title: "Worker", Command: "claude", WorkDir: city, Provider: "claude", Hints: runtime.Config{WorkDir: city}})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(t.Context(), info.ID, "", runtime.Config{WorkDir: city}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(info.ID, "session_key", listedMailConversation); err != nil {
		t.Fatal(err)
	}
	if info, err = sessionFrontDoor(store).Get(info.ID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_SESSION_ID", info.ID)
	return &listedMailSeat{store: store, mails: beadmail.New(store), pane: pane, target: resolveNudgeTargetFromSessionInfo(city, &config.City{}, info)}
}

// mail stores one mail for the seat.
func (s *listedMailSeat) mail(t *testing.T, subject string) mail.Message {
	t.Helper()
	m, err := s.mails.Send("writer", s.target.sessionID, subject, "body of "+subject)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// prompt runs the seat's prompt hook as gc hook run does, for a client whose
// conversation is the given one, and returns what the hook printed.
func (s *listedMailSeat) prompt(t *testing.T, conversation string) string {
	t.Helper()
	var out bytes.Buffer
	s.promptInto(t, conversation, &out)
	return strings.TrimSuffix(out.String(), "\n<end>\n")
}

func (s *listedMailSeat) promptInto(t *testing.T, conversation string, out io.Writer) {
	t.Helper()
	t.Setenv(hookOutputEndEnv, "\n<end>\n")
	s.promptOutsideHookRun(t, conversation, out)
}

func (s *listedMailSeat) promptOutsideHookRun(t *testing.T, conversation string, out io.Writer) {
	t.Helper()
	s.promptOf(t, fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","session_id":%q}`, conversation), out)
}

// promptOf runs the prompt hook on what the client sends it, and settles its note as
// gc hook run does when the client was shown the output.
func (s *listedMailSeat) promptOf(t *testing.T, input string, out io.Writer) {
	t.Helper()
	stdin := injectShownReadHookStdin
	injectShownReadHookStdin = func() []byte { return []byte(input) }
	defer func() { injectShownReadHookStdin = stdin }()
	var stderr bytes.Buffer
	if code := cmdMailCheckWithFormat(nil, true, "", out, &stderr); code != 0 {
		t.Fatalf("mail check: exit %d; stderr=%s", code, stderr.String())
	}
	settleListedMail(os.Getenv(hookOutputEndEnv), true, &stderr)
	if strings.Contains(stderr.String(), "listed mail") {
		t.Fatal(stderr.String())
	}
}

// ring is one sender asking for the turn its stored mail wants.
func (s *listedMailSeat) ring(t *testing.T, m mail.Message) {
	t.Helper()
	if err := sendMailNotifyWithWorker(s.target, s.store, s.pane, "writer", m.ID); err != nil {
		t.Fatalf("asking for the turn of %s: %v", m.ID, err)
	}
}

// queueBell puts the reminder of m into the queue, asked for at the given time.
func (s *listedMailSeat) queueBell(t *testing.T, m mail.Message, at time.Time) queuedNudge {
	t.Helper()
	item := mailReminderItem(s.target, "writer", m.ID, at)
	if err := enqueueQueuedNudgeWithStore(s.target.cityPath, beads.NudgesStore{Store: s.store}, item); err != nil {
		t.Fatal(err)
	}
	return item
}

// poll is one delivery pass of the poller over an idle pane.
func (s *listedMailSeat) poll(t *testing.T) {
	t.Helper()
	if err := s.tryPoll(); err != nil {
		t.Fatalf("poller: %v", err)
	}
}

func (s *listedMailSeat) tryPoll() error {
	idle := time.Now().Add(-time.Minute)
	_, err := tryDeliverQueuedNudgesByPoller(s.target, s.store, s.store, s.pane, time.Second, worker.LiveObservation{Running: true, LastActivity: &idle})
	return err
}

func (s *listedMailSeat) queued(t *testing.T) int {
	t.Helper()
	state, err := nudgequeue.LoadState(s.target.cityPath)
	if err != nil || len(state.Dead) != 0 {
		t.Fatalf("queue: dead=%v err=%v", state.Dead, err)
	}
	return len(state.Pending) + len(state.InFlight)
}

// requireNoReminder checks that nothing was typed, queued or recorded as delivered.
func (s *listedMailSeat) requireNoReminder(t *testing.T) {
	t.Helper()
	if typed := s.pane.typed(); len(typed) != 0 || s.queued(t) != 0 {
		t.Fatalf("typed %q with %d queued, want no second reminder", typed, s.queued(t))
	}
	if info, err := sessionFrontDoor(s.store).Get(s.target.sessionID); err != nil || !info.LastNudgeDeliveredAt.IsZero() {
		t.Fatalf("a delivery is recorded at %s (err %v), but nothing was typed", info.LastNudgeDeliveredAt, err)
	}
}

// listedMailNotes returns the files in which the city keeps what prompt hooks
// have listed.
func listedMailNotes(t *testing.T, city string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(city, ".gc", "inject", "shown", "*.mail-listed.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Two mails of the same second: the prompt of the first reminder lists both, and
// the second reminder has nothing left to say, whichever way it comes.
func TestTwoMailsOfOneSecondRingOnce(t *testing.T) {
	// The other sender's reminder starts a prompt while this one waits: for an idle
	// pane, or, when both have found it idle, for the other delivery to end.
	for _, behind := range []bool{false, true} {
		t.Run(map[bool]string{false: "the second sender waits for the pane", true: "the second sender waits behind the first"}[behind], func(t *testing.T) {
			s := newListedMailSeat(t)
			first, second := s.mail(t, "first"), s.mail(t, "second")
			prompt := func() {
				if out := s.prompt(t, listedMailConversation); !strings.Contains(out, first.ID) || !strings.Contains(out, second.ID) {
					t.Errorf("the prompt lists %q, want both mails", out)
				}
			}
			if behind {
				s.pane.behind = prompt
			} else {
				s.pane.waiting = prompt
			}
			s.ring(t, second)
			s.requireNoReminder(t)
		})
	}
	// A dropped reminder is no failure to whoever asked for it.
	for name, ask := range map[string]func(*testing.T, *listedMailSeat, mail.Message){
		"the API asks": func(t *testing.T, s *listedMailSeat, m mail.Message) {
			delivery := mailNotifyDelivery{nudges: beads.NudgesStore{Store: s.store}, sessions: s.store, provider: s.pane}
			if err := delivery.deliver(s.target, "You have new mail", m.ID); err != nil {
				t.Fatal(err)
			}
		},
		"the recipient's wake list asks": func(t *testing.T, s *listedMailSeat, m mail.Message) {
			cfg := &config.City{Workspace: config.Workspace{Name: "alpha"}, Agents: []config.Agent{{Name: "worker", Provider: "claude", MailWakeFrom: []string{"human"}}}}
			policy := localMailWakePolicy{s.target.cityPath, cfg, s.store, s.store, sessionFrontDoor(s.store), s.mails}
			host := mailWakeHost{provider: s.pane, nudges: beads.NudgesStore{Store: s.store}}
			if result := policy.request(m, "human", mailWakeSender{"human", "human"}, time.Now().UTC(), host); !result.asked || result.cause != nil || result.reason != "" {
				t.Fatalf("the wake list answers %+v, want a turn that was asked for", result)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newListedMailSeat(t)
			m := s.mail(t, "second")
			listed := false
			s.pane.waiting = func() { listed = strings.Contains(s.prompt(t, listedMailConversation), m.ID) }
			ask(t, s, m)
			if !listed {
				t.Fatal("no prompt listed the mail while the reminder waited")
			}
			s.requireNoReminder(t)
		})
	}
	// The second sender met the first prompt's hooks and queued its reminder.
	t.Run("the poller has the second one", func(t *testing.T) {
		s := newListedMailSeat(t)
		first, second := s.mail(t, "first"), s.mail(t, "second")
		item := s.queueBell(t, second, time.Now())
		if out := s.prompt(t, listedMailConversation); !strings.Contains(out, first.ID) || !strings.Contains(out, second.ID) {
			t.Fatalf("the prompt lists %q, want both mails", out)
		}
		s.poll(t)
		if typed := s.pane.typed(); len(typed) != 0 || s.queued(t) != 0 {
			t.Fatalf("typed %q with %d queued, want no second reminder", typed, s.queued(t))
		}
		shadow, ok, err := nudgeFrontDoor(beads.NudgesStore{Store: s.store}).FindIncludingTerminal(item.ID)
		if err != nil || !ok || shadow.Open || shadow.TerminalReason != "mail-already-listed" {
			t.Fatalf("the reminder's record: %+v, found %t, err %v; want it withdrawn as mail-already-listed", shadow, ok, err)
		}
	})
	t.Run("the next prompt's drain has the second one", func(t *testing.T) {
		s := newListedMailSeat(t)
		second := s.mail(t, "second")
		s.prompt(t, listedMailConversation)
		s.queueBell(t, second, time.Now())
		var out, stderr bytes.Buffer
		if code := cmdNudgeDrainWithFormat(nil, true, "", &out, &stderr); code != 0 {
			t.Fatalf("drain: exit %d; stderr=%s", code, stderr.String())
		}
		if strings.Contains(out.String(), "You have mail from") || s.queued(t) != 0 {
			t.Fatalf("the drain gave %q with %d queued, want no second reminder", out.String(), s.queued(t))
		}
	})
}

// A mail that the session was not shown keeps its reminder: without it the mail
// would lie unseen.
func TestMailThatWasNotListedStillRings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt func(t *testing.T, s *listedMailSeat, m mail.Message)
		// asked is when the reminder was asked for, seen from now. Only a queued one
		// can have another time than now.
		asked time.Duration
	}{
		{name: "no prompt yet", prompt: func(*testing.T, *listedMailSeat, mail.Message) {}},
		{name: "beyond the few the hook lists", prompt: func(t *testing.T, s *listedMailSeat, m mail.Message) {
			// The oldest come first, so these three push m out of the list.
			for i := range mailInjectMaxMessages {
				older := s.mail(t, fmt.Sprintf("older %d", i))
				if err := s.store.Update(older.ID, beads.UpdateOpts{Labels: []string{"priority:1"}}); err != nil {
					t.Fatal(err)
				}
			}
			if out := s.prompt(t, listedMailConversation); strings.Contains(out, m.ID) || !strings.Contains(out, "You have 4 unread message(s)") {
				t.Fatalf("the prompt gave %q, want four counted and this one not listed", out)
			}
			if notes := listedMailNotes(t, s.target.cityPath); len(notes) != 1 {
				t.Fatalf("notes %v, want one for the three that were listed", notes)
			}
		}},
		{name: "the list is longer than the client shows", prompt: func(t *testing.T, s *listedMailSeat, m mail.Message) {
			long := strings.Repeat("sender ", hookTextWhole/7)
			if _, err := s.mails.Send(long, s.target.sessionID, "from afar", "body"); err != nil {
				t.Fatal(err)
			}
			if out := s.prompt(t, listedMailConversation); hookTextLen(out) <= hookTextWhole || !strings.Contains(out, m.ID) {
				t.Fatalf("the prompt gave %d characters, want more than the client shows whole", hookTextLen(out))
			}
		}},
		{name: "the hook could not print", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.promptInto(t, listedMailConversation, brokenWriter{})
		}},
		{name: "the hook was stopped before its output was complete", prompt: func(t *testing.T, s *listedMailSeat, m mail.Message) {
			// What a stopped hook leaves behind is what stands when the end text is
			// about to be printed.
			stop := &atOutputEnd{end: "\n<end>\n", check: func(printed string) {
				if notes := listedMailNotes(t, s.target.cityPath); !strings.Contains(printed, m.ID) || len(notes) != 0 {
					t.Errorf("before the end of %q there are notes: %v", printed, notes)
				}
			}}
			s.promptInto(t, listedMailConversation, stop)
			for _, note := range listedMailNotes(t, s.target.cityPath) {
				if err := os.Remove(note); err != nil {
					t.Fatal(err)
				}
			}
			if stop.saw != 1 {
				t.Fatalf("the output ended %d times", stop.saw)
			}
		}},
		{name: "a hook nobody vouches for", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			t.Setenv(hookOutputEndEnv, "")
			s.promptOutsideHookRun(t, listedMailConversation, io.Discard)
		}},
		{name: "a client the session started itself", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, "another-conversation")
		}},
		{name: "a nested agent of the session's client", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			t.Setenv(hookOutputEndEnv, "\n<end>\n")
			s.promptOf(t, fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","session_id":%q,"agent_id":"nested"}`, listedMailConversation), io.Discard)
		}},
		{name: "a client that names no conversation", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, "")
		}},
		// After /clear such a program can keep silent until its next prompt.
		{name: "a program that does not tell gc of a cleared conversation", prompt: func(t *testing.T, s *listedMailSeat, m mail.Message) {
			s.set(t, "provider", "codex")
			if out := s.prompt(t, listedMailConversation); !strings.Contains(out, m.ID) {
				t.Fatalf("the prompt gave %q, want the mail listed", out)
			}
			if notes := listedMailNotes(t, s.target.cityPath); len(notes) != 0 {
				t.Fatalf("notes %v, want none for this program", notes)
			}
		}},
		{name: "the note of the program that ran here before", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			s.set(t, "provider", "codex")
		}},
		{name: "a session whose conversation gc does not know", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.set(t, "session_key", "")
			s.prompt(t, "")
		}},
		{name: "another session's note", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			// The same mail, listed to this session, is asked for in another.
			other, err := s.store.Create(beads.Bead{Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: map[string]string{
				"session_name": s.target.sessionName, "template": "worker", "provider": "claude", "state": "active", "continuation_epoch": s.target.continuationEpoch, "session_key": listedMailConversation,
			}})
			if err != nil {
				t.Fatal(err)
			}
			s.target.sessionID = other.ID
		}},
		{name: "a note that was copied from another session", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			s.rewriteNote(t, func(note string) string { return strings.ReplaceAll(note, s.target.sessionID, "gc-other") })
		}},
		{name: "the conversation was reset", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			s.set(t, "continuation_epoch", "7")
			s.target.continuationEpoch = "7"
		}},
		{name: "the client was started anew", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			s.set(t, "session_key", "the-next-conversation")
		}},
		{name: "the context was cleared", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			restore := setHookRunExecutableForTest(t)
			defer restore()
			payload := strings.NewReader(`{"hook_event_name":"SessionStart","source":"clear"}`)
			if code := cmdHookRun([]string{"-c", "exit 0"}, hookRunOptions{Timeout: time.Minute}, payload, io.Discard, io.Discard); code != 0 {
				t.Fatalf("hook run: exit %d", code)
			}
		}},
		{name: "the client began a new conversation", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			t.Setenv("GC_HOOK_EVENT_NAME", "SessionStart")
			var stderr bytes.Buffer
			if code := doPrimeWithHookFormat(nil, io.Discard, &stderr, true, hookOutputFormatCodex, false); code != 0 {
				t.Fatalf("prime: exit %d; stderr=%s", code, stderr.String())
			}
		}},
		{name: "a note that is no JSON", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			s.rewriteNote(t, func(note string) string { return note[:len(note)/2] })
		}},
		{name: "a note that cannot be read", prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
			for _, note := range listedMailNotes(t, s.target.cityPath) {
				if err := os.Remove(note); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(note, 0o700); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "somebody asks again long after the list", asked: time.Hour, prompt: func(t *testing.T, s *listedMailSeat, _ mail.Message) {
			s.prompt(t, listedMailConversation)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newListedMailSeat(t)
			m := s.mail(t, "wanted")
			tc.prompt(t, s, m)
			// The sender's own road, then the queue's. Both ask the same question.
			if tc.asked == 0 {
				s.ring(t, m)
				if typed := s.pane.typed(); len(typed) != 1 || !strings.Contains(typed[0], "You have mail from writer") {
					t.Fatalf("the sender typed %q, want the one reminder", typed)
				}
			}
			s.pane.Calls = nil
			item := mailReminderItem(s.target, "writer", m.ID, time.Now().Add(tc.asked))
			item.DeliverAfter = time.Now()
			if err := enqueueQueuedNudgeWithStore(s.target.cityPath, beads.NudgesStore{Store: s.store}, item); err != nil {
				t.Fatal(err)
			}
			s.poll(t)
			if typed := s.pane.typed(); len(typed) != 1 || !strings.Contains(typed[0], "You have mail from writer") {
				t.Fatalf("the poller typed %q, want the one reminder", typed)
			}
		})
	}
}

func (s *listedMailSeat) set(t *testing.T, key, value string) {
	t.Helper()
	if err := s.store.SetMetadata(s.target.sessionID, key, value); err != nil {
		t.Fatal(err)
	}
}

func (s *listedMailSeat) rewriteNote(t *testing.T, change func(string) string) {
	t.Helper()
	notes := listedMailNotes(t, s.target.cityPath)
	if len(notes) != 1 {
		t.Fatalf("notes %v, want one", notes)
	}
	raw, err := os.ReadFile(notes[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes[0], []byte(change(string(raw))), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Only the reminder of a mail is answered by its list. A nudge that is about a
// mail says more than that there is one.
func TestListedMailLeavesOtherNudgesAlone(t *testing.T) {
	s := newListedMailSeat(t)
	m := s.mail(t, "report")
	s.prompt(t, listedMailConversation)
	about := newQueuedNudgeWithOptions(s.target.agentKey(), "the report wants an answer today", "session", time.Now(), queuedNudgeOptions{
		SessionID: s.target.sessionID, Reference: &nudgeReference{Kind: "mail", ID: m.ID},
	})
	if err := enqueueQueuedNudgeWithStore(s.target.cityPath, beads.NudgesStore{Store: s.store}, about); err != nil {
		t.Fatal(err)
	}
	s.queueBell(t, m, time.Now())
	s.poll(t)
	typed := s.pane.typed()
	if len(typed) != 1 || !strings.Contains(typed[0], "the report wants an answer today") || strings.Contains(typed[0], "You have mail from") {
		t.Fatalf("typed %q, want the nudge about the mail and not the mail's reminder", typed)
	}
}

// Every prompt lists what is still unread, so a note covers what earlier prompts
// of the same conversation listed too.
func TestListedMailIsKeptOverTheNextPrompt(t *testing.T) {
	s := newListedMailSeat(t)
	first := s.mail(t, "first")
	s.prompt(t, listedMailConversation)
	for i := range mailInjectMaxMessages {
		urgent := s.mail(t, fmt.Sprintf("urgent %d", i))
		if err := s.store.Update(urgent.ID, beads.UpdateOpts{Labels: []string{"priority:1"}}); err != nil {
			t.Fatal(err)
		}
	}
	if out := s.prompt(t, listedMailConversation); strings.Contains(out, first.ID) {
		t.Fatalf("the second prompt lists %q, want the first mail pushed out", out)
	}
	s.ring(t, first)
	if typed := s.pane.typed(); len(typed) != 0 {
		t.Fatalf("typed %q for a mail this conversation was shown", typed)
	}
	if notes := listedMailNotes(t, s.target.cityPath); len(notes) != 1 {
		t.Fatalf("notes %v, want one file for the session", notes)
	}
}

// What the prompt hook lists passes through gc hook run. A list that the client
// did not get, or that came with an error, is none.
func TestMailIsListedOnceTheClientHasTheList(t *testing.T) {
	const stay = `: > "$` + hookChildMarkEnv + `"; while :; do sleep 0.05; done`
	for _, tc := range []struct {
		name string
		// then is what the hook's process does after its list.
		then string
		// gone says that the client reads no more.
		gone bool
		// timeoutExit is what gc hook run tells the client when the time is up.
		timeoutExit int
		listed      bool
	}{
		{name: "the client has it", then: "exit 0", listed: true},
		{name: "the client is gone", then: "exit 0", gone: true},
		{name: "the hook failed", then: "exit 7"},
		{name: "time ran out behind the list", then: stay, listed: true},
		{name: "time ran out behind the list and the client is gone", then: stay, gone: true},
		{name: "time ran out behind the list and that is an error", then: stay, timeoutExit: 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newListedMailSeat(t)
			m := s.mail(t, "wanted")
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			child, mark := filepath.Join(dir, "child.sh"), filepath.Join(dir, "mark")
			if err := os.WriteFile(child, fmt.Appendf(nil, "#!/bin/sh\n%q\n%s\n", self, tc.then), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv(hookChildEnv, "mail check")
			t.Setenv(hookChildMarkEnv, mark)
			t.Setenv("GC_TESTENV_PASSTHROUGH", "GC_CITY,GC_BEADS,GC_HOME,GC_SESSION_ID")
			executable, limit := hookRunExecutable, hookRunContext
			t.Cleanup(func() { hookRunExecutable, hookRunContext = executable, limit })
			hookRunExecutable = func() (string, error) { return child, nil }
			hookRunContext = cutAtMark(mark)

			var shown, stderr bytes.Buffer
			var client io.Writer = &shown
			if tc.gone {
				client = brokenWriter{}
			}
			input := strings.NewReader(fmt.Sprintf(`{"hook_event_name":"UserPromptSubmit","session_id":%q}`, listedMailConversation))
			cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{TimeoutExitCode: tc.timeoutExit}, input, client, &stderr)
			if !tc.gone && !strings.Contains(shown.String(), m.ID) {
				t.Fatalf("the client was shown %q, want the mail listed; stderr=%s", shown.String(), stderr.String())
			}
			if notes := listedMailNotes(t, s.target.cityPath); (len(notes) == 1) != tc.listed || len(notes) > 1 {
				t.Errorf("notes %v, but listed is %t", notes, tc.listed)
			}
			s.ring(t, m)
			if tc.listed {
				s.requireNoReminder(t)
			} else if typed := s.pane.typed(); len(typed) != 1 {
				t.Errorf("typed %q, want the one reminder", typed)
			}
		})
	}
}

// heldPastePane keeps a sender's text in its input line, unsent. refusal is what
// the runtime says beside that evidence.
type heldPastePane struct {
	*listedMailPane
	refusal error
}

func (p heldPastePane) NudgeNowDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(runtime.FlattenText(content)), Submit: runtime.NudgeSubmitNotSubmitted}, p.refusal
}

// A reminder that was typed once can stand in the input line, where it holds up
// the next ones. Only its own next try sends it from there, so that try is made
// although a prompt has listed the mail by then.
func TestReminderThatWasTypedOnceIsNotWithdrawn(t *testing.T) {
	bySender := func(refusal error) func(*testing.T, *listedMailSeat, mail.Message) {
		return func(t *testing.T, s *listedMailSeat, m mail.Message) {
			if err := sendMailNotifyWithWorker(s.target, s.store, heldPastePane{s.pane, refusal}, "writer", m.ID); err != nil || s.queued(t) != 1 {
				t.Fatalf("setup: err=%v with %d queued, want the reminder queued", err, s.queued(t))
			}
			s.prompt(t, listedMailConversation)
		}
	}
	for name, typeOnce := range map[string]func(*testing.T, *listedMailSeat, mail.Message){
		"by the sender": bySender(nil),
		"by the sender, behind a permission prompt":         bySender(runtime.ErrPendingInteraction),
		"by the sender, who could not see the screen again": bySender(errors.New("could not check for a pending permission prompt")),
		"by the poller": func(t *testing.T, s *listedMailSeat, m mail.Message) {
			s.queueBell(t, m, time.Now())
			// A prompt's hooks begin during the paste and outlast the wait for its
			// submit.
			s.pane.unsent = func() error {
				s.prompt(t, listedMailConversation)
				return runtime.ErrNudgePromptHookPhase
			}
			if err := s.tryPoll(); !errors.Is(err, runtime.ErrNudgePromptHookPhase) || len(s.pane.typed()) != 1 {
				t.Fatalf("setup: err=%v typed=%q, want a paste whose submit is held", err, s.pane.typed())
			}
			s.pane.unsent = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newListedMailSeat(t)
			m := s.mail(t, "wanted")
			typeOnce(t, s, m)
			if notes := listedMailNotes(t, s.target.cityPath); len(notes) != 1 {
				t.Fatalf("setup: notes %v, want the mail listed", notes)
			}
			s.pane.Calls = nil
			previous := nudgePollClock
			t.Cleanup(func() { nudgePollClock = previous })
			nudgePollClock = &clock.Fake{Time: time.Now().Add(2 * defaultQueuedNudgeRetryDelay)}
			s.poll(t)
			if typed := s.pane.typed(); len(typed) != 1 || !strings.Contains(typed[0], "You have mail from writer") {
				t.Fatalf("the second try typed %q, want the same reminder", typed)
			}
		})
	}
}

// slowSessionRecords is a store whose answers take their time.
type slowSessionRecords struct {
	beads.Store
	takes time.Duration
}

func (s slowSessionRecords) Get(id string) (beads.Bead, error) {
	<-time.After(s.takes)
	return s.Store.Get(id)
}

// The question is asked while the pane is held for this reminder. A busy store
// must not make the others wait, and no answer means that the reminder goes out.
func TestListedMailIsNotWaitedForLong(t *testing.T) {
	s := newListedMailSeat(t)
	m := s.mail(t, "wanted")
	s.prompt(t, listedMailConversation)
	item := mailReminderItem(s.target, "writer", m.ID, time.Now())
	for _, tc := range []struct {
		takes time.Duration
		want  error
	}{
		{takes: time.Second, want: errMailAlreadyListed},
		{takes: time.Hour},
	} {
		t.Run(tc.takes.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := withListedMailCheck(t.Context(), s.target, slowSessionRecords{Store: s.store, takes: tc.takes}, item)
				start := time.Now()
				err := runtime.CheckNudgeDelivery(ctx)
				if took := time.Since(start); !errors.Is(err, tc.want) || took > 3*time.Second {
					t.Errorf("answered %v after %s, want %v within three seconds", err, took, tc.want)
				}
				<-time.After(tc.takes) // until the look that nobody waits for has ended
			})
		})
	}
}
