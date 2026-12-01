package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	w.rel.recorder.await(t, "alpha to publish its key", func() bool {
		return len(w.rel.recorder.matching("PUT", "/alpha/key")) > 0
	})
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

// What gc's client writes besides the four fields is refused, and so is a
// body that does not parse or a mail a city's store could not take. A notify
// field is refused the way gc reads a city that does not take one, so gc mail
// send --notify sends again without it.
func TestDoorRefusesWhatGCMailSendDoesNotWrite(t *testing.T) {
	w := newDoorWorld(t, nil)
	notify := gcLetter("writer", "Question")
	notify.Notify = true
	if _, err := w.door.gc(t, "alpha").SendMail(notify); !errors.Is(err, api.ErrMailNotifyUnsupported) {
		t.Fatalf("send --notify: %v", err)
	}
	for _, tc := range []struct {
		name, body string
		status     int
		detail     string
	}{
		{"rig", `{"from":"writer","to":"reader","subject":"Question","rig":"lab"}`, http.StatusUnprocessableEntity, "rig"},
		{"another field", `{"from":"writer","to":"reader","subject":"Question","cc":["x"]}`, http.StatusUnprocessableEntity, "gc mail send"},
		{"not JSON", `from=writer`, http.StatusBadRequest, "JSON"},
		{"no recipient", `{"from":"writer","to":" ","subject":"Question"}`, http.StatusUnprocessableEntity, "recipient"},
		{"blank subject", `{"from":"writer","to":"reader","subject":" "}`, http.StatusUnprocessableEntity, "the subject is blank"},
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
