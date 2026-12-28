package workspacesvc

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// patrol is the time between two passes in these tests.
const patrol = time.Minute

// outageCity has one service, "chat", whose starts fail while startErr is set.
// The test sets the clock that the passes read.
type outageCity struct {
	t        *testing.T
	mgr      *Manager
	rt       *testRuntime
	log      bytes.Buffer
	now      time.Time
	startErr error
	inst     *testInstance
}

func newOutageCity(t *testing.T, startErr error) *outageCity {
	t.Helper()
	c := &outageCity{t: t, now: time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC), startErr: startErr}
	c.rt = &testRuntime{
		cityPath: t.TempDir(),
		cityName: "test-city",
		cfg:      &config.City{Services: []config.Service{{Name: "chat", Kind: "proxy_process"}}},
		logTo:    &c.log, // the alarm has to reach the runtime's log, not only the process's
	}
	c.mgr = NewManager(c.rt)
	c.mgr.startProxyProcess = func(context.Context, RuntimeContext, config.Service, Status) (Instance, error) {
		if c.startErr != nil {
			return nil, c.startErr
		}
		c.inst = &testInstance{status: Status{State: "ready", LocalState: "ready"}}
		return c.inst, nil
	}
	c.reload()
	return c
}

func (c *outageCity) reload() {
	c.t.Helper()
	if err := c.mgr.Reload(); err != nil {
		c.t.Fatalf("Reload: %v", err)
	}
	if c.startErr != nil {
		// Reload sets the next try by the real clock. These tests set theirs.
		c.mgr.entries["chat"].nextConstructionRetry = time.Time{}
	}
}

// passAfter runs one pass, d after the last one.
func (c *outageCity) passAfter(d time.Duration) {
	c.now = c.now.Add(d)
	c.mgr.Tick(c.t.Context(), c.now)
}

// passes runs the passes of the next d.
func (c *outageCity) passes(d time.Duration) {
	for end := c.now.Add(d); c.now.Before(end); {
		c.passAfter(patrol)
	}
}

func (c *outageCity) wantAlarms(want int, when string) {
	c.t.Helper()
	if got := len(c.rt.alarms); got != want {
		c.t.Fatalf("%s: %d alarms, want %d: %+v", when, got, want, c.rt.alarms)
	}
	if got := strings.Count(c.log.String(), "ALARM"); got != want {
		c.t.Fatalf("%s: %d alarms in the log, want %d:\n%s", when, got, want, c.log.String())
	}
}

func (c *outageCity) reason() string {
	status, _ := c.mgr.Get("chat")
	return status.Reason
}

func TestAServiceThatDoesNotStartRaisesOneAlarm(t *testing.T) {
	bind := errors.New("socket directory /tmp/x is missing: process exited")
	c := newOutageCity(t, bind)
	since := c.now.Add(patrol)

	c.passes(serviceAlarmAfter) // the last of these is a pass short of the limit
	c.wantAlarms(0, "before the limit")
	if got := c.reason(); got != bind.Error() {
		t.Errorf("reason before the limit = %q, want %q", got, bind)
	}

	c.passes(patrol)
	c.wantAlarms(1, "at the limit")
	if want := (Alarm{ServiceName: "chat", Since: since, Reason: bind.Error()}); c.rt.alarms[0] != want {
		t.Errorf("alarm = %+v, want %+v", c.rt.alarms[0], want)
	}
	shown := "not ready since 2026-01-02T03:01:00Z: " + bind.Error()
	if got := c.reason(); got != shown {
		t.Errorf("reason = %q, want %q", got, shown)
	}
	if got := c.mgr.List()[0].Reason; got != shown {
		t.Errorf("listed reason = %q, want %q", got, shown)
	}

	c.passes(serviceAlarmAfter)
	c.passAfter(24 * time.Hour)
	c.wantAlarms(1, "a day later")
	if got := c.reason(); got != shown {
		t.Errorf("reason a day later = %q, want %q", got, shown)
	}

	c.startErr = nil
	c.passes(2 * patrol)
	c.wantAlarms(1, "ready again")
	if got := c.reason(); got != "" {
		t.Errorf("reason of the ready service = %q, want none", got)
	}
	if !strings.Contains(c.log.String(), "service chat is ready again after 24h") {
		t.Errorf("the log does not say that the outage ended:\n%s", c.log.String())
	}
}

// A process that ends is started again by its instance, not by the manager.
func TestAServiceThatDoesNotRestartRaisesOneAlarmForEachOutage(t *testing.T) {
	c := newOutageCity(t, nil)
	c.passAfter(time.Hour)
	for outage := 1; outage <= 2; outage++ {
		c.inst.status = Status{State: "degraded", LocalState: "degraded", Reason: "process exited"}
		c.passes(serviceAlarmAfter)
		c.wantAlarms(outage-1, "before the limit")
		c.passes(2 * patrol)
		c.wantAlarms(outage, "after the limit")
		c.inst.status = Status{State: "ready", LocalState: "ready"}
		c.passes(2 * patrol)
		c.wantAlarms(outage, "ready again")
	}
}

// A service that is ready again between two passes and fails before the next one
// is out a second time, with an alarm and a beginning of its own.
func TestARecoveryBetweenTwoPassesEndsTheOutage(t *testing.T) {
	for name, repair := range map[string]func(*outageCity) error{
		"restart by hand": func(c *outageCity) error { return c.mgr.Restart("chat") },
		"reload":          func(c *outageCity) error { return c.mgr.Reload() },
	} {
		t.Run(name, func(t *testing.T) {
			c := newOutageCity(t, errors.New("no"))
			c.passes(serviceAlarmAfter + patrol)
			c.wantAlarms(1, "first outage")

			c.startErr = nil
			if err := repair(c); err != nil {
				t.Fatal(err)
			}
			if got := c.reason(); got != "" {
				t.Fatalf("reason after the repair = %q, want none", got)
			}
			c.inst.status = Status{State: "degraded", LocalState: "degraded", Reason: "process exited"}
			since := c.now.Add(patrol)
			c.passes(serviceAlarmAfter)
			c.wantAlarms(1, "second outage, before the limit")
			if got := c.reason(); got != "process exited" {
				t.Errorf("reason before the limit = %q, want it without the first outage's time", got)
			}
			c.passes(patrol)
			c.wantAlarms(2, "second outage, at the limit")
			if want := (Alarm{ServiceName: "chat", Since: since, Reason: "process exited"}); c.rt.alarms[1] != want {
				t.Errorf("second alarm = %+v, want %+v", c.rt.alarms[1], want)
			}
		})
	}
}

func TestAServiceThatIsSlowOnceRaisesNoAlarm(t *testing.T) {
	c := newOutageCity(t, errors.New("did not become ready"))
	c.passes(serviceAlarmAfter - patrol)
	c.startErr = nil
	c.passes(patrol)
	c.passAfter(24 * time.Hour)
	c.wantAlarms(0, "after one slow start")
}

func TestAServiceThatIsEndedOnPurposeRaisesNoAlarm(t *testing.T) {
	t.Run("removed from the config", func(t *testing.T) {
		c := newOutageCity(t, errors.New("no"))
		c.passes(serviceAlarmAfter - patrol)
		services := c.rt.cfg.Services
		c.rt.cfg = &config.City{}
		if err := c.mgr.Reload(); err != nil {
			t.Fatal(err)
		}
		c.passAfter(time.Hour)
		c.wantAlarms(0, "after its removal")

		// Back again, it has its whole time.
		c.rt.cfg = &config.City{Services: services}
		c.reload()
		c.passes(serviceAlarmAfter)
		c.wantAlarms(0, "after its return")
	})
	t.Run("the city stops", func(t *testing.T) {
		c := newOutageCity(t, nil)
		if err := c.mgr.Close(); err != nil {
			t.Fatal(err)
		}
		c.passAfter(patrol)
		c.passAfter(time.Hour)
		c.wantAlarms(0, "after the stop")
	})
	t.Run("a restart waits for running calls", func(t *testing.T) {
		c := newOutageCity(t, nil)
		run, _, err := c.mgr.beginRestart("chat")
		if err != nil {
			t.Fatal(err)
		}
		<-run.ending.done
		c.passAfter(patrol)
		c.passAfter(time.Hour)
		c.wantAlarms(0, "during the restart")
		if err := c.mgr.finishRestart("chat", run.entry); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAReloadDoesNotStartAnOutageAnew(t *testing.T) {
	c := newOutageCity(t, errors.New("no"))
	for range 4 {
		c.passes(serviceAlarmAfter / 5)
		c.reload()
	}
	c.wantAlarms(0, "before the limit")
	c.passes(serviceAlarmAfter / 2)
	c.wantAlarms(1, "after the limit")
	c.reload()
	c.passes(2 * patrol)
	c.wantAlarms(1, "after another reload")
}

func TestAnAlarmThatCannotBePassedOnIsTriedAgain(t *testing.T) {
	c := newOutageCity(t, errors.New("no"))
	c.rt.alarmErr = errors.New("mail store is down")
	c.passes(serviceAlarmAfter + 3*patrol)
	if got := len(c.rt.alarms); got != 3 {
		t.Fatalf("%d tries, want one at each pass after the limit, 3", got)
	}
	if got := strings.Count(c.log.String(), "ALARM"); got != 1 {
		t.Errorf("the log holds %d alarms, want 1:\n%s", got, c.log.String())
	}
	if !strings.Contains(c.log.String(), "mail store is down") {
		t.Errorf("the log does not say why the alarm was not passed on:\n%s", c.log.String())
	}

	c.rt.alarmErr = nil
	c.passes(2 * patrol)
	if got := len(c.rt.alarms); got != 4 {
		t.Errorf("%d tries, want 4: none after the one that went through", got)
	}
}
