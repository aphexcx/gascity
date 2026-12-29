package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api/apierr"
	"github.com/gastownhall/gascity/internal/api/genclient"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
)

// mailPartialReadTestDeadline is load-tolerant (2s vs 5ms); 5ms fails under CI CPU saturation (ga-97aayp).
const mailPartialReadTestDeadline = 2 * time.Second

type exactRecipientMailProvider struct {
	messages map[string][]mail.Message
}

func (p *exactRecipientMailProvider) Send(from, to, subject, body string) (mail.Message, error) {
	return mail.Message{}, fmt.Errorf("unexpected Send(%q, %q, %q, %q)", from, to, subject, body)
}

func (p *exactRecipientMailProvider) Inbox(recipient string) ([]mail.Message, error) {
	return p.unread(recipient), nil
}

func (p *exactRecipientMailProvider) Get(string) (mail.Message, error) {
	return mail.Message{}, mail.ErrNotFound
}

func (p *exactRecipientMailProvider) Read(string) (mail.Message, error) {
	return mail.Message{}, mail.ErrNotFound
}

func (p *exactRecipientMailProvider) MarkRead(string) error { return nil }

func (p *exactRecipientMailProvider) MarkUnread(string) error { return nil }

func (p *exactRecipientMailProvider) Archive(string) error { return nil }

func (p *exactRecipientMailProvider) ArchiveMany(ids []string) ([]mail.ArchiveResult, error) {
	return make([]mail.ArchiveResult, len(ids)), nil
}

func (p *exactRecipientMailProvider) Delete(string) error { return nil }

func (p *exactRecipientMailProvider) DeleteMany(ids []string) ([]mail.ArchiveResult, error) {
	return make([]mail.ArchiveResult, len(ids)), nil
}

func (p *exactRecipientMailProvider) Check(recipient string) ([]mail.Message, error) {
	return p.unread(recipient), nil
}

func (p *exactRecipientMailProvider) Reply(string, string, string, string) (mail.Message, error) {
	return mail.Message{}, mail.ErrNotFound
}

func (p *exactRecipientMailProvider) Thread(string) ([]mail.Message, error) { return nil, nil }

func (p *exactRecipientMailProvider) All(recipient string) ([]mail.Message, error) {
	return append([]mail.Message(nil), p.messages[recipient]...), nil
}

func (p *exactRecipientMailProvider) Count(recipient string) (int, int, error) {
	msgs := p.messages[recipient]
	var unread int
	for _, msg := range msgs {
		if !msg.Read {
			unread++
		}
	}
	return len(msgs), unread, nil
}

func (p *exactRecipientMailProvider) unread(recipient string) []mail.Message {
	var out []mail.Message
	for _, msg := range p.messages[recipient] {
		if !msg.Read {
			out = append(out, msg)
		}
	}
	return out
}

type blockingMailProvider struct {
	exactRecipientMailProvider
	release <-chan struct{}
}

func (p *blockingMailProvider) Inbox(string) ([]mail.Message, error) {
	<-p.release
	return nil, nil
}

func (p *blockingMailProvider) Get(string) (mail.Message, error) {
	<-p.release
	return mail.Message{}, nil
}

func (p *blockingMailProvider) Count(string) (int, int, error) {
	<-p.release
	return 0, 0, nil
}

func (p *blockingMailProvider) All(string) ([]mail.Message, error) {
	<-p.release
	return nil, nil
}

func (p *blockingMailProvider) Thread(string) ([]mail.Message, error) {
	<-p.release
	return nil, nil
}

type panicMailProvider struct {
	exactRecipientMailProvider
}

func (p *panicMailProvider) Inbox(string) ([]mail.Message, error) {
	panic("mail inbox exploded")
}

func (p *panicMailProvider) Count(string) (int, int, error) {
	panic("mail count exploded")
}

func (p *panicMailProvider) All(string) ([]mail.Message, error) {
	panic("mail all exploded")
}

func (p *panicMailProvider) Get(string) (mail.Message, error) {
	panic("mail get exploded")
}

func (p *panicMailProvider) Thread(string) ([]mail.Message, error) {
	panic("mail thread exploded")
}

type threadMailProvider struct {
	exactRecipientMailProvider
	messages []mail.Message
}

func (p *threadMailProvider) Thread(string) ([]mail.Message, error) {
	return append([]mail.Message(nil), p.messages...), nil
}

type multiRecipientInboxMailProvider struct {
	exactRecipientMailProvider
	calls [][]string
}

func (p *multiRecipientInboxMailProvider) Inbox(recipient string) ([]mail.Message, error) {
	return nil, fmt.Errorf("fallback Inbox(%q) should not be called", recipient)
}

func (p *multiRecipientInboxMailProvider) InboxRecipients(recipients []string) ([]mail.Message, error) {
	p.calls = append(p.calls, append([]string(nil), recipients...))
	return []mail.Message{{ID: "multi-1", To: strings.Join(recipients, ",")}}, nil
}

type multiProviderFakeState struct {
	*fakeState
	providers map[string]mail.Provider
}

func (f *multiProviderFakeState) MailProvider(rig string) mail.Provider {
	return f.providers[rig]
}

func (f *multiProviderFakeState) MailProviders() map[string]mail.Provider {
	return f.providers
}

func TestMailInboxForRecipientsUsesMultiRecipientProvider(t *testing.T) {
	mp := &multiRecipientInboxMailProvider{}

	msgs, err := mailInboxForRecipients(mp, []string{"sky", "mayor", "sky"})
	if err != nil {
		t.Fatalf("mailInboxForRecipients: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "multi-1" {
		t.Fatalf("messages = %#v, want multi-recipient result", msgs)
	}
	if len(mp.calls) != 1 {
		t.Fatalf("InboxRecipients calls = %d, want 1", len(mp.calls))
	}
	want := []string{"sky", "mayor"}
	if fmt.Sprint(mp.calls[0]) != fmt.Sprint(want) {
		t.Fatalf("InboxRecipients recipients = %#v, want %#v", mp.calls[0], want)
	}
}

func TestMailInboxForRecipientsFallbackDedupesMessages(t *testing.T) {
	mp := &exactRecipientMailProvider{messages: map[string][]mail.Message{
		"sky":   {{ID: "msg-1", To: "sky"}, {ID: "shared", To: "sky"}},
		"mayor": {{ID: "shared", To: "mayor"}, {ID: "msg-2", To: "mayor"}},
	}}

	msgs, err := mailInboxForRecipients(mp, []string{"sky", "mayor", "sky"})
	if err != nil {
		t.Fatalf("mailInboxForRecipients: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("messages = %#v, want 3 deduped fallback messages", msgs)
	}
}

func TestUniqueMailRecipientsDoesNotMutateInput(t *testing.T) {
	recipients := []string{"sky", "sky", "mayor"}
	original := append([]string(nil), recipients...)

	got := uniqueMailRecipients(recipients)

	if !reflect.DeepEqual(got, []string{"sky", "mayor"}) {
		t.Fatalf("uniqueMailRecipients = %#v, want sky/mayor", got)
	}
	if !reflect.DeepEqual(recipients, original) {
		t.Fatalf("input mutated to %#v, want %#v", recipients, original)
	}
}

func TestUniqueNonEmptyMailRecipientsDoesNotMutateInput(t *testing.T) {
	recipients := []string{" sky ", "", "mayor"}
	original := append([]string(nil), recipients...)

	got := uniqueNonEmptyMailRecipients(recipients)

	if !reflect.DeepEqual(got, []string{"sky", "mayor"}) {
		t.Fatalf("uniqueNonEmptyMailRecipients = %#v, want sky/mayor", got)
	}
	if !reflect.DeepEqual(recipients, original) {
		t.Fatalf("input mutated to %#v, want %#v", recipients, original)
	}
}

func TestMailLifecycle(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	// Send a message. Bare "worker" resolves to "myrig/worker" (the qualified name).
	body := `{"from":"mayor","to":"worker","subject":"Review needed","body":"Please check gc-456"}`
	req := newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("send status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var sent mail.Message
	json.NewDecoder(rec.Body).Decode(&sent) //nolint:errcheck
	if sent.Subject != "Review needed" {
		t.Errorf("Subject = %q, want %q", sent.Subject, "Review needed")
	}
	if sent.To != "myrig/worker" {
		t.Errorf("To = %q, want %q (bare name should resolve to qualified)", sent.To, "myrig/worker")
	}

	// Check inbox using the resolved qualified name.
	req = httptest.NewRequest("GET", cityURL(state, "/mail?agent=myrig/worker"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	json.NewDecoder(rec.Body).Decode(&inbox) //nolint:errcheck
	if inbox.Total != 1 {
		t.Fatalf("inbox Total = %d, want 1", inbox.Total)
	}

	// Mark read.
	req = newPostRequest(cityURL(state, "/mail/")+sent.ID+"/read", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("read status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Inbox should be empty now (only unread).
	req = httptest.NewRequest("GET", cityURL(state, "/mail?agent=myrig/worker"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	json.NewDecoder(rec.Body).Decode(&inbox) //nolint:errcheck
	if inbox.Total != 0 {
		t.Errorf("inbox after read: Total = %d, want 0", inbox.Total)
	}

	// Get still works.
	req = httptest.NewRequest("GET", cityURL(state, "/mail/")+sent.ID, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want %d", rec.Code, http.StatusOK)
	}
	var readMsg mail.Message
	json.NewDecoder(rec.Body).Decode(&readMsg) //nolint:errcheck
	if !readMsg.Read {
		t.Fatalf("get after read: Read = false, want true")
	}

	// Archive.
	req = newPostRequest(cityURL(state, "/mail/")+sent.ID+"/archive", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("archive status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestMailMarkUnread(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	body := `{"from":"mayor","to":"worker","subject":"Unread test","body":"check this"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("send status = %d, want %d; body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	var sent mail.Message
	json.NewDecoder(rec.Body).Decode(&sent) //nolint:errcheck

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail/")+sent.ID+"/read", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("read status = %d, want %d", rec.Code, http.StatusOK)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail/")+sent.ID+"/mark-unread", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("mark-unread status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail?agent=myrig/worker"), nil))
	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	json.NewDecoder(rec.Body).Decode(&inbox) //nolint:errcheck
	if inbox.Total != 1 {
		t.Fatalf("inbox after mark-unread: Total = %d, want 1 (message should reappear)", inbox.Total)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail/")+sent.ID, nil))
	var unread mail.Message
	json.NewDecoder(rec.Body).Decode(&unread) //nolint:errcheck
	if unread.Read {
		t.Fatalf("get after mark-unread: Read = true, want false")
	}
}

// TestMailSendOmittedBodyStaysEmpty pins the POST /v0/mail contract for a
// request that carries a subject and no body. MailSendInput marks Subject
// required (minLength:"1") and Body optional, so this is a well-formed
// request, and the omitted body must round-trip as empty rather than being
// silently backfilled from the subject.
//
// The point is cross-surface agreement: `gc mail send <to> -s "text"` stores
// an empty body too (cmd/gc: TestMailSendSubjectOnlyStoresEmptyBody), so
// mail.Provider.Send behaves identically whichever surface issued it. A
// backfill applied at one ingress and not the others is what makes the two
// diverge. The rendering of a bodyless message is handled in the read paths,
// downstream of every ingress (ga-6eukj0).
func TestMailSendOmittedBodyStaysEmpty(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	body := `{"from":"alice","to":"worker","subject":"Build is green"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body)))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var msg mail.Message
	if err := json.NewDecoder(rec.Body).Decode(&msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if msg.Subject != "Build is green" {
		t.Errorf("Subject = %q, want %q", msg.Subject, "Build is green")
	}
	if msg.Body != "" {
		t.Errorf("Body = %q, want empty (an omitted optional body must not be backfilled)", msg.Body)
	}
}

type recordingMailNotifyState struct {
	*fakeState
	notify func(recipient, messageID string) error
}

func (s *recordingMailNotifyState) NotifyMail(recipient, messageID string) error {
	return s.notify(recipient, messageID)
}

func TestMailSendNotify(t *testing.T) {
	for _, tc := range []struct {
		name, to, extra string
		fail, wantCall  bool
		status          int
	}{
		{"accepted", "worker", `, "notify":true`, false, true, 201},
		{"notify fails", "worker", `, "notify":true`, true, true, 201},
		{"old sender", "worker", "", false, false, 201},
		{"human", "human", `, "notify":true`, false, false, 201},
		{"unknown recipient", "absent", `, "notify":true`, false, false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &recordingMailNotifyState{fakeState: newFakeState(t)}
			var calls int
			var notifiedID string
			state.notify = func(recipient, id string) error {
				calls++
				notifiedID = id
				msg, err := state.cityMailProv.Get(id)
				if err != nil || msg.From != "alpha/worker" || recipient != "myrig/worker" || msg.To != recipient {
					t.Fatalf("notify before delivery or wrong address: %q, %q, %+v, %v", msg.From, recipient, msg, err)
				}
				if tc.fail {
					return fmt.Errorf("turn request failed")
				}
				return nil
			}
			h := newTestCityHandler(t, state)
			var previous string
			for attempt := 0; attempt < 2; attempt++ {
				req := newPostRequest(cityURL(state, "/mail"), strings.NewReader(fmt.Sprintf(`{"from":"alpha/worker","to":%q,"subject":"update"%s}`, tc.to, tc.extra)))
				req.Header.Set("Idempotency-Key", "send-once")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
				}
				if attempt > 0 && previous != rec.Body.String() {
					t.Fatalf("replay changed response: %s", rec.Body.String())
				}
				previous = rec.Body.String()
				if rec.Code != http.StatusCreated {
					continue
				}
				var result struct {
					mail.Message
					Notified *bool `json:"notified"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if tc.extra == "" {
					legacy, err := json.Marshal(result.Message)
					if err != nil || string(legacy) != strings.TrimSpace(previous) {
						t.Fatalf("old sender response: %s, want %s", previous, legacy)
					}
				} else if result.Notified == nil || *result.Notified != (tc.wantCall && !tc.fail) {
					t.Fatalf("wrong notification result: %s", previous)
				}
				if tc.wantCall && (result.ID == "" || notifiedID != result.ID) {
					t.Fatalf("notified %q, sent %q", notifiedID, result.ID)
				}
			}
			if tc.wantCall && calls != 1 || !tc.wantCall && calls != 0 {
				t.Errorf("notify calls = %d", calls)
			}
		})
	}
}

// Unknown request fields are rejected before the send handler runs. This pins
// the old peer response that permits one retry without notify.
func TestMailSendRejectsUnknownPropertyBeforeDelivery(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail"), strings.NewReader(`{"to":"human","subject":"update","future_field":true}`)))
	var problem genclient.ErrorModel
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusUnprocessableEntity || problem.Errors == nil || len(*problem.Errors) != 1 {
		t.Fatalf("unexpected validation response: %d %s", rec.Code, rec.Body.String())
	}
	detail := (*problem.Errors)[0]
	if detail.Location == nil || *detail.Location != "body.future_field" || detail.Message == nil || *detail.Message != "unexpected property" {
		t.Fatalf("detail: %+v", detail)
	}
	if inbox, err := state.cityMailProv.Inbox("human"); err != nil || len(inbox) != 0 {
		t.Fatalf("mail after rejection: %+v, %v", inbox, err)
	}
}

func TestMailSendLeavesRecipientWakeStateAlone(t *testing.T) {
	state := newFakeState(t)
	store := beads.NewMemStore()
	state.cityBeadStore = store
	state.cityMailProv = beadmail.New(store)
	state.cfg.Agents = []config.Agent{{Name: "source"}, {Name: "reader", MailWakeFrom: []string{"source"}, MailWakeStart: true}}
	ids := map[string]string{}
	for _, name := range []string{"source", "reader"} {
		record, err := store.Create(beads.Bead{Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: map[string]string{
			"alias": name, "template": name, "session_name": name + "-session", "state": "active",
		}})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = record.ID
	}
	before, err := store.Get(ids["reader"])
	if err != nil {
		t.Fatal(err)
	}
	h := newTestCityHandler(t, state)
	for _, sender := range []string{"source", "demo/source"} {
		body, err := json.Marshal(map[string]string{"to": "reader", "from": sender, "subject": "Update"})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail"), bytes.NewReader(body)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("mail send status %d: %s", rec.Code, rec.Body.String())
		}
		var message mail.Message
		if err := json.NewDecoder(rec.Body).Decode(&message); err != nil {
			t.Fatal(err)
		}
		stored, err := state.cityMailProv.Get(message.ID)
		if err != nil {
			t.Fatal(err)
		}
		if sender == "source" && stored.FromSessionID != ids["source"] {
			t.Fatalf("stored local address stamp = %q, want %q", stored.FromSessionID, ids["source"])
		}
		after, err := store.Get(ids["reader"])
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("API send changed recipient: %v, %v", after, err)
		}
		pending, err := store.List(beads.ListQuery{Label: "gc:nudge", TierMode: beads.TierBoth})
		if err != nil || len(pending) != 0 {
			t.Fatalf("queued reminders = %v, %v", pending, err)
		}
	}
}

func TestMailSendRefusesUnfileableText(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)
	for _, text := range []string{
		`"subject":"a\u0000b"`, `"subject":"ok","body":"a\u0000b"`,
		`"subject":"--help"`, `"subject":"   "`, `"subject":"` + strings.Repeat("é", 251) + `"`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail"), strings.NewReader(`{"to":"human",`+text+`}`)))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("unfileable input %.30s: got %d, want 422", text, rec.Code)
		}
	}
	if inbox, err := state.cityMailProv.Inbox("human"); err != nil || len(inbox) != 0 {
		t.Fatalf("mail after rejection: %d, %v", len(inbox), err)
	}
}

func TestMailStoreInputTooLarge(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("create: %w", syscall.E2BIG), 400},
		{errors.New("store offline"), 500},
	} {
		_, err := (&Server{}).recordSentMail(t.Context(), "", func() (mail.Message, error) {
			return mail.Message{}, tc.err
		})
		var problem *apierr.ErrorModel
		if !errors.As(err, &problem) || problem.Status != tc.want {
			t.Errorf("%v: got %v, want %d", tc.err, err, tc.want)
		}
	}
}

func TestMailSendValidation(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	// Missing required fields (to, subject).
	body := `{"from":"mayor"}`
	req := newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("status = %d, want %d; body = %s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
	}

	// Huma validation errors follow RFC 9457: status, title, detail, errors[].
	// Each validation error is an entry in the errors array with a location
	// like "body.to" identifying the offending field.
	var apiErr struct {
		Status int `json:"status"`
		Errors []struct {
			Location string `json:"location"`
			Message  string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&apiErr); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Each missing required field yields one entry in the errors array.
	// Expect errors for both "to" and "subject" — Huma reports them with
	// location "body" and the field name in the message.
	var hasToErr, hasSubjectErr bool
	for _, e := range apiErr.Errors {
		if strings.Contains(e.Message, "to") {
			hasToErr = true
		}
		if strings.Contains(e.Message, "subject") {
			hasSubjectErr = true
		}
	}
	if !hasToErr {
		t.Errorf("missing validation error for 'to' field; errors = %+v", apiErr.Errors)
	}
	if !hasSubjectErr {
		t.Errorf("missing validation error for 'subject' field; errors = %+v", apiErr.Errors)
	}
}

func TestMailCount(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	mp.Send("a", "b", "msg1", "body1") //nolint:errcheck
	mp.Send("a", "b", "msg2", "body2") //nolint:errcheck
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=b"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var resp map[string]int
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if resp["unread"] != 2 {
		t.Errorf("unread = %d, want 2", resp["unread"])
	}
}

func TestMailListRigStoreSlowReturnsTyped503(t *testing.T) {
	state := newFakeState(t)
	release := make(chan struct{})
	state.cityMailProv = &blockingMailProvider{release: release}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&rig=myrig"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailCountRigStoreSlowReturnsTyped503(t *testing.T) {
	state := newFakeState(t)
	release := make(chan struct{})
	state.cityMailProv = &blockingMailProvider{release: release}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=worker&rig=myrig"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailGetRigStoreSlowReturnsTyped503(t *testing.T) {
	state := newFakeState(t)
	release := make(chan struct{})
	state.cityMailProv = &blockingMailProvider{release: release}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/msg-1?rig=myrig"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailListRigProviderPanicReturns500(t *testing.T) {
	state := newFakeState(t)
	state.cityMailProv = &panicMailProvider{}
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&rig=myrig"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "mail provider read panicked") {
		t.Fatalf("body missing recovered panic detail: %s", rec.Body.String())
	}
}

func TestMailListAllRigsProviderPanicReturnsPartial(t *testing.T) {
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"fast": &exactRecipientMailProvider{messages: map[string][]mail.Message{
				"worker": {{ID: "fast-1", To: "worker", Subject: "ready"}},
			}},
			"panic": &panicMailProvider{},
		},
	}
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body struct {
		Items         []mail.Message `json:"items"`
		Partial       bool           `json:"partial"`
		PartialErrors []string       `json:"partial_errors"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v; body: %s", err, rec.Body.String())
	}
	if len(body.Items) != 1 || body.Items[0].Rig != "fast" {
		t.Fatalf("items = %+v, want one fast-rig message", body.Items)
	}
	if !body.Partial {
		t.Fatalf("partial = false, want true; errors = %v", body.PartialErrors)
	}
	if len(body.PartialErrors) != 1 || !strings.Contains(body.PartialErrors[0], "mail provider read panicked") {
		t.Fatalf("partial_errors = %v, want recovered panic detail", body.PartialErrors)
	}
}

func TestMailListAllRigsStoreSlowReturnsPartial(t *testing.T) {
	release := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"fast": &exactRecipientMailProvider{messages: map[string][]mail.Message{
				"worker": {{ID: "fast-1", To: "worker", Subject: "ready"}},
			}},
			"slow": &blockingMailProvider{release: release},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = mailPartialReadTestDeadline
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertPartialMailListStoreSlow(t, rec)
}

func TestMailListAllStatusStoreSlowReturnsPartial(t *testing.T) {
	release := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"fast": &exactRecipientMailProvider{messages: map[string][]mail.Message{
				"worker": {{ID: "fast-1", To: "worker", Subject: "ready", Read: true}},
			}},
			"slow": &blockingMailProvider{release: release},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = mailPartialReadTestDeadline
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&status=all"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertPartialMailListStoreSlow(t, rec)
}

func TestMailCountAllRigsStoreSlowReturnsPartial(t *testing.T) {
	release := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"fast": &exactRecipientMailProvider{messages: map[string][]mail.Message{
				"worker": {{ID: "fast-1", To: "worker", Subject: "ready"}},
			}},
			"slow": &blockingMailProvider{release: release},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = mailPartialReadTestDeadline
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body struct {
		Total         int      `json:"total"`
		Unread        int      `json:"unread"`
		Partial       bool     `json:"partial"`
		PartialErrors []string `json:"partial_errors"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v; body: %s", err, rec.Body.String())
	}
	if body.Total != 1 || body.Unread != 1 {
		t.Fatalf("counts = total:%d unread:%d, want total:1 unread:1", body.Total, body.Unread)
	}
	assertPartialStoreSlow(t, body.Partial, body.PartialErrors)
}

func TestMailListAllRigsStoreSlowAllFailedReturnsTyped503(t *testing.T) {
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"slow-a": &blockingMailProvider{release: releaseA},
			"slow-b": &blockingMailProvider{release: releaseB},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(releaseA)
		close(releaseB)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailListAllStatusStoreSlowAllFailedReturnsTyped503(t *testing.T) {
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"slow-a": &blockingMailProvider{release: releaseA},
			"slow-b": &blockingMailProvider{release: releaseB},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(releaseA)
		close(releaseB)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&status=all"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailCountAllRigsStoreSlowAllFailedReturnsTyped503(t *testing.T) {
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"slow-a": &blockingMailProvider{release: releaseA},
			"slow-b": &blockingMailProvider{release: releaseB},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(releaseA)
		close(releaseB)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailThreadRigStoreSlowReturnsTyped503(t *testing.T) {
	state := newFakeState(t)
	release := make(chan struct{})
	state.cityMailProv = &blockingMailProvider{release: release}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/thread/thread-1?rig=myrig"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestMailThreadAllRigsStoreSlowReturnsPartial(t *testing.T) {
	release := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"fast": &threadMailProvider{messages: []mail.Message{{ID: "fast-1", ThreadID: "thread-1"}}},
			"slow": &blockingMailProvider{release: release},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = mailPartialReadTestDeadline
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(release)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/thread/thread-1"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertPartialMailListStoreSlow(t, rec)
}

func TestMailThreadAllRigsStoreSlowAllFailedReturnsTyped503(t *testing.T) {
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"slow-a": &blockingMailProvider{release: releaseA},
			"slow-b": &blockingMailProvider{release: releaseB},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 5 * time.Millisecond
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(releaseA)
		close(releaseB)
	})
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/thread/thread-1"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assertStoreSlowProblem(t, rec)
}

func TestClientMailListAllRigsMultipleStoreSlowReturnsTyped503BeforeClientTimeout(t *testing.T) {
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	releaseC := make(chan struct{})
	state := &multiProviderFakeState{
		fakeState: newFakeState(t),
		providers: map[string]mail.Provider{
			"slow-a": &blockingMailProvider{release: releaseA},
			"slow-b": &blockingMailProvider{release: releaseB},
			"slow-c": &blockingMailProvider{release: releaseC},
		},
	}
	oldDeadline := mailReadDeadline
	mailReadDeadline = 100 * time.Millisecond
	ts := httptest.NewServer(newTestCityHandler(t, state))
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		mailReadDeadline = oldDeadline
		close(releaseA)
		close(releaseB)
		close(releaseC)
	})
	c := newTestCityScopedClientWithTimeout(t, ts.URL, state.CityName(), 250*time.Millisecond)

	_, err := c.ListMailInbox("worker", "")
	if err == nil {
		t.Fatal("ListMailInbox succeeded, want typed store_slow error")
	}
	if !IsStoreSlowError(err) {
		t.Fatalf("ListMailInbox error = %v, want typed store_slow before client timeout", err)
	}
	if ShouldFallbackForRead(nil, err) {
		t.Fatalf("ShouldFallbackForRead = true for typed store_slow error: %v", err)
	}
}

func newTestCityScopedClientWithTimeout(t *testing.T, baseURL, cityName string, timeout time.Duration) *Client {
	t.Helper()
	cw, err := genclient.NewClientWithResponses(
		baseURL,
		genclient.WithHTTPClient(&http.Client{Timeout: timeout}),
		genclient.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("X-GC-Request", "true")
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewClientWithResponses: %v", err)
	}
	return &Client{cw: cw, baseURL: baseURL, cityName: cityName}
}

func assertPartialMailListStoreSlow(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body struct {
		Items         []mail.Message `json:"items"`
		Partial       bool           `json:"partial"`
		PartialErrors []string       `json:"partial_errors"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v; body: %s", err, rec.Body.String())
	}
	if len(body.Items) != 1 || body.Items[0].Rig != "fast" {
		t.Fatalf("items = %+v, want one fast-rig message", body.Items)
	}
	assertPartialStoreSlow(t, body.Partial, body.PartialErrors)
}

func assertPartialStoreSlow(t *testing.T, partial bool, partialErrors []string) {
	t.Helper()
	if !partial {
		t.Fatalf("partial = false, want true; errors = %v", partialErrors)
	}
	if len(partialErrors) == 0 {
		t.Fatal("partial_errors empty, want store_slow entry")
	}
	for _, msg := range partialErrors {
		if strings.Contains(msg, "store_slow:") {
			return
		}
	}
	t.Fatalf("partial_errors = %v, want store_slow entry", partialErrors)
}

func assertStoreSlowProblem(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
	var problem struct {
		Detail string `json:"detail"`
		Status int    `json:"status"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&problem); err != nil {
		t.Fatalf("decode problem: %v; body: %s", err, rec.Body.String())
	}
	if problem.Status != http.StatusServiceUnavailable {
		t.Fatalf("problem status = %d, want %d", problem.Status, http.StatusServiceUnavailable)
	}
	if !strings.HasPrefix(problem.Detail, "store_slow:") {
		t.Fatalf("detail = %q, want store_slow prefix", problem.Detail)
	}
}

func TestMailInboxAndCountResolveSessionMailboxAddresses(t *testing.T) {
	state := newFakeState(t)
	state.cityBeadStore = state.stores["myrig"]
	sessionBead, err := state.cityBeadStore.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor,witness",
		},
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	for _, msg := range []struct {
		to   string
		body string
	}{
		{to: "sky", body: "current alias"},
		{to: sessionBead.ID, body: "session id"},
		{to: "mayor", body: "historical alias"},
	} {
		if _, err := state.cityMailProv.Send("human", msg.to, "", msg.body); err != nil {
			t.Fatalf("Send(%q): %v", msg.to, err)
		}
	}
	h := newTestCityHandler(t, state)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail?agent=sky"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("inbox status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&inbox); err != nil {
		t.Fatalf("decode inbox: %v", err)
	}
	if inbox.Total != 3 {
		t.Fatalf("inbox Total = %d, want 3; items=%#v", inbox.Total, inbox.Items)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=sky"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("count status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var count struct {
		Total  int `json:"total"`
		Unread int `json:"unread"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&count); err != nil {
		t.Fatalf("decode count: %v", err)
	}
	if count.Total != 3 || count.Unread != 3 {
		t.Fatalf("count = (%d total, %d unread), want (3 total, 3 unread)", count.Total, count.Unread)
	}
}

func TestMailAPIQueriesAllResolvedSessionMailboxAddresses(t *testing.T) {
	state := newFakeState(t)
	state.cityBeadStore = state.stores["myrig"]
	sessionBead, err := state.cityBeadStore.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "sky",
			"alias_history": "mayor,witness",
			"session_name":  "runtime-sky",
		},
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	state.cityMailProv = &exactRecipientMailProvider{messages: map[string][]mail.Message{
		"sky":            {{ID: "msg-current", From: "human", To: "sky", Body: "current alias"}},
		sessionBead.ID:   {{ID: "msg-id", From: "human", To: sessionBead.ID, Body: "session id"}},
		"mayor":          {{ID: "msg-history", From: "human", To: "mayor", Body: "historical alias"}},
		"runtime-sky":    {{ID: "msg-runtime", From: "human", To: "runtime-sky", Body: "runtime session name"}},
		"unrelated-user": {{ID: "msg-other", From: "human", To: "unrelated-user", Body: "other"}},
	}}
	h := newTestCityHandler(t, state)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail?agent=sky"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("inbox status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&inbox); err != nil {
		t.Fatalf("decode inbox: %v", err)
	}
	if inbox.Total != 4 {
		t.Fatalf("inbox Total = %d, want 4 resolved mailbox addresses; items=%#v", inbox.Total, inbox.Items)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail/count?agent=sky"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("count status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var count struct {
		Total  int `json:"total"`
		Unread int `json:"unread"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&count); err != nil {
		t.Fatalf("decode count: %v", err)
	}
	if count.Total != 4 || count.Unread != 4 {
		t.Fatalf("count = (%d total, %d unread), want (4 total, 4 unread)", count.Total, count.Unread)
	}
}

func TestMailInboxSeesHistoricalAliasSessionAddedAfterInitialMiss(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail?agent=old-worker"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial inbox status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	store := state.stores["myrig"]
	if _, err := store.Create(beads.Bead{
		Type:   session.BeadType,
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"alias":         "worker",
			"alias_history": "old-worker",
		},
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if _, err := state.cityMailProv.Send("human", "worker", "Fresh session", "visible after initial miss"); err != nil {
		t.Fatalf("Send: %v", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/mail?agent=old-worker"), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("second inbox status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&inbox); err != nil {
		t.Fatalf("decode inbox: %v", err)
	}
	if inbox.Total != 1 {
		t.Fatalf("second inbox Total = %d, want 1", inbox.Total)
	}
	if len(inbox.Items) != 1 || inbox.Items[0].Body != "visible after initial miss" {
		t.Fatalf("second inbox items = %#v, want visible historical-alias message", inbox.Items)
	}
}

func TestMailDelete(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	msg, _ := mp.Send("mayor", "worker", "To delete", "content")
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("DELETE", cityURL(state, "/mail/")+msg.ID, nil)
	req.Header.Set("X-GC-Request", "true")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// After delete (soft delete/archive), message should no longer appear in inbox.
	req = httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var inbox struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	json.NewDecoder(rec.Body).Decode(&inbox) //nolint:errcheck
	if inbox.Total != 0 {
		t.Errorf("inbox after delete: Total = %d, want 0", inbox.Total)
	}
}

func TestMailDeleteMissingIsIdempotent(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("DELETE", cityURL(state, "/mail/nonexistent"), nil)
	req.Header.Set("X-GC-Request", "true")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestMailListStatusAll(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv

	// Send two messages to worker.
	mp.Send("mayor", "worker", "First", "body1")  //nolint:errcheck
	mp.Send("mayor", "worker", "Second", "body2") //nolint:errcheck

	h := newTestCityHandler(t, state)

	// Default (no status) returns only unread — both should appear.
	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var resp struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if resp.Total != 2 {
		t.Fatalf("unread Total = %d, want 2", resp.Total)
	}

	// Mark the first message as read.
	mp.MarkRead(resp.Items[0].ID) //nolint:errcheck

	// Default (unread) should now return 1.
	req = httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&status=unread"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if resp.Total != 1 {
		t.Fatalf("unread after mark-read Total = %d, want 1", resp.Total)
	}

	// status=all should return both (read + unread).
	req = httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&status=all"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=all returned %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if resp.Total != 2 {
		t.Errorf("status=all Total = %d, want 2", resp.Total)
	}
}

func TestMailListStatusAllAcrossRigs(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv

	mp.Send("mayor", "worker", "Msg1", "body1") //nolint:errcheck
	msg2, _ := mp.Send("mayor", "worker", "Msg2", "body2")
	mp.MarkRead(msg2.ID) //nolint:errcheck

	h := newTestCityHandler(t, state)

	// status=all without rig param aggregates across all rigs.
	req := httptest.NewRequest("GET", cityURL(state, "/mail?agent=worker&status=all"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=all returned %d, want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Items []mail.Message `json:"items"`
		Total int            `json:"total"`
	}
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if resp.Total != 2 {
		t.Errorf("status=all across rigs Total = %d, want 2", resp.Total)
	}
}

func TestMailListStatusInvalid(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail?status=bogus"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status=bogus returned %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestMailReply(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	msg, _ := mp.Send("mayor", "worker", "Initial", "content")
	h := newTestCityHandler(t, state)

	body := `{"from":"worker","subject":"Re: Initial","body":"Done!"}`
	req := newPostRequest(cityURL(state, "/mail/")+msg.ID+"/reply", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("reply status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var reply mail.Message
	json.NewDecoder(rec.Body).Decode(&reply) //nolint:errcheck
	if reply.ThreadID == "" {
		t.Error("reply has no ThreadID")
	}
}

func TestMailListIncludesRig(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	mp.Send("alice", "bob", "Hi", "hello") //nolint:errcheck
	h := newTestCityHandler(t, state)

	// List without rig filter — aggregation path.
	req := httptest.NewRequest("GET", cityURL(state, "/mail?status=all"), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var resp struct {
		Items []mail.Message `json:"items"`
	}
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if len(resp.Items) == 0 {
		t.Fatal("expected at least 1 message")
	}
	if resp.Items[0].Rig != "test-city" {
		t.Errorf("Items[0].Rig = %q, want %q", resp.Items[0].Rig, "test-city")
	}

	// List with rig filter — single-rig path. The rig param is used as the tag.
	req = httptest.NewRequest("GET", cityURL(state, "/mail?rig=test-city&status=all"), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if len(resp.Items) == 0 {
		t.Fatal("expected at least 1 message")
	}
	if resp.Items[0].Rig != "test-city" {
		t.Errorf("Items[0].Rig = %q, want %q (single-rig path)", resp.Items[0].Rig, "test-city")
	}
}

func TestMailThreadIncludesRig(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	msg, _ := mp.Send("alice", "bob", "Thread test", "body")

	// Reply to create a thread.
	mp.Reply(msg.ID, "bob", "Re: Thread test", "reply body") //nolint:errcheck

	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/thread/")+msg.ThreadID+"?rig=test-city", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var resp struct {
		Items []mail.Message `json:"items"`
	}
	json.NewDecoder(rec.Body).Decode(&resp) //nolint:errcheck
	if len(resp.Items) == 0 {
		t.Fatal("expected thread messages")
	}
	for i, m := range resp.Items {
		if m.Rig != "test-city" {
			t.Errorf("Items[%d].Rig = %q, want %q", i, m.Rig, "test-city")
		}
	}
}

func postFiling(h http.Handler, url, key, payload string) *httptest.ResponseRecorder {
	req := newPostRequest(url, strings.NewReader(payload))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func filedMessage(t *testing.T, rec *httptest.ResponseRecorder) mail.Message {
	t.Helper()
	var msg mail.Message
	if rec.Code != http.StatusCreated {
		t.Fatalf("filing status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if err := json.NewDecoder(rec.Body).Decode(&msg); err != nil || msg.ID == "" || msg.To == "" {
		t.Fatalf("invalid filing receipt %+v: %v", msg, err)
	}
	return msg
}

// Shift the isolated server's deadlines back by elapsed so the real cache
// lookup sees the same entries it would see that much later.
func ageFilingCache(srv *Server, elapsed time.Duration) {
	srv.idem.mu.Lock()
	defer srv.idem.mu.Unlock()
	for key, entry := range srv.idem.entries {
		entry.expiresAt = entry.expiresAt.Add(-elapsed)
		srv.idem.entries[key] = entry
	}
}

func TestMailFilingRecovery(t *testing.T) {
	const payload = `{"from":"sender","to":"worker","subject":"subject","body":"body"}`
	for _, scenario := range []string{"immediate", "expired", "restart", "archived", "unkeyed"} {
		t.Run(scenario, func(t *testing.T) {
			state := newFakeState(t)
			srv := New(state)
			h := newTestCityHandlerWith(t, state, srv)
			url := cityURL(state, "/mail")
			key := "envelope-1"
			if scenario == "unkeyed" {
				key = ""
			}
			first := filedMessage(t, postFiling(h, url, key, payload))
			switch scenario {
			case "expired":
				ageFilingCache(srv, 31*time.Minute)
			case "archived":
				if err := state.cityMailProv.Archive(first.ID); err != nil {
					t.Fatal(err)
				}
				fallthrough
			case "restart":
				h = newTestCityHandler(t, state)
			}
			second := filedMessage(t, postFiling(h, url, key, payload))
			inbox, err := state.cityMailProv.Inbox(first.To)
			if err != nil {
				t.Fatal(err)
			}
			wantInbox := 1
			switch scenario {
			case "archived":
				wantInbox = 0
				stored, err := state.stores["myrig"].Get(first.ID)
				if err != nil || stored.Status != "closed" {
					t.Fatalf("archived filing %s: status = %q, err = %v", first.ID, stored.Status, err)
				}
			case "unkeyed":
				wantInbox = 2
			}
			if (first.ID == second.ID) != (key != "") || len(inbox) != wantInbox {
				t.Fatalf("first id = %s, replay id = %s, inbox = %d (want %d)", first.ID, second.ID, len(inbox), wantInbox)
			}
		})
	}
}

func TestMailSendRefusalOrder(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, kid, key string
		setup                    func(*fakeState)
		want                     apierr.ProblemType
	}{
		{"sender", "../writer", "human", "peer", "", nil, apierr.InvalidRequest},
		{"recipient", "human", "nobody", "", "", nil, apierr.InvalidRequest},
		{"lookup", "human", "nobody", "", "", func(s *fakeState) {
			s.sessionsBeadStore = unreachableSessionStore{beads.NewMemStore()}
		}, apierr.StoreUnavailable},
		{"provider", "", "human", "", "", func(s *fakeState) { s.cityMailProv = nil }, apierr.InvalidRequest},
		{"unsupported filing", "", "human", "", "K", func(s *fakeState) { s.cityMailProv = mail.NewFake() }, apierr.NotImplemented},
		{"unsupported delivery", "", "human", "peer", "K", func(s *fakeState) { s.cityMailProv = mail.NewFake() }, apierr.NotImplemented},
		{"cached", "", "human", "", "K", nil, apierr.IdempotencyMismatch},
		{"expired", "", "human", "", "K", nil, apierr.IdempotencyMismatch},
		{"delivered", "", "human", "peer", "K", nil, apierr.IdempotencyMismatch},
		{"pending", "", "human", "", "K", nil, apierr.IdempotencyInFlight},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newFakeState(t)
			state.cityName = "alpha"
			state.sessionsBeadStore = beads.NewMemStore()
			if tc.setup != nil {
				tc.setup(state)
			}
			srv := New(state)
			h := newTestCityHandlerWith(t, state, srv)
			post := func(t *testing.T, in MailSendInput) *httptest.ResponseRecorder {
				t.Helper()
				data, err := json.Marshal(in.Body)
				if err != nil {
					t.Fatal(err)
				}
				req := newPostRequest(cityURL(state, "/mail"), bytes.NewReader(data))
				if tc.kid != "" {
					req = req.WithContext(context.WithValue(req.Context(), deliveringKidKey{}, tc.kid))
				}
				if tc.key != "" {
					req.Header.Set("Idempotency-Key", tc.key)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}
			var in MailSendInput
			in.Body.From, in.Body.To, in.Body.Subject = tc.from, tc.to, "first"
			if tc.want == apierr.IdempotencyMismatch {
				filedMessage(t, post(t, in))
				if tc.name != "cached" {
					ageFilingCache(srv, 31*time.Minute)
				}
			}
			for _, text := range []struct{ name, subject, body string }{
				{"dash", "- revised", ""},
				{"blank", " ", ""},
				{"long", strings.Repeat("s", 501), ""},
				{"subject NUL", "a\x00b", ""},
				{"body NUL", "s", "a\x00b"},
			} {
				t.Run(text.name, func(t *testing.T) {
					in.Body.Subject, in.Body.Body = text.subject, text.body
					if tc.to == "nobody" && text.name == "dash" {
						in.Body.Subject = "- follow up"
					}
					if tc.want == apierr.IdempotencyInFlight {
						const key = "POST:/v0/mail:K"
						srv.idem.reserve(key, hashBody(in.Body))
						defer srv.idem.unreserve(key)
					}
					rec := post(t, in)
					var problem apierr.ErrorModel
					if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
						t.Fatal(err)
					}
					if rec.Code != tc.want.Status || problem.Code != tc.want.Code {
						t.Fatalf("got %d %s, want %d %s", rec.Code, problem.Code, tc.want.Status, tc.want.Code)
					}
				})
			}
		})
	}
}

func TestMailFilingValidatesTextOnReplay(t *testing.T) {
	state := newFakeState(t)
	var in MailSendInput
	in.Body.To, in.Body.Subject = "human", "- old"
	// Seed a matching filing made before the text restrictions.
	filer := state.cityMailProv.(mail.FilingProvider)
	if _, err := filer.SendFiling("", in.Body.To, in.Body.Subject, "", "K", hashBody(in.Body)); err != nil {
		t.Fatal(err)
	}
	h := newTestCityHandler(t, state)
	rec := postFiling(h, cityURL(state, "/mail"), "K", `{"to":"human","subject":"- old"}`)
	var problem apierr.ErrorModel
	if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || rec.Code != http.StatusUnprocessableEntity || problem.Code != apierr.ValidationFailed.Code {
		t.Fatalf("replay: status %d, body %s, decode error %v", rec.Code, rec.Body.String(), err)
	}
}

func TestMailFilingMismatch(t *testing.T) {
	const payload = `{"from":"sender","to":"worker","subject":"subject","body":"text"}`
	state := newFakeState(t)
	srv := New(state)
	h := newTestCityHandlerWith(t, state, srv)
	url := cityURL(state, "/mail")
	first := filedMessage(t, postFiling(h, url, "key", payload))
	for _, elapsed := range []time.Duration{0, 31 * time.Minute} {
		ageFilingCache(srv, elapsed)
		for _, field := range []string{"sender", "worker", "subject", "text"} {
			changed := strings.Replace(payload, `:"`+field+`"`, `:"human"`, 1)
			rec := postFiling(h, url, "key", changed)
			if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "idempotency_mismatch") {
				t.Errorf("after %s, changed %s: status = %d, body = %s", elapsed, field, rec.Code, rec.Body.String())
			}
		}
	}
	inbox, err := state.cityMailProv.Inbox(first.To)
	if err != nil || len(inbox) != 1 || inbox[0].ID != first.ID {
		t.Fatalf("original filing: inbox = %+v, err = %v", inbox, err)
	}
}

func TestMailFilingRace(t *testing.T) {
	const payload = `{"to":"worker","subject":"subject"}`
	state := newFakeState(t)
	handlers := []http.Handler{newTestCityHandler(t, state), newTestCityHandler(t, state)}
	url := cityURL(state, "/mail")
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 16)
	for i := range cap(results) {
		go func() {
			<-start
			results <- postFiling(handlers[i%len(handlers)], url, "shared-key", payload)
		}()
	}
	close(start)
	var first mail.Message
	for range cap(results) {
		rec := <-results
		if rec.Code == http.StatusConflict {
			continue // a reservation in this server's cache is pending
		}
		msg := filedMessage(t, rec)
		if first.ID != "" && first.ID != msg.ID {
			t.Errorf("different successful receipts %s and %s", first.ID, msg.ID)
		}
		first = msg
	}
	inbox, err := state.cityMailProv.Inbox(first.To)
	if err != nil || first.ID == "" || len(inbox) != 1 || inbox[0].ID != first.ID {
		t.Fatalf("receipt = %+v, inbox = %+v, err = %v", first, inbox, err)
	}
}

func TestMailFilingUnsupportedProvider(t *testing.T) {
	state := newFakeState(t)
	state.cityMailProv = mail.NewFake()
	h := newTestCityHandler(t, state)
	url := cityURL(state, "/mail")
	const body = `{"to":"human","subject":"subject"}`
	if rec := postFiling(h, url, "key", body); rec.Code != http.StatusNotImplemented {
		t.Fatalf("keyed status = %d, body = %s", rec.Code, rec.Body.String())
	}
	filedMessage(t, postFiling(h, url, "", body))
	inbox, err := state.cityMailProv.Inbox("human")
	if err != nil || len(inbox) != 1 {
		t.Fatalf("inbox = %+v, err = %v", inbox, err)
	}
}

func TestMailSendIdempotentReplayIncludesRig(t *testing.T) {
	state := newFakeState(t)
	h := newTestCityHandler(t, state)

	body := `{"rig":"test-city","from":"alice","to":"worker","subject":"Hi","body":"hello"}`
	req := newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body))
	req.Header.Set("Idempotency-Key", "mail-send-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("first send status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	req = newPostRequest(cityURL(state, "/mail"), bytes.NewBufferString(body))
	req.Header.Set("Idempotency-Key", "mail-send-1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("replayed send status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var msg mail.Message
	json.NewDecoder(rec.Body).Decode(&msg) //nolint:errcheck
	if msg.Rig != "test-city" {
		t.Fatalf("replayed send Rig = %q, want %q", msg.Rig, "test-city")
	}
}

func TestMailGetWithoutRigHintIncludesResolvedRig(t *testing.T) {
	state := newFakeState(t)
	mp := state.cityMailProv
	msg, _ := mp.Send("alice", "bob", "Hi", "hello")
	h := newTestCityHandler(t, state)

	req := httptest.NewRequest("GET", cityURL(state, "/mail/")+msg.ID, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var got mail.Message
	json.NewDecoder(rec.Body).Decode(&got) //nolint:errcheck
	if got.Rig != "test-city" {
		t.Fatalf("get Rig = %q, want %q", got.Rig, "test-city")
	}
}

func TestMailMutationEventsUseResolvedRigWithoutHint(t *testing.T) {
	state := newFakeState(t)
	ep := state.eventProv.(*events.Fake)
	mp := state.cityMailProv
	msg, _ := mp.Send("alice", "bob", "Hi", "hello")
	h := newTestCityHandler(t, state)

	req := newPostRequest(cityURL(state, "/mail/")+msg.ID+"/read", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("read status = %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if len(ep.Events) == 0 {
		t.Fatal("expected read event")
	}

	var payload struct {
		Rig string `json:"rig"`
	}
	if err := json.Unmarshal(ep.Events[len(ep.Events)-1].Payload, &payload); err != nil {
		t.Fatalf("unmarshal read payload: %v", err)
	}
	if payload.Rig != "test-city" {
		t.Fatalf("read event rig = %q, want %q", payload.Rig, "test-city")
	}
}

// TestMailReplyToAnOrderIsRefused pins that a reply to an order's mail is the
// caller's mistake, named as one: no message, no mail.replied event, and no
// server fault.
func TestMailReplyToAnOrderIsRefused(t *testing.T) {
	for _, from := range []string{"order:reaper", "alpha/order:reaper"} {
		t.Run(from, func(t *testing.T) {
			state := newFakeState(t)
			recorded := state.eventProv.(*events.Fake)
			msg, err := state.cityMailProv.Send(from, "human", "Anomalies", "Look here")
			if err != nil {
				t.Fatal(err)
			}
			h := newTestCityHandler(t, state)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newPostRequest(cityURL(state, "/mail/")+msg.ID+"/reply", bytes.NewBufferString(`{"from":"human","body":"An answer"}`)))

			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "the mail is from "+from+", an order, which has no mailbox to reply to") {
				t.Errorf("reply = %d %s; want %d with the reason", rec.Code, rec.Body.String(), http.StatusBadRequest)
			}
			if typed, err := genclient.ParseReplyMailResponse(rec.Result()); err != nil || typed.ApplicationproblemJSON400 == nil {
				t.Errorf("generated client reads the refusal as %+v (%v), want a typed problem", typed, err)
			}
			if stored, err := state.cityMailProv.Inbox(from); err != nil || len(stored) != 0 {
				t.Errorf("replies stored for %s = %+v (%v), want none", from, stored, err)
			}
			if len(recorded.Events) != 0 {
				t.Errorf("events = %+v, want none", recorded.Events)
			}
		})
	}
}

func TestMailReplyWithoutRigHintUsesResolvedRig(t *testing.T) {
	state := newFakeState(t)
	ep := state.eventProv.(*events.Fake)
	mp := state.cityMailProv
	msg, _ := mp.Send("alice", "bob", "Hi", "hello")
	h := newTestCityHandler(t, state)

	body := `{"from":"bob","subject":"Re: Hi","body":"reply"}`
	req := newPostRequest(cityURL(state, "/mail/")+msg.ID+"/reply", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("reply status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var reply mail.Message
	json.NewDecoder(rec.Body).Decode(&reply) //nolint:errcheck
	if reply.Rig != "test-city" {
		t.Fatalf("reply Rig = %q, want %q", reply.Rig, "test-city")
	}

	if len(ep.Events) == 0 {
		t.Fatal("expected reply event")
	}

	var payload struct {
		Rig     string       `json:"rig"`
		Message mail.Message `json:"message"`
	}
	if err := json.Unmarshal(ep.Events[len(ep.Events)-1].Payload, &payload); err != nil {
		t.Fatalf("unmarshal reply payload: %v", err)
	}
	if payload.Rig != "test-city" {
		t.Fatalf("reply event rig = %q, want %q", payload.Rig, "test-city")
	}
	if payload.Message.Rig != "test-city" {
		t.Fatalf("reply event message rig = %q, want %q", payload.Message.Rig, "test-city")
	}
}

// unreachableSessionStore is a session store whose reads fail, the way a
// store the city cannot reach fails.
type unreachableSessionStore struct{ beads.Store }

var errSessionStoreUnreachable = errors.New("session store unreachable")

func (unreachableSessionStore) Get(string) (beads.Bead, error) {
	return beads.Bead{}, errSessionStoreUnreachable
}

func (unreachableSessionStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, errSessionStoreUnreachable
}

// A store that fails while the route resolves the recipient is not a fault
// in the mail: the route answers 503, so the sender files the same mail
// again later. A recipient the store truly does not hold stays a 400.
func TestMailSendStoreErrorWhileResolvingRecipientAnswers503(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store beads.Store
		to    string
		want  int
	}{
		{"store down, session lookup", unreachableSessionStore{beads.NewMemStore()}, "nobody", http.StatusServiceUnavailable},
		{"store down, configured named session lookup", unreachableSessionStore{beads.NewMemStore()}, "worker", http.StatusServiceUnavailable},
		{"store up, no such recipient", beads.NewMemStore(), "nobody", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newFakeState(t)
			state.sessionsBeadStore = tc.store
			h := newTestCityHandler(t, state)
			for _, key := range []string{"", "store-error-key"} {
				body := fmt.Sprintf(`{"from":"human","to":%q,"subject":"hello","body":"test"}`, tc.to)
				req := newPostRequest(cityURL(state, "/mail"), strings.NewReader(body))
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != tc.want {
					t.Fatalf("key %q: status = %d, want %d; body = %s", key, rec.Code, tc.want, rec.Body.String())
				}
			}
			msgs, err := state.cityMailProv.Inbox(tc.to)
			if err != nil || len(msgs) != 0 {
				t.Fatalf("inbox of %s = %d messages, %v", tc.to, len(msgs), err)
			}
		})
	}
}

// The recipient is resolved again where the mail is filed, keyed or not; a
// store that fails there answers 503 too.
func TestMailFilingStoreErrorWhileResolvingRecipientAnswers503(t *testing.T) {
	for _, key := range []string{"", "store-error-key"} {
		state := newFakeState(t)
		state.sessionsBeadStore = unreachableSessionStore{beads.NewMemStore()}
		input := &MailSendInput{IdempotencyKey: key}
		input.Body.From, input.Body.To, input.Body.Subject = "human", "nobody", "hello"
		_, err := New(state).fileMail(context.Background(), state.cityMailProv, input)
		var problem *apierr.ErrorModel
		if !errors.As(err, &problem) || problem.Status != http.StatusServiceUnavailable {
			t.Fatalf("key %q: filing with the store down: %v", key, err)
		}
	}
}
