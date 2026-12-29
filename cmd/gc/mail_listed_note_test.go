package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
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

// promptOf runs the prompt hook on what the client sends it.
func (s *listedMailSeat) promptOf(t *testing.T, input string, out io.Writer) {
	t.Helper()
	stdin := injectShownReadHookStdin
	injectShownReadHookStdin = func() []byte { return []byte(input) }
	defer func() { injectShownReadHookStdin = stdin }()
	var stderr bytes.Buffer
	if code := cmdMailCheckWithFormat(nil, true, "", out, &stderr); code != 0 {
		t.Fatalf("mail check: exit %d; stderr=%s", code, stderr.String())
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
	idle := time.Now().Add(-time.Minute)
	if _, err := tryDeliverQueuedNudgesByPoller(s.target, s.store, s.store, s.pane, time.Second, worker.LiveObservation{Running: true, LastActivity: &idle}); err != nil {
		t.Fatalf("poller: %v", err)
	}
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
