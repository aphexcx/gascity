package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/spf13/cobra"
)

// setupMailTurnCity makes a file-backed city with a stopped session under each
// alias, and shortens the ordinary wait for the nudge queue's lock.
func setupMailTurnCity(t *testing.T, config string, aliases ...string) (string, beads.Store) {
	t.Helper()
	for key, value := range map[string]string{
		"GC_BEADS": "file", "GC_MAIL": "", "GC_SESSION": "fake",
		"GC_ALIAS": "", "GC_SESSION_ID": "", "GC_AGENT": "",
	} {
		t.Setenv(key, value)
	}
	cityPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"test-city\"\n"+config), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_CITY", cityPath)
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range aliases {
		if _, err := store.Create(beads.Bead{
			Type: session.BeadType, Labels: []string{session.LabelSession},
			Metadata: map[string]string{"alias": alias, "session_name": alias + "-session", "provider": "fake"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	wait, patience := nudgeQueueLockWait, mailNotifyLockPatience
	nudgeQueueLockWait = 10 * time.Millisecond
	t.Cleanup(func() { nudgeQueueLockWait, mailNotifyLockPatience = wait, patience })
	return cityPath, store
}

// holdNudgeQueueLock takes the queue's lock as another process would and
// returns the call that gives it back.
func holdNudgeQueueLock(t *testing.T, cityPath string) (release func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(nudgequeue.LockPath(cityPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(nudgequeue.LockPath(cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { _ = f.Close() })
	t.Cleanup(release)
	return release
}

// lineHook calls on for each write that has text in it.
type lineHook struct {
	bytes.Buffer
	text string
	on   func()
}

func (h *lineHook) Write(p []byte) (int, error) {
	if strings.Contains(string(p), h.text) {
		h.on()
	}
	return h.Buffer.Write(p)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

// TestMailNotifyAsksAgainOnceTheNudgeQueueIsFree pins that a turn that missed
// the queue's lock is asked for again by the same command, for the same mail.
func TestMailNotifyAsksAgainOnceTheNudgeQueueIsFree(t *testing.T) {
	cityPath, store := setupMailTurnCity(t, "", "alice")
	mailNotifyLockPatience = time.Minute
	stderr := &lineHook{text: "the nudge queue is busy, still asking for the turn", on: holdNudgeQueueLock(t, cityPath)}

	var stdout bytes.Buffer
	code := cmdMailSendJSON([]string{"alice", "hello"}, true, false, "human", "", "", "", "", false, &stdout, stderr)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	mails, err := beadmail.New(store).Inbox("alice")
	if err != nil || len(mails) != 1 {
		t.Fatalf("alice's inbox = %+v, %v; want the one mail", mails, err)
	}
	want := "gc mail send: mail " + mails[0].ID + " to alice is stored; the nudge queue is busy, still asking for the turn (up to 1m0s more)"
	if got := lastLine(stderr.String()); got != want || strings.Count(stderr.String(), "nudge queue") != 1 {
		t.Fatalf("stderr = %q, want one word of the wait, last:\n%s", stderr.String(), want)
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil || len(state.Pending) != 1 || state.Pending[0].Reference == nil || state.Pending[0].Reference.ID != mails[0].ID {
		t.Fatalf("queue = %+v, %v; want one reminder of mail %s", state.Pending, err, mails[0].ID)
	}
}

// notifyingMailCommands are the commands that store one mail for alice and ask
// for her turn.
var notifyingMailCommands = []struct {
	name, command string
	run           func(original string, stdout, stderr io.Writer) int
}{
	{"send", "gc mail send", func(_ string, stdout, stderr io.Writer) int {
		return cmdMailSendJSON([]string{"alice", "hello"}, true, false, "human", "", "", "", "", false, stdout, stderr)
	}},
	{"send json", "gc mail send", func(_ string, stdout, stderr io.Writer) int {
		return cmdMailSendJSON([]string{"alice", "hello"}, true, false, "human", "", "", "", "", true, stdout, stderr)
	}},
	{"reply", "gc mail reply", func(original string, stdout, stderr io.Writer) int {
		return cmdMailReplyJSON([]string{original, "hello"}, "", "", true, false, stdout, stderr)
	}},
	{"reply json", "gc mail reply", func(original string, stdout, stderr io.Writer) int {
		return cmdMailReplyJSON([]string{original, "hello"}, "", "", true, true, stdout, stderr)
	}},
}

// TestMailTurnOutlastsABusyNudgeQueue pins what becomes of a mail whose reminder
// cannot have the queue's lock at all while the command runs: the mail is listed,
// the reminder is pending although nothing could write the queue, and the first
// prompt of the recipient after the lock is free gets it, once.
func TestMailTurnOutlastsABusyNudgeQueue(t *testing.T) {
	for _, tt := range notifyingMailCommands {
		t.Run(tt.name, func(t *testing.T) {
			cityPath, store := setupMailTurnCity(t, "", "alice")
			mailNotifyLockPatience = 20 * time.Millisecond
			original, err := beadmail.New(store).Send("alice", "human", "Question", "first")
			if err != nil {
				t.Fatal(err)
			}
			release := holdNudgeQueueLock(t, cityPath)

			var stdout, stderr bytes.Buffer
			if code := tt.run(original.ID, &stdout, &stderr); code != 0 {
				t.Fatalf("exit = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			mails, err := beadmail.New(store).Inbox("alice")
			if err != nil || len(mails) != 1 {
				t.Fatalf("alice's inbox = %+v, %v; want the one mail", mails, err)
			}
			id := mails[0].ID
			want := tt.command + ": mail " + id + " to alice is stored; the nudge queue is still busy, so the request for the turn waits beside it and goes in with the queue's next change"
			if got := lastLine(stderr.String()); got != want {
				t.Fatalf("last line =\n%s\nwant\n%s", got, want)
			}
			if strings.HasSuffix(tt.name, "json") {
				var result mailActionResult
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.Notify != "asked" || !result.Notified || len(result.NotifyFailures) != 0 {
					t.Fatalf("result = %+v, %v; want the turn asked for", result, err)
				}
			}
			state, err := nudgequeue.LoadState(cityPath)
			if err != nil || len(state.Pending) != 1 || state.Pending[0].Reference == nil || state.Pending[0].Reference.ID != id {
				t.Fatalf("queue while its lock is held = %+v, %v; want one reminder of mail %s", state.Pending, err, id)
			}

			release()
			target, err := resolveNudgeTarget("alice", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := claimHookNudgesForTarget(cityPath, target, time.Now())
			if err != nil || len(claimed) != 1 || claimed[0].Reference == nil || claimed[0].Reference.ID != id {
				t.Fatalf("alice's prompt got %+v, %v; want the reminder of mail %s", claimed, err, id)
			}
			if err := ackQueuedNudges(cityPath, queuedNudgeIDs(claimed)); err != nil {
				t.Fatal(err)
			}
			afterLease := time.Now().Add(defaultQueuedNudgeClaimTTL + time.Second)
			if again, err := claimHookNudgesForTarget(cityPath, target, afterLease); err != nil || len(again) != 0 {
				t.Fatalf("a prompt after the claim's lease got %+v, %v; want nothing", again, err)
			}
		})
	}
}

// TestMailTurnOfTheAPIOutlastsABusyNudgeQueue is the same for mail that arrives
// through the city's API, whose sender is told nothing about the lock.
func TestMailTurnOfTheAPIOutlastsABusyNudgeQueue(t *testing.T) {
	cityPath, store := setupMailTurnCity(t, "", "alice")
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	mail, err := beadmail.New(store).Send("human", "alice", "", "hello")
	if err != nil {
		t.Fatal(err)
	}
	release := holdNudgeQueueLock(t, cityPath)
	cs := &controllerState{cityPath: cityPath, cfg: cfg, cityBeadStore: store, sp: runtime.NewFake()}
	if err := cs.NotifyMail("alice", mail.ID); err != nil {
		t.Fatalf("NotifyMail while the queue is busy: %v", err)
	}
	release()
	if err := runNudgeQueueMaintenanceSweep(cityPath, time.Now()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(nudgequeue.StatePath(cityPath))
	if err != nil {
		t.Fatal(err)
	}
	var queue nudgequeue.State
	if err := json.Unmarshal(data, &queue); err != nil {
		t.Fatal(err)
	}
	if len(queue.Pending) != 1 || queue.Pending[0].Reference == nil || queue.Pending[0].Reference.ID != mail.ID || len(queue.InFlight)+len(queue.Dead) != 0 {
		t.Fatalf("queue file after the controller's sweep = %s; want the reminder of mail %s pending and nothing else", data, mail.ID)
	}
}

// TestSuspendedRecipientIsNotToldQueuedOfAReminderSetAside pins that the two lines
// a sender gets for a suspended recipient do not contradict each other when the
// queue's lock could not be had: its reminder lies beside the queue, not in it.
func TestSuspendedRecipientIsNotToldQueuedOfAReminderSetAside(t *testing.T) {
	cityPath, store := setupMailTurnCity(t, "[[agent]]\nname = \"alice\"\nstart_command = \"echo\"\nsuspended = true\n")
	if _, err := store.Create(beads.Bead{
		Type: session.BeadType, Labels: []string{session.LabelSession},
		Metadata: map[string]string{"alias": "alice", "template": "alice", "session_name": "alice-session", "provider": "fake"},
	}); err != nil {
		t.Fatal(err)
	}
	mailNotifyLockPatience = 20 * time.Millisecond
	var stdout, stderr bytes.Buffer
	managed, poke, warnings := nudgeCityUsesManagedReconciler, nudgePokeController, nudgeWarningWriter
	nudgeCityUsesManagedReconciler = func(string) bool { return true }
	nudgePokeController = func(string) error { return nil }
	nudgeWarningWriter = &stderr
	t.Cleanup(func() {
		nudgeCityUsesManagedReconciler, nudgePokeController, nudgeWarningWriter = managed, poke, warnings
	})
	holdNudgeQueueLock(t, cityPath)

	if code := cmdMailSendJSON([]string{"alice", "hello"}, true, false, "human", "", "", "", "", false, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "the request for the turn waits beside it") {
		t.Fatalf("stderr = %q, want the reminder set aside", stderr.String())
	}
	want := "gc session nudge: kept for alice, but its agent, rig or city is suspended; it waits for the resume, 24 hours at most"
	if got := lastLine(stderr.String()); got != want {
		t.Fatalf("last line =\n%s\nwant\n%s", got, want)
	}
}

// TestDamagedReminderOfAnotherSessionStopsNoPrompt pins that a prompt gets its own
// reminder while the file of another session's, set aside, cannot be read.
func TestDamagedReminderOfAnotherSessionStopsNoPrompt(t *testing.T) {
	cityPath, _ := setupMailTurnCity(t, "", "alice")
	if err := enqueueQueuedNudge(cityPath, newQueuedNudge("alice", "look at the build", time.Now())); err != nil {
		t.Fatal(err)
	}
	damaged := filepath.Join(filepath.Dir(nudgequeue.StatePath(cityPath)), "aside-for-bob.json")
	if err := os.WriteFile(damaged, []byte("{cut"), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := resolveNudgeTarget("alice", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := claimHookNudgesForTarget(cityPath, target, time.Now())
	if err != nil || len(claimed) != 1 || claimed[0].Message != "look at the build" {
		t.Fatalf("alice's prompt got %+v, %v; want her nudge", claimed, err)
	}
}

// TestOnlyARequestMadeOnceIsSetAside pins that a nudge still fails when the lock is
// not to be had and its sender asks again: the sender of a nudge with words of its
// own, and who asks for a mail's turn from a list. It would be delivered twice.
func TestOnlyARequestMadeOnceIsSetAside(t *testing.T) {
	cityPath, _ := setupMailTurnCity(t, "", "alice")
	holdNudgeQueueLock(t, cityPath)
	reminder := newQueuedNudgeWithOptions("alice", "You have mail", "mail", time.Now(), queuedNudgeOptions{Reference: &nudgeReference{Kind: "mail", ID: "gc-9"}})
	for _, item := range []queuedNudge{newQueuedNudge("alice", "look at the build", time.Now()), reminder} {
		if err := enqueueQueuedNudge(cityPath, item); !errors.Is(err, nudgequeue.ErrLockTimeout) {
			t.Fatalf("%s: err = %v, want the lock timeout", item.Message, err)
		}
	}
	if state, err := nudgequeue.LoadState(cityPath); err != nil || len(state.Pending) != 0 {
		t.Fatalf("queue = %+v, %v; want nothing", state.Pending, err)
	}
}

// TestMailNotifyReportsAMailWhoseTurnWasLost pins the answer when no turn can be
// asked for: the mail is stored once, the exit code is the one for "stored, not
// asked", and the last line says what to do instead of sending again.
func TestMailNotifyReportsAMailWhoseTurnWasLost(t *testing.T) {
	for _, tt := range notifyingMailCommands {
		t.Run(tt.name, func(t *testing.T) {
			cityPath, store := setupMailTurnCity(t, "", "alice")
			original, err := beadmail.New(store).Send("alice", "human", "Question", "first")
			if err != nil {
				t.Fatal(err)
			}
			holdNudgeQueueLock(t, cityPath)()
			if err := os.WriteFile(nudgequeue.StatePath(cityPath), []byte("{cut"), 0o600); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			if code := tt.run(original.ID, &stdout, &stderr); code != 4 {
				t.Fatalf("exit = %d, want 4; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			mails, err := beadmail.New(store).Inbox("alice")
			if err != nil || len(mails) != 1 {
				t.Fatalf("alice's inbox = %+v, %v; want the one mail", mails, err)
			}
			id := mails[0].ID
			want := tt.command + ": nudge failed: parse nudge queue: invalid character 'c' looking for beginning of object key string; mail " + id +
				" to alice is stored, so do not send it again; to ask for the turn alone: gc session nudge alice 'You have mail: gc mail read " + id + "'"
			if got := lastLine(stderr.String()); got != want {
				t.Fatalf("last line =\n%s\nwant\n%s", got, want)
			}
			if strings.HasSuffix(tt.name, "json") {
				var result mailActionResult
				if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
					t.Fatalf("stdout %q: %v", stdout.String(), err)
				}
				if !result.OK || result.ID != id || result.Notified || result.Notify != "failed" || len(result.NotifyFailures) != 1 {
					t.Fatalf("result = %+v, want mail %s stored and its turn failed", result, id)
				}
				failure := result.NotifyFailures[0]
				if failure.ID != id || failure.To != "alice" || !strings.Contains(failure.Error, "parse nudge queue") {
					t.Fatalf("notify failure = %+v", failure)
				}
			} else if !strings.Contains(stdout.String(), id) {
				t.Fatalf("stdout = %q, want the stored mail's id %s", stdout.String(), id)
			}
		})
	}
}

func TestFinishStoredMailKeepsTheCauseOnOneLine(t *testing.T) {
	failure := newMailNotifyFailure("gc-1", "rig/worker one", errors.Join(errors.New("queue busy"), errors.New("cleanup failed")))
	var stdout, stderr bytes.Buffer
	if code := finishStoredMail("gc mail send", mailActionResult{}, false, &failure, false, &stdout, &stderr); code != mailNotifyFailedExitCode {
		t.Fatalf("exit = %d, want %d", code, mailNotifyFailedExitCode)
	}
	if got := stderr.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "queue busy cleanup failed;") || !strings.Contains(got, "gc session nudge 'rig/worker one' ") {
		t.Fatalf("stderr = %q, want one line with both causes and a command that can be pasted", got)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want nothing", stdout.String())
	}
	prevCity, prevRig := cityFlag, rigFlag
	t.Cleanup(func() { cityFlag, rigFlag = prevCity, prevRig })
	for want, flags := range map[string][2]string{
		"gc --city '/other city' session nudge ":                    {"/other city", ""},
		"gc --rig '/other rig' session nudge ":                      {"", "/other rig"},
		"gc --city '/other city' --rig '/other rig' session nudge ": {"/other city", "/other rig"},
	} {
		cityFlag, rigFlag = flags[0], flags[1]
		stderr.Reset()
		finishStoredMail("gc mail send", mailActionResult{}, false, &failure, false, &stdout, &stderr)
		finishBroadcast(mailActionResult{}, false, []mailNotifyFailure{failure}, false, &stdout, &stderr)
		if got := strings.Count(stderr.String(), want); got != 2 {
			t.Errorf("stderr = %q, want both commands to begin with %q", stderr.String(), want)
		}
	}
}

// brokenWriter is a standard output that is gone.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestFinishStoredMailReportsALostTurnWithoutItsJSON pins that a result that
// cannot be written does not hide the lost turn behind the exit code of a mail
// that was not stored.
func TestFinishStoredMailReportsALostTurnWithoutItsJSON(t *testing.T) {
	failure := newMailNotifyFailure("gc-1", "worker", errors.New("queue busy"))
	var stderr bytes.Buffer
	code := finishStoredMail("gc mail send", mailActionResult{}, false, &failure, true, brokenWriter{}, &stderr)
	if code != mailNotifyFailedExitCode || !strings.Contains(lastLine(stderr.String()), "mail gc-1 to worker is stored") {
		t.Fatalf("exit = %d stderr=%q, want 4 and the stored mail on the last line", code, stderr.String())
	}
	if code := finishBroadcast(mailActionResult{}, false, []mailNotifyFailure{failure}, true, brokenWriter{}, &stderr); code != mailNotifyFailedExitCode {
		t.Fatalf("broadcast exit = %d, want 4", code)
	}
}

func TestMailSendAllNamesRecipientsWhoseTurnWasLost(t *testing.T) {
	for _, jsonOut := range []bool{false, true} {
		store := beads.NewMemStore()
		recipients := map[string]bool{"human": true, "ann": true, "bob": true, "cat": true}
		nudge := func(recipient, _ string) error {
			if recipient == "bob" {
				return nil
			}
			return errors.New("queue busy")
		}
		var stdout, stderr bytes.Buffer
		code := doMailSendAllJSON(beadmail.New(store), events.Discard, recipients, "human", []string{"Hold", "Lower the load"}, nudge, jsonOut, &stdout, &stderr)
		if code != 4 {
			t.Fatalf("json=%t: exit = %d, want 4; stderr=%s", jsonOut, code, stderr.String())
		}
		want := "gc mail send --all: all 3 mails are stored, so do not send them again; no turn was requested for 2 of them: ann, cat; to ask one for its turn alone: gc session nudge <recipient> \"You have mail\""
		if got := lastLine(stderr.String()); got != want {
			t.Fatalf("json=%t: last line =\n%s\nwant\n%s", jsonOut, got, want)
		}
		if !jsonOut {
			continue
		}
		var result mailActionResult
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if !result.OK || !result.Notified || result.Notify != "failed" || len(result.Messages) != 3 || len(result.NotifyFailures) != 2 ||
			result.NotifyFailures[0].To != "ann" || result.NotifyFailures[0].ID != result.Messages[0].ID || result.NotifyFailures[1].To != "cat" {
			t.Fatalf("result = %+v", result)
		}
	}
}

// TestNudgeLockPatienceIsSharedByACommandsRecipients pins the bound on a
// broadcast: the longer wait is spent once, not once per recipient.
func TestNudgeLockPatienceIsSharedByACommandsRecipients(t *testing.T) {
	cityPath, _ := setupMailTurnCity(t, "")
	holdNudgeQueueLock(t, cityPath)
	notices := 0
	patience := &nudgeLockPatience{left: 20 * time.Millisecond, notice: func(time.Duration) { notices++ }}
	for range 3 {
		err := patience.withState(cityPath, func(*nudgeQueueState) error { t.Error("changed the queue without its lock"); return nil })
		if !errors.Is(err, nudgequeue.ErrLockTimeout) {
			t.Fatalf("err = %v, want the lock timeout", err)
		}
	}
	if notices != 1 || patience.left > 0 {
		t.Fatalf("notices=%d left=%s, want the longer wait spent by the first recipient", notices, patience.left)
	}
	refused := errors.New("refused")
	fresh := &nudgeLockPatience{left: time.Minute, notice: func(time.Duration) { t.Error("waited longer after a failure that was not the lock") }}
	if err := fresh.withState(t.TempDir(), func(*nudgeQueueState) error { return refused }); !errors.Is(err, refused) || fresh.left != time.Minute {
		t.Fatalf("err=%v left=%s, want the change's own error at once", err, fresh.left)
	}
}

func TestMailSendRefusesAConfiguredAgentWithoutAMailbox(t *testing.T) {
	const config = `
[[agent]]
name = "desk"
max_active_sessions = 1

[[agent]]
name = "parked"
max_active_sessions = 1
suspended = true

[[agent]]
name = "crew"
max_active_sessions = 3

[[agent]]
name = "keeper"
max_active_sessions = 1

[[agent]]
name = "deputy"
max_active_sessions = 1

[[agent]]
name = "clerk"
dir = "shop"
max_active_sessions = 1

[[agent]]
name = "reviewer"
scope = "rig"
max_active_sessions = 1

[[agent]]
name = "helper"
scope = "rig"
max_active_sessions = 3

[[rigs]]
name = "shop"
path = "shop"

[[rigs]]
name = "yard"
path = "yard"

[[named_session]]
template = "reviewer"
scope = "rig"
mode = "on_demand"

[[named_session]]
template = "keeper"
mode = "on_demand"

[[named_session]]
name = "boss"
template = "deputy"
mode = "on_demand"

[[named_session]]
template = "clerk"
dir = "shop"
mode = "on_demand"
`
	_, store := setupMailTurnCity(t, config)
	for alias, template := range map[string]string{"crew-2": "crew", "crew-1": "crew", "yard/helper-1": "yard/helper"} {
		if _, err := store.Create(beads.Bead{
			Type: session.BeadType, Labels: []string{session.LabelSession},
			Metadata: map[string]string{"alias": alias, "session_name": strings.ReplaceAll(alias, "/", "-") + "-session", "template": template, "provider": "fake"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct{ to, want string }{
		{"desk", `gc mail send: not sent: "desk" is a configured agent that has no session, and no [[named_session]] keeps a mailbox for it; start a session for it, or mail someone else`},
		{"parked", `gc mail send: not sent: "parked" is a configured agent that is suspended and has no session, and no [[named_session]] keeps a mailbox for it; resume it, its rig or the city, start a session for it, or mail someone else`},
		{"crew", `gc mail send: not sent: "crew" is a configured agent, not a mailbox; it can be mailed as: crew-1, crew-2`},
		{"deputy", `gc mail send: not sent: "deputy" is a configured agent, not a mailbox; it can be mailed as: boss`},
		{"clerk", `gc mail send: not sent: "clerk" is a configured agent, not a mailbox; it can be mailed as: shop/clerk`},
		{"reviewer", `gc mail send: not sent: "reviewer" is a configured agent, not a mailbox; it can be mailed as: shop/reviewer, yard/reviewer`},
		{"helper", `gc mail send: not sent: "helper" is a configured agent, not a mailbox; it can be mailed as: yard/helper-1`},
		{"nobody", `gc mail send: unknown recipient "nobody": session not found`},
	} {
		var stdout, stderr bytes.Buffer
		if code := cmdMailSendJSON([]string{tt.to, "hello"}, true, false, "human", "", "", "", "", false, &stdout, &stderr); code != 1 || stdout.Len() != 0 {
			t.Fatalf("%s: exit = %d stdout=%q, want 1 and nothing sent", tt.to, code, stdout.String())
		}
		if got := lastLine(stderr.String()); !strings.HasPrefix(got, tt.want) {
			t.Fatalf("%s: last line =\n%s\nwant\n%s", tt.to, got, tt.want)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := cmdMailSendJSON([]string{"desk", "hello"}, false, false, "human", "", "", "", "", true, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), `"code": "mail_not_sent"`) {
		t.Fatalf("json refusal: exit = %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	// Every name a refusal offers takes the mail.
	for _, to := range []string{"keeper", "boss", "shop/clerk", "shop/reviewer", "yard/reviewer", "crew-1", "yard/helper-1"} {
		stdout.Reset()
		if code := cmdMailSendJSON([]string{to, "hello"}, false, false, "human", "", "", "", "", false, &stdout, &stderr); code != 0 || !strings.HasSuffix(stdout.String(), " to "+to+"\n") {
			t.Fatalf("mail to %s: exit = %d stdout=%q stderr=%q", to, code, stdout.String(), stderr.String())
		}
	}
}

func TestMailHelpDocumentsItsExitCodes(t *testing.T) {
	for name, build := range map[string]func(io.Writer, io.Writer) *cobra.Command{"send": newMailSendCmd, "reply": newMailReplyCmd} {
		long := strings.Join(strings.Fields(build(io.Discard, io.Discard).Long), " ")
		for _, want := range []string{"4 when the mail is stored but a requested turn was not", "1 when the command failed and the mail was not stored", "Do not send again on 4"} {
			if !strings.Contains(long, want) {
				t.Errorf("gc mail %s help lacks %q", name, want)
			}
		}
	}
	if budget := nudgequeue.DefaultLockWait + mailNotifyLockPatience; budget != 40*time.Second {
		t.Errorf("the help says 40 seconds, the command waits %s", budget)
	}
}
