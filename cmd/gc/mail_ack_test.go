package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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
	if stdout.Len() != 0 {
		t.Fatalf("timeout branch leaked stdout: %q", stdout.String())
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
		if b.Assignee != "worker" || b.Metadata["mail.reader_session"] != workerSess.ID || b.Metadata["mail.reader_ticket"] != heldTicket.ID {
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

func TestT3Opus2HumanNotifyExitsZeroWhileLaneNotifyFailedExitsFour(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "shepherd", "worker")
	shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
	createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	t.Setenv("GC_SESSION_ID", shep.ID)
	t.Setenv("GC_ALIAS", "shepherd")
	t.Setenv("GC_AGENT", "shepherd")

	// 1. Person recipient ("human") can never take a turn: --notify exits 0 (text & --json).
	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "send", "human", "--notify", "-s", "gate", "-m", "needs approval"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail send human --notify exit=%d err=%v; stdout=%q stderr=%q, want exit 0", commandExitCode(err), err, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	root = newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "send", "human", "--notify", "--json", "-s", "gate json", "-m", "needs approval"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail send human --notify --json exit=%d err=%v; stdout=%q stderr=%q, want exit 0", commandExitCode(err), err, stdout.String(), stderr.String())
	}

	// 2. Lane/session recipient with failing notify still exits 4.
	t.Setenv("GC_SESSION", "ssh:")
	stdout.Reset()
	stderr.Reset()
	root = newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "send", "worker", "--notify", "-s", "lane", "-m", "wake fail"})
	if got := commandExitCode(root.Execute()); got != 4 {
		t.Fatalf("gc mail send worker --notify (failed notify) exit=%d, want 4; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
}

func TestT3Opus3NewSurfaceRefusedWhenConfirmOff(t *testing.T) {
	_, store := setupMailAckTestCity(t, false, "mayor", "worker")
	mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
	worker := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	ticket, err := store.Create(beads.Bead{
		Title:    "held task",
		Type:     "task",
		Assignee: worker.ID,
		Metadata: map[string]string{beadmeta.SessionIDMetadataKey: worker.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	inProg := "in_progress"
	if err := store.Update(ticket.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadata(worker.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket.ID)
	mp := beadmail.New(store)
	msg, err := mp.Send("mayor", "worker", "hi", "body")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_SESSION_ID", mayor.ID)
	t.Setenv("GC_ALIAS", "mayor")
	t.Setenv("GC_AGENT", "mayor")

	cases := []struct {
		name string
		args []string
	}{
		{name: "mail_send_ticket_flag", args: []string{"mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "body"}},
		{name: "mail_status", args: []string{"mail", "status", msg.ID}},
		{name: "mail_sent", args: []string{"mail", "sent", "--unacked"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			root := newRootCmd(&stdout, &stderr)
			root.SetArgs(tc.args)
			err := root.Execute()
			if got := commandExitCode(err); got == 0 {
				t.Fatalf("gc %v succeeded with [dispatch] confirm off (stdout=%q stderr=%q), want refusal", tc.args, stdout.String(), stderr.String())
			}
		})
	}
}

func TestT3Opus8UnpinnedRulesHookNonRecipientEndedNoTicketDeterministicTimeout(t *testing.T) {
	t.Run("hook_ack_path_ignores_non_recipient_mail", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker", "clerk")
		worker := createTestSessionBead(t, store, "worker", "worker", "active", "2", "")
		clerk := createTestSessionBead(t, store, "clerk", "clerk", "active", "3", "")
		mp := beadmail.New(store)
		m, err := mp.Send("mayor", "worker", "private", "only for worker")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(m.ID, map[string]string{
			"mail.notify":         "true",
			"mail.reader_session": worker.ID,
		})

		// 1. recordHookMailAckCandidates called by clerk must NOT list worker's message.
		manifestPath := filepath.Join(t.TempDir(), "manifest.json")
		t.Setenv(hookMailAckFileEnv, manifestPath)
		t.Setenv("GC_SESSION_ID", clerk.ID)
		t.Setenv("GC_ALIAS", "clerk")
		t.Setenv("GC_AGENT", "clerk")
		recordHookMailAckCandidates([]mail.Message{m})
		if raw, err := os.ReadFile(manifestPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			t.Fatalf("non-recipient clerk wrote ack manifest for worker's mail: %s", string(raw))
		}

		// 2. Even if a manifest directly names clerk as SessionID for worker's mail, Commit must reject it.
		forged, _ := json.Marshal(hookMailAckManifest{
			CityPath:    cityPath,
			SessionID:   clerk.ID,
			Incarnation: "3",
			MessageIDs:  []string{m.ID},
		})
		if err := os.WriteFile(manifestPath, forged, 0o600); err != nil {
			t.Fatal(err)
		}
		(&hookRunMailAckPlan{path: manifestPath}).Commit()
		store2, err := openCityStoreAt(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, _ := store2.Get(m.ID)
		if b.Metadata["mail.ack_at"] != "" {
			t.Fatalf("Commit acked worker's mail on behalf of non-recipient clerk: meta=%v", b.Metadata)
		}
	})

	t.Run("ended_reader_with_no_ticket_refused_before_store", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker")
		shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
		endedNoTicket := createTestSessionBead(t, store, "worker", "worker", "closed", "1", "")
		if err := store.Close(endedNoTicket.ID); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GC_SESSION_ID", shep.ID)
		t.Setenv("GC_ALIAS", "shepherd")
		t.Setenv("GC_AGENT", "shepherd")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", endedNoTicket.ID, "--notify", "-s", "hi", "-m", "body"})
		if got := commandExitCode(root.Execute()); got != 1 {
			t.Fatalf("send to ended reader with no ticket exit=%d, want 1; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "held no ticket") {
			t.Fatalf("stderr = %q, want 'held no ticket' refusal", stderr.String())
		}
		store2, _ := openCityStoreAt(cityPath)
		defer func() { _ = closeBeadStoreHandle(store2) }()
		msgs, _ := store2.List(beads.ListQuery{Type: "message", IncludeClosed: true})
		if len(msgs) != 0 {
			t.Fatalf("refused send wrote %d messages, want 0", len(msgs))
		}
	})

	t.Run("timeout_after_manifest_written_acknowledges_nothing_deterministically", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "worker")
		reader := createTestSessionBead(t, store, "worker", "worker", "active", "3", "")
		mp := beadmail.New(store)
		m, err := mp.Send("mayor", "worker", "urgent", "must not ack on timeout")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(m.ID, map[string]string{
			"mail.notify":         "true",
			"mail.reader_session": reader.ID,
		})

		// Deterministic child: writes a valid manifest immediately, prints preview, then blocks until killed.
		manifestJSON, _ := json.Marshal(hookMailAckManifest{
			CityPath:    cityPath,
			SessionID:   reader.ID,
			Incarnation: "3",
			MessageIDs:  []string{m.ID},
		})
		scriptPath := filepath.Join(t.TempDir(), "slow-hook-child.sh")
		script := fmt.Sprintf("#!/bin/sh\nif [ -n \"$%s\" ]; then printf '%%s' '%s' > \"$%s\"; fi\nprintf 'preview %s\\n'\nsleep 5\n",
			hookMailAckFileEnv, string(manifestJSON), hookMailAckFileEnv, m.ID)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		origExec := hookRunExecutable
		hookRunExecutable = func() (string, error) { return scriptPath, nil }
		t.Cleanup(func() { hookRunExecutable = origExec })

		var stdout, stderr bytes.Buffer
		code := cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{
			Timeout:         200 * time.Millisecond,
			TimeoutExitCode: 0,
		}, nil, &stdout, &stderr)
		if code != 0 || stdout.Len() != 0 {
			t.Fatalf("timeout exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		store2, _ := openCityStoreAt(cityPath)
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, _ := store2.Get(m.ID)
		if b.Metadata["mail.ack_at"] != "" {
			t.Fatalf("timed-out hook with pre-written manifest acked %s: meta=%v", m.ID, b.Metadata)
		}
	})
}

func TestT3Opus9Codex5RedirectedReplyPreservesThreadReplyToAndWarnings(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker-a", "worker-b")
	shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
	deadA := createTestSessionBead(t, store, "worker-a", "worker-a", "active", "1", "")
	liveB := createTestSessionBead(t, store, "worker-b", "worker-b", "active", "1", "")
	ticket, err := store.Create(beads.Bead{
		Title:    "tracked",
		Type:     "task",
		Assignee: liveB.ID,
		Metadata: map[string]string{beadmeta.SessionIDMetadataKey: liveB.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	inProg := "in_progress"
	if err := store.Update(ticket.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadata(deadA.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket.ID)
	_ = store.SetMetadata(liveB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket.ID)

	mp := beadmail.NewWithStores(store, store)
	orig, err := mp.Send("worker-a", "shepherd", "question", "what next?")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(orig.ID, map[string]string{
		"mail.sender_session": deadA.ID,
		"mail.sender_ticket":  ticket.ID,
		"mail.sent_at":        time.Now().UTC().Format(time.RFC3339),
	})
	if err := store.Close(deadA.ID); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_SESSION_ID", shep.ID)
	t.Setenv("GC_ALIAS", "shepherd")
	t.Setenv("GC_AGENT", "shepherd")

	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "reply", orig.ID, "-m", "continue on worker-b"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail reply %s failed: %v; stdout=%q stderr=%q", orig.ID, err, stdout.String(), stderr.String())
	}

	store2, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store2) }()
	mp2 := beadmail.New(store2)
	threadMsgs, err := mp2.Thread(orig.ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(threadMsgs) != 2 {
		t.Fatalf("gc mail thread %s has %d messages (want 2 including redirected reply); stdout=%q", orig.ThreadID, len(threadMsgs), stdout.String())
	}
	if threadMsgs[1].ReplyTo != orig.ID {
		t.Fatalf("redirected reply ReplyTo = %q, want %q", threadMsgs[1].ReplyTo, orig.ID)
	}
}

func TestT3Opus11NoTicketIDInMailAckComment(t *testing.T) {
	raw, err := os.ReadFile("mail_ack.go")
	if err != nil {
		t.Fatalf("read mail_ack.go: %v", err)
	}
	re := regexp.MustCompile(`\bgf-[a-z0-9]{4}\b`)
	if match := re.FindString(string(raw)); match != "" {
		t.Fatalf("mail_ack.go contains internal ticket id %q in production source/comments", match)
	}
}

func TestT3Codex1StaleReverseClaimRejectedWhenTicketNamesOtherOwner(t *testing.T) {
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-codex1"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:       "t-1",
			Title:    "owned by B",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "sess-b",
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-b"},
		},
		makeDispatchSessionBead("sess-a", "worker-a", "active", map[string]string{
			"alias":                                "worker-a",
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-1", // stale reverse claim
		}),
		makeDispatchSessionBead("sess-b", "worker-b", "active", map[string]string{
			"alias":                                "worker-b",
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-1",
		}),
	}, nil)
	sessions := []session.Info{
		{ID: "sess-a", Alias: "worker-a", Template: "worker-a", State: session.StateActive},
		{ID: "sess-b", Alias: "worker-b", Template: "worker-b", State: session.StateActive},
	}
	holder, found, closed := findLiveHolderForTicket(cfg, "", store, store, nil, sessions, "t-1", "")
	if !found || closed || holder.ID != "sess-b" {
		t.Fatalf("findLiveHolderForTicket = (id=%q found=%v closed=%v), want sess-b (must reject stale reverse claim sess-a)", holder.ID, found, closed)
	}
}

func TestT3Codex3StableSessionIDRouteAndCurrentAliasPrecedence(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker")
	shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
	sessA := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	mp := beadmail.NewWithStores(store, store)

	// A sends a message before confirm was stamped (only beadmail FromSessionID is set).
	orig, err := mp.Send(sessA.ID, "shepherd", "before confirm", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if orig.FromSessionID != sessA.ID {
		t.Fatalf("fixture setup: expected FromSessionID=%q, got %q", sessA.ID, orig.FromSessionID)
	}
	// Close A and assign its alias "worker" to new live session B.
	if err := store.Close(sessA.ID); err != nil {
		t.Fatal(err)
	}
	sessB := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")

	// 1. Reply to orig must recognize original sender is ended session A (via FromSessionID), NOT live session B!
	cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	var stdout, stderr bytes.Buffer
	state, code := prepareMailReplyConfirm(cityPath, cfg, store, store, orig, "shepherd", shep.ID, true, false, &stdout, &stderr)
	if code == 0 || state != nil {
		t.Fatalf("prepareMailReplyConfirm routed reply for ended sender %s to live alias-reuser %s (state=%+v); want refusal because FromSessionID %s ended with no ticket", sessA.ID, sessB.ID, state, sessA.ID)
	}

	// 2. When a message bead carries mail.to_session_id=sessA (and display Assignee=worker),
	//    session B (which now holds alias "worker") must NOT be treated as the recipient on gc mail read.
	replyBead, err := store.Create(beads.Bead{
		Title:    "Re: before confirm",
		Type:     "message",
		Status:   "open",
		From:     "shepherd",
		Assignee: "worker",
		Metadata: map[string]string{
			mail.ToSessionIDMetadataKey: sessA.ID,
			"mail.notify":               "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_SESSION_ID", sessB.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")
	stdout.Reset()
	stderr.Reset()
	readCode, handled := tryMailReadWithConfirm(mp, events.Discard, []string{replyBead.ID}, false, &stdout, &stderr)
	if !handled || readCode != 0 {
		t.Fatalf("tryMailReadWithConfirm code=%d handled=%v stderr=%q", readCode, handled, stderr.String())
	}
	gotBead, _ := store.Get(replyBead.ID)
	if gotBead.Metadata["mail.ack_kind"] != "" || gotBead.Metadata["mail.read"] == "true" {
		t.Fatalf("session B wrongly acked/marked-read a message addressed to ToSessionID=%s: meta=%v", sessA.ID, gotBead.Metadata)
	}
}

func TestT3Codex4PreservesKnownEmptyTicketAndExplicitTicketFlag(t *testing.T) {
	t.Run("reply_preserves_known_empty_ticket_from_send_time", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker")
		shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
		worker := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")

		// Worker sends M while holding NO ticket (stamped with mail.sent_at and mail.sender_session, empty sender_ticket).
		mp := beadmail.NewWithStores(store, store)
		orig, err := mp.Send("worker", "shepherd", "side question", "unrelated to later work")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(orig.ID, map[string]string{
			"mail.sent_at":        time.Now().UTC().Format(time.RFC3339),
			"mail.sender_session": worker.ID,
		})

		// Later worker claims an unrelated ticket T.
		laterTicket, err := store.Create(beads.Bead{
			Title:    "later work",
			Type:     "task",
			Status:   "in_progress",
			Assignee: worker.ID,
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: worker.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadata(worker.ID, beadmeta.CurrentClaimBeadIDMetadataKey, laterTicket.ID)

		cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
		var stdout, stderr bytes.Buffer
		state, code := prepareMailReplyConfirm(cityPath, cfg, store, store, orig, "shepherd", shep.ID, true, false, &stdout, &stderr)
		if code != 0 || state == nil {
			t.Fatalf("prepareMailReplyConfirm code=%d stderr=%q", code, stderr.String())
		}
		if state.readerTicket != "" {
			t.Fatalf("reply replaced known-empty send-time ticket with later claim %q", state.readerTicket)
		}
	})

	t.Run("explicit_ticket_flag_preserved_even_when_holder_reverse_claim_differs", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker")
		mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
		worker := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
		tExplicit, err := store.Create(beads.Bead{
			Title:    "explicit ticket",
			Type:     "task",
			Assignee: worker.ID,
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: worker.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		inProg := "in_progress"
		if err := store.Update(tExplicit.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
			t.Fatal(err)
		}
		// Reverse claim is empty (holder matched via ticket's gc.session_id).
		t.Setenv("GC_SESSION_ID", mayor.ID)
		t.Setenv("GC_ALIAS", "mayor")
		t.Setenv("GC_AGENT", "mayor")

		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "send", "--ticket", tExplicit.ID, "-s", "ruling", "-m", "for explicit ticket"})
		if err := root.Execute(); err != nil {
			t.Fatalf("gc mail send --ticket %s failed: %v; stdout=%q stderr=%q", tExplicit.ID, err, stdout.String(), stderr.String())
		}
		fields := strings.Fields(stdout.String())
		if len(fields) < 3 {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		msgID := fields[2]
		store2, _ := openCityStoreAt(cityPath)
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, _ := store2.Get(msgID)
		if b.Metadata["mail.reader_ticket"] != tExplicit.ID {
			t.Fatalf("mail.reader_ticket = %q, want explicit --ticket %q", b.Metadata["mail.reader_ticket"], tExplicit.ID)
		}
	})
}

func TestT3Codex7BroadcastAllNotifyAppliesConfirmAndExitsFourOnPartialFail(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker-a", "worker-b")
	mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
	createTestSessionBead(t, store, "worker-a", "worker-a", "active", "1", "")
	createTestSessionBead(t, store, "worker-b", "worker-b", "active", "1", "")

	t.Setenv("GC_SESSION_ID", mayor.ID)
	t.Setenv("GC_ALIAS", "mayor")
	t.Setenv("GC_AGENT", "mayor")
	// Force nudge failure so notify returns false on recipients.
	t.Setenv("GC_SESSION", "ssh:")

	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "send", "--all", "--notify", "-s", "broadcast", "-m", "check in"})
	err := root.Execute()
	if got := commandExitCode(err); got != 4 {
		t.Fatalf("gc mail send --all --notify (with failing notify) exit=%d, want 4; stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	store2, _ := openCityStoreAt(cityPath)
	defer func() { _ = closeBeadStoreHandle(store2) }()
	msgs, _ := store2.List(beads.ListQuery{Type: "message", IncludeClosed: true})
	if len(msgs) != 2 {
		t.Fatalf("broadcast stored %d messages, want 2", len(msgs))
	}
	for _, m := range msgs {
		if m.Metadata["mail.notify"] != "true" || m.Metadata["mail.sent_at"] == "" {
			t.Fatalf("broadcast message %s missing confirm stamps: meta=%v", m.ID, m.Metadata)
		}
	}
}

func TestT3Codex8HumanReadRecordsFinalAckAndMarkReadReconciles(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	mp := beadmail.New(store)
	mHuman, err := mp.Send("worker", "human", "for human", "please review")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(mHuman.ID, map[string]string{
		"mail.notify":  "true",
		"mail.sent_at": time.Now().UTC().Format(time.RFC3339),
	})

	// Run gc mail read as non-session human caller.
	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "read", mHuman.ID})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail read %s as human failed: %v; stderr=%q", mHuman.ID, err, stderr.String())
	}
	store2, _ := openCityStoreAt(cityPath)
	defer func() { _ = closeBeadStoreHandle(store2) }()
	b, _ := store2.Get(mHuman.ID)
	if b.Metadata["mail.ack_kind"] != "read" || b.Metadata["mail.ack_at"] == "" {
		t.Fatalf("human gc mail read did not record final read ack: meta=%v", b.Metadata)
	}
}

func TestT3Codex12MalformedSendUsagePrecedesEndedReaderPreflight(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "shepherd", "worker")
	shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
	dead := createTestSessionBead(t, store, "worker", "worker", "closed", "1", "")
	if err := store.Close(dead.ID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_SESSION_ID", shep.ID)
	t.Setenv("GC_ALIAS", "shepherd")
	t.Setenv("GC_AGENT", "shepherd")

	var stdout, stderr bytes.Buffer
	// Call cmdMailSendJSON with only [dead.ID] (no body, no subject) — malformed send usage.
	code := cmdMailSendJSON([]string{dead.ID}, false, false, "shepherd", "", "", "", "", false, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("malformed send exit=%d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "usage: gc mail send") {
		t.Fatalf("malformed send stderr=%q, want base send-usage diagnostic before ended-reader refusal", stderr.String())
	}
}

func TestT3Codex14SessionStartPrimeOrdersNotifyFirstAndAcksRenderedTranscript(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker")
	worker := createTestSessionBead(t, store, "worker", "worker", "active", "4", "")
	mp := beadmail.New(store)

	// 3 ordinary messages created before a 4th --notify message.
	for i := 1; i <= 3; i++ {
		if _, err := mp.Send("mayor", "worker", fmt.Sprintf("ordinary %d", i), "plain"); err != nil {
			t.Fatal(err)
		}
	}
	mNotify, err := mp.Send("mayor", "worker", "urgent notify", "must not be starved at SessionStart")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(mNotify.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": worker.ID,
		"mail.sent_at":        time.Now().UTC().Format(time.RFC3339),
	})

	t.Setenv("GC_SESSION_ID", worker.ID)
	t.Setenv("GC_ALIAS", "worker")
	t.Setenv("GC_AGENT", "worker")

	var stderr bytes.Buffer
	inj := primeHookContextSuffix(cityPath, true, primeHookContext{HookEventName: "SessionStart"}, &stderr, true)
	if !strings.Contains(inj.text, mNotify.ID) {
		t.Fatalf("SessionStart prime starved notify mail %s behind 3 ordinary messages:\n%s", mNotify.ID, inj.text)
	}
	if inj.afterDelivery != nil {
		inj.afterDelivery()
	}
	store2, _ := openCityStoreAt(cityPath)
	defer func() { _ = closeBeadStoreHandle(store2) }()
	b, _ := store2.Get(mNotify.ID)
	if b.Metadata["mail.ack_kind"] != mailAckKindRenderedTranscript || b.Metadata["mail.ack_incarnation"] != "4" {
		t.Fatalf("SessionStart delivery did not record rendered_transcript ack for %s: meta=%v", mNotify.ID, b.Metadata)
	}
}

type mailAckFailingWriter struct{}

func (mailAckFailingWriter) Write(_ []byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func TestT3Codex16HookRunChecksStdoutWriteErrorAndPinsManifestEpoch(t *testing.T) {
	t.Run("failed_stdout_write_commits_nothing", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "worker")
		reader := createTestSessionBead(t, store, "worker", "worker", "active", "3", "")
		mp := beadmail.New(store)
		m, err := mp.Send("mayor", "worker", "hi", "body")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(m.ID, map[string]string{"mail.notify": "true", "mail.reader_session": reader.ID})

		manifestJSON, _ := json.Marshal(hookMailAckManifest{
			CityPath:    cityPath,
			SessionID:   reader.ID,
			Incarnation: "3",
			MessageIDs:  []string{m.ID},
		})
		scriptPath := filepath.Join(t.TempDir(), "ok-hook-child.sh")
		script := fmt.Sprintf("#!/bin/sh\nif [ -n \"$%s\" ]; then printf '%%s' '%s' > \"$%s\"; fi\nprintf 'preview %s\\n'\n",
			hookMailAckFileEnv, string(manifestJSON), hookMailAckFileEnv, m.ID)
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		origExec := hookRunExecutable
		hookRunExecutable = func() (string, error) { return scriptPath, nil }
		t.Cleanup(func() { hookRunExecutable = origExec })

		var stderr bytes.Buffer
		_ = cmdHookRun([]string{"mail", "check", "--inject"}, hookRunOptions{
			Timeout:         5 * time.Second,
			TimeoutExitCode: 0,
		}, nil, mailAckFailingWriter{}, &stderr)

		store2, _ := openCityStoreAt(cityPath)
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, _ := store2.Get(m.ID)
		if b.Metadata["mail.ack_at"] != "" {
			t.Fatalf("hook committed ack despite stdout write failure: meta=%v", b.Metadata)
		}
	})

	t.Run("handoff_between_preview_and_commit_does_not_credit_new_epoch", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "worker")
		reader := createTestSessionBead(t, store, "worker", "worker", "active", "3", "")
		mp := beadmail.New(store)
		m, err := mp.Send("mayor", "worker", "hi", "body")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(m.ID, map[string]string{"mail.notify": "true", "mail.reader_session": reader.ID})

		manifestPath := filepath.Join(t.TempDir(), "manifest.json")
		raw, _ := json.Marshal(hookMailAckManifest{
			CityPath:    cityPath,
			SessionID:   reader.ID,
			Incarnation: "3",
			MessageIDs:  []string{m.ID},
		})
		if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		// Reader hands off from epoch 3 to epoch 4 before Commit runs.
		if err := store.SetMetadata(reader.ID, "continuation_epoch", "4"); err != nil {
			t.Fatal(err)
		}
		(&hookRunMailAckPlan{path: manifestPath}).Commit()

		store2, _ := openCityStoreAt(cityPath)
		defer func() { _ = closeBeadStoreHandle(store2) }()
		b, _ := store2.Get(m.ID)
		if b.Metadata["mail.ack_incarnation"] == "4" {
			t.Fatalf("Commit credited new epoch 4 for epoch 3 preview: meta=%v", b.Metadata)
		}
	})
}

type racingAckCASStore struct {
	*beads.MemStore
	onBeforeUpdate func()
	usedCAS        bool
}

func (s *racingAckCASStore) UpdateIfMatch(id string, expectedRevision int64, opts beads.UpdateOpts) error {
	if !s.usedCAS {
		s.usedCAS = true
		if s.onBeforeUpdate != nil {
			s.onBeforeUpdate()
		}
	}
	return s.MemStore.UpdateIfMatch(id, expectedRevision, opts)
}

func TestT3Codex17ConcurrentAckUsesCASAndPreservesFinalReadAndAttempts(t *testing.T) {
	mem := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:       "m-cas",
			Type:     "message",
			Status:   "open",
			From:     "mayor",
			Assignee: "worker",
			Metadata: map[string]string{"mail.notify": "true"},
		},
	}, nil)
	racy := &racingAckCASStore{
		MemStore: mem,
		onBeforeUpdate: func() {
			// Concurrent final read commits before injected ack writes.
			_ = mem.SetMetadataBatch("m-cas", map[string]string{
				mailAckAtMetadataKey:          "2026-12-10T10:00:00Z",
				mailAckSessionMetadataKey:     "sess-w",
				mailAckIncarnationMetadataKey: "1",
				mailAckKindMetadataKey:        mailAckKindRead,
			})
		},
	}
	if err := recordMailAck(racy, nil, "m-cas", "sess-w", "1", mailAckKindInjected, time.Date(2026, 12, 10, 10, 0, 1, 0, time.UTC)); err != nil {
		t.Fatalf("recordMailAck error = %v", err)
	}
	if !racy.usedCAS {
		t.Fatalf("recordMailAck bypassed ConditionalWriter.UpdateIfMatch (unconditional write can downgrade read to injected)")
	}
	got, _ := mem.Get("m-cas")
	if got.Metadata[mailAckKindMetadataKey] != mailAckKindRead {
		t.Fatalf("concurrent injected ack downgraded final read to %q", got.Metadata[mailAckKindMetadataKey])
	}
}

type failingMetaBatchStore struct {
	*beads.MemStore
	failBatch bool
}

func (s *failingMetaBatchStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if s.failBatch {
		return errors.New("injected metadata batch write failure")
	}
	return s.MemStore.SetMetadataBatch(id, kvs)
}

func (s *failingMetaBatchStore) UpdateIfMatch(id string, expectedRevision int64, opts beads.UpdateOpts) error {
	if s.failBatch {
		return errors.New("injected conditional write failure")
	}
	return s.MemStore.UpdateIfMatch(id, expectedRevision, opts)
}

func TestT3Codex19FailedMetadataAndAckWritesSurfacedWithMessageID(t *testing.T) {
	mem := beads.NewMemStore()
	failing := &failingMetaBatchStore{MemStore: mem, failBatch: false}
	mp := beadmail.New(failing)
	// Seed message creation succeeds, then fail metadata stamping.
	var stdout, stderr bytes.Buffer
	state := &mailSendConfirmState{
		enabled:   true,
		mailStore: failing,
		notify:    true,
		now:       time.Now().UTC(),
	}
	failing.failBatch = true
	// doMailSendWithConfirm creates via mp.Send (Create succeeds), then calls confirm.onStored (SetMetadataBatch fails).
	code := doMailSendWithConfirm(mp, events.Discard, nil, "mayor", []string{"worker", "sub", "body"}, func(string, string) error { return nil }, "", false, &stdout, &stderr, nil, state)
	if code == 0 {
		t.Fatalf("doMailSendWithConfirm returned exit 0 after failed confirmation metadata write; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Sent message ") || !strings.Contains(stderr.String(), "confirmation metadata") {
		t.Fatalf("expected stored message ID on stdout and metadata error on stderr; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

type failGetOnceMailProvider struct {
	mail.Provider
	getErr     error
	readCalled bool
}

func (p *failGetOnceMailProvider) Get(id string) (mail.Message, error) {
	if p.getErr != nil {
		return mail.Message{}, p.getErr
	}
	return p.Provider.Get(id)
}

func (p *failGetOnceMailProvider) Read(id string) (mail.Message, error) {
	p.readCalled = true
	return p.Provider.Read(id)
}

func TestT3Codex20ReadRecipientLookupErrorFailsClosedWithoutMutating(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "worker", "clerk")
	createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	clerk := createTestSessionBead(t, store, "clerk", "clerk", "active", "1", "")
	mp := beadmail.New(store)
	m, err := mp.Send("mayor", "worker", "for worker", "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_SESSION_ID", clerk.ID)
	t.Setenv("GC_ALIAS", "clerk")
	t.Setenv("GC_AGENT", "clerk")

	flaky := &failGetOnceMailProvider{Provider: mp, getErr: errors.New("transient store read error")}
	var stdout, stderr bytes.Buffer
	code, handled := tryMailReadWithConfirm(flaky, events.Discard, []string{m.ID}, false, &stdout, &stderr)
	if !handled || code == 0 {
		t.Fatalf("tryMailReadWithConfirm fell through on mp.Get error (code=%d handled=%v), risking mutating mp.Read for non-recipient!", code, handled)
	}
	if flaky.readCalled {
		t.Fatalf("tryMailReadWithConfirm invoked mutating mp.Read after mp.Get error")
	}
}
