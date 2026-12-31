package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clientcontext"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/session"
	beadslib "github.com/steveyegge/beads"
)

// A registered city's key delivers mail to a hardened listener and does
// nothing else there. These tests pin how gc answers a mail a peer's key
// delivered here: through the context whose city, or else whose name, is the
// delivering key's id, with one write, the mail POST. gc's remote send and
// its remote reply to a mail stored in the peer are pinned by
// TestCmdMailSendRemote_PostsAndRenders and TestCmdMailReplyRemote_Posts.

// testWriteGrant is the grant the recording client attaches to each write.
var testWriteGrant = base64.RawURLEncoding.EncodeToString([]byte(`{"aud":"gc-city-write"}`)) + "." +
	base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, ed25519.SignatureSize))

// recordingPeer is another city's API in process: it records every request a
// client sends it and answers each with a stored message.
type recordingPeer struct {
	mu       sync.Mutex
	requests []string
	grants   []string
	bodies   []map[string]any
}

func (p *recordingPeer) RoundTrip(r *http.Request) (*http.Response, error) {
	var body map[string]any
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
	}
	p.mu.Lock()
	p.requests = append(p.requests, r.Method+" "+r.URL.RequestURI())
	p.grants = append(p.grants, r.Header.Get("X-GC-City-Write"))
	p.bodies = append(p.bodies, body)
	p.mu.Unlock()
	to, _ := body["to"].(string)
	from, _ := body["from"].(string)
	answer, _ := json.Marshal(mail.Message{ID: "peer-1", From: from, To: to, Subject: "Re: Question", Body: "An answer"})
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(http.StatusCreated)
	_, _ = rec.Write(answer)
	return rec.Result(), nil
}

func (p *recordingPeer) seen() (requests, grants []string, bodies []map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...), append([]string(nil), p.grants...), append([]map[string]any(nil), p.bodies...)
}

// replyCity is a local city with no agents, rigs or sessions, so a qualified
// sender is never a local one, and with the given contexts.
func replyCity(t *testing.T, contexts ...clientcontext.Context) *charHarness {
	t.Helper()
	clearRemoteMailIdentityEnv(t)
	t.Setenv("GC_MAIL", "")
	t.Setenv("GC_NO_API", "")
	city := newCharCity(t, charCityBasic, nil)
	t.Setenv("GC_CITY", city.cityPath)
	for _, context := range contexts {
		context.URL = "https://" + context.Name + ".invalid"
		var out, errOut bytes.Buffer
		if rc := doContextAdd(context, &out, &errOut); rc != 0 {
			t.Fatalf("context %s: %s", context.Name, &errOut)
		}
	}
	return city
}

// deliveredOriginal stores a mail the way a hardened listener stores one that
// key kid delivered with the written sender: through the provider's delivery
// capability.
func deliveredOriginal(t *testing.T, city *charHarness, kid, written string) mail.Message {
	t.Helper()
	deliverer, ok := city.cs.MailProvider("").(mail.DeliveryProvider)
	if !ok {
		t.Fatalf("the city's mail provider %T stores no deliveries", city.cs.MailProvider(""))
	}
	msg, err := deliverer.Deliver(mail.Delivery{KeyID: kid, From: written, To: "human", Subject: "Question", Body: "Any news?"})
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

// answer runs gc mail reply's remote path for original: the reply resolver
// picks the context and the recipient, and the answer is sent through peer
// with a client that carries a write grant. It returns the context the
// resolver picked, or the resolver's refusal.
func answer(t *testing.T, city *charHarness, original mail.Message, peer *recordingPeer) (string, error) {
	t.Helper()
	resolver := mailReplyResolver{cfg: city.cs.Config(), sessions: city.cs.SessionsBeadStore().Store}
	target, recipient, err := resolver.target(original, false, io.Discard)
	if err != nil {
		return "", err
	}
	if target == nil {
		t.Fatalf("sender %q resolved to a local reply", original.From)
	}
	client, err := api.NewRemoteCityScopedClient(target.BaseURL, target.CityName, api.RemoteOptions{
		RESTTransport: peer,
		Grant:         func(api.GrantBinding) (string, error) { return testWriteGrant, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if rc := sendRemoteReply(client, target, events.Discard, original.ID, recipient, charCityName+"/human", "Re: Question", "An answer", false, false, &out, &errOut); rc != 0 {
		t.Fatalf("answer to %q: exit %d: %s", original.From, rc, &errOut)
	}
	return target.Ctx.Name, nil
}

// A19, and A4(b). A bare reply to a delivered mail goes through the context
// whose city is the delivering key's id, or else the one of that name,
// addressed to the rest of the sender, never to a city the written name
// claims, and makes one write: the mail POST with its write grant.
func TestMailReplyToADeliveredMail(t *testing.T) {
	alpha := clientcontext.Context{Name: "alpha", City: "alpha"}
	beta := clientcontext.Context{Name: "beta", City: "beta"}
	// The peer whose key file is named hub calls itself city.
	hub := clientcontext.Context{Name: "hub", City: "city"}
	type contexts = []clientcontext.Context
	for _, tc := range []struct {
		name, kid, written            string
		contexts                      contexts
		wantContext, wantCity, wantTo string
		refusal                       string // non-empty: the reply refuses and sends nothing
	}{
		{name: "gc-form", kid: "alpha", written: "alpha/mayor", contexts: contexts{alpha}, wantContext: "alpha", wantCity: "alpha", wantTo: "mayor"},
		{name: "another-city-written", kid: "alpha", written: "beta/mayor", contexts: contexts{alpha, beta}, wantContext: "alpha", wantCity: "alpha", wantTo: "beta/mayor"},
		{name: "key-named-otherwise", kid: "k1", written: "alpha/mayor", contexts: contexts{alpha}, refusal: `no context for city "k1"; configure one and use gc --context k1 mail send alpha/mayor`},
		{name: "human", kid: "alpha", written: "human", contexts: contexts{alpha}, wantContext: "alpha", wantCity: "alpha", wantTo: "human"},

		{name: "context-named-as-the-key", kid: "hub", written: "city/desk", contexts: contexts{hub}, wantContext: "hub", wantCity: "city", wantTo: "desk"},
		{name: "context-named-as-the-key-bare", kid: "hub", written: "desk", contexts: contexts{hub}, wantContext: "hub", wantCity: "city", wantTo: "desk"},
		{name: "context-named-as-the-key-rig-agent", kid: "hub", written: "city/city/desk", contexts: contexts{hub}, wantContext: "hub", wantCity: "city", wantTo: "city/desk"},
		{name: "context-named-as-the-key-another-city-written", kid: "hub", written: "beta/mayor", contexts: contexts{hub, beta}, wantContext: "hub", wantCity: "city", wantTo: "beta/mayor"},
		{name: "context-named-as-the-key-option-like", kid: "hub", written: "city/-desk", contexts: contexts{hub}, refusal: "cannot resolve sender"},
		{name: "city-before-name", kid: "hub", written: "city/desk", contexts: contexts{hub, {Name: "relay", City: "hub"}}, wantContext: "relay", wantCity: "hub", wantTo: "city/desk"},
		{name: "two-cities-before-name", kid: "hub", written: "city/desk", contexts: contexts{hub, {Name: "relay", City: "hub"}, {Name: "spare", City: "hub"}}, refusal: `multiple contexts for city "hub"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city := replyCity(t, tc.contexts...)
			original := deliveredOriginal(t, city, tc.kid, tc.written)
			peer := &recordingPeer{}
			context, err := answer(t, city, original, peer)
			requests, grants, bodies := peer.seen()
			t.Logf("a19 %s: stored %q, context %q, refusal %v, requests %v", tc.name, original.From, context, err, requests)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || len(requests) != 0 {
					t.Fatalf("context %q, refusal %v, requests %v: want %q and nothing sent", context, err, requests, tc.refusal)
				}
				// The command itself exits 1 with that message.
				var out, errOut bytes.Buffer
				if rc := cmdMailReplyJSON([]string{original.ID, "An answer"}, "", "", false, false, &out, &errOut); rc != 1 || !strings.Contains(errOut.String(), tc.refusal) {
					t.Fatalf("gc mail reply: exit %d, stderr %q; want exit 1 naming %q", rc, &errOut, tc.refusal)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if context != tc.wantContext {
				t.Errorf("answer went through context %q, want %q", context, tc.wantContext)
			}
			if len(requests) != 1 || requests[0] != "POST /v0/city/"+tc.wantCity+"/mail" || grants[0] != testWriteGrant {
				t.Fatalf("requests %v, want exactly one POST /v0/city/%s/mail carrying the write grant", requests, tc.wantCity)
			}
			if bodies[0]["to"] != tc.wantTo {
				t.Errorf("answer addressed to %v, want %s", bodies[0]["to"], tc.wantTo)
			}
		})
	}
}

// Only the key id the listener verified picks a context by name, and only when
// the sender begins with it. A rig or a session of this city that the sender
// also matches still refuses, naming the context.
func TestMailReplyContextNamedAsTheKeyRefusals(t *testing.T) {
	city := replyCity(t, clientcontext.Context{Name: "hub", City: "city"})
	sessions := beads.NewMemStore()
	if _, err := sessions.Create(beads.Bead{
		Type: session.BeadType, Labels: []string{session.LabelSession},
		Metadata: map[string]string{"alias": "hub/desk"},
	}); err != nil {
		t.Fatal(err)
	}
	const ambiguous = "matches both a local address namespace"
	for _, tc := range []struct {
		name     string
		original mail.Message
		resolver mailReplyResolver
		wants    []string
	}{
		{"no-key", mail.Message{From: "hub/city/desk"}, mailReplyResolver{cfg: city.cs.Config()}, []string{`no context for city "hub"`, "gc --context CITY mail send city/desk"}},
		{"another-key", mail.Message{From: "beta/desk", DeliveredKeyID: "hub"}, mailReplyResolver{cfg: city.cs.Config()}, []string{`no context for city "beta"`}},
		{"rig", mail.Message{From: "hub/city/desk", DeliveredKeyID: "hub"}, mailReplyResolver{cfg: &config.City{Rigs: []config.Rig{{Name: "hub"}}}}, []string{ambiguous, "gc --context hub mail send desk"}},
		{"session", mail.Message{From: "hub/desk", DeliveredKeyID: "hub"}, mailReplyResolver{cfg: city.cs.Config(), sessions: sessions}, []string{ambiguous, "gc --context hub mail send desk"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, _, err := tc.resolver.target(tc.original, false, io.Discard)
			if target != nil || err == nil {
				t.Fatalf("target %v, err %v; want a refusal", target, err)
			}
			for _, want := range tc.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not say %q", err, want)
				}
			}
		})
	}
}

// A delivery that writes a listed peer's sender asks no turn: the recipient's
// list is matched by the key that delivered, and the stored sender says which
// key that was.
func TestDeliveryNamingAListedPeerAsksNoTurn(t *testing.T) {
	c := newPeerWakeCity(t, beads.NewMemStore(), []string{"alpha", "beta"},
		config.Agent{Name: "reader", Provider: "claude", StartCommand: "echo", MailWakeFrom: []string{"city:beta"}},
	)
	reader := c.start("reader", "")
	for _, from := range []string{"beta/mayor", "city:beta"} {
		delivered := c.keyed("alpha", reader.ID, from)
		c.assertDeclined("key alpha writing "+from, delivered, reader)
		stored, err := c.state.cityMailProv.Get(delivered.id)
		if err != nil || stored.From != "alpha/"+from {
			t.Errorf("key alpha writing %q: stored %q (%v), want alpha/%s", from, stored.From, err, from)
		}
	}
	listed := c.keyed("beta", reader.ID, "beta/mayor")
	if listed.status != http.StatusCreated || !listed.notified {
		t.Fatalf("the listed key beta: %+v", listed)
	}
	if stored, err := c.state.cityMailProv.Get(listed.id); err != nil || stored.From != "beta/mayor" {
		t.Errorf("key beta writing beta/mayor: stored %q (%v)", stored.From, err)
	}
}

// storingNativeStorage also takes new rows.
type storingNativeStorage struct{ wispStepNativeStorage }

func (s *storingNativeStorage) CreateIssue(_ context.Context, issue *beadslib.Issue, _ string) error {
	issue.ID = fmt.Sprintf("m-new-%d", len(s.issues))
	row := *issue
	s.issues = append(s.issues, &row)
	return nil
}

// Mail that a bd-backed store wrote can name its sender in the metadata alone.
// When the native store takes over its rows, the commands know it by that name.
func TestMailCommandsKnowASenderInMetadataOnly(t *testing.T) {
	message := func(id, sender, metadata string) *beadslib.Issue {
		return &beadslib.Issue{
			ID: id, Title: id, IssueType: "message", Status: beadslib.StatusOpen, Assignee: "worker", Priority: 2, Ephemeral: true,
			Sender: sender, Metadata: json.RawMessage(metadata), CreatedAt: time.Now().UTC().Add(-time.Hour),
		}
	}
	storage := &storingNativeStorage{wispStepNativeStorage{issues: []*beadslib.Issue{
		message("m-metadata", "", `{"from":"asker"}`),
		message("m-both", "other", `{"from":"asker"}`),
	}}}
	store := beads.NewNativeDoltStoreWithStorage(storage, "test")

	// The command looks up where a reply goes before it stores one.
	t.Run("reply", func(t *testing.T) {
		provider := beadmail.New(store)
		resolver := mailReplyResolver{cfg: &config.City{Agents: []config.Agent{{Name: "asker"}, {Name: "other"}}}}
		for id, sender := range map[string]string{"m-metadata": "asker", "m-both": "other"} {
			original, err := provider.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if target, _, err := resolver.target(original, false, io.Discard); target != nil || err != nil {
				t.Errorf("where a reply to %s goes: target=%v err=%v, want this city", id, target, err)
			}
			var stdout, stderr bytes.Buffer
			if code := doMailReply(provider, events.Discard, id, "worker", "", "answer", nil, &stdout, &stderr); code != 0 {
				t.Errorf("reply to %s: exit = %d; stderr=%q", id, code, stderr.String())
			}
			if got := stdout.String(); !strings.HasSuffix(got, " to "+sender+"\n") {
				t.Errorf("reply to %s = %q, want it sent to %s", id, got, sender)
			}
		}
	})
}
