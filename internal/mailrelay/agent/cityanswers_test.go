package agent

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// The city's session store is down for a while and its API still answers.
// No mail waiting meanwhile is lost: each is filed once the store is back.
func TestCityStoreOutageLosesNoMail(t *testing.T) {
	t.Run("store down five minutes", func(t *testing.T) { storeOutage(t, 5*time.Minute) })
	t.Run("store never down", func(t *testing.T) { storeOutage(t, 0) })
}

func storeOutage(t *testing.T, outage time.Duration) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	for i := 1; i <= 3; i++ {
		rel.add(int64(i), seal(t, hub, alpha, fmt.Sprintf("m-%d", i), clock.Now(), mailTo("reader")))
	}
	city := newSessionCity(t, "reader")
	city.down.Store(outage > 0)
	clock.onSleep = func(elapsed time.Duration) {
		if elapsed >= outage {
			city.down.Store(false)
		}
	}
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the place to pass all three", func() bool { return slices.Contains(rel.recorder.reads(), 3) })
	run.stop(t)
	if n := len(city.inbox("reader")); n != 3 {
		t.Fatalf("%d of 3 mails filed after a store outage of %s; drops %q", n, outage, alpha.log.lines("drop "))
	}
	if outage > 0 && clock.elapsed() < outage {
		t.Fatalf("the place passed the mail %s into an outage of %s", clock.elapsed(), outage)
	}
	if lines := alpha.log.lines("set-aside "); len(lines) != 0 {
		t.Fatalf("outage set mail aside: %q", lines)
	}
}

// Mail to a recipient the city does not have is passed at once, with one log
// line each, and the good mail behind it is filed in the same batch.
func TestMailToMissingRecipientIsPassedAtOnce(t *testing.T) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newSessionCity(t, "reader")
	for i := 1; i <= 3; i++ {
		rel.add(int64(i), seal(t, hub, alpha, fmt.Sprintf("bad-%d", i), clock.Now(), mailTo("nobody")))
	}
	rel.add(4, seal(t, hub, alpha, "good-1", clock.Now(), mailTo("reader")))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the place to pass all four", func() bool { return slices.Contains(rel.recorder.reads(), 4) })
	run.stop(t)
	if len(city.inbox("reader")) != 1 {
		t.Fatalf("inbox holds %d mails", len(city.inbox("reader")))
	}
	// One batch, each mail asked once: the good mail never waited.
	if reads := rel.recorder.reads(); reads[0] != 0 || reads[1] != 4 {
		t.Fatalf("the four mails took more than one batch: reads %v", reads)
	}
	if n := len(city.posts()); n != 4 {
		t.Fatalf("the city API was asked %d times for four mails", n)
	}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("bad-%d", i)
		var lines []string
		for _, l := range strings.Split(alpha.log.String(), "\n") {
			if strings.Contains(l, fmt.Sprintf("id=%q", id)) {
				lines = append(lines, l)
			}
		}
		if len(lines) != 1 || countDrops(alpha.log, id, "refused") != 1 {
			t.Fatalf("%s logged %q, want one drop line", id, lines)
		}
	}
}

// Mail to an address that names more than one recipient stays at the relay
// and is asked again: two sessions can share an address for a moment.
func TestMailToAmbiguousRecipientIsTriedAgain(t *testing.T) {
	hub, alpha := pair(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newSessionCity(t, "reader")
	city.addSession("twin")
	city.addSession("twin")
	rel.add(1, seal(t, hub, alpha, "twin-1", clock.Now(), mailTo("twin")))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	clock.onSleep = func(elapsed time.Duration) {
		if elapsed >= 2*time.Minute {
			stop()
		}
	}
	if err := Run(ctx, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport()))); err != nil {
		t.Fatal(err)
	}
	assertKeptAtRelay(t, alpha, rel, city.posts())
	if lines := alpha.log.lines("file-failed "); len(lines) == 0 || !strings.Contains(lines[0], "status=400") {
		t.Fatalf("file-failed lines %q", lines)
	}
	// The same position in a restored queue can hold a different mail.
	// Its time checks and hold must be independent of the previous one.
	clock.onSleep = nil
	if err := clock.Sleep(t.Context(), time.Hour); err != nil {
		t.Fatal(err)
	}
	restored := newScriptedRelay()
	restored.add(1, seal(t, hub, alpha, "new", clock.Now(), mailTo("reader")))
	again := start(t, alpha.settings, clock.use(alpha.deps(restored.transport(), city.transport())))
	restored.recorder.await(t, "replacement filed", func() bool { return slices.Contains(restored.recorder.reads(), 1) })
	again.stop(t)
	if len(city.inbox("reader")) != 1 {
		t.Fatal("replacement inherited a previous mail's hold")
	}
}

func TestLegacyOversizeMailIsKept(t *testing.T) {
	for _, code := range []int{400, 413, 422} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			hub, alpha := pair(t)
			alpha.settings.Socket = shortSocket(t)
			rel, clock := newScriptedRelay(), newTestClock()
			m := mailTo("reader")
			m.Body = strings.Repeat("x", 131072)
			rel.add(1, seal(t, hub, alpha, "large", clock.Now(), m))
			reject := problemWith(code, "validation-failed", "mail exceeds the store's argument size limit")
			run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), roundTripFunc(reject))))
			rel.recorder.await(t, "sealed copy retained or refusal", func() bool {
				return slices.Contains(rel.recorder.reads(), 1) || clock.elapsed() > 6*time.Minute
			})
			s := health(t, alpha.settings.Socket)
			run.stop(t)
			if len(alpha.log.lines("drop ")) != 0 || s.SetAside != 1 || !strings.Contains(s.Degraded, "set aside") {
				t.Fatalf("lost mail on size failure: place=%d saved=%d degraded=%q", s.Place, s.SetAside, s.Degraded)
			}
		})
	}
}

func TestAmbiguousMailSetAsideThenFiled(t *testing.T) {
	hub, alpha := pair(t)
	alpha.settings.Socket = shortSocket(t)
	rel := newScriptedRelay()
	clock := newTestClock()
	city := newSessionCity(t, "reader", "twin", "twin")
	wire := seal(t, hub, alpha, "held", clock.Now(), mailTo("twin"))
	rel.add(1, wire)
	rel.add(2, seal(t, hub, alpha, "later", clock.Now(), mailTo("reader")))
	// Measure the filing, before the next read's one-second floor.
	filed := make(chan time.Duration, 1)
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Idempotency-Key") == filingKey("hub", "held") && clock.elapsed() >= 5*time.Minute {
			t.Error("filing retry started at or past the deadline")
		}
		resp, err := city.transport().RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusCreated {
			select {
			case filed <- clock.elapsed():
			default:
			}
		}
		return resp, err
	})
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), api)))
	rel.recorder.await(t, "both places or the bound", func() bool {
		return slices.Contains(rel.recorder.reads(), 2) || clock.elapsed() > 5*time.Minute
	})
	select {
	case got := <-filed:
		if got != 5*time.Minute || len(city.inbox("reader")) != 1 {
			t.Fatalf("after %s, filed %d following mails", got, len(city.inbox("reader")))
		}
	default:
		t.Fatalf("no following mail after %s", clock.elapsed())
	}
	if s := health(t, alpha.settings.Socket); !strings.Contains(s.Degraded, "set aside") || s.Place != 2 {
		t.Fatalf("health with a held mail: %+v", s)
	}
	run.stop(t)
	lines := alpha.log.lines("set-aside ")
	if len(lines) != 1 || !strings.Contains(lines[0], "number=1") {
		t.Fatalf("set-aside log: %q", lines)
	}
	for _, private := range []string{subjectSentinel, bodySentinel, "twin"} {
		if strings.Contains(lines[0], private) {
			t.Fatalf("log disclosed mail: %q", lines)
		}
	}
	files, err := filepath.Glob(filepath.Join(alpha.settings.StateDir, "set-aside", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("set-aside files: %v, %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil || strings.Contains(string(b), bodySentinel) || strings.Contains(string(b), "twin") {
		t.Fatalf("set-aside mail unreadable or stored as plaintext: %v", err)
	}
	// The agent was away longer than the wire acceptance window. A mail
	// already accepted must still be recoverable from the sealed copy.
	if err := clock.Sleep(t.Context(), 31*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	recovered := newSessionCity(t, "reader", "twin")
	again := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), recovered.transport())))
	alpha.log.await(t, "filed-late ")
	if n := len(recovered.inbox("twin")); n != 1 {
		t.Fatalf("filed %d held mails after recovery", n)
	}
	if s := health(t, alpha.settings.Socket); s.Degraded != "" {
		t.Fatalf("still degraded: %q", s.Degraded)
	}
	again.stop(t)
	if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
		t.Fatalf("held mail still pending: %v", err)
	}
}

// The words the agent reads as no recipient are the session lookup's own,
// which the route answers with.
func TestRecipientFaultDetailIsTheSessionLookupsWords(t *testing.T) {
	if detailRecipientNotFound != session.ErrSessionNotFound.Error() {
		t.Fatalf("detail %q, session lookup %q", detailRecipientNotFound, session.ErrSessionNotFound)
	}
}

// The route also answers 400 when the city has no store to look the
// recipient up in, or no mail provider. Both pass when the store opens, so
// the mail stays at the relay and is asked again.
func TestStoreAbsentAnswersAreTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		city func(t *testing.T) *cityAPI
		to   string
	}{
		{"no session store", func(t *testing.T) *cityAPI { return newCityAPI(t, "alpha", "reader") }, "nobody"},
		{"no mail provider", func(t *testing.T) *cityAPI { return newCityAPIWith(t, "alpha", beads.NewMemStore(), nil, "reader") }, "reader"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, alpha := pair(t)
			rel := newScriptedRelay()
			clock := newTestClock()
			city := tc.city(t)
			rel.add(1, seal(t, hub, alpha, "m-1", clock.Now(), mailTo(tc.to)))
			run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
			rel.recorder.await(t, "ten minutes of answers, or a drop", func() bool {
				return clock.elapsed() >= 10*time.Minute || len(alpha.log.lines("drop ")) > 0
			})
			run.stop(t)
			assertKeptAtRelay(t, alpha, rel, city.posts())
		})
	}
}

// Malformed mail passes. Unclassified refusals remain at the relay.
func TestOnlyAMailFaultPassesTheMail(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(*http.Request) (*http.Response, error)
		passed bool
	}{
		{"422 malformed", problemWith(http.StatusUnprocessableEntity, "validation-failed", "validation failed"), true},
		{"400 without a recipient fault", problemWith(http.StatusBadRequest, "invalid-request", "something else"), false},
		{"405", problemWith(http.StatusMethodNotAllowed, "method-not-allowed", ""), false},
		{"410", problemWith(http.StatusGone, "gone", ""), false},
		{"415", problemWith(http.StatusUnsupportedMediaType, "unsupported-media-type", ""), false},
		{"451", problemWith(http.StatusUnavailableForLegalReasons, "unavailable", ""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, alpha := pair(t)
			rel := newScriptedRelay()
			clock := newTestClock()
			city := newCityAPI(t, "alpha", "reader")
			stuck := filingKey("hub", "m-1")
			posts := newRecorder()
			apiTransport := posts.wrap(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Idempotency-Key") == stuck {
					return tc.answer(r)
				}
				return city.transport().RoundTrip(r)
			}))
			rel.add(1, seal(t, hub, alpha, "m-1", clock.Now(), mailTo("reader")))
			rel.add(2, seal(t, hub, alpha, "m-2", clock.Now(), mailTo("reader")))
			run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), apiTransport)))
			if tc.passed {
				rel.recorder.await(t, "the place to pass both", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
				run.stop(t)
				if n := len(posts.matching("POST", "/mail")); n != 2 {
					t.Fatalf("the city API was asked %d times for two mails", n)
				}
				if countDrops(alpha.log, "m-1", "refused") != 1 || len(city.inbox("reader")) != 1 {
					t.Fatalf("drops %q, inbox %d", alpha.log.lines("drop "), len(city.inbox("reader")))
				}
				return
			}
			rel.recorder.await(t, "ten minutes of answers, or a drop", func() bool {
				return clock.elapsed() >= 10*time.Minute || len(alpha.log.lines("drop ")) > 0
			})
			run.stop(t)
			assertKeptAtRelay(t, alpha, rel, posts.matching("POST", "/mail"))
		})
	}
}

// assertKeptAtRelay checks that a mail was asked again and never passed.
func assertKeptAtRelay(t *testing.T, alpha *cityFixture, rel *scriptedRelay, posts []recorded) {
	t.Helper()
	if drops := alpha.log.lines("drop "); len(drops) != 0 {
		t.Fatalf("dropped: %q", drops)
	}
	if slices.ContainsFunc(rel.recorder.reads(), func(n int64) bool { return n != 0 }) {
		t.Fatalf("the place moved past an unfiled mail: reads %v", rel.recorder.reads())
	}
	if len(posts) < 3 {
		t.Fatalf("the mail was asked %d times in ten minutes", len(posts))
	}
}
