package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// How a connection goes dead without closing.
const (
	// deadSilent loses everything in both directions, as a route that is gone.
	deadSilent = "nothing comes back"
	// deadDeaf still answers HTTP/2 pings but no request, as a proxy whose
	// way to the relay is gone.
	deadDeaf = "pings are answered, requests are not"
)

// wireRelay serves a handler over real HTTP/2 connections in memory, each of
// which can go dead while new ones work.
type wireRelay struct {
	handler http.Handler
	cert    tls.Certificate
	roots   *x509.CertPool
	server  *http.Server
	accept  chan net.Conn
	closed  chan struct{}

	mu    sync.Mutex
	conns []*wireConn
}

// wireConn is the relay's end of one connection.
type wireConn struct {
	net.Conn
	silent, deaf atomic.Bool
	ended        atomic.Bool
	rate         atomic.Int64 // bytes a second to the client; zero is no limit
}

func (c *wireConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if err != nil || !c.silent.Load() {
			return n, err
		}
	}
}

func (c *wireConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	if rate := c.rate.Load(); rate > 0 {
		<-time.After(time.Duration(int64(len(p)) * int64(time.Second) / rate))
	}
	return c.Conn.Write(p)
}

// Close is the relay's answer to a client that closed its end.
func (c *wireConn) Close() error {
	c.ended.Store(true)
	return c.Conn.Close()
}

func (c *wireConn) die(how string) {
	c.silent.Store(how == deadSilent)
	c.deaf.Store(how == deadDeaf)
}

type wireConnKey struct{}

// newWireRelay must be called inside the test's bubble, and so must close.
func newWireRelay(t *testing.T, h http.Handler) *wireRelay {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{strings.TrimPrefix(relayBase, "https://")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(1000 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	w := &wireRelay{
		handler: h, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots: x509.NewCertPool(),
		accept: make(chan net.Conn), closed: make(chan struct{}),
	}
	w.roots.AddCert(leaf)
	w.server = &http.Server{
		Handler: http.HandlerFunc(w.serve),
		// A ticket would be written while the client still writes its first
		// bytes, and an in-memory connection holds none of either.
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{w.cert}, SessionTicketsDisabled: true},
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, wireConnKey{}, c.(*tls.Conn).NetConn())
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = w.server.ServeTLS(w, "", "") }()
	return w
}

func (w *wireRelay) serve(rw http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor != 2 {
		http.Error(rw, "want HTTP/2", http.StatusHTTPVersionNotSupported)
		return
	}
	conn := r.Context().Value(wireConnKey{}).(*wireConn)
	if conn.deaf.Load() {
		<-r.Context().Done()
		return
	}
	w.handler.ServeHTTP(rw, r)
}

// Accept, Close and Addr make the relay its own listener.
func (w *wireRelay) Accept() (net.Conn, error) {
	select {
	case c := <-w.accept:
		return c, nil
	case <-w.closed:
		return nil, net.ErrClosed
	}
}

func (w *wireRelay) Close() error { return nil }

func (w *wireRelay) Addr() net.Addr { return &net.TCPAddr{} }

func (w *wireRelay) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	conn := &wireConn{Conn: server}
	select {
	case w.accept <- conn:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.conns = append(w.conns, conn)
	return client, nil
}

// transport is the package's own transport to the relay, led to this one.
func (w *wireRelay) transport() *http.Transport {
	t := newRelayTransport()
	t.Proxy, t.DialContext, t.TLSClientConfig = nil, w.dial, &tls.Config{RootCAs: w.roots}
	return t
}

// die makes every connection opened so far go dead.
func (w *wireRelay) die(how string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.conns {
		c.die(how)
	}
}

// slow limits every connection opened so far to rate bytes a second.
func (w *wireRelay) slow(rate int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.conns {
		c.rate.Store(rate)
	}
}

func (w *wireRelay) dials() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.conns)
}

// stop ends the server and every connection, so that the bubble can end.
func (w *wireRelay) stop() {
	close(w.closed)
	_ = w.server.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.conns {
		_ = c.Close()
	}
}

// wireDeps are the city's ways out with the real clock of the bubble and a
// real connection to the relay.
func (c *cityFixture) wireDeps(w *wireRelay, api http.RoundTripper) Deps {
	d := c.deps(nil, api)
	d.Sleep, d.newRelayTransport = nil, w.transport
	return d
}

func eachDeath(t *testing.T, test func(t *testing.T, how string)) {
	t.Helper()
	for _, how := range []string{deadSilent, deadDeaf} {
		t.Run(how, func(t *testing.T) { synctest.Test(t, func(t *testing.T) { test(t, how) }) })
	}
}

// assertNewConnection checks that the log says in words that the connection
// was given up and a new one opened, once each, and names no address.
func assertNewConnection(t *testing.T, c *cityFixture) {
	t.Helper()
	for _, prefix := range []string{"relay-connection given-up ", "relay-connection opened"} {
		if n := len(c.log.lines(prefix)); n != 1 {
			t.Errorf("%d log lines begin with %q, want one:\n%s", n, prefix, c.log.String())
		}
	}
	if text := c.log.String(); strings.Contains(text, "relay.test") {
		t.Errorf("the log names the relay's address:\n%s", text)
	}
}

// A connection that goes dead without closing costs one ask, not the quarter
// of an hour the operating system takes to give it up.
func TestMailArrivesAfterTheConnectionWentDead(t *testing.T) {
	eachDeath(t, func(t *testing.T, how string) {
		hub, alpha := pair(t)
		alpha.settings.Wait, alpha.settings.RequestLimit = defaultWait, defaultRequestLimit
		city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
		// Like the real relay, it refuses a read while it holds an earlier one,
		// and it cannot see that the earlier one's connection is dead.
		var held atomic.Bool
		wire := newWireRelay(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/queue") {
				if !held.CompareAndSwap(false, true) {
					w.WriteHeader(http.StatusConflict)
					return
				}
				defer held.Store(false)
			}
			rel.ServeHTTP(w, r)
		}))
		defer wire.stop()
		run := start(t, alpha.settings, alpha.wireDeps(wire, city.transport()))
		alpha.log.await(t, "ask ")

		wire.die(how)
		died := time.Now()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
		alpha.log.await(t, "filed ")
		waited := time.Since(died)
		t.Logf("filed %s after the connection went dead", waited)
		limit := defaultRequestLimit + 5*time.Second
		if how == deadSilent {
			limit = pingAfter + pingLimit + 5*time.Second
		}
		if waited > limit {
			t.Errorf("want it within %s", limit)
		}
		run.stop(t)
		assertNewConnection(t, alpha)
	})
}

// The key statement at start goes through on a new connection as well.
func TestPublishLeavesADeadConnection(t *testing.T) {
	eachDeath(t, func(t *testing.T, how string) {
		_, alpha := pair(t)
		alpha.settings.Wait, alpha.settings.RequestLimit = defaultWait, defaultRequestLimit
		city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
		var first atomic.Bool
		var wire *wireRelay
		wire = newWireRelay(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if first.CompareAndSwap(false, true) {
				wire.die(how)
				<-r.Context().Done()
				return
			}
			rel.ServeHTTP(w, r)
		}))
		defer wire.stop()
		began := time.Now()
		run := start(t, alpha.settings, alpha.wireDeps(wire, city.transport()))
		alpha.log.await(t, "published ")
		if waited := time.Since(began); waited > defaultRequestLimit+time.Minute {
			t.Errorf("published after %s, want at most a minute after the first time-out", waited)
		}
		run.stop(t)
		assertNewConnection(t, alpha)
	})
}

// One mail sent by the send verb: the connection goes dead after the peer's
// key came, and the post goes through on a new one, once.
func TestSendLeavesADeadConnection(t *testing.T) {
	eachDeath(t, func(t *testing.T, how string) {
		hub, alpha := pair(t)
		hub.settings.RequestLimit = defaultRequestLimit
		statement, err := loadKeyRing(alpha.settings.EncryptionKeysDir, "alpha", alpha.signer.Public().(ed25519.PublicKey))
		if err != nil {
			t.Fatal(err)
		}
		var posts atomic.Int32
		var wire *wireRelay
		wire = newWireRelay(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/keys/alpha"):
				_, _ = w.Write(statement.newestWire)
			case r.Method == http.MethodPost && posts.Add(1) == 1:
				wire.die(how)
				<-r.Context().Done()
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer wire.stop()
		began := time.Now()
		if _, err := Send(t.Context(), hub.settings, hub.wireDeps(wire, nil), Outgoing{To: "alpha/reader", From: "mayor", Subject: "s", Body: "b"}); err != nil {
			t.Fatalf("the mail was not sent: %v", err)
		}
		if waited := time.Since(began); waited > defaultRequestLimit+time.Minute {
			t.Errorf("sent after %s, want at most a minute after the first time-out", waited)
		}
		assertNewConnection(t, hub)
	})
}

// wireClient is a client on a real connection to the relay that answers every
// post, and to which h, when given, may answer first.
func wireClient(t *testing.T, h func(w http.ResponseWriter, r *http.Request) bool) (*relayClient, *wireRelay, *cityFixture) {
	t.Helper()
	hub := newCityFixture(t, "hub")
	hub.settings.RequestLimit = defaultRequestLimit
	wire := newWireRelay(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h == nil || !h(w, r) {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	d := hub.wireDeps(wire, nil).withDefaults(hub.settings)
	rc, err := newRelayClient(hub.settings, hub.signer, d.RelayTransport)
	if err != nil {
		t.Fatal(err)
	}
	return rc, wire, hub
}

func postWithin(t *testing.T, rc *relayClient, limit time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	_, err := rc.post(ctx, []byte("wire"))
	return err
}

// A caller may give up before the client's own limit, as the door does after
// 25 seconds. That is a time-out too.
func TestAShorterLimitOfTheCallerLeavesTheConnection(t *testing.T) {
	eachDeath(t, func(t *testing.T, how string) {
		rc, wire, _ := wireClient(t, nil)
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.die(how)
		if err := postWithin(t, rc, doorSendLimit); err == nil {
			t.Fatal("a post on a dead connection was answered")
		}
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatalf("the next post went to the dead connection: %v", err)
		}
	})
}

// A mail through the door outlives a connection on which nothing comes back:
// the ping ends it early enough for a second attempt inside the door's limit,
// at the peer's key, which comes first, and at the post.
func TestADoorSendOutlivesASilentConnection(t *testing.T) {
	for _, at := range []string{http.MethodGet, http.MethodPost} {
		t.Run(at, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, alpha := pair(t)
				hub.settings.RequestLimit = defaultRequestLimit
				ring, err := loadKeyRing(alpha.settings.EncryptionKeysDir, "alpha", alpha.public())
				if err != nil {
					t.Fatal(err)
				}
				var died atomic.Bool
				var wire *wireRelay
				wire = newWireRelay(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == at && died.CompareAndSwap(false, true) {
						wire.die(deadSilent)
						<-r.Context().Done()
						return
					}
					if r.Method == http.MethodGet {
						_, _ = w.Write(ring.newestWire)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				defer wire.stop()
				ctx, cancel := context.WithTimeout(t.Context(), doorSendLimit)
				defer cancel()
				if _, err := Send(ctx, hub.settings, hub.wireDeps(wire, nil), Outgoing{To: "alpha/reader", From: "mayor", Subject: "s", Body: "b"}); err != nil {
					t.Fatalf("the mail was not sent within the door's limit: %v", err)
				}
				assertNewConnection(t, hub)
			})
		})
	}
}

// A connection that is slow is not dead: a large answer that takes longer than
// the ping and its limit together arrives whole.
func TestASlowLargeAnswerIsNotCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		large := bytes.Repeat([]byte("x"), 700<<10)
		rc, wire, hub := wireClient(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				return false
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(large)))
			_, _ = w.Write(large)
			return true
		})
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.slow(35 << 10) // bytes a second: twenty seconds for this answer
		_, data, err := rc.call(t.Context(), http.MethodGet, "queue", nil, maxBatchBytes)
		if err != nil || len(data) != len(large) {
			t.Fatalf("%d of %d bytes came, error %v", len(data), len(large), err)
		}
		if lines := hub.log.lines("relay-connection "); wire.dials() != 1 || len(lines) != 0 {
			t.Errorf("%d connections and the log lines %q, want the one connection kept in silence", wire.dials(), lines)
		}
	})
}

// Two requests that run out of time on one connection give it up once and
// share the next. The dead one does not stay open.
func TestRequestsGiveUpOneConnectionTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rc, wire, hub := wireClient(t, nil)
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.die(deadDeaf)
		var both sync.WaitGroup
		for _, limit := range []time.Duration{doorSendLimit, defaultRequestLimit} {
			both.Go(func() {
				if err := postWithin(t, rc, limit); err == nil {
					t.Error("a post on a dead connection was answered")
				}
			})
		}
		both.Wait()
		for range 2 {
			if err := postWithin(t, rc, doorSendLimit); err != nil {
				t.Error(err)
			}
		}
		if n := wire.dials(); n != 2 {
			t.Errorf("%d connections, want the dead one and one new one", n)
		}
		<-time.After(newRelayTransport().IdleConnTimeout + time.Second)
		synctest.Wait()
		if !wire.conns[0].ended.Load() {
			t.Error("the dead connection is still open")
		}
		assertNewConnection(t, hub)
	})
}

// One lost ping fails every request on its connection; the log speaks of it
// once.
func TestOneLostPingIsSpokenOfOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rc, wire, hub := wireClient(t, nil)
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.die(deadSilent)
		var both sync.WaitGroup
		for range 2 {
			both.Go(func() {
				if err := postWithin(t, rc, doorSendLimit); err == nil {
					t.Error("a post on a dead connection was answered")
				}
			})
		}
		both.Wait()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		assertNewConnection(t, hub)
	})
}

// A ping lost on a connection that was given up before is not laid to the one
// that took its place.
func TestAPingLostOnAnOldConnectionIsNotSpokenOf(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rc, wire, hub := wireClient(t, func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet {
				panic(http.ErrAbortHandler) // ends the stream, not the connection
			}
			return false
		})
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.die(deadDeaf)
		var under sync.WaitGroup
		under.Go(func() { _ = postWithin(t, rc, defaultRequestLimit) })
		if err := postWithin(t, rc, time.Second); err == nil {
			t.Fatal("a post on a dead connection was answered")
		}
		wire.die(deadSilent)
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		under.Wait()
		if _, _, err := rc.peerKey(t.Context(), "alpha"); err == nil {
			t.Fatal("a broken-off answer was taken for a whole one")
		}
		assertNewConnection(t, hub)
	})
}

// An answer that begins and then stalls is a time-out as well.
func TestAStalledAnswerLeavesTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stalled atomic.Bool
		rc, wire, hub := wireClient(t, func(w http.ResponseWriter, r *http.Request) bool {
			if !stalled.CompareAndSwap(false, true) {
				return false
			}
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return true
		})
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err == nil {
			t.Fatal("a stalled answer was taken for a whole one")
		}
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		if n := wire.dials(); n != 2 {
			t.Errorf("%d connections, want a new one after the stalled answer", n)
		}
		assertNewConnection(t, hub)
	})
}

// Neither a request its caller called off nor a relay that cannot be reached
// says anything about a connection.
func TestOnlyATimeOutGivesUpAConnection(t *testing.T) {
	t.Run("called off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rc, wire, hub := wireClient(t, func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet {
					<-r.Context().Done()
				}
				return r.Method == http.MethodGet
			})
			defer wire.stop()
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(time.Second, cancel)
			if _, _, err := rc.peerKey(ctx, "alpha"); err == nil {
				t.Fatal("a request that was called off was answered")
			}
			if err := postWithin(t, rc, doorSendLimit); err != nil {
				t.Fatal(err)
			}
			if n, lines := wire.dials(), hub.log.lines("relay-connection "); n != 1 || len(lines) != 0 {
				t.Errorf("%d connections and the log lines %q, want the one connection kept in silence", n, lines)
			}
		})
	})
	t.Run("unreachable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			hub := newCityFixture(t, "hub")
			ended := make(chan struct{})
			defer close(ended)
			d := hub.deps(nil, nil)
			d.newRelayTransport = func() *http.Transport {
				tr := newRelayTransport()
				tr.Proxy, tr.DialContext = nil, func(context.Context, string, string) (net.Conn, error) {
					<-ended
					return nil, refused()
				}
				return tr
			}
			rc, err := newRelayClient(hub.settings, hub.signer, d.withDefaults(hub.settings).RelayTransport)
			if err != nil {
				t.Fatal(err)
			}
			if err := postWithin(t, rc, time.Second); err == nil {
				t.Fatal("a relay that cannot be reached answered")
			}
			if lines := hub.log.lines("relay-connection "); len(lines) != 0 {
				t.Errorf("a connection that never was is spoken of: %q", lines)
			}
		})
	})
}

// A connection that goes dead while no request waits for it is replaced in
// silence, and a later failure of another kind is not laid to its lost ping.
func TestAPingLostWithNobodyWaitingIsNotSpokenOf(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rc, wire, hub := wireClient(t, func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet {
				panic(http.ErrAbortHandler) // ends the stream, not the connection
			}
			return false
		})
		defer wire.stop()
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		wire.die(deadSilent)
		<-time.After(2 * (pingAfter + pingLimit))
		if err := postWithin(t, rc, doorSendLimit); err != nil {
			t.Fatal(err)
		}
		if n := wire.dials(); n != 2 {
			t.Fatalf("%d connections, want the dead one and a new one", n)
		}
		if _, _, err := rc.peerKey(t.Context(), "alpha"); err == nil {
			t.Fatal("a broken-off answer was taken for a whole one")
		}
		if lines := hub.log.lines("relay-connection "); len(lines) != 0 {
			t.Errorf("the log speaks of a connection nobody waited for: %q", lines)
		}
	})
}

// A connection that a retired transport still opens does not stand for the one
// that takes the place of the dead one.
func TestALateConnectionOfARetiredTransportIsNotSpokenOf(t *testing.T) {
	lines := &syncBuffer{}
	l := newRelayLink(newRelayTransport, eventLog{l: log.New(lines, "", 0), now: time.Now})
	old := l.current
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	l.failed(expired, old)
	l.opened(old)
	if got := lines.lines("relay-connection opened"); len(got) != 0 {
		t.Errorf("a connection nobody will use is spoken of: %q", got)
	}
	l.opened(l.current)
	if got := lines.lines("relay-connection opened"); len(got) != 1 {
		t.Errorf("%q, want the new connection named once", got)
	}
}

// The health check must not end a healthy ask, which is 25 seconds of silence
// by design.
func TestHealthyAsksShareOneConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, alpha := pair(t)
		alpha.settings.Wait, alpha.settings.RequestLimit = defaultWait, defaultRequestLimit
		city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
		wire := newWireRelay(t, rel)
		defer wire.stop()
		began := time.Now()
		run := start(t, alpha.settings, alpha.wireDeps(wire, city.transport()))
		<-time.After(10*defaultWait + 10*time.Second)
		run.stop(t)
		asks := alpha.log.lines("ask ")
		if full := slices.DeleteFunc(slices.Clone(asks), func(l string) bool { return !strings.Contains(l, "outcome=empty") }); len(full) < 10 {
			t.Errorf("%d whole asks in %s, want ten:\n%s", len(full), time.Since(began), strings.Join(asks, "\n"))
		}
		if strings.Contains(strings.Join(asks, "\n"), "outcome=cut") {
			t.Errorf("a healthy ask was cut:\n%s", strings.Join(asks, "\n"))
		}
		if n := wire.dials(); n != 1 {
			t.Errorf("%d connections for ten healthy asks, want one", n)
		}
		if lines := alpha.log.lines("relay-connection "); len(lines) != 0 {
			t.Errorf("a healthy connection is spoken of: %q", lines)
		}
	})
}
