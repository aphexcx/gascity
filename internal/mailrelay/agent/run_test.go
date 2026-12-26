package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// pair is a recipient city alpha with its peer hub, both with keys.
func pair(t *testing.T) (hub, alpha *cityFixture) {
	t.Helper()
	hub, alpha = newCityFixture(t, "hub"), newCityFixture(t, "alpha")
	alpha.pin(hub)
	hub.pin(alpha)
	hub.keygen()
	alpha.keygen()
	return hub, alpha
}

// A4: a mail the city filed before the agent stopped is filed once, whatever
// happens to the city's API before the agent comes back.
func TestFiledMailIsNeverFiledTwice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(c *cityAPI, filed beads.Bead)
	}{
		{"at once", nil},
		// Inside the bubble this timer runs on the fake clock.
		{"after the API window", func(*cityAPI, beads.Bead) { <-time.After(31 * time.Minute) }},
		{"after the API is recreated", func(c *cityAPI, _ beads.Bead) { c.recreate() }},
		{"after the mail is archived", func(c *cityAPI, filed beads.Bead) {
			if err := c.state.mail.Archive(filed.ID); err != nil {
				c.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, alpha := pair(t)
				city := newCityAPI(t, "alpha", "reader")
				rel := newScriptedRelay()
				rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))

				// The city files the mail, then the agent stops before it hears so.
				ctx, cancel := context.WithCancel(context.Background())
				lost := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := city.transport().RoundTrip(r)
					if err == nil {
						_ = resp.Body.Close()
					}
					cancel()
					return nil, errors.New("connection reset by peer")
				})
				if err := Run(ctx, alpha.settings, alpha.deps(rel.transport(), lost)); err != nil {
					t.Fatal(err)
				}
				filed := city.messages()
				if len(filed) != 1 {
					t.Fatalf("first run filed %d mails", len(filed))
				}
				if tc.between != nil {
					tc.between(city, filed[0])
				}

				again := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
				rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
				again.stop(t)
				if got := city.messages(); len(got) != 1 || got[0].ID != filed[0].ID {
					t.Fatalf("city holds %d mails after the second run", len(got))
				}
				posts := city.posts()
				if len(posts) != 2 || posts[0].header.Get("Idempotency-Key") == "" || posts[0].header.Get("Idempotency-Key") != posts[1].header.Get("Idempotency-Key") {
					t.Fatalf("the two filings did not carry one key: %d posts", len(posts))
				}
			})
		})
	}
}

// A4, the other stopping point: the agent remembered the mail but died before
// it saved the place. The city's API is not asked to file it again, and the
// recipient, whom the first run did not get to tell, is told once.
func TestRememberedMailIsSkippedAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), notifyingLetter("reader")))
		ctx, cancel := context.WithCancel(context.Background())
		stopping := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			defer cancel()
			return city.transport().RoundTrip(r)
		})
		if err := Run(ctx, alpha.settings, alpha.deps(rel.transport(), stopping)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(alpha.settings.StateDir, seenFile)); err != nil {
			t.Fatalf("the first run did not remember the mail: %v", err)
		}
		if n := len(alpha.log.lines("told ")); n != 0 {
			t.Fatalf("the stopped run told %d mails", n)
		}
		// The place as it stands before the mail is passed.
		if err := writeJSON(filepath.Join(alpha.settings.StateDir, placeFile), placeRecord{City: "alpha", Relay: relayBase, Generation: "scripted"}); err != nil {
			t.Fatal(err)
		}
		again := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		synctest.Wait()
		again.stop(t)
		if lines := alpha.log.lines("skip "); len(lines) != 1 || !strings.Contains(lines[0], "reason=seen") {
			t.Fatalf("skip lines %q, want the mail passed as seen", lines)
		}
		if n := len(city.posts()); n != 1 {
			t.Fatalf("city API called %d times", n)
		}
		if n := len(city.messages()); n != 1 {
			t.Fatalf("city holds %d mails", n)
		}
		if told, calls := alpha.log.lines("told "), len(alpha.gc.commands()); len(told) != 1 || calls != 1 {
			t.Fatalf("told lines %q after %d gc commands, want one of each", told, calls)
		}
	})
}

// A5: with the city's API down nothing moves; when it is back each waiting
// mail is filed once, in order.
func TestNothingIsLostWhileCityAPIIsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		for i := int64(1); i <= 3; i++ {
			m := letter("reader")
			m.Subject = "mail " + strconv.FormatInt(i, 10)
			rel.add(i, seal(t, hub, alpha, "m-"+strconv.FormatInt(i, 10), time.Now(), m))
		}
		var down atomic.Bool
		down.Store(true)
		apiTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if down.Load() {
				return nil, refused()
			}
			return city.transport().RoundTrip(r)
		})
		deps := alpha.deps(rel.transport(), apiTransport)
		deps.Sleep = nil
		run := start(t, alpha.settings, deps)
		rel.recorder.await(t, "three asks while the API is down", func() bool { return len(rel.recorder.reads()) >= 3 })
		for _, after := range rel.recorder.reads() {
			if after != 0 {
				t.Fatalf("the place moved to %d while the API was down", after)
			}
		}
		down.Store(false)
		rel.recorder.await(t, "the place to pass all three", func() bool { return slices.Contains(rel.recorder.reads(), 3) })
		run.stop(t)
		inbox := city.inbox("reader")
		slices.SortFunc(inbox, func(a, b mail.Message) int { return a.CreatedAt.Compare(b.CreatedAt) })
		if len(inbox) != 3 || inbox[0].Subject != "mail 1" || inbox[1].Subject != "mail 2" || inbox[2].Subject != "mail 3" {
			t.Fatalf("filed %d mails out of order", len(inbox))
		}
		if posts := city.posts(); len(posts) != 3 {
			t.Fatalf("the API was called %d times once back", len(posts))
		}
	})
}

// sleeps records each back-off wait the agent asks for, without waiting.
type sleeps struct {
	mu   sync.Mutex
	list []time.Duration
}

func (s *sleeps) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.list = append(s.list, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *sleeps) all() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.list...)
}

// A6: a read the relay never answers is given up at the limit and asked
// again from the same place.
func TestUnansweredReadIsGivenUpAtTheLimit(t *testing.T) {
	hub, alpha := pair(t)
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	city := newCityAPI(t, "alpha", "reader")
	var hung atomic.Bool
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/queue") && hung.CompareAndSwap(false, true) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return rel.transport.RoundTrip(r)
	})
	waits := &sleeps{}
	alpha.settings.RequestLimit = 100 * time.Millisecond
	alpha.settings.Wait = 50 * time.Millisecond
	deps := alpha.deps(rel.recorder.wrap(transport), city.transport())
	deps.Sleep = waits.sleep
	run := start(t, alpha.settings, deps)
	rel.recorder.await(t, "a second ask", func() bool { return len(rel.recorder.reads()) >= 2 })
	run.stop(t)
	if reads := rel.recorder.reads(); reads[0] != 0 || reads[1] != 0 {
		t.Fatalf("asked again from %v", reads)
	}
	first := alpha.log.lines("ask ")[0]
	if !strings.Contains(first, "outcome=cut") || !strings.Contains(first, "reason=limit") {
		t.Fatalf("the hung read was logged as %q", first)
	}
	if w := waits.all(); len(w) == 0 || w[0] != time.Second {
		t.Fatalf("back-off after the cut read: %v", w)
	}
}

// A6: an unreachable relay is retried with the back-off, doubling from one
// second to sixty, and the mail that waited arrives in order afterwards.
func TestUnreachableRelayIsRetriedWithBackoff(t *testing.T) {
	hub, alpha := pair(t)
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public()})
	city := newCityAPI(t, "alpha", "reader")
	for i := 1; i <= 3; i++ {
		m := letter("reader")
		m.Subject = "mail " + strconv.Itoa(i)
		if code := rel.post("hub", hub.signer, seal(t, hub, alpha, "m-"+strconv.Itoa(i), time.Now(), m)); code != http.StatusNoContent {
			t.Fatalf("posting mail %d: %d", i, code)
		}
	}
	var failures atomic.Int32
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if failures.Add(1) <= 8 {
			return nil, refused()
		}
		return rel.transport.RoundTrip(r)
	})
	waits := &sleeps{}
	deps := alpha.deps(transport, city.transport())
	deps.Sleep = waits.sleep
	run := start(t, alpha.settings, deps)
	city.recorder.await(t, "three filings", func() bool { return len(city.inbox("reader")) == 3 })
	run.stop(t)
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	got := waits.all()
	if len(got) < len(want) {
		t.Fatalf("back-off waits %v", got)
	}
	for i, w := range want {
		if got[i] != w*time.Second {
			t.Fatalf("back-off waits %v, want %v seconds", got[:len(want)], want)
		}
	}
	inbox := city.inbox("reader")
	slices.SortFunc(inbox, func(a, b mail.Message) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for i, m := range inbox {
		if m.Subject != "mail "+strconv.Itoa(i+1) {
			t.Fatalf("mail %d filed as %q", i+1, m.Subject)
		}
	}
}

// A7: each bad mail is dropped with its own logged reason and the next good
// mail is still filed.
func TestBadMailIsDroppedAndTheLoopGoesOn(t *testing.T) {
	hub, alpha := pair(t)
	beta := newCityFixture(t, "beta")
	beta.keygen()
	rel := newRelayFixture(t, map[string]ed25519.PublicKey{"hub": hub.public(), "alpha": alpha.public(), "beta": beta.public()})
	city := newCityAPI(t, "hub", "writer")
	now := time.Now()
	post := func(from *cityFixture, wire []byte) {
		t.Helper()
		if code := rel.post(from.id, from.signer, wire); code != http.StatusNoContent {
			t.Fatalf("relay refused a test mail from %s: %d", from.id, code)
		}
	}
	post(beta, seal(t, beta, hub, "not-a-peer", now, letter("writer")))

	impostor := *alpha
	_, impostor.signer, _ = ed25519.GenerateKey(rand.Reader)
	post(alpha, seal(t, &impostor, hub, "bad-signature", now, letter("writer")))

	elsewhere := *hub
	elsewhere.boxKey = beta.boxKey
	post(alpha, seal(t, alpha, &elsewhere, "sealed-for-beta", now, letter("writer")))

	label := envelope.Label{Version: envelope.Version, ID: "changed-label", From: "alpha", To: "hub", Sent: now.Unix()}
	m := letter("writer")
	m.ID = label.ID
	env, err := envelope.Seal(label, m, alpha.signer, hub.boxKey)
	if err != nil {
		t.Fatal(err)
	}
	env.Label.Sent++
	changed, err := env.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	post(alpha, changed)

	post(alpha, seal(t, alpha, hub, "too-old", now.Add(-31*24*time.Hour), letter("writer")))
	good := letter("writer")
	good.Subject = "the good one"
	post(alpha, seal(t, alpha, hub, "good", now, good))

	run := start(t, hub.settings, hub.deps(rel.transport, city.transport()))
	city.recorder.await(t, "the good mail", func() bool { return len(city.inbox("writer")) == 1 })
	run.stop(t)
	if got := city.inbox("writer")[0]; got.Subject != "the good one" || got.From != "alpha/writer" {
		t.Fatalf("filed %+v", got)
	}
	drops := hub.log.lines("drop ")
	for id, reason := range map[string]string{
		"not-a-peer":      "reason=not-a-peer",
		"bad-signature":   "reason=bad-signature",
		"sealed-for-beta": "reason=not-opened",
		"changed-label":   "reason=not-opened",
		"too-old":         "reason=outside-window",
	} {
		if !slices.ContainsFunc(drops, func(l string) bool { return strings.Contains(l, strconv.Quote(id)) && strings.Contains(l, reason) }) {
			t.Fatalf("no drop line for %s with %s in %q", id, reason, drops)
		}
	}
	if len(city.posts()) != 1 {
		t.Fatalf("the city API saw %d filings", len(city.posts()))
	}
}

// A8: the same envelope delivered again under a new number is skipped.
func TestSeenMailIsNotFiledAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		wire := seal(t, hub, alpha, "m-1", time.Now(), letter("reader"))
		rel.add(1, wire)
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the first mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		rel.add(2, wire)
		rel.recorder.await(t, "the copy", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
		run.stop(t)
		if n := len(city.posts()); n != 1 {
			t.Fatalf("filed %d times", n)
		}
	})
}

func notifyingLetter(to string) envelope.Mail {
	m := letter(to)
	m.Notify = true
	return m
}

func TestRelayMailWithoutNotifyFilesQuietly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "quiet", time.Now(), letter("reader")))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		synctest.Wait()
		run.stop(t)
		if len(city.inbox("reader")) != 1 || len(alpha.gc.commands()) != 0 {
			t.Fatalf("filed %d, gc calls %q, want one filing without a wake", len(city.inbox("reader")), alpha.gc.commands())
		}
	})
}

// A10: the recipient is told through the city's own wake policy: one gc mail
// notify for the filed mail, with the peer city whose pinned key signed it.
// The agent never nudges the session itself, never mails a notice, and never
// hands gc the subject. A failing gc leaves the mail filed and the place
// moving.
func TestTellTheRecipient(t *testing.T) {
	for _, tc := range []struct {
		name            string
		running, broken bool
		failureLogLines int
	}{
		{name: "running", running: true},
		{name: "stopped"},
		{name: "gc failing", broken: true, failureLogLines: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, alpha := pair(t)
				alpha.gc.running, alpha.gc.broken = tc.running, tc.broken
				city := newCityAPI(t, "alpha", "reader")
				rel := newScriptedRelay()
				rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), notifyingLetter("reader")))
				run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
				rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
				synctest.Wait()
				run.stop(t)
				if len(city.inbox("reader")) != 1 {
					t.Fatal("the mail is not filed")
				}
				filed := city.inbox("reader")[0]
				cmds := alpha.gc.commands()
				if len(cmds) != 1 || !isWakeRequest(cmds[0], "hub", filed.ID) {
					t.Fatalf("gc commands %q, want one listed wake request for %s", cmds, filed.ID)
				}
				for _, arg := range cmds[0] {
					if strings.Contains(arg, subjectSentinel) || strings.Contains(arg, "writer") || strings.Contains(arg, "human") {
						t.Fatalf("gc was handed %q", arg)
					}
				}
				if got := len(alpha.log.lines("tell-failed ")); got != tc.failureLogLines {
					t.Fatalf("%d tell failure lines", got)
				}
			})
		})
	}
}

// gf-gunk: relay mail wakes a recipient only when the recipient's wake list
// lets the peer city that signed it, as the receiving city answers a peer's
// API request. A list of only human is not woken by a pinned peer's mail,
// even one that writes human as its sender; a list that names city:hub is.
// Both mails are filed and neither decision is a fault.
func TestRelayMailWakesOnlyWhomTheWakeListLets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		alpha.gc.running = true
		alpha.gc.lists = map[string][]string{"reader": {"human"}, "listener": {"human", "city:hub"}}
		city := newCityAPI(t, "alpha", "reader", "listener")
		alpha.gc.mailTo = city.recipientOf
		rel := newScriptedRelay()
		asHuman := notifyingLetter("reader")
		asHuman.From = "human"
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), notifyingLetter("reader")))
		rel.add(2, seal(t, hub, alpha, "m-2", time.Now(), asHuman))
		rel.add(3, seal(t, hub, alpha, "m-3", time.Now(), notifyingLetter("listener")))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the place to pass all three", func() bool { return slices.Contains(rel.recorder.reads(), 3) })
		synctest.Wait()
		run.stop(t)
		if got := len(city.inbox("reader")); got != 2 {
			t.Fatalf("reader holds %d mails, want both filed", got)
		}
		if got := len(city.inbox("listener")); got != 1 {
			t.Fatalf("listener holds %d mails, want it filed", got)
		}
		if got := alpha.gc.wokenRecipients(); !slices.Equal(got, []string{"listener"}) {
			t.Fatalf("woken %q, want only listener; commands %q", got, alpha.gc.commands())
		}
		if lines := alpha.log.lines("tell-failed "); len(lines) != 0 {
			t.Fatalf("a declined wake was logged as a failure: %q", lines)
		}
		// gf-2axm: the log says declined for a decline, and told only for the
		// wake that was asked for.
		declined, told := alpha.log.lines("declined "), alpha.log.lines("told ")
		if len(declined) != 2 || len(told) != 1 {
			t.Fatalf("declined lines %q, told lines %q; want two declined and one told", declined, told)
		}
		for _, line := range declined {
			if !strings.Contains(line, `reason="not-listed"`) {
				t.Fatalf("declined line %q does not carry the policy's reason", line)
			}
		}
		if !strings.Contains(told[0], "number=3 ") {
			t.Fatalf("told line %q is not the listed recipient's mail", told[0])
		}
	})
}

// A11: a recipient the city does not have is dropped at its first refusal,
// logged, and passed.
func TestRefusedRecipientIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newSessionCity(t, "reader")
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "nobody-1", time.Now(), letter("nobody")))
		rel.add(2, seal(t, hub, alpha, "reader-1", time.Now(), letter("reader")))
		deps := alpha.deps(rel.transport(), city.transport())
		deps.Sleep = nil
		run := start(t, alpha.settings, deps)
		rel.recorder.await(t, "both places", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
		run.stop(t)
		if n := len(city.messages()); n != 1 {
			t.Fatalf("city holds %d mails", n)
		}
		drops := alpha.log.lines("drop ")
		if len(drops) != 1 || !strings.Contains(drops[0], `"nobody-1"`) || !strings.Contains(drops[0], "reason=refused") {
			t.Fatalf("drop lines %q", drops)
		}
		if n := len(city.posts()); n != 2 {
			t.Fatalf("the refusal was asked %d times before the drop", n-1)
		}
	})
}

// A 400 the city gives while its own store is briefly unreachable is not a
// refusal of the mail: it is asked again, and the mail is filed.
func TestShortLivedRefusalIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
		var refusals atomic.Int32
		apiTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if refusals.Add(1) <= 3 {
				return problem(r, http.StatusBadRequest, "invalid-request"), nil
			}
			return city.transport().RoundTrip(r)
		})
		deps := alpha.deps(rel.transport(), apiTransport)
		deps.Sleep = nil
		run := start(t, alpha.settings, deps)
		rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		run.stop(t)
		if n := len(city.inbox("reader")); n != 1 {
			t.Fatalf("filed %d mails after a short refusal", n)
		}
		if drops := alpha.log.lines("drop "); len(drops) != 0 {
			t.Fatalf("dropped: %q", drops)
		}
	})
}

// A peer pinned while the agent runs is trusted without a restart.
func TestPeerPinnedWhileRunningIsAccepted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := newCityFixture(t, "hub"), newCityFixture(t, "alpha")
		hub.keygen()
		alpha.keygen()
		city := newCityAPI(t, "alpha", "reader")
		rel := newScriptedRelay()
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the first ask", func() bool { return len(rel.recorder.reads()) > 0 })
		alpha.pin(hub)
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
		rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		run.stop(t)
		if n := len(city.inbox("reader")); n != 1 {
			t.Fatalf("filed %d mails from the new peer: %q", n, alpha.log.lines("drop "))
		}
	})
}

func TestRetryAsideBeforeRelayPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newSessionCity(t, "reader")
		s := alpha.settings
		dir := filepath.Join(s.StateDir, "set-aside")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		pending := heldMail{Owner: placeOwner{City: s.City, Relay: s.RelayURL}, Accepted: time.Now()}
		pending.Delivery.Number = 1
		pending.Delivery.Envelope = seal(t, hub, alpha, "pending", time.Now(), mailTo("reader"))
		if err := writeJSON(filepath.Join(dir, "pending.json"), pending); err != nil {
			t.Fatal(err)
		}
		deps := alpha.deps(roundTripFunc(problemWith(503, "unavailable", "")), city.transport())
		deps.Sleep = sleepContext
		run := start(t, s, deps)
		synctest.Wait()
		<-time.After(time.Hour)
		synctest.Wait()
		run.stop(t)
		if len(city.inbox("reader")) != 1 || len(alpha.log.lines("filed-late ")) != 1 || len(alpha.log.lines("publish-failed ")) == 0 {
			t.Fatal("local recovery stalled during relay publication outage")
		}
	})
}

func TestHealthShowsBothFailures(t *testing.T) {
	b := newBoard("alpha", 0)
	b.update(func(s *Status) { s.SetAside = 1 })
	b.degrade("relay: offline")
	if got := b.snapshot().Degraded; !strings.Contains(got, "relay: offline") || !strings.Contains(got, "set aside") {
		t.Fatalf("incomplete health warning: %q", got)
	}
}

func TestHourlyRetryDuringHeldRead(t *testing.T) {
	t.Run("plain", func(t *testing.T) { testHourlyRetry(t, false) })
	t.Run("notify", func(t *testing.T) { testHourlyRetry(t, true) })
}

func testHourlyRetry(t *testing.T, notify bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		alpha.settings.Wait, alpha.settings.RequestLimit = 2*time.Hour, 3*time.Hour
		rel := newScriptedRelay()
		clock := newTestClock()
		m := mailTo("twin")
		m.Notify = notify
		rel.add(1, seal(t, hub, alpha, "delayed", clock.Now(), m))
		ambiguous, fixed := newSessionCity(t, "twin", "twin"), newSessionCity(t, "twin")
		var resolved atomic.Bool
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if resolved.Load() {
				return fixed.transport().RoundTrip(req)
			}
			return ambiguous.transport().RoundTrip(req)
		})
		run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), api)))
		rel.recorder.await(t, "set-aside acknowledgement", func() bool {
			return slices.Contains(rel.recorder.reads(), 1) || clock.elapsed() > 6*time.Minute
		})
		if !slices.Contains(rel.recorder.reads(), 1) {
			t.Fatal("intake never advanced")
		}
		synctest.Wait()
		resolved.Store(true)
		<-time.After(time.Hour)
		synctest.Wait()
		run.stop(t)
		inbox := fixed.inbox("twin")
		if len(inbox) != 1 || len(alpha.log.lines("filed-late ")) != 1 {
			t.Fatal("mail was not filed in the background")
		}
		cmds := alpha.gc.commands()
		if notify && (len(cmds) != 1 || !isWakeRequest(cmds[0], hub.id, inbox[0].ID)) || !notify && len(cmds) != 0 {
			t.Fatalf("late filing with notify=%t ran %q", notify, cmds)
		}
	})
}

// A place above the relay's highest number starts over from zero.
func TestPlaceAboveRelayCounterStartsOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		if err := os.MkdirAll(alpha.settings.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(alpha.settings.StateDir, placeFile), []byte(`{"place":10,"city":"alpha","generation":"scripted","relay":"`+relayBase+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
		rel.add(2, seal(t, hub, alpha, "m-2", time.Now(), letter("reader")))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "the place to reach 2", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
		run.stop(t)
		if reads := rel.recorder.reads(); reads[0] != 10 || reads[1] != 0 {
			t.Fatalf("reads %v", reads)
		}
		if n := len(city.inbox("reader")); n != 2 {
			t.Fatalf("filed %d of two mails", n)
		}
		if n := len(alpha.log.lines("place-reset ")); n != 1 {
			t.Fatalf("%d place-reset lines", n)
		}
	})
}

// A 201 whose body cannot be read is still a filing: the place moves. The
// agent asks the city once more under the same filing key for the mail's id;
// when that answer cannot be read either, no gc command runs and the tell
// failure names the mail by its relay id and sender city.
func TestFilingAnsweredWithUnreadableBodyIsFiled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), notifyingLetter("reader")))
		posts := newRecorder()
		apiTransport := posts.wrap(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusCreated, Request: r, Body: io.NopCloser(strings.NewReader("{not json")),
				Header: http.Header{"Content-Type": {"application/json"}},
			}, nil
		}))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), apiTransport))
		rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		synctest.Wait()
		run.stop(t)
		all := posts.all()
		if n := len(all); n != 2 {
			t.Fatalf("asked the city %d times, want the filing and one replay", n)
		}
		if a, b := all[0].header.Get("Idempotency-Key"), all[1].header.Get("Idempotency-Key"); a == "" || a != b {
			t.Fatalf("the replay is not the same keyed filing: keys %q and %q", a, b)
		}
		if cmds := alpha.gc.commands(); len(cmds) != 0 {
			t.Fatalf("gc was run without a mail id: %q", cmds)
		}
		lines := alpha.log.lines("tell-failed ")
		if len(lines) != 1 || !strings.Contains(lines[0], errNoMailID.Error()) || !strings.Contains(lines[0], `id="m-1"`) || !strings.Contains(lines[0], "from=hub") {
			t.Fatalf("tell failure lines %q, want one naming the mail m-1 from hub", lines)
		}
		if final := alpha.log.lines("tell-gave-up "); len(final) != 1 || !strings.Contains(final[0], `id="m-1"`) {
			t.Fatalf("final lines %q, want one naming the mail m-1", final)
		}
	})
}

// gf-2axm: a 201 whose body was cut is replayed under the same filing key,
// the city answers with the mail it already holds, and the recipient is told
// of that mail: one stored message and one wake.
func TestTruncatedFilingAnswerIsReplayedForItsID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city := newCityAPI(t, "alpha", "reader")
		alpha.gc.mailTo = city.recipientOf
		alpha.gc.lists = map[string][]string{"reader": {"city:hub"}}
		rel := newScriptedRelay()
		rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), notifyingLetter("reader")))
		var answers atomic.Int32
		apiTransport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := city.transport().RoundTrip(r)
			if err == nil && answers.Add(1) == 1 && resp.StatusCode == http.StatusCreated {
				resp.Body.Close() //nolint:errcheck // replaced by the cut body
				resp.Body = io.NopCloser(strings.NewReader(`{"id":`))
			}
			return resp, err
		})
		run := start(t, alpha.settings, alpha.deps(rel.transport(), apiTransport))
		rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		synctest.Wait()
		run.stop(t)
		inbox := city.inbox("reader")
		if len(inbox) != 1 {
			t.Fatalf("the city holds %d mails, want the one filing", len(inbox))
		}
		if cmds := alpha.gc.commands(); len(cmds) != 1 || !isWakeRequest(cmds[0], "hub", inbox[0].ID) {
			t.Fatalf("gc commands %q, want one listed wake request for %s", cmds, inbox[0].ID)
		}
		if got := alpha.gc.wokenRecipients(); !slices.Equal(got, []string{"reader"}) {
			t.Fatalf("woken %q, want reader once", got)
		}
		if lines := alpha.log.lines("tell-failed "); len(lines) != 0 {
			t.Fatalf("tell failure lines %q", lines)
		}
	})
}

// Two sender cities may choose the same mail id; each mail is filed.
func TestSameIDFromTwoSendersFilesBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		beta := newCityFixture(t, "beta")
		hub.pin(beta)
		city := newCityAPI(t, "hub", "writer")
		rel := newScriptedRelay()
		rel.add(1, seal(t, alpha, hub, "same", time.Now(), letter("writer")))
		rel.add(2, seal(t, beta, hub, "same", time.Now(), letter("writer")))
		run := start(t, hub.settings, hub.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "both mails", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
		run.stop(t)
		if n := len(city.inbox("writer")); n != 2 {
			t.Fatalf("filed %d of two mails", n)
		}
		posts := city.posts()
		if posts[0].header.Get("Idempotency-Key") == posts[1].header.Get("Idempotency-Key") {
			t.Fatal("two sender cities produced one filing key")
		}
	})
}

func TestFilingKeyNeverJoinsTwoPairs(t *testing.T) {
	pairs := [][2]string{{"ab", "c"}, {"a", "bc"}, {"a", "b/c"}, {"a-b", "c"}, {"a", "-bc"}, {"hub", "x"}, {"hub", "x\x00"}}
	seen := map[string][2]string{}
	for _, p := range pairs {
		k := filingKey(p[0], p[1])
		if prev, dup := seen[k]; dup {
			t.Fatalf("%q and %q share the key %q", prev, p, k)
		}
		seen[k] = p
		if strings.ContainsFunc(k, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			t.Fatalf("key %q is not a plain header value", k)
		}
	}
}

// The city API's answers: what moves the place and what is retried.
func TestCityAPIAnswers(t *testing.T) {
	answer := func(code int) func(*http.Request) (*http.Response, error) {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
		}
	}
	for _, tc := range []struct {
		name string
		// api answers the filing; nil uses the real city API.
		api       func(c *cityAPI) func(*http.Request) (*http.Response, error)
		moves     bool
		filedMail int
	}{
		{name: "201 filed", moves: true, filedMail: 1},
		{name: "501 no durable filing", api: func(c *cityAPI) func(*http.Request) (*http.Response, error) {
			fake := newCityAPIWith(c.t, "alpha", nil, mail.NewFake(), "reader")
			return fake.transport().RoundTrip
		}},
		{name: "503", api: func(*cityAPI) func(*http.Request) (*http.Response, error) { return answer(503) }},
		{name: "timeout", api: func(*cityAPI) func(*http.Request) (*http.Response, error) {
			return func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
		}},
		{name: "refused connection", api: func(*cityAPI) func(*http.Request) (*http.Response, error) {
			return func(*http.Request) (*http.Response, error) { return nil, refused() }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, alpha := pair(t)
				city := newCityAPI(t, "alpha", "reader")
				rel := newScriptedRelay()
				rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
				keys := newRecorder()
				transport := city.transport()
				if tc.api != nil {
					transport = roundTripFunc(tc.api(city))
				}
				deps := alpha.deps(rel.transport(), keys.wrap(transport))
				deps.Sleep = nil
				run := start(t, alpha.settings, deps)
				if tc.moves {
					rel.recorder.await(t, "the place to move", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
				} else {
					rel.recorder.await(t, "three asks", func() bool { return len(rel.recorder.reads()) >= 3 })
				}
				run.stop(t)
				if !tc.moves && slices.Contains(rel.recorder.reads(), 1) {
					t.Fatal("the place moved past an unfiled mail")
				}
				if n := len(city.messages()); n != tc.filedMail {
					t.Fatalf("city holds %d mails", n)
				}
				for _, p := range keys.all() {
					if p.header.Get("Idempotency-Key") == "" {
						t.Fatal("a filing went out without its key")
					}
				}
			})
		})
	}
}

// A reuse of an id with other content is reported once, filed never, and
// passed like a seen id.
func TestReusedIDWithOtherContentIsReportedOnce(t *testing.T) {
	hub, alpha := pair(t)
	city := newCityAPI(t, "alpha", "reader")
	rel := newScriptedRelay()
	rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
	run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
	rel.recorder.await(t, "the first filing", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
	run.stop(t)

	// The agent loses its list of pairs seen; the place survives.
	if err := os.Remove(filepath.Join(alpha.settings.StateDir, seenFile)); err != nil {
		t.Fatal(err)
	}
	other := letter("reader")
	other.Body = "different content"
	reused := seal(t, hub, alpha, "m-1", time.Now(), other)
	rel.add(2, reused)
	alpha.settings.Socket = shortSocket(t)
	run = start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
	rel.recorder.await(t, "the reused id", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
	rel.add(3, reused)
	rel.recorder.await(t, "its copy", func() bool { return slices.Contains(rel.recorder.reads(), 3) })
	status := health(t, alpha.settings.Socket)
	run.stop(t)

	if n := len(city.messages()); n != 1 {
		t.Fatalf("city holds %d mails", n)
	}
	if n := len(city.posts()); n != 2 {
		t.Fatalf("city API called %d times", n)
	}
	if n := len(alpha.log.lines("fault kind=mismatch")); n != 1 {
		t.Fatalf("%d mismatch lines", n)
	}
	if n := countFaults(status.Faults, "mismatch"); n != 1 {
		t.Fatalf("status lists %d mismatch faults", n)
	}
}

func countFaults(faults []Fault, kind string) int {
	n := 0
	for _, f := range faults {
		if f.Kind == kind {
			n++
		}
	}
	return n
}

// shortSocket returns a socket path short enough for every platform.
func shortSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

// health asks the agent's health path over its Unix socket.
func health(t *testing.T, socket string) Status {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Get("http://agent/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health answered %d", resp.StatusCode)
	}
	var s Status
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// A13: given a socket path by the service environment, the agent answers its
// health path there.
func TestHealthOnServiceSocket(t *testing.T) {
	hub, alpha := pair(t)
	socket := shortSocket(t)
	env := map[string]string{
		"GC_SERVICE_SOCKET":      socket,
		"GC_SERVICE_STATE_ROOT":  alpha.settings.StateDir,
		"GC_SERVICE_SECRETS_DIR": alpha.settings.EncryptionKeysDir,
	}
	s := DefaultSettings(func(k string) string { return env[k] })
	if s.Socket != socket || s.StateDir != alpha.settings.StateDir || s.EncryptionKeysDir != alpha.settings.EncryptionKeysDir {
		t.Fatalf("service defaults not taken: %+v", s)
	}
	settings := alpha.settings
	settings.Socket = s.Socket
	rel := newScriptedRelay()
	rel.add(1, seal(t, hub, alpha, "m-1", time.Now(), letter("reader")))
	city := newCityAPI(t, "alpha", "reader")
	run := start(t, settings, alpha.deps(rel.transport(), city.transport()))
	rel.recorder.await(t, "the first ask", func() bool { return len(rel.recorder.reads()) > 0 })
	status := health(t, socket)
	run.stop(t)
	if status.City != "alpha" {
		t.Fatalf("health status %+v", status)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}

// A13: the agent's code opens two listeners and no others: the Unix socket
// for gc's health probe, and the door's TCP listener, whose address
// checkDoor holds to loopback.
func TestAgentListensOnlyOnItsSocketAndDoor(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	listeners := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !strings.HasPrefix(sel.Sel.Name, "Listen") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			switch {
			case sel.Sel.Name != "Listen" || !ok:
				t.Errorf("%s: %s opens a listener the agent does not own", fset.Position(call.Pos()), sel.Sel.Name)
			case lit.Value == `"unix"`:
			case lit.Value == `"tcp"` && name == "door.go":
			default:
				t.Errorf("%s: a %s listener outside the door", fset.Position(call.Pos()), lit.Value)
			}
			if ok {
				listeners[lit.Value]++
			}
			return true
		})
	}
	if want := map[string]int{`"unix"`: 1, `"tcp"`: 1}; !maps.Equal(listeners, want) {
		t.Fatalf("found listener calls %v, want the health socket and the door", listeners)
	}
}

// scriptedGC answers every gc command with one fixed output and error.
type scriptedGC struct {
	out []byte
	err error
}

func (g scriptedGC) Run(context.Context, ...string) ([]byte, error) { return g.out, g.err }

// gf-2axm: tell reads gc mail notify's typed answer: asked or declined with
// the policy's reason; a failure keeps gc's own error message; an answer that
// does not parse, or names another outcome, is a failure.
func TestTellReadsTheTypedAnswer(t *testing.T) {
	n := notice{recipient: "reader", peer: "hub", mailID: "gc-1"}
	for _, tc := range []struct {
		name            string
		gc              scriptedGC
		outcome, reason string
		failure         string // what the error must say; empty for none
	}{
		{name: "asked", gc: scriptedGC{out: []byte(`{"ok":true,"outcome":"asked"}` + "\n")}, outcome: toldAsked},
		{name: "asked with a note", gc: scriptedGC{out: []byte(`{"ok":true,"outcome":"asked","reason":"poke"}`)}, outcome: toldAsked, reason: "poke"},
		{name: "declined", gc: scriptedGC{out: []byte(`{"ok":true,"outcome":"declined","reason":"drained"}`)}, outcome: toldDeclined, reason: "drained"},
		{name: "failed", gc: scriptedGC{
			out: []byte(`{"schema_version":"1","ok":false,"error":{"code":"mail_notify_failed","message":"gc mail notify: reader: asking for the turn failed: history-write: store write failed","exit_code":1}}`),
			err: errors.New("exit status 1"),
		}, failure: `error="gc mail notify: reader: asking for the turn failed: history-write: store write failed"`},
		{name: "failed without an answer", gc: scriptedGC{err: errors.New("exit status 1")}, failure: `notify="exit status 1"`},
		{name: "no answer", gc: scriptedGC{out: []byte("Requested a turn for reader\n")}, failure: "gc answered no result"},
		{name: "another outcome", gc: scriptedGC{out: []byte(`{"ok":true,"outcome":"maybe"}`)}, failure: "maybe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome, reason, err := tell(context.Background(), tc.gc, n)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("err=%v, want one that says %q", err, tc.failure)
				}
				return
			}
			if err != nil || outcome != tc.outcome || reason != tc.reason {
				t.Fatalf("outcome=%q reason=%q err=%v, want %q %q", outcome, reason, err, tc.outcome, tc.reason)
			}
		})
	}
}
