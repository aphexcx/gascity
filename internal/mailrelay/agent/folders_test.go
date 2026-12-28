package agent

import (
	"bytes"
	"context"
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
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/mailrelay/envelope"
)

// setAsideUnsaved puts a sealed copy of m, the relay's first mail, under
// alpha's set-aside folder, as an agent leaves a mail whose files it could not
// save.
func setAsideUnsaved(t *testing.T, hub, alpha *cityFixture, m envelope.Mail) {
	t.Helper()
	dir := filepath.Join(alpha.settings.StateDir, "set-aside")
	if err := os.MkdirAll(dir, privateDirMode); err != nil {
		t.Fatal(err)
	}
	held := heldMail{Owner: placeOwner{City: alpha.settings.City, Relay: alpha.settings.RelayURL}, Accepted: time.Now()}
	held.Delivery.Number = 1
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
	setAsideUnsaved(t, hub, alpha, late)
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
// disk, also when an earlier try saved them. After a filing that may have gone
// through they stay, and the log says so: the city may hold the mail and name
// them, as it does here after a lost answer.
func TestAMailThatEndsUnfiledLeavesNoFiles(t *testing.T) {
	ambiguous := problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")
	unknown := problemWith(http.StatusBadRequest, "invalid-request", detailRecipientNotFound)
	mismatch := problemWith(http.StatusUnprocessableEntity, problemIdempotencyMismatch, "")
	notRunning := problemWith(http.StatusNotFound, "not-found", "")
	unreachable := func(*http.Request) (*http.Response, error) { return nil, refused() }
	storeDown := problemWith(http.StatusServiceUnavailable, "store-unavailable", "")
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
		{name: "refused once the city runs again", first: notRunning, then: unknown},
		{name: "refused once the city's API is up again", first: unreachable, then: unknown},
		{name: "refused after a store failure", first: storeDown, then: unknown, kept: true},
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

// fileAsAnOlderAgent files m in the city as an agent that knows no files
// block does, and hub's agent never learns the answer.
func fileAsAnOlderAgent(t *testing.T, alpha *cityFixture, city *cityAPI, m envelope.Mail) {
	t.Helper()
	older, err := newCityMail(alpha.settings, city.transport())
	if err != nil {
		t.Fatal(err)
	}
	if res := older.file(context.Background(), filingKey("hub", m.ID), "hub", m); res.kind != filingFiled {
		t.Fatalf("the older agent's filing: %+v", res)
	}
}

// wantOneFilingAndOneWake checks that the city holds one mail and that alpha
// asked one turn for it, and called no mail a mismatch.
func wantOneFilingAndOneWake(t *testing.T, alpha *cityFixture, city *cityAPI) {
	t.Helper()
	messages := city.messages()
	if len(messages) != 1 {
		t.Fatalf("the city holds %d mails, want one", len(messages))
	}
	if cmds := alpha.gc.commands(); len(cmds) != 1 || !isWakeRequest(cmds[0], "hub", messages[0].ID) {
		t.Errorf("gc commands %q, want one wake request for %s", cmds, messages[0].ID)
	}
	if lines := alpha.log.lines("fault kind=mismatch"); len(lines) != 0 {
		t.Errorf("a mail the city holds was called a mismatch: %q", lines)
	}
}

// A mail with files that an older agent filed as text, without learning so,
// is that filing and no other: the updated agent finds it, asks its turn and
// keeps no file the filed mail does not name. A city that does not answer when
// it is asked for the older form leaves the mail for a later try. The same goes
// for a mail the older agent set aside.
func TestAMailAnOlderAgentFiledAsTextIsFound(t *testing.T) {
	m := filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{attach("a.txt", []byte("file A"))}))
	m.Notify = true
	for _, tc := range []struct {
		name string
		take func(t *testing.T, hub, alpha *cityFixture, rel *scriptedRelay)
		line string
		// second answers the second filing, the first that asks for the older
		// form; nil leaves it to the city.
		second func(*http.Request) (*http.Response, error)
	}{
		{"delivered again", func(t *testing.T, hub, alpha *cityFixture, rel *scriptedRelay) {
			rel.add(1, seal(t, hub, alpha, "M1", time.Now(), m))
		}, "told ", nil},
		{"delivered again to a city that then falls silent", func(t *testing.T, hub, alpha *cityFixture, rel *scriptedRelay) {
			rel.add(1, seal(t, hub, alpha, "M1", time.Now(), m))
		}, "told ", func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset by peer") }},
		{"delivered again to a city that then knows two such recipients", func(t *testing.T, hub, alpha *cityFixture, rel *scriptedRelay) {
			rel.add(1, seal(t, hub, alpha, "M1", time.Now(), m))
		}, "told ", problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")},
		{"set aside", func(t *testing.T, hub, alpha *cityFixture, _ *scriptedRelay) {
			setAsideUnsaved(t, hub, alpha, m)
		}, "filed-late ", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, alpha := pair(t)
			city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
			fileAsAnOlderAgent(t, alpha, city, m)
			tc.take(t, hub, alpha, rel)
			var filings atomic.Int32
			run := start(t, alpha.settings, alpha.deps(rel.transport(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && filings.Add(1) == 2 && tc.second != nil {
					return tc.second(r)
				}
				return city.transport().RoundTrip(r)
			})))
			awaitAny(t, alpha.log, tc.line, "fault kind=mismatch", "set-aside-retry-failed ")
			if len(alpha.log.lines(tc.line)) == 1 {
				alpha.log.await(t, "told ")
			}
			run.stop(t)
			wantOneFilingAndOneWake(t, alpha, city)
			if left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir)); len(left) != 0 {
				t.Errorf("files no filed mail names are left: %q", left)
			}
			if sealed := sealedCopies(t, alpha); len(sealed) != 0 {
				t.Errorf("sealed copies left of a filed mail: %q", sealed)
			}
		})
	}
}

// A mail filed with its files, whose answer was lost, is found again also
// when its reader has moved a saved file meanwhile, beside one saved under the
// plain name, and the city was down for a while: it is no mismatch, its files
// were not refused, its turn is asked for, and what the reader left in the
// folder stays.
func TestAFiledMailWhoseSavedFileMovedIsFound(t *testing.T) {
	t.Run("the file beside it", func(t *testing.T) { testMovedFile(t, "1/a.txt", "2/file") })
	t.Run("the plain-named file", func(t *testing.T) { testMovedFile(t, "2/file", "1/a.txt") })
}

// testMovedFile has the reader take away the saved file moved, and leave left.
func testMovedFile(t *testing.T, moved, left string) {
	t.Helper()
	refuseCreates(t, syscall.EILSEQ, func(name string) bool { return slices.Contains(refusedNames, name) })
	hub, alpha := pair(t)
	city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
	m := filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{attach("a.txt", []byte("file A")), attach(refusedNames[0], []byte("file B"))}))
	m.Notify = true
	rel.add(1, seal(t, hub, alpha, "M1", time.Now(), m))
	folder := filepath.Join(alpha.settings.StateDir, filesDir, "hub", "M1")
	var tries atomic.Int32
	api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || tries.Add(1) > 3 {
			return city.transport().RoundTrip(r)
		}
		if tries.Load() == 1 {
			if _, err := city.transport().RoundTrip(r); err != nil {
				t.Error(err)
			}
			if err := os.Rename(filepath.Join(folder, moved), filepath.Join(alpha.dir, "taken.txt")); err != nil {
				t.Error(err)
			}
		}
		return nil, errors.New("connection reset by peer")
	})
	run := start(t, alpha.settings, alpha.deps(rel.transport(), api))
	awaitAny(t, alpha.log, "told ", "fault kind=mismatch")
	run.stop(t)
	wantOneFilingAndOneWake(t, alpha, city)
	if refused := alpha.log.lines("files-refused "); len(refused) != 0 {
		t.Errorf("the files of a filed mail were called refused: %q", refused)
	}
	if now := filesUnder(t, folder); !slices.Equal(now, []string{left}) {
		t.Errorf("the mail's folder holds %q, want what the reader left, %s", now, left)
	}
}

// A mail refused for good leaves the files of a set-aside mail under the same
// id, which it found there and used, for that mail's next try.
func TestARefusedMailLeavesTheSetAsideMailsFiles(t *testing.T) {
	hub, alpha := pair(t)
	rel, clock := newScriptedRelay(), newTestClock()
	city := newSessionCity(t, "reader", "twin", "twin")
	late := attach("late.txt", []byte("late file"))
	held := filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{late}))
	held.To = "twin"
	rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), held))
	rel.add(2, seal(t, hub, alpha, "M1", clock.Now(), rivalMail("nobody", late)))
	run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), city.transport())))
	rel.recorder.await(t, "the place to pass both mails", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
	run.stop(t)
	if len(sealedCopies(t, alpha)) != 1 || countDrops(alpha.log, "M1", "refused") != 1 {
		t.Fatalf("want one mail set aside and one refused:\n%s", alpha.log.String())
	}
	if left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir)); !slices.Equal(left, []string{"hub/M1/1/late.txt"}) {
		t.Errorf("files on disk: %q, want the set-aside mail's", left)
	}
}

// A mail that ends without being filed takes only the files it saved with it:
// what somebody changed, added or linked in there between two tries stays,
// whether the last try got as far as looking at the files or not.
func TestAChangedFolderIsNeverRemoved(t *testing.T) {
	carried := attach("a.txt", []byte("file A"))
	for _, change := range []struct {
		name string
		make func(t *testing.T, files string) // files is the state folder's files folder
		left []string
	}{
		{"a file added to it", func(t *testing.T, files string) {
			putFile(t, filepath.Join(files, "hub", "M1"), "notes", []byte("a person's notes"))
		}, []string{"hub/M1/1/a.txt", "hub/M1/notes"}},
		{"its file written over", func(t *testing.T, files string) {
			putFile(t, filepath.Join(files, "hub", "M1", "1"), "a.txt", []byte("edited"))
		}, []string{"hub/M1/1/a.txt"}},
		{"a link in place of the sender's folder", func(t *testing.T, files string) {
			elsewhere := filepath.Join(filepath.Dir(files), "elsewhere")
			if err := os.Rename(filepath.Join(files, "hub"), elsewhere); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(elsewhere, filepath.Join(files, "hub")); err != nil {
				t.Error(err)
			}
		}, []string{"hub"}},
	} {
		for _, end := range []string{"refused", "sender unpinned", "filed without its files"} {
			t.Run(change.name+", "+end, func(t *testing.T) {
				hub, alpha := pair(t)
				city := newCityAPI(t, "alpha", "reader")
				rel, clock := newScriptedRelay(), newTestClock()
				rel.add(1, seal(t, hub, alpha, "M1", clock.Now(), filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{carried}))))
				files := filepath.Join(alpha.settings.StateDir, filesDir)
				var tries atomic.Int32
				api := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if tries.Add(1) > 1 {
						if end == "refused" {
							return problemWith(http.StatusBadRequest, "invalid-request", detailRecipientNotFound)(r)
						}
						return city.transport().RoundTrip(r)
					}
					change.make(t, files)
					if end == "sender unpinned" {
						if err := os.Remove(filepath.Join(alpha.settings.PeersDir, "hub.pub")); err != nil {
							t.Error(err)
						}
					}
					return problemWith(http.StatusBadRequest, "invalid-request", "ambiguous session identifier")(r)
				})
				run := start(t, alpha.settings, clock.use(alpha.deps(rel.transport(), api)))
				rel.recorder.await(t, "the place to pass the mail", func() bool {
					return slices.Contains(rel.recorder.reads(), 1) || clock.elapsed() > 6*time.Minute
				})
				run.stop(t)
				if left := filesUnder(t, files); !slices.Equal(left, change.left) {
					t.Errorf("files on disk: %q, want them as they were: %q", left, change.left)
				}
				if behind := filesUnder(t, filepath.Join(filepath.Dir(files), "elsewhere")); change.left[0] == "hub" && !slices.Equal(behind, []string{"M1/1/a.txt"}) {
					t.Errorf("behind the link: %q, want it as it was", behind)
				}
				// The agent is done with the folder, and says so, once the mail has
				// ended. Behind the link the save fails, and the mail is set aside.
				kept, aside := len(alpha.log.lines("files-kept ")), len(alpha.log.lines("set-aside "))
				if removed := alpha.log.lines("files-removed "); len(removed) != 0 || kept+aside != 1 {
					t.Errorf("logged %q, %d files-kept and %d set-aside lines, want one of the last two", removed, kept, aside)
				}
			})
		}
	}
}

// A folder whose name could not be made durable is not taken as saved by the
// next try either, wherever in the files folder's own path the sync failed:
// the save succeeds only once every sync did. The first try still says which
// files it wrote, so they are logged and do not outlive a mail that is then
// refused.
func TestARetryRepeatsTheSyncThatFailed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a folder of any mode")
	}
	files := []attachment{attach("a.txt", []byte("A"))}
	for _, tc := range []struct{ name, dir string }{{"the sender's folder", "state/files/hub"}, {"the files folder", "state/files"}, {"the state folder", "state"}} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			root, dir := filepath.Join(base, "state", filesDir), filepath.Join(base, tc.dir)
			if err := os.Mkdir(filepath.Join(base, "state"), privateDirMode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, privateDirMode) })
			create := openFile
			t.Cleanup(func() { openFile = create })
			// From the first file on, the folder can be written and not opened,
			// so it cannot be synced.
			openFile = func(path string, flag int, perm fs.FileMode) (*os.File, error) {
				if err := os.Chmod(dir, 0o300); err != nil {
					t.Error(err)
				}
				return create(path, flag, perm)
			}
			if paths, fresh, refusal, err := saveFiles(root, "hub", "M1", files); err == nil || !fresh || refusal != nil || len(paths) != 1 {
				t.Errorf("a save whose folder could not be synced: fresh %v, refusal %+v, %v", fresh, refusal, err)
			}
			if _, fresh, refusal, err := saveFiles(root, "hub", "M1", files); err == nil || fresh || refusal != nil {
				t.Errorf("the retry took the folder unsynced: fresh %v, refusal %+v, %v", fresh, refusal, err)
			}
			if err := os.Chmod(dir, privateDirMode); err != nil {
				t.Fatal(err)
			}
			if paths, fresh, refusal, err := saveFiles(root, "hub", "M1", files); err != nil || fresh || refusal != nil || len(paths) != 1 {
				t.Fatalf("the retry after the disk recovered: %q, fresh %v, refusal %+v, %v", paths, fresh, refusal, err)
			}
		})
	}
}

// A link in place of any folder of a mail's files is never followed: nothing
// is written, removed or taken as saved behind it. A link at the files folder
// or the sender's fails the save, and the mail is tried again; one inside the
// mail's own folder is other content.
func TestAPlantedLinkIsNeverFollowed(t *testing.T) {
	files := []attachment{attach("a.txt", []byte("A"))}
	for _, tc := range []struct {
		name, link string
		conflict   bool
	}{
		{"the files folder", "files", false},
		{"the sender's folder", "files/hub", false},
		{"the mail's folder", "files/hub/M1", true},
		{"a numbered folder", "files/hub/M1/1", true},
		{"a file", "files/hub/M1/1/a.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			root, link := filepath.Join(state, filesDir), filepath.Join(state, tc.link)
			if _, _, refusal, err := saveFiles(root, "hub", "M1", files); err != nil || refusal != nil {
				t.Fatalf("the first save: %+v, %v", refusal, err)
			}
			// What the mail has there moves away, and a link leads to it.
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Rename(link, elsewhere); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, link); err != nil {
				t.Fatal(err)
			}
			before := filesUnder(t, elsewhere)
			_, fresh, refusal, err := saveFiles(root, "hub", "M1", files)
			if conflict := refusal != nil && refusal.code == "conflict"; fresh || conflict != tc.conflict || (err != nil) == tc.conflict {
				t.Errorf("the retry: fresh %v, refusal %+v, %v; want a conflict: %v", fresh, refusal, err, tc.conflict)
			}
			if !tc.conflict {
				// Another mail's save finds the link too.
				if _, fresh, _, err := saveFiles(root, "hub", "M2", files); err == nil || fresh {
					t.Errorf("a new mail was saved through the link: fresh %v, %v", fresh, err)
				}
			}
			if after := filesUnder(t, elsewhere); !slices.Equal(before, after) {
				t.Errorf("behind the link: %q, was %q", after, before)
			}
		})
	}
}

// A mail sent with notify whose files are refused is filed without them and
// still asks its one turn.
func TestAMailWhoseFilesAreRefusedStillAsksItsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
		listHub(alpha, city, "reader")
		bad := attach("bad.bin", []byte{0, 1, 2})
		bad.sum[0]++
		m := filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{bad}))
		m.Notify = true
		rel.add(1, seal(t, hub, alpha, "M1", time.Now(), m))
		run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
		rel.recorder.await(t, "alpha to pass the mail", func() bool { return slices.Contains(rel.recorder.reads(), 1) })
		synctest.Wait()
		run.stop(t)
		if refused := alpha.log.lines("files-refused "); len(refused) != 1 || !strings.Contains(refused[0], "reason=sha256-mismatch") {
			t.Errorf("files-refused log: %q", refused)
		}
		wantOneFilingAndOneWake(t, alpha, city)
		if woken := alpha.gc.wokenRecipients(); !slices.Equal(woken, []string{"reader"}) {
			t.Errorf("woken %q, want only reader", woken)
		}
	})
}

// A run that ends between filing a mail with files and remembering it leaves
// the next one the same mail and the same files: the city holds one mail that
// names one set of files, and its turn is asked once. It holds for a mail
// taken from the relay and for one set aside.
func TestAMailWithFilesOutlivesAStopAfterItsFiling(t *testing.T) {
	files := []attachment{attach("a.txt", []byte("file A")), attach("b.bin", bytes.Repeat([]byte{0, 255}, 700))}
	m := filesMail("M1", carryFiles(bodySentinel, "M1", files))
	m.Notify = true
	for _, road := range []struct {
		name  string
		aside bool
	}{{"delivered", false}, {"set aside", true}} {
		t.Run(road.name+", stopped while asking for the mail's id", func(t *testing.T) {
			hub, alpha := pair(t)
			city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
			takeFiled(t, hub, alpha, rel, m, road.aside)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var asks atomic.Int32
			first := alpha.deps(rel.transport(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if asks.Add(1) > 1 {
					cancel()
					return nil, context.Canceled
				}
				resp, err := city.transport().RoundTrip(r)
				if err == nil {
					resp.Body.Close() //nolint:errcheck // replaced by the cut body
					resp.Body = io.NopCloser(strings.NewReader(`{"id":`))
				}
				return resp, err
			}))
			if err := Run(ctx, alpha.settings, first); err != nil {
				t.Fatal(err)
			}
			wantTheNextRunToFinish(t, alpha, city, rel, files)
		})
		t.Run(road.name+", its tell not saved", func(t *testing.T) {
			hub, alpha := pair(t)
			city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
			takeFiled(t, hub, alpha, rel, m, road.aside)
			tells := filepath.Join(alpha.settings.StateDir, tellsDir)
			var blocked atomic.Bool
			run := start(t, alpha.settings, alpha.deps(rel.transport(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && blocked.CompareAndSwap(false, true) {
					// A file in the folder's place refuses every write.
					if err := os.Remove(tells); err != nil {
						t.Error(err)
					}
					putFile(t, alpha.settings.StateDir, tellsDir, nil)
				}
				return city.transport().RoundTrip(r)
			})))
			awaitAny(t, alpha.log, "state-failed number=1 ", "set-aside-retry-failed ")
			run.stop(t)
			if err := os.Remove(tells); err != nil {
				t.Fatal(err)
			}
			wantTheNextRunToFinish(t, alpha, city, rel, files)
		})
	}
}

// takeFiled gives alpha the mail m from the relay, or as one it set aside.
func takeFiled(t *testing.T, hub, alpha *cityFixture, rel *scriptedRelay, m envelope.Mail, aside bool) {
	t.Helper()
	if aside {
		setAsideUnsaved(t, hub, alpha, m)
		return
	}
	rel.add(1, seal(t, hub, alpha, m.ID, time.Now(), m))
}

// wantTheNextRunToFinish checks that a run stopped with the mail filed and not
// told, and that the next one settles it as the one mail with its files.
func wantTheNextRunToFinish(t *testing.T, alpha *cityFixture, city *cityAPI, rel *scriptedRelay, files []attachment) {
	t.Helper()
	if n, cmds := len(city.messages()), alpha.gc.commands(); n != 1 || len(cmds) != 0 {
		t.Fatalf("the first run filed %d mails and ran gc %q, want one mail and no gc", n, cmds)
	}
	listHub(alpha, city, "reader")
	run := start(t, alpha.settings, alpha.deps(rel.transport(), city.transport()))
	awaitAny(t, alpha.log, "told ", "fault kind=mismatch")
	run.stop(t)
	inbox := city.inbox("reader")
	if len(inbox) != 1 {
		t.Fatalf("the city holds %d mails, want one", len(inbox))
	}
	wantFilesAndOneWake(t, alpha, "reader", inbox[0], files)
	if left := filesUnder(t, filepath.Join(alpha.settings.StateDir, filesDir)); len(left) != len(files) {
		t.Errorf("files on disk: %q, want one set of %d", left, len(files))
	}
	if sealed := sealedCopies(t, alpha); len(sealed) != 0 {
		t.Errorf("sealed copies left of a filed mail: %q", sealed)
	}
}

// A mail the agent refuses to open waits for no other try: a forged one under
// the id of a set-aside mail whose filing hangs is dropped at once, and the
// mail behind it is filed at once.
func TestAForgedMailWaitsForNoTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answerLate := make(chan struct{})
		late := filesMail("M1", carryFiles("late text", "M1", []attachment{attach("contract.pdf", []byte("the contract"))}))
		b := startLate(t, late, func(body string, r *http.Request, city http.RoundTripper) (*http.Response, error) {
			if strings.HasPrefix(body, "late text") {
				<-answerLate
			}
			return city.RoundTrip(r)
		})
		<-time.After(20 * time.Second)
		synctest.Wait() // the hourly try's filing is open at the city
		forger := newCityFixture(t, "hub")
		b.rel.add(2, seal(t, forger, b.alpha, "M1", time.Now(), filesMail("M1", "forged")))
		b.rel.add(3, seal(t, b.hub, b.alpha, "M3", time.Now(), filesMail("M3", bodySentinel)))
		<-time.After(2 * time.Second) // the least time between two asks is one second
		synctest.Wait()
		if dropped, filed := countDrops(b.alpha.log, "M1", "bad-signature"), len(b.city.inbox("reader")); dropped != 1 || filed != 1 {
			t.Errorf("while the late filing hangs: %d forged mails dropped, %d mails filed, want one of each", dropped, filed)
		}
		close(answerLate)
		synctest.Wait()
		b.run.stop(t)
		if n := len(b.city.inbox("reader")); n != 2 {
			t.Errorf("the city holds %d mails, want the late one too", n)
		}
	})
}

// A mail that is refused without its turn removes nothing: one envelope, both
// set aside and still at the relay, loses its sender's pin while the late try
// saves its files. The late filing keeps them.
func TestAMailRefusedWithoutItsTurnRemovesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub, alpha := pair(t)
		alpha.settings.Wait, alpha.settings.RequestLimit = 2*time.Hour, 3*time.Hour
		city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
		setAsideUnsaved(t, hub, alpha, filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{attach("a.txt", []byte("file A"))})))
		var held heldMail
		if _, err := readJSON(filepath.Join(alpha.settings.StateDir, "set-aside", "M1.json"), &held); err != nil {
			t.Fatal(err)
		}
		dropping, posted := make(chan struct{}), make(chan struct{})
		var saves atomic.Int32
		create := openFile
		t.Cleanup(func() { openFile = create })
		// The late try waits in its save until the loop is dropping the mail.
		openFile = func(path string, flag int, perm fs.FileMode) (*os.File, error) {
			if saves.Add(1) == 1 {
				if err := os.Remove(filepath.Join(alpha.settings.PeersDir, "hub.pub")); err != nil {
					t.Error(err)
				}
				rel.add(1, held.Delivery.Envelope)
				<-dropping
			}
			return create(path, flag, perm)
		}
		deps := alpha.deps(rel.transport(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				close(posted)
				<-time.After(time.Second) // the loop ends its drop
			}
			return city.transport().RoundTrip(r)
		}))
		deps.Sleep = nil
		// The drop looks at the clock once after its log line, before it is
		// done, and waits there until the late filing is open.
		var waited atomic.Bool
		deps.Now = func() time.Time {
			if len(alpha.log.lines("drop number=1 ")) == 1 && waited.CompareAndSwap(false, true) {
				close(dropping)
				<-posted
			}
			return time.Now()
		}
		run := start(t, alpha.settings, deps)
		<-time.After(time.Minute)
		synctest.Wait()
		run.stop(t)
		if late := len(alpha.log.lines("filed-late ")); late != 1 || !waited.Load() || len(city.inbox("reader")) != 1 {
			t.Fatalf("%d mails filed late, want the set-aside one:\n%s", late, alpha.log.String())
		}
		wantFiledFilesWhole(t, alpha, city)
	})
}

// pipeListener hands a server the far ends of in-memory connections.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

// dial opens a connection to the server, as an HTTP transport asks for one.
func (l *pipeListener) dial(context.Context, string, string) (net.Conn, error) {
	near, far := net.Pipe()
	select {
	case l.conns <- far:
		return near, nil
	case <-l.closed:
		return nil, refused()
	}
}

// A filing whose connection breaks is not sent again behind the agent's back:
// the city may have filed the mail, and only the agent knows that it then must
// not take a refusal of the second request for the mail's end. The mail stays
// whole although its recipient is gone by then.
func TestAFilingIsSentOncePerTry(t *testing.T) {
	hub, alpha := pair(t)
	city, rel := newCityAPI(t, "alpha", "reader"), newScriptedRelay()
	var filings atomic.Int32
	listener := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			city.handler.ServeHTTP(w, r)
			return
		}
		switch filings.Add(1) {
		case 1: // M0, which leaves a connection to use again
			city.handler.ServeHTTP(w, r)
		case 2: // M1 is filed, and the connection breaks before the answer
			city.handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"code":"invalid-request","status":400,"title":"problem","detail":%q}`, detailRecipientNotFound)
		}
	})}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	transport := &http.Transport{DialContext: listener.dial}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the server ended with %v", err)
		}
	})
	rel.add(1, seal(t, hub, alpha, "M0", time.Now(), letter("reader")))
	rel.add(2, seal(t, hub, alpha, "M1", time.Now(), filesMail("M1", carryFiles(bodySentinel, "M1", []attachment{attach("a.txt", []byte("file A"))}))))
	run := start(t, alpha.settings, alpha.deps(rel.transport(), transport))
	rel.recorder.await(t, "the place to pass both mails", func() bool { return slices.Contains(rel.recorder.reads(), 2) })
	run.stop(t)
	if failed := alpha.log.lines("file-failed number=2 "); len(failed) != 1 || len(city.messages()) != 2 {
		t.Errorf("the broken filing was logged as %q, and the city holds %d mails, want one failure and both mails", failed, len(city.messages()))
	}
	wantFiledFilesWhole(t, alpha, city)
}
