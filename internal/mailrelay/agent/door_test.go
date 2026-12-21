package agent

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/clientauth"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// doorAt is a running agent's door: the address a context names, the
// token gc presents there, and the agent's run.
type doorAt struct {
	url, token string
	run        *running
}

// openDoor runs the city's agent with a door on a free loopback port and
// returns the door once the agent says where it listens.
func (c *cityFixture) openDoor(t *testing.T, d Deps) doorAt {
	t.Helper()
	c.settings.Door = "127.0.0.1:0"
	run := start(t, c.settings, d)
	addr := strings.TrimPrefix(c.log.await(t, "door listen="), "door listen=")
	cred, err := DoorCredential(c.settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return doorAt{url: "http://" + addr, token: cred.Token, run: run}
}

// gc is gc's own API client for a context whose city is peer and whose
// address is the door, presenting the token the way gc presents what a
// context's credential command printed.
func (d doorAt) gc(t *testing.T, peer string) *api.Client {
	t.Helper()
	c, err := api.NewRemoteCityScopedClient(d.url, peer, api.RemoteOptions{
		Token: func() (string, error) { return d.token, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// bearer is the Authorization header gc sends with the door token.
func (d doorAt) bearer() string { return "Bearer " + d.token }

// call makes one request to the door, with no Authorization header when
// authorization is empty, and returns the status and the problem's detail.
func (d doorAt) call(t *testing.T, method, path, authorization, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, d.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GC-Request", "true")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := (&http.Client{Timeout: testTimeout}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var problem struct {
		Detail string `json:"detail"`
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode >= 400 {
		if got := resp.Header.Get("Content-Type"); got != "application/problem+json" {
			t.Errorf("%s %s: refusal with content type %q", method, path, got)
		}
		if err := json.Unmarshal(raw, &problem); err != nil {
			t.Errorf("%s %s: refusal body %q: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode, problem.Detail
}

// doorWorld is hub and alpha, each with its agent running on one real relay
// served in process. hub's agent has a door; its gc name is not its relay id.
type doorWorld struct {
	hub, alpha       *cityFixture
	rel              *relayFixture
	hubAPI, alphaAPI *cityAPI
	door             doorAt
}

// newDoorWorld starts both agents and returns once hub's door listens and
// alpha's key statement is on the relay. adjust, when given, changes hub's
// ways out before its agent starts.
func newDoorWorld(t *testing.T, adjust func(*Deps)) *doorWorld {
	t.Helper()
	w := &doorWorld{hub: newCityFixture(t, "hub"), alpha: newCityFixture(t, "alpha")}
	w.hub.pin(w.alpha)
	w.alpha.pin(w.hub)
	w.hub.keygen()
	w.alpha.keygen()
	w.hub.settings.GCCity = "hub-town"
	w.rel = newRelayFixture(t, map[string]ed25519.PublicKey{"hub": w.hub.public(), "alpha": w.alpha.public()})
	w.hubAPI, w.alphaAPI = newCityAPI(t, "hub-town", "writer"), newCityAPI(t, "alpha", "reader")
	start(t, w.alpha.settings, w.alpha.deps(w.rel.transport, w.alphaAPI.transport()))
	// recorder.wrap notes a request before RoundTrip runs, so waiting on the
	// recorded PUT can race with the relay committing alpha's statement; the
	// published log line is written only after the relay answers 204.
	w.alpha.log.await(t, "published ")
	d := w.hub.deps(w.rel.transport, w.hubAPI.transport())
	if adjust != nil {
		adjust(&d)
	}
	w.door = w.hub.openDoor(t, d)
	return w
}

// filed waits until alpha holds n mails for reader and returns the one
// with the subject.
func (w *doorWorld) filed(t *testing.T, n int, subject string) string {
	t.Helper()
	w.alphaAPI.recorder.await(t, fmt.Sprintf("alpha to file %d mails", n), func() bool {
		return len(w.alphaAPI.inbox("reader")) >= n
	})
	inbox := w.alphaAPI.inbox("reader")
	if len(inbox) != n {
		t.Fatalf("alpha holds %d mails, want %d", len(inbox), n)
	}
	for _, m := range inbox {
		if m.Subject == subject {
			return m.From
		}
	}
	t.Fatalf("alpha filed no mail with subject %q", subject)
	return ""
}

// doorTraffic counts the relay requests only a send makes: key statement
// reads and posted envelopes.
func doorTraffic(r *recorder) int {
	n := 0
	for _, rec := range r.all() {
		if rec.method == http.MethodPost && strings.HasSuffix(rec.path, "/envelopes") ||
			rec.method == http.MethodGet && strings.Contains(rec.path, "/keys/") {
			n++
		}
	}
	return n
}

// gcLetter is a mail to alpha's reader as gc's client sends it.
func gcLetter(from, subject string) api.MailSendRequest {
	return api.MailSendRequest{From: from, To: "reader", Subject: subject, Body: bodySentinel}
}

func TestDoorNotifyDefaultsToPlainRetry(t *testing.T) {
	w := newDoorWorld(t, nil)
	w.requirePlainRetry(t)
}

func TestDoorNotifyOffBeforeReceiverRollback(t *testing.T) {
	w := newDoorWorld(t, nil)
	restart := func(value string) {
		t.Helper()
		w.door.run.stop(t)
		if err := w.hub.settings.set("door-notify", value); err != nil {
			t.Fatal(err)
		}
		w.hub.log = &syncBuffer{}
		w.door = w.hub.openDoor(t, w.hub.deps(w.rel.transport, w.hubAPI.transport()))
	}
	restart("on")
	m := gcLetter("writer", "Both upgraded")
	m.Notify = true
	if _, err := w.door.gc(t, "alpha").SendMail(m); err != nil {
		t.Fatal(err)
	}
	w.filed(t, 1, m.Subject)
	w.rel.recorder.await(t, "flagged mail to ask for a turn", func() bool { return len(w.alpha.gc.commands()) == 1 })
	restart("off")
	w.requirePlainRetry(t)
	w.rel.recorder.await(t, "the receiver to advance past the retry", func() bool {
		return slices.Contains(w.rel.recorder.reads(), 2)
	})
	if cmds := w.alpha.gc.commands(); len(cmds) != 1 {
		t.Fatalf("only the mail before rollback should request a turn, got %q", cmds)
	}
}

func (w *doorWorld) requirePlainRetry(t *testing.T) {
	t.Helper()
	before := doorTraffic(w.rel.recorder)
	filed := len(w.alphaAPI.inbox("reader"))
	client := w.door.gc(t, "alpha")
	m := gcLetter("writer", "For an older peer")
	m.Notify = true
	if _, err := client.SendMail(m); !errors.Is(err, api.ErrMailNotifyUnsupported) {
		t.Fatalf("expected gc's plain retry signal, got %v", err)
	}
	if n := doorTraffic(w.rel.recorder) - before; n != 0 {
		t.Fatalf("refusal made %d relay requests", n)
	}
	m.Notify = false
	if _, err := client.SendMail(m); err != nil {
		t.Fatal(err)
	}
	w.filed(t, filed+1, m.Subject)
	if n := doorTraffic(w.rel.recorder) - before; n != 2 {
		t.Fatalf("want one key lookup and one plain post, got %d requests", n)
	}
}

const doorMail = `{"from":"hub-town/writer","to":"reader","subject":"Question","body":"Any news?"}`

// A2: a request without the door token, or with any other, is refused and
// nothing is sealed or posted; with the token the mail goes. The token is 32
// random bytes in a file only the city's user can read, and door-token hands
// it to gc in the shape of gc's credential result.
func TestDoorSendsOnlyWithTheToken(t *testing.T) {
	w := newDoorWorld(t, nil)
	for i, authorization := range []string{
		"", "Bearer", "Bearer ", "Bearer wrong", "Bearer " + strings.Repeat("0", 64),
		"Basic " + w.door.token, w.door.token, w.door.bearer() + "0", w.door.bearer()[:len(w.door.bearer())-1],
	} {
		status, detail := w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", authorization, doorMail)
		if status != http.StatusUnauthorized || !strings.Contains(detail, "door token") {
			t.Errorf("authorization case %d: status %d detail %q", i, status, detail)
		}
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("refused requests reached the relay %d times", n)
	}

	sent, err := w.door.gc(t, "alpha").SendMail(gcLetter("hub-town/writer", subjectSentinel))
	if err != nil {
		t.Fatal(err)
	}
	if sent.ID == "" || sent.To != "reader" || sent.From != "hub/writer" {
		t.Fatalf("the door answered %+v", sent.Message)
	}
	if got := w.filed(t, 1, subjectSentinel); got != "hub/writer" {
		t.Fatalf("alpha filed the mail from %q", got)
	}
	if n := len(w.rel.recorder.matching(http.MethodPost, "/envelopes")); n != 1 {
		t.Fatalf("the relay took %d envelopes", n)
	}

	path := filepath.Join(w.hub.settings.StateDir, doorTokenFile)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file mode %#o", perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != w.door.token || len(got) != 64 {
		t.Fatalf("token file holds %d characters, not the 64 hex the door asks for", len(got))
	}

	cred, err := DoorCredential(w.hub.settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		t.Fatal(err)
	}
	var result clientauth.ExecResult
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		t.Fatal(err)
	}
	expires, err := time.Parse(time.RFC3339, result.ExpirationTimestamp)
	if err != nil || result.Token != w.door.token || !expires.After(time.Now()) {
		t.Fatalf("credential expires %q (%v)", result.ExpirationTimestamp, err)
	}
}

// A new token is made at each start, so a token taken while the door was
// down, by whoever held its port then, is refused once the agent is back.
// The token file is always 0600, and door-token never hands out a token
// the group or others can read.
func TestDoorTokenIsNewAtEachStart(t *testing.T) {
	w := newDoorWorld(t, nil)
	first := w.door
	first.run.stop(t)
	// While the agent is down gc has no token to send anyone.
	if _, err := DoorCredential(w.hub.settings, time.Now()); err == nil || !strings.Contains(err.Error(), "run makes") {
		t.Fatalf("door-token while the agent is down: %v", err)
	}
	w.hub.log = &syncBuffer{}
	again := w.hub.openDoor(t, w.hub.deps(w.rel.transport, w.hubAPI.transport()))
	if again.token == first.token {
		t.Fatal("the restarted agent kept the old token")
	}
	if status, _ := again.call(t, http.MethodPost, "/v0/city/alpha/mail", first.bearer(), doorMail); status != http.StatusUnauthorized {
		t.Fatalf("the old token: status %d", status)
	}
	if _, err := again.gc(t, "alpha").SendMail(gcLetter("writer", "After the restart")); err != nil {
		t.Fatalf("the new token: %v", err)
	}

	open := t.TempDir()
	path := filepath.Join(open, doorTokenFile)
	if err := os.WriteFile(path, []byte(strings.Repeat("ab", 32)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DoorCredential(Settings{StateDir: open}, time.Now()); err == nil || !strings.Contains(err.Error(), "open to group or others") {
		t.Fatalf("door-token with an open token file: %v", err)
	}
	if _, err := renewDoorToken(open); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the renewed token file: %v %v", info.Mode(), err)
	}
	if _, err := DoorCredential(Settings{StateDir: t.TempDir()}, time.Now()); err == nil || !strings.Contains(err.Error(), "run makes it") {
		t.Fatalf("door-token without a token: %v", err)
	}
}

// When run ends on an error, a send the door is still making ends with it:
// nothing the door started outlives the run that holds the state folder.
func TestDoorSendEndsWithTheRun(t *testing.T) {
	hub, alpha := newCityFixture(t, "hub"), newCityFixture(t, "alpha")
	hub.pin(alpha)
	hub.keygen()
	// Only the run's end may cut the key read short: the relay client's own
	// limit and the server's shutdown wait must not do it first.
	hub.settings.RequestLimit = testTimeout
	fetching := make(chan struct{})
	var fetched sync.Once
	var canceled atomic.Bool
	relayDeps := hub.deps(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/keys/"):
			fetched.Do(func() { close(fetching) })
			<-r.Context().Done()
			canceled.Store(true)
			return nil, r.Context().Err()
		case r.Method == http.MethodPut:
			// The relay refuses the key statement once a send is in flight,
			// which ends the run.
			<-fetching
			return problem(r, http.StatusForbidden, "refused"), nil
		}
		return problem(r, http.StatusNotFound, "unexpected"), nil
	}), newCityAPI(t, "hub", "writer").transport())
	hub.settings.Door = "127.0.0.1:0"
	ended := make(chan error, 1)
	go func() { ended <- Run(context.Background(), hub.settings, relayDeps) }()
	addr := strings.TrimPrefix(hub.log.await(t, "door listen="), "door listen=")
	cred, err := DoorCredential(hub.settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	door := doorAt{url: "http://" + addr, token: cred.Token}
	sent := make(chan error, 1)
	go func() {
		_, err := door.gc(t, "alpha").SendMail(gcLetter("writer", "Question"))
		sent <- err
	}()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "refused this city's key statement") {
			t.Fatalf("run ended with %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("run did not end")
	}
	if !canceled.Load() {
		t.Fatal("run returned while the door's send was still waiting on the relay")
	}
	select {
	case err := <-sent:
		if err == nil {
			t.Fatal("the cut send reported success")
		}
	case <-time.After(testTimeout):
		t.Fatal("the send never ended")
	}
}

// A3: with the token, every call but the mail send is refused with the
// plain message, and nothing reaches the relay.
func TestDoorCarriesMailOnly(t *testing.T) {
	w := newDoorWorld(t, nil)
	gc := w.door.gc(t, "alpha")
	if _, err := gc.ListMailInbox("reader", ""); err == nil || !strings.Contains(err.Error(), doorOnlyMail) {
		t.Errorf("mail inbox through the door: %v", err)
	}
	if _, err := gc.ListSessions("", "", false); err == nil || !strings.Contains(err.Error(), doorOnlyMail) {
		t.Errorf("session list through the door: %v", err)
	}
	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/v0/city/alpha/mail"},
		{http.MethodGet, "/v0/city/alpha/sessions"},
		{http.MethodPost, "/v0/city/alpha/sessions"},
		{http.MethodPost, "/v0/city/alpha/mail/m-1/reply"},
		{http.MethodPost, "/v0/city/alpha/mail/"},
		{http.MethodPost, "/v1/city/alpha/mail"},
		{http.MethodPut, "/v0/city/alpha/mail"},
		{http.MethodDelete, "/v0/city/alpha/mail/m-1"},
		{http.MethodDelete, "/v0/city/alpha/mail"},
		{http.MethodGet, "/healthz"},
	} {
		status, detail := w.door.call(t, req.method, req.path, w.door.bearer(), doorMail)
		if status != http.StatusNotFound || detail != doorOnlyMail {
			t.Errorf("%s %s: status %d detail %q", req.method, req.path, status, detail)
		}
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("refused calls reached the relay %d times", n)
	}
}

// A4: whatever city name stands in front of the sender gc writes, the label
// the relay sees carries this city's own id, and the sender's name arrives
// at the other end under it. A name for this city, its gc name or its relay
// id, is taken off the front; any other name stays part of the sender's name,
// so it cannot pass for another city.
func TestDoorLabelsMailWithThisCity(t *testing.T) {
	w := newDoorWorld(t, nil)
	gc := w.door.gc(t, "alpha")
	for i, tc := range []struct{ written, filed string }{
		{"hub-town/writer", "hub/writer"},
		{"hub/writer", "hub/writer"},
		{"writer", "hub/writer"},
		{" hub-town/rig/worker ", "hub/rig/worker"},
		{"hub-town/ writer", "hub/writer"},
		{"alpha/writer", "hub/alpha/writer"},
		{"hub-town/", "hub/human"},
	} {
		subject := fmt.Sprintf("Question %d", i)
		sent, err := gc.SendMail(gcLetter(tc.written, subject))
		if err != nil {
			t.Fatalf("%q: %v", tc.written, err)
		}
		if sent.From != tc.filed {
			t.Errorf("%q: the door answered sender %q, want %q", tc.written, sent.From, tc.filed)
		}
		posts := w.rel.recorder.matching(http.MethodPost, "/envelopes")
		env, err := envelope.ParseEnvelope(posts[len(posts)-1].body)
		if err != nil {
			t.Fatal(err)
		}
		if env.Label.From != "hub" || env.Label.To != "alpha" {
			t.Errorf("%q: label from %q to %q", tc.written, env.Label.From, env.Label.To)
		}
		if got := w.filed(t, i+1, subject); got != tc.filed {
			t.Errorf("%q: alpha filed the sender as %q, want %q", tc.written, got, tc.filed)
		}
	}
}

func TestDoorSendRefusalOrder(t *testing.T) {
	pins := t.TempDir()
	for _, tc := range []struct {
		name, from, to, dir string
		status              int
		reason, detail      string
	}{
		{"peer", "writer", "reader", pins, 404, "not-a-peer", "beta is not a peer"},
		{"pins", "writer", "reader", filepath.Join(pins, "missing"), 500, "not-sent", "peers folder"},
		{"sender length", strings.Repeat("w", 65536), "reader", pins, 422, "unfit", "over 65535 bytes"},
		{"recipient length", "writer", strings.Repeat("r", 65536), pins, 422, "unfit", "over 65535 bytes"},
		{"sender control", "w\x1briter", "reader", pins, 422, "unfit", "control character"},
		{"relay limit", "writer", "reader", pins, 422, "too-large", "relay's limit"},
	} {
		for _, fault := range []struct{ name, subject, body string }{
			{"subject NUL", "s\x00", ""}, {"body NUL", "s", "\x00"}, {"store limit", "s", strings.Repeat("x", 131072)},
		} {
			// The relay limit and sender control already preceded the store limit.
			if fault.name == "store limit" && (tc.name == "sender control" || tc.name == "relay limit") {
				continue
			}
			t.Run(tc.name+"/"+fault.name, func(t *testing.T) {
				var lines strings.Builder
				dr := door{
					token:  []byte("test-token"),
					sender: &sender{s: Settings{PeersDir: tc.dir}},
					log:    eventLog{l: log.New(&lines, "", 0), now: time.Now},
				}
				var in api.MailSendInput
				in.Body.From, in.Body.To = tc.from, tc.to
				in.Body.Subject, in.Body.Body = fault.subject, fault.body
				if tc.reason == "too-large" {
					in.Body.Body += strings.Repeat("x", envelope.MaxMailSize)
				}
				body, err := json.Marshal(in.Body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/v0/city/beta/mail", strings.NewReader(string(body)))
				req.Header.Set("Authorization", "Bearer test-token")
				rec := httptest.NewRecorder()
				dr.ServeHTTP(rec, req)
				if rec.Code != tc.status || !strings.Contains(lines.String(), "reason="+tc.reason+" ") || !strings.Contains(rec.Body.String(), tc.detail) {
					t.Fatalf("got %d %.200s %s, want %d %s (%s)", rec.Code, rec.Body.String(), lines.String(), tc.status, tc.reason, tc.detail)
				}
			})
		}
	}
}

// A5: a mail to a city that is not a pinned peer is refused before any
// request leaves the machine.
func TestDoorSendsOnlyToPinnedPeers(t *testing.T) {
	w := newDoorWorld(t, nil)
	for _, peer := range []string{"beta", "stranger", "Alpha", "-alpha"} {
		_, err := w.door.gc(t, peer).SendMail(gcLetter("writer", "Question"))
		if err == nil || !strings.Contains(err.Error(), peer+" is not a peer of this city") {
			t.Errorf("to %s: %v", peer, err)
		}
		status, _ := w.door.call(t, http.MethodPost, "/v0/city/"+peer+"/mail", w.door.bearer(), doorMail)
		if status != http.StatusNotFound {
			t.Errorf("to %s: status %d", peer, status)
		}
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("mail to strangers reached the relay %d times", n)
	}
}

// A6: the door listens on a loopback address and port or not at all; any
// other setting stops run before it makes anything.
func TestDoorListensOnLoopbackOnly(t *testing.T) {
	for _, addr := range []string{
		"0.0.0.0:0", "0.0.0.0:8471", ":8471", "[::]:8471", "192.0.2.1:8471",
		"localhost:8471", "relay.example:443", "127.0.0.1", "127.0.0.1:http", "127.0.0.1:65536",
	} {
		c := newCityFixture(t, "hub")
		c.settings.Door = addr
		err := Run(context.Background(), c.settings, c.deps(nil, nil))
		if err == nil || !strings.Contains(err.Error(), "setting "+SettingDoor) {
			t.Errorf("door %q: run answered %v", addr, err)
		}
		if _, err := os.Stat(c.settings.StateDir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("door %q: run made its state folder", addr)
		}
	}
	for _, addr := range []string{"", "127.0.0.1:8471", "127.0.0.2:0", "[::1]:8471"} {
		if err := checkDoor(addr); err != nil {
			t.Errorf("door %q: %v", addr, err)
		}
	}
}

// Refuse malformed requests and fields the relay cannot deliver.
func TestDoorRefusesWhatGCMailSendDoesNotWrite(t *testing.T) {
	w := newDoorWorld(t, nil)
	for _, tc := range []struct {
		name, body string
		status     int
		detail     string
	}{
		{"mistyped notify", `{"to":"reader","subject":"Question","notify":"true"}`, http.StatusUnprocessableEntity, "notify"},
		{"rig", `{"from":"writer","to":"reader","subject":"Question","rig":"lab"}`, http.StatusUnprocessableEntity, "rig"},
		{"another field", `{"from":"writer","to":"reader","subject":"Question","cc":["x"]}`, http.StatusUnprocessableEntity, "gc mail send"},
		{"not JSON", `from=writer`, http.StatusBadRequest, "JSON"},
		{"no recipient", `{"from":"writer","to":" ","subject":"Question"}`, http.StatusUnprocessableEntity, "recipient"},
		{"blank subject", `{"from":"writer","to":"reader","subject":" "}`, http.StatusUnprocessableEntity, "the subject is blank"},
		{"store argument too large", `{"from":"writer","to":"reader","subject":"s","body":"` + strings.Repeat("x", 131072) + `"}`, http.StatusUnprocessableEntity, "131071"},
		{"control in sender", `{"from":"wri\u001bter","to":"reader","subject":"Question"}`, http.StatusUnprocessableEntity, "control character"},
		{"long sender", `{"from":"` + strings.Repeat("w", 70000) + `","to":"reader","subject":"Question"}`, http.StatusUnprocessableEntity, "over 65535 bytes"},
		{"long recipient", `{"from":"writer","to":"` + strings.Repeat("r", 70000) + `","subject":"Question"}`, http.StatusUnprocessableEntity, "over 65535 bytes"},
		{"over the request limit", `{"from":"writer","to":"reader","subject":"Question","body":"` + strings.Repeat("x", maxDoorBody) + `"}`, http.StatusUnprocessableEntity, "over"},
	} {
		status, detail := w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", w.door.bearer(), tc.body)
		if status != tc.status || !strings.Contains(detail, tc.detail) {
			t.Errorf("%s: status %d detail %q", tc.name, status, detail)
		}
	}
	big := gcLetter("writer", "Question")
	big.Body = strings.Repeat("x", envelope.MaxMailSize)
	if _, err := w.door.gc(t, "alpha").SendMail(big); err == nil || !strings.Contains(err.Error(), "relay's limit") {
		t.Fatalf("a mail over the relay's limit: %v", err)
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("refused mail reached the relay %d times", n)
	}
	if files := stateFiles(t, w.hub.settings.StateDir); files[filepath.Join(peersDir, "alpha"+statementSuffix)] != "" {
		t.Fatal("a refused mail left the peer's key statement behind")
	}
}

// briefSleep waits a few milliseconds at most, so a back-off neither spins
// nor holds the test up.
func briefSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(min(d, 5*time.Millisecond))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// The ways the relay fails in TestDoorWhenTheRelayIsDown.
const (
	relayUp int32 = iota
	relayUnreachable
	relayRefusesPosts
)

// A7: with the relay unreachable, or refusing the post, gc's client gets an
// error status and a plain message, the door keeps nothing to send later,
// and a send once the relay is back goes without a restart.
func TestDoorWhenTheRelayIsDown(t *testing.T) {
	var state atomic.Int32
	w := newDoorWorld(t, func(d *Deps) {
		next := d.RelayTransport
		d.RelayTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch state.Load() {
			case relayUnreachable:
				return nil, refused()
			case relayRefusesPosts:
				if r.Method == http.MethodPost {
					return problem(r, http.StatusServiceUnavailable, "down"), nil
				}
			}
			return next.RoundTrip(r)
		})
		d.Sleep = briefSleep
	})
	// The hub's receive loop saves its place, with the relay's generation,
	// once its first read of its queue answers, and asks again only after
	// that save. Wait for the save, so the state folder is listed with every
	// file the hub writes of its own and only what the door kept is new later.
	place := filepath.Join(w.hub.settings.StateDir, placeFile)
	w.rel.recorder.await(t, "the hub's first save of its place", func() bool {
		_, err := os.Stat(place)
		return err == nil
	})
	before := stateFiles(t, w.hub.settings.StateDir)
	gc := w.door.gc(t, "alpha")
	for _, tc := range []struct {
		mode    int32
		message string
	}{
		{relayUnreachable, "the mail was not sent: fetching alpha's key statement: reason=unreachable"},
		{relayRefusesPosts, "the relay did not confirm the mail: posting the mail: relay answered HTTP 503 after 5 attempts"},
	} {
		state.Store(tc.mode)
		_, err := gc.SendMail(gcLetter("writer", subjectSentinel))
		if err == nil || api.IsConnError(err) || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("relay down (%d): %v", tc.mode, err)
		}
		status, detail := w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", w.door.bearer(), doorMail)
		if status != http.StatusInternalServerError || detail != tc.message {
			t.Fatalf("relay down (%d): status %d detail %q", tc.mode, status, detail)
		}
	}
	state.Store(relayUp)

	after := stateFiles(t, w.hub.settings.StateDir)
	for name, data := range after {
		if _, kept := before[name]; !kept && name != filepath.Join(peersDir, "alpha"+statementSuffix) {
			t.Errorf("the door kept %s", name)
		}
		if strings.Contains(data, subjectSentinel) || strings.Contains(data, bodySentinel) {
			t.Errorf("%s holds the mail", name)
		}
	}
	if n := len(w.rel.recorder.matching(http.MethodPost, "/envelopes")); n != 0 {
		t.Fatalf("the relay took %d envelopes while down", n)
	}

	if _, err := gc.SendMail(gcLetter("writer", "After")); err != nil {
		t.Fatalf("send after the relay is back: %v", err)
	}
	if got := w.filed(t, 1, "After"); got != "hub/writer" {
		t.Fatalf("alpha filed the mail from %q", got)
	}
}

// stateFiles reads every file under the state folder, by its path there.
func stateFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		files[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// No log line of the door carries the token, a subject or a body.
func TestDoorLogsNoSecret(t *testing.T) {
	w := newDoorWorld(t, nil)
	if _, err := w.door.gc(t, "alpha").SendMail(gcLetter("writer", subjectSentinel)); err != nil {
		t.Fatal(err)
	}
	w.filed(t, 1, subjectSentinel)
	w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", "Bearer "+strings.Repeat("f", 64), doorMail)
	w.door.call(t, http.MethodGet, "/v0/city/alpha/sessions", w.door.bearer(), "")
	log := w.hub.log.String()
	for _, secret := range []string{w.door.token, subjectSentinel, bodySentinel, strings.Repeat("f", 64)} {
		if strings.Contains(log, secret) {
			t.Fatalf("hub's log carries a secret %.12q", secret)
		}
	}
	for _, want := range []string{"door-sent ", "door-refused status=401", "door-refused status=404"} {
		if !slices.ContainsFunc(strings.Split(log, "\n"), func(line string) bool { return strings.Contains(line, want) }) {
			t.Errorf("hub's log has no %q line", want)
		}
	}
}

// ended waits for a run stopped by its cancel and returns how it ended. The
// test's cleanup then finds the run already ended.
func (r *running) ended(t testing.TB) error {
	t.Helper()
	select {
	case err := <-r.done:
		close(r.done)
		return err
	case <-time.After(testTimeout):
		t.Fatal("agent did not stop")
		return nil
	}
}

// soloDoor runs hub's agent alone with a door. Its relay is a scripted
// stand-in that answers a read at once when the run ends, so the run's stop
// reaches the door without delay.
func soloDoor(t *testing.T, adjust func(*Deps)) (*cityFixture, doorAt) {
	t.Helper()
	hub := newCityFixture(t, "hub")
	hub.keygen()
	d := hub.deps(newScriptedRelay().transport(), newCityAPI(t, "hub", "writer").transport())
	if adjust != nil {
		adjust(&d)
	}
	return hub, hub.openDoor(t, d)
}

// takePort binds addr as soon as it is free, as any local process could: it
// runs another city's agent with its door on addr until that door listens.
// Each run that finds the port taken ends at once; the one that binds then
// ends too, since its relay refuses its key statement.
func takePort(t *testing.T, addr string) {
	t.Helper()
	taker := newCityFixture(t, "beta")
	taker.keygen()
	taker.settings.Door = addr
	refusing := taker.deps(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return problem(r, http.StatusForbidden, "refused"), nil
	}), nil)
	deadline := time.Now().Add(testTimeout)
	for {
		err := Run(context.Background(), taker.settings, refusing)
		if len(taker.log.lines("door listen=")) > 0 {
			return
		}
		if err == nil || !strings.HasPrefix(err.Error(), "door: ") {
			t.Fatalf("another agent with its door on %s: %v", addr, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the door's port never came free: %v", err)
		}
	}
}

// noDoorToken fails the test if door-token would hand gc a token.
func noDoorToken(t *testing.T, s Settings) {
	t.Helper()
	if cred, err := DoorCredential(s, time.Now()); err == nil {
		t.Fatalf("door-token handed out a token (%d characters) while no door of this run held the port", len(cred.Token))
	}
	if _, err := os.Stat(filepath.Join(s.StateDir, doorTokenFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the door token is on disk: %v", err)
	}
}

// writeStaleToken leaves a door token as a run killed before its stop leaves
// it: 64 hex characters in a 0600 file.
func writeStaleToken(t *testing.T, stateDir string) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, doorTokenFile), []byte(strings.Repeat("ab", doorTokenBytes)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DoorCredential(Settings{StateDir: stateDir}, time.Now()); err != nil {
		t.Fatalf("the stale token does not read as a token: %v", err)
	}
}

// awaitContinue writes a mail send's headers with Expect: 100-continue and
// returns once the door asks for the body, so its handler runs and waits on
// the read.
func awaitContinue(t *testing.T, conn net.Conn, door doorAt) {
	t.Helper()
	addr := strings.TrimPrefix(door.url, "http://")
	if _, err := fmt.Fprintf(conn, "POST /v0/city/alpha/mail HTTP/1.1\r\nHost: %s\r\nAuthorization: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		addr, door.bearer(), len(doorMail)); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 100 ") {
		t.Fatalf("the door did not ask for the body: %q %v", line, err)
	}
	if _, err := io.WriteString(conn, doorMail[:len(doorMail)/2]); err != nil {
		t.Fatal(err)
	}
}

// The door token is gone before the door lets its port go. A caller that
// never finishes its headers holds the stop open for seconds after the
// listener closes; a process that takes the port in that time finds no token
// for gc to hand it.
func TestDoorTokenGoesBeforeTheDoorCloses(t *testing.T) {
	hub, door := soloDoor(t, nil)
	addr := strings.TrimPrefix(door.url, "http://")
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idle.Close() }()
	if _, err := io.WriteString(idle, "POST / HTTP/1.1\r\n"); err != nil {
		t.Fatal(err)
	}
	// The door accepts in the order callers connect: once a later caller
	// has its answer, the idle caller is the door's to wait for at the stop.
	if status, _ := door.call(t, http.MethodGet, "/", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("a caller with no token: status %d", status)
	}
	door.run.cancel()
	// The run's loop has ended; its door's stop comes next.
	hub.log.await(t, "stop place=")
	takePort(t, addr)
	noDoorToken(t, hub.settings)
	_ = idle.Close()
	if err := door.run.ended(t); err != nil {
		t.Fatalf("agent run: %v", err)
	}
}

// Once run holds the state folder no live agent owns it, so a door token
// found there is a killed run's. It goes at the start, whether the door then
// listens or not: no token is on disk unless this run's door holds the port.
func TestDoorTokenOfAKilledRunGoesAtStart(t *testing.T) {
	t.Run("the door's port held by another process", func(t *testing.T) {
		// Hub's running agent holds the port beta's door is set to.
		_, held := soloDoor(t, nil)
		beta := newCityFixture(t, "beta")
		beta.keygen()
		writeStaleToken(t, beta.settings.StateDir)
		beta.settings.Door = strings.TrimPrefix(held.url, "http://")
		if err := Run(context.Background(), beta.settings, beta.deps(nil, nil)); err == nil || !strings.HasPrefix(err.Error(), "door: ") {
			t.Fatalf("run with its door's port taken: %v", err)
		}
		noDoorToken(t, beta.settings)
	})
	t.Run("no door", func(t *testing.T) {
		hub := newCityFixture(t, "hub")
		hub.keygen()
		writeStaleToken(t, hub.settings.StateDir)
		start(t, hub.settings, hub.deps(newScriptedRelay().transport(), newCityAPI(t, "hub", "writer").transport()))
		hub.log.await(t, "start city=")
		noDoorToken(t, hub.settings)
	})
}

// heldRefusals holds each door-refused log line until the test lets it go,
// and says when one is waiting.
type heldRefusals struct {
	w        io.Writer
	waiting  chan struct{}
	release  chan struct{}
	released sync.Once
}

func (h *heldRefusals) Write(p []byte) (int, error) {
	if strings.Contains(string(p), " door-refused ") {
		select {
		case h.waiting <- struct{}{}:
		default:
		}
		<-h.release
	}
	return h.w.Write(p)
}

// letGo writes every line held and every line after without holding it.
func (h *heldRefusals) letGo() { h.released.Do(func() { close(h.release) }) }

// No door handler outlives the run. A caller that stops halfway through its
// body holds its handler past the stop's wait; the stop then closes the
// door's connections, which cuts the handler's read short, and waits for the
// handler to end, so nothing touches the state folder or the log once run
// has returned.
func TestNoDoorHandlerOutlivesTheRun(t *testing.T) {
	held := &heldRefusals{waiting: make(chan struct{}, 1), release: make(chan struct{})}
	hub, door := soloDoor(t, func(d *Deps) { held.w, d.Log = d.Log, held })
	// Cleanups run last first: a test that fails early lets the handler go
	// before the run's own cleanup waits for it.
	t.Cleanup(held.letGo)
	conn, err := net.Dial("tcp", strings.TrimPrefix(door.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	awaitContinue(t, conn, door)
	door.run.cancel()
	select {
	case <-held.waiting:
	case <-time.After(testTimeout):
		t.Fatal("the cut send's handler never logged its refusal")
	}
	// The handler is held in its log line: the run must still be waiting.
	select {
	case err := <-door.run.done:
		close(door.run.done)
		t.Fatalf("run returned (%v) while the cut send's handler still ran", err)
	case <-time.After(200 * time.Millisecond):
	}
	held.letGo()
	_ = door.run.ended(t)
	lines := hub.log.lines("door-refused ")
	if len(lines) != 1 {
		t.Fatalf("when run returned the cut send's handler had logged %d lines: %q", len(lines), lines)
	}
	// 400, not 408: the stop closed the connection 5 seconds after the run
	// ended, well inside the read's own 10 seconds.
	if !strings.Contains(lines[0], "status=400 reason=broken-read") {
		t.Fatalf("the cut send's handler logged %q", lines[0])
	}
}

// failingReader fails every read with its error.
type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

// A body the door could not read, cut by a timeout or a reset, gets its own
// refusal and log reason: it is not a field gc mail send does not write.
func TestDoorTellsABrokenReadFromAnUnknownField(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"a read timeout", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}, http.StatusRequestTimeout},
		{"a reset", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, http.StatusBadRequest},
		{"a body cut short", io.ErrUnexpectedEOF, http.StatusBadRequest},
	} {
		body := io.MultiReader(strings.NewReader(doorMail[:len(doorMail)/2]), failingReader{tc.err})
		_, refusal := readMailSend(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v0/city/alpha/mail", body), false)
		if refusal == nil || refusal.reason != "broken-read" || refusal.status != tc.status || strings.Contains(refusal.detail, "field") {
			t.Errorf("%s: refusal %+v", tc.name, refusal)
		}
	}
	_, refusal := readMailSend(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v0/city/alpha/mail",
		strings.NewReader(`{"from":"writer","to":"reader","subject":"Question","cc":["x"]}`)), false)
	if refusal == nil || refusal.reason != "unknown-field" {
		t.Errorf("a field gc mail send does not write: refusal %+v", refusal)
	}

	// Through the door: a caller that resets its connection halfway through
	// the body is logged as a broken read.
	w := newDoorWorld(t, nil)
	conn, err := net.Dial("tcp", strings.TrimPrefix(w.door.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	awaitContinue(t, conn, w.door)
	if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if line := w.hub.log.await(t, "door-refused "); !strings.Contains(line, "reason=broken-read") {
		t.Fatalf("the door logged %q", line)
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("the cut send reached the relay %d times", n)
	}
}

func TestDoorClipsAtRuneBoundary(t *testing.T) {
	prefix := strings.Repeat("x", maxLoggedPath-1)
	if got := clipped(prefix + "界"); got != prefix {
		t.Fatalf("clipped peer %q, want %q", got, prefix)
	}
}

// An invalid peer is clipped in both the log and the 404 detail.
func TestDoorCutsAnInvalidPeerToTheLoggedLength(t *testing.T) {
	w := newDoorWorld(t, nil)
	peer := strings.Repeat("x", 4*maxLoggedPath)
	status, detail := w.door.call(t, http.MethodPost, "/v0/city/"+peer+"/mail", w.door.bearer(), doorMail)
	if status != http.StatusNotFound || !strings.Contains(detail, "is not a peer of this city") || strings.Contains(detail, peer[:maxLoggedPath+1]) {
		t.Fatalf("status %d detail %d bytes: %.60q", status, len(detail), detail)
	}
	if line := w.hub.log.await(t, "door-refused "); strings.Contains(line, peer[:maxLoggedPath+1]) {
		t.Fatalf("the log line carries %d bytes: %.60q", len(line), line)
	}
}

// The door takes one JSON object and nothing after it but white space; a
// root that is no object is refused as one, with no empty field name.
func TestDoorTakesOneJSONObject(t *testing.T) {
	w := newDoorWorld(t, nil)
	for _, tc := range []struct {
		name, body string
		status     int
		detail     string
	}{
		{"a second object", doorMail + doorMail, http.StatusBadRequest, "not the JSON gc mail send writes"},
		{"bytes after the object", doorMail + "x", http.StatusBadRequest, "not the JSON gc mail send writes"},
		{"an array", `[]`, http.StatusUnprocessableEntity, "not a JSON object"},
		{"null", ` null `, http.StatusUnprocessableEntity, "not a JSON object"},
		{"a string", `"mail"`, http.StatusUnprocessableEntity, "not a JSON object"},
	} {
		status, detail := w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", w.door.bearer(), tc.body)
		if status != tc.status || !strings.Contains(detail, tc.detail) || strings.Contains(detail, "  ") {
			t.Errorf("%s: status %d detail %q", tc.name, status, detail)
		}
	}
	if n := doorTraffic(w.rel.recorder); n != 0 {
		t.Fatalf("refused bodies reached the relay %d times", n)
	}
	if status, detail := w.door.call(t, http.MethodPost, "/v0/city/alpha/mail", w.door.bearer(), doorMail+"\n\t "); status != http.StatusCreated {
		t.Fatalf("white space after the object: status %d detail %q", status, detail)
	}
}
