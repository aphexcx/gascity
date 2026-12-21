package relay

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/citywriteauth"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

type fixture struct {
	t      *testing.T
	cfg    Config
	server *Server
	sign   map[string]ed25519.PrivateKey
	box    map[string]*ecdh.PrivateKey
	log    safeLog
}

type safeLog struct {
	sync.Mutex
	buf bytes.Buffer
}

func (l *safeLog) Write(b []byte) (int, error) {
	l.Lock()
	defer l.Unlock()
	return l.buf.Write(b)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, cfg: DefaultConfig(), sign: make(map[string]ed25519.PrivateKey), box: make(map[string]*ecdh.PrivateKey)}
	f.cfg.Hub = "hub"
	f.cfg.KeysDir = t.TempDir()
	f.cfg.StorePath = filepath.Join(t.TempDir(), "relay.db")
	for _, city := range []string{"hub", "alpha", "beta"} {
		f.addKey(city)
	}
	f.open()
	t.Cleanup(func() {
		if err := f.server.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	s, err := Open(f.cfg, &f.log)
	if err != nil {
		f.t.Fatal(err)
	}
	f.server = s
}

func (f *fixture) addKey(city string) {
	f.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	f.sign[city] = priv
	if err := os.WriteFile(filepath.Join(f.cfg.KeysDir, city+".pub"), []byte(base64.StdEncoding.EncodeToString(pub)), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.box[city], err = envelope.GenerateKey()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) statement(city, signer string, issued int64) []byte {
	f.t.Helper()
	s, err := envelope.SignStatement(city, "first", f.box[city].PublicKey(), issued, f.sign[signer])
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := s.MarshalBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) letter(from, to, id string) []byte {
	f.t.Helper()
	label := envelope.Label{Version: envelope.Version, From: from, To: to, ID: id, Sent: time.Now().Unix()}
	mail := envelope.Mail{ID: id, From: from + "/writer", To: to + "/reader", Subject: "private subject sentinel", Body: "private body sentinel"}
	key := f.box[to]
	if key == nil {
		key = f.box["alpha"]
	}
	e, err := envelope.Seal(label, mail, f.sign[from], key.PublicKey())
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := e.MarshalBinary()
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) token(city, method, path string, body []byte) string {
	f.t.Helper()
	u := httptest.NewRequest(method, path, nil).URL
	tok, err := envelope.MintGrant(f.sign[city], city, city, envelope.RequestFromURL(method, u, body), time.Minute)
	if err != nil {
		f.t.Fatal(err)
	}
	return tok
}

func (f *fixture) request(method, path string, body []byte, tok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if tok != "" {
		req.Header.Set("X-GC-Relay-Grant", tok)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, req)
	return w
}

func (f *fixture) call(city, method, suffix string, body []byte, want int) []byte {
	f.t.Helper()
	path := "/v1/city/" + city + "/" + suffix
	w := f.request(method, path, body, f.token(city, method, path, body))
	if w.Code != want {
		f.t.Fatalf("%s %s: got %d, want %d", method, suffix, w.Code, want)
	}
	return w.Body.Bytes()
}

func (f *fixture) read(after int64) []Delivery {
	f.t.Helper()
	var batch []Delivery
	b := f.call("hub", "GET", fmt.Sprintf("queue?after=%d&wait=0s", after), nil, 200)
	if err := json.Unmarshal(b, &batch); err != nil || batch == nil {
		f.t.Fatalf("invalid batch: %v", err)
	}
	return batch
}

func TestExchange(t *testing.T) {
	f := newFixture(t)
	for _, city := range []string{"hub", "alpha"} {
		f.call(city, "PUT", "key", f.statement(city, city, 1), 204)
	}
	for city, peer := range map[string]string{"alpha": "hub", "hub": "alpha"} {
		if got := f.call(city, "GET", "keys/"+peer, nil, 200); !bytes.Equal(got, f.statement(peer, peer, 1)) {
			t.Fatal("key mismatch")
		}
	}
	wire := f.letter("alpha", "hub", "first")
	f.call("alpha", "POST", "envelopes", wire, 204)
	batch := f.read(0)
	if len(batch) != 1 || batch[0].Number != 1 || !bytes.Equal(batch[0].Envelope, wire) {
		t.Fatal("envelope mismatch")
	}
	if w := f.request("GET", "/healthz", nil, ""); w.Code != 200 || w.Body.String() != "ok" {
		t.Fatal("health response")
	}
	file, err := os.ReadFile(f.cfg.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	response, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{[]byte("private subject sentinel"), []byte("private body sentinel"), f.sign["alpha"], f.box["hub"].Bytes()} {
		for _, data := range [][]byte{file, f.log.buf.Bytes(), response} {
			if bytes.Contains(data, secret) {
				t.Fatal("private material appeared at relay")
			}
		}
	}
}

func TestPostRefusalOrder(t *testing.T) {
	id := strings.Repeat("x", 129)
	for _, tc := range []struct {
		name, caller, from, to string
		setup                  func(*fixture) error
		want                   int
	}{
		{"non-hub", "alpha", "alpha", "beta", nil, 403},
		{"self", "alpha", "alpha", "alpha", nil, 403},
		{"sender", "alpha", "beta", "hub", nil, 403},
		{"unknown", "hub", "hub", "unknown", nil, 403},
		{"existing label", "alpha", "alpha", "hub", func(f *fixture) error {
			// A label written before the ID limit can still own this ID.
			_, err := f.server.store.db.Exec("INSERT INTO labels VALUES(?, 'beta', 'hub', 1, 1, ?)", []byte(id), time.Now().Unix())
			return err
		}, 409},
		{"rate", "alpha", "alpha", "hub", func(f *fixture) error {
			now := time.Now()
			f.server.now = func() time.Time { return now }
			f.server.config.PostsPerMinute = 1
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "first"), 204)
			return nil
		}, 429},
		{"full queue", "hub", "hub", "alpha", func(f *fixture) error {
			_, err := f.server.store.db.Exec(`WITH RECURSIVE numbers(n) AS (
 VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n < ?
) INSERT INTO envelopes SELECT 'alpha', n, ?, ? FROM numbers`, queueCapacity, f.letter("hub", "alpha", "queued"), time.Now().Unix())
			if err != nil {
				return err
			}
			if err := f.server.Close(); err != nil {
				return err
			}
			f.open()
			return nil
		}, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.setup != nil {
				if err := tc.setup(f); err != nil {
					t.Fatal(err)
				}
			}
			f.call(tc.caller, "POST", "envelopes", f.letter(tc.from, tc.to, id), tc.want)
		})
	}
}

func TestPairsAndKeyStatements(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		caller, from, to string
		want             int
	}{
		{"alpha", "alpha", "beta", 403},
		{"alpha", "alpha", "hub", 204},
		{"hub", "hub", "beta", 204},
		{"alpha", "alpha", "alpha", 403},
		{"alpha", "beta", "hub", 403},
		{"hub", "hub", "unknown", 403},
	} {
		f.call(c.caller, "POST", "envelopes", f.letter(c.from, c.to, c.from+"-"+c.to), c.want)
	}
	f.call("alpha", "GET", "keys/beta", nil, 403)
	f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 2), 204)
	f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 2), 204)
	f.call("alpha", "PUT", "key", f.statement("alpha", "alpha", 1), 409)
	f.call("alpha", "PUT", "key", f.statement("alpha", "beta", 3), 403)
	f.call("alpha", "PUT", "key", f.statement("beta", "beta", 3), 403)
}

func TestPostBoundsLabelID(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.server.now = func() time.Time { return now }
	f.server.config.PostsPerMinute = 2
	id := strings.Repeat("x", 128)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", id), 204)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", id+"x"), 400)
	// The rejected post must leave the second slot available.
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "second"), 204)
	var n int
	if err := f.server.store.db.QueryRow("SELECT count(*) FROM labels WHERE length(id)>128").Scan(&n); err != nil || n != 0 {
		t.Fatalf("oversize labels = %d, err = %v", n, err)
	}
	// Even a matching label from an older store cannot admit an oversize ID.
	if _, err := f.server.store.db.Exec("UPDATE labels SET id=? WHERE id=?", []byte(id+"x"), []byte(id)); err != nil {
		t.Fatal(err)
	}
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", id+"x"), 400)
}

func TestQueueShareAndRate(t *testing.T) {
	f := newFixture(t)
	f.server.config.PostsPerMinute = 100
	for i := range 64 {
		f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", fmt.Sprint(i)), 204)
	}
	// A lost response is still retryable when the sender has no slots.
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "0"), 204)
	checkLimit := func(city, id, want string) {
		t.Helper()
		path := "/v1/city/" + city + "/envelopes"
		wire := f.letter(city, "hub", id)
		w := f.request("POST", path, wire, f.token(city, "POST", path, wire))
		if w.Code != 429 || w.Header().Get("X-GC-Relay-Limit") != want {
			t.Fatalf("got %d %v, want 429 %s", w.Code, w.Header(), want)
		}
	}
	checkLimit("alpha", "over", "queue")
	// The previous schema had envelopes but no sender index. Reopening
	// must count this backlog before accepting another post.
	if _, err := f.server.store.db.Exec("DROP TRIGGER release_share; DROP TABLE queue_senders"); err != nil {
		t.Fatal(err)
	}
	if err := f.server.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	now := time.Now()
	f.server.now = func() time.Time { return now }
	f.server.config.PostsPerMinute = 100
	checkLimit("alpha", "over", "queue")
	f.server.config.PostsPerMinute = 1
	f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "other"), 204)
	checkLimit("beta", "fast", "rate")
	f.read(0)
	f.read(1)
	f.server.config.PostsPerMinute = 100
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "over"), 204)
}

func TestQueueShareAcrossPairs(t *testing.T) {
	for _, tc := range []struct {
		name, pairs, from, to string
		limit                 int
		// others still post to the recipient; elsewhere still takes the
		// sender's mail, since a share is held at one recipient.
		others, elsewhere []string
	}{
		{"one peer", "alpha beta\n", "alpha", "beta", 64, []string{"hub"}, []string{"hub"}},
		{"reverse", "alpha beta\n", "beta", "alpha", 64, []string{"hub"}, []string{"hub"}},
		{"two peers", "alpha beta\nbeta gamma\n", "alpha", "beta", 64, []string{"gamma", "hub"}, []string{"hub"}},
		{"two recipients", "alpha beta\nalpha gamma\n", "alpha", "beta", 64, []string{"hub"}, []string{"gamma", "hub"}},
		{"to hub", "", "alpha", "hub", 64, []string{"beta"}, nil},
		{"from hub", "", "hub", "alpha", 1024, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := relayFixture(t, "hub", "alpha", "beta")
			f.addKey("gamma")
			if tc.pairs != "" {
				f.writePairs(tc.pairs)
			}
			f.open()

			// Seed the queue counter and sender index up to the last free
			// slot. Exercise both sides of the limit through the HTTP handler.
			db := f.server.store.db
			if _, err := db.Exec("INSERT INTO queues VALUES(?,?)", tc.to, tc.limit-1); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`WITH RECURSIVE numbers(n) AS (
 VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n < ?
) INSERT INTO queue_senders SELECT ?, n, ? FROM numbers`, tc.limit-1, tc.to, tc.from); err != nil {
				t.Fatal(err)
			}
			last := f.letter(tc.from, tc.to, "last")
			f.call(tc.from, "POST", "envelopes", last, 204)
			// A retry still succeeds. A full share precedes the ID length check.
			f.call(tc.from, "POST", "envelopes", last, 204)
			path := "/v1/city/" + tc.from + "/envelopes"
			for _, id := range []string{"over", strings.Repeat("x", 129)} {
				wire := f.letter(tc.from, tc.to, id)
				w := f.request("POST", path, wire, f.token(tc.from, "POST", path, wire))
				if w.Code != 429 || w.Header().Get(LimitHeader) != "queue" {
					t.Errorf("post with %d-byte ID: got %d %v, want 429 queue", len(id), w.Code, w.Header())
				}
			}
			for _, other := range tc.others {
				f.call(other, "POST", "envelopes", f.letter(other, tc.to, other), 204)
			}
			for _, recipient := range tc.elsewhere {
				f.call(tc.from, "POST", "envelopes", f.letter(tc.from, recipient, "to-"+recipient), 204)
			}
		})
	}
}

// postUntilRefused posts new mail from one city to another until the relay
// refuses one, and returns how many it took and the refusal.
func (f *fixture) postUntilRefused(from, to string) (int, *httptest.ResponseRecorder) {
	f.t.Helper()
	path := "/v1/city/" + from + "/envelopes"
	for n := 0; n <= queueCapacity; n++ {
		wire := f.letter(from, to, fmt.Sprintf("%s-%s-%d", from, to, n))
		if w := f.request("POST", path, wire, f.token(from, "POST", path, wire)); w.Code != 204 {
			return n, w
		}
	}
	f.t.Fatalf("%s posted more than %d to %s", from, queueCapacity, to)
	return 0, nil
}

// Mail from listed peers fills exactly half of a city's queue, so the hub
// keeps the other half however many listed peers fill their shares. Sixteen
// full shares would otherwise take the whole queue. The half is a limit at
// a city only: at the hub, the same peers' mail fills the whole queue.
func TestQueueKeepsRoomForTheHub(t *testing.T) {
	f := relayFixture(t, "hub", "alpha", "beta")
	var pairs strings.Builder
	peers := make([]string, 16)
	for i := range peers {
		peers[i] = fmt.Sprintf("peer%02d", i+1)
		f.addKey(peers[i])
		fmt.Fprintf(&pairs, "%s beta\n", peers[i])
	}
	f.writePairs(pairs.String())
	f.open()
	now := time.Now()
	f.server.now = func() time.Time { return now }
	f.server.config.PostsPerMinute = 4 * queueCapacity

	held := 0
	for _, peer := range peers {
		n, refusal := f.postUntilRefused(peer, "beta")
		if refusal.Code != 429 || refusal.Header().Get(LimitHeader) != "queue" {
			t.Fatalf("%s's refusal: got %d %v, want 429 queue", peer, refusal.Code, refusal.Header())
		}
		if n > 64 {
			t.Fatalf("%s holds %d of beta's queue, more than its share", peer, n)
		}
		held += n
	}
	if held != queueCapacity/2 {
		t.Fatalf("listed peers hold %d of beta's %d slots, want exactly half", held, queueCapacity)
	}
	n, refusal := f.postUntilRefused("hub", "beta")
	if n+held != queueCapacity || refusal.Code != 429 || refusal.Header().Get(LimitHeader) != "queue" {
		t.Fatalf("the hub posted %d after the peers' %d, then got %d %v; want the queue's last %d, then 429 queue",
			n, held, refusal.Code, refusal.Header(), queueCapacity-held)
	}
	// The peers' half is a limit at a city: at the hub each peer fills its
	// own share, and together they pass the half and fill the whole queue.
	atHub := 0
	for _, peer := range peers {
		n, refusal := f.postUntilRefused(peer, "hub")
		if n != senderShare || refusal.Code != 429 || refusal.Header().Get(LimitHeader) != "queue" {
			t.Fatalf("%s posted %d to the hub, then got %d %v; want its share of %d, then 429 queue", peer, n, refusal.Code, refusal.Header(), senderShare)
		}
		atHub += n
	}
	if atHub != queueCapacity {
		t.Fatalf("listed peers hold %d of the hub's %d slots, want all of them", atHub, queueCapacity)
	}
}

func TestGenerationSurvivesRestartAndRejectsStalePlace(t *testing.T) {
	f := newFixture(t)
	generation := func() string {
		path := "/v1/city/hub/queue?after=0&wait=0s"
		w := f.request("GET", path, nil, f.token("hub", "GET", path, nil))
		g := w.Header().Get("X-GC-Relay-Generation")
		if w.Code != 200 || g == "" {
			t.Fatalf("no generation on read: %d %v", w.Code, w.Header())
		}
		return g
	}
	old := generation()
	if err := f.server.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if generation() != old {
		t.Fatal("ordinary restart changed generation")
	}
	if err := f.server.Close(); err != nil {
		t.Fatal(err)
	}
	f.cfg.StorePath = filepath.Join(t.TempDir(), "new.db")
	f.open()
	current := generation()
	if current == old {
		t.Fatal("new store reused generation")
	}
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "new"), 204)
	for _, g := range []string{old, "", current + "&generation=" + old} {
		f.call("hub", "GET", "queue?after=1&wait=0s&generation="+g, nil, 400)
	}
	if len(f.read(0)) != 1 {
		t.Fatal("stale place erased unread mail")
	}
	f.call("hub", "GET", "queue?after=1&wait=0s&generation="+current, nil, 200)
	if len(f.read(0)) != 0 {
		t.Fatal("current place did not acknowledge mail")
	}
}

func TestRestoreCannotAcknowledgeUnofferedMail(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			f := newFixture(t)
			path := "/v1/city/hub/queue?wait=0s"
			w := f.request("GET", path, nil, f.token("hub", "GET", path, nil))
			g := ""
			if !legacy {
				g = "&generation=" + w.Header().Get("X-GC-Relay-Generation")
			}
			f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "first"), 204)
			f.read(0)
			f.read(1)
			if err := f.server.Close(); err != nil {
				t.Fatal(err)
			}
			// Restore at 1 with the same generation. The absent agent has
			// already filed a different number 2 in the lost timeline.
			f.open()
			for _, id := range []string{"replacement", "third"} {
				f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", id), 204)
			}
			f.call("hub", "GET", "queue?after=2&wait=0s"+g, nil, 400)
			if got := f.read(0); len(got) != 2 || got[0].Number != 2 || got[1].Number != 3 {
				t.Fatalf("unread queue after stale acknowledgement: %d items", len(got))
			}
			f.call("hub", "GET", "queue?after=3&wait=0s"+g, nil, 200)
			if len(f.read(0)) != 0 {
				t.Fatal("offer was not acknowledged")
			}
		})
	}
}

func TestCursorAndDuplicateIDsAcrossRestart(t *testing.T) {
	f := newFixture(t)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "one"), 204)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "one"), 204)
	f.call("beta", "POST", "envelopes", f.letter("beta", "hub", "one"), 409)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "two"), 204)
	if len(f.read(0)) != 2 {
		t.Fatal("duplicate post")
	}
	if batch := f.read(1); len(batch) != 1 || batch[0].Number != 2 {
		t.Fatal("cursor failed")
	}
	if batch := f.read(0); len(batch) != 1 || batch[0].Number != 2 {
		t.Fatal("stale cursor")
	}
	path := "/v1/city/hub/queue?after=2&wait=0s"
	tok := f.token("hub", "GET", path, nil)
	if f.request("GET", path, nil, tok).Code != 200 {
		t.Fatal("first use failed")
	}
	if err := f.server.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if f.request("GET", path, nil, tok).Code != 401 {
		t.Fatal("restart forgot spent grant")
	}
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "one"), 204)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "three"), 204)
	if batch := f.read(0); len(batch) != 1 || batch[0].Number != 3 {
		t.Fatal("queue numbers reset")
	}
}

func TestTwoRelayProcessesShareSingleUse(t *testing.T) {
	f := newFixture(t)
	other, err := Open(f.cfg, &f.log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	}()
	path := "/v1/city/alpha/envelopes"
	data := f.letter("alpha", "hub", "shared")
	token := f.token("alpha", "POST", path, data)
	codes := make(chan int, 2)
	for _, s := range []*Server{f.server, other} {
		go func() {
			r := httptest.NewRequest("POST", path, bytes.NewReader(data))
			r.Header.Set(grantHeader, token)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			codes <- w.Code
		}()
	}
	a, b := <-codes, <-codes
	if min(a, b) != 204 || max(a, b) != 401 || len(f.read(0)) != 1 {
		t.Fatalf("shared grant results %d, %d", a, b)
	}
}

func TestGrantExpiredBeforeStoreAdmission(t *testing.T) {
	f := newFixture(t)
	if err := f.server.store.Use("alpha/expired", time.Now().Add(-time.Minute)); err == nil {
		t.Fatal("grant recorded after its acceptance deadline")
	}
	var count int
	if err := f.server.store.db.QueryRow("SELECT count(*) FROM grants").Scan(&count); err != nil || count != 0 {
		t.Fatalf("expired grant count %d, error %v", count, err)
	}
}

func TestStoreFailuresHavePrivateDiagnostics(t *testing.T) {
	f := newFixture(t)
	// The signed read succeeds at authentication but fails at queue storage.
	if _, err := f.server.store.db.Exec("DROP TABLE envelopes"); err != nil {
		t.Fatal(err)
	}
	f.call("hub", "GET", "queue?wait=0s", nil, 500)
	if log := f.log.buf.String(); !strings.Contains(log, "call=read") || !strings.Contains(log, "error=storage") {
		t.Fatal("missing queue storage diagnostic")
	}
	if _, err := f.server.store.db.Exec("DROP TABLE grants"); err != nil {
		t.Fatal(err)
	}
	path := "/v1/city/hub/queue?wait=0s"
	token := f.token("hub", "GET", path, nil)
	before := f.log.buf.Len()
	failed := f.request("GET", path, nil, token)
	line := f.log.buf.String()[before:]
	if !strings.Contains(line, "call=verify") || !strings.Contains(line, "error=storage") || strings.Contains(line, token) {
		t.Fatal("missing or unsafe grant storage diagnostic")
	}
	unsigned := f.request("GET", path, nil, "")
	if failed.Code != 401 || failed.Code != unsigned.Code || failed.Body.String() != unsigned.Body.String() {
		t.Fatal("storage failure disclosed to caller")
	}
}

func TestBatchByteBoundAndCursor(t *testing.T) {
	f := newFixture(t)
	large := make([]byte, envelope.MaxMailSize)
	for i := range 12 {
		// The relay only interprets the public label. Opaque bytes count toward
		// its batch bound regardless of the recipient's ability to open them.
		env := envelope.Envelope{Label: envelope.Label{Version: envelope.Version, ID: fmt.Sprint(i), From: "alpha", To: "hub"}, Sealed: large}
		wire, err := env.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		f.call("alpha", "POST", "envelopes", wire, 204)
	}
	f.call("hub", "GET", "queue?after=1000&wait=0s", nil, 400)
	first := f.read(0)
	size := 0
	for _, d := range first {
		size += len(d.Envelope)
	}
	if size > batchBytes || len(first) == 0 || len(first) == 12 {
		t.Fatal("byte bound did not divide batch")
	}
	second := f.read(first[len(first)-1].Number)
	if len(second) == 0 || second[0].Number != first[len(first)-1].Number+1 {
		t.Fatal("byte limit skipped a delivery")
	}
}

func TestUniformAuthentication(t *testing.T) {
	f := newFixture(t)
	for _, route := range []struct{ method, suffix string }{{"PUT", "key"}, {"GET", "keys/beta"}, {"GET", "queue?wait=0s"}, {"POST", "envelopes"}} {
		path := "/v1/city/alpha/" + route.suffix
		now := time.Now().Unix()
		body := []byte("test")
		base := citywriteauth.Grant{Kid: "alpha", City: "alpha", Aud: envelope.GrantAudience, IAT: now, Exp: now + 60, JTI: "test", Req: citywriteauth.ReqDigest(route.method, strings.Split(path, "?")[0], httptest.NewRequest(route.method, path, nil).URL.RawQuery, body)}
		refused := f.request(route.method, path, body, "")
		if refused.Code != 401 {
			t.Fatal("unsigned request passed")
		}
		check := func(token string) {
			t.Helper()
			w := f.request(route.method, path, body, token)
			if w.Code != refused.Code || w.Body.String() != refused.Body.String() {
				t.Fatal("sign-in refusal differs")
			}
		}
		for _, edit := range []func(*citywriteauth.Grant){
			func(g *citywriteauth.Grant) { g.Kid = "beta" }, func(g *citywriteauth.Grant) { g.Kid = "unknown" },
			func(g *citywriteauth.Grant) { g.City = "beta" }, func(g *citywriteauth.Grant) { g.IAT -= 200; g.Exp -= 200 },
			func(g *citywriteauth.Grant) { g.Aud = "gc-city-write" }, func(g *citywriteauth.Grant) { g.Aud = "gc-city-write.v2" },
			func(g *citywriteauth.Grant) { g.Aud = "gc-city-read" }, func(g *citywriteauth.Grant) { g.JTI = strings.Repeat("x", 300) },
		} {
			g := base
			edit(&g)
			check(testGrant(t, g, f.sign["alpha"]))
		}
		check(testGrant(t, base, f.sign["beta"]))
		check(f.token("alpha", route.method, path, []byte("another body")))
		check(f.token("alpha", route.method, "/v1/city/alpha/other", body))
		check(f.token("alpha", route.method, "/v1/city/alpha/"+strings.Split(route.suffix, "?")[0]+"?extra=1", body))
		var count int
		if err := f.server.store.db.QueryRow("SELECT count(*) FROM grants").Scan(&count); err != nil || count != 0 {
			t.Fatalf("rejected grant recorded: %d, %v", count, err)
		}
		token := f.token("alpha", route.method, path, body)
		if w := f.request(route.method, path, body, token); w.Code == 401 {
			t.Fatal("valid grant was rejected")
		}
		check(token)
		if _, err := f.server.store.db.Exec("DELETE FROM grants"); err != nil {
			t.Fatal(err)
		}
	}
}

func testGrant(t *testing.T, g citywriteauth.Grant, k ed25519.PrivateKey) string {
	t.Helper()
	b, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, b))
}

func TestRequestLimitsBeforeUse(t *testing.T) {
	f := newFixture(t)
	path := "/v1/city/alpha/envelopes"
	body := f.letter("alpha", "hub", "one")
	tok := f.token("alpha", "POST", path, body)
	if got := f.request("POST", path, make([]byte, envelope.MaxEnvelopeSize+1), tok).Code; got != 413 {
		t.Fatalf("oversized body: %d", got)
	}
	if w := f.request("POST", path, body, strings.Repeat("a", 9000)); w.Code != 401 {
		t.Fatal("token limit")
	}
	r := httptest.NewRequest("POST", path, bytes.NewReader(body))
	r.Header.Set("X-GC-Relay-Grant", tok)
	r.Header.Set("Extra", strings.Repeat("x", 65536))
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	if w.Code != 431 {
		t.Fatalf("header limit: %d", w.Code)
	}
	if got := f.request("POST", path, body, tok).Code; got != 204 {
		t.Fatal("oversized requests spent grant")
	}
	for _, p := range []string{"/v1/city/alpha/../hub/queue", "/v1/city/alpha/%2e%2e/hub/queue"} {
		if w := f.request("GET", p, nil, f.token("alpha", "GET", p, nil)); w.Code < 400 {
			t.Fatal("dot segment passed")
		}
	}
}

func TestReload(t *testing.T) {
	f := newFixture(t)
	pub := filepath.Join(f.cfg.KeysDir, "beta.pub")
	if err := os.Remove(pub); err != nil {
		t.Fatal(err)
	}
	// A pin missing at one read stays in force; it leaves at the next read
	// that still misses it.
	tick(t, f.server, 1)
	f.call("beta", "GET", "keys/hub", nil, 404)
	tick(t, f.server, 1)
	f.call("beta", "GET", "keys/hub", nil, 401)
	f.addKey("beta")
	tick(t, f.server, 1)
	f.call("beta", "GET", "keys/hub", nil, 404)
	bad := filepath.Join(f.cfg.KeysDir, "broken.pub")
	if err := os.WriteFile(bad, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pub); err != nil {
		t.Fatal(err)
	}
	if lines := f.tickLog(); strings.Count(lines, "\n") != 1 || !strings.Contains(lines, "reload failed") {
		t.Fatal("malformed reload must log one failure")
	}
	f.call("beta", "GET", "keys/hub", nil, 404)
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	// A read that misses a pin of the last good read is not whole.
	oneLine(t, f.tickLog(), notWhole("1 pinned key files missing since the last good read"))
	f.call("beta", "GET", "keys/hub", nil, 404)
	if lines := f.tickLog(); lines != "" {
		t.Fatalf("a whole read logged %q", lines)
	}
	f.call("beta", "GET", "keys/hub", nil, 401)
}

func TestRateBatchAndRetention(t *testing.T) {
	f := newFixture(t)
	f.server.config.PostsPerMinute = 2
	now := time.Now().UTC().Truncate(time.Minute)
	f.server.now = func() time.Time { return now }
	post := func(id string, want int) { f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", id), want) }
	post("first", 204)
	post("second", 204)
	post("third", 429)
	now = now.Add(time.Minute)
	post("third", 204)
	now = now.Add(48 * time.Hour)
	post("later", 204)
	now = now.Add(29 * 24 * time.Hour)
	if err := f.server.store.sweep(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if batch := f.read(0); len(batch) != 1 || batch[0].Number != 4 {
		t.Fatal("retention")
	}
	var count int
	if err := f.server.store.db.QueryRow("SELECT count(*) FROM labels").Scan(&count); err != nil || count != 1 {
		t.Fatalf("label retention: %d %v", count, err)
	}
	f.server.config.PostsPerMinute = 100
	for i := 0; i < batchCount; i++ {
		post(fmt.Sprint(i), 204)
	}
	if len(f.read(0)) != batchCount {
		t.Fatal("batch count")
	}
}

func TestHeldRead(t *testing.T) {
	f := newFixture(t)
	f.server.config.MaxWait = 15 * time.Millisecond
	start := time.Now()
	if got := string(f.call("hub", "GET", "queue?wait=900s", nil, 200)); strings.TrimSpace(got) != "[]" || time.Since(start) < f.server.config.MaxWait {
		t.Fatal("empty read deadline")
	}
	f.server.config.MaxWait = time.Minute
	path := "/v1/city/hub/queue?wait=25s"
	tok := f.token("hub", "GET", path, nil)
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- f.request("GET", path, nil, tok) }()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	probe := time.NewTicker(time.Millisecond)
	defer probe.Stop()
	for {
		f.server.mu.Lock()
		waiting := f.server.waiting["hub"] != nil
		f.server.mu.Unlock()
		if waiting {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("read did not register")
		case <-probe.C:
		}
	}
	f.call("hub", "GET", "queue?wait=0s", nil, 409)
	f.call("alpha", "POST", "envelopes", f.letter("alpha", "hub", "wake"), 204)
	select {
	case got := <-answer:
		if got.Code != 200 || !strings.Contains(got.Body.String(), `"number":1`) {
			t.Fatal("read did not deliver")
		}
	case <-deadline.C:
		t.Fatal("post did not wake reader")
	}
}

type postRoute struct{ from, to string }

func (f *fixture) checkQueue(city string, after, number int64, wire []byte) {
	f.t.Helper()
	body := f.call(city, "GET", fmt.Sprintf("queue?after=%d&wait=0s", after), nil, 200)
	var batch []Delivery
	if err := json.Unmarshal(body, &batch); err != nil || batch == nil {
		f.t.Fatalf("%s: invalid queue: %v", city, err)
	}
	if wire == nil {
		if len(batch) != 0 {
			f.t.Fatalf("%s: got %d envelopes, want an empty queue", city, len(batch))
		}
		return
	}
	if len(batch) != 1 || batch[0].Number != number || !bytes.Equal(batch[0].Envelope, wire) {
		f.t.Fatalf("%s: want exactly the posted envelope at number %d, got %d entries", city, number, len(batch))
	}
}

type postState struct {
	queues, labels, envelopes, statements, rates int
	last, posts                                  int64
}

func (f *fixture) postState(owner postRoute) postState {
	f.t.Helper()
	var s postState
	// A fresh fixture has just one queue and one rate counter after its first post.
	err := f.server.store.db.QueryRow(`SELECT
		(SELECT count(*) FROM queues), (SELECT count(*) FROM labels),
		(SELECT count(*) FROM envelopes), (SELECT count(*) FROM statements),
		(SELECT count(*) FROM rates), queues.last, rates.posts
		FROM queues, rates WHERE queues.city=? AND rates.city=?`, owner.to, owner.from).
		Scan(&s.queues, &s.labels, &s.envelopes, &s.statements, &s.rates, &s.last, &s.posts)
	if err != nil {
		f.t.Fatal(err)
	}
	if s.queues != 1 || s.rates != 1 {
		f.t.Fatalf("want one queue and one rate counter, got %+v", s)
	}
	return s
}

func (f *fixture) checkPostOwner(id string, want postRoute) {
	f.t.Helper()
	var got postRoute
	var count int
	err := f.server.store.db.QueryRow(`SELECT (SELECT count(*) FROM labels), sender, recipient
		FROM labels WHERE id=?`, []byte(id)).Scan(&count, &got.from, &got.to)
	if err != nil || count != 1 || got != want {
		f.t.Fatalf("label %s: got %d labels, owner %v, error %v; want one label owned by %v", id, count, got, err, want)
	}
}

func TestRepeatedPostTable(t *testing.T) {
	toAlpha, toBeta := postRoute{"hub", "alpha"}, postRoute{"hub", "beta"}
	fromAlpha, fromBeta := postRoute{"alpha", "hub"}, postRoute{"beta", "hub"}
	for _, tc := range []struct {
		name          string
		first, second postRoute
		between       string
		status        int
		number        int64
		emptyCity     string
	}{
		{"row01", toAlpha, toAlpha, "", 204, 1, "beta"},
		{"row02", toAlpha, toBeta, "", 409, 1, "beta"},
		{"row03", fromAlpha, fromBeta, "", 409, 1, ""},
		{"row04", toAlpha, fromAlpha, "", 409, 1, "hub"},
		{"row05", toAlpha, toAlpha, "restart", 204, 1, "beta"},
		{"row06", toAlpha, toBeta, "restart", 409, 1, "beta"},
		{"row07", fromAlpha, fromBeta, "restart", 409, 1, ""},
		{"row08", toAlpha, fromAlpha, "restart", 409, 1, "hub"},
		{"row09", toAlpha, toAlpha, "expire", 204, 2, ""},
		{"row10", toAlpha, toBeta, "expire", 204, 1, "alpha"},
		{"row11", fromAlpha, fromBeta, "expire", 204, 2, ""},
		{"row12", toAlpha, fromAlpha, "expire", 204, 1, "alpha"},
		{"row13", toAlpha, toAlpha, "reseal", 204, 1, ""},
		{"row14", toAlpha, toAlpha, "file", 204, 0, "beta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			now := time.Now()
			f.server.now = func() time.Time { return now }
			first := f.letter(tc.first.from, tc.first.to, tc.name)
			f.call(tc.first.from, "POST", "envelopes", first, 204)
			switch tc.between {
			case "restart":
				if err := f.server.Close(); err != nil {
					t.Fatal(err)
				}
				f.open()
			case "expire":
				now = now.Add(31 * 24 * time.Hour)
				if err := f.server.store.sweep(t.Context(), now); err != nil {
					t.Fatal(err)
				}
			case "file":
				f.checkQueue(tc.first.to, 0, 1, first)
				f.checkQueue(tc.first.to, 1, 0, nil)
			}

			second := first
			if tc.first != tc.second || tc.between == "expire" || tc.between == "reseal" {
				second = f.letter(tc.second.from, tc.second.to, tc.name)
				if bytes.Equal(second, first) {
					t.Fatal("expected freshly sealed bytes")
				}
			}
			before := f.postState(tc.first)
			post := func() {
				t.Helper()
				if body := f.call(tc.second.from, "POST", "envelopes", second, tc.status); len(body) != 0 {
					t.Fatalf("status %d with %d unexpected body bytes", tc.status, len(body))
				}
			}
			post()
			owner, wire := tc.first, first
			if tc.between == "expire" {
				owner, wire = tc.second, second
			} else {
				if after := f.postState(owner); after != before {
					t.Fatalf("post changed store: before %+v, after %+v", before, after)
				}
				if tc.status == 409 {
					f.checkPostOwner(tc.name, owner)
					post()
					if after := f.postState(owner); after != before {
						t.Fatalf("retry changed store: before %+v, after %+v", before, after)
					}
				}
			}
			f.checkPostOwner(tc.name, owner)
			if tc.between == "file" {
				wire = nil
			}
			f.checkQueue(owner.to, 0, tc.number, wire)
			if tc.emptyCity != "" {
				f.checkQueue(tc.emptyCity, 0, 0, nil)
			}
		})
	}
}

func TestEveryStoredPostIsReadable(t *testing.T) {
	routes := []postRoute{{"hub", "alpha"}, {"hub", "beta"}, {"alpha", "hub"}, {"beta", "hub"}}
	for _, first := range routes {
		for _, second := range routes {
			t.Run(first.from+"-to-"+first.to+"/"+second.from+"-to-"+second.to, func(t *testing.T) {
				f := newFixture(t)
				wire := f.letter(first.from, first.to, "shared")
				f.call(first.from, "POST", "envelopes", wire, 204)
				if first == second {
					f.call(second.from, "POST", "envelopes", wire, 204)
				} else {
					f.call(second.from, "POST", "envelopes", f.letter(second.from, second.to, "shared"), 409)
				}
				for _, city := range []string{"hub", "alpha", "beta"} {
					if city == first.to {
						f.checkQueue(city, 0, 1, wire)
					} else {
						f.checkQueue(city, 0, 0, nil)
					}
				}
			})
		}
	}
}
