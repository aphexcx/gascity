package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// laterLayout stands for a layout an agent of today does not read.
const laterLayout = "a-later-layout"

// layoutRecord is c's record issued at a time, as its agent would put it.
func (c *cityFixture) layoutRecord(issued time.Time, names ...string) []byte {
	c.t.Helper()
	at := issued.Unix()
	r, err := envelope.SignLayoutRecord(c.id, at, at+3600, 1000, names, c.signer)
	if err != nil {
		c.t.Fatal(err)
	}
	wire, err := r.MarshalBinary()
	if err != nil {
		c.t.Fatal(err)
	}
	return wire
}

// putLayouts puts a record on the relay the way c's agent does.
func (f *relayFixture) putLayouts(c *cityFixture, wire []byte) {
	f.t.Helper()
	rc, err := newRelayClient(c.settings, c.signer, f.transport)
	if err != nil {
		f.t.Fatal(err)
	}
	if code, err := rc.putLayouts(f.t.Context(), wire); err != nil || code != http.StatusNoContent {
		f.t.Fatalf("putting %s's layouts: %d, %v", c.id, code, err)
	}
}

// asker is the sending side of c, asking about its peer alpha through transport.
type asker struct {
	c         *cityFixture
	transport http.RoundTripper
	now       func() time.Time
}

func (a asker) mayUse(layout string, size int) error {
	a.c.t.Helper()
	pins, err := loadPeers(a.c.settings.PeersDir)
	if err != nil {
		a.c.t.Fatal(err)
	}
	if err := ensureStateDir(a.c.settings.StateDir); err != nil {
		a.c.t.Fatal(err)
	}
	d := a.c.deps(a.transport, nil)
	d.Now = a.now
	d = d.withDefaults(a.c.settings)
	rc, err := newRelayClient(a.c.settings, a.c.signer, d.RelayTransport)
	if err != nil {
		a.c.t.Fatal(err)
	}
	return newSender(a.c.settings, d, a.c.signer, rc).mayUse(a.c.t.Context(), "alpha", pins["alpha"], layout, size)
}

// answering stands in for the relay on the peers' layout route and leaves
// every other request to next.
func answering(next http.RoundTripper, status int, body []byte) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/layouts/") {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		}
		return next.RoundTrip(r)
	})
}

// The answer is yes for a layout the peer's live record names, up to the size
// it names, and no otherwise.
func TestMayUseWhatThePeersRecordNames(t *testing.T) {
	hub, alpha, rel := sendPair(t)
	rel.putLayouts(alpha, alpha.layoutRecord(time.Now(), envelope.LayoutMail, laterLayout))
	ask := asker{c: hub, transport: rel.transport}
	for _, tc := range []struct {
		layout string
		size   int
		why    string
	}{
		{laterLayout, 1000, ""},
		{envelope.LayoutMail, 0, ""},
		{laterLayout, 1001, "does not read"},
		{"another-layout", 1, "does not read"},
	} {
		err := ask.mayUse(tc.layout, tc.size)
		if tc.why == "" && err != nil || tc.why != "" && (err == nil || !strings.Contains(err.Error(), tc.why)) {
			t.Errorf("%s at %d bytes: %v, want %q", tc.layout, tc.size, err, tc.why)
		}
	}
	if n := len(rel.recorder.matching("POST", "/envelopes")); n != 0 {
		t.Fatalf("asking posted %d mails", n)
	}
}

// Every doubt is a no. Each case starts from a yes, so the no comes from the
// one thing the case changes.
func TestMayUseSaysNoOnEveryDoubt(t *testing.T) {
	hub, alpha, rel := sendPair(t)
	start := time.Now()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture)
		why    string
	}{
		{"the peer's agent of before put its statement", func(t *testing.T, _ *asker, alpha *cityFixture, rel *relayFixture) {
			publish(t, rel, alpha)
		}, "no layout record"},
		{"the sender's clock is past the record", func(_ *testing.T, ask *asker, _ *cityFixture, _ *relayFixture) {
			ask.now = func() time.Time { return start.Add(time.Hour) }
		}, "run out"},
		{"the relay hands out one that ran out", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			// The next second's record, so that it is not refused as an older one.
			at := start.Add(time.Second)
			ask.now = func() time.Time { return at.Add(time.Hour) }
			ask.transport = answering(rel.transport, 200, alpha.layoutRecord(at, laterLayout))
		}, "run out"},
		{"it was issued far ahead", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 200, alpha.layoutRecord(start.Add(10*time.Minute), laterLayout))
		}, "issued ahead"},
		{"another key signed it", func(t *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			other := newCityFixture(t, alpha.id)
			ask.transport = answering(rel.transport, 200, other.layoutRecord(start.Add(time.Second), laterLayout))
		}, "pinned"},
		{"another city's record", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			as := *alpha
			as.id = "beta"
			ask.transport = answering(rel.transport, 200, as.layoutRecord(start.Add(time.Second), laterLayout))
		}, "pinned"},
		{"it is older than the last seen", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 200, alpha.layoutRecord(start.Add(-time.Second), laterLayout))
		}, "older"},
		{"it differs from the last seen of the same second", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 200, alpha.layoutRecord(start, laterLayout, "more"))
		}, "older"},
		{"it has one byte more", func(_ *testing.T, ask *asker, alpha *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 200, append(alpha.layoutRecord(start, laterLayout), 0))
		}, "malformed"},
		{"the answer is long", func(_ *testing.T, ask *asker, _ *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 200, make([]byte, envelope.MaxLayoutRecordSize+1))
		}, "fetching"},
		{"the relay has no such route", func(_ *testing.T, ask *asker, _ *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 404, nil)
		}, "no layout record"},
		{"the relay fails", func(_ *testing.T, ask *asker, _ *cityFixture, rel *relayFixture) {
			ask.transport = answering(rel.transport, 500, nil)
		}, "HTTP 500"},
		{"the relay is away", func(_ *testing.T, ask *asker, _ *cityFixture, _ *relayFixture) {
			ask.transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, refused() })
		}, "unreachable"},
		{"the last seen cannot be read", func(t *testing.T, ask *asker, _ *cityFixture, _ *relayFixture) {
			path := filepath.Join(ask.c.settings.StateDir, peersDir, "alpha"+layoutsSuffix)
			if err := os.WriteFile(path, []byte("not base64!"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "layout record for alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A state folder of its own, so no case sets another's floor.
			sender := *hub
			sender.settings.StateDir = t.TempDir()
			rel.putLayouts(alpha, alpha.layoutRecord(start, laterLayout))
			ask := &asker{c: &sender, transport: rel.transport}
			if err := ask.mayUse(laterLayout, 1); err != nil {
				t.Fatalf("before the change: %v", err)
			}
			tc.change(t, ask, alpha, rel)
			if err := ask.mayUse(laterLayout, 1); err == nil || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("the answer was %v, want a no that says %q", err, tc.why)
			}
		})
	}
}

// A new pin starts the count anew: the last record seen under the old key
// sets no floor for the new one's.
func TestMayUseAfterThePeersKeyChanged(t *testing.T) {
	hub, alpha, rel := sendPair(t)
	now := time.Now()
	rel.putLayouts(alpha, alpha.layoutRecord(now, laterLayout))
	if err := (asker{c: hub, transport: rel.transport}).mayUse(laterLayout, 1); err != nil {
		t.Fatal(err)
	}
	renewed := newCityFixture(t, "alpha")
	hub.pin(renewed)
	ask := asker{c: hub, transport: answering(rel.transport, 200, renewed.layoutRecord(now.Add(-time.Minute), laterLayout))}
	if err := ask.mayUse(laterLayout, 1); err != nil {
		t.Fatalf("the new key's record: %v", err)
	}
}

// layoutRelay is a scripted relay with the layout route. Each put is noted
// with its time and answered by answer.
type layoutRelay struct {
	*scriptedRelay
	mu     sync.Mutex
	puts   []layoutPut
	order  []string // the city's puts and reads, in the order they came
	answer func(r *http.Request) (status int, err error)
	read   func() (status int) // when set, a status other than 0 fails a read
}

type layoutPut struct {
	at  time.Time
	rec envelope.LayoutRecord
}

func newLayoutRelay() *layoutRelay {
	return &layoutRelay{scriptedRelay: newScriptedRelay(), answer: func(*http.Request) (int, error) { return http.StatusNoContent, nil }}
}

func (l *layoutRelay) transport() http.RoundTripper {
	next := l.scriptedRelay.transport()
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/city/"), "/")
		l.mu.Lock()
		if len(l.order) == 0 || l.order[len(l.order)-1] != route {
			l.order = append(l.order, route)
		}
		answer, read := l.answer, l.read
		l.mu.Unlock()
		reply := func(status int) *http.Response {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}
		}
		switch {
		case route == "queue" && read != nil:
			if status := read(); status != 0 {
				return reply(status), nil
			}
		case r.Method == "PUT" && route == "layouts":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			rec, err := envelope.ParseLayoutRecord(body)
			if err != nil {
				return nil, err
			}
			l.mu.Lock()
			l.puts = append(l.puts, layoutPut{at: time.Now(), rec: rec})
			l.mu.Unlock()
			status, err := answer(r)
			if err != nil {
				return nil, err
			}
			return reply(status), nil
		}
		return next.RoundTrip(r)
	})
}

func (l *layoutRelay) set(answer func(*http.Request) (int, error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answer = answer
}

func (l *layoutRelay) seen() ([]layoutPut, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.puts), slices.Clone(l.order)
}

func (l *layoutRelay) lastPut() time.Time {
	puts, _ := l.seen()
	if len(puts) == 0 {
		return time.Time{}
	}
	return puts[len(puts)-1].at
}

func putAnswers(status int) func(*http.Request) (int, error) {
	return func(*http.Request) (int, error) { return status, nil }
}

// longReads has the relay hold each read for most of a minute, so an hour on
// the fake clock takes few of them.
func longReads(c *cityFixture) {
	c.settings.Wait, c.settings.RequestLimit = 55*time.Second, time.Minute
}

// The agent puts its statement, then its record, and the record again every 15
// minutes: a peer that asks always finds one with 45 minutes left.
func TestAgentKeepsItsLayoutRecordLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, alpha := pair(t)
		longReads(alpha)
		rel := newLayoutRelay()
		run := start(t, alpha.settings, alpha.deps(rel.transport(), newCityAPI(t, "alpha").transport()))
		began := time.Now()
		<-time.After(time.Hour + time.Second)
		run.stop(t)
		puts, order := rel.seen()
		if len(puts) != 5 || order[0] != "key" {
			t.Fatalf("%d puts in an hour, the first calls %q", len(puts), order[:min(3, len(order))])
		}
		for i, p := range puts {
			if err := p.rec.Verify("alpha", alpha.public()); err != nil {
				t.Fatal(err)
			}
			if want := time.Duration(i) * 15 * time.Minute; p.at.Sub(began) != want || p.rec.Issued != p.at.Unix() || p.rec.Expires-p.rec.Issued != 3600 {
				t.Fatalf("put %d came after %v with %+v, want %v", i, p.at.Sub(began), p.rec, want)
			}
			if !reflect.DeepEqual(p.rec.Layouts, []string{envelope.LayoutMail}) || p.rec.MaxEnvelope != envelope.MaxLayoutMailSize {
				t.Fatalf("the record names %q up to %d bytes", p.rec.Layouts, p.rec.MaxEnvelope)
			}
		}
		if lines := alpha.log.lines("layouts-"); len(lines) != 1 || !strings.HasPrefix(lines[0], "layouts-published names=mail-v1 ") {
			t.Fatalf("log lines %q", lines)
		}
	})
}

// A record the relay does not take never ends the agent, never holds up its
// mail, and is said once, however often it is tried.
func TestLayoutPutsThatFailLeaveTheMailAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(*http.Request) (int, error)
		again  time.Duration
		line   string
	}{
		{"a relay without the route", putAnswers(http.StatusNotFound), 15 * time.Minute, "layouts-unpublished reason=no-route"},
		{"a refusal", putAnswers(http.StatusBadRequest), 15 * time.Minute, "layouts-unpublished status=400"},
		{"a relay that fails", putAnswers(http.StatusInternalServerError), time.Minute, "layouts-unpublished status=500"},
		{"no answer", func(*http.Request) (int, error) { return 0, errors.New("reset") }, time.Minute, "layouts-unpublished reason=transport"},
		{"a put that hangs", func(r *http.Request) (int, error) {
			<-r.Context().Done()
			return 0, r.Context().Err()
		}, 2 * time.Minute, "layouts-unpublished reason=timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, alpha := pair(t)
				longReads(alpha)
				rel, city := newLayoutRelay(), newCityAPI(t, "alpha", "reader")
				rel.set(tc.answer)
				rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
				began := time.Now()
				run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
				city.recorder.await(t, "the mail", func() bool { return len(city.inbox("reader")) == 1 })
				if waited := time.Since(began); waited > 0 {
					t.Fatalf("the mail waited %v for the record", waited)
				}
				<-time.After(2*tc.again - time.Second)
				if puts, _ := rel.seen(); len(puts) != 2 || puts[1].at.Sub(began) != tc.again {
					t.Fatalf("%d puts, the last after %v; want a second after %v", len(puts), rel.lastPut().Sub(began), tc.again)
				}
				rel.set(putAnswers(http.StatusNoContent))
				<-time.After(tc.again)
				run.stop(t)
				if lines := alpha.log.lines("layouts-"); len(lines) != 2 || !strings.HasPrefix(lines[0], tc.line) || !strings.HasPrefix(lines[1], "layouts-published ") {
					t.Fatalf("log lines %q, want one %q and then the put that worked", lines, tc.line)
				}
				if n := len(alpha.log.lines("stop ")); n != 1 {
					t.Fatal("the agent did not run to its stop")
				}
			})
		})
	}
}

// Every put of the key statement ends the record at the relay, so the agent
// puts the record again after each republish and not before it.
func TestLayoutRecordFollowsEveryRepublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, alpha := pair(t)
		rel := newLayoutRelay()
		var mu sync.Mutex
		failing := false
		rel.read = func() int {
			mu.Lock()
			defer mu.Unlock()
			if failing {
				failing = false
				return http.StatusInternalServerError
			}
			return 0
		}
		run := start(t, alpha.settings, alpha.deps(rel.transport(), newCityAPI(t, "alpha").transport()))
		<-time.After(time.Minute)
		for range 2 {
			before, _ := rel.seen()
			mu.Lock()
			failing = true
			mu.Unlock()
			<-time.After(time.Minute)
			after, order := rel.seen()
			if len(after) != len(before)+1 {
				t.Fatalf("%d puts of the record for one republish", len(after)-len(before))
			}
			last := func(route string) int {
				at := -1
				for i, r := range order {
					if r == route {
						at = i
					}
				}
				return at
			}
			if last("layouts") < last("key") {
				t.Fatalf("the last put is the statement's: %q", order)
			}
		}
		run.stop(t)
	})
}

// The health answer shows, for each pinned peer, whether it has a live record
// and what it reads, or why not.
func TestHealthShowsPeersWithALiveRecord(t *testing.T) {
	hub, alpha := pair(t)
	beta := newCityFixture(t, "beta")
	hub.pin(beta)
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public(), "beta": beta.public()})
	run := start(t, alpha.settings, alpha.deps(rel.transport, newCityAPI(t, "alpha").transport()))
	alpha.log.await(t, "layouts-published ")
	hub.settings.Socket = shortSocket(t)
	hubRun := start(t, hub.settings, hub.deps(rel.transport, newCityAPI(t, "hub").transport()))
	rel.recorder.await(t, "the hub to look at both", func() bool {
		return len(rel.recorder.matching("GET", "/layouts/beta")) > 0 && len(health(t, hub.settings.Socket).PeerLayouts) > 0
	})
	peers := health(t, hub.settings.Socket).PeerLayouts
	hubRun.stop(t)
	run.stop(t)
	if len(peers) != 2 {
		t.Fatalf("health shows %+v, want both pinned peers", peers)
	}
	a, b := peers[0], peers[1]
	if a.Peer != "alpha" || !a.Live || a.Reason != "" || time.Until(a.Expires) < 55*time.Minute ||
		a.MaxEnvelope != envelope.MaxLayoutMailSize || !slices.Equal(a.Layouts, []string{envelope.LayoutMail}) {
		t.Errorf("alpha shows as %+v", a)
	}
	if b.Peer != "beta" || b.Live || !strings.Contains(b.Reason, "no layout record") || !b.Expires.IsZero() {
		t.Errorf("beta shows as %+v", b)
	}
}

// A record that runs out between two looks no longer shows as live.
func TestHealthDropsARecordThatRanOut(t *testing.T) {
	b := newBoard("hub", 0)
	past, ahead := time.Now().Add(-time.Second), time.Now().Add(time.Hour)
	b.update(func(s *Status) {
		s.PeerLayouts = []PeerLayouts{{Peer: "alpha", Live: true, Expires: past}, {Peer: "beta", Live: true, Expires: ahead}}
	})
	for range 2 {
		got := b.snapshot().PeerLayouts
		if got[0].Live || got[0].Reason == "" || !got[1].Live || got[1].Reason != "" {
			t.Fatalf("health shows %+v", got)
		}
	}
}

// A city rolled back to an agent that knows no records: the first thing that
// agent does is put its statement, and from then on its peers say no.
func TestRollbackOfThePeerEndsItsRecord(t *testing.T) {
	hub, alpha := pair(t)
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	run := start(t, alpha.settings, alpha.deps(rel.transport, newCityAPI(t, "alpha").transport()))
	alpha.log.await(t, "layouts-published ")
	ask := asker{c: hub, transport: rel.transport}
	if err := ask.mayUse(envelope.LayoutMail, envelope.MaxLayoutMailSize); err != nil {
		t.Fatal(err)
	}
	run.stop(t)
	if err := ask.mayUse(envelope.LayoutMail, 1); err != nil {
		t.Fatalf("a stop alone ended the record: %v", err)
	}
	publish(t, rel, alpha)
	if err := ask.mayUse(envelope.LayoutMail, 1); err == nil {
		t.Fatal("the record outlived the older agent's start")
	}
	if _, err := Send(context.Background(), hub.settings, hub.deps(rel.transport, nil), outgoing()); err != nil {
		t.Fatalf("a mail in today's layout after the rollback: %v", err)
	}
}
