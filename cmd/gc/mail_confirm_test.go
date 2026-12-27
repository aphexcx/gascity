package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// asMailTestSession makes the rest of the test run as sess.
func asMailTestSession(t *testing.T, sess beads.Bead) {
	t.Helper()
	t.Setenv("GC_SESSION_ID", sess.ID)
	t.Setenv("GC_ALIAS", sess.Metadata["alias"])
	t.Setenv("GC_AGENT", sess.Metadata["alias"])
}

// asPerson makes the rest of the test run outside any session.
func asPerson(t *testing.T) {
	t.Helper()
	for _, key := range []string{"GC_SESSION_ID", "GC_ALIAS", "GC_AGENT"} {
		t.Setenv(key, "")
	}
}

// runMailTestCommand runs one gc command line in process.
func runMailTestCommand(args ...string) (stdout, stderr string, code int) {
	var out, errOut bytes.Buffer
	root := newRootCmd(&out, &errOut)
	root.SetArgs(args)
	code = commandExitCode(root.Execute())
	return out.String(), errOut.String(), code
}

// mustRunMailTestCommand is runMailTestCommand for a command that must succeed.
func mustRunMailTestCommand(t *testing.T, args ...string) (stdout string) {
	t.Helper()
	stdout, stderr, code := runMailTestCommand(args...)
	if code != 0 {
		t.Fatalf("gc %s = %d; stdout=%q stderr=%q", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

func openMailTestStore(t *testing.T, cityPath string) beads.Store {
	t.Helper()
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(store) })
	return store
}

// storedMail returns the city's messages, archived ones too, by subject.
func storedMail(t *testing.T, cityPath string) map[string]beads.Bead {
	t.Helper()
	msgs, err := openMailTestStore(t, cityPath).List(beads.ListQuery{Type: "message", IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatal(err)
	}
	bySubject := make(map[string]beads.Bead, len(msgs))
	for _, m := range msgs {
		key := m.Title
		if m.Status == "closed" {
			key = "archived: " + key
		}
		if _, twice := bySubject[key]; twice {
			t.Fatalf("two messages have the subject %q", key)
		}
		bySubject[key] = m
	}
	return bySubject
}

// queuedMailTurns returns the session each queued mail reminder is for, by the
// message it names.
func queuedMailTurns(t *testing.T, cityPath string) map[string]string {
	t.Helper()
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	turns := make(map[string]string)
	for _, item := range state.Pending {
		if item.Source != "mail" || item.Reference == nil {
			t.Fatalf("queued nudge %+v names no mail", item)
		}
		if other, twice := turns[item.Reference.ID]; twice {
			t.Fatalf("mail %s has two reminders queued: for %s and %s", item.Reference.ID, other, item.SessionID)
		}
		turns[item.Reference.ID] = item.SessionID
	}
	return turns
}

func createTestTicket(t *testing.T, store beads.Store, title string) beads.Bead {
	t.Helper()
	b, err := store.Create(beads.Bead{Title: title, Type: "task"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// giveTicket puts ticketID in progress under assignee. session is what gc's
// claim records, "" for a claim that did not go through gc.
func giveTicket(t *testing.T, store beads.Store, ticketID, assignee, session string) {
	t.Helper()
	inProgress := "in_progress"
	opts := beads.UpdateOpts{Status: &inProgress, Assignee: &assignee}
	if session != "" {
		opts.Metadata = map[string]string{beadmeta.SessionIDMetadataKey: session}
	}
	if err := store.Update(ticketID, opts); err != nil {
		t.Fatal(err)
	}
}

func endMailTestSession(t *testing.T, store beads.Store, sess beads.Bead) {
	t.Helper()
	if err := store.SetMetadata(sess.ID, "state", "closed"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(sess.ID); err != nil {
		t.Fatal(err)
	}
}

// Mail stored before confirmation was switched on names its sender's session
// only in mail.from_session_id. A reply is stored for that session, so that
// session, and never the one that has its name now, is woken and is the reader.
func TestMailReplyToMailFromBeforeConfirmReachesItsSender(t *testing.T) {
	// setup stores mail from the session "worker" to "helper" the way it was
	// stored before, and leaves the test running as helper.
	setup := func(t *testing.T, confirmOn bool) (cityPath string, store beads.Store, sender beads.Bead, mailID string) {
		t.Helper()
		cityPath, store = setupMailAckTestCity(t, confirmOn, "worker", "helper", "second")
		ticket := createTestTicket(t, store, "work")
		sender = createTestSessionBead(t, store, "worker", "worker", "active", "1", ticket.ID)
		helper := createTestSessionBead(t, store, "helper", "helper", "active", "1", "")
		m, err := beadmail.New(store).Send("worker", "helper", "question", "which one?")
		if err != nil {
			t.Fatal(err)
		}
		if m.FromSessionID != sender.ID {
			t.Fatalf("mail.from_session_id = %q, want the sender %q", m.FromSessionID, sender.ID)
		}
		asMailTestSession(t, helper)
		return cityPath, store, sender, m.ID
	}
	replace := func(t *testing.T, store beads.Store, sender beads.Bead) {
		t.Helper()
		endMailTestSession(t, store, sender)
		createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	}

	t.Run("an_ended_sender_whose_ticket_nobody_holds_is_refused", func(t *testing.T) {
		cityPath, store, sender, mailID := setup(t, true)
		replace(t, store, sender)
		stdout, stderr, code := runMailTestCommand("mail", "reply", mailID, "--notify", "-s", "answer", "-m", "this one")
		if code != 1 || !strings.Contains(stderr, "not sent: "+sender.ID+" ended") {
			t.Fatalf("reply = %d, want 1 and a refusal naming %s; stdout=%q stderr=%q", code, sender.ID, stdout, stderr)
		}
		if answer, stored := storedMail(t, cityPath)["answer"]; stored {
			t.Fatalf("a refused reply was stored: %+v", answer)
		}
		if turns := queuedMailTurns(t, cityPath); len(turns) != 0 {
			t.Fatalf("a refused reply asked for turns: %v", turns)
		}
	})

	t.Run("an_ended_senders_ticket_holder_gets_it", func(t *testing.T) {
		cityPath, store, sender, mailID := setup(t, true)
		ticketID := sender.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]
		replace(t, store, sender)
		holder := createTestSessionBead(t, store, "second", "second", "active", "1", ticketID)
		giveTicket(t, store, ticketID, holder.ID, holder.ID)

		mustRunMailTestCommand(t, "mail", "reply", mailID, "--notify", "-s", "answer", "-m", "this one")
		answer := storedMail(t, cityPath)["answer"]
		if answer.Assignee != holder.ID || answer.Metadata["mail.reader_session"] != holder.ID {
			t.Fatalf("reply is for %q, reader %q; want %s", answer.Assignee, answer.Metadata["mail.reader_session"], holder.ID)
		}
		if turns := queuedMailTurns(t, cityPath); len(turns) != 1 || turns[answer.ID] != holder.ID {
			t.Fatalf("turns = %v, want one for %s", turns, holder.ID)
		}
	})

	for _, confirmOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("a_live_sender_that_gave_its_name_away_confirm_%t", confirmOn), func(t *testing.T) {
			cityPath, store, sender, mailID := setup(t, confirmOn)
			if err := store.SetMetadata(sender.ID, "alias", "worker-old"); err != nil {
				t.Fatal(err)
			}
			namesake := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")

			mustRunMailTestCommand(t, "mail", "reply", mailID, "--notify", "-s", "answer", "-m", "this one")
			answer := storedMail(t, cityPath)["answer"]
			if answer.Assignee != sender.ID {
				t.Fatalf("reply is stored for %q, want the sender %s", answer.Assignee, sender.ID)
			}
			wantTurn := sender.ID
			if !confirmOn {
				wantTurn = namesake.ID // the switch off leaves the turn where it was
			}
			if turns := queuedMailTurns(t, cityPath); len(turns) != 1 || turns[answer.ID] != wantTurn {
				t.Fatalf("turns = %v, want one for %s", turns, wantTurn)
			}
			if !confirmOn {
				return
			}
			if got := answer.Metadata["mail.reader_session"]; got != sender.ID {
				t.Fatalf("mail.reader_session = %q, want the sender %s", got, sender.ID)
			}

			asMailTestSession(t, namesake)
			mustRunMailTestCommand(t, "mail", "read", answer.ID)
			if m := storedMail(t, cityPath)["answer"]; m.Metadata["mail.ack_kind"] != "" || m.Metadata["mail.read"] == "true" {
				t.Fatalf("the namesake's read settled the sender's mail: %v", m.Metadata)
			}
			sender.Metadata["alias"] = "worker-old"
			asMailTestSession(t, sender)
			mustRunMailTestCommand(t, "mail", "read", answer.ID)
			if m := storedMail(t, cityPath)["answer"]; m.Metadata["mail.ack_kind"] != "read" || m.Metadata["mail.ack_session"] != sender.ID {
				t.Fatalf("the sender's own read is not acknowledged: %v", m.Metadata)
			}
		})
	}
}

// A session's note of its last claim outlives a release, so the ticket's own
// record decides who holds it.
func TestMailSendByTicketSkipsAPreviousHolder(t *testing.T) {
	for _, byGC := range []bool{true, false} {
		t.Run(fmt.Sprintf("claimed_through_gc_%t", byGC), func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, true, "mayor", "holder", "previous")
			mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
			ticket := createTestTicket(t, store, "work")
			holder := createTestSessionBead(t, store, "holder", "holder", "active", "1", ticket.ID)
			// Newer than the holder, so the scan of sessions meets it first.
			createTestSessionBead(t, store, "previous", "previous", "active", "1", ticket.ID)
			if byGC {
				giveTicket(t, store, ticket.ID, holder.ID, holder.ID)
			} else {
				giveTicket(t, store, ticket.ID, "holder", "")
			}

			asMailTestSession(t, mayor)
			mustRunMailTestCommand(t, "mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "for the holder")
			m := storedMail(t, cityPath)["ruling"]
			if m.Assignee != holder.ID || m.Metadata["mail.reader_session"] != holder.ID {
				t.Fatalf("ticket mail is for %q, reader %q; want %s", m.Assignee, m.Metadata["mail.reader_session"], holder.ID)
			}
		})
	}

	t.Run("in_progress_under_nobody", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "mayor", "previous")
		mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
		ticket := createTestTicket(t, store, "work")
		createTestSessionBead(t, store, "previous", "previous", "active", "1", ticket.ID)
		giveTicket(t, store, ticket.ID, "", "")
		asMailTestSession(t, mayor)
		stdout, stderr, code := runMailTestCommand("mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "for the holder")
		if code != 1 || !strings.Contains(stderr, "not sent: no live session holds ticket "+ticket.ID) {
			t.Fatalf("send = %d, want the refusal; stdout=%q stderr=%q", code, stdout, stderr)
		}
		if mails := storedMail(t, cityPath); len(mails) != 0 {
			t.Fatalf("a refused send stored %v", mails)
		}
	})
}

// A reply to a sender that has ended goes to the session that holds its ticket
// now, and stays an answer to the original in the original's thread.
func TestMailRedirectedReplyStaysInItsThread(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "asker", "helper", "second")
	ticket := createTestTicket(t, store, "work")
	asker := createTestSessionBead(t, store, "asker", "asker", "active", "1", ticket.ID)
	helper := createTestSessionBead(t, store, "helper", "helper", "active", "1", "")
	asMailTestSession(t, asker)
	mustRunMailTestCommand(t, "mail", "send", "helper", "-s", "question", "-m", "which one?")
	mp := beadmail.New(openMailTestStore(t, cityPath))
	question, err := mp.Get(storedMail(t, cityPath)["question"].ID)
	if err != nil {
		t.Fatal(err)
	}
	endMailTestSession(t, store, asker)
	holder := createTestSessionBead(t, store, "second", "second", "active", "1", ticket.ID)
	giveTicket(t, store, ticket.ID, holder.ID, holder.ID)

	asMailTestSession(t, helper)
	if stdout := mustRunMailTestCommand(t, "mail", "reply", question.ID, "-m", "this one"); !strings.Contains(stdout, "now holds "+ticket.ID) {
		t.Fatalf("reply printed %q, want the redirect notice", stdout)
	}
	stored := storedMail(t, cityPath)["Re: question"]
	mp = beadmail.New(openMailTestStore(t, cityPath))
	reply, err := mp.Get(stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reply.To != "second" || reply.From != "helper" || stored.Metadata["mail.reader_session"] != holder.ID {
		t.Fatalf("reply goes from %q to %q, reader %q; want helper to second, %s", reply.From, reply.To, stored.Metadata["mail.reader_session"], holder.ID)
	}
	if question.ThreadID == "" || reply.ThreadID != question.ThreadID || reply.ReplyTo != question.ID {
		t.Fatalf("reply has thread %q, reply-to %q; want %q, %q", reply.ThreadID, reply.ReplyTo, question.ThreadID, question.ID)
	}
	inbox, err := mp.Inbox("second")
	if err != nil {
		t.Fatal(err)
	}
	if len(inbox) != 1 || inbox[0].ID != reply.ID {
		t.Fatalf("the holder's inbox = %+v, want the reply", inbox)
	}
}

// A broadcast records for each recipient what a send to that one records.
func TestMailSendAllRecordsConfirmationPerRecipient(t *testing.T) {
	for _, confirmOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirm_%t", confirmOn), func(t *testing.T) {
			cityPath, store := setupMailAckTestCity(t, confirmOn, "mayor", "ann", "bob")
			sendersTicket, annsTicket := createTestTicket(t, store, "the sender's"), createTestTicket(t, store, "ann's")
			mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", sendersTicket.ID)
			readers := map[string]beads.Bead{
				"ann": createTestSessionBead(t, store, "ann", "ann", "active", "3", annsTicket.ID),
				"bob": createTestSessionBead(t, store, "bob", "bob", "active", "4", ""),
			}
			asMailTestSession(t, mayor)
			mustRunMailTestCommand(t, "mail", "send", "--all", "--notify", "-s", "hold", "-m", "update")
			msgs, err := openMailTestStore(t, cityPath).List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth})
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) != len(readers) {
				t.Fatalf("stored %d mails, want %d", len(msgs), len(readers))
			}
			turns := queuedMailTurns(t, cityPath)
			for _, m := range msgs {
				reader := readers[m.Assignee]
				if turns[m.ID] != reader.ID {
					t.Errorf("%s: turn asked of %q, want %s", m.Assignee, turns[m.ID], reader.ID)
				}
				if !confirmOn {
					for _, key := range []string{"mail.notify", "mail.reader_session", "mail.sent_at", "mail.sender_session", "mail.attempts"} {
						if v, set := m.Metadata[key]; set {
							t.Errorf("%s: confirm off wrote %s=%q", m.Assignee, key, v)
						}
					}
					continue
				}
				for key, want := range map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": reader.ID,
					"mail.reader_ticket":  reader.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey],
					"mail.sender_session": mayor.ID,
					"mail.sender_ticket":  sendersTicket.ID,
				} {
					if got := m.Metadata[key]; got != want {
						t.Errorf("%s: %s = %q, want %q", m.Assignee, key, got, want)
					}
				}
				if m.Metadata["mail.sent_at"] == "" {
					t.Errorf("%s: no mail.sent_at", m.Assignee)
				}
				attempts := parseMailAttempts(m.Metadata["mail.attempts"])
				if len(attempts) != 1 || attempts[0].How != "notify" || attempts[0].Session != reader.ID || attempts[0].Incarnation != reader.Metadata["continuation_epoch"] {
					t.Errorf("%s: attempts = %+v, want one notify of %s", m.Assignee, attempts, reader.ID)
				}
			}
		})
	}
}

// A person has no session to give a turn: mail to one is never tracked for a
// turn, and reading it is its acknowledgement.
func TestMailToAPersonIsAcknowledgedByReading(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	worker := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	asMailTestSession(t, worker)
	mustRunMailTestCommand(t, "mail", "send", "human", "--notify", "-s", "done", "-m", "all green")
	m := storedMail(t, cityPath)["done"]
	if v, set := m.Metadata["mail.notify"]; set {
		t.Errorf("mail to a person is marked for a turn: mail.notify=%q", v)
	}

	asPerson(t)
	mustRunMailTestCommand(t, "mail", "read", m.ID)
	m = storedMail(t, cityPath)["done"]
	if m.Metadata["mail.ack_kind"] != "read" || m.Metadata["mail.ack_session"] != "human" || m.Metadata["mail.ack_at"] == "" {
		t.Fatalf("a person's read left no acknowledgement: %v", m.Metadata)
	}
	if n := countMailAckedEvents(readCityEventTypes(t, cityPath), m.ID); n != 1 {
		t.Fatalf("mail.acked events = %d, want 1", n)
	}
}

// Mail is stored in the ephemeral tier. Where messaging has a store of its own
// nothing widens a query that names no tier, so the listing has to name it.
func TestMailSentFindsMailInEveryStoreLayout(t *testing.T) {
	forEachTopology(t, func(t *testing.T, e splitEnv) {
		mailStore := e.work
		if e.split {
			mailStore = e.class
		}
		m, err := beadmail.New(mailStore).Send("mayor", "worker", "waiting", "body")
		if err != nil {
			t.Fatal(err)
		}
		opts := dispatchScanOptions{CityPath: e.cityPath, Cfg: e.cfg, CityStore: e.work, SessionStore: mailStore, MailStore: mailStore}
		for _, unacked := range []bool{false, true} {
			var stdout, stderr bytes.Buffer
			if code := runMailSent(opts, unacked, "mayor", false, &stdout, &stderr); code != 0 {
				t.Fatalf("unacked=%t: exit = %d; stderr=%q", unacked, code, stderr.String())
			}
			if !strings.Contains(stdout.String(), m.ID+" to worker: ") {
				t.Errorf("unacked=%t: listing = %q, want %s", unacked, stdout.String(), m.ID)
			}
		}
	})
}

// Mail that was read is delivered, whether or not an acknowledgement was
// recorded with the read, and mail a person has not read is never overdue.
func TestMailStatusTellsReadMailFromOverdueMail(t *testing.T) {
	for _, confirmOn := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirm_%t", confirmOn), func(t *testing.T) {
			_, store := setupMailAckTestCity(t, confirmOn, "mayor", "worker")
			mayor := createTestSessionBead(t, store, "mayor", "mayor", "active", "1", "")
			worker := createTestSessionBead(t, store, "worker", "worker", "active", "7", "")
			asMailTestSession(t, mayor)
			mp := beadmail.New(store)
			send := func(to string, extra map[string]string, read bool) string {
				t.Helper()
				m, err := mp.Send("mayor", to, "subject", "body")
				if err != nil {
					t.Fatal(err)
				}
				meta := map[string]string{"mail.sent_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
				for k, v := range extra {
					meta[k] = v
				}
				if err := store.SetMetadataBatch(m.ID, meta); err != nil {
					t.Fatal(err)
				}
				if read {
					if err := mp.MarkRead(m.ID); err != nil {
						t.Fatal(err)
					}
				}
				return m.ID
			}
			notified := map[string]string{"mail.notify": "true", "mail.reader_session": worker.ID}
			shown := map[string]string{
				"mail.notify": "true", "mail.reader_session": worker.ID, "mail.ack_at": "2026-12-09T04:13:20Z",
				"mail.ack_session": worker.ID, "mail.ack_incarnation": "7", "mail.ack_kind": "injected",
			}
			reopened := send("worker", nil, true)
			if err := mp.MarkUnread(reopened); err != nil {
				t.Fatal(err)
			}
			const readLine = "acked (read; no acknowledgement was recorded)\n"
			for _, tc := range []struct {
				name, id, to, state, line string
				waiting                   bool
			}{
				{name: "read before the upgrade", id: send("worker", nil, true), to: "worker", state: "acked", line: readLine},
				{name: "shown, then marked read", id: send("worker", shown, true), to: "worker", state: "acked", line: readLine},
				{name: "notified and never seen", id: send("worker", notified, false), to: "worker", state: "overdue", line: "overdue (unacked for ", waiting: true},
				{name: "marked unread again", id: reopened, to: "worker", state: "overdue", line: "overdue (unacked for ", waiting: true},
				{name: "a person's, unread", id: send("human", map[string]string{"mail.notify": "true"}, false), to: "human", state: "pending", line: "pending (waiting for a person to read it)\n", waiting: true},
				{name: "a person's, read", id: send("human", map[string]string{"mail.notify": "true"}, true), to: "human", state: "acked", line: readLine},
			} {
				want := fmt.Sprintf("%s to %s: %s", tc.id, tc.to, tc.line)
				if got := mustRunMailTestCommand(t, "mail", "status", tc.id); !strings.HasPrefix(got, want) {
					t.Errorf("%s: status = %q, want %q", tc.name, got, want)
				}
				var res mailStatusResult
				if err := json.Unmarshal([]byte(mustRunMailTestCommand(t, "mail", "status", tc.id, "--json")), &res); err != nil {
					t.Fatal(err)
				}
				if string(res.State) != tc.state {
					t.Errorf("%s: state = %q, want %q", tc.name, res.State, tc.state)
				}
				if listed := strings.Contains(mustRunMailTestCommand(t, "mail", "sent", "--unacked"), tc.id+" to "); listed != tc.waiting {
					t.Errorf("%s: sent --unacked lists it = %t, want %t", tc.name, listed, tc.waiting)
				}
			}
		})
	}
}

// injectShownConfirmCity is seedInjectShownCity with [dispatch] confirm on.
func injectShownConfirmCity(t *testing.T) *injectShownFixture {
	t.Helper()
	f := seedInjectShownCity(t, "new", "claude")
	path := filepath.Join(f.city, "city.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, "\n[dispatch]\nconfirm = \"on\"\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *injectShownFixture) sendNotified(t *testing.T, subject string) string {
	t.Helper()
	m := f.sendMail(t, "bob", subject, "body of "+subject)
	if err := f.store.SetMetadataBatch(m.ID, map[string]string{"mail.notify": "true", "mail.reader_session": f.sessionBead.ID}); err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// readShownList returns the messages a mail check told gc hook run it showed.
func readShownList(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var manifest hookMailAckManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest.MessageIDs
}

// requirePreviews checks which messages a prompt block previews, in order.
func requirePreviews(t *testing.T, block string, want ...string) {
	t.Helper()
	var got []string
	for line := range strings.Lines(block) {
		if rest, ok := strings.CutPrefix(line, "- "); ok {
			id, _, _ := strings.Cut(rest, " ")
			got = append(got, id)
		}
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("previews = %v, want %v, in:\n%s", got, want, block)
	}
}

// With confirmation on, unacknowledged notified mail comes first in the prompt
// block of a session that gets only new mail, as it does in the plain block.
func TestInjectShownPutsNotifiedMailFirstWithConfirmOn(t *testing.T) {
	f := injectShownConfirmCity(t)
	list := filepath.Join(t.TempDir(), "shown.json")
	t.Setenv(hookMailAckFileEnv, list)
	o1 := f.sendMail(t, "alice", "ordinary 1", "body 1").ID
	o2 := f.sendMail(t, "alice", "ordinary 2", "body 2").ID
	o3 := f.sendMail(t, "alice", "ordinary 3", "body 3").ID
	n1 := f.sendNotified(t, "notified 1")
	n2 := f.sendNotified(t, "notified 2")

	first := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
	requirePreviews(t, first, n1, n2, o1)
	if extractTrailingHookTag(first) == "" {
		t.Fatalf("the block carries no tag:\n%s", first)
	}
	if got := readShownList(t, list); strings.Join(got, " ") != strings.Join([]string{n1, n2, o1}, " ") {
		t.Fatalf("shown list = %v, want %v", got, []string{n1, n2, o1})
	}
	// What gc hook run records from that list once the block is delivered.
	now := time.Now().UTC()
	for _, id := range []string{n1, n2, o1} {
		if err := recordMailAck(f.store, nil, id, f.sessionBead.ID, "1", mailAckKindInjected, now); err != nil {
			t.Fatal(err)
		}
	}
	appendTranscriptHookAttachment(t, f.transcriptPath, first)

	// A confirmed block is not repeated. The acknowledged mail falls back into
	// line, and what it kept out of the block is shown now.
	second := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
	requirePreviews(t, second, o2, o3)
	appendTranscriptHookAttachment(t, f.transcriptPath, second)
	n3 := f.sendNotified(t, "notified 3")
	third := f.runMailCheck(t, "", "conv-1", f.transcriptPath)
	requirePreviews(t, third, n3)
	appendTranscriptHookAttachment(t, f.transcriptPath, third)
	if fourth := f.runMailCheck(t, "", "conv-1", f.transcriptPath); !isInjectShownCountLine(fourth) {
		t.Fatalf("nothing is new, got:\n%s", fourth)
	}
}

// A block that could not be written was shown to nobody.
func TestMailCheckRecordsNothingAsShownWhenItsWriteFails(t *testing.T) {
	f := injectShownConfirmCity(t)
	list := filepath.Join(t.TempDir(), "shown.json")
	t.Setenv(hookMailAckFileEnv, list)
	f.sendNotified(t, "notified")
	handoff, err := f.store.Create(beads.Bead{
		Title: "handoff", Type: "message", From: "worker", Assignee: "worker",
		Labels: []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
	})
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	if code := doMailCheckTargetWithFormat(f.mp, f.target, true, "", brokenWriter{}, &stderr); code != 0 || !strings.Contains(stderr.String(), "writing hook output") {
		t.Fatalf("exit = %d, stderr %q; want 0 and the write error", code, stderr.String())
	}
	if got := readShownList(t, list); got != nil {
		t.Errorf("shown list = %v after a failed write", got)
	}
	if _, err := os.Stat(shownMailRecordPathForTest(f.city, f.sessionBead.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a record of shown mail exists after a failed write (stat: %v)", err)
	}
	if b, err := f.store.Get(handoff.ID); err != nil || b.Status != "open" {
		t.Errorf("the auto handoff is %q after a failed write (%v), want open", b.Status, err)
	}
}

// Mail for a reader that has ended is stored again for the session that holds
// its ticket, or returned to its sender. Whoever gets it is asked for a turn:
// an idle session reads nothing until then.
func TestDispatchTickAsksTheTurnOfMailItStores(t *testing.T) {
	setup := func(t *testing.T) (cityPath string, store beads.Store, sender, reader beads.Bead) {
		t.Helper()
		cityPath, store = setupMailAckTestCity(t, true, "asker", "reader", "second")
		ticket := createTestTicket(t, store, "work")
		sender = createTestSessionBead(t, store, "asker", "asker", "active", "2", "")
		reader = createTestSessionBead(t, store, "reader", "reader", "active", "1", ticket.ID)
		giveTicket(t, store, ticket.ID, reader.ID, reader.ID)
		asMailTestSession(t, sender)
		mustRunMailTestCommand(t, "mail", "send", "reader", "--notify", "-s", "ruling", "-m", "adjust the plan")
		endMailTestSession(t, store, reader)
		asPerson(t)
		return cityPath, store, sender, reader
	}
	requireTurn := func(t *testing.T, cityPath, subject string, reader beads.Bead) {
		t.Helper()
		var first beads.Bead
		for range 2 { // the second tick finds the turn asked for
			mustRunMailTestCommand(t, "dispatch", "tick")
			mails := storedMail(t, cityPath)
			if _, archived := mails["archived: ruling"]; !archived {
				t.Fatalf("the original is still open: %v", mails)
			}
			m, stored := mails[subject]
			if !stored {
				t.Fatalf("no mail %q: %v", subject, mails)
			}
			if first.ID == "" {
				first = m
			}
			if m.ID != first.ID || m.Metadata["mail.notify"] != "true" || m.Metadata["mail.reader_session"] != reader.ID {
				t.Fatalf("mail %s is for %q, notify %q; want %s for %s, true", m.ID, m.Metadata["mail.reader_session"], m.Metadata["mail.notify"], first.ID, reader.ID)
			}
			if turns := queuedMailTurns(t, cityPath); turns[m.ID] != reader.ID {
				t.Fatalf("turns = %v, want %s asked for %s", turns, reader.ID, m.ID)
			}
			attempts := parseMailAttempts(m.Metadata["mail.attempts"])
			if len(attempts) != 1 || attempts[0].How != "notify" || attempts[0].Session != reader.ID || attempts[0].Incarnation != reader.Metadata["continuation_epoch"] {
				t.Fatalf("attempts = %+v, want one notify of %s", attempts, reader.ID)
			}
		}
	}

	t.Run("forwarded_to_an_idle_codex_session", func(t *testing.T) {
		cityPath, store, _, reader := setup(t)
		ticketID := reader.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey]
		holder := createTestSessionBead(t, store, "second", "second", "active", "5", ticketID)
		if err := store.SetMetadata(holder.ID, "provider", "codex"); err != nil {
			t.Fatal(err)
		}
		giveTicket(t, store, ticketID, holder.ID, holder.ID)
		requireTurn(t, cityPath, "ruling", holder)
	})

	t.Run("returned_to_its_sender", func(t *testing.T) {
		cityPath, _, sender, _ := setup(t)
		original := storedMail(t, cityPath)["ruling"]
		requireTurn(t, cityPath, "RETURNED "+original.ID+": ruling", sender)
	})
}

// ticketMailRoads are the three ways mail gets to the holder of a ticket and not
// to a reader it names. Each runs in a city that has the ended session
// sess-old, whose last ticket is ticketID, and returns what its sender reads.
var ticketMailRoads = map[string]func(t *testing.T, env *commentNoticeTestEnv, ticketID string) string{
	"sent to the ticket": func(_ *testing.T, _ *commentNoticeTestEnv, ticketID string) string {
		_, stderr, _ := runMailTestCommand("mail", "send", "--ticket", ticketID, "-s", "ruling", "-m", "adjust the plan")
		return stderr
	},
	"sent to a reader that has ended": func(*testing.T, *commentNoticeTestEnv, string) string {
		_, stderr, _ := runMailTestCommand("mail", "send", "sess-old", "-s", "ruling", "-m", "adjust the plan")
		return stderr
	},
	"a reply to a sender that has ended": func(t *testing.T, env *commentNoticeTestEnv, ticketID string) string {
		env.addMail(t, "gc-70", "question", "sess-old", "sess-caller", map[string]string{"mail.sender_session": "sess-old", "mail.sender_ticket": ticketID})
		_, stderr, _ := runMailTestCommand("mail", "reply", "gc-70", "-s", "ruling", "-m", "adjust the plan")
		return stderr
	},
	"passed on by the dispatch check": func(t *testing.T, env *commentNoticeTestEnv, ticketID string) string {
		env.addMail(t, "gc-70", "ruling", "sess-caller", "sess-old", map[string]string{
			"mail.notify": "true", "mail.sender_session": "sess-caller", "mail.reader_session": "sess-old", "mail.reader_ticket": ticketID, "mail.sent_at": "2026-12-10T03:42:00Z",
		})
		_, stderr, code := runMailTestCommand("dispatch", "tick")
		if code != 0 {
			t.Fatalf("dispatch tick = %d; stderr=%q", code, stderr)
		}
		for _, m := range env.messageBeads(t) {
			if strings.HasPrefix(m.Title, "RETURNED ") {
				return m.Description
			}
		}
		return stderr
	},
}

// addMail stores an open message.
func (e *commentNoticeTestEnv) addMail(t *testing.T, id, subject, from, to string, metadata map[string]string) {
	t.Helper()
	state := e.loadState(t)
	state.Beads[id] = testFakeBdRecord{
		ID: id, Title: subject, Status: "open", IssueType: "message", From: from, Assignee: to, Description: "adjust the plan",
		CreatedAt: "2026-12-10T03:42:00Z", UpdatedAt: "2026-12-10T03:42:00Z", Labels: []string{"thread:thread-70"}, Metadata: metadata,
	}
	writeFakeBdState(t, e.statePath, state)
}

// readyForTicketMail gives a city the sessions ticketMailRoads needs and makes the
// rest of the test run as sess-caller.
func (e *commentNoticeTestEnv) readyForTicketMail(t *testing.T, ticketID string) {
	t.Helper()
	state := e.loadState(t)
	old := makeFakeSessionRecord("sess-old", "old", "worker", "closed", ticketID)
	old.Status = "closed"
	state.Beads["sess-old"] = old
	state.Beads["sess-caller"] = makeFakeSessionRecord("sess-caller", "asker", "reviewer", "active", "")
	writeFakeBdState(t, e.statePath, state)
	t.Setenv("GC_SESSION_ID", "sess-caller")
	t.Setenv("GC_ALIAS", "asker")
	t.Setenv("GC_AGENT", "asker")
}

// mailFor returns the open mail of a session.
func (e *commentNoticeTestEnv) mailFor(t *testing.T, sessionID string) []testFakeBdRecord {
	t.Helper()
	return slices.DeleteFunc(e.messageBeads(t), func(m testFakeBdRecord) bool {
		return m.Status != "open" || (m.Assignee != sessionID && m.Metadata["mail.to_session_id"] != sessionID && m.Metadata["mail.reader_session"] != sessionID)
	})
}

// TestMailForAnotherCitysTicketStaysAway sends mail by a ticket that another city's
// session holds under a name a session of this city has too.
func TestMailForAnotherCitysTicketStaysAway(t *testing.T) {
	ticket := func(session string, labels ...string) testFakeBdRecord {
		rec := makeFakeWorkRecord("t-far", "in_progress", "worker", session)
		rec.Labels = labels
		return rec
	}
	sharedRig := func(rec testFakeBdRecord, identity string) func(*testing.T) *commentNoticeTestEnv {
		return func(t *testing.T) *commentNoticeTestEnv {
			near, _, _ := setupSharedRig(t, rec)
			if identity != "" {
				near.setIdentity(t, identity)
			}
			return near
		}
	}
	for name, setup := range map[string]func(*testing.T) *commentNoticeTestEnv{
		"claimed by a session of the other city":   sharedRig(ticket("sess-worker"), ""),
		"with the other city's owner label":        sharedRig(ticket("", "owner:far"), "near"),
		"with an owner label, a city without name": sharedRig(ticket("", "owner:far"), ""),
		"this city's own, handed to the other one": sharedRig(ticket("sess-worker", "owner:near", "handoff:far"), "near"),
		"found by a prefix route": func(t *testing.T) *commentNoticeTestEnv {
			near, far := setupHandClaimedElsewhere(t)
			near.routeTo(t, far.cityDir)
			return near
		},
		"found by a route, with the session that claimed it": func(t *testing.T) *commentNoticeTestEnv {
			near, far := setupHandClaimedElsewhere(t)
			near.routeTo(t, far.cityDir)
			state := far.loadState(t)
			state.Beads["t-far"].Metadata[beadmeta.SessionIDMetadataKey] = "sess-worker"
			writeFakeBdState(t, far.statePath, state)
			return near
		},
		"found by a route, with a copy in a rig of this city": func(t *testing.T) *commentNoticeTestEnv {
			near, _, _ := setupCopiedLedger(t, func(own *testFakeBdRecord) { own.Status, own.Assignee = "open", "" })
			return near
		},
	} {
		for road, send := range ticketMailRoads {
			t.Run(name+"/"+road, func(t *testing.T) {
				near := setup(t)
				near.readyForTicketMail(t, "t-far")
				said := send(t, near, "t-far")
				if got := near.mailFor(t, "sess-near-worker"); len(got) != 0 {
					t.Errorf("this city's session of that name got %+v", got)
				}
				if !strings.Contains(said, "t-far may be held in another city") {
					t.Errorf("the sender reads %q, want that the ticket may be held in another city", said)
				}
			})
		}
	}
}

// claimedElsewhere is a shared rig's ticket that a session of the other city
// claimed, and that has since been given to assignee. The old claim is still on it.
func claimedElsewhere(assignee string, labels ...string) testFakeBdRecord {
	rec := makeFakeWorkRecord("t-far", "in_progress", assignee, "sess-worker")
	rec.Labels = labels
	return rec
}

// requireReturned checks that a dispatch check gave the message gc-70 back to its
// sender and put the original away.
func (e *commentNoticeTestEnv) requireReturned(t *testing.T, stderr string) {
	t.Helper()
	original := e.loadState(t).Beads["gc-70"]
	if original.Status != "closed" || original.Metadata["mail.returned_reason"] != "reader_ended" {
		t.Errorf("the original is %s, %q; want it returned; stderr=%q", original.Status, original.Metadata["mail.returned_reason"], stderr)
	}
	if got := e.mailFor(t, "sess-caller"); len(got) != 1 || got[0].Title != "RETURNED gc-70: ruling" {
		t.Errorf("the sender got %+v, want the message back", got)
	}
}

// TestMailReachesTheHolderOfATicketHandedToThisCity sends mail by a ticket whose
// labels give it to this city and whose assignee is a live session here. The claim
// that another city's session left on it says nothing about that.
func TestMailReachesTheHolderOfATicketHandedToThisCity(t *testing.T) {
	for name, labels := range map[string][]string{
		"handed over by the other city":  {"owner:far", "handoff:near"},
		"handed to a third city as well": {"owner:far", "handoff:third", "handoff:near"},
		"with this city's owner label":   {"owner:near"},
	} {
		for road, send := range ticketMailRoads {
			t.Run(name+"/"+road, func(t *testing.T) {
				near, _, _ := setupSharedRig(t, claimedElsewhere("worker", labels...))
				near.setIdentity(t, "near")
				near.readyForTicketMail(t, "t-far")
				said := send(t, near, "t-far")
				if got := near.mailFor(t, "sess-near-worker"); len(got) != 1 {
					t.Errorf("mail for the holder = %+v, want one; the sender reads %q", got, said)
				}
				for _, m := range near.messageBeads(t) {
					if strings.HasPrefix(m.Title, "RETURNED ") {
						t.Errorf("the message was returned: %+v", m)
					}
				}
				if road != "passed on by the dispatch check" {
					return
				}
				if original := near.loadState(t).Beads["gc-70"]; original.Status != "closed" || original.Metadata["mail.returned_reason"] != "forwarded_to_ticket_holder" {
					t.Errorf("the original is %s, %q; want it forwarded", original.Status, original.Metadata["mail.returned_reason"])
				}
			})
		}
	}
}

// TestDispatchCheckKeepsMailWhoseHolderIsInDoubt has a ticket whose assignee is a
// live session here by name and whose claim is another city's, with no label that
// says which of the two holds it.
func TestDispatchCheckKeepsMailWhoseHolderIsInDoubt(t *testing.T) {
	for _, identity := range []string{"near", ""} {
		t.Run(fmt.Sprintf("identity %q", identity), func(t *testing.T) {
			near, _, _ := setupSharedRig(t, claimedElsewhere("worker"))
			if identity != "" {
				near.setIdentity(t, identity)
			}
			near.readyForTicketMail(t, "t-far")
			check := ticketMailRoads["passed on by the dispatch check"]
			said := check(t, near, "t-far")
			before := near.loadState(t).Beads["gc-70"]
			for run := range 2 {
				if run > 0 {
					_, said, _ = runMailTestCommand("dispatch", "tick")
				}
				msgs := near.messageBeads(t)
				if len(msgs) != 1 || msgs[0].ID != "gc-70" || msgs[0].Status != "open" {
					t.Errorf("run %d: messages = %+v, want the original alone, open", run+1, msgs)
				}
				for key := range msgs[0].Metadata {
					if strings.HasPrefix(key, "mail.returned") {
						t.Errorf("run %d: the original was marked with %s", run+1, key)
					}
				}
				if !strings.Contains(said, "gc-70") || !strings.Contains(said, "t-far may be held in another city: this city has no session sess-worker") {
					t.Errorf("run %d: the check says %q, want the mail, the ticket and the reason", run+1, said)
				}
			}
			if after := near.loadState(t).Beads["gc-70"]; !maps.Equal(before.Metadata, after.Metadata) {
				t.Errorf("the original's record = %v, was %v", after.Metadata, before.Metadata)
			}
		})
	}
}

// TestDispatchCheckSaysWhyItCannotTellWhereATicketLies has the same ticket, in a
// rig whose store does not say what it holds.
func TestDispatchCheckSaysWhyItCannotTellWhereATicketLies(t *testing.T) {
	near, _, _ := setupSharedRig(t, claimedElsewhere("worker"))
	near.readyForTicketMail(t, "t-far")
	t.Setenv("BD_TEST_FAIL", "list-ids in shared")
	said := ticketMailRoads["passed on by the dispatch check"](t, near, "t-far")
	if !strings.Contains(said, "this city has no session sess-worker") || !strings.Contains(said, "injected failure: list-ids in shared") {
		t.Errorf("the check says %q, want the doubt and the fault", said)
	}
	if msgs := near.messageBeads(t); len(msgs) != 1 || msgs[0].ID != "gc-70" || msgs[0].Status != "open" {
		t.Errorf("messages = %+v, want the original alone, open", msgs)
	}
}

// TestDispatchCheckReturnsMailOfAnotherCitysTicket has tickets that are another
// city's for certain. Their mail goes back to its sender.
func TestDispatchCheckReturnsMailOfAnotherCitysTicket(t *testing.T) {
	for name, setup := range map[string]func(*testing.T) *commentNoticeTestEnv{
		"its owner label names another city": func(t *testing.T) *commentNoticeTestEnv {
			near, _, _ := setupSharedRig(t, claimedElsewhere("worker", "owner:far"))
			return near
		},
		"no live session here has its assignee's name": func(t *testing.T) *commentNoticeTestEnv {
			near, _, _ := setupSharedRig(t, claimedElsewhere("coordinator"))
			return near
		},
		"it lies in another city's store": func(t *testing.T) *commentNoticeTestEnv {
			near, far := setupHandClaimedElsewhere(t)
			near.routeTo(t, far.cityDir)
			state := far.loadState(t)
			state.Beads["t-far"] = claimedElsewhere("worker")
			writeFakeBdState(t, far.statePath, state)
			return near
		},
	} {
		t.Run(name, func(t *testing.T) {
			near := setup(t)
			near.setIdentity(t, "near")
			near.readyForTicketMail(t, "t-far")
			said := ticketMailRoads["passed on by the dispatch check"](t, near, "t-far")
			near.requireReturned(t, said)
			if got := near.mailFor(t, "sess-near-worker"); len(got) != 0 {
				t.Errorf("this city's session of that name got %+v", got)
			}
		})
	}
}

// TestMailWaitsWhileItIsUnknownWhichStoreAnswered asks for the holder of a ticket a
// route leads to, with a copy of it in a rig of this city, while bd names no store.
func TestMailWaitsWhileItIsUnknownWhichStoreAnswered(t *testing.T) {
	for road, send := range ticketMailRoads {
		t.Run(road, func(t *testing.T) {
			near, _, _ := setupCopiedLedger(t)
			near.readyForTicketMail(t, "t-far")
			t.Setenv("BD_TEST_FAIL", "where")
			said := send(t, near, "t-far")
			if strings.Contains(said, "another city") || !strings.Contains(said, "injected failure: where") {
				t.Errorf("the sender reads %q, want the fault", said)
			}
			for _, m := range near.messageBeads(t) {
				if m.ID != "gc-70" || m.Status != "open" {
					t.Errorf("message %s (%s, %s) while it is not known whose ticket it is; want the original alone, open", m.ID, m.Title, m.Status)
				}
			}
		})
	}
}

// TestMailForATicketOfThisCityReachesItsHolder keeps the three roads open.
func TestMailForATicketOfThisCityReachesItsHolder(t *testing.T) {
	inRig := func(rec testFakeBdRecord, identity string) func(*testing.T) *commentNoticeTestEnv {
		return func(t *testing.T) *commentNoticeTestEnv {
			near, _, _ := setupSharedRig(t, rec)
			if identity != "" {
				near.setIdentity(t, identity)
			}
			return near
		}
	}
	labeled := makeFakeWorkRecord("t-1", "in_progress", "worker", "")
	labeled.Labels = []string{"owner:near"}
	for name, tc := range map[string]struct {
		setup          func(*testing.T) *commentNoticeTestEnv
		ticket, holder string
	}{
		"claimed by a session here": {inRig(makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-near-worker"), ""), "t-1", "sess-near-worker"},
		"claimed by hand in a rig":  {inRig(makeFakeWorkRecord("t-1", "in_progress", "worker", ""), ""), "t-1", "sess-near-worker"},
		"with its own owner label":  {inRig(labeled, "near"), "t-1", "sess-near-worker"},
		"in its own ledger":         {func(t *testing.T) *commentNoticeTestEnv { return setupHandClaimedHere(t) }, "t-here", "sess-worker"},
		"in a rig a route leads to": {setupOwnRigByRoute, "t-rig", "sess-worker"},
	} {
		for road, send := range ticketMailRoads {
			t.Run(name+"/"+road, func(t *testing.T) {
				env := tc.setup(t)
				env.readyForTicketMail(t, tc.ticket)
				said := send(t, env, tc.ticket)
				if got := env.mailFor(t, tc.holder); len(got) != 1 {
					t.Errorf("mail for the holder = %+v, want one; the sender reads %q", got, said)
				}
			})
		}
	}
}

// TestTicketIsThisCitysThoughOneStoreDoesNotAnswer has the city's own store fail
// while the rig that has the ticket answers.
func TestTicketIsThisCitysThoughOneStoreDoesNotAnswer(t *testing.T) {
	env := setupOwnRigByRoute(t)
	cfg, err := loadCityConfig(env.cityDir)
	if err != nil {
		t.Fatal(err)
	}
	ticket, found, err := lookupTicketBead(cfg, env.cityDir, openMailTestStore(t, env.cityDir), nil, "t-rig")
	if err != nil || !found {
		t.Fatalf("lookup = %v, %v", found, err)
	}
	t.Setenv("BD_TEST_FAIL", "list-ids in "+filepath.Base(env.cityDir))
	if why, err := outsideCityStores(cfg, env.cityDir, ticket)(ticket.Bead); why != "" || err != nil {
		t.Errorf("outside = %q, %v; want the ticket known to be this city's", why, err)
	}
}

// TestMailWaitsWhileItsTicketsCityIsUnknown takes away what says where a ticket
// lies. The check must not take that for a ticket nobody holds.
func TestMailWaitsWhileItsTicketsCityIsUnknown(t *testing.T) {
	for road, send := range ticketMailRoads {
		t.Run(road, func(t *testing.T) {
			env := setupHandClaimedHere(t)
			env.readyForTicketMail(t, "t-here")
			t.Setenv("BD_TEST_FAIL", "list-ids")
			said := send(t, env, "t-here")
			if strings.Contains(said, "another city") || !strings.Contains(said, "injected failure: list-ids") {
				t.Errorf("the sender reads %q, want the fault", said)
			}
			for _, m := range env.messageBeads(t) {
				if m.ID != "gc-70" || m.Status != "open" {
					t.Errorf("message %s (%s, %s) while it is not known who holds the ticket; want the original alone, open", m.ID, m.Title, m.Status)
				}
			}
		})
	}
}

// A graph step's ticket lives in the store of its class on a split city. The
// stores of the rigs being open already changes nothing about that.
func TestDispatchTickForwardsMailForATicketInAnyStore(t *testing.T) {
	forEachTopologyWithRig(t, func(t *testing.T, e splitEnv) {
		class := e.work
		if e.split {
			class = e.class
		}
		cfg := *e.cfg
		cfg.Dispatch.Confirm = config.DispatchConfirmOn
		for name, ticketStore := range map[string]beads.Store{"graph step": class, "rig ticket": e.rig, "city ticket": e.work} {
			ticket := createTestTicket(t, ticketStore, name)
			sender := createTestSessionBead(t, class, "asker", "asker", "active", "1", "")
			reader := createTestSessionBead(t, class, "reader", "reader", "active", "1", ticket.ID)
			holder := createTestSessionBead(t, class, "second", "second", "active", "1", ticket.ID)
			giveTicket(t, ticketStore, ticket.ID, holder.ID, holder.ID)
			m, err := beadmail.New(class).Send("asker", "reader", name, "body")
			if err != nil {
				t.Fatal(err)
			}
			if err := class.SetMetadataBatch(m.ID, map[string]string{
				"mail.notify": "true", "mail.reader_session": reader.ID, "mail.reader_ticket": ticket.ID, "mail.sender_session": sender.ID,
			}); err != nil {
				t.Fatal(err)
			}
			endMailTestSession(t, class, reader)

			var stdout, stderr bytes.Buffer
			if code := runDispatchTick(dispatchScanOptions{
				CityPath: e.cityPath, Cfg: &cfg, CityStore: e.work, RigStores: e.rigStores, SessionStore: class, MailStore: class,
			}, &stdout, &stderr); code != 0 {
				t.Fatalf("%s: tick = %d; stderr=%q", name, code, stderr.String())
			}
			original, err := class.Get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			if original.Status != "closed" || original.Metadata["mail.returned_reason"] != "forwarded_to_ticket_holder" {
				t.Errorf("%s: the original is %s, %q; want it forwarded; stderr=%q", name, original.Status, original.Metadata["mail.returned_reason"], stderr.String())
			}
			for _, sess := range []beads.Bead{sender, holder} {
				endMailTestSession(t, class, sess)
			}
		}
	})
}

// The help says what the tick does beside writing its file.
func TestDispatchTickHelpNamesItsWrites(t *testing.T) {
	reference, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(reference), "\n## gc dispatch tick\n")
	if !found {
		t.Fatal("the reference has no section for gc dispatch tick")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for name, text := range map[string]string{"help": mustRunMailTestCommand(t, "dispatch", "tick", "--help"), "reference": section} {
		text = strings.ToLower(strings.Join(strings.Fields(text), " "))
		if strings.Contains(text, "read-only") {
			t.Errorf("the %s calls the tick read-only:\n%s", name, text)
		}
		for _, want := range []string{"never-silent-health.json", "forwards", "returns", "archives", "reminder", "comment"} {
			if !strings.Contains(text, want) {
				t.Errorf("the %s does not say %q:\n%s", name, want, text)
			}
		}
	}
}

// renamedNamesake is a live session that had name before another session took
// it, and still answers to it by its history.
func renamedNamesake(t *testing.T, store beads.Store, name string) beads.Bead {
	t.Helper()
	sess := createTestSessionBead(t, store, "former-"+name, name, "active", "1", "")
	if err := store.SetMetadata(sess.ID, "alias_history", name); err != nil {
		t.Fatal(err)
	}
	return sess
}

// Mail for whoever holds a ticket is for one session. It keeps the ticket, so
// it can follow it, and no other session that had the holder's name settles it.
func TestMailForATicketsHolderStaysItsOwn(t *testing.T) {
	setup := func(t *testing.T) (cityPath string, store beads.Store, former, holder beads.Bead, ticketID string) {
		t.Helper()
		cityPath, store = setupMailAckTestCity(t, true, "asker", "helper", "desk", "second")
		former = renamedNamesake(t, store, "desk")
		ticketID = createTestTicket(t, store, "work").ID
		// Claimed by name and without gc: the session's row names no ticket.
		holder = createTestSessionBead(t, store, "desk", "desk", "active", "1", "")
		giveTicket(t, store, ticketID, "desk", "")
		return cityPath, store, former, holder, ticketID
	}
	requireHolders := func(t *testing.T, cityPath, subject, ticketID string, former, holder beads.Bead) {
		t.Helper()
		m := storedMail(t, cityPath)[subject]
		msg, err := beadmail.New(openMailTestStore(t, cityPath)).Get(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if msg.To != "desk" || msg.ToSessionID != holder.ID || m.Metadata["mail.reader_session"] != holder.ID || m.Metadata["mail.reader_ticket"] != ticketID {
			t.Fatalf("mail goes to %q, session %q, %v; want desk, %s, about %s", msg.To, msg.ToSessionID, m.Metadata, holder.ID, ticketID)
		}
		asMailTestSession(t, former)
		mustRunMailTestCommand(t, "mail", "read", m.ID)
		if m = storedMail(t, cityPath)[subject]; m.Metadata["mail.ack_kind"] != "" || m.Metadata["mail.read"] == "true" {
			t.Fatalf("a session that had the holder's name settled its mail: %v", m.Metadata)
		}
		asMailTestSession(t, holder)
		if inbox := mustRunMailTestCommand(t, "mail", "inbox"); !strings.Contains(inbox, m.ID) {
			t.Fatalf("the holder's inbox does not list %s:\n%s", m.ID, inbox)
		}
		mustRunMailTestCommand(t, "mail", "read", m.ID)
		if m = storedMail(t, cityPath)[subject]; m.Metadata["mail.ack_kind"] != "read" || m.Metadata["mail.ack_session"] != holder.ID {
			t.Fatalf("the holder's read is not acknowledged: %v", m.Metadata)
		}
	}

	t.Run("sent_by_ticket", func(t *testing.T) {
		cityPath, _, former, holder, ticketID := setup(t)
		asPerson(t)
		mustRunMailTestCommand(t, "mail", "send", "--ticket", ticketID, "--notify", "-s", "ruling", "-m", "for the holder")
		requireHolders(t, cityPath, "ruling", ticketID, former, holder)
	})
	t.Run("sent_by_ticket_follows_the_ticket", func(t *testing.T) {
		cityPath, store, _, holder, ticketID := setup(t)
		asPerson(t)
		mustRunMailTestCommand(t, "mail", "send", "--ticket", ticketID, "--notify", "-s", "ruling", "-m", "for the holder")
		endMailTestSession(t, store, holder)
		next := createTestSessionBead(t, store, "second", "second", "active", "1", ticketID)
		giveTicket(t, store, ticketID, next.ID, next.ID)
		mustRunMailTestCommand(t, "dispatch", "tick")
		if m := storedMail(t, cityPath)["ruling"]; m.Metadata["mail.reader_session"] != next.ID {
			t.Fatalf("the mail did not follow its ticket: %v", storedMail(t, cityPath))
		}
	})
	t.Run("redirected_reply", func(t *testing.T) {
		cityPath, store, former, holder, ticketID := setup(t)
		asker := createTestSessionBead(t, store, "asker", "asker", "active", "1", ticketID)
		helper := createTestSessionBead(t, store, "helper", "helper", "active", "1", "")
		question, err := beadmail.New(store).Send("asker", "helper", "question", "which one?")
		if err != nil {
			t.Fatal(err)
		}
		endMailTestSession(t, store, asker)
		asMailTestSession(t, helper)
		mustRunMailTestCommand(t, "mail", "reply", question.ID, "-m", "this one")
		requireHolders(t, cityPath, "Re: question", ticketID, former, holder)
	})
	t.Run("redirected_send", func(t *testing.T) {
		cityPath, store, former, holder, ticketID := setup(t)
		asker := createTestSessionBead(t, store, "asker", "asker", "active", "1", ticketID)
		endMailTestSession(t, store, asker)
		asPerson(t)
		mustRunMailTestCommand(t, "mail", "send", asker.ID, "-s", "ruling", "-m", "for the holder")
		requireHolders(t, cityPath, "ruling", ticketID, former, holder)
	})
	t.Run("forwarded", func(t *testing.T) {
		cityPath, store, former, holder, ticketID := setup(t)
		reader := createTestSessionBead(t, store, "second", "second", "active", "1", ticketID)
		asPerson(t)
		mustRunMailTestCommand(t, "mail", "send", "second", "--notify", "-s", "ruling", "-m", "for the holder")
		endMailTestSession(t, store, reader)
		mustRunMailTestCommand(t, "dispatch", "tick")
		requireHolders(t, cityPath, "ruling", ticketID, former, holder)
	})
}

// The ticket's assignee is what a claim writes, whichever command made it. The
// session an earlier claim through gc recorded has no say against it.
func TestMailSendByTicketGoesByTheAssigneeNotAnEarlierClaim(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker", "former")
	ticket := createTestTicket(t, store, "work")
	holder := createTestSessionBead(t, store, "worker", "worker", "active", "1", "")
	former := createTestSessionBead(t, store, "former", "former", "active", "1", ticket.ID)
	giveTicket(t, store, ticket.ID, "worker", former.ID)
	asPerson(t)
	mustRunMailTestCommand(t, "mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "for the holder")
	if got := storedMail(t, cityPath)["ruling"].Metadata["mail.reader_session"]; got != holder.ID {
		t.Fatalf("mail.reader_session = %q, want %s, not the former holder %s", got, holder.ID, former.ID)
	}
}

// Work the holder finished earlier says nothing about the ticket it holds now.
func TestMailSendByTicketReachesAHolderWithAnOlderClaim(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	done, ticket := createTestTicket(t, store, "earlier work"), createTestTicket(t, store, "work")
	holder := createTestSessionBead(t, store, "worker", "worker", "active", "1", done.ID)
	if err := store.Close(done.ID); err != nil {
		t.Fatal(err)
	}
	giveTicket(t, store, ticket.ID, "worker", "")
	asPerson(t)
	mustRunMailTestCommand(t, "mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "for the holder")
	if m := storedMail(t, cityPath)["ruling"]; m.Assignee != holder.ID || m.Metadata["mail.reader_ticket"] != ticket.ID {
		t.Fatalf("mail is for %q about %q, want %s about %s", m.Assignee, m.Metadata["mail.reader_ticket"], holder.ID, ticket.ID)
	}
}

// What a send prints of its recipient is what a later look at the mail shows.
func TestMailSendByTicketNamesItsRecipientAlike(t *testing.T) {
	_, store := setupMailAckTestCity(t, true, "worker")
	ticket := createTestTicket(t, store, "work")
	createTestSessionBead(t, store, "worker", "worker", "active", "1", ticket.ID)
	giveTicket(t, store, ticket.ID, "worker", "")
	asPerson(t)
	send := []string{"mail", "send", "--ticket", ticket.ID, "--dedup", "once", "-s", "ruling", "-m", "for the holder"}
	if out := mustRunMailTestCommand(t, send...); !strings.HasSuffix(strings.TrimSpace(out), " to worker") {
		t.Fatalf("send printed %q, want its recipient's name", out)
	}
	var results [2]mailActionResult
	for i, args := range [][]string{append(slices.Clone(send), "--json"), {"mail", "send", "--ticket", ticket.ID, "-s", "ruling", "-m", "again", "--json"}} {
		if err := json.Unmarshal([]byte(mustRunMailTestCommand(t, args...)), &results[i]); err != nil {
			t.Fatal(err)
		}
	}
	if !results[0].AlreadyDone || results[1].AlreadyDone {
		t.Fatalf("suppressed = %t, %t; want the first alone", results[0].AlreadyDone, results[1].AlreadyDone)
	}
	if results[0].Message.To != "worker" || results[1].Message.To != "worker" {
		t.Fatalf("recipient of the stored mail = %q, of a new one %q; want worker", results[0].Message.To, results[1].Message.To)
	}
}

// --from cannot claim an order's name on any road inside the city, --ticket
// included: nothing is stored. The city has a session of that very name, so the
// lookup of the sender would let it pass. An order's own script types no sender,
// and its mail goes out in the order's name on the same roads.
func TestMailSendRefusesATypedOrderNameOnEveryRoad(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "worker")
	writeCityOrder(t, cityPath, "reaper")
	ticket := createTestTicket(t, store, "work")
	holder := createTestSessionBead(t, store, "worker", "worker", "active", "1", ticket.ID)
	createTestSessionBead(t, store, "order:reaper", "worker", "active", "1", "")
	giveTicket(t, store, ticket.ID, holder.ID, holder.ID)
	asPerson(t)
	for road, address := range map[string][]string{
		"positional": {"worker"},
		"to":         {"--to", "worker"},
		"all":        {"--all"},
		"ticket":     {"--ticket", ticket.ID},
	} {
		t.Run(road, func(t *testing.T) {
			send := func(subject string, more ...string) (string, string, int) {
				return runMailTestCommand(slices.Concat([]string{"mail", "send", "-s", subject, "-m", "body"}, address, more)...)
			}
			t.Setenv("BEADS_ACTOR", "")
			stdout, stderr, code := send("typed "+road, "--from", "order:reaper")
			if code != 1 || !strings.Contains(stderr, `invalid sender "order:reaper": only mail that an order's script sends without --from carries an order's name`) {
				t.Errorf("send --from order:reaper = %d, stdout %q, stderr %q; want exit 1 and the refusal", code, stdout, stderr)
			}
			if m, stored := storedMail(t, cityPath)["typed "+road]; stored {
				t.Errorf("stored a mail from %s to %s", m.From, m.Assignee)
			}

			t.Setenv("BEADS_ACTOR", "order:reaper")
			if stdout, stderr, code := send("own " + road); code != 0 {
				t.Fatalf("send in the order = %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			if m := storedMail(t, cityPath)["own "+road]; m.From != "order:reaper" {
				t.Errorf("mail of the order's script is from %q, want order:reaper", m.From)
			}
		})
	}
}

// The mail is stored, so the command says that, and that nothing follows it up.
func TestMailSendSaysWhenItsConfirmationRecordIsLost(t *testing.T) {
	store := beads.NewMemStore()
	confirm := &mailSendConfirmState{enabled: true, mailStore: failingWrites{Store: store, key: "mail.sent_at"}, notify: true}
	var stdout, stderr bytes.Buffer
	code := doMailSendWithConfirm(beadmail.New(store), events.Discard, nil, "human", []string{"worker", "ruling", "body"}, nil, "", false, &stdout, &stderr, nil, confirm)
	if code != 0 || !strings.HasPrefix(stdout.String(), "Sent message ") {
		t.Fatalf("send = %d, %q; the mail is stored", code, stdout.String())
	}
	if got := stderr.String(); !strings.Contains(got, "is stored, so do not send it again") || !strings.Contains(got, "store is down") {
		t.Fatalf("stderr = %q, want the lost record and its cause", got)
	}
}

// A forward is from the session that wrote the original, whoever has its name
// by then, so the answer to it reaches that session.
func TestReplyToForwardedMailReachesItsSender(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "asker", "reader", "second")
	ticket := createTestTicket(t, store, "work")
	sender := createTestSessionBead(t, store, "asker", "asker", "active", "1", "")
	reader := createTestSessionBead(t, store, "reader", "reader", "active", "1", ticket.ID)
	asMailTestSession(t, sender)
	mustRunMailTestCommand(t, "mail", "send", "reader", "--notify", "-s", "question", "-m", "which one?")
	if err := store.SetMetadata(sender.ID, "alias", "asker-old"); err != nil {
		t.Fatal(err)
	}
	createTestSessionBead(t, store, "asker", "asker", "active", "1", "")
	endMailTestSession(t, store, reader)
	holder := createTestSessionBead(t, store, "second", "second", "active", "1", ticket.ID)
	giveTicket(t, store, ticket.ID, holder.ID, holder.ID)
	asPerson(t)
	mustRunMailTestCommand(t, "dispatch", "tick")

	forward := storedMail(t, cityPath)["question"]
	asMailTestSession(t, holder)
	mustRunMailTestCommand(t, "mail", "reply", forward.ID, "--notify", "-m", "this one")
	reply := storedMail(t, cityPath)["Re: question"]
	if reply.Assignee != sender.ID || reply.Metadata["mail.reader_session"] != sender.ID {
		t.Fatalf("the reply is stored for %q, reader %q; want the sender %s", reply.Assignee, reply.Metadata["mail.reader_session"], sender.ID)
	}
	if turns := queuedMailTurns(t, cityPath); turns[reply.ID] != sender.ID {
		t.Fatalf("turns = %v, want %s asked for the reply", turns, sender.ID)
	}
}

// A ticket can be in a rig whose store does not open. Its mail then waits, also
// when the store of another rig is open.
func TestDispatchTickKeepsMailWhoseTicketsRigIsUnreadable(t *testing.T) {
	cityPath, store := setupMailAckTestCity(t, true, "asker", "reader", "second")
	toml, err := os.ReadFile(filepath.Join(cityPath, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var site []byte
	rigs := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		rigs[name] = filepath.Join(cityPath, "rigs", name)
		if err := os.MkdirAll(rigs[name], 0o755); err != nil {
			t.Fatal(err)
		}
		toml = fmt.Appendf(toml, "\n[[rigs]]\nname = %q\nprefix = %q\n", name, name[:2])
		site = fmt.Appendf(site, "\n[[rig]]\nname = %q\npath = %q\n", name, rigs[name])
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".gc", "site.toml"), site, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), toml, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureScopedFileStoreLayout(cityPath); err != nil {
		t.Fatal(err)
	}
	rigStore, err := openScopeLocalFileStore(rigs["alpha"])
	if err != nil {
		t.Fatal(err)
	}
	beta, err := openScopeLocalFileStore(rigs["beta"])
	if err != nil {
		t.Fatal(err)
	}
	createTestTicket(t, beta, "other work")
	// File stores all count from gc-1: the ticket's ID is one that the city's
	// own store and the other rig's do not reach.
	var ticket beads.Bead
	for range 50 {
		ticket = createTestTicket(t, rigStore, "work")
	}
	reader := createTestSessionBead(t, store, "reader", "reader", "active", "1", ticket.ID)
	sender := createTestSessionBead(t, store, "asker", "asker", "active", "1", "")
	asMailTestSession(t, sender)
	mustRunMailTestCommand(t, "mail", "send", "reader", "--notify", "-s", "ruling", "-m", "adjust the plan")
	endMailTestSession(t, store, reader)
	holder := createTestSessionBead(t, store, "second", "second", "active", "1", ticket.ID)
	giveTicket(t, rigStore, ticket.ID, holder.ID, holder.ID)

	path := filepath.Join(rigs["alpha"], ".gc", "beads.json")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{ cut off"), 0o644); err != nil {
		t.Fatal(err)
	}
	asPerson(t)
	_, stderr, code := runMailTestCommand("dispatch", "tick")
	if mails := storedMail(t, cityPath); code != 0 || len(mails) != 1 || mails["ruling"].Metadata["mail.reader_session"] != reader.ID {
		t.Fatalf("tick = %d, mails %v; want the original untouched; stderr=%q", code, mails, stderr)
	}
	if !strings.Contains(stderr, ticket.ID) {
		t.Fatalf("stderr = %q, want it to name the ticket", stderr)
	}
	if err := os.WriteFile(path, good, 0o644); err != nil {
		t.Fatal(err)
	}
	mustRunMailTestCommand(t, "dispatch", "tick")
	if got := storedMail(t, cityPath)["ruling"].Metadata["mail.reader_session"]; got != holder.ID {
		t.Fatalf("mail.reader_session = %q, want it forwarded to %s", got, holder.ID)
	}
}

// Every mail of a broadcast is as old as its own storing: a slow turn for one
// recipient does not make the next one's mail overdue.
func TestMailBroadcastDatesEachMailByItself(t *testing.T) {
	started := time.Now().UTC().Add(-time.Hour)
	base := &mailSendConfirmState{enabled: true, now: started}
	if got := base.broadcastTo(beads.NewMemStore(), nil)("ann").now; time.Since(got) > time.Minute {
		t.Fatalf("the mail is dated %s, the start of the broadcast", got)
	}
	if !base.now.Equal(started) {
		t.Fatal("one recipient's record changed the broadcast's own")
	}
}

// An acknowledgement that names no incarnation, beside nothing but a failed
// request, is still an acknowledgement of an earlier showing.
func TestMailStatusWithAnIncompleteAcknowledgement(t *testing.T) {
	now := time.Now().UTC()
	res := computeMailDeliveryStatus(beads.Bead{ID: "m-1", Assignee: "worker", CreatedAt: now, Metadata: map[string]string{
		"mail.notify": "true", "mail.ack_at": "2026-12-09T04:13:20Z", "mail.ack_session": "gone", "mail.ack_kind": "injected",
		"mail.attempts": `[{"at":"2026-12-09T04:13:10Z","how":"notify_failed"}]`,
	}}, nil, nil, nil, now)
	if res.State != mailStateInFlight || res.Detail != "previously shown at 2026-12-09T04:13:20Z" {
		t.Fatalf("status = %s, %q", res.State, res.Detail)
	}
}

// With confirmation on the prompt reads its messages' records by id, in one
// call, and never the whole ledger.
func TestMailCheckReadsItsMessagesByIDWithConfirmOn(t *testing.T) {
	cityPath, calls := promptHookCity(t)
	path := filepath.Join(cityPath, "city.toml")
	toml, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(toml, "\n[dispatch]\nconfirm = \"on\"\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := cmdMailCheckWithFormat(nil, true, "", &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "the subject") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want the message shown", code, stdout.String(), stderr.String())
	}
	byID := 0
	for _, call := range calls() {
		if !strings.HasPrefix(call, "list ") && !strings.HasPrefix(call, "query ") {
			continue
		}
		switch {
		case strings.HasSuffix(call, " --id gcm-1"):
			byID++
		case !strings.Contains(call, "--id ") && !strings.Contains(call, "--assignee="):
			t.Errorf("the prompt asked for the whole ledger: bd %s", call)
		}
	}
	if byID != 1 {
		t.Errorf("the messages were read by id in %d calls, want 1:\n%s", byID, strings.Join(calls(), "\n"))
	}
}
