package session

import (
	"errors"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
)

// An archived record that is not to be continued is never started again, so no
// message for it may be queued, delivered or reported as either. One that may be
// continued still owns its seat: a message for it asks for a wake or starts it.
func TestMessageToArchivedSession(t *testing.T) {
	now := time.Now()
	for _, record := range []struct {
		name    string
		patch   MetadataPatch
		refused bool
	}{
		{"retired", RetireNamedSessionPatch(now, "duplicate-repair", "runner"), true},
		{"archived without a word on continuity", MetadataPatch{"state": string(StateArchived)}, true},
		{"to be continued", ArchivePatch(now, "quarantine-recovery", true), false},
	} {
		for _, surface := range []string{"send", "immediate", "wait-idle", "default", "follow_up", "interrupt_now"} {
			for _, controller := range []string{"controller", "no controller"} {
				t.Run(record.name+"/"+surface+"/"+controller, func(t *testing.T) {
					store, sp, city := beads.NewMemStore(), runtime.NewFake(), t.TempDir()
					managed := controller == "controller"
					pokes, pollers := 0, 0
					m := NewManagerWithOptions(store, sp, WithCityPath(city), WithRestartCoordinator(func() bool { return managed }, func() error { pokes++; return nil }))
					original := startSessionSubmitPoller
					startSessionSubmitPoller = func(string, string, string) error { pollers++; return nil }
					t.Cleanup(func() { startSessionSubmitPoller = original })
					info, err := m.CreateSession(t.Context(), CreateOptions{
						BeadOnly: true, Template: "runner", Command: "launch", WorkDir: city,
						ExtraMeta: map[string]string{NamedSessionMetadataKey: "true", NamedSessionIdentityMetadata: "runner", "provider_kind": "codex"},
					})
					if err != nil {
						t.Fatal(err)
					}
					if err := store.SetMetadataBatch(info.ID, record.patch); err != nil {
						t.Fatal(err)
					}

					var delivery runtime.NudgeDelivery
					switch surface {
					case "send":
						delivery, err = m.Send(t.Context(), info.ID, "hello", "launch", runtime.Config{})
					case "immediate":
						delivery, err = m.SendImmediate(t.Context(), info.ID, "hello", "launch", runtime.Config{})
					case "wait-idle":
						delivery, err = m.TryWaitIdleNudge(t.Context(), info.ID, "user", "hello", "launch", runtime.Config{})
					default:
						var outcome SubmitOutcome
						outcome, err = m.Submit(t.Context(), info.ID, "hello", "launch", runtime.Config{}, SubmitIntent(surface))
						delivery.Queued = outcome.Queued
					}

					queue, loadErr := nudgequeue.LoadState(city)
					if loadErr != nil {
						t.Fatal(loadErr)
					}
					row, getErr := store.Get(info.ID)
					if getErr != nil {
						t.Fatal(getErr)
					}
					starts := 0
					for _, call := range sp.SnapshotCalls() {
						if call.Method == "Start" {
							starts++
						}
					}

					if !record.refused {
						wantPending, wantStarts, wantWake := 0, 1, ""
						if managed {
							wantPending, wantStarts, wantWake = 1, 0, string(WakeCauseExplicit)
						}
						if err != nil || delivery.Queued != managed || len(queue.Pending) != wantPending || starts != wantStarts {
							t.Errorf("err=%v queued=%v pending=%d starts=%d", err, delivery.Queued, len(queue.Pending), starts)
						}
						if got := row.Metadata["wake_request"]; got != wantWake {
							t.Errorf("wake_request = %q, want %q", got, wantWake)
						}
						return
					}
					if want := "session is closed: " + info.ID; !errors.Is(err, ErrSessionClosed) || err.Error() != want {
						t.Errorf("err = %v, want %q", err, want)
					}
					if delivery.Queued || delivery.Delivered || len(queue.Pending)+len(queue.InFlight)+len(queue.Dead) != 0 {
						t.Errorf("delivery=%+v queue=%+v, want neither", delivery, queue)
					}
					if pollers != 0 || pokes != 0 || starts != 0 {
						t.Errorf("pollers=%d pokes=%d starts=%d, want none", pollers, pokes, starts)
					}
					if row.Metadata["wake_request"] != "" || row.Metadata["state"] != string(StateArchived) {
						t.Errorf("the record changed: wake_request=%q state=%q", row.Metadata["wake_request"], row.Metadata["state"])
					}
				})
			}
		}
	}
}
