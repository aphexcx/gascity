package main

import (
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/mail"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

const fencedLogLine = "cannot end it"

// newFencedDrainEnv is a wedged, agent-acknowledged row whose running pane holds
// another instance token, with a mailbox for the city's recipient.
func newFencedDrainEnv(t *testing.T) (*escalationEnv, *mail.Fake) {
	t.Helper()
	e := newEscalationEnv(t)
	mustSetMeta(t, e.sp, e.name, "GC_INSTANCE_TOKEN", "tok-replacement")
	mustSetMeta(t, e.sp, e.name, "GC_SESSION_ID", e.bead.ID)
	box := mail.NewFake()
	e.alert = cityAlert{mail: box, to: "overseer"}
	return e, box
}

func (e *escalationEnv) assertLeftAlone() {
	e.t.Helper()
	for _, call := range e.sp.SnapshotCalls() {
		switch call.Method {
		case "Stop", "TerminateRuntime", "Nudge":
			e.t.Errorf("%s reached a runtime that holds another instance token", call.Method)
		}
	}
	if !e.sp.IsRunning(e.name) || e.status() == "closed" {
		e.t.Error("an old drain ended a session that may have been replaced")
	}
}

// The incident in small: hundreds of passes over one such row. It is said once
// in the log and once to the city, also by the next controller.
func TestFencedDrainIsReportedOnce(t *testing.T) {
	e, box := newFencedDrainEnv(t)

	for range 50 {
		e.finalize()
		e.clk.Time = e.clk.Time.Add(40 * time.Second)
	}

	if got := strings.Count(e.out.String(), "\n"); got != 1 || !strings.Contains(e.out.String(), fencedLogLine) {
		t.Errorf("log lines = %d, want the one report:\n%s", got, e.out.String())
	}
	sent := box.Messages()
	if len(sent) != 1 || sent[0].To != "overseer" {
		t.Fatalf("mails = %+v, want one to the city's recipient", sent)
	}
	for _, want := range []string{e.bead.ID, e.name, "Acknowledged by an agent: yes", "gc session close " + e.bead.ID} {
		if !strings.Contains(sent[0].Body, want) {
			t.Errorf("the mail does not contain %q:\n%s", want, sent[0].Body)
		}
	}
	for _, token := range []string{"tok-a", "tok-replacement"} {
		if strings.Contains(sent[0].Body+e.out.String(), token) {
			t.Errorf("the report carries the token %q itself", token)
		}
	}
	e.assertLeftAlone()
}

func TestFencedDrainIsReportedAgainWhenTheTokensChange(t *testing.T) {
	e, box := newFencedDrainEnv(t)
	e.finalize()
	mustSetMeta(t, e.sp, e.name, "GC_INSTANCE_TOKEN", "tok-next-replacement")
	e.finalize()
	e.finalize()

	if got := strings.Count(e.out.String(), fencedLogLine); got != 2 {
		t.Errorf("reports = %d, want one for each pair of tokens", got)
	}
	if got := len(box.Messages()); got != 2 {
		t.Errorf("mails = %d, want 2", got)
	}
	e.assertLeftAlone()
}

func TestFencedDrainMailIsTriedAgainWhenItCouldNotBeSent(t *testing.T) {
	e, box := newFencedDrainEnv(t)
	e.alert.mail = mail.NewFailFake()
	for range 5 {
		e.finalize()
		e.clk.Time = e.clk.Time.Add(time.Minute)
	}
	if got := strings.Count(e.out.String(), "mail provider unavailable"); got != 1 {
		t.Errorf("failed tries = %d within five minutes, want 1:\n%s", got, e.out.String())
	}

	e.alert.mail = box
	e.clk.Time = e.clk.Time.Add(drainFencedMailRetry)
	e.finalize()
	e.finalize()
	if got := len(box.Messages()); got != 1 {
		t.Errorf("mails = %d, want the one that could not be sent before", got)
	}
	if got := strings.Count(e.out.String(), fencedLogLine); got != 1 {
		t.Errorf("reports = %d, want 1", got)
	}
}

func TestFencedDrainWithNobodyToTellSaysSo(t *testing.T) {
	e, _ := newFencedDrainEnv(t)
	e.alert = cityAlert{}
	e.finalize()
	e.finalize()
	if got := strings.Count(e.out.String(), "park_alert_to is unset"); got != 1 {
		t.Errorf("the log says %d times that nobody is told, want once:\n%s", got, e.out.String())
	}
}

// Without a durable record every pass would report it again.
func TestFencedDrainIsNotMailedWhenTheReportCannotBeKept(t *testing.T) {
	e, box := newFencedDrainEnv(t)
	broken := readOnlyMetadataStore{Store: e.store}
	if !drainStopFenced(e.sp, broken, e.info(), e.name, e.alert, e.clk, e.out) {
		t.Fatal("the fence does not hold")
	}
	if got := len(box.Messages()); got != 0 {
		t.Errorf("mails = %d, want 0", got)
	}
	if !strings.Contains(e.out.String(), "recording it on the row") {
		t.Errorf("the failed write is not in the log: %s", e.out.String())
	}
}

// A name that another session's runtime has taken since is said as such. Closing
// the old session stops whatever runs under its name, so the reader is warned
// first, and told when it is right all the same.
func TestFencedDrainNamesTheSessionThatHoldsTheName(t *testing.T) {
	e, box := newFencedDrainEnv(t)
	mustSetMeta(t, e.sp, e.name, "GC_SESSION_ID", "gc-successor")
	e.finalize()
	sent := box.Messages()
	if len(sent) != 1 || !strings.Contains(sent[0].Body, "names session gc-successor as its own") {
		t.Fatalf("mails = %+v, want one that names the successor", sent)
	}
	for where, text := range map[string]string{"mail": sent[0].Body, "log": e.out.String()} {
		if strings.Contains(text, "If its work is done, end it") {
			t.Errorf("the %s tells its reader to stop the successor:\n%s", where, text)
		}
		if !strings.Contains(text, "While session gc-successor is open, do not close this one by hand") ||
			!strings.Contains(text, "If it is closed or gone and the work here is done, end this one: gc session close "+e.bead.ID) {
			t.Errorf("the %s does not say when the close is right:\n%s", where, text)
		}
	}
}

// A close stops whatever runs under the session's name. It is advised only when
// the runtime says whose it is, and never before the advice to look.
func TestFencedDrainAdvisesACloseOnlyOfAKnownRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, owner string // owner "" leaves the runtime without a session id
		unreadable  bool
		advised     bool
	}{
		{name: "the runtime names this session", owner: "this session", advised: true},
		{name: "the runtime names another session", owner: "gc-successor", advised: true},
		{name: "the runtime names no session"},
		{name: "the owner cannot be read", owner: "gc-successor", unreadable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, box := newFencedDrainEnv(t)
			owner := tc.owner
			if owner == "this session" {
				owner = e.bead.ID
			}
			mustSetMeta(t, e.sp, e.name, "GC_SESSION_ID", owner)
			sp := &paneEnvProvider{Fake: e.sp, unreadable: map[string]bool{"GC_SESSION_ID": tc.unreadable}}
			if !drainStopFenced(sp, e.store, e.info(), e.name, e.alert, e.clk, e.out) {
				t.Fatal("setup: the fence does not hold")
			}

			sent := box.Messages()
			if len(sent) != 1 || strings.Count(e.out.String(), fencedLogLine) != 1 {
				t.Fatalf("setup: mails = %+v, log = %q; want one report", sent, e.out.String())
			}
			for where, text := range map[string]string{"mail": sent[0].Body, "log": e.out.String()} {
				look := strings.Index(text, "gc session peek "+e.bead.ID)
				end := strings.Index(text, "gc session close")
				if look < 0 {
					t.Errorf("the %s does not say where to look:\n%s", where, text)
				}
				if tc.advised && end < 0 {
					t.Errorf("the %s does not say how to end the session:\n%s", where, text)
				}
				if !tc.advised && end >= 0 {
					t.Errorf("the %s advises a close although nobody knows whose runtime it stops:\n%s", where, text)
				}
				if end >= 0 && look > end {
					t.Errorf("the %s says how to end the session before it says to look:\n%s", where, text)
				}
			}
		})
	}
}

// newWarmFloorSeat is the one warm member of a pool with a floor of one, after
// its work was closed and its drain acknowledged from its own pane. A split seat
// holds another token in its row than in its pane, as the old build left it. An
// unwanted seat goes through the pass's other drain-ack branch.
func newWarmFloorSeat(t *testing.T, split, wanted bool) (*incarnationEnv, *mail.Fake) {
	t.Helper()
	e := newIncarnationEnv(t)
	e.cfg.Agents[0].MinActiveSessions = intPtr(1)
	box := mail.NewFake()
	e.startOptions = append(e.startOptions, withWorkStartFailurePolicy(newWorkStartFailurePolicy(e.cfg, e.store, nil, box, "overseer")))
	e.pass()
	if !e.pane.IsRunning(incarnationWorker) || e.rowMeta("instance_token") != e.paneMeta("GC_INSTANCE_TOKEN") {
		t.Fatalf("setup: the seat did not start; log: %s", e.log.String())
	}
	if e.rowMeta("pending_create_started_at") != "" || e.rowMeta("pending_create_claim") == "true" {
		t.Fatal("setup: the seat still carries the mark of its start")
	}
	if split {
		if err := e.store.SetMetadataBatch(e.id, map[string]string{
			"instance_token": "tok-of-a-later-wake",
			"drain_at":       "2026-01-02T03:04:05Z", // of an earlier drain; a wake leaves it on the row
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !wanted {
		delete(e.desiredState, incarnationWorker)
	}
	e.finishAndAcknowledge()
	return e, box
}

// assertKeptWarm checks what the floor promises: the seat runs on, its
// acknowledgement is taken back, and it is not on its way out.
func (e *incarnationEnv) assertKeptWarm() {
	e.t.Helper()
	acked, err := e.dops.isDrainAcked(incarnationWorker)
	if err != nil || acked {
		e.t.Errorf("acknowledged = %v (%v), want it canceled for the floor", acked, err)
	}
	if !e.pane.IsRunning(incarnationWorker) || e.sp.CountCalls("Stop", incarnationWorker) != 0 {
		e.t.Error("the floor seat was stopped")
	}
	row := e.row()
	switch state := sessionpkg.State(row.Metadata["state"]); {
	case row.Status == "closed":
		e.t.Error("the floor seat's row was closed")
	case state != sessionpkg.StateActive && state != sessionpkg.StateAwake:
		e.t.Errorf("state = %q, want the floor seat awake", state)
	}
}

func (e *incarnationEnv) acknowledgeAgain() {
	e.t.Helper()
	if err := e.dops.setDrainAck(incarnationWorker); err != nil {
		e.t.Fatalf("setDrainAck: %v", err)
	}
}

func (e *incarnationEnv) assertReportedOnce(box *mail.Fake) {
	e.t.Helper()
	if got := strings.Count(e.log.String(), fencedLogLine); got != 1 {
		e.t.Errorf("reports in the log = %d, want 1; log:\n%s", got, e.log.String())
	}
	sent := box.Messages()
	if len(sent) != 1 || sent[0].To != "overseer" {
		e.t.Fatalf("mails = %+v, want one to the city's recipient", sent)
	}
	for _, want := range []string{e.id, "Acknowledged by an agent: yes", "Draining since: not recorded"} {
		if !strings.Contains(sent[0].Body, want) {
			e.t.Errorf("the mail does not contain %q:\n%s", want, sent[0].Body)
		}
	}
}

// The floor takes the acknowledgement of its last warm seat back before the seat
// is ever stop-pending. A seat that no drain can end is reported all the same,
// once, in both branches that do so.
func TestSplitSeatAtThePoolFloorIsReportedWhenItAcknowledges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wanted bool
	}{
		{name: "wanted seat", wanted: true},
		{name: "unwanted seat", wanted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, box := newWarmFloorSeat(t, true, tc.wanted)

			e.pass()
			e.assertKeptWarm()
			e.assertReportedOnce(box)

			for range 2 {
				e.acknowledgeAgain()
				e.pass()
				e.assertKeptWarm()
			}
			if got := strings.Count(e.log.String(), "(min_active_sessions floor)"); got != 3 {
				t.Fatalf("cancels for the floor = %d, want 3; log:\n%s", got, e.log.String())
			}
			for range 2 {
				e.finalize()
				e.pass()
			}
			e.assertReportedOnce(box)
		})
	}
}

// While a start of the seat runs, and in a pass that read its rows before that
// start ended, the row can name a token the start has settled since. That is no
// difference to tell a person about.
func TestSeatAtThePoolFloorIsNotReportedWhileItsStartRuns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wanted bool
	}{
		{name: "wanted seat", wanted: true},
		{name: "unwanted seat", wanted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, box := newWarmFloorSeat(t, true, tc.wanted)
			starts := &asyncStartTracker{}
			ended := starts.holdStart(e.id)
			e.startOptions = append(e.startOptions, withAsyncStartTracker(starts), withRowsReadAt(time.Now()))
			assertNotReported := func(when string) {
				t.Helper()
				e.assertKeptWarm()
				if got := len(box.Messages()); got != 0 || strings.Contains(e.log.String(), fencedLogLine) {
					t.Errorf("%s: mails = %d, want none; log:\n%s", when, got, e.log.String())
				}
			}

			e.pass()
			assertNotReported("while the start runs")

			ended()
			e.acknowledgeAgain()
			e.pass()
			assertNotReported("rows from before the start ended")

			e.startOptions = append(e.startOptions, withRowsReadAt(time.Time{}))
			e.acknowledgeAgain()
			e.pass()
			e.assertKeptWarm()
			e.assertReportedOnce(box)
		})
	}
}

// A healthy seat at the floor is kept warm without a word to anybody.
func TestHealthySeatAtThePoolFloorIsNotReported(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wanted bool
	}{
		{name: "wanted seat", wanted: true},
		{name: "unwanted seat", wanted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, box := newWarmFloorSeat(t, false, tc.wanted)
			e.pass()
			e.assertKeptWarm()
			e.finalize()
			e.pass()

			if got := strings.Count(e.log.String(), "(min_active_sessions floor)"); got != 1 {
				t.Fatalf("cancels for the floor = %d, want 1; log:\n%s", got, e.log.String())
			}
			if strings.Contains(e.log.String(), fencedLogLine) || len(box.Messages()) != 0 || e.rowMeta(drainFencedKey) != "" {
				t.Errorf("mails = %+v, log = %q; want a healthy seat reported to nobody", box.Messages(), e.log.String())
			}
		})
	}
}
