package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// setAsideUnsaved puts a sealed copy of m under alpha's set-aside folder, as
// an agent leaves a mail whose files it could not save.
func setAsideUnsaved(t *testing.T, hub, alpha *cityFixture, number int64, m envelope.Mail) {
	t.Helper()
	dir := filepath.Join(alpha.settings.StateDir, "set-aside")
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	held := heldMail{Owner: placeOwner{City: alpha.settings.City, Relay: alpha.settings.RelayURL}, Accepted: time.Now()}
	held.Delivery.Number = number
	held.Delivery.Envelope = seal(t, hub, alpha, m.ID, time.Now(), m)
	if err := writeJSON(filepath.Join(dir, m.ID+".json"), held); err != nil {
		t.Fatal(err)
	}
}

// postedBody reads the body text of a filing request and leaves the request
// readable for the city.
func postedBody(t *testing.T, r *http.Request) string {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return ""
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))
	var req struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		t.Error(err)
	}
	return req.Body
}

// wantFiledFilesWhole checks that every mail alpha filed for reader names
// only files that are on disk with the bytes they were sent with, and that
// none of them says its files were refused.
func wantFiledFilesWhole(t *testing.T, alpha *cityFixture, city *cityAPI) {
	t.Helper()
	for _, m := range city.inbox("reader") {
		if strings.Contains(m.Body, "refused this mail's files") {
			t.Errorf("a mail was filed with its files refused: %q", m.Body)
		}
		for _, f := range savedFiles(t, m.Body) {
			if data, err := os.ReadFile(f.path); err != nil || sha256Hex(data) != f.sha256 {
				rel, _ := filepath.Rel(alpha.settings.StateDir, f.path)
				t.Errorf("a filed mail names %s, which holds %q: %v", rel, data, err)
			}
		}
	}
}

// lateBench is the city alpha with one mail set aside because its files could
// not be saved, ten seconds before the hourly retry takes it up again.
type lateBench struct {
	hub, alpha *cityFixture
	city       *cityAPI
	rel        *scriptedRelay
	run        *running
}

// startLate runs alpha until ten seconds before the hour. Every filing goes
// through file, which gets the body it carries and the city's own route.
func startLate(t *testing.T, late envelope.Mail, file func(body string, r *http.Request, city http.RoundTripper) (*http.Response, error)) *lateBench {
	t.Helper()
	hub, alpha := pair(t)
	// One held read spans the hours until the set-aside retries.
	alpha.settings.Wait, alpha.settings.RequestLimit = 6*time.Hour, 7*time.Hour
	setAsideUnsaved(t, hub, alpha, 1, late)
	// A plain file where the files folder belongs fails the try at the start,
	// so the next one comes an hour later.
	blocker := putFile(t, alpha.settings.StateDir, filesDir, []byte("not a folder"))
	b := &lateBench{hub: hub, alpha: alpha, city: newSessionCity(t, "reader").cityAPI, rel: newScriptedRelay()}
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			return b.city.transport().RoundTrip(r)
		}
		return file(postedBody(t, r), r, b.city.transport())
	})
	deps := alpha.deps(b.rel.transport(), api)
	deps.Sleep = nil
	b.run = start(t, alpha.settings, deps)
	alpha.log.await(t, "set-aside-retry-failed ")
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	<-time.After(time.Hour - 10*time.Second)
	return b
}

// rivalText starts the body of the mail that meets the set-aside one.
const rivalText = "rival text"

// rivalMail is another mail of the same sender under the id M1.
func rivalMail(to string, f attachment) envelope.Mail {
	m := filesMail("M1", carryFiles(rivalText, "M1", []attachment{f}))
	m.To = to
	return m
}

// A mail set aside because its files could not be saved is tried again beside
// the delivery loop. While that try runs, the same sender's other mail under
// the same id is being filed: neither takes, deletes or refuses the other's
// files. Every filed mail names files that are there with their bytes, and
// the set-aside mail is filed or its sealed copy kept.
func TestALateFilingAndASameIDDeliveryKeepTheirOwnFiles(t *testing.T) {
	contract := attach("contract.pdf", []byte("the contract"))
	for _, tc := range []struct {
		name  string
		rival envelope.Mail
		// lateFirst has the city answer the late filing before the rival's.
		lateFirst bool
	}{
		{"the same file to an address the city refuses", rivalMail("nobody", contract), false},
		{"the same file under another text", rivalMail("reader", contract), true},
		{"another file to an address the city refuses", rivalMail("nobody", attach("decoy.txt", []byte("a decoy"))), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				answerLate, answerRival := make(chan struct{}), make(chan struct{})
				late := filesMail("M1", carryFiles("late text", "M1", []attachment{contract}))
				b := startLate(t, late, func(body string, r *http.Request, city http.RoundTripper) (*http.Response, error) {
					if strings.HasPrefix(body, rivalText) {
						<-answerRival
					} else {
						<-answerLate
					}
					return city.RoundTrip(r)
				})
				b.rel.add(2, seal(t, b.hub, b.alpha, "M1", time.Now(), tc.rival))
				synctest.Wait() // the rival's filing is open at the city
				if n := len(b.alpha.log.lines("saved ")); n != 1 {
					t.Fatalf("logged %d saved files before the late try, want the rival's: %q", n, b.alpha.log.String())
				}
				<-time.After(20 * time.Second)
				synctest.Wait() // the hourly try has begun
				first, second := answerRival, answerLate
				if tc.lateFirst {
					first, second = second, first
				}
				close(first)
				synctest.Wait()
				close(second)
				<-time.After(time.Minute)
				synctest.Wait()
				b.run.stop(t)

				wantFiledFilesWhole(t, b.alpha, b.city)
				filedLate := len(b.alpha.log.lines("filed-late ")) == 1
				if kept := len(sealedCopies(t, b.alpha)) == 1; filedLate == kept {
					t.Errorf("the set-aside mail was filed: %v, its sealed copy kept: %v; want one of them", filedLate, kept)
				}
				if filed := len(b.city.inbox("reader")); filed != 1 {
					t.Errorf("the city holds %d mails under one id, want one", filed)
				}
				if t.Failed() {
					t.Logf("log:\n%s", b.alpha.log.String())
				}
			})
		})
	}
}

// The files of a mail that is held between two tries refuse no set-aside mail
// under the same id: that one waits with its sealed copy, and is filed with
// its own file once the other has ended.
func TestALateFilingWaitsForAnUnsettledMailUnderItsID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		contract := attach("contract.pdf", []byte("the contract"))
		var refuse atomic.Bool
		late := filesMail("M1", carryFiles("late text", "M1", []attachment{contract}))
		b := startLate(t, late, func(body string, r *http.Request, city http.RoundTripper) (*http.Response, error) {
			switch {
			case !strings.HasPrefix(body, rivalText):
				return city.RoundTrip(r)
			case refuse.Load():
				return problemWith(http.StatusBadRequest, "invalid-request", detailRecipientNotFound)(r)
			}
			return problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")(r)
		})
		b.rel.add(2, seal(t, b.hub, b.alpha, "M1", time.Now(), rivalMail("twin", attach("decoy.txt", []byte("a decoy")))))
		<-time.After(time.Minute) // the hourly try comes while the rival is held
		synctest.Wait()
		if filed, sealed := len(b.city.inbox("reader")), len(sealedCopies(t, b.alpha)); filed != 0 || sealed != 1 {
			t.Fatalf("filed %d mails and kept %d sealed copies while the rival was held, want the sealed copy only:\n%s", filed, sealed, b.alpha.log.String())
		}
		refuse.Store(true)
		<-time.After(time.Hour)
		synctest.Wait()
		b.run.stop(t)
		inbox := b.city.inbox("reader")
		if len(inbox) != 1 || len(savedFiles(t, inbox[0].Body)) != 1 || len(sealedCopies(t, b.alpha)) != 0 {
			t.Fatalf("filed %d mails, want the set-aside one with its file:\n%s", len(inbox), b.alpha.log.String())
		}
		wantFiledFilesWhole(t, b.alpha, b.city)
	})
}

// A mail with files that ends without being filed leaves none of them on
// disk, also when an earlier try saved them. After a filing whose answer was
// lost they stay, and the log says so: the city may hold the mail and name
// them, as it does here.
func TestAMailThatEndsUnfiledLeavesNoFiles(t *testing.T) {
	ambiguous := problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")
	unknown := problemWith(http.StatusBadRequest, "invalid-request", detailRecipientNotFound)
	mismatch := problemWith(http.StatusUnprocessableEntity, problemIdempotencyMismatch, "")
	for _, tc := range []struct {
		name string
		// first answers the first filing, then every later one; a nil first
		// loses the answer of a mail the city filed.
		first, then func(*http.Request) (*http.Response, error)
		unpin       bool // the sender's pin goes after the first try
		kept        bool
	}{
		{name: "refused at a later try", first: ambiguous, then: unknown},
		{name: "another mail filed under the id", first: ambiguous, then: mismatch},
		{name: "the sender no longer pinned", first: ambiguous, then: ambiguous, unpin: true},
		{name: "refused after a lost answer", then: unknown, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, alpha := pair(t)
			rel, clock := newScriptedRelay(), newTestClock()
			city := newCityAPI(t, "alpha", "reader")
			carried := attach("a.txt", []byte("file A"))
			rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{carried}))))
			var tries atomic.Int32
			api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tries.Add(1) > 1 {
					return tc.then(r)
				}
				if tc.unpin {
					if err := os.Remove(filepath.Join(alpha.settings.PeersDir, "hub.pub")); err != nil {
						t.Error(err)
					}
				}
				if tc.first != nil {
					return tc.first(r)
				}
				if _, err := city.transport().RoundTrip(r); err != nil {
					t.Error(err)
				}
				return nil, errors.New("connection reset by peer")
			})
			run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), api)))
			rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
			run.stop(t)

			left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir))
			said := len(alpha.log.lines("files-kept "))
			if tc.kept != (len(left) == 1) || tc.kept != (said == 1) {
				t.Fatalf("files left: %q, files-kept lines: %d, want them kept: %v\n%s", left, said, tc.kept, alpha.log.String())
			}
			wantFiledFilesWhole(t, alpha, city)
		})
	}
}
