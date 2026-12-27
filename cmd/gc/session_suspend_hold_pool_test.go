package main

import (
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// suspendedPoolWorker is a pool worker with a ticket in progress that was just
// suspended, under the whole controller. It runs in a synctest bubble.
type suspendedPoolWorker struct {
	t      *testing.T
	cr     *CityRuntime
	sp     *runtime.Fake
	store  *beads.MemStore
	id     string
	name   string
	workID string
	seen   int      // provider calls already looked at
	starts []string // sessions the controller started, in order
}

func newSuspendedPoolWorker(t *testing.T, wakeMode string) *suspendedPoolWorker {
	t.Helper()
	cfg, store, worker := canonicalPoolFixture(t, "active", "", "")
	cfg.Agents[0].WakeMode = wakeMode
	cfg.Agents[0].MaxActiveSessions = intPtr(3)
	ticket := createRoutedReadyBeadForReplacement(t, store, "lane", "in progress")
	status := "in_progress"
	if err := store.Update(ticket.ID, beads.UpdateOpts{Status: &status, Assignee: &worker.ID}); err != nil {
		t.Fatal(err)
	}
	// A drain's acknowledgement counts only for its own generation.
	if err := store.SetMetadata(worker.ID, "generation", "1"); err != nil {
		t.Fatal(err)
	}
	cr, sp, _ := canonicalPoolRuntime(t, cfg, store)
	name := worker.Metadata["session_name"]
	if err := sp.Start(t.Context(), name, runtime.Config{Command: "true"}); err != nil {
		t.Fatal(err)
	}
	if err := sp.SetMeta(name, "GC_SESSION_ID", worker.ID); err != nil {
		t.Fatal(err)
	}
	suspendSession(t, store, worker.ID, time.Now())
	w := &suspendedPoolWorker{t: t, cr: cr, sp: sp, store: store, id: worker.ID, name: name, workID: ticket.ID}
	w.skipCalls()
	return w
}

// skipCalls leaves the provider calls so far out of starts: they are the
// test's own, not the controller's.
func (w *suspendedPoolWorker) skipCalls() { w.seen = len(w.sp.SnapshotCalls()) }

// ticks runs five ticks of the controller, a minute apart, which is longer than
// a stranded worker's repair waits.
func (w *suspendedPoolWorker) ticks() {
	w.t.Helper()
	var dirty atomic.Bool
	lastProvider, running := "", map[string]bool{}
	for range 5 {
		w.cr.tick(w.t.Context(), &dirty, &lastProvider, w.cr.cityPath, &running, "poke")
		synctest.Wait()
		<-time.After(time.Minute) // the bubble's clock
	}
	for _, call := range w.sp.SnapshotCalls()[w.seen:] {
		if call.Method == "Start" {
			w.starts = append(w.starts, call.Name)
		}
	}
	w.skipCalls()
}

// requireOwner wants the worker to be the only session and still the owner of
// its ticket, and wantStarts to be all that the controller started.
func (w *suspendedPoolWorker) requireOwner(wantStarts ...string) beads.Bead {
	w.t.Helper()
	if !slices.Equal(w.starts, wantStarts) {
		w.t.Errorf("the controller started %q, want %q", w.starts, wantStarts)
	}
	work, err := w.store.Get(w.workID)
	if err != nil {
		w.t.Fatal(err)
	}
	if work.Status != "in_progress" || work.Assignee != w.id {
		w.t.Errorf("ticket is %s, assignee %q: want in_progress and still %s", work.Status, work.Assignee, w.id)
	}
	sessions, err := loadSessionBeads(w.store)
	if err != nil {
		w.t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].ID != w.id {
		w.t.Fatalf("sessions = %+v: want only the worker %s", sessions, w.id)
	}
	return sessions[0]
}

// requireDown wants the suspended worker down after an acknowledged drain. With
// a ticket that drain writes the sleep reason idle, which frees a pool slot; a
// drain cut off at its deadline does not.
func (w *suspendedPoolWorker) requireDown() {
	w.t.Helper()
	row := w.requireOwner()
	if state, reason := row.Metadata["state"], row.Metadata["sleep_reason"]; w.sp.IsRunning(w.name) || state != "asleep" || reason != "idle" {
		w.t.Fatalf("the worker is %s (%s), running = %v: want asleep (idle) and stopped", state, reason, w.sp.IsRunning(w.name))
	}
}

// TestSuspendedPoolWorkerKeepsItsTicket: the whole controller leaves a
// suspended pool worker and its ticket alone. The worker is down on purpose, so
// a tick must not take it for a stranded one, give its ticket away and close
// it, and the pool must not plan another session for its ticket.
func TestSuspendedPoolWorkerKeepsItsTicket(t *testing.T) {
	for _, wakeMode := range []string{"resume", "fresh"} {
		t.Run(wakeMode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSuspendedPoolWorker(t, wakeMode)
				w.ticks()
				w.ticks()
				w.requireDown()
			})
		})
	}
}

// TestSuspendedPoolWorkerWakes: an explicit wake starts the same worker again,
// and it still owns its ticket.
func TestSuspendedPoolWorkerWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSuspendedPoolWorker(t, "resume")
		w.ticks()
		w.requireDown()
		if _, err := sessionFrontDoor(w.store).WakeSession(w.id, time.Now(), sessionpkg.WakeOpts{}); err != nil {
			t.Fatalf("WakeSession: %v", err)
		}
		w.ticks()
		w.requireOwner(w.name)
	})
}

// TestAttachedSuspendedWorkerIsRecovered: attaching resumes a suspended worker,
// so the controller starts it again when its process dies later.
func TestAttachedSuspendedWorkerIsRecovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSuspendedPoolWorker(t, "resume")
		w.ticks()
		w.requireDown()
		handle, err := workerHandleForSessionWithConfig(w.cr.cityPath, w.store, w.sp, w.cr.cfg, w.id)
		if err != nil {
			t.Fatal(err)
		}
		if err := handle.Attach(t.Context()); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		w.skipCalls()
		w.ticks()
		w.requireOwner()
		if !w.sp.IsRunning(w.name) {
			t.Fatal("the attached worker is not running")
		}
		if err := w.sp.Stop(w.name); err != nil {
			t.Fatal(err)
		}
		w.ticks()
		w.requireOwner(w.name)
	})
}
