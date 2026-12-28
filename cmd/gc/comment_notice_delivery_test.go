package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// bdAs runs one `gc bd` command as a session, "" for a person at a terminal.
func (e *commentNoticeTestEnv) bdAs(t *testing.T, sessionID, actor string, args ...string) (code int, stderr string) {
	t.Helper()
	t.Setenv("GC_SESSION_ID", sessionID)
	t.Setenv("BEADS_ACTOR", actor)
	var out, errOut bytes.Buffer
	code = doBd(args, &out, &errOut)
	return code, errOut.String()
}

// heldTicketState is a ticket the live session sess-worker holds, beside the
// live session sess-reviewer.
func heldTicketState(ticketID string, comments ...testFakeComment) testFakeBdState {
	return testFakeBdState{
		Beads: map[string]testFakeBdRecord{
			"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", ticketID),
			"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
			ticketID:        makeFakeWorkRecord(ticketID, "in_progress", "worker", "sess-worker"),
		},
		Comments: map[string][]testFakeComment{ticketID: append([]testFakeComment{}, comments...)},
	}
}

func commentBy(ticketID, id, author, text string) testFakeComment {
	return testFakeComment{ID: id, IssueID: ticketID, Author: author, Text: text, CreatedAt: "2026-12-10T03:41:00Z"}
}

func writeFakeBdState(t *testing.T, path string, st testFakeBdState) {
	t.Helper()
	if st.NextID == 0 {
		st.NextID = 100
	}
	if st.Comments == nil {
		st.Comments = map[string][]testFakeComment{}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func noticeTitles(msgs []testFakeBdRecord) []string {
	var titles []string
	for _, m := range msgs {
		titles = append(titles, m.Title)
	}
	return titles
}

func queuedNudgeSessions(t *testing.T, cityPath string) []string {
	t.Helper()
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatalf("reading the nudge queue of %s: %v", cityPath, err)
	}
	var sessions []string
	for _, item := range state.Pending {
		sessions = append(sessions, item.SessionID)
	}
	return sessions
}

// TestCommentNoticeWakesOnlyTheTicketsOwnCity runs a command in one city on a
// ticket of another. Both cities have a session that answers to "worker".
func TestCommentNoticeWakesOnlyTheTicketsOwnCity(t *testing.T) {
	far := setupCommentNoticeCity(t, true, heldTicketState("t-far"))
	useRealCommentNoticeWake(t)
	far.ownLedgerFile(t)
	near := setupSecondCity(t, far)

	code, stderr := far.bdAs(t, "sess-near-caller", "reviewer", "--city", far.cityDir, "comments", "add", "t-far", "review note")
	if code != 0 {
		t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
	}
	if got := queuedNudgeSessions(t, near.cityDir); len(got) != 0 {
		t.Errorf("the caller's city was asked to wake %v for another city's mail", got)
	}
	if got := queuedNudgeSessions(t, far.cityDir); len(got) != 1 || got[0] != "sess-worker" {
		t.Errorf("the ticket's city was asked to wake %v, want sess-worker; stderr=%q", got, stderr)
	}
	msgs := far.messageBeads(t)
	if len(msgs) != 1 {
		t.Fatalf("notices in the ticket's city = %d, want 1", len(msgs))
	}
	// The caller's session ID means nothing in the ticket's city.
	if got := msgs[0].Metadata["mail.sender_session"]; got != "" {
		t.Errorf("mail.sender_session = %q, a session of another city", got)
	}
}

func TestCommentNoticeNamesTheCommentThatWasAdded(t *testing.T) {
	beside := func(t *testing.T, ticketID string) {
		t.Helper()
		raw, err := json.Marshal(commentBy(ticketID, "c-beside", "coordinator", "the other reviewer's note"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("BD_TEST_COMMENT_BESIDE", string(raw))
	}
	for name, args := range map[string][]string{
		"text output": {"comments", "add", "t-two", "my own note"},
		"JSON output": {"comments", "add", "t-two", "my own note", "--json"},
		"short verb":  {"comment", "t-two", "my own note"},
	} {
		t.Run("another add lands before anybody reads/"+name, func(t *testing.T) {
			env := setupCommentNoticeCity(t, true, heldTicketState("t-two"))
			beside(t, "t-two")
			if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", args...); code != 0 {
				t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
			}
			msgs := env.messageBeads(t)
			if len(msgs) != 1 || msgs[0].Description != "my own note" {
				t.Fatalf("notices = %v, want the one for this command's comment", noticeTitles(msgs))
			}
			if want := "COMMENT on t-two (1 of 2): my own note"; msgs[0].Title != want {
				t.Errorf("subject = %q, want %q", msgs[0].Title, want)
			}
		})
	}

	t.Run("a file beside a comment by the same author loses neither", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-two"))
		raw, err := json.Marshal(commentBy("t-two", "c-beside", "reviewer", "the first file"))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("BD_TEST_COMMENT_BESIDE", string(raw))
		note := filepath.Join(t.TempDir(), "note.txt")
		if err := os.WriteFile(note, []byte("the second file"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-two", "-f", note); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		if msgs := env.messageBeads(t); len(msgs) != 2 {
			t.Fatalf("notices = %v, want one for each comment", noticeTitles(msgs))
		}
	})

	t.Run("an abbreviated ticket ID", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-abbreviated"))
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "abbrev", "found it"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 || !strings.HasPrefix(msgs[0].Title, "COMMENT on t-abbreviated ") {
			t.Fatalf("notices = %v, want one that names t-abbreviated", noticeTitles(msgs))
		}
	})
}

// TestCommentNoticeLeavesAPipeToBd gives bd a file it can read once.
func TestCommentNoticeLeavesAPipeToBd(t *testing.T) {
	env := setupCommentNoticeCity(t, true, heldTicketState("t-pipe"))
	pipe := filepath.Join(t.TempDir(), "note")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	write := func(text string) {
		f, err := os.OpenFile(pipe, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_, _ = f.WriteString(text)
		_ = f.Close()
	}
	go write("written once")
	done := make(chan int, 1)
	t.Setenv("GC_SESSION_ID", "sess-reviewer")
	t.Setenv("BEADS_ACTOR", "reviewer")
	var stdout, stderr bytes.Buffer
	go func() { done <- doBd([]string{"comments", "add", "t-pipe", "-f", pipe}, &stdout, &stderr) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr.String())
		}
	case <-time.After(30 * time.Second):
		write("a second writer, to let the command end")
		<-done
		t.Fatal("gc opened the pipe again after bd had read it, and waited for a second writer")
	}
	if msgs := env.messageBeads(t); len(msgs) != 1 || msgs[0].Description != "written once" {
		t.Fatalf("notices = %+v, want one with the text bd saved", msgs)
	}
}

func TestCommentNoticeThatCouldNotBeSentIsKept(t *testing.T) {
	pendingOf := func(t *testing.T, env *commentNoticeTestEnv) int {
		t.Helper()
		n := 0
		for key, value := range env.loadState(t).Beads["t-late"].Metadata {
			if strings.HasPrefix(key, "gc.comment_notice_pending.") && value != "" {
				n++
			}
		}
		return n
	}
	fail := func(t *testing.T, failure string) *commentNoticeTestEnv {
		t.Helper()
		env := setupCommentNoticeCity(t, true, heldTicketState("t-late"))
		t.Setenv("BD_TEST_FAIL", failure)
		code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-late", "read this before you close")
		if code != 0 {
			t.Fatalf("the comment was saved, so its exit must stay 0; got %d", code)
		}
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Fatalf("notices = %v, want none while the mail store fails", noticeTitles(msgs))
		}
		if !strings.Contains(stderr, "the comment on t-late is saved") || !strings.Contains(stderr, "may not have been told") {
			t.Errorf("stderr does not say which part succeeded: %q", stderr)
		}
		if got := pendingOf(t, env); got != 1 {
			t.Errorf("kept notices = %d, want 1", got)
		}
		t.Setenv("BD_TEST_FAIL", "")
		return env
	}
	for _, failure := range []string{"mail-create", "mail-lookup", "session-list", "show"} {
		t.Run(failure+"/the next dispatch check sends it", func(t *testing.T) {
			env := fail(t, failure)
			for range 2 {
				var stdout, stderr bytes.Buffer
				if code := cmdDispatchTick(&stdout, &stderr); code != 0 {
					t.Fatalf("tick exit = %d; stderr=%q", code, stderr.String())
				}
			}
			msgs := env.messageBeads(t)
			if len(msgs) != 1 || msgs[0].Title != "COMMENT on t-late (1 of 1): read this before you close" {
				t.Fatalf("notices after two checks = %v, want the kept one, once", noticeTitles(msgs))
			}
			if got := msgs[0].Metadata["mail.sender_session"]; got != "sess-reviewer" {
				t.Errorf("mail.sender_session = %q, want the session that commented", got)
			}
			if got := pendingOf(t, env); got != 0 {
				t.Errorf("kept notices after the check = %d, want 0", got)
			}
		})
	}
	t.Run("the next comment sends it", func(t *testing.T) {
		env := fail(t, "mail-create")
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-late", "a second note"); code != 0 || stderr != "" {
			t.Fatalf("second comment = %d; stderr=%q", code, stderr)
		}
		if msgs := env.messageBeads(t); len(msgs) != 2 {
			t.Fatalf("notices = %v, want both comments", noticeTitles(msgs))
		}
		if got := pendingOf(t, env); got != 0 {
			t.Errorf("kept notices = %d, want 0", got)
		}
	})
}

// TestCommentNoticeAnswersToTheSessionThatCommented holds the reply address and
// the session a confirmation is tracked for to one session.
func TestCommentNoticeAnswersToTheSessionThatCommented(t *testing.T) {
	t.Run("an author name that is the holder's", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-name"))
		if code, stderr := env.bdAs(t, "sess-reviewer", "worker", "comments", "add", "t-name", "wait for the ruling"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("notices = %d, want 1", len(msgs))
		}
		m := msgs[0]
		if m.From != "reviewer" || m.Metadata["mail.from_session_id"] != "sess-reviewer" || m.Metadata["mail.sender_session"] != "sess-reviewer" {
			t.Errorf("a reply goes to %q (session %q) and the confirmation to %q; want the session that commented for all",
				m.From, m.Metadata["mail.from_session_id"], m.Metadata["mail.sender_session"])
		}
		if want := "COMMENT on t-name (1 of 1) by worker: wait for the ruling"; m.Title != want {
			t.Errorf("subject = %q, want %q", m.Title, want)
		}
	})
	t.Run("a person whose name is the holder's", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-person"))
		if code, stderr := env.bdAs(t, "", "worker", "comments", "add", "t-person", "from a terminal"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 || msgs[0].From != "human" || msgs[0].Metadata["mail.sender_session"] != "" {
			t.Fatalf("notices = %+v, want one from human with no sender session", msgs)
		}
		if want := "COMMENT on t-person (1 of 1) by worker: from a terminal"; msgs[0].Title != want {
			t.Errorf("subject = %q, want %q", msgs[0].Title, want)
		}
	})
}

// TestCommentHolderIsTheTicketsCurrentOne claims without gc's hook, and leaves a
// session behind that still names the ticket as its last claim.
func TestCommentHolderIsTheTicketsCurrentOne(t *testing.T) {
	t.Run("a claim by gc bd update --claim", func(t *testing.T) {
		state := heldTicketState("t-plain")
		state.Beads["sess-worker"] = makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "")
		state.Beads["t-plain"] = makeFakeWorkRecord("t-plain", "open", "", "")
		env := setupCommentNoticeCity(t, true, state)
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "update", "t-plain", "--claim"); code != 0 {
			t.Fatalf("claim exit = %d; stderr=%q", code, stderr)
		}
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-plain", "one more thing"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		if msgs := env.messageBeads(t); len(msgs) != 1 || msgs[0].Assignee != "sess-worker" {
			t.Errorf("notices = %+v, want one to sess-worker", msgs)
		}
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-plain"); code == 0 || !strings.Contains(stderr, "one more thing") {
			t.Errorf("the holder's first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
		}
	})
	t.Run("a ticket another session has taken over", func(t *testing.T) {
		state := heldTicketState("t-moved")
		// The former holder's row still names t-moved. The new holder claimed
		// it without gc's hook, so its own row names nothing.
		state.Beads["sess-worker"] = makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "")
		state.Beads["sess-a-former"] = makeFakeSessionRecord("sess-a-former", "former", "worker", "active", "t-moved")
		moved := makeFakeWorkRecord("t-moved", "in_progress", "worker", "sess-a-former")
		state.Beads["t-moved"] = moved
		env := setupCommentNoticeCity(t, true, state)
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-moved", "for whoever holds it now"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		msgs := env.messageBeads(t)
		if len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
			t.Errorf("notices = %+v, want one to the session that holds the ticket now", msgs)
		}
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-moved"); code == 0 {
			t.Errorf("the holder's first close passed past an unseen comment; stderr=%q", stderr)
		}
		if code, stderr := env.bdAs(t, "sess-a-former", "former", "close", "t-moved"); code != 0 {
			t.Errorf("the former holder's close = %d, want it to pass like any other session's; stderr=%q", code, stderr)
		}
	})
}

func TestCommentNoticePendingKeyIsOneBdAccepts(t *testing.T) {
	if got, want := pendingCommentNoticeKey("0198-ab.c/d"), beadmeta.CommentNoticePendingMetadataPrefix+"0198_ab_c_d"; got != want {
		t.Errorf("key = %q, want %q", got, want)
	}
}

// TestCommentNoticeWakeKeepsAnEarlierAcknowledgement has the holder read its
// mail while the command that sent it is still asking for the turn.
func TestCommentNoticeWakeKeepsAnEarlierAcknowledgement(t *testing.T) {
	env := setupCommentNoticeCity(t, true, heldTicketState("t-ack"))
	stubCommentNoticeWake(t, func(_, _, messageID string) {
		store, err := openCityStoreAt(env.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store) }()
		if err := recordMailAck(store, nil, messageID, "sess-worker", "1", mailAckKindInjected, time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-ack", "read at once"); code != 0 || stderr != "" {
		t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
	}
	msgs := env.messageBeads(t)
	if len(msgs) != 1 {
		t.Fatalf("notices = %v, want 1", noticeTitles(msgs))
	}
	var got []string
	for _, a := range parseMailAttempts(msgs[0].Metadata[mailAttemptsMetadataKey]) {
		got = append(got, a.How+" "+a.Session)
	}
	if want := []string{"ack sess-worker", "notify sess-worker"}; !slices.Equal(got, want) {
		t.Errorf("mail.attempts = %v, want %v: the wake erased what was recorded before it returned", got, want)
	}
}

// TestCommentNoticeIsForTheHolderAlone gives a name one session had to the
// session that holds the ticket now.
func TestCommentNoticeIsForTheHolderAlone(t *testing.T) {
	state := heldTicketState("t-named")
	former := makeFakeSessionRecord("sess-former", "retired", "worker", "active", "")
	former.Metadata["alias_history"] = "worker"
	state.Beads["sess-former"] = former
	state.Beads["gc-60"] = testFakeBdRecord{
		ID: "gc-60", Title: "for the former holder", Status: "open", IssueType: "message", Assignee: "retired", From: "reviewer",
		CreatedAt: "2026-12-10T03:30:00Z", UpdatedAt: "2026-12-10T03:30:00Z", Labels: []string{"thread:thread-60"},
	}
	env := setupCommentNoticeCity(t, true, state)
	if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-named", "for the holder only"); code != 0 || stderr != "" {
		t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
	}
	msgs := slices.DeleteFunc(env.messageBeads(t), func(m testFakeBdRecord) bool { return m.ID == "gc-60" })
	if len(msgs) != 1 {
		t.Fatalf("notices = %v, want 1", noticeTitles(msgs))
	}
	notice := msgs[0]
	if notice.Assignee != "sess-worker" || notice.Metadata["mail.to_display"] != "worker" {
		t.Errorf("the notice is stored under %q and shown as for %q, want sess-worker and worker", notice.Assignee, notice.Metadata["mail.to_display"])
	}
	as := func(id, alias string) {
		t.Setenv("GC_SESSION_ID", id)
		t.Setenv("GC_ALIAS", alias)
		t.Setenv("GC_AGENT", alias)
	}
	as("sess-former", "retired")
	if inbox := mustRunMailTestCommand(t, "mail", "inbox"); strings.Contains(inbox, notice.ID) || !strings.Contains(inbox, "gc-60") {
		t.Errorf("the inbox of the session that gave the name up is to show its own mail gc-60 and not the notice %s:\n%s", notice.ID, inbox)
	}
	_, _, _ = runMailTestCommand("mail", "read", notice.ID)
	if got := env.loadState(t).Beads[notice.ID].Metadata; got["mail.ack_at"] != "" || got["mail.ack_session"] != "" {
		t.Errorf("the session that gave the name up acknowledged the notice: %v", got)
	}
	as("sess-worker", "worker")
	if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, notice.ID) {
		t.Errorf("the holder's inbox lacks the notice:\n%s", inbox)
	}
	mustRunMailTestCommand(t, "mail", "read", notice.ID)
	if got := env.loadState(t).Beads[notice.ID].Metadata["mail.ack_session"]; got != "sess-worker" {
		t.Errorf("mail.ack_session = %q after the holder read the notice, want sess-worker", got)
	}
}

// TestMailCheckAndCountAreForTheHolderAlone asks how much mail a session has
// after it gave its name to the session that then gets a notice.
func TestMailCheckAndCountAreForTheHolderAlone(t *testing.T) {
	setup := func(t *testing.T, id, alias string) *commentNoticeTestEnv {
		t.Helper()
		state := heldTicketState("t-named")
		former := makeFakeSessionRecord("sess-former", "retired", "worker", "active", "")
		former.Metadata["alias_history"] = "worker"
		state.Beads["sess-former"] = former
		env := setupCommentNoticeCity(t, true, state)
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-named", "for the holder only"); code != 0 || stderr != "" {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		t.Setenv("GC_SESSION_ID", id)
		t.Setenv("GC_ALIAS", alias)
		t.Setenv("GC_AGENT", alias)
		return env
	}
	t.Run("the session that gave the name up", func(t *testing.T) {
		setup(t, "sess-former", "retired")
		for _, args := range [][]string{{"mail", "check"}, {"mail", "check", "retired"}} {
			if stdout, stderr, code := runMailTestCommand(args...); code != 1 || stdout != "" {
				t.Errorf("gc %v = %d, %q; want 1 and no mail; stderr=%q", args, code, stdout, stderr)
			}
		}
		for _, args := range [][]string{{"mail", "count"}, {"mail", "count", "retired"}} {
			if got := mustRunMailTestCommand(t, args...); !strings.HasPrefix(got, "0 total, 0 unread") {
				t.Errorf("gc %v = %q, want no mail", args, got)
			}
		}
	})
	t.Run("the holder", func(t *testing.T) {
		env := setup(t, "sess-worker", "worker")
		if got := mustRunMailTestCommand(t, "mail", "check"); !strings.HasPrefix(got, "1 unread") {
			t.Errorf("gc mail check = %q, want the notice", got)
		}
		if got := mustRunMailTestCommand(t, "mail", "count"); !strings.HasPrefix(got, "1 total, 1 unread") {
			t.Errorf("gc mail count = %q, want the notice", got)
		}
		state := env.loadState(t)
		changeRecord(env.messageBeads(t)[0].ID, func(r *testFakeBdRecord) { r.Labels = append(r.Labels, "read") })(state.Beads)
		writeFakeBdState(t, env.statePath, state)
		if got := mustRunMailTestCommand(t, "mail", "count"); !strings.HasPrefix(got, "1 total, 0 unread") {
			t.Errorf("gc mail count = %q, want the notice it has read in the total", got)
		}
	})
	t.Run("a server that looks names up is not asked", func(t *testing.T) {
		setup(t, "sess-former", "retired")
		check, count := mailCheckAPIClient, mailCountAPIClient
		t.Cleanup(func() { mailCheckAPIClient, mailCountAPIClient = check, count })
		mailCheckAPIClient = func(string) (*api.Client, string) {
			t.Error("gc mail check asked the server")
			return nil, "test"
		}
		mailCountAPIClient = func(string) (*api.Client, string) {
			t.Error("gc mail count asked the server")
			return nil, "test"
		}
		_, _, _ = runMailTestCommand("mail", "check")
		_, _, _ = runMailTestCommand("mail", "count")
	})
}

// TestCommentNoticeStoredUnderANameIsNotSentTwice sends the notice of a comment
// that an earlier gc stored under the holder's name.
func TestCommentNoticeStoredUnderANameIsNotSentTwice(t *testing.T) {
	for name, tc := range map[string]struct {
		status string
		notify string
		woken  int
	}{
		"finished":              {"open", "true", 0},
		"finished and archived": {"closed", "true", 0},
		"stored and no more":    {"open", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			state := heldTicketState("t-old", commentBy("t-old", "c-1", "reviewer", "sent before"))
			state.Beads["gc-50"] = testFakeBdRecord{
				ID: "gc-50", Title: "COMMENT on t-old (1 of 1): sent before", Status: tc.status, IssueType: "message",
				CreatedAt: "2026-12-10T03:42:00Z", UpdatedAt: "2026-12-10T03:42:00Z", Assignee: "worker", From: "reviewer",
				Description: "sent before", Labels: []string{"thread:thread-1"},
				Metadata: map[string]string{"mail.dedup_key": "comment:t-old:c-1", "mail.notify": tc.notify},
			}
			env := setupCommentNoticeCity(t, true, state)
			replayCommentNotice(t, env, "t-old", "sess-reviewer")
			if msgs := env.messageBeads(t); len(msgs) != 1 || msgs[0].Metadata["mail.notify"] != "true" {
				t.Errorf("notices = %+v, want the one stored before, marked for notify", msgs)
			}
			if len(env.notifyCalls) != tc.woken {
				t.Errorf("asked for a turn %d times, want %d", len(env.notifyCalls), tc.woken)
			}
		})
	}
}

// filesBelow returns every file below dirs with its mode, time and content.
func filesBelow(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range dirs {
		if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			content := []byte{}
			if info.Mode().IsRegular() {
				if content, err = os.ReadFile(path); err != nil {
					return err
				}
			}
			files[path] = fmt.Sprintf("%s %s %x", info.Mode(), info.ModTime(), sha256.Sum256(content))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// fromRegisteredRig gives a city a rig, puts the city in the registry of cities, and
// leaves the shell in the rig with nothing that names the city.
func fromRegisteredRig(t *testing.T, cityDir string, inInclude bool) {
	t.Helper()
	const rig = "[[rigs]]\nname = \"own\"\nprefix = \"own\"\n"
	cityFile := filepath.Join(cityDir, "city.toml")
	if inInclude {
		appendToFile(t, filepath.Join(cityDir, "rigs.toml"), rig)
		city, err := os.ReadFile(cityFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cityFile, append([]byte("include = [\"rigs.toml\"]\n\n"), city...), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		appendToFile(t, cityFile, "\n"+rig)
	}
	dir := t.TempDir()
	appendToFile(t, filepath.Join(cityDir, ".gc", "site.toml"), fmt.Sprintf("[[rig]]\nname = \"own\"\npath = %q\n", dir))
	registerCityForRigResolution(t, os.Getenv("GC_HOME"), cityDir, "near")
	cityFlag = ""
	for _, name := range []string{"GC_CITY", "GC_CITY_PATH", "GC_CITY_ROOT", "GC_DIR", "GC_RIG"} {
		t.Setenv(name, "")
	}
	setCwd(t, dir)
}

// TestMailCountWhereTheConfigDoesNotLoad counts, while a server answers, the mail of a
// session that gave its name to the holder of a notice. city.toml has the switch on, and
// the config as a whole does not load: gc then knows no session's own addresses.
func TestMailCountWhereTheConfigDoesNotLoad(t *testing.T) {
	for name, spoil := range map[string]func(city string) string{
		"an include is not there":          func(city string) string { return "include = [\"gone.toml\"]\n\n" + city },
		"another table has a wrong value":  func(city string) string { return city + "\n[[github.pr_monitor]]\nname = \"m\"\n" },
		"another table has another's type": func(city string) string { return city + "\n[daemon]\npatrol_interval = [1]\n" },
	} {
		t.Run(name, func(t *testing.T) {
			state := heldTicketState("t-named")
			former := makeFakeSessionRecord("sess-former", "retired", "worker", "active", "")
			former.Metadata["alias_history"] = "worker"
			state.Beads["sess-former"] = former
			env := setupCommentNoticeCity(t, true, state)
			if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-named", "for the holder only"); code != 0 || stderr != "" {
				t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
			}
			client := inProcessMailClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"total":7,"unread":3}`))
			}))
			orig := mailCountAPIClient
			mailCountAPIClient = func(string) (*api.Client, string) { return client, "" }
			t.Cleanup(func() { mailCountAPIClient = orig })
			t.Setenv("GC_SESSION_ID", "sess-former")
			t.Setenv("GC_ALIAS", "retired")
			t.Setenv("GC_AGENT", "retired")
			count := func() (stdout, stderr string, code int) {
				var out, errOut bytes.Buffer
				code = run([]string{"mail", "count"}, &out, &errOut)
				return out.String(), errOut.String(), code
			}
			if stdout, stderr, code := count(); code != 0 || !strings.HasPrefix(stdout, "0 total, 0 unread") {
				t.Fatalf("gc mail count = %d, %q; want the session's own mail, none; stderr=%q", code, stdout, stderr)
			}
			cityFile := filepath.Join(env.cityDir, "city.toml")
			city, err := os.ReadFile(cityFile)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cityFile, []byte(spoil(string(city))), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := loadCityConfig(env.cityDir); err == nil {
				t.Fatal("the config still loads: the test would prove nothing")
			}
			if stdout, stderr, code := count(); code != 0 || !strings.HasPrefix(stdout, "7 total, 3 unread") {
				t.Errorf("gc mail count = %d, %q; want the server's numbers; stderr=%q", code, stdout, stderr)
			}
		})
	}
}

// TestMailCountFromTheServerTouchesNoFile counts mail with [dispatch] confirm off and
// a server that answers, in cities whose generated files another command would mend.
func TestMailCountFromTheServerTouchesNoFile(t *testing.T) {
	const served = "7 total, 3 unread for worker\n"
	// As the program runs it: a root command made for a test loads the config by itself.
	count := func() (stdout, stderr string, code int) {
		var out, errOut bytes.Buffer
		code = run([]string{"mail", "count", "worker"}, &out, &errOut)
		return out.String(), errOut.String(), code
	}
	setup := func(t *testing.T) (cityDir, cache string) {
		t.Helper()
		t.Setenv("GC_HOME", filepath.Join(t.TempDir(), "gc-home"))
		env := setupCommentNoticeCity(t, false, testFakeBdState{})
		materializeBuiltinPacksForTest(t, env.cityDir)
		client := inProcessMailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/mail/count") {
				t.Errorf("the server was asked for %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total":7,"unread":3}`))
		}))
		orig := mailCountAPIClient
		mailCountAPIClient = func(string) (*api.Client, string) { return client, "" }
		t.Cleanup(func() { mailCountAPIClient = orig })
		return env.cityDir, os.Getenv("GC_HOME")
	}
	write := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for name, stale := range map[string]func(t *testing.T, cityDir string){
		"a retired pack tree that nothing refers to": func(t *testing.T, cityDir string) {
			write(t, filepath.Join(cityDir, ".gc", "system", "packs", "core", "pack.toml"), "[pack]\nname = \"core\"\nschema = 2\n")
		},
		"an older generated script": func(t *testing.T, cityDir string) {
			write(t, gcBeadsBdScriptPath(cityDir), "#!/bin/sh\nexec /an/older/target \"$@\"\n")
		},
		"a changed file in the pack cache": func(t *testing.T, _ string) {
			write(t, bundledGcBeadsBdScriptForTest(t), "#!/bin/sh\necho changed\n")
		},
		"no pack cache yet, as after an update of gc": func(t *testing.T, _ string) {
			if err := os.RemoveAll(filepath.Join(os.Getenv("GC_HOME"), "cache", "repos")); err != nil {
				t.Fatal(err)
			}
		},
		"a config that cannot be parsed": func(t *testing.T, cityDir string) {
			write(t, filepath.Join(cityDir, "city.toml"), "[workspace\nnot toml")
		},
		"an include that is not there": func(t *testing.T, cityDir string) {
			city, err := os.ReadFile(filepath.Join(cityDir, "city.toml"))
			if err != nil {
				t.Fatal(err)
			}
			list, rest := "include = [", string(city)
			if more, ok := strings.CutPrefix(rest, list); ok {
				list, rest = list+"\"gone.toml\", ", more
			} else {
				list += "\"gone.toml\"]\n\n"
			}
			write(t, filepath.Join(cityDir, "city.toml"), list+rest)
		},
	} {
		requireUntouched := func(t *testing.T, cityDir, cache string) {
			t.Helper()
			stale(t, cityDir)
			config.ResetRemoteCacheValidationCache()
			builtinRuntimeReadyCache.Delete(normalizePathForCompare(cityDir)) // as in a new process
			before := filesBelow(t, cityDir, cache)
			stdout, stderr, code := count()
			if code != 0 || stdout != served || stderr != "" {
				t.Errorf("gc mail count = %d, %q; want the server's numbers; stderr=%q", code, stdout, stderr)
			}
			after := filesBelow(t, cityDir, cache)
			var changed []string
			for path := range after {
				if after[path] != before[path] {
					changed = append(changed, path+" written")
				}
			}
			for path := range before {
				if after[path] == "" {
					changed = append(changed, path+" removed")
				}
			}
			if len(changed) > 0 {
				t.Errorf("%d files changed, the first: %s", len(changed), slices.Min(changed))
			}
		}
		t.Run(name, func(t *testing.T) {
			cityDir, cache := setup(t)
			requireUntouched(t, cityDir, cache)
		})
		for declared, inInclude := range map[string]bool{"city.toml": false, "an include": true} {
			t.Run(name+", from a registered rig that "+declared+" declares", func(t *testing.T) {
				cityDir, cache := setup(t)
				fromRegisteredRig(t, cityDir, inInclude)
				requireUntouched(t, cityDir, cache)
			})
		}
	}
	const switchOn = "\n[dispatch]\nconfirm = \"on\"\n"
	t.Run("the switch is on", func(t *testing.T) {
		cityDir, _ := setup(t)
		appendToFile(t, filepath.Join(cityDir, "city.toml"), switchOn)
		if stdout, stderr, _ := count(); stdout == served {
			t.Errorf("gc mail count = %q, the server's answer; want the store's; stderr=%q", stdout, stderr)
		}
	})
	t.Run("the switch is on and the pack cache is damaged", func(t *testing.T) {
		cityDir, cache := setup(t)
		appendToFile(t, filepath.Join(cityDir, "city.toml"), switchOn)
		markers, err := filepath.Glob(filepath.Join(cache, "cache", "repos", "*", ".gc-bundled-pack-cache.toml"))
		if err != nil || len(markers) == 0 {
			t.Fatalf("no marker of a pack cache: %v", err)
		}
		for _, marker := range markers {
			write(t, marker, "content_hash = \"damaged\"\n")
		}
		config.ResetRemoteCacheValidationCache()
		builtinRuntimeReadyCache.Delete(normalizePathForCompare(cityDir))
		if stdout, stderr, _ := count(); stdout == served {
			t.Errorf("gc mail count = %q, the server's answer; want the store's; stderr=%q", stdout, stderr)
		}
	})
	t.Run("the switch is on beside a table that needs an include", func(t *testing.T) {
		cityDir, _ := setup(t)
		appendToFile(t, filepath.Join(cityDir, "rigs.toml"), "[[rigs]]\nname = \"own\"\nprefix = \"own\"\n")
		city, err := os.ReadFile(filepath.Join(cityDir, "city.toml"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(cityDir, "city.toml"), "include = [\"rigs.toml\"]\n\n"+string(city)+switchOn+
			"\n[[github.pr_monitor]]\nname = \"m\"\nowner = \"o\"\nrepo = \"r\"\nbase_branches = [\"main\"]\nrig = \"own\"\nrepair_route = \"worker\"\n")
		if cfg, err := loadCityConfig(cityDir); err != nil || !cfg.Dispatch.ConfirmEnabled() {
			t.Fatalf("the config does not load with the switch on (%v): the test would prove nothing", err)
		}
		if stdout, stderr, _ := count(); stdout == served {
			t.Errorf("gc mail count = %q, the server's answer; want the store's; stderr=%q", stdout, stderr)
		}
	})
	t.Run("an include has the switch", func(t *testing.T) {
		cityDir, _ := setup(t)
		appendToFile(t, filepath.Join(cityDir, "confirm.toml"), switchOn)
		city, err := os.ReadFile(filepath.Join(cityDir, "city.toml"))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(cityDir, "city.toml"), "include = [\"confirm.toml\"]\n\n"+string(city))
		cfg, err := loadCityConfig(cityDir)
		if err != nil {
			t.Fatal(err)
		}
		if stdout, stderr, _ := count(); (stdout == served) == cfg.Dispatch.ConfirmEnabled() {
			t.Errorf("gc mail count = %q while the switch reads on = %v for the rest of gc; stderr=%q", stdout, cfg.Dispatch.ConfirmEnabled(), stderr)
		}
	})
}
