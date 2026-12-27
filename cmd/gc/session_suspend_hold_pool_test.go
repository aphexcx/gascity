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
	"github.com/gastownhall/gascity/internal/worker"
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
	w.tick(5)
}

func (w *suspendedPoolWorker) tick(times int) {
	w.t.Helper()
	var dirty atomic.Bool
	lastProvider, running := "", map[string]bool{}
	for range times {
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

// TestDirectResumeEndsASuspend: an attach, or a message delivered while no
// controller runs, starts a suspended worker and leaves no mark of the suspend.
// The controller recovers the worker later, and a wake that only asks is not
// skipped. The drain that nobody acknowledged had stored the sleep reason
// user-hold.
func TestDirectResumeEndsASuspend(t *testing.T) {
	for how, resume := range map[string]func(*testing.T, worker.Handle) error{
		"attach": func(t *testing.T, h worker.Handle) error { return h.Attach(t.Context()) },
		"message": func(t *testing.T, h worker.Handle) error {
			_, err := h.Message(t.Context(), worker.MessageRequest{Text: "go on"})
			return err
		},
	} {
		for _, acknowledged := range []bool{true, false} {
			reason := map[bool]string{true: "idle", false: "user-hold"}[acknowledged]
			t.Run(how+" after "+reason, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newSuspendedPoolWorker(t, "resume")
					if !acknowledged { // a drain's acknowledgement does not count without a generation
						if err := w.store.SetMetadata(w.id, "generation", ""); err != nil {
							t.Fatal(err)
						}
					}
					w.ticks()
					w.ticks()
					if row := w.requireOwner(); w.sp.IsRunning(w.name) || row.Metadata["sleep_reason"] != reason || row.Metadata["held_until"] == "" {
						t.Fatalf("running = %v, row = %+v: want the worker down under its hold, sleep reason %s", w.sp.IsRunning(w.name), row.Metadata, reason)
					}
					handle, err := workerHandleForSessionWithConfig(w.cr.cityPath, w.store, w.sp, w.cr.cfg, w.id)
					if err != nil {
						t.Fatal(err)
					}
					if err := resume(t, handle); err != nil {
						t.Fatalf("%s: %v", how, err)
					}
					row := w.requireOwner().Metadata
					if !w.sp.IsRunning(w.name) || row["held_until"] != "" || row["sleep_intent"] != "" || row["sleep_reason"] == "user-hold" {
						t.Errorf("running = %v, held_until = %q, sleep_intent = %q, sleep_reason = %q: want a running worker without a mark of the suspend",
							w.sp.IsRunning(w.name), row["held_until"], row["sleep_intent"], row["sleep_reason"])
					}
					front := sessionFrontDoor(w.store)
					if got, err := front.RequestWakeOnly(w.id, time.Now()); err != nil || !got.Recorded {
						t.Errorf("a wake that only asks: %+v, %v; want it recorded", got, err)
					}
					if info, err := front.Get(w.id); err != nil || sessionpkg.MailWakeBlock(info, false, false) != "" {
						t.Errorf("a mail's wake is blocked by %q, %v", sessionpkg.MailWakeBlock(info, false, false), err)
					}
					// The ticket alone must bring the worker back.
					if err := front.ApplyPatch(w.id, sessionpkg.MetadataPatch{"wake_request": "", "wake_requested_at": ""}); err != nil {
						t.Fatal(err)
					}
					w.skipCalls()
					w.ticks()
					w.requireOwner()
					if err := w.sp.Stop(w.name); err != nil {
						t.Fatal(err)
					}
					w.ticks()
					w.requireOwner(w.name)
				})
			})
		}
	}
}

// TestWokenWorkerKeepsNoSuspendMarks: a wake ends a suspend for good, whether it
// comes while the drain is under way, after an acknowledged drain or after one
// that nobody acknowledged.
func TestWokenWorkerKeepsNoSuspendMarks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation string
		ticks      int
		down       bool
	}{
		{"during the drain", "1", 1, false},
		{"after the drain", "1", 5, true},
		{"after the drain's deadline", "", 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSuspendedPoolWorker(t, "resume")
				if err := w.store.SetMetadata(w.id, "generation", tc.generation); err != nil {
					t.Fatal(err)
				}
				w.tick(tc.ticks)
				w.requireOwner()
				if w.sp.IsRunning(w.name) == tc.down {
					t.Fatalf("running = %v before the wake", !tc.down)
				}
				if _, err := sessionFrontDoor(w.store).WakeSession(w.id, time.Now(), sessionpkg.WakeOpts{}); err != nil {
					t.Fatalf("WakeSession: %v", err)
				}
				w.ticks()
				row := w.requireOwner(w.starts...).Metadata // a wake during the drain may need no start
				if !w.sp.IsRunning(w.name) || row["held_until"] != "" || row["sleep_intent"] != "" || row["sleep_reason"] == "user-hold" {
					t.Fatalf("running = %v, held_until = %q, sleep_intent = %q, sleep_reason = %q: want the woken worker up without a mark of the suspend",
						w.sp.IsRunning(w.name), row["held_until"], row["sleep_intent"], row["sleep_reason"])
				}
				w.starts = nil
				if err := w.sp.Stop(w.name); err != nil {
					t.Fatal(err)
				}
				w.ticks()
				w.requireOwner(w.name)
			})
		})
	}
}
