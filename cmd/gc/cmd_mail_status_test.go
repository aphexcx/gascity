package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
)

func TestMailStatusAndSentSubcommandsRegistered(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	for _, sub := range []string{"status", "sent"} {
		cmd, _, err := root.Find([]string{"mail", sub})
		if err != nil || cmd == nil || cmd.Name() != sub {
			t.Fatalf("root.Find(mail %s) = (%v, %v), want %s subcommand", sub, cmd, err, sub)
		}
	}
}

func TestMailStatusPrintsAllFiveStates(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "mayor", "worker", "asleep-lane")
	_ = cityPath
	workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "7", "")
	asleepSess := createTestSessionBead(t, store, "asleep-lane", "asleep-lane", "asleep", "1", "")
	mp := beadmail.New(store)

	// 1. pending: stored, no turn asked / asleep waiting for wake.
	mPending, err := mp.Send("mayor", "asleep-lane", "pending sub", "pending body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mPending.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": asleepSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. in_flight: reminder attempt recorded for live incarnation, not yet acked.
	mInFlight, err := mp.Send("mayor", "worker", "inflight sub", "inflight body")
	if err != nil {
		t.Fatal(err)
	}
	attemptsJSON := `[{"session":"` + workerSess.ID + `","incarnation":"7","at":"` + time.Now().UTC().Format(time.RFC3339) + `","how":"notify"}]`
	if err := store.SetMetadataBatch(mInFlight.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": workerSess.ID,
		"mail.attempts":       attemptsJSON,
	}); err != nil {
		t.Fatal(err)
	}

	// 3a. acked (shown to incarnation 7, not read).
	mAckedShown, err := mp.Send("mayor", "worker", "shown sub", "shown body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mAckedShown.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.ack_at":          "2026-12-09T04:13:20Z",
		"mail.ack_session":     workerSess.ID,
		"mail.ack_incarnation": "7",
		"mail.ack_kind":        "injected",
	}); err != nil {
		t.Fatal(err)
	}

	// 3b. acked (rendered_transcript — shown in its prompt, incarnation 7, not read).
	mAckedTranscript, err := mp.Send("mayor", "worker", "transcript sub", "transcript body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mAckedTranscript.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.ack_at":          "2026-12-09T04:13:40Z",
		"mail.ack_session":     workerSess.ID,
		"mail.ack_incarnation": "7",
		"mail.ack_kind":        "rendered_transcript",
	}); err != nil {
		t.Fatal(err)
	}

	// 3c. acked (read — final).
	mAckedRead, err := mp.Send("mayor", "worker", "read sub", "read body")
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.MarkRead(mAckedRead.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mAckedRead.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.ack_at":          "2026-12-09T04:14:00Z",
		"mail.ack_session":     workerSess.ID,
		"mail.ack_incarnation": "7",
		"mail.ack_kind":        "read",
	}); err != nil {
		t.Fatal(err)
	}

	// 4. overdue: sent > 3m ago, unacked.
	mOverdue, err := mp.Send("mayor", "worker", "overdue sub", "overdue body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mOverdue.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": workerSess.ID,
		"mail.sent_at":        time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	// 5. returned: reader ended and mail returned.
	mReturned, err := mp.Send("mayor", "worker", "returned sub", "returned body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mReturned.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.returned_at":     "2026-12-09T04:15:00Z",
		"mail.returned_reason": "reader_ended",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mp.Archive(mReturned.ID); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		id         string
		wantState  string
		wantSubstr []string
	}{
		{id: mPending.ID, wantState: "pending", wantSubstr: []string{mPending.ID, "pending"}},
		{id: mInFlight.ID, wantState: "in_flight", wantSubstr: []string{mInFlight.ID, "in_flight"}},
		{id: mAckedShown.ID, wantState: "acked", wantSubstr: []string{mAckedShown.ID, "acked", workerSess.ID, "shown to incarnation 7, not read"}},
		{id: mAckedTranscript.ID, wantState: "acked", wantSubstr: []string{mAckedTranscript.ID, "acked", workerSess.ID, "shown in its prompt, incarnation 7, not read"}},
		{id: mAckedRead.ID, wantState: "acked", wantSubstr: []string{mAckedRead.ID, "acked", workerSess.ID, "(read)"}},
		{id: mOverdue.ID, wantState: "overdue", wantSubstr: []string{mOverdue.ID, "overdue"}},
		{id: mReturned.ID, wantState: "returned", wantSubstr: []string{mReturned.ID, "returned", "reader_ended"}},
	}
	for _, tc := range cases {
		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "status", tc.id})
		if err := root.Execute(); err != nil {
			t.Fatalf("gc mail status %s failed: %v; stderr=%q", tc.id, err, stderr.String())
		}
		out := stdout.String()
		for _, sub := range tc.wantSubstr {
			if !strings.Contains(out, sub) {
				t.Errorf("gc mail status %s stdout = %q, want substring %q", tc.id, out, sub)
			}
		}

		// Also check --json output carries the exact state.
		stdout.Reset()
		stderr.Reset()
		root = newRootCmd(&stdout, &stderr)
		root.SetArgs([]string{"mail", "status", tc.id, "--json"})
		if err := root.Execute(); err != nil {
			t.Fatalf("gc mail status %s --json failed: %v; stderr=%q", tc.id, err, stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
			t.Fatalf("unmarshal status json %q: %v", stdout.String(), err)
		}
		if got, _ := payload["state"].(string); got != tc.wantState {
			t.Errorf("gc mail status %s --json state = %q, want %q", tc.id, got, tc.wantState)
		}
	}
}

func TestMailSentUnackedListsOnlyWaitingMail(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "mayor", "worker")
	mayorSess := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
	workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "8", "")
	mp := beadmail.New(store)

	// Mail 1: unacked notify -> should appear in `gc mail sent --unacked`.
	mWaiting, err := mp.Send("mayor", "worker", "waiting", "body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mWaiting.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": workerSess.ID,
		"mail.sender_session": mayorSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	// Mail 2: shown to OLD incarnation 7, reader is now incarnation 8 -> back in_flight, MUST appear!
	mOldInc, err := mp.Send("mayor", "worker", "old inc", "body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mOldInc.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.sender_session":  mayorSess.ID,
		"mail.ack_at":          "2026-12-09T04:10:00Z",
		"mail.ack_session":     workerSess.ID,
		"mail.ack_incarnation": "7",
		"mail.ack_kind":        "injected",
	}); err != nil {
		t.Fatal(err)
	}

	// Mail 3: read -> must NOT appear in --unacked.
	mRead, err := mp.Send("mayor", "worker", "done", "body")
	if err != nil {
		t.Fatal(err)
	}
	if err := mp.MarkRead(mRead.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mRead.ID, map[string]string{
		"mail.notify":          "true",
		"mail.reader_session":  workerSess.ID,
		"mail.sender_session":  mayorSess.ID,
		"mail.ack_at":          "2026-12-09T04:12:00Z",
		"mail.ack_session":     workerSess.ID,
		"mail.ack_incarnation": "8",
		"mail.ack_kind":        "read",
	}); err != nil {
		t.Fatal(err)
	}

	// Mail 4: sent by someone else -> must NOT appear for mayor.
	mOther, err := mp.Send("worker", "mayor", "from worker", "body")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(mOther.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": mayorSess.ID,
		"mail.sender_session": workerSess.ID,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GC_SESSION_ID", mayorSess.ID)
	t.Setenv("GC_ALIAS", "mayor")
	t.Setenv("GC_AGENT", "mayor")

	var stdout, stderr bytes.Buffer
	root := newRootCmd(&stdout, &stderr)
	root.SetArgs([]string{"mail", "sent", "--unacked"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gc mail sent --unacked failed: %v; stderr=%q", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, mWaiting.ID) {
		t.Errorf("sent --unacked missing waiting mail %s:\n%s", mWaiting.ID, out)
	}
	if !strings.Contains(out, mOldInc.ID) {
		t.Errorf("sent --unacked missing old-incarnation mail %s:\n%s", mOldInc.ID, out)
	}
	if strings.Contains(out, mRead.ID) {
		t.Errorf("sent --unacked unexpectedly included read mail %s:\n%s", mRead.ID, out)
	}
	if strings.Contains(out, mOther.ID) {
		t.Errorf("sent --unacked unexpectedly included another sender's mail %s:\n%s", mOther.ID, out)
	}

	// Verify strictly read-only: no bead metadata changed.
	if b, err := store.Get(mWaiting.ID); err != nil || b.Status != "open" || b.Metadata["mail.ack_at"] != "" {
		t.Fatalf("gc mail sent --unacked mutated %s: err=%v bead=%+v", mWaiting.ID, err, b)
	}
	_ = beads.ListQuery{}
}
