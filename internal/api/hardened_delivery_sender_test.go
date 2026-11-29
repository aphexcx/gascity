package api

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// A mail a directory key delivers carries a sender the listener writes from
// the key it verified: KID/NAME, never bound to a session of the receiving
// city, with the key id on the stored message. A mail sent with an inline key,
// or on the primary listener, is stored as before.

const (
	// senderCity is the receiving city of the sender tests.
	senderCity = "hub"

	// deliveredKeyIDMetadata is the metadata key a delivered message carries.
	deliveredKeyIDMetadata = "mail.delivered_key_id"

	// primaryWriteKid is the primary listener's own write key.
	primaryWriteKid = "primary"
)

// senderListener is receiving city hub behind a hardened listener whose
// directory holds the named keys, and behind a primary listener gated by its
// own write key.
type senderListener struct {
	h           *HardenedAuth
	primary     http.Handler
	state       *fakeState
	store       beads.Store
	events      *events.Fake
	keys        map[string]ed25519.PrivateKey
	inlinePriv  ed25519.PrivateKey
	primaryPriv ed25519.PrivateKey
	log         *logCapture
}

func newSenderListener(t *testing.T, kids ...string) *senderListener {
	t.Helper()
	pinWriteAuthEnv(t)
	dir := t.TempDir()
	l := &senderListener{keys: make(map[string]ed25519.PrivateKey), log: &logCapture{}}
	for _, kid := range kids {
		pub, priv := mustKeypair(t)
		writeTrustedKey(t, dir, kid, pub)
		l.keys[kid] = priv
	}
	inlinePub, inlinePriv := mustKeypair(t)
	primaryPub, primaryPriv := mustKeypair(t)
	l.inlinePriv, l.primaryPriv = inlinePriv, primaryPriv
	l.state = newFakeState(t)
	l.store = l.state.stores["myrig"]
	l.events = events.NewFake()
	l.state.eventProv = l.events
	newMux := func() *SupervisorMux {
		return newTestSupervisorMux(t, map[string]*fakeState{senderCity: l.state}).WithAnyHostAllowed()
	}
	h, err := NewHardenedAuth(newMux(), supervisor.Section{Hardened: supervisor.HardenedListener{
		Port: 8447, TrustedKeysDir: dir, TrustedKeysReloadInterval: "0",
		WriteAuthVerifyKey: inlineWriteKid + ":" + base64.StdEncoding.EncodeToString(inlinePub),
	}}, func(format string, args ...any) {
		l.log.logf(format, args...)
		t.Logf(format, args...)
	})
	if err != nil {
		t.Fatalf("NewHardenedAuth: %v", err)
	}
	l.h = h
	primaryVerifier, err := newWriteAuthVerifier(primaryWriteKid + ":" + base64.StdEncoding.EncodeToString(primaryPub))
	if err != nil {
		t.Fatal(err)
	}
	l.primary = newMux().WithWriteAuth(primaryVerifier).Handler()
	return l
}

// liveSession creates an open session bead with alias in the city's store,
// which the mail provider's session directory reads.
func (l *senderListener) liveSession(t *testing.T, alias string) beads.Bead {
	t.Helper()
	b, err := l.store.Create(beads.Bead{
		Type:     session.BeadType,
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"alias": alias, "session_name": "s-" + alias},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type mailPostBody struct {
	From    string `json:"from,omitempty"`
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body,omitempty"`
	Notify  bool   `json:"notify,omitempty"`
}

type mailPostAnswer struct {
	status int
	raw    string
	ID     string `json:"id"`
	From   string `json:"from"`
}

var senderGrantSeq atomic.Int64

// post sends one mail POST to hub on handler h, signed by kid with priv, with
// an Idempotency-Key when key is set.
func (l *senderListener) post(t *testing.T, h http.Handler, priv ed25519.PrivateKey, kid string, body mailPostBody, key string) mailPostAnswer {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/v0/city/" + senderCity + "/mail"
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(csrfHeaderName, "true")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	g := grantFor(time.Now(), senderCity, http.MethodPost, path, raw, fmt.Sprintf("sender-%d", senderGrantSeq.Add(1)))
	g.Kid = kid
	r.Header.Set(writeAuthHeader, mintToken(t, priv, g))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	answer := mailPostAnswer{status: w.Code, raw: w.Body.String()}
	if w.Code == http.StatusCreated {
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatalf("mail answer %s: %v", w.Body.String(), err)
		}
	}
	return answer
}

// deliver sends a mail POST through the hardened listener with directory key kid.
func (l *senderListener) deliver(t *testing.T, kid string, body mailPostBody, key string) mailPostAnswer {
	t.Helper()
	priv, ok := l.keys[kid]
	if !ok {
		t.Fatalf("no directory key %q", kid)
	}
	return l.post(t, l.h, priv, kid, body, key)
}

func (l *senderListener) bead(t *testing.T, id string) beads.Bead {
	t.Helper()
	b, err := l.store.Get(id)
	if err != nil {
		t.Fatalf("stored message %s: %v", id, err)
	}
	return b
}

// sentActor returns the actor of the mail-sent event recorded for message id.
func (l *senderListener) sentActor(t *testing.T, id string) string {
	t.Helper()
	var actors []string
	for _, e := range l.events.Events {
		if e.Type == events.MailSent && e.Subject == id {
			actors = append(actors, e.Actor)
		}
	}
	if len(actors) != 1 {
		t.Fatalf("mail-sent events for %s: %q, want exactly one", id, actors)
	}
	return actors[0]
}

func (l *senderListener) messageCount(t *testing.T) int {
	t.Helper()
	msgs, err := l.store.List(beads.ListQuery{Type: "message", TierMode: beads.TierBoth, IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

// assertDelivered checks that answer is a delivery stored as want: the
// stamped sender, no local binding, the key id on the message, and the answer
// and the mail-sent event under the same sender.
func (l *senderListener) assertDelivered(t *testing.T, what string, answer mailPostAnswer, kid, want string) {
	t.Helper()
	if answer.status != http.StatusCreated {
		t.Errorf("%s: status %d %s, want 201", what, answer.status, answer.raw)
		return
	}
	b := l.bead(t, answer.ID)
	if b.From != want {
		t.Errorf("%s: stored sender %q, want %q", what, b.From, want)
	}
	for _, key := range []string{mail.FromSessionIDMetadataKey, mail.FromDisplayMetadataKey} {
		if v, ok := b.Metadata[key]; ok {
			t.Errorf("%s: stored %s=%q, want none", what, key, v)
		}
	}
	if got := b.Metadata[deliveredKeyIDMetadata]; got != kid {
		t.Errorf("%s: %s=%q, want %q", what, deliveredKeyIDMetadata, got, kid)
	}
	if answer.From != want {
		t.Errorf("%s: answer from %q, want %q", what, answer.From, want)
	}
	if actor := l.sentActor(t, answer.ID); actor != want {
		t.Errorf("%s: mail-sent actor %q, want %q", what, actor, want)
	}
}

func (l *senderListener) logStored(t *testing.T, tag, what string, answer mailPostAnswer) {
	t.Helper()
	if answer.status != http.StatusCreated {
		t.Logf("%s %s -> %d", tag, what, answer.status)
		return
	}
	b := l.bead(t, answer.ID)
	t.Logf("%s %s -> %d stored=%q from_session_id=%q from_display=%q delivered_key_id=%q answer_from=%q",
		tag, what, answer.status, b.From, b.Metadata[mail.FromSessionIDMetadataKey], b.Metadata[mail.FromDisplayMetadataKey], b.Metadata[deliveredKeyIDMetadata], answer.From)
}

// A14. A directory key that writes a live local session's alias or id as its
// sender delivers a mail stored as KID/NAME, not bound to that session.
func TestHardenedDeliveryIsNotBoundToALocalSession(t *testing.T) {
	l := newSenderListener(t, "alpha")
	scribe := l.liveSession(t, "scribe")
	for _, tc := range []struct{ label, written string }{
		{"alias", "scribe"},
		{"session id", scribe.ID},
	} {
		answer := l.deliver(t, "alpha", mailPostBody{From: tc.written, To: "human", Subject: "update"}, "")
		l.logStored(t, "a14", "key=alpha written="+tc.label, answer)
		l.assertDelivered(t, "local session "+tc.label, answer, "alpha", "alpha/"+tc.written)
	}
}

// A15. The written names human, none and another city's name are stored with
// the delivering key's id in front; another key's own delivery of the same
// name is stored under its own id.
func TestHardenedDeliveryStampsTheDeliveringKey(t *testing.T) {
	l := newSenderListener(t, "alpha", "beta")
	for _, tc := range []struct{ kid, written, want string }{
		{"alpha", "human", "alpha/human"},
		{"alpha", "", "alpha/human"},
		{"alpha", "beta/mayor", "alpha/beta/mayor"},
		{"beta", "beta/mayor", "beta/mayor"},
	} {
		what := "key=" + tc.kid + " written=" + strconv.Quote(tc.written)
		answer := l.deliver(t, tc.kid, mailPostBody{From: tc.written, To: "human", Subject: "update"}, "")
		l.logStored(t, "a15", what, answer)
		l.assertDelivered(t, what, answer, tc.kid, tc.want)
	}
}

// A17. gc's own sender form is stored as written; a key file not named as its
// city still delivers; and an Idempotency-Key belongs to the key that sent it.
func TestHardenedDeliveryIdempotencyKeyBelongsToTheKey(t *testing.T) {
	t.Run("a-gc-form", func(t *testing.T) {
		l := newSenderListener(t, "alpha")
		answer := l.deliver(t, "alpha", mailPostBody{From: "alpha/mayor", To: "human", Subject: "update"}, "")
		l.logStored(t, "a17", "(a) key=alpha written=alpha/mayor", answer)
		l.assertDelivered(t, "gc's own form", answer, "alpha", "alpha/mayor")
	})
	t.Run("b-key-named-otherwise", func(t *testing.T) {
		l := newSenderListener(t, "k1")
		answer := l.deliver(t, "k1", mailPostBody{From: "alpha/mayor", To: "human", Subject: "update"}, "")
		l.logStored(t, "a17", "(b) key=k1 written=alpha/mayor", answer)
		l.assertDelivered(t, "key k1", answer, "k1", "k1/alpha/mayor")
	})
	t.Run("c-same-key-same-body", func(t *testing.T) {
		l := newSenderListener(t, "alpha")
		body := mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "same"}
		first := l.deliver(t, "alpha", body, "retry-1")
		second := l.deliver(t, "alpha", body, "retry-1")
		l.logStored(t, "a17", "(c) first", first)
		l.logStored(t, "a17", "(c) second", second)
		if first.status != http.StatusCreated || second.status != http.StatusCreated || first.ID != second.ID || l.messageCount(t) != 1 {
			t.Errorf("same key, same Idempotency-Key, same body: %+v then %+v with %d messages, want the first message twice", first, second, l.messageCount(t))
		}
	})
	t.Run("d-two-keys-same-idempotency-key", func(t *testing.T) {
		l := newSenderListener(t, "alpha", "beta")
		body := mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "same"}
		alpha := l.deliver(t, "alpha", body, "shared-key")
		beta := l.deliver(t, "beta", body, "shared-key")
		l.logStored(t, "a17", "(d) key=alpha", alpha)
		l.logStored(t, "a17", "(d) key=beta", beta)
		t.Logf("a17 (d) messages stored: %d; beta answered with alpha's message: %t", l.messageCount(t), alpha.ID == beta.ID)
		if alpha.ID == beta.ID || l.messageCount(t) != 2 {
			t.Fatalf("two keys sharing an Idempotency-Key: alpha %+v, beta %+v, %d messages; want two messages", alpha, beta, l.messageCount(t))
		}
		l.assertDelivered(t, "key alpha", alpha, "alpha", "alpha/mayor")
		l.assertDelivered(t, "key beta", beta, "beta", "beta/mayor")
	})
	t.Run("e-directory-and-inline-same-idempotency-key", func(t *testing.T) {
		l := newSenderListener(t, "alpha", "beta")
		body := mailPostBody{From: "alpha/mayor", To: "human", Subject: "update", Body: "same"}
		delivered := l.deliver(t, "alpha", body, "shared-key")
		inline := l.post(t, l.h, l.inlinePriv, inlineWriteKid, body, "shared-key")
		if delivered.status != http.StatusCreated || inline.status != http.StatusCreated || delivered.ID == inline.ID || l.messageCount(t) != 2 {
			t.Fatalf("directory then inline key sharing an Idempotency-Key: %+v, %+v, %d messages; want two messages and no 409 or 422", delivered, inline, l.messageCount(t))
		}
		l.assertDelivered(t, "directory key", delivered, "alpha", "alpha/mayor")
		if b := l.bead(t, inline.ID); b.From != "alpha/mayor" || b.Metadata[deliveredKeyIDMetadata] != "" {
			t.Errorf("inline key's mail stored as %q with %s=%q, want as written and none", b.From, deliveredKeyIDMetadata, b.Metadata[deliveredKeyIDMetadata])
		}
		// An Idempotency-Key written to look like alpha's own filing of
		// "shared-key" matches nothing of alpha's, sent by the operator's key or
		// by another registered key.
		lookalike, err := mail.DeliveryFilingKey("alpha", "shared-key")
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{delivered.ID: true, inline.ID: true}
		for _, sender := range []struct {
			what string
			send func() mailPostAnswer
		}{
			{"inline key", func() mailPostAnswer { return l.post(t, l.h, l.inlinePriv, inlineWriteKid, body, lookalike) }},
			{"key beta", func() mailPostAnswer { return l.deliver(t, "beta", body, lookalike) }},
		} {
			answer := sender.send()
			if answer.status != http.StatusCreated || seen[answer.ID] {
				t.Errorf("%s with Idempotency-Key %q: %d %s, want a message of its own", sender.what, lookalike, answer.status, answer.raw)
			}
			seen[answer.ID] = true
		}
		if n := l.messageCount(t); n != 4 {
			t.Errorf("%d messages stored, want 4", n)
		}
	})
	t.Run("f-same-key-other-body", func(t *testing.T) {
		l := newSenderListener(t, "alpha")
		first := l.deliver(t, "alpha", mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "one"}, "retry-2")
		other := l.deliver(t, "alpha", mailPostBody{From: "mayor", To: "human", Subject: "update", Body: "two"}, "retry-2")
		if first.status != http.StatusCreated || other.status != http.StatusUnprocessableEntity {
			t.Errorf("same key, same Idempotency-Key, other body: %d then %d %s, want 201 then 422", first.status, other.status, other.raw)
		}
	})
}

// A18. A mail sent with an inline key on the hardened listener, or with the
// primary listener's key, is stored as written: a local name is bound to its
// session, human stays human, and no message carries the delivered key id.
func TestHardenedInlineAndPrimarySendersAreStoredAsWritten(t *testing.T) {
	for _, listener := range []string{"hardened-inline", "primary"} {
		t.Run(listener, func(t *testing.T) {
			l := newSenderListener(t, "alpha")
			scribe := l.liveSession(t, "scribe")
			lookalike := l.liveSession(t, "alpha/worker")
			send := func(written string) mailPostAnswer {
				body := mailPostBody{From: written, To: "human", Subject: "update"}
				if listener == "primary" {
					return l.post(t, l.primary, l.primaryPriv, primaryWriteKid, body, "")
				}
				return l.post(t, l.h, l.inlinePriv, inlineWriteKid, body, "")
			}
			for _, tc := range []struct {
				written, want, boundTo string
			}{
				{"scribe", "scribe", scribe.ID},
				{scribe.ID, "scribe", scribe.ID},
				{"alpha/worker", "alpha/worker", lookalike.ID},
				{"human", "human", ""},
				{"", "", ""},
				{"beta/mayor", "beta/mayor", ""},
			} {
				answer := send(tc.written)
				if answer.status != http.StatusCreated {
					t.Errorf("written %q: status %d %s", tc.written, answer.status, answer.raw)
					continue
				}
				b := l.bead(t, answer.ID)
				if b.From != tc.want || b.Metadata[mail.FromSessionIDMetadataKey] != tc.boundTo {
					t.Errorf("written %q: stored %q bound to %q, want %q bound to %q", tc.written, b.From, b.Metadata[mail.FromSessionIDMetadataKey], tc.want, tc.boundTo)
				}
				if v, ok := b.Metadata[deliveredKeyIDMetadata]; ok {
					t.Errorf("written %q: %s=%q on a mail no directory key delivered", tc.written, deliveredKeyIDMetadata, v)
				}
			}
		})
	}
}

// A16 (at the listener). A live session whose alias has the form KID/agent is
// a look-alike of a delivered sender. The delivery is stored as KID/NAME and
// not bound to it.
func TestHardenedDeliveryLookAlikeIsNotBound(t *testing.T) {
	l := newSenderListener(t, "alpha")
	l.liveSession(t, "alpha/worker")
	for _, written := range []string{"worker", "alpha/worker"} {
		answer := l.deliver(t, "alpha", mailPostBody{From: written, To: "human", Subject: "update"}, "")
		l.logStored(t, "a16", "key=alpha written="+written, answer)
		l.assertDelivered(t, "look-alike "+written, answer, "alpha", "alpha/worker")
	}
}

// sendOnlyMail is a mail provider with no optional capability: only the
// mail.Provider methods, recording each sender Send is given.
type sendOnlyMail struct {
	mail.Provider
	froms []string
}

func (p *sendOnlyMail) Send(from, to, subject, body string) (mail.Message, error) {
	p.froms = append(p.froms, from)
	return p.Provider.Send(from, to, subject, body)
}

// A18. A provider without the delivery capability is given the stamped sender
// through Send.
func TestHardenedDeliveryToAProviderWithoutTheCapability(t *testing.T) {
	l := newSenderListener(t, "alpha")
	double := &sendOnlyMail{Provider: l.state.cityMailProv}
	l.state.cityMailProv = double
	answer := l.deliver(t, "alpha", mailPostBody{From: "beta/mayor", To: "human", Subject: "update"}, "")
	if answer.status != http.StatusCreated {
		t.Fatalf("delivery to a send-only provider: %d %s", answer.status, answer.raw)
	}
	if len(double.froms) != 1 || double.froms[0] != "alpha/beta/mayor" {
		t.Fatalf("send-only provider was given senders %q, want the stamped alpha/beta/mayor", double.froms)
	}
}
