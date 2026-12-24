package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/gastownhall/gascity/internal/session"
)

const (
	answerAsked    = `{"schema_version":"1","ok":true,"command":"mail.notify","action":"notify","outcome":"asked"}`
	answerDeclined = `{"schema_version":"1","ok":true,"command":"mail.notify","action":"notify","outcome":"declined","reason":"budget"}`
	// longAfter outlasts every try a tell gets, however slow each is.
	longAfter = 3 * time.Hour
)

// tellStep is how one gc mail notify ends.
type tellStep func(ctx context.Context) ([]byte, error)

func asked(context.Context) ([]byte, error)    { return []byte(answerAsked), nil }
func declined(context.Context) ([]byte, error) { return []byte(answerDeclined), nil }
func killed(context.Context) ([]byte, error)   { return nil, errors.New("signal: killed") }

// after ends as step does once d has passed, and is killed when its context
// ends first, as a gc child is.
func after(d time.Duration, step tellStep) tellStep {
	return func(ctx context.Context) ([]byte, error) {
		if sleepContext(ctx, d) != nil {
			return killed(ctx)
		}
		return step(ctx)
	}
}

// tellGC plays one step per gc command, the last step again once the script
// runs out, and keeps when each command began and ended.
type tellGC struct {
	script []tellStep

	mu           sync.Mutex
	began, ended []time.Time
	mails        []string
	running      int
	most         int
}

func (g *tellGC) Run(ctx context.Context, args ...string) ([]byte, error) {
	_, id := notifyArgs(args)
	g.mu.Lock()
	step := g.script[min(len(g.began), len(g.script)-1)]
	g.began = append(g.began, time.Now())
	g.mails = append(g.mails, id)
	g.running++
	g.most = max(g.most, g.running)
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.running--
		g.ended = append(g.ended, time.Now())
		g.mu.Unlock()
	}()
	return step(ctx)
}

func (g *tellGC) calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.began)
}

// tellBench is the city alpha with a scripted gc, and hub mailing it.
type tellBench struct {
	t          *testing.T
	hub, alpha *cityFixture
	city       *cityAPI
	rel        *scriptedRelay
	gc         *tellGC
	api        http.RoundTripper
	began      time.Time
}

func newTellBench(t *testing.T, script ...tellStep) *tellBench {
	t.Helper()
	hub, alpha := pair(t)
	// One held read spans the hours these tests run on the fake clock.
	alpha.settings.Wait, alpha.settings.RequestLimit = 2*time.Hour, 3*time.Hour
	city := newCityAPI(t, "alpha", "reader", "second", "third")
	return &tellBench{
		t: t, hub: hub, alpha: alpha, city: city, rel: newScriptedRelay(),
		gc: &tellGC{script: script}, api: city.transport(), began: time.Now(),
	}
}

// mail hands the relay the mail m-<number> to the city's reader.
func (b *tellBench) mail(number int64) {
	b.t.Helper()
	b.mailTo(number, "reader")
}

func (b *tellBench) mailTo(number int64, recipient string) {
	b.t.Helper()
	id := "m-" + strconv.FormatInt(number, 10)
	b.rel.add(number, seal(b.t, b.hub, b.alpha, id, time.Now(), notifyingLetter(recipient)))
}

func (b *tellBench) start() *running {
	b.t.Helper()
	deps := b.alpha.deps(b.rel.transport(), b.api)
	deps.GC = b.gc
	return start(b.t, b.alpha.settings, deps)
}

// lines counts the log lines of one kind.
func (b *tellBench) lines(kind string) int { return len(b.alpha.log.lines(kind + " ")) }

// saved returns the tells the agent holds in its state folder.
func (b *tellBench) saved() []string {
	b.t.Helper()
	files, err := filepath.Glob(filepath.Join(b.alpha.settings.StateDir, "tells", "*.json"))
	if err != nil {
		b.t.Fatal(err)
	}
	return files
}

// want checks how the run told the one mail: gc commands and log lines.
func (b *tellBench) want(calls, told, failed, gaveUp int) {
	b.t.Helper()
	if got := b.gc.calls(); got != calls {
		b.t.Errorf("gc ran %d times, want %d", got, calls)
	}
	for kind, want := range map[string]int{"told": told, "tell-failed": failed, "tell-gave-up": gaveUp} {
		if got := b.lines(kind); got != want {
			b.t.Errorf("%d %s lines, want %d: %q", got, kind, want, b.alpha.log.lines(kind))
		}
	}
	if left := b.saved(); len(left) != 0 {
		b.t.Errorf("tells still saved after the last line: %q", left)
	}
	if b.t.Failed() {
		b.t.FailNow()
	}
}

// The limit of one try is a setting and holds the real gc child: a command
// that needs longer than the limit is killed, one inside it is told.
func TestTellLimitIsASettingAndBoundsTheGCChild(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gc")
	if err := os.WriteFile(gc, []byte("#!/bin/sh\nsleep 0.5\necho '"+answerAsked+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, limit, line string }{
		{"inside the limit", "2m", "told "},
		{"past the limit", "50ms", "tell-failed "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTellBench(t)
			b.alpha.settings.GC = gc
			if err := b.alpha.settings.set("tell-limit", tc.limit); err != nil {
				t.Fatal(err)
			}
			b.mail(1)
			deps := b.alpha.deps(b.rel.transport(), b.api)
			deps.GC = nil
			run := start(t, b.alpha.settings, deps)
			line := b.alpha.log.await(t, tc.line)
			run.stop(t)
			if tc.line == "tell-failed " && !strings.Contains(line, "signal: killed") {
				t.Fatalf("the slow command was not killed at the limit: %q", line)
			}
		})
	}
}

// Without the setting one try may take 120 seconds: a gc that would need 130
// is killed then, and one that needs 100 is told.
func TestTellTakesUpToTwoMinutesByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, after(130*time.Second, asked), after(100*time.Second, asked))
		b.mail(1)
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(2, 1, 1, 0)
		if took := b.gc.ended[0].Sub(b.gc.began[0]); took != 120*time.Second {
			t.Fatalf("the first try was given %s, want 120 s", took)
		}
		if took := b.gc.ended[1].Sub(b.gc.began[1]); took != 100*time.Second {
			t.Fatalf("the second try took %s, want its 100 s", took)
		}
	})
}

// A killed tell is tried again minutes later, and the try that works is
// logged as told. The mail is filed once.
func TestKilledTellIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed, asked)
		b.mail(1)
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(2, 1, 1, 0)
		if pause := b.gc.began[1].Sub(b.gc.ended[0]); pause != 5*time.Minute {
			t.Fatalf("the second try came %s after the first ended, want 5 minutes", pause)
		}
		if posts, inbox := len(b.city.posts()), len(b.city.inbox("reader")); posts != 1 || inbox != 1 {
			t.Fatalf("filed with %d requests into %d mails, want one of each", posts, inbox)
		}
	})
}

// Three failed tries end in one line of their own that names the mail, and
// no fourth try. The tries are spaced so that no window of the wake budget,
// three wakes per peer city, holds all three.
func TestTellThatFailsForGoodSaysSoOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed)
		b.mail(1)
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(3, 0, 3, 1)
		if gap := b.gc.began[2].Sub(b.gc.began[1]); gap < session.MailWakeWindow {
			t.Fatalf("the third try came %s after the second, inside one budget window of %s", gap, session.MailWakeWindow)
		}
		mail := b.city.inbox("reader")[0].ID
		want := `tell-gave-up number=1 id="m-1" from=hub mail=` + mail + " tries=3"
		if got := b.alpha.log.lines("tell-gave-up ")[0]; got != want {
			t.Fatalf("final line %q, want %q", got, want)
		}
		for i, line := range b.alpha.log.lines("tell-failed ") {
			if !strings.Contains(line, " try="+strconv.Itoa(i+1)+" ") || !strings.Contains(line, " mail="+mail+" ") {
				t.Fatalf("line %d of a failed try: %q", i+1, line)
			}
		}
	})
}

// The next mail is filed, and the place passes both, while a tell runs.
func TestSlowTellDoesNotDelayTheNextMail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, after(100*time.Second, asked))
		b.mail(1)
		b.mail(2)
		run := b.start()
		b.rel.recorder.await(t, "the place to pass both", func() bool { return slices.Contains(b.rel.recorder.reads(), 2) })
		if took := time.Since(b.began); took >= 100*time.Second {
			t.Fatalf("the second mail was passed after %s, once the first tell had ended", took)
		}
		if n := len(b.city.inbox("reader")); n != 2 || b.lines("told") != 0 {
			t.Fatalf("%d mails filed with %d told, want both filed before a tell ended", n, b.lines("told"))
		}
		<-time.After(longAfter)
		run.stop(t)
		b.want(2, 2, 0, 0)
	})
}

// A mail that waits for its next try holds up no other mail's tell, and a
// burst of mail never runs more than two gc commands at once.
func TestAtMostTwoTellsRunAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed, after(time.Minute, asked))
		for number := range int64(7) {
			b.mailTo(number+1, []string{"reader", "second", "third"}[number%3])
		}
		run := b.start()
		b.rel.recorder.await(t, "the place to pass all", func() bool { return slices.Contains(b.rel.recorder.reads(), 7) })
		<-time.After(longAfter)
		run.stop(t)
		b.want(8, 7, 1, 0)
		if b.gc.most != 2 {
			t.Fatalf("%d gc commands ran at once, want 2", b.gc.most)
		}
		if first, last := b.gc.began[0], b.gc.ended[6]; last.Sub(first) >= 5*time.Minute {
			t.Fatalf("the six other mails were told %s after the first try, held up by its pause", last.Sub(first))
		}
	})
}

// Two gc commands for one recipient could type into its pane at once, since
// gc's own guard holds only within one process: they run one after the other.
func TestOneRecipientIsToldOneMailAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, after(time.Minute, asked))
		for number := range int64(3) {
			b.mail(number + 1)
		}
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(3, 3, 0, 0)
		if b.gc.most != 1 {
			t.Fatalf("%d gc commands ran at once for one recipient, want 1", b.gc.most)
		}
	})
}

// The tell is saved but the list of seen mail is not: the mail is handed over
// again and passed as seen, and its recipient is told all the same.
func TestMailPassedAsSeenIsStillTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, asked)
		run := b.start()
		b.rel.recorder.await(t, "the first ask", func() bool { return len(b.rel.recorder.reads()) > 0 })
		// A folder in the list's place refuses the write.
		if err := os.Mkdir(filepath.Join(b.alpha.settings.StateDir, seenFile), 0o700); err != nil {
			t.Fatal(err)
		}
		b.mail(1)
		b.rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(b.rel.recorder.reads(), 1) })
		<-time.After(longAfter)
		run.stop(t)
		if b.lines("state-failed") != 1 || b.lines("skip") != 1 {
			t.Fatalf("the mail was not passed as seen after a failed save: %q", b.alpha.log.String())
		}
		b.want(1, 1, 0, 0)
	})
}

// A stop loses no tell, whether it waits for its next try or gc is running
// for it: the next run takes it up without filing the mail again. A try the
// stop cut off is not counted.
func TestOwedTellSurvivesAStop(t *testing.T) {
	hangs := after(time.Hour, asked)
	for _, tc := range []struct {
		name string
		// script is every gc command of both runs, in order.
		script              []tellStep
		cut                 bool // the stop comes during the first try
		calls               int  // of both runs
		told, failed, final int
	}{
		{name: "waiting, then told", script: []tellStep{killed, asked}, calls: 2, told: 1, failed: 1},
		{name: "waiting, then failing", script: []tellStep{killed, killed, killed, asked}, calls: 3, failed: 3, final: 1},
		{name: "cut off, then told", script: []tellStep{hangs, asked}, cut: true, calls: 2, told: 1},
		{name: "cut off, then failing", script: []tellStep{hangs, killed, killed, killed, asked}, cut: true, calls: 4, failed: 3, final: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newTellBench(t, tc.script...)
				b.mail(1)
				first := b.start()
				b.rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(b.rel.recorder.reads(), 1) })
				<-time.After(time.Second)
				first.stop(t)
				if b.gc.calls() != 1 || (b.lines("tell-failed") == 0) != tc.cut {
					t.Fatalf("the first run made %d tries: %q", b.gc.calls(), b.alpha.log.String())
				}
				stopped := time.Now()

				second := b.start()
				<-time.After(longAfter)
				second.stop(t)
				b.want(tc.calls, tc.told, tc.failed, tc.final)
				if posts := len(b.city.posts()); posts != 1 {
					t.Fatalf("the city was asked to file %d times, want once", posts)
				}
				if pause := b.gc.began[1].Sub(stopped); !tc.cut && pause < 4*time.Minute {
					t.Fatalf("the restart cut the pause before the next try to %s", pause)
				}
				if !strings.Contains(b.alpha.log.String(), " tells-waiting count=1\n") {
					t.Fatalf("the second run does not say it took up the tell: %q", b.alpha.log.String())
				}
			})
		})
	}
}

// edit rewrites the one saved tell between two runs, as a crash would have
// left it.
func (b *tellBench) edit(change func(map[string]any)) {
	b.t.Helper()
	files := b.saved()
	if len(files) != 1 {
		b.t.Fatalf("saved tells %q, want one", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		b.t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		b.t.Fatal(err)
	}
	change(fields)
	if raw, err = json.Marshal(fields); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(files[0], raw, 0o600); err != nil {
		b.t.Fatal(err)
	}
}

// An agent that died during a try finds the try counted, so an agent that
// keeps dying does not wake the recipient at every start; when it was the
// last try, the next run writes the final line.
func TestTryCutOffByACrashIsCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed, asked)
		b.gc.script[0] = func(ctx context.Context) ([]byte, error) {
			files := b.saved()
			if len(files) != 1 {
				t.Errorf("gc runs with %d saved tells, want one", len(files))
				return killed(ctx)
			}
			raw, err := os.ReadFile(files[0])
			var saved struct {
				Tries int
				Due   time.Time
			}
			if err = errors.Join(err, json.Unmarshal(raw, &saved)); err != nil || saved.Tries != 1 {
				t.Errorf("gc runs before its try is counted: %s, %v", raw, err)
			}
			if pause := time.Until(saved.Due); pause != 5*time.Minute {
				t.Errorf("after a crash now the next try comes in %s, want 5 minutes", pause)
			}
			return killed(ctx)
		}
		b.mail(1)
		run := b.start()
		<-time.After(time.Minute)
		run.stop(t)
		b.edit(func(fields map[string]any) { fields["tries"] = 3 })
		run = b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(1, 0, 1, 1)
	})
}

// A clock set back between two runs does not hold a tell beyond its pause.
func TestOwedTellOutlivesAClockSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed, asked)
		b.mail(1)
		run := b.start()
		<-time.After(time.Minute)
		run.stop(t)
		b.edit(func(fields map[string]any) { fields["due"] = time.Now().Add(1000 * time.Hour) })
		run = b.start()
		<-time.After(10 * time.Minute)
		run.stop(t)
		b.want(2, 1, 1, 0)
	})
}

// A saved tell that cannot be read ends in the final line too, once, with its
// file for the mail's id, and stops neither the agent nor another tell.
func TestUnreadableSavedTellIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, asked)
		dir := filepath.Join(b.alpha.settings.StateDir, "tells")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		torn := filepath.Join(dir, "torn.json")
		if err := os.WriteFile(torn, []byte(`{"number":`), 0o600); err != nil {
			t.Fatal(err)
		}
		b.mail(1)
		for range 2 {
			run := b.start()
			<-time.After(time.Minute)
			run.stop(t)
		}
		if lines := b.alpha.log.lines("tell-gave-up "); len(lines) != 1 || !strings.Contains(lines[0], "file=torn.json ") {
			t.Fatalf("final lines %q, want one that names the file", lines)
		}
		if raw, err := os.ReadFile(torn + ".unreadable"); err != nil || string(raw) != `{"number":` {
			t.Fatalf("the unreadable file was not kept: %q, %v", raw, err)
		}
		if b.lines("told") != 1 || len(b.saved()) != 0 {
			t.Fatalf("%d told lines and saved tells %q, want the other mail told and none left", b.lines("told"), b.saved())
		}
	})
}

// The place passes a mail only once its tell is saved: while the state folder
// cannot take it the mail stays at the relay, and is filed once and told once
// afterwards.
func TestPlaceWaitsUntilTheTellIsSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, asked)
		run := b.start()
		b.rel.recorder.await(t, "the first ask", func() bool { return len(b.rel.recorder.reads()) > 0 })
		// A file in the folder's place refuses every write, root's too.
		dir := filepath.Join(b.alpha.settings.StateDir, "tells")
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		b.mail(1)
		b.alpha.log.await(t, "state-failed number=1 ")
		if slices.Contains(b.rel.recorder.reads(), 1) || b.lines("filed") != 0 || b.gc.calls() != 0 {
			t.Fatalf("the mail was passed or told before its tell was saved: %q", b.alpha.log.String())
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b.rel.recorder.await(t, "the place to pass the mail", func() bool { return slices.Contains(b.rel.recorder.reads(), 1) })
		<-time.After(longAfter)
		run.stop(t)
		b.want(1, 1, 0, 0)
		if n := len(b.city.messages()); n != 1 {
			t.Fatalf("the city holds %d mails, want one", n)
		}
	})
}

// A decline is the city's answer, not a failure: no second try.
func TestDeclinedTellIsNotTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, declined, asked)
		b.mail(1)
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(1, 0, 0, 0)
		if n := b.lines("declined"); n != 1 {
			t.Fatalf("%d declined lines", n)
		}
	})
}

// A killed gc may have woken the recipient all the same. Once the mail is read
// no further try is made; while the city cannot say, the try is made. A city
// that finds no such mail may have lost its store, so gc is asked all the
// same: only when gc fails too, after an earlier try, was the mail removed.
func TestReadOrRemovedMailIsNotToldAgain(t *testing.T) {
	answers := func(status int, code string) roundTripFunc {
		return func(r *http.Request) (*http.Response, error) { return problem(r, status, code), nil }
	}
	for _, tc := range []struct {
		name                string
		archive             bool
		get                 roundTripFunc // the city's answer for the one mail; nil for its own
		then                tellStep      // every gc command after the killed first one
		calls, told, failed int
		line                string
	}{
		{name: "read", then: asked, calls: 1, told: 1, failed: 1, line: "told number=1 mail=<id> via=read"},
		{name: "archived", archive: true, then: killed, calls: 2, failed: 1, line: `tell-dropped number=1 id="m-1" from=hub mail=<id> reason=removed`},
		{name: "the city lost its store", get: answers(http.StatusNotFound, "mail-not-found"), then: asked, calls: 2, told: 1, failed: 1, line: "told number=1 mail=<id> via=wake-policy"},
		{name: "the API is down", get: func(*http.Request) (*http.Response, error) { return nil, refused() }, then: asked, calls: 2, told: 1, failed: 1, line: "told number=1 mail=<id> via=wake-policy"},
		{name: "the city is not running", get: answers(http.StatusNotFound, "city-not-found"), then: asked, calls: 2, told: 1, failed: 1, line: "told number=1 mail=<id> via=wake-policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newTellBench(t, killed, tc.then)
				answer := b.api
				b.api = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if tc.get != nil && r.Method == http.MethodGet {
						return tc.get(r)
					}
					return answer.RoundTrip(r)
				})
				b.mail(1)
				run := b.start()
				b.alpha.log.await(t, "tell-failed ")
				id := b.city.inbox("reader")[0].ID
				if _, err := b.city.state.mail.Read(id); err != nil {
					t.Fatal(err)
				}
				if tc.archive {
					if err := b.city.state.mail.Archive(id); err != nil {
						t.Fatal(err)
					}
				}
				<-time.After(longAfter)
				run.stop(t)
				b.want(tc.calls, tc.told, tc.failed, 0)
				want := strings.ReplaceAll(tc.line, "<id>", id)
				if kind, _, _ := strings.Cut(want, " "); !slices.Equal(b.alpha.log.lines(kind+" "), []string{want}) {
					t.Fatalf("%s lines %q, want %q", kind, b.alpha.log.lines(kind+" "), want)
				}
			})
		})
	}
}

// A stop while the agent asks the city again for the id of a mail it filed
// keeps the mail at the relay: the next run learns the id and tells the
// recipient, and the city still holds one mail.
func TestStopWhileNamingAFilingLosesNoTell(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, asked)
		b.mail(1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var asks atomic.Int32
		deps := b.alpha.deps(b.rel.transport(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if asks.Add(1) > 1 {
				cancel()
				return nil, context.Canceled
			}
			resp, err := b.api.RoundTrip(r)
			if err == nil {
				resp.Body.Close() //nolint:errcheck // replaced by the cut body
				resp.Body = io.NopCloser(strings.NewReader(`{"id":`))
			}
			return resp, err
		}))
		deps.GC = b.gc
		if err := Run(ctx, b.alpha.settings, deps); err != nil {
			t.Fatal(err)
		}
		if n := len(b.city.messages()); n != 1 || b.gc.calls() != 0 {
			t.Fatalf("the stopped run filed %d mails and ran gc %d times, want one mail and no gc", n, b.gc.calls())
		}
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(1, 1, 0, 0)
		if n := len(b.city.messages()); n != 1 {
			t.Fatalf("the city holds %d mails, want one", n)
		}
	})
}

// A saved tell that one run cannot read, though nothing is wrong with it, is
// made by the next run that can.
func TestSavedTellOutlivesAFailedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, killed, asked)
		b.mail(1)
		restart := func() {
			run := b.start()
			<-time.After(time.Minute)
			run.stop(t)
		}
		restart()
		saved := b.saved()
		if len(saved) != 1 {
			t.Fatalf("saved tells %q, want one", saved)
		}
		// A folder in the file's place fails the read, root's too.
		aside := filepath.Join(t.TempDir(), "tell")
		if err := errors.Join(os.Rename(saved[0], aside), os.Mkdir(saved[0], 0o700)); err != nil {
			t.Fatal(err)
		}
		restart()
		if err := errors.Join(os.Remove(saved[0]), os.Rename(aside, saved[0])); err != nil {
			t.Fatal(err)
		}
		run := b.start()
		<-time.After(longAfter)
		run.stop(t)
		b.want(2, 1, 1, 1)
	})
}

// A mail is in the inbox, and logged as filed, before gc is asked to tell.
func TestMailIsFiledBeforeItsTell(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, nil)
		b.gc.script[0] = func(ctx context.Context) ([]byte, error) {
			if n := len(b.city.inbox("reader")); n != 1 || b.lines("filed") != 1 {
				t.Errorf("gc runs with %d mails in the inbox and %d filed lines", n, b.lines("filed"))
			}
			return asked(ctx)
		}
		b.mail(1)
		run := b.start()
		b.alpha.log.await(t, "told ")
		run.stop(t)
		if id := b.city.inbox("reader")[0].ID; !slices.Equal(b.gc.mails, []string{id}) {
			t.Fatalf("gc was asked for %q, want the filed mail %s", b.gc.mails, id)
		}
	})
}

// No tell is sent, and none is saved, for a mail the city did not file.
func TestUnfiledMailIsNotTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTellBench(t, asked)
		city := newSessionCity(t, "reader")
		b.api = city.transport()
		b.rel.add(1, seal(t, b.hub, b.alpha, "refused", time.Now(), notifyingLetter("nobody")))
		b.rel.add(2, seal(t, b.hub, b.alpha, "too-old", time.Now().Add(-31*24*time.Hour), notifyingLetter("reader")))
		b.rel.add(3, []byte("not an envelope"))
		run := b.start()
		b.rel.recorder.await(t, "the place to pass all three", func() bool { return slices.Contains(b.rel.recorder.reads(), 3) })
		<-time.After(longAfter)
		run.stop(t)
		if n := len(city.messages()); n != 0 {
			t.Fatalf("the city holds %d mails", n)
		}
		b.want(0, 0, 0, 0)
	})
}
