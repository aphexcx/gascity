package agent

import (
	"crypto/ed25519"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A relay that answers every read at once is asked at most once a second.
func TestInstantAnswersAreAskedAtMostOncePerSecond(t *testing.T) {
	_, alpha := pair(t)
	clock := newTestClock()
	var mu sync.Mutex
	var asks []time.Time
	answered := newRecorder()
	relayTransport := answered.wrap(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusNoContent, Request: r, Body: http.NoBody, Header: http.Header{}}
		if r.Method == http.MethodGet {
			mu.Lock()
			asks = append(asks, clock.Now())
			mu.Unlock()
			resp.StatusCode, resp.Body = http.StatusOK, io.NopCloser(strings.NewReader("[]"))
			resp.Header.Set("X-GC-Relay-Generation", "one")
		}
		return resp, nil
	}))
	run := start(t, alpha.settings, clock.use(alpha.deps(relayTransport, nil)))
	answered.await(t, "five asks", func() bool { return len(answered.reads()) >= 5 })
	run.stop(t)
	if asks := alpha.log.lines("ask "); len(asks) < 4 || !strings.Contains(asks[0], "outcome=empty") || !strings.Contains(asks[3], "outcome=empty") {
		t.Fatalf("expected successful empty reads, got %d asks", len(asks))
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(asks); i++ {
		if gap := asks[i].Sub(asks[i-1]); gap < time.Second {
			t.Fatalf("ask %d came %s after the one before it", i+1, gap)
		}
	}
}

func TestGenerationlessRelay(t *testing.T) {
	hub, alpha := pair(t)
	city := newCityAPI(t, "alpha", "reader")
	rel := newScriptedRelay()
	rel.add(1, seal(t, hub, alpha, "one", time.Now(), mailTo("reader")))
	transport := rel.recorder.wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := handlerTransport{rel}.RoundTrip(req)
		if err == nil {
			resp.Header.Del("X-GC-Relay-Generation")
		}
		return resp, err
	}))
	alpha.settings.Wait = time.Millisecond
	run := start(t, alpha.settings, alpha.deps(transport, city.transport()))
	rel.recorder.await(t, "empty reads after acknowledgement", func() bool { return len(rel.recorder.reads()) >= 4 })
	run.stop(t)
	if len(city.posts()) != 1 || len(city.inbox("reader")) != 1 || len(rel.queue) != 0 || !strings.Contains(alpha.log.String(), "outcome=empty") {
		t.Fatalf("expected one filing and an empty queue, reads=%v", rel.recorder.reads())
	}
}

func TestRollbackKeepsUnreadMail(t *testing.T) {
	hub, alpha := pair(t)
	alpha.settings.Socket = shortSocket(t)
	city := newCityAPI(t, "alpha", "reader")
	first, restored := newScriptedRelay(), newScriptedRelay()
	first.add(1, seal(t, hub, alpha, "one", time.Now(), mailTo("reader")))
	first.add(2, seal(t, hub, alpha, "two", time.Now(), mailTo("reader")))
	for i, id := range []string{"a", "b", "c"} {
		restored.add(int64(i+1), seal(t, hub, alpha, id, time.Now(), mailTo("reader")))
	}
	var reads atomic.Int32
	record := newRecorder()
	transport := record.wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || reads.Add(1) == 1 {
			return handlerTransport{first}.RoundTrip(req)
		}
		// The old relay rejects the generation query before touching its queue.
		if req.URL.Query().Has("generation") {
			return problem(req, 400, "invalid-request"), nil
		}
		resp, err := handlerTransport{restored}.RoundTrip(req)
		if err == nil {
			resp.Header.Del("X-GC-Relay-Generation")
		}
		return resp, err
	}))
	alpha.settings.Wait = time.Millisecond
	heldSince := time.Now().UTC()
	for i := range 2 {
		before := reads.Load()
		run := start(t, alpha.settings, alpha.deps(transport, city.transport()))
		record.await(t, "rollback retries", func() bool { return reads.Load() >= before+6 })
		s := health(t, alpha.settings.Socket)
		run.stop(t)
		if len(restored.queue) != 3 || len(city.posts()) != 2 || s.Place != 2 || !strings.Contains(s.Degraded, "generation") {
			t.Fatalf("restart=%d waiting=%d filed=%d place=%d degraded=%q", i, len(restored.queue), len(city.posts()), s.Place, s.Degraded)
		}
		if i == 0 {
			// Resume an older hold, saved before holds recorded a reason.
			saved := placeRecord{City: "alpha", Relay: relayBase, Place: 2, Generation: "scripted", Hold: &filingHold{Number: 3, Since: heldSince}}
			if err := writeJSON(filepath.Join(alpha.settings.StateDir, placeFile), saved); err != nil {
				t.Fatal(err)
			}
		}
	}
	in, _, err := loadInbound(alpha.settings.StateDir, placeOwner{City: "alpha", Relay: relayBase})
	if err != nil || in.generation != "scripted" || in.hold == nil || !in.hold.Since.Equal(heldSince) || in.hold.Reason != "ambiguous-recipient" {
		t.Fatalf("rollback lost the saved generation or hold: %v", err)
	}
}

func TestRollbackRepublishesKey(t *testing.T) {
	hub, alpha := pair(t)
	alpha.settings.Socket = shortSocket(t)
	first := newScriptedRelay()
	restored := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	var reads atomic.Int32
	record := newRecorder()
	transport := record.wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPut && reads.Load() > 0 {
			return restored.transport.RoundTrip(req)
		}
		resp, err := handlerTransport{first}.RoundTrip(req)
		if err == nil && req.Method == http.MethodGet && reads.Add(1) > 1 {
			resp.Header.Del("X-GC-Relay-Generation")
		}
		return resp, err
	}))
	alpha.settings.Wait = time.Millisecond
	run := start(t, alpha.settings, alpha.deps(transport, nil))
	record.await(t, "rollback retries after an empty read", func() bool { return reads.Load() >= 4 })
	s := health(t, alpha.settings.Socket)
	run.stop(t)
	if _, err := Send(t.Context(), hub.settings, hub.deps(restored.transport, nil), outgoing()); err != nil {
		t.Fatalf("peer cannot seal after rollback: %v", err)
	}
	if !strings.Contains(s.Degraded, "generation") || s.Place != 0 {
		t.Fatalf("place=%d degraded=%q", s.Place, s.Degraded)
	}
	in, _, err := loadInbound(alpha.settings.StateDir, placeOwner{City: "alpha", Relay: relayBase})
	if err != nil || in.generation != "scripted" {
		t.Fatalf("empty read did not persist the generation: %v", err)
	}
}

// After the place starts over, and after a read that failed, the agent puts
// its key statement on the relay again: a relay that lost its store has lost
// the statement too.
func TestKeyStatementIsPublishedAgain(t *testing.T) {
	t.Run("after a place reset", func(t *testing.T) {
		hub, alpha := pair(t)
		rel := newScriptedRelay()
		city := newCityAPI(t, "alpha", "reader")
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the place to reach 1", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		// The relay loses its store: its counter starts over below the place.
		rel.mu.Lock()
		rel.last, rel.queue = 0, nil
		rel.mu.Unlock()
		rel.recorder.await(t, "a read from 0 after the reset", func() bool {
			reads := rel.recorder.reads()
			return len(reads) > 2 && slices.Contains(reads[slices.Index(reads, 1):], 0)
		})
		run.stop(t)
		assertPublishedAfter(t, rel.recorder.all(), func(r recorded) bool {
			return r.method == http.MethodGet && strings.Contains(r.query, "after=1")
		})
	})
	t.Run("after a failed read", func(t *testing.T) {
		_, alpha := pair(t)
		rel := newScriptedRelay()
		var once sync.Once
		failing := rel.recorder.wrap(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			failed := false
			if r.Method == http.MethodGet {
				once.Do(func() { failed = true })
			}
			if failed {
				return problem(r, http.StatusServiceUnavailable, "unavailable"), nil
			}
			return handlerTransport{rel}.RoundTrip(r)
		}))
		run := start(t, alpha.settings, alpha.deps(failing, nil))
		rel.recorder.await(t, "a second read", func() bool { return len(rel.recorder.reads()) >= 2 })
		run.stop(t)
		assertPublishedAfter(t, rel.recorder.all(), func(r recorded) bool { return r.method == http.MethodGet })
	})
}

// A relay that refuses the statement put again does not stop the run: mail
// is still read and filed, and the put is tried again later.
func TestRefusedKeyStatementPutAgainKeepsTheRunGoing(t *testing.T) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	city := newCityAPI(t, "alpha", "reader")
	var puts, gets atomic.Int32
	relayTransport := rel.recorder.wrap(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPut && puts.Add(1) > 1:
			return problem(r, http.StatusForbidden, "forbidden"), nil
		case r.Method == http.MethodGet && gets.Add(1) == 1:
			return problem(r, http.StatusServiceUnavailable, "unavailable"), nil
		}
		return handlerTransport{rel}.RoundTrip(r)
	}))
	rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
	run := start(t, alpha.settings, alpha.deps(relayTransport, city.transport()))
	rel.recorder.await(t, "the mail, or the run's end", func() bool {
		return len(city.inbox("reader")) == 1 || len(alpha.log.lines("stop ")) > 0
	})
	if lines := alpha.log.lines("stop "); len(lines) != 0 {
		t.Fatalf("the run ended: %q", lines)
	}
	run.stop(t)
	if n := len(city.inbox("reader")); n != 1 {
		t.Fatalf("filed %d mails", n)
	}
	if len(alpha.log.lines("publish-failed status=403")) == 0 {
		t.Fatalf("no refused put logged: %q", alpha.log.String())
	}
}

// assertPublishedAfter checks that a key statement was put after the first
// request that matches.
func assertPublishedAfter(t *testing.T, all []recorded, match func(recorded) bool) {
	t.Helper()
	i := slices.IndexFunc(all, match)
	if i < 0 {
		t.Fatal("no matching request")
	}
	if !slices.ContainsFunc(all[i+1:], func(r recorded) bool { return r.method == http.MethodPut && strings.HasSuffix(r.path, "/key") }) {
		var seen []string
		for _, r := range all {
			seen = append(seen, r.method+" "+r.path+"?"+r.query)
		}
		t.Fatalf("no key statement put after request %d: %q", i+1, seen)
	}
}
