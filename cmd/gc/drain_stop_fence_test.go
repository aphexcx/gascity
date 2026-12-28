package main

import (
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/mail"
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
