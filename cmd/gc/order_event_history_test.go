package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/events/eventstest"
	"github.com/gastownhall/gascity/internal/orders"
)

const (
	noMatchingEvents = "event: no matching events"
	oneDialogEvent   = "event: 1 session.dialog_unanswered event(s)"
)

// eventOrderCity is a city with one event order and an event log that real
// rotations have cut into archives.
type eventOrderCity struct {
	t     *testing.T
	dir   string
	store beads.Store
	order orders.Order
}

func newEventOrderCity(t *testing.T, on string) eventOrderCity {
	t.Helper()
	return eventOrderCity{t: t, dir: t.TempDir(), store: beads.NewMemStore(), order: orders.Order{
		Name:    "report",
		Trigger: "event",
		On:      on,
		Exec:    "scripts/report.sh",
	}}
}

// recorder opens the event log anew, as each gc process does.
func (c eventOrderCity) recorder() *events.FileRecorder {
	c.t.Helper()
	rec, err := events.NewFileRecorder(filepath.Join(c.dir, "events.jsonl"), &bytes.Buffer{}, events.WithoutStartupSweep())
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { rec.Close() }) //nolint:errcheck // test cleanup
	return rec
}

func (c eventOrderCity) record(evts ...events.Event) {
	c.t.Helper()
	rec := c.recorder()
	for _, e := range evts {
		if err := rec.RecordAck(e); err != nil {
			c.t.Fatal(err)
		}
	}
}

// rotate moves everything recorded so far into one more archive.
func (c eventOrderCity) rotate() {
	c.t.Helper()
	rec := c.recorder()
	if result, err := rec.ForceRotate(); err != nil || !result.Rotated {
		c.t.Fatalf("ForceRotate = %+v, %v", result, err)
	}
	rec.WaitForRotations()
}

func (c eventOrderCity) archives() []string {
	c.t.Helper()
	paths, err := filepath.Glob(filepath.Join(c.dir, "events.jsonl.archive-*.gz"))
	if err != nil {
		c.t.Fatal(err)
	}
	return paths
}

// check runs gc order check and returns its exit code and the order's row.
func (c eventOrderCity) check() (int, string) {
	c.t.Helper()
	var stdout, stderr bytes.Buffer
	resolver := func(orders.Order) ([]beads.OrdersStore, error) {
		return []beads.OrdersStore{{Store: c.store}}, nil
	}
	code := doOrderCheckWithStoresResolver([]orders.Order{c.order}, time.Now(), c.recorder(), resolver, &stdout, &stderr)
	if stderr.Len() > 0 {
		c.t.Fatalf("gc order check wrote to stderr: %s", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	return code, lines[len(lines)-1]
}

func (c eventOrderCity) wantCheck(code int, reason string) {
	c.t.Helper()
	if got, row := c.check(); got != code || !strings.HasSuffix(row, " "+reason) {
		c.t.Errorf("gc order check = %d, %q; want %d and %q", got, row, code, reason)
	}
}

// tick runs one dispatch of the controller, on a dispatcher and a recorder of
// its own, and returns how many times it ran the order.
func (c eventOrderCity) tick(store beads.Store) int {
	c.t.Helper()
	runs := 0
	execRun := func(context.Context, string, string, []string) ([]byte, error) {
		runs++
		return nil, nil
	}
	m := buildOrderDispatcherFromListExec([]orders.Order{c.order}, store, c.recorder(), execRun, events.Discard)
	m.dispatch(context.Background(), c.dir, time.Now())
	m.drain(context.Background())
	return runs
}

func noiseEvent() events.Event {
	return events.Event{Type: events.BeadCreated, Actor: "test"}
}

func dialogEvent() events.Event {
	return events.Event{Type: events.SessionDialogUnanswered, Actor: "test"}
}

func TestOrderCheckOpensNoArchiveAgainForAnEventOrderThatNeverRan(t *testing.T) {
	tracking, err := json.Marshal(map[string][]string{"labels": {"order-run:sweep", "order-tracking"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		on      string
		history events.Event
	}{
		"no event of its type":                  {events.SessionDialogUnanswered, noiseEvent()},
		"only events of order-tracking tickets": {events.BeadClosed, events.Event{Type: events.BeadClosed, Actor: "test", Payload: tracking}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newEventOrderCity(t, tc.on)
			for range 4 {
				c.record(tc.history, noiseEvent())
				c.rotate()
			}
			c.wantCheck(1, noMatchingEvents)

			opened := eventstest.CountArchiveReads(t, c.dir, func() bool {
				_, row := c.check()
				return strings.Contains(row, "event: read error")
			})
			if opened != 0 {
				t.Errorf("a repeated gc order check opened %d of 4 archives, want 0", opened)
			}
			c.wantCheck(1, noMatchingEvents)
		})
	}
}

func TestControllerOpensNoArchiveAgainForAnEventOrderThatNeverRan(t *testing.T) {
	c := newEventOrderCity(t, events.SessionDialogUnanswered)
	for range 4 {
		c.record(noiseEvent())
		c.rotate()
	}
	if runs := c.tick(c.store); runs != 0 {
		t.Fatalf("the first tick ran the order %d times without a matching event", runs)
	}
	c.record(dialogEvent())

	// The order is due now. A tick that opens a damaged archive cannot tell and
	// runs nothing. Each count has a store of its own, so the order never ran.
	opened := eventstest.CountArchiveReads(t, c.dir, func() bool {
		return c.tick(beads.NewMemStore()) == 0
	})
	if opened != 0 {
		t.Errorf("a later tick opened %d of 4 archives, want 0", opened)
	}
}

func TestEventOrderThatNeverRanIsDueOnceWhereverItsEventLies(t *testing.T) {
	for name, arrange := range map[string]func(c eventOrderCity){
		"before the first check": func(c eventOrderCity) {
			c.record(noiseEvent(), dialogEvent(), noiseEvent())
			c.rotate()
			c.record(noiseEvent())
			c.rotate()
		},
		"between two checks": func(c eventOrderCity) {
			c.record(noiseEvent())
			c.rotate()
			c.wantCheck(1, noMatchingEvents)
			c.record(dialogEvent())
		},
		"just before a rotation": func(c eventOrderCity) {
			c.record(noiseEvent())
			c.rotate()
			c.wantCheck(1, noMatchingEvents)
			c.record(noiseEvent(), dialogEvent())
			c.rotate()
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newEventOrderCity(t, events.SessionDialogUnanswered)
			arrange(c)
			for range 2 {
				c.wantCheck(0, oneDialogEvent)
			}
			for i, want := range []int{1, 0, 0} {
				if runs := c.tick(c.store); runs != want {
					t.Errorf("tick %d ran the order %d times, want %d", i+1, runs, want)
				}
			}
			c.wantCheck(1, noMatchingEvents)
		})
	}
}

func TestEventOrderThatRanStartsFromItsLastRun(t *testing.T) {
	c := newEventOrderCity(t, events.SessionDialogUnanswered)
	c.record(dialogEvent(), dialogEvent(), noiseEvent())
	c.rotate()
	c.record(dialogEvent())
	c.rotate()
	if _, err := c.store.Create(beads.Bead{
		Title:  "an earlier run",
		Labels: []string{"order:report", "order-run:report", "seq:1"},
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c.wantCheck(0, "event: 2 session.dialog_unanswered event(s)")
	}
}

func TestOrderCheckNeverTakesAnUnreadableArchiveForNoMatchingEvents(t *testing.T) {
	c := newEventOrderCity(t, events.SessionDialogUnanswered)
	c.record(noiseEvent())
	c.rotate()
	c.record(dialogEvent())
	c.rotate()
	archive := c.archives()[1]
	whole, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, whole[:len(whole)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if code, row := c.check(); code != 1 || !strings.Contains(row, "event: read error") || !strings.Contains(row, filepath.Base(archive)) {
			t.Errorf("gc order check = %d, %q; want 1 and a read error that names the archive", code, row)
		}
	}
	if err := os.WriteFile(archive, whole, 0o644); err != nil {
		t.Fatal(err)
	}
	c.wantCheck(0, oneDialogEvent)
}

func TestOrderCheckWithoutArchivesReadsTheActiveLog(t *testing.T) {
	c := newEventOrderCity(t, events.SessionDialogUnanswered)
	c.wantCheck(1, noMatchingEvents)
	c.record(noiseEvent())
	c.wantCheck(1, noMatchingEvents)
	if entries, err := os.ReadDir(c.dir); err != nil || len(entries) != 2 {
		t.Errorf("the city holds %v (%v), want the event log and its lock alone", entries, err)
	}
	c.record(dialogEvent())
	c.wantCheck(0, oneDialogEvent)
}
