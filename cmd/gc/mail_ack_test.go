package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
	"github.com/gastownhall/gascity/internal/supervisor"
)

const testMailAckHookSleepEnv = "TEST_MAIL_ACK_HOOK_SLEEP_MS"

func setupMailAckTestCity(t *testing.T, confirmOn bool, agentNames ...string) (string, beads.Store) {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_MAIL", "")
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_NO_API", "1")
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_CITY_PATH", "")
	t.Setenv("GC_SESSION_ID", "")
	t.Setenv("GC_ALIAS", "")
	t.Setenv("GC_AGENT", "")
	t.Setenv("GC_TEMPLATE", "")
	t.Setenv("GC_SESSION_NAME", "")

	cityPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.gc): %v", err)
	}
	var tomlBuf strings.Builder
	tomlBuf.WriteString("[workspace]\nname = \"mail-ack-city\"\n\n[providers.claude]\nbase = \"builtin:claude\"\n")
	if confirmOn {
		tomlBuf.WriteString("\n[dispatch]\nconfirm = \"on\"\n")
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(tomlBuf.String()), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	writeBuiltinImportsFixture(t, cityPath, "core")
	for _, name := range agentNames {
		agentDir := filepath.Join(cityPath, "agents", name)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(agents/%s): %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "agent.toml"), []byte("provider = \"claude\"\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(agents/%s/agent.toml): %v", name, err)
		}
	}
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_CITY_PATH", cityPath)

	origCityFlag := cityFlag
	origRigFlag := rigFlag
	cityFlag = cityPath
	rigFlag = ""
	t.Cleanup(func() {
		cityFlag = origCityFlag
		rigFlag = origRigFlag
	})

	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(store) })
	return cityPath, store
}

func createTestSessionBead(t *testing.T, store beads.Store, alias, template, state, epoch, claimID string) beads.Bead {
	t.Helper()
	meta := map[string]string{
		"alias":              alias,
		"template":           template,
		"state":              state,
		"continuation_epoch": epoch,
		"provider":           "claude",
	}
	if claimID != "" {
		meta[beadmeta.CurrentClaimBeadIDMetadataKey] = claimID
	}
	b, err := store.Create(beads.Bead{
		Type:     session.BeadType,
		Title:    alias,
		Labels:   []string{session.LabelSession},
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("Create session %q: %v", alias, err)
	}
	if meta["session_name"] == "" {
		if err := store.SetMetadata(b.ID, "session_name", b.ID); err != nil {
			t.Fatalf("SetMetadata(session_name): %v", err)
		}
	}
	b, err = store.Get(b.ID)
	if err != nil {
		t.Fatalf("Get session %s: %v", b.ID, err)
	}
	return b
}

func makeHookRunTestChildScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gcLink := filepath.Join(dir, "gc")
	if err := os.Symlink(os.Args[0], gcLink); err != nil {
		t.Fatalf("Symlink(gc): %v", err)
	}
	scriptPath := filepath.Join(dir, "gc-hook-child.sh")
	script := fmt.Sprintf("#!/bin/sh\n%q \"$@\"\ncode=$?\nif [ -n \"${%s:-}\" ]; then\n  sleep 3\nfi\nexit $code\n", gcLink, testMailAckHookSleepEnv)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(child wrapper): %v", err)
	}
	return scriptPath
}

func readCityEventTypes(t *testing.T, cityPath string) []events.Event {
	t.Helper()
	path := filepath.Join(cityPath, ".gc", "events.jsonl")
	evs, err := events.ReadAll(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("events.ReadAll: %v", err)
	}
	return evs
}

func countMailAckedEvents(evs []events.Event, subject string) int {
	n := 0
	for _, ev := range evs {
		if ev.Type == "mail.acked" && (subject == "" || ev.Subject == subject) {
			n++
		}
	}
	return n
}

func TestMailAckPreviewCountedAndNotifyPriorityOrder(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker")
	readerSess := createTestSessionBead(t, store, "worker", "worker", "active", "7", "")
	mp := beadmail.New(store)

	// Seed 3 older ordinary unread mails, then 2 newer notify mails (notify1, notify2).
	// Rule 3: prompt block must preview unacked notify mail first, oldest first,
	// so notify1 and notify2 MUST appear ahead of ord2 and ord3.
	ord1, err := mp.Send("mayor", "worker", "ordinary 1", "body 1")
	if err != nil {
		t.Fatal(err)
	}
	ord2, err := mp.Send("mayor", "worker", "ordinary 2", "body 2")
	if err != nil {
		t.Fatal(err)
	}
	ord3, err := mp.Send("mayor", "worker", "ordinary 3", "body 3")
	if err != nil {
		t.Fatal(err)
	}
	notify1, err := mp.Send("mayor", "worker", "notify 1", "ruling 1")
	if err != nil {
		t.Fatal(err)
	}
	notify2, err := mp.Send("mayor", "worker", "notify 2", "ruling 2")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{notify1.ID, notify2.ID} {
		if err := store.SetMetadataBatch(id, map[string]string{
			"mail.notify":         "true",
			"mail.reader_session": readerSess.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}

	childScript := makeHookRunTestChildScript(t)
	origExec := hookRunExecutable
	hookRunExecutable = func() (string, error) { return childScript, nil }
	t.Cleanup(func() { hookRunExecutable = origExec })

	t.Setenv("GC_SESSION_ID", readerSess.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")

	var stdout, stderr bytes.Buffer
	code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{
		Timeout:         10 * time.Second,
		TimeoutExitCode: 0,
	}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdHookRun exit = %d, want 0; stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	// Both notify mails must be previewed ahead of ordinary mails, oldest first.
	posN1 := strings.Index(out, notify1.ID)
	posN2 := strings.Index(out, notify2.ID)
	posO1 := strings.Index(out, ord1.ID)
	if posN1 < 0 || posN2 < 0 || posO1 < 0 {
		t.Fatalf("expected notify1 (%s), notify2 (%s), ord1 (%s) previewed in stdout:\n%s\nstderr=%q", notify1.ID, notify2.ID, ord1.ID, out, stderr.String())
	}
	if posN1 >= posN2 || posN2 >= posO1 {
		t.Fatalf("expected order notify1 < notify2 < ord1, got positions %d, %d, %d in:\n%s", posN1, posN2, posO1, out)
	}
	if strings.Contains(out, ord2.ID) || strings.Contains(out, ord3.ID) {
		t.Fatalf("expected ord2 (%s) and ord3 (%s) to be counted only (not previewed), got:\n%s", ord2.ID, ord3.ID, out)
	}

	// Re-open store to observe commits written by the hook runner.
	store2, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store2) }()

	// Previewed mails (notify1, notify2, ord1) must be acked for incarnation 7.
	for _, id := range []string{notify1.ID, notify2.ID, ord1.ID} {
		b, err := store2.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got := b.Metadata["mail.ack_kind"]; got != "injected" {
			t.Errorf("previewed mail %s mail.ack_kind = %q, want %q", id, got, "injected")
		}
		if got := b.Metadata["mail.ack_session"]; got != readerSess.ID {
			t.Errorf("previewed mail %s mail.ack_session = %q, want %q", id, got, readerSess.ID)
		}
		if got := b.Metadata["mail.ack_incarnation"]; got != "7" {
			t.Errorf("previewed mail %s mail.ack_incarnation = %q, want %q", id, got, "7")
		}
		if got := strings.TrimSpace(b.Metadata["mail.ack_at"]); got == "" {
			t.Errorf("previewed mail %s missing mail.ack_at", id)
		}
	}

	// Counted-only mails (ord2, ord3) must NOT be acked.
	for _, id := range []string{ord2.ID, ord3.ID} {
		b, err := store2.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got := b.Metadata["mail.ack_at"]; got != "" {
			t.Errorf("counted-only mail %s unexpectedly acked: mail.ack_at=%q", id, got)
		}
		if got := b.Metadata["mail.ack_kind"]; got != "" {
			t.Errorf("counted-only mail %s unexpectedly acked: mail.ack_kind=%q", id, got)
		}
	}

	evs := readCityEventTypes(t, cityPath)
	for _, id := range []string{notify1.ID, notify2.ID, ord1.ID} {
		if n := countMailAckedEvents(evs, id); n != 1 {
			t.Errorf("mail.acked event count for previewed %s = %d, want 1", id, n)
		}
	}
	for _, id := range []string{ord2.ID, ord3.ID} {
		if n := countMailAckedEvents(evs, id); n != 0 {
			t.Errorf("mail.acked event count for counted-only %s = %d, want 0", id, n)
		}
	}
}

func TestMailAckHookKilledAtLimitAcknowledgesNothing(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	readerSess := createTestSessionBead(t, store, "worker", "worker", "active", "3", "")
	mp := beadmail.New(store)
	m, err := mp.Send("mayor", "worker", "urgent", "must not ack on timeout")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(m.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": readerSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	childScript := makeHookRunTestChildScript(t)
	origExec := hookRunExecutable
	hookRunExecutable = func() (string, error) { return childScript, nil }
	t.Cleanup(func() { hookRunExecutable = origExec })

	t.Setenv(testMailAckHookSleepEnv, "3000")
	t.Setenv("GC_SESSION_ID", readerSess.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")

	var stdout, stderr bytes.Buffer
	code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{
		Timeout:         250 * time.Millisecond,
		TimeoutExitCode: 0,
	}, nil, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdHookRun timeout exit = %d, want fail-open 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "timed out") {
		t.Fatalf("expected timeout diagnostic on stderr, got %q", stderr.String())
	}

	store2, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store2) }()

	b, err := store2.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Metadata["mail.ack_at"]; got != "" {
		t.Fatalf("timed-out hook must acknowledge nothing, got mail.ack_at=%q kind=%q", got, b.Metadata["mail.ack_kind"])
	}
	if n := countMailAckedEvents(readCityEventTypes(t, cityPath), m.ID); n != 0 {
		t.Fatalf("timed-out hook emitted %d mail.acked events, want 0", n)
	}

	// Prove non-vacuity: the exact same hook without timeout DOES acknowledge the mail.
	t.Setenv(testMailAckHookSleepEnv, "")
	stdout.Reset()
	stderr.Reset()
	code = cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{
		Timeout:         10 * time.Second,
		TimeoutExitCode: 0,
	}, nil, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), m.ID) {
		t.Fatalf("clean cmdHookRun code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	store3, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store3) }()
	b3, err := store3.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b3.Metadata["mail.ack_kind"] != "injected" || b3.Metadata["mail.ack_session"] != readerSess.ID || b3.Metadata["mail.ack_incarnation"] != "3" {
		t.Fatalf("clean cmdHookRun must ack previewed mail %s, got metadata=%v", m.ID, b3.Metadata)
	}
}

func TestMailAckReadRecipientVsNonRecipientAndFinality(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker", "clerk")
	workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "5", "")
	clerkSess := createTestSessionBead(t, store, "clerk", "clerk", "active", "2", "")
	mp := beadmail.New(store)
	m, err := mp.Send("mayor", "worker", "ruling", "please follow plan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(m.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": workerSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Non-recipient (clerk) runs `gc mail read <id>`: must print message
	//    via peek path, mark NOTHING read, write NO ack, emit NO mail.acked.
	t.Setenv("GC_SESSION_ID", clerkSess.ID)
	t.Setenv("GC_ALIAS", "clerk")
	t.Setenv("GC_AGENT", "clerk")
	var stdout, stderr bytes.Buffer
	code := cmdMailReadWithJSON([]string{m.ID}, false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("non-recipient cmdMailReadWithJSON exit = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Body:     please follow plan") {
		t.Fatalf("non-recipient read did not display message body:\n%s", stdout.String())
	}

	store2, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store2) }()

	gotMsg, err := beadmail.New(store2).Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotMsg.Read {
		t.Fatalf("non-recipient read marked message %s as read", m.ID)
	}
	gotBead, err := store2.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBead.Metadata["mail.ack_at"] != "" || gotBead.Metadata["mail.ack_kind"] != "" {
		t.Fatalf("non-recipient read wrote ack metadata: at=%q kind=%q", gotBead.Metadata["mail.ack_at"], gotBead.Metadata["mail.ack_kind"])
	}
	if n := countMailAckedEvents(readCityEventTypes(t, cityPath), m.ID); n != 0 {
		t.Fatalf("non-recipient read emitted %d mail.acked events, want 0", n)
	}

	// 2. Recipient (worker) runs `gc mail read <id>`: marks read + final "read" ack + mail.acked event.
	t.Setenv("GC_SESSION_ID", workerSess.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")
	stdout.Reset()
	stderr.Reset()
	code = cmdMailReadWithJSON([]string{m.ID}, false, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("recipient cmdMailReadWithJSON exit = %d, want 0; stderr=%q", code, stderr.String())
	}

	store3, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store3) }()

	gotMsg, err = beadmail.New(store3).Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !gotMsg.Read {
		t.Fatalf("recipient read did not mark message %s as read", m.ID)
	}
	gotBead, err = store3.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBead.Metadata["mail.ack_kind"] != "read" || gotBead.Metadata["mail.ack_session"] != workerSess.ID || gotBead.Metadata["mail.ack_incarnation"] != "5" || gotBead.Metadata["mail.ack_at"] == "" {
		t.Fatalf("recipient read ack metadata = %v, want kind=read session=%s inc=5 with timestamp", gotBead.Metadata, workerSess.ID)
	}
	if n := countMailAckedEvents(readCityEventTypes(t, cityPath), m.ID); n != 1 {
		t.Fatalf("recipient read emitted %d mail.acked events, want 1", n)
	}

	// 3. A read mail is not shown again by `gc mail check --inject`.
	stdout.Reset()
	stderr.Reset()
	code = cmdMailCheckWithFormat(nil, true, "", &stdout, &stderr)
	if code != 0 {
		t.Fatalf("post-read check exit = %d, want 0", code)
	}
	if strings.Contains(stdout.String(), m.ID) {
		t.Fatalf("read mail %s was shown again in check --inject:\n%s", m.ID, stdout.String())
	}
}

// TestMailStaysListedUntilItsRecipientReadsIt pins that gc mail read by a session
// the mail is not for, its sender above all, takes it from nobody's inbox and
// withdraws no reminder. A sender runs it to see that a mail whose nudge failed is
// stored.
func TestMailStaysListedUntilItsRecipientReadsIt(t *testing.T) {
	reads := func(cityPath, id string) (n int) {
		for _, ev := range readCityEventTypes(t, cityPath) {
			if ev.Type == events.MailRead && ev.Subject == id {
				n++
			}
		}
		return n
	}
	for _, confirmOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirmOn), func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, confirmOn, "sender", "reader", "clerk")
			sender := createTestSessionBead(t, store, "sender", "sender", "asleep", "1", "")
			reader := createTestSessionBead(t, store, "reader", "reader", "asleep", "1", "")
			clerk := createTestSessionBead(t, store, "clerk", "clerk", "asleep", "1", "")
			if err := store.SetMetadata(reader.ID, "session_name", "reader-runtime"); err != nil {
				t.Fatal(err)
			}

			asMailTestSession(t, sender)
			id := strings.Fields(mustRunMailTestCommand(t, "mail", "send", "reader", "-s", "ruling", "-m", "go on", "--notify"))[2]
			// The last has a session's names and no session record that can be found.
			unknown := beads.Bead{ID: "gc-999", Title: "unknown", Metadata: map[string]string{"alias": "unknown"}}
			for _, other := range []beads.Bead{sender, clerk, unknown} {
				asMailTestSession(t, other)
				stdout, stderr, code := runMailTestCommand("mail", "read", id)
				if code != 0 || !strings.Contains(stdout, "Body:     go on") {
					t.Fatalf("%s: gc mail read = %d; stdout=%q stderr=%q", other.Title, code, stdout, stderr)
				}
				if want := "gc mail read: " + id + " stays unread: it is for reader, not for you\n"; !strings.HasSuffix(stderr, want) {
					t.Fatalf("%s: stderr = %q, want %q", other.Title, stderr, want)
				}
			}
			if n := reads(cityPath, id); n != 0 {
				t.Fatalf("%d mail.read events before the recipient read the mail, want none", n)
			}
			forPerson, err := beadmail.New(store).Send("sender", "human", "", "for a person")
			if err != nil {
				t.Fatal(err)
			}
			mustRunMailTestCommand(t, "mail", "read", forPerson.ID) // still as unknown
			asPerson(t)
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, forPerson.ID) {
				t.Fatalf("the person's inbox = %q, want mail %s in it", inbox, forPerson.ID)
			}
			mustRunMailTestCommand(t, "mail", "read", forPerson.ID)
			if n := reads(cityPath, forPerson.ID); n != 1 {
				t.Fatalf("%d mail.read events of the person's own read, want 1", n)
			}

			asMailTestSession(t, reader)
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, id) {
				t.Fatalf("the recipient's inbox = %q, want mail %s in it", inbox, id)
			}
			target, err := resolveNudgeTarget("reader", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			claimed, err := claimHookNudgesForTarget(cityPath, target, time.Now())
			if err != nil || len(claimed) != 1 {
				t.Fatalf("the recipient's prompt claims %+v, %v; want the reminder", claimed, err)
			}
			if reason, blocked, err := blockedQueuedMailNudgeReason(beadmail.New(openMailTestStore(t, cityPath)), claimed[0]); err != nil || blocked {
				t.Fatalf("the reminder is withdrawn: %s, %v", reason, err)
			}

			if _, stderr, code := runMailTestCommand("mail", "read", id); code != 0 || strings.Contains(stderr, "stays unread") {
				t.Fatalf("the recipient's gc mail read = %d, stderr=%q", code, stderr)
			}
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); strings.Contains(inbox, id) || reads(cityPath, id) != 1 {
				t.Fatalf("after the recipient read it: inbox=%q, %d mail.read events; want it gone with one", inbox, reads(cityPath, id))
			}

			// gc mail inbox lists mail that is stored under the session's runtime
			// name too, so reading it marks it.
			named, err := beadmail.New(store).Send("sender", "reader-runtime", "", "by runtime name")
			if err != nil {
				t.Fatal(err)
			}
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, named.ID) {
				t.Fatalf("the recipient's inbox = %q, want mail %s in it", inbox, named.ID)
			}
			mustRunMailTestCommand(t, "mail", "read", named.ID)
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); strings.Contains(inbox, named.ID) {
				t.Fatalf("mail %s is listed after its recipient read it: %q", named.ID, inbox)
			}
		})
	}

	// A person at a terminal has no session, and marks what they read as before.
	_, store := setupMailAckTestCity(t, false, "reader")
	createTestSessionBead(t, store, "reader", "reader", "asleep", "1", "")
	m, err := beadmail.New(store).Send("human", "reader", "", "hello")
	if err != nil {
		t.Fatal(err)
	}
	mustRunMailTestCommand(t, "mail", "read", m.ID)
	if inbox := mustRunMailTestCommand(t, "mail", "inbox", "reader"); strings.Contains(inbox, m.ID) {
		t.Fatalf("inbox = %q, want mail %s read by the person", inbox, m.ID)
	}
}

// TestMailReadGoesByOneIdentity pins that gc mail read takes the caller for the
// session its environment names first, as gc mail inbox does. A name further
// down can be another session's by now, and proves no ownership of its mail.
func TestMailReadGoesByOneIdentity(t *testing.T) {
	const seat = "\n[[named_session]]\ntemplate = \"desk\"\n"
	for _, confirmOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirmOn), func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, confirmOn, "caller", "slot", "desk")
			appendToMailTestCityConfig(t, cityPath, seat)
			session := func(alias, template, runtimeName string) beads.Bead {
				b := createTestSessionBead(t, store, alias, template, "asleep", "1", "")
				if err := store.SetMetadata(b.ID, "session_name", runtimeName); err != nil {
					t.Fatal(err)
				}
				return b
			}
			session("", "caller", "caller-runtime")
			session("", "caller", "twin")
			session("", "caller", "twin")
			slot := session("slot", "slot", "slot-runtime")
			numbered := session("", "caller", "human")
			posing := session("posing", "caller", slot.ID)

			for _, tt := range []struct {
				name                 string
				sessionID, alias, as string // GC_SESSION_ID, GC_ALIAS, GC_AGENT
				to, toSession        string
			}{
				{"another session's alias", "caller-runtime", "slot", "caller", "slot", ""},
				{"another session's alias behind a name two share", "twin", "slot", "caller", "slot", ""},
				{"the person's name as runtime name", numbered.ID, "", "human", "human", ""},
				{"the person's name and no record", "gc-999", "human", "human", "human", ""},
				{"the ID of the recipient's session as runtime name", posing.ID, "posing", "posing", "slot", slot.ID},
			} {
				for _, flags := range [][]string{nil, {"--json"}} {
					t.Run(strings.Join(append([]string{tt.name}, flags...), " "), func(t *testing.T) {
						m, err := beadmail.New(store).Send("caller", tt.to, "", "go on")
						if err != nil {
							t.Fatal(err)
						}
						if tt.toSession != "" {
							if err := store.SetMetadata(m.ID, mail.ToSessionIDMetadataKey, tt.toSession); err != nil {
								t.Fatal(err)
							}
						}
						t.Setenv("GC_SESSION_ID", tt.sessionID)
						t.Setenv("GC_ALIAS", tt.alias)
						t.Setenv("GC_AGENT", tt.as)
						stdout, stderr, code := runMailTestCommand(append([]string{"mail", "read", m.ID}, flags...)...)
						if code != 0 || !strings.Contains(stdout, "go on") || !strings.Contains(stderr, m.ID+" stays unread: it is for "+tt.to) {
							t.Errorf("gc mail read = %d; stdout=%q stderr=%q; want it shown and left unread", code, stdout, stderr)
						}
						asPerson(t)
						if inbox := mustRunMailTestCommand(t, "mail", "inbox", tt.to); !strings.Contains(inbox, m.ID) {
							t.Errorf("the inbox of %s = %q, want mail %s in it", tt.to, inbox, m.ID)
						}
						assertNotAcked(t, store, m.ID)
					})
				}
			}
		})
	}

	// A configured seat has mail before its first session has a record, and a name
	// further down does not take its place.
	cityPath, store := setupMailAckTestCity(t, false, "desk", "slot")
	appendToMailTestCityConfig(t, cityPath, seat)
	createTestSessionBead(t, store, "slot", "slot", "asleep", "1", "")
	m, err := beadmail.New(store).Send("human", "desk", "", "hello")
	if err != nil {
		t.Fatal(err)
	}
	forSlot, err := beadmail.New(store).Send("human", "slot", "", "hello")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_ALIAS", "desk")
	t.Setenv("GC_AGENT", "slot")
	mustRunMailTestCommand(t, "mail", "read", forSlot.ID)
	assertNotAcked(t, store, forSlot.ID)
	if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, m.ID) {
		t.Fatalf("the seat's inbox = %q, want mail %s in it", inbox, m.ID)
	}
	mustRunMailTestCommand(t, "mail", "read", m.ID)
	if inbox := mustRunMailTestCommand(t, "mail", "inbox"); strings.Contains(inbox, m.ID) {
		t.Fatalf("mail %s is listed after its seat read it: %q", m.ID, inbox)
	}
}

// TestMailReadOfAnUnprovedOwnerMarksNothing pins that a session's gc mail read
// marks nothing when it cannot be told whose the mail is. One look at the mail,
// at the city's store or at its configuration can fail and the next succeed, and
// the sender's read would then take the mail from its recipient's inbox. The
// recipient itself is not told that the mail is somebody else's.
func TestMailReadOfAnUnprovedOwnerMarksNothing(t *testing.T) {
	const unproved = " stays unread: whether it is for you cannot be told (read it again later; if it is yours, gc mail mark-read "
	for _, tt := range []struct {
		name string
		// breaks makes a look fail for the mail id, in a city at cityPath.
		breaks func(t *testing.T, cityPath, id string)
		code   int
		stderr string
		lasts  bool // reading it again later ends the same
	}{
		{"no session can be read", func(t *testing.T, _, id string) {
			wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
				result.Store = onlyRecordStore{Store: result.Store, id: id}
				return result, err
			})
		}, 0, unproved, false},
		{"the first look at the mail fails", func(t *testing.T, _, id string) {
			looks := 0
			wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
				result.Store = firstLookFailsStore{Store: result.Store, id: id, looks: &looks}
				return result, err
			})
		}, 1, "gc mail read: beadmail get: the store is busy\n", false},
		{"the store opens once", func(t *testing.T, _, _ string) {
			openStoreOnceForTest(t)
		}, 0, unproved, false},
		{"the configuration is damaged", func(t *testing.T, cityPath, _ string) {
			appendToMailTestCityConfig(t, cityPath, "\n[[agent]]\nname = 42\n")
		}, 0, unproved, true},
	} {
		for i := range 4 {
			confirmOn, caller := i%2 == 1, []string{"sender", "reader"}[i/2]
			t.Run(fmt.Sprintf("%s, %s, confirm=%t", tt.name, caller, confirmOn), func(t *testing.T) {
				cityPath, store := setupMailAckTestCity(t, confirmOn, "sender", "reader")
				callers := map[string]beads.Bead{}
				for _, alias := range []string{"sender", "reader"} {
					callers[alias] = createTestSessionBead(t, store, alias, alias, "asleep", "1", "")
				}
				m, err := beadmail.New(store).Send("sender", "reader", "ruling", "go on")
				if err != nil {
					t.Fatal(err)
				}
				asMailTestSession(t, callers[caller])
				tt.breaks(t, cityPath, m.ID)
				stdout, stderr, code := runMailTestCommand("mail", "read", m.ID)
				if code != tt.code || !strings.Contains(stderr, tt.stderr) || strings.Contains(stdout, "go on") != (code == 0) {
					t.Errorf("gc mail read = %d; stdout=%q stderr=%q; want %d, and %q", code, stdout, stderr, tt.code, tt.stderr)
				}
				assertNotAcked(t, store, m.ID)
				for _, ev := range readCityEventTypes(t, cityPath) {
					if ev.Type == events.MailRead {
						t.Errorf("a mail.read event of %s, want none", ev.Subject)
					}
				}
				if !tt.lasts {
					return
				}
				mustRunMailTestCommand(t, "mail", "mark-read", m.ID)
				if b, err := store.Get(m.ID); err != nil || !beadmail.IsRead(b) {
					t.Errorf("mail %s is read=%t, %v after the command that the line names; want it read", m.ID, beadmail.IsRead(b), err)
				}
			})
		}
	}

	// An ID can be another record's. The read marked that one.
	_, store := setupMailAckTestCity(t, false, "sender")
	sender := createTestSessionBead(t, store, "sender", "sender", "asleep", "1", "")
	asMailTestSession(t, sender)
	if stdout, stderr, code := runMailTestCommand("mail", "read", sender.ID); code != 1 || stdout != "" || !strings.HasSuffix(stderr, "not message\n") {
		t.Errorf("gc mail read of a session's ID = %d; stdout=%q stderr=%q; want it refused", code, stdout, stderr)
	}
	assertNotAcked(t, store, sender.ID)
}

// TestMailReadNamesACommandThatMarksTheMail pins that the command gc mail read
// prints for marking by hand works as it stands: it goes to the city or the rig
// that the read was told to use, from outside any city.
func TestMailReadNamesACommandThatMarksTheMail(t *testing.T) {
	damaged := func(t *testing.T, cityPath, _ string) {
		appendToMailTestCityConfig(t, cityPath, "\n[[agent]]\nname = 42\n")
	}
	noSessionReadable := func(t *testing.T, _, id string) {
		wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
			result.Store = onlyRecordStore{Store: result.Store, id: id}
			return result, err
		})
	}
	for _, tt := range []struct {
		name      string
		selection func(city, rig string) []string
		breaks    func(t *testing.T, cityPath, id string)
	}{
		{"--city", func(city, _ string) []string { return []string{"--city", city} }, damaged},
		{"--rig", func(_, rig string) []string { return []string{"--rig", rig} }, noSessionReadable},
		{"--city and --rig", func(city, rig string) []string { return []string{"--city", city, "--rig", rig} }, damaged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, false, "reader")
			t.Setenv("GC_HOME", t.TempDir())
			dir := t.TempDir()
			city, rig := filepath.Join(dir, "the city's own"), filepath.Join(dir, "far rig")
			if err := os.Symlink(cityPath, city); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(rig, 0o755); err != nil {
				t.Fatal(err)
			}
			appendToMailTestCityConfig(t, cityPath, "\n[[rigs]]\nname = \"far\"\n")
			site := fmt.Sprintf("[[rig]]\nname = \"far\"\npath = %q\n", rig)
			if err := os.WriteFile(filepath.Join(cityPath, ".gc", "site.toml"), []byte(site), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := supervisor.NewRegistry(supervisor.RegistryPath()).Register(cityPath, "mail-ack-city"); err != nil {
				t.Fatal(err)
			}
			reader := createTestSessionBead(t, store, "reader", "reader", "asleep", "1", "")
			m, err := beadmail.New(store).Send("human", "reader", "ruling", "go on")
			if err != nil {
				t.Fatal(err)
			}
			asMailTestSession(t, reader)
			leaveMailTestCity(t)
			tt.breaks(t, cityPath, m.ID)

			stdout, stderr, code := runMailTestCommand(append(tt.selection(city, rig), "mail", "read", m.ID)...)
			_, rest, _ := strings.Cut(stderr, "; if it is yours, ")
			command, _, found := strings.Cut(rest, " marks it)")
			if code != 0 || !strings.Contains(stdout, "go on") || !found {
				t.Fatalf("gc mail read = %d; stdout=%q stderr=%q; want it shown, and a command that marks it", code, stdout, stderr)
			}
			assertNotAcked(t, store, m.ID)

			args, isGC := strings.CutPrefix(command, "gc ")
			if !isGC {
				t.Fatalf("the printed command is %q, want one of gc", command)
			}
			if stdout, stderr, code := runMailTestCommand(shellquote.Split(args)...); code != 0 {
				t.Errorf("%s = %d; stdout=%q stderr=%q; want the mail marked", command, code, stdout, stderr)
			}
			if b, err := store.Get(m.ID); err != nil || !beadmail.IsRead(b) {
				t.Errorf("mail %s is read=%t, %v after %s; want it read", m.ID, beadmail.IsRead(b), err, command)
			}
		})
	}
}

// leaveMailTestCity takes the caller out of the test's city: no flag and no
// variable names one, and the working directory is in none.
func leaveMailTestCity(t *testing.T) {
	t.Helper()
	cityFlag = ""
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_CITY_PATH", "")
	t.Chdir(t.TempDir())
}

// TestMailReadOfAPersonNeedsNoStore pins that a person's own mail is marked while
// the store that keeps its acknowledgement cannot be opened, and that a session's
// mail is not.
func TestMailReadOfAPersonNeedsNoStore(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "reader")
	createTestSessionBead(t, store, "reader", "reader", "asleep", "1", "")
	for to, marks := range map[string]bool{"human": true, "reader": false} {
		t.Run(to, func(t *testing.T) {
			m, err := beadmail.New(store).Send("reader", to, "", "go on")
			if err != nil {
				t.Fatal(err)
			}
			openStoreOnceForTest(t)
			stdout, stderr, code := runMailTestCommand("mail", "read", m.ID)
			if code != 0 || !strings.Contains(stdout, "go on") || strings.Contains(stderr, m.ID+" stays unread: it is for reader, not for you") == marks {
				t.Errorf("gc mail read = %d; stdout=%q stderr=%q; want it marked: %t", code, stdout, stderr, marks)
			}
			if b, err := store.Get(m.ID); err != nil || beadmail.IsRead(b) != marks {
				t.Errorf("mail to %s is read=%t, %v; want %t", to, beadmail.IsRead(b), err, marks)
			}
		})
	}
}

// openStoreOnceForTest lets gc open one store from here on and no second.
func openStoreOnceForTest(t *testing.T) {
	t.Helper()
	opens := 0
	wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
		if opens++; opens > 1 {
			return beads.StoreOpenResult{}, errors.New("the store is busy")
		}
		return result, err
	})
}

// onlyRecordStore can read the record id and no other.
type onlyRecordStore struct {
	beads.Store
	id string
}

func (s onlyRecordStore) Get(id string) (beads.Bead, error) {
	if id != s.id {
		return beads.Bead{}, errors.New("the store is busy")
	}
	return s.Store.Get(id)
}

func (s onlyRecordStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, errors.New("the store is busy")
}

// wrapScopeStoresForTest puts wrap around every store gc opens from here on.
func wrapScopeStoresForTest(t *testing.T, wrap func(beads.StoreOpenResult, error) (beads.StoreOpenResult, error)) {
	t.Helper()
	open := openScopeStore
	t.Cleanup(func() { openScopeStore = open })
	openScopeStore = func(ctx context.Context, opts beads.StoreOpenOptions) (beads.StoreOpenResult, error) {
		return wrap(open(ctx, opts))
	}
}

// firstLookFailsStore cannot read the record id the first time it is asked.
type firstLookFailsStore struct {
	beads.Store
	id    string
	looks *int
}

func (s firstLookFailsStore) Get(id string) (beads.Bead, error) {
	if id == s.id {
		if *s.looks++; *s.looks == 1 {
			return beads.Bead{}, errors.New("the store is busy")
		}
	}
	return s.Store.Get(id)
}

// TestMailReadThroughAMailScriptIsTheRecipientsToMark pins the same rule for a
// mail provider that is a script and keeps the mail itself. A script without the
// get operation shows a mail only by reading it, so there the read stays one. A
// get that fails is another matter, and so is a city that was named and not found.
func TestMailReadThroughAMailScriptIsTheRecipientsToMark(t *testing.T) {
	const script = `#!/bin/sh
dir=${0%/*}
case "$1" in
  get) . "$dir/get" ;;
  read) echo "$2" >>"$dir/marked" ;;
  *) exit 2 ;;
esac
printf '{"id":"%s","from":"sender","to":"%s","body":"go on"}\n' "$2" "$(cat "$dir/to")"
`
	const (
		notForYou = "gc mail read: 7 stays unread: it is for reader, not for you\n"
		unproved  = "gc mail read: 7 stays unread: whether it is for you cannot be told (read it again later; if it is yours, gc mail mark-read 7 marks it): "
	)
	outside := leaveMailTestCity
	for _, tt := range []struct {
		name, session string // whose GC_SESSION_ID the caller has: an alias, or a name without a record
		alias         string // GC_ALIAS and GC_AGENT
		to            string
		get           string             // what the script does first at a get
		leave         func(t *testing.T) // takes the caller out of the city
		flags         []string
		marks         bool
		code          int
		stderr        string // the whole of it, or how it begins when no line end closes it
	}{
		{name: "its sender", session: "sender", alias: "sender", to: "reader", stderr: notForYou},
		{name: "its sender, without get", session: "sender", alias: "sender", to: "reader", get: "exit 2", marks: true},
		{name: "its sender, with a get that answers nothing", session: "sender", alias: "sender", to: "reader", get: "exit 0", marks: true},
		{name: "its sender, with a get that fails as an unknown operation does", session: "sender", alias: "sender", to: "reader", get: "echo 'no answer' >&2; exit 2", code: 1, stderr: "gc mail read: exec mail provider "},
		{name: "its recipient", session: "reader", alias: "reader", to: "reader", marks: true},
		{name: "its recipient, whose ID has no record", session: "gc-999", alias: "reader", to: "reader", marks: true},
		{name: "its recipient, of whom the city knows nothing", session: "gc-999", alias: "guest", to: "guest", marks: true},
		{name: "its recipient, outside a city", session: "gc-999", alias: "guest", to: "guest", leave: outside, marks: true},
		{name: "somebody else, outside a city", session: "gc-999", alias: "guest", to: "reader", leave: outside, stderr: notForYou},
		{name: "a session that carries another's alias, in a city --city does not find", session: "", alias: "reader", to: "reader", flags: []string{"--city", "/no/such/city"}, stderr: strings.Replace(unproved, "gc mail mark-read", "gc --city /no/such/city mail mark-read", 1) + "not a city directory: "},
		{name: "a session that carries another's alias, in a city GC_CITY does not find", session: "", alias: "reader", to: "reader", leave: func(t *testing.T) {
			outside(t)
			t.Setenv("GC_CITY", "/no/such/city")
		}, stderr: unproved + "not in a city directory "},
		{name: "its recipient, with a remote city that a flag chooses", session: "reader", alias: "reader", to: "reader", leave: func(t *testing.T) {
			outside(t)
			t.Setenv("GC_NO_API", "")
		}, flags: []string{"--city-url", "https://box:9443", "--city-name", "far"}, stderr: unproved + "this command does not support a remote city "},
		{name: "a session without an alias that carries another's", session: "", alias: "reader", to: "reader", stderr: notForYou},
		{name: "a session called human", session: "gc-999", alias: "human", to: "human", stderr: "gc mail read: 7 stays unread: it is for human, not for you\n"},
		{name: "a session called human, outside a city", session: "gc-999", alias: "human", to: "human", leave: outside, stderr: "gc mail read: 7 stays unread: it is for human, not for you\n"},
		{name: "a mail for nobody", session: "reader", alias: "reader", stderr: "gc mail read: 7 stays unread: it names no recipient (if it is yours, gc mail mark-read 7 marks it)\n"},
		{name: "a person", session: "person", to: "reader", marks: true},
	} {
		// The switch is about acknowledgements in the city's store, which a script
		// does without.
		for _, confirmOn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s confirm=%t", tt.name, confirmOn), func(t *testing.T) {
				_, store := setupMailAckTestCity(t, confirmOn, "sender", "reader")
				ids := map[string]string{"person": ""}
				for _, alias := range []string{"sender", "reader", ""} {
					ids[alias] = createTestSessionBead(t, store, alias, "sender", "asleep", "1", "").ID
				}
				dir := t.TempDir()
				for name, text := range map[string]string{"mail": script, "to": tt.to, "get": tt.get} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("GC_MAIL", "exec:"+filepath.Join(dir, "mail"))
				id, known := ids[tt.session]
				if !known {
					id = tt.session
				}
				t.Setenv("GC_SESSION_ID", id)
				t.Setenv("GC_ALIAS", tt.alias)
				t.Setenv("GC_AGENT", tt.alias)
				if tt.leave != nil {
					tt.leave(t)
				}
				stdout, stderr, code := runMailTestCommand(append([]string{"mail", "read", "7"}, tt.flags...)...)
				said := stderr == tt.stderr || tt.stderr != "" && !strings.HasSuffix(tt.stderr, "\n") && strings.HasPrefix(stderr, tt.stderr)
				if code != tt.code || strings.Contains(stdout, "go on") != (code == 0) || !said {
					t.Errorf("gc mail read = %d; stdout=%q stderr=%q; want %d and %q", code, stdout, stderr, tt.code, tt.stderr)
				}
				marked, err := os.ReadFile(filepath.Join(dir, "marked"))
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if want := map[bool]string{true: "7\n"}[tt.marks]; string(marked) != want {
					t.Errorf("the script marked %q, want %q", marked, want)
				}
			})
		}
	}
}

// TestMailReadGoesByALowerNameOnlyAfterEveryLook pins that a session is not taken
// for another one because a look at its own seat failed. The caller has the name
// of a configured seat without a record, and behind it a name that is another
// session's by now. Each look at the city's store fails in turn, and then the
// second load of its configuration.
func TestMailReadGoesByALowerNameOnlyAfterEveryLook(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, false, "desk", "slot")
	appendToMailTestCityConfig(t, cityPath, "\n[[named_session]]\ntemplate = \"desk\"\n")
	createTestSessionBead(t, store, "slot", "slot", "asleep", "1", "")
	t.Setenv("GC_MAIL", "exec:the test asks the provider itself")
	t.Setenv("GC_SESSION_ID", "gc-999")
	t.Setenv("GC_ALIAS", "desk")
	t.Setenv("GC_AGENT", "slot")
	mp := mail.NewFake()

	// read reports whether the caller's read goes on to mark a mail to that address.
	read := func(t *testing.T, to string) (marks bool, stderr string) {
		t.Helper()
		m, err := mp.Send("sender", to, "", "go on")
		if err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		code, answered := tryMailReadForCaller(mp, events.Discard, []string{m.ID}, false, &out, &errOut)
		if code != 0 || answered && !strings.Contains(out.String(), "go on") {
			t.Errorf("the read of a mail to %s = %d; stdout=%q stderr=%q; want it shown", to, code, out.String(), errOut.String())
		}
		return !answered, errOut.String()
	}
	for to, own := range map[string]bool{"desk": true, "slot": false} {
		t.Run("a mail for "+to, func(t *testing.T) {
			looks, fails := 0, 0
			wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
				result.Store = failingLookStore{Store: result.Store, look: func() error {
					if looks++; looks == fails {
						return errors.New("the store is busy")
					}
					return nil
				}}
				return result, err
			})
			for fails = 1; ; fails++ {
				looks = 0
				marks, stderr := read(t, to)
				if looks < fails {
					if marks != own || strings.Contains(stderr, "it is for "+to+", not for you") == own {
						t.Errorf("no look failed: marked=%t stderr=%q; want it marked: %t", marks, stderr, own)
					}
					break
				}
				if marks && !own || !marks && own && !strings.Contains(stderr, "cannot be told") {
					t.Errorf("look %d failed: marked=%t stderr=%q; want no mail of another's marked, and the seat not told that its own is", fails, marks, stderr)
				}
			}
			if fails < 3 {
				t.Errorf("%d looks at the store, want several to fail in turn", fails-1)
			}
		})
	}

	t.Run("the configuration loads once", func(t *testing.T) {
		opens := 0
		wrapScopeStoresForTest(t, func(result beads.StoreOpenResult, err error) (beads.StoreOpenResult, error) {
			opens++
			appendToMailTestCityConfig(t, cityPath, "\n[[agent]]\nname = 42\n")
			return result, err
		})
		if marks, stderr := read(t, "slot"); marks || opens != 1 {
			t.Errorf("a mail for slot: marked=%t after %d opened stores, stderr=%q; want it left unread after one", marks, opens, stderr)
		}
	})
}

// failingLookStore asks look before each read of a record or of a list.
type failingLookStore struct {
	beads.Store
	look func() error
}

func (s failingLookStore) Get(id string) (beads.Bead, error) {
	if err := s.look(); err != nil {
		return beads.Bead{}, err
	}
	return s.Store.Get(id)
}

func (s failingLookStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if err := s.look(); err != nil {
		return nil, err
	}
	return s.Store.List(q)
}

// TestMailReadUnderAFormerNameOfTwoSessions pins which mail a session marks when
// another has its former name now. The mail to the name is for both; the mail to
// the other session's ID is for that session alone, although gc mail inbox lists
// it for the first one too while confirmation is off.
func TestMailReadUnderAFormerNameOfTwoSessions(t *testing.T) {
	for _, confirmOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirm=%t", confirmOn), func(t *testing.T) {
			_, store := setupMailAckTestCity(t, confirmOn, "sky", "cloud")
			sky := createTestSessionBead(t, store, "sky", "sky", "asleep", "1", "")
			if err := store.SetMetadata(sky.ID, "alias_history", "cloud"); err != nil {
				t.Fatal(err)
			}
			cloud := createTestSessionBead(t, store, "cloud", "cloud", "asleep", "1", "")
			send := func(to string) string {
				m, err := beadmail.New(store).Send("human", to, "", "go on")
				if err != nil {
					t.Fatal(err)
				}
				return m.ID
			}
			toName, toID := send("cloud"), send(cloud.ID)

			asMailTestSession(t, sky)
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, toName) || strings.Contains(inbox, toID) == confirmOn {
				t.Fatalf("inbox under the former name = %q, want %s, and %s with confirmation off", inbox, toName, toID)
			}
			for id, stays := range map[string]bool{toName: false, toID: true} {
				if stdout, stderr, code := runMailTestCommand("mail", "read", id); code != 0 || !strings.Contains(stdout, "go on") || strings.Contains(stderr, "stays unread") != stays {
					t.Errorf("gc mail read %s = %d; stdout=%q stderr=%q; want it left unread: %t", id, code, stdout, stderr, stays)
				}
			}
			assertNotAcked(t, store, toID)
			asMailTestSession(t, cloud)
			if inbox := mustRunMailTestCommand(t, "mail", "inbox"); strings.Contains(inbox, toName) || !strings.Contains(inbox, toID) {
				t.Errorf("inbox of the session that has the name = %q, want %s and not %s", inbox, toID, toName)
			}
		})
	}
}

func appendToMailTestCityConfig(t *testing.T, cityPath, text string) {
	t.Helper()
	path := filepath.Join(cityPath, "city.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, text...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertNotAcked(t *testing.T, store beads.Store, id string) {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if beadmail.IsRead(b) || b.Metadata[mailAckAtMetadataKey] != "" {
		t.Errorf("mail %s for %s is read=%t, acknowledged by %q; want neither", id, b.Assignee, beadmail.IsRead(b), b.Metadata[mailAckSessionMetadataKey])
	}
}

// TestMailAckOfAPromptIsTheRecipientsAlone pins the same for the mail a prompt
// shows. A session's runtime name can be the person's address or another
// session's ID, and its prompt acknowledges the mail of neither.
func TestMailAckOfAPromptIsTheRecipientsAlone(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker", "slot")
	slot := createTestSessionBead(t, store, "slot", "slot", "active", "1", "")
	for _, tt := range []struct{ name, runtimeName, to, toSession string }{
		{"the person's address", "human", "human", ""},
		{"another session's ID", slot.ID, slot.ID, slot.ID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			worker := createTestSessionBead(t, store, "worker-"+tt.to, "worker", "active", "7", "")
			if err := store.SetMetadata(worker.ID, "session_name", tt.runtimeName); err != nil {
				t.Fatal(err)
			}
			m, err := beadmail.New(store).Send("slot", tt.to, "", "hello")
			if err != nil {
				t.Fatal(err)
			}
			if tt.toSession != "" {
				if err := store.SetMetadataBatch(m.ID, map[string]string{mail.ToSessionIDMetadataKey: tt.toSession}); err != nil {
					t.Fatal(err)
				}
				m.ToSessionID = tt.toSession
			}
			asMailTestSession(t, worker)
			list := filepath.Join(t.TempDir(), "shown.json")
			t.Setenv(hookMailAckFileEnv, list)
			recordHookMailAckCandidates([]mail.Message{m})
			if data, err := os.ReadFile(list); !os.IsNotExist(err) {
				t.Errorf("the prompt's list = %s, %v; want none", data, err)
			}
			data, err := json.Marshal(hookMailAckManifest{CityPath: cityPath, SessionID: worker.ID, Incarnation: "7", MessageIDs: []string{m.ID}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(list, data, 0o600); err != nil {
				t.Fatal(err)
			}
			(&hookRunMailAckPlan{path: list}).Commit()
			assertNotAcked(t, store, m.ID)
		})
	}
}

func TestMailAckHandoffAfterPreviewPutsMailInFlightForNextIncarnation(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "7", "")
	mp := beadmail.New(store)
	m, err := mp.Send("mayor", "worker", "ruling", "handoff test body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(m.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": workerSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	childScript := makeHookRunTestChildScript(t)
	origExec := hookRunExecutable
	hookRunExecutable = func() (string, error) { return childScript, nil }
	t.Cleanup(func() { hookRunExecutable = origExec })

	t.Setenv("GC_SESSION_ID", workerSess.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")

	// Incarnation 7 previews the mail.
	var stdout, stderr bytes.Buffer
	if code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{Timeout: 10 * time.Second}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("incarnation 7 hook run failed (%d): %s", code, stderr.String())
	}

	// Verify status says acked (shown to incarnation 7, not read).
	stdout.Reset()
	stderr.Reset()
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "status", m.ID})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail status (inc 7) failed: %v; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "acked") || !strings.Contains(stdout.String(), "incarnation 7") {
		t.Fatalf("status after inc 7 preview = %q, want acked with incarnation 7", stdout.String())
	}

	// Simulate handoff: continuation_epoch increments to 8 while mail stays unread.
	store2, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store2.SetMetadata(workerSess.ID, "continuation_epoch", "8"); err != nil {
		t.Fatal(err)
	}
	_ = closeBeadStoreHandle(store2)

	// Now mail must be in_flight again for incarnation 8, keeping incarnation 7's attempt.
	stdout.Reset()
	stderr.Reset()
	root = newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "status", m.ID})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail status (inc 8) failed: %v; stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "in_flight") {
		t.Fatalf("status after handoff to inc 8 = %q, want in_flight", stdout.String())
	}

	// Next prompt in incarnation 8 still shows the unread mail and updates ack to incarnation 8,
	// while retaining incarnation 7 in mail.attempts.
	stdout.Reset()
	stderr.Reset()
	if code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{Timeout: 10 * time.Second}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("incarnation 8 hook run failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), m.ID) {
		t.Fatalf("unread mail %s was hidden after handoff to inc 8:\n%s", m.ID, stdout.String())
	}

	store3, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store3) }()
	b, err := store3.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Metadata["mail.ack_incarnation"] != "8" {
		t.Fatalf("mail.ack_incarnation = %q, want 8", b.Metadata["mail.ack_incarnation"])
	}
	if !strings.Contains(b.Metadata["mail.attempts"], `"7"`) || !strings.Contains(b.Metadata["mail.attempts"], `"8"`) {
		t.Fatalf("mail.attempts = %q, want both incarnation 7 and 8 retained", b.Metadata["mail.attempts"])
	}
}

func TestMailSendNotifyExit4StampsTicketAndEndedReader(t *testing.T) {
	t.Run("notify_failed_exits_4_prints_id_and_stamps_reader_ticket_and_reply", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker")
		shepTicket, err := store.Create(beads.Bead{Title: "shepherd ticket", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		workTicket, err := store.Create(beads.Bead{Title: "worker ticket", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		shepSess := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", shepTicket.ID)
		workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "2", workTicket.ID)

		// Force notify failure via an invalid ssh: runtime endpoint (no tmux/network I/O).
		t.Setenv("GC_SESSION", "ssh:")
		t.Setenv("GC_SESSION_ID", shepSess.ID)
		t.Setenv("GC_ALIAS", "shepherd")
		t.Setenv("GC_AGENT", "shepherd")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "worker", "-s", "ruling", "-m", "check this", "--notify"})
		err = root.Execute()
		if got := commandExitCode(err); got != 4 {
			t.Fatalf("gc mail send --notify (failed notify) exit = %d, want 4; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		// ID must still be printed on stdout!
		if !strings.Contains(stdout.String(), "Sent message ") {
			t.Fatalf("expected message ID printed on stdout, got %q", stdout.String())
		}

		// Extract sent ID.
		fields := strings.Fields(stdout.String())
		if len(fields) < 3 {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		msgID := fields[2]

		store2, err := openCityStoreAt(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store2.Get(msgID)
		if err != nil {
			t.Fatalf("Get(%s): %v", msgID, err)
		}
		if b.Metadata["mail.notify"] != "true" {
			t.Errorf("mail.notify = %q, want true", b.Metadata["mail.notify"])
		}
		if b.Metadata["mail.reader_session"] != workerSess.ID {
			t.Errorf("mail.reader_session = %q, want %q", b.Metadata["mail.reader_session"], workerSess.ID)
		}
		// Rule 6: mail.reader_ticket must be the READER's ticket (workTicket), NEVER the sender's (shepTicket)!
		if b.Metadata["mail.reader_ticket"] != workTicket.ID {
			t.Errorf("mail.reader_ticket = %q, want reader's ticket %q (not sender's %q)", b.Metadata["mail.reader_ticket"], workTicket.ID, shepTicket.ID)
		}
		if b.Metadata["mail.sender_ticket"] != shepTicket.ID {
			t.Errorf("mail.sender_ticket = %q, want sender's ticket %q", b.Metadata["mail.sender_ticket"], shepTicket.ID)
		}
		_ = closeBeadStoreHandle(store2)

		// Now worker replies to shepherd: reply's mail.reader_ticket must be shepTicket
		// (the ticket the original's sender held when it wrote!).
		t.Setenv("GC_SESSION_ID", workerSess.ID)
		t.Setenv("GC_ALIAS", "worker")
		t.Setenv("GC_AGENT", "worker")
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "reply", msgID, "-m", "got it", "--notify"})
		err = root.Execute()
		if got := commandExitCode(err); got != 4 {
			t.Fatalf("gc mail reply --notify (failed notify) exit = %d, want 4; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		// Parse reply ID from "Replied to <orig> — sent message <replyID> to <to>"
		parts := strings.Split(stdout.String(), "sent message ")
		if len(parts) < 2 {
			t.Fatalf("unexpected reply stdout: %q", stdout.String())
		}
		replyID := strings.Fields(parts[1])[0]

		store3, err := openCityStoreAt(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store3) }()
		rb, err := store3.Get(replyID)
		if err != nil {
			t.Fatalf("Get(%s): %v", replyID, err)
		}
		if rb.Metadata["mail.reader_ticket"] != shepTicket.ID {
			t.Errorf("reply mail.reader_ticket = %q, want original sender's ticket %q", rb.Metadata["mail.reader_ticket"], shepTicket.ID)
		}
	})

	t.Run("ended_reader_refused_before_store_when_ticket_closed_and_redirected_when_live_holder", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker-a", "worker-b")
		mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")

		// 1. Ended reader whose ticket is closed -> refused BEFORE storing anything.
		closedTicket, err := store.Create(beads.Bead{Title: "done work", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Close(closedTicket.ID); err != nil {
			t.Fatal(err)
		}
		deadSess := createTestSessionBead(t, store, "dead-lane", "worker-a", "closed", "1", closedTicket.ID)
		if err := store.Close(deadSess.ID); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", mayorSess.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", deadSess.ID, "-s", "late ruling", "-m", "too late", "--notify"})
		err = root.Execute()
		if got := commandExitCode(err); got == 0 {
			t.Fatalf("expected refusal when sending to ended session with closed ticket, got exit 0; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "not sent:") {
			t.Fatalf("stderr = %q, want 'not sent:' refusal", stderr.String())
		}
		store2, err := openCityStoreAt(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := store2.List(beads.ListQuery{Type: "message", IncludeClosed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 0 {
			t.Fatalf("refused send must store nothing, found %d messages", len(msgs))
		}

		// 2. Ended reader whose ticket is held in_progress by a live non-sender session -> redirected!
		liveTicket, err := store2.Create(beads.Bead{Title: "active work", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		deadSess2 := createTestSessionBead(t, store2, "dead-lane-2", "worker-a", "closed", "1", liveTicket.ID)
		if err := store2.Close(deadSess2.ID); err != nil {
			t.Fatal(err)
		}
		newHolder := createTestSessionBead(t, store2, "worker-b", "worker-b", "active", "2", liveTicket.ID)
		inProg := "in_progress"
		if err := store2.Update(liveTicket.ID, beads.UpdateOpts{
			Status:   &inProg,
			Assignee: &newHolder.ID,
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: newHolder.ID},
		}); err != nil {
			t.Fatal(err)
		}
		_ = closeBeadStoreHandle(store2)

		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", deadSess2.ID, "-s", "live ruling", "-m", "redirect me"})
		if err := root.Execute(); err != nil {
			t.Fatalf("redirected send failed: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), newHolder.ID) && !strings.Contains(stdout.String(), "worker-b") {
			t.Fatalf("expected redirect notice naming new holder %s/worker-b, got stdout=%q", newHolder.ID, stdout.String())
		}
		if !strings.Contains(stdout.String(), "now holds "+liveTicket.ID) {
			t.Fatalf("expected 'now holds %s' in stdout, got %q", liveTicket.ID, stdout.String())
		}
	})

	t.Run("mailReminderItem_names_id_and_read_cmd_when_confirm_on", func(t *testing.T) {
		cfgOn := &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}}
		cfgOff := &config.City{}
		now := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)

		onItem := mailReminderItem(nudgeTarget{cfg: cfgOn, agent: config.Agent{Name: "worker"}}, "mayor", "msg-42", now)
		wantOn := "You have mail msg-42 from mayor: gc mail read msg-42"
		if onItem.Message != wantOn {
			t.Fatalf("mailReminderItem (confirm on) = %q, want %q", onItem.Message, wantOn)
		}

		offItem := mailReminderItem(nudgeTarget{cfg: cfgOff, agent: config.Agent{Name: "worker"}}, "mayor", "msg-42", now)
		wantOff := "You have mail from mayor"
		if offItem.Message != wantOff {
			t.Fatalf("mailReminderItem (confirm off) = %q, want %q", offItem.Message, wantOff)
		}
	})

	t.Run("mail_send_json_notify_failed_exits_4_with_id", func(t *testing.T) {
		_, store := setupMailAckTestCity(t, true, "mayor", "worker")
		mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
		_ = createTestSessionBead(t, store, "worker", "worker", "active", "2", "")

		t.Setenv("GC_SESSION", "ssh:")
		t.Setenv("GC_SESSION_ID", mayorSess.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "worker", "-s", "json notify", "-m", "body", "--notify", "--json"})
		err := root.Execute()
		if got := commandExitCode(err); got != 4 {
			t.Fatalf("gc mail send --notify --json exit = %d, want 4; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		var res mailActionResult
		if uerr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); uerr != nil {
			t.Fatalf("unmarshal JSON stdout %q: %v", stdout.String(), uerr)
		}
		if res.ID == "" || res.Notified {
			t.Fatalf("JSON result = %+v, want non-empty ID and Notified=false", res)
		}
	})

	t.Run("mail_send_by_ticket_reaches_live_holder_and_refuses_unheld", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker")
		mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
		heldTicket, err := store.Create(beads.Bead{Title: "held work", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "4", heldTicket.ID)
		inProg := "in_progress"
		if err := store.Update(heldTicket.ID, beads.UpdateOpts{
			Status:   &inProg,
			Assignee: &workerSess.ID,
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: workerSess.ID},
		}); err != nil {
			t.Fatal(err)
		}
		openTicket, err := store.Create(beads.Bead{Title: "unheld work", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", mayorSess.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		// 1. Live holder of heldTicket receives mail addressed with --ticket.
		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "--ticket", heldTicket.ID, "-s", "ticket ruling", "-m", "for holder"})
		if err := root.Execute(); err != nil {
			t.Fatalf("gc mail send --ticket %s failed: %v; stdout=%q stderr=%q", heldTicket.ID, err, stdout.String(), stderr.String())
		}
		fields := strings.Fields(stdout.String())
		if len(fields) < 3 || fields[0] != "Sent" || fields[1] != "message" {
			t.Fatalf("unexpected stdout for --ticket send: %q", stdout.String())
		}
		msgID := fields[2]
		store2, err := openCityStoreAt(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, err := store2.Get(msgID)
		if err != nil {
			t.Fatal(err)
		}
		if b.Assignee != workerSess.ID || b.Metadata["mail.to_display"] != "worker" || b.Metadata["mail.reader_session"] != workerSess.ID || b.Metadata["mail.reader_ticket"] != heldTicket.ID {
			t.Fatalf("ticket-addressed mail mismatch: assignee=%q meta=%v", b.Assignee, b.Metadata)
		}

		// 2. Unheld ticket is refused before storing anything.
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "--ticket", openTicket.ID, "-s", "nobody", "-m", "refuse"})
		err = root.Execute()
		if got := commandExitCode(err); got == 0 {
			t.Fatalf("expected refusal for unheld --ticket %s, got exit 0; stdout=%q stderr=%q", openTicket.ID, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "not sent:") {
			t.Fatalf("stderr = %q, want 'not sent:' refusal", stderr.String())
		}
	})
}

func TestMailSendTicketRefusedWithDispatchConfirmOff(t *testing.T) {
	const refusal = "not sent: --ticket needs [dispatch] confirm on"
	for _, tc := range []struct {
		name         string
		dispatchTOML string
	}{
		{name: "dispatch_table_absent"},
		{name: "confirm_set_off", dispatchTOML: "\n[dispatch]\nconfirm = \"off\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, false, "mayor", "worker")
			if tc.dispatchTOML != "" {
				tomlPath := filepath.Join(cityPath, "city.toml")
				data, err := os.ReadFile(tomlPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tomlPath, append(data, tc.dispatchTOML...), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
			heldTicket, err := store.Create(beads.Bead{Title: "held work", Type: "task"})
			if err != nil {
				t.Fatal(err)
			}
			workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "4", heldTicket.ID)
			inProg := "in_progress"
			if err := store.Update(heldTicket.ID, beads.UpdateOpts{
				Status:   &inProg,
				Assignee: &workerSess.ID,
				Metadata: map[string]string{beadmeta.SessionIDMetadataKey: workerSess.ID},
			}); err != nil {
				t.Fatal(err)
			}

			t.Setenv("GC_SESSION_ID", mayorSess.ID)
			t.Setenv("GC_ALIAS", "mayor")
			t.Setenv("GC_AGENT", "mayor")

			mailState := func() (stored, holderInbox int) {
				t.Helper()
				s, err := openCityStoreAt(cityPath)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = closeBeadStoreHandle(s) }()
				msgs, err := s.List(beads.ListQuery{Type: "message", IncludeClosed: true})
				if err != nil {
					t.Fatal(err)
				}
				inbox, err := beadmail.New(s).Inbox("worker")
				if err != nil {
					t.Fatal(err)
				}
				return len(msgs), len(inbox)
			}
			storedBefore, inboxBefore := mailState()
			if inboxBefore != 0 {
				t.Fatalf("holder inbox before sends = %d, want 0", inboxBefore)
			}
			sendTicket := []string{"mail", "send", "--ticket", heldTicket.ID, "-s", "ticket ruling", "-m", "for holder"}

			// (a) text form: refused on stderr, exit 1, nothing stored.
			var stdout, stderr bytes.Buffer
			root := newRootCmd(&stdout, &stderr)
			root.SetArgs(sendTicket)
			if got := commandExitCode(root.Execute()); got != 1 {
				t.Fatalf("gc mail send --ticket (confirm off) exit = %d, want 1; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			if want := "gc mail send: " + refusal + "\n"; !strings.HasSuffix(stderr.String(), want) {
				t.Fatalf("stderr = %q, want it to end with %q", stderr.String(), want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if stored, inbox := mailState(); stored != storedBefore || inbox != 0 {
				t.Fatalf("after text refusal: %d mail beads (want %d), holder inbox %d (want 0)", stored, storedBefore, inbox)
			}

			// (a) --json form: the same refusal as a JSON error, exit 1, nothing stored.
			stdout.Reset()
			stderr.Reset()
			root = newRootCmd(&stdout, &stderr)
			root.SetArgs(append(append([]string{}, sendTicket...), "--json"))
			if got := commandExitCode(root.Execute()); got != 1 {
				t.Fatalf("gc mail send --ticket --json (confirm off) exit = %d, want 1; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			var res cliJSONErrorOutput
			if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
				t.Fatalf("unmarshal JSON stdout %q: %v", stdout.String(), err)
			}
			wantRes := cliJSONErrorOutput{SchemaVersion: "1", OK: false, Error: cliJSONError{Code: "mail_not_sent", Message: refusal, ExitCode: 1}}
			if res != wantRes {
				t.Fatalf("JSON refusal = %+v, want %+v", res, wantRes)
			}
			if stored, inbox := mailState(); stored != storedBefore || inbox != 0 {
				t.Fatalf("after JSON refusal: %d mail beads (want %d), holder inbox %d (want 0)", stored, storedBefore, inbox)
			}

			// (b) a send without --ticket to the holder's own address is unchanged.
			stdout.Reset()
			stderr.Reset()
			root = newRootCmd(&stdout, &stderr)
			root.SetArgs([]string{"mail", "send", "worker", "-s", "plain ruling", "-m", "for holder"})
			if err := root.Execute(); err != nil {
				t.Fatalf("gc mail send worker (confirm off) failed: %v; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if !strings.HasPrefix(stdout.String(), "Sent message ") {
				t.Fatalf("stdout = %q, want 'Sent message ...'", stdout.String())
			}
			if stored, inbox := mailState(); stored != storedBefore+1 || inbox != 1 {
				t.Fatalf("after plain send: %d mail beads (want %d), holder inbox %d (want 1)", stored, storedBefore+1, inbox)
			}
		})
	}
}

// Every prompt runs gc hook run -- mail check --inject. Composing the city's
// config opens every file of every pack, and the hook's time limit can stop only
// the child, so the wrapper must leave the switch to the child, which has the
// config anyway. Without GC_RIG even finding the city reads the config.
func TestHookRunReadsNoCityConfigForAMailCheckWithConfirmOff(t *testing.T) {
	for name, rig := range map[string]string{"rig session": "demo", "city session": ""} {
		t.Run(name, func(t *testing.T) { testHookRunReadsNoCityConfig(t, rig) })
	}
}

func testHookRunReadsNoCityConfig(t *testing.T, rig string) {
	t.Helper()
	cityPath, store := setupMailAckTestCity(t, false, "worker")
	cityFlag = "" // a hook knows its city from its environment
	t.Setenv("GC_RIG", rig)
	temp := t.TempDir()
	reader := createTestSessionBead(t, store, "worker", "worker", "active", "3", "")
	m, err := beadmail.New(store).Send("mayor", "worker", "status", "shown and not acknowledged")
	if err != nil {
		t.Fatal(err)
	}
	childScript := makeHookRunTestChildScript(t)
	origExec := hookRunExecutable
	hookRunExecutable = func() (string, error) { return childScript, nil }
	t.Cleanup(func() { hookRunExecutable = origExec })
	t.Setenv("GC_SESSION_ID", reader.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")
	t.Setenv("TMPDIR", temp)

	before := cityConfigReads.Load()
	var stdout, stderr bytes.Buffer
	code := run([]string{"hook", "run", "--timeout", "30s", "--", "mail", "check", "--inject"}, &stdout, &stderr)
	reads := cityConfigReads.Load() - before
	if code != 0 || !strings.Contains(stdout.String(), m.ID) {
		t.Fatalf("exit %d, stdout %q, stderr %q; want the message shown", code, stdout.String(), stderr.String())
	}
	if reads != 0 {
		t.Errorf("gc hook run read the city's config %d times around its child, want 0", reads)
	}
	if left, err := filepath.Glob(filepath.Join(temp, "gc-hook-mail-ack-*")); err != nil || len(left) != 0 {
		t.Errorf("left behind in the temporary folder: %v (%v)", left, err)
	}

	reopened, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(reopened) }()
	b, err := reopened.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Metadata[mailAckAtMetadataKey] != "" || countMailAckedEvents(readCityEventTypes(t, cityPath), m.ID) != 0 {
		t.Errorf("the message was acknowledged with confirm off: %v", b.Metadata)
	}
}

// gc hook run names a list file to every mail check --inject. With confirm off
// the child answers from the config it has already read, asks the store nothing
// more and leaves the file alone.
func TestMailCheckWritesNoShownListWithConfirmOff(t *testing.T) {
	_, calls := promptHookCity(t)
	list := filepath.Join(t.TempDir(), "shown.json")
	t.Setenv(hookMailAckFileEnv, list)
	before := cityConfigReads.Load()
	var stdout, stderr bytes.Buffer
	if code := cmdMailCheckWithFormat(nil, true, "", &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "the subject") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want the message shown", code, stdout.String(), stderr.String())
	}
	if reads := cityConfigReads.Load() - before; reads != 1 {
		t.Errorf("the mail check read the city's config %d times, want once", reads)
	}
	requireHookCalls(t, calls(), 4)
	if _, err := os.Stat(list); !os.IsNotExist(err) {
		t.Errorf("the mail check wrote a list of shown mail with confirm off (stat: %v)", err)
	}
}

func TestHookRunRemovesTheShownListHoweverItsChildEnds(t *testing.T) {
	setupMailAckTestCity(t, true, "worker")
	for _, tc := range []struct {
		name, end string
		limit     time.Duration
		code      int
	}{
		{"clean exit", "exit 0", time.Minute, 0},
		{"failed child", "exit 7", time.Minute, 7},
		{"time-out", "sleep 60", 5 * time.Second, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, temp := t.TempDir(), t.TempDir()
			written := filepath.Join(dir, "written")
			child := filepath.Join(dir, "child.sh")
			script := fmt.Sprintf("#!/bin/sh\necho '{}' > \"$%s\" && cp \"$%s\" %q\n%s\n", hookMailAckFileEnv, hookMailAckFileEnv, written, tc.end)
			if err := os.WriteFile(child, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			origExec := hookRunExecutable
			hookRunExecutable = func() (string, error) { return child, nil }
			t.Cleanup(func() { hookRunExecutable = origExec })
			t.Setenv("TMPDIR", temp)

			var stdout, stderr bytes.Buffer
			if code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{Timeout: tc.limit, TimeoutExitCode: 5}, nil, &stdout, &stderr); code != tc.code {
				t.Fatalf("exit %d, want %d; stderr %q", code, tc.code, stderr.String())
			}
			if _, err := os.Stat(written); err != nil {
				t.Fatalf("the child wrote no list, so nothing was tested: %v", err)
			}
			if left, err := filepath.Glob(filepath.Join(temp, "*")); err != nil || len(left) != 0 {
				t.Errorf("left behind in the temporary folder: %v (%v)", left, err)
			}
		})
	}
}
