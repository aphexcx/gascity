package session

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

func TestIsSuspendHeldInfo(t *testing.T) {
	now := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	const forever = 100 * 365 * 24 * time.Hour
	for _, tc := range []struct {
		name, heldUntil, intent string
		want                    bool
	}{
		{"suspend", at(forever), "user-hold", true},
		{"suspend whose intent was cleared", at(forever), "", true},
		{"suspend under a wait's intent", at(forever), "wait-hold", true},
		{"suspend shortened to a heartbeat's length", at(time.Hour), "user-hold", true},
		{"longest heartbeat", at(MaxHeartbeatDuration), "", false},
		{"longest heartbeat of a clock an hour ahead", at(MaxHeartbeatDuration + time.Hour), "", false},
		{"heartbeat with an idle stop pending", at(time.Hour), "idle-stop-pending", false},
		{"hold that ended", at(0), "user-hold", false},
		{"intent without a hold", "", "user-hold", false},
		{"unreadable hold", "tomorrow", "user-hold", false},
	} {
		if got := IsSuspendHeldInfo(Info{HeldUntil: tc.heldUntil, SleepIntent: tc.intent}, now); got != tc.want {
			t.Errorf("%s: IsSuspendHeldInfo = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestAttachEndsASuspendAndKeepsAHeartbeat: attaching resumes a suspended
// session for good, and leaves the hold of a heartbeat alone.
func TestAttachEndsASuspendAndKeepsAHeartbeat(t *testing.T) {
	suspended := time.Now().Add(100 * 365 * 24 * time.Hour).UTC().Format(time.RFC3339)
	heartbeat := time.Now().Add(MaxHeartbeatDuration).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name, state, heldUntil, intent string
		running                        bool
		wantHeldUntil                  string
	}{
		{"suspended, drain ended", "asleep", suspended, "", false, ""},
		{"suspended, drain under way", "suspended", suspended, "user-hold", true, ""},
		{"heartbeat, process gone", "asleep", heartbeat, "", false, heartbeat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, sp := beads.NewMemStore(), runtime.NewFake()
			mgr := NewManagerWithOptions(store, sp)
			info, err := mgr.CreateSession(context.Background(), CreateOptions{Template: "helper", Command: "claude", WorkDir: "/tmp", Provider: "claude"})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if !tc.running {
				if err := sp.Stop(info.SessionName); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.SetMetadataBatch(info.ID, map[string]string{
				"state": tc.state, "held_until": tc.heldUntil, "sleep_intent": tc.intent,
			}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Attach(context.Background(), info.ID, "claude --resume", runtime.Config{}); err != nil {
				t.Fatalf("Attach: %v", err)
			}
			got, err := store.Get(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Metadata["state"] != "active" || got.Metadata["held_until"] != tc.wantHeldUntil || got.Metadata["sleep_intent"] != "" {
				t.Errorf("state = %q, held_until = %q, sleep_intent = %q; want active, held_until %q and no intent",
					got.Metadata["state"], got.Metadata["held_until"], got.Metadata["sleep_intent"], tc.wantHeldUntil)
			}
		})
	}
}

// TestDirectStartEndsOnlyASuspend: starting a suspended session directly clears
// what its suspend left on the row, whoever starts it, and nothing of a
// heartbeat, a wait or a quarantine. Reaching a process that still runs is no
// resume, so the suspend that is stopping it stays.
func TestDirectStartEndsOnlyASuspend(t *testing.T) {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	suspended, heartbeat := at(100*365*24*time.Hour), at(MaxHeartbeatDuration)
	starts := map[string]func(*Manager, string) error{
		"start": func(m *Manager, id string) error {
			return m.Start(context.Background(), id, "claude --resume", runtime.Config{})
		},
		"send": func(m *Manager, id string) error {
			_, err := m.Send(context.Background(), id, "go on", "claude --resume", runtime.Config{})
			return err
		},
		"submit": func(m *Manager, id string) error {
			_, err := m.Submit(context.Background(), id, "go on", "claude --resume", runtime.Config{}, SubmitIntentDefault)
			return err
		},
	}
	for _, tc := range []struct {
		name        string
		running     bool
		before      map[string]string
		wantCleared []string
	}{
		{"drain acknowledged", false, map[string]string{"state": "asleep", "held_until": suspended, "sleep_reason": "idle"}, []string{"held_until"}},
		{"drain cut off", false, map[string]string{"state": "asleep", "held_until": suspended, "sleep_reason": "user-hold"}, []string{"held_until", "sleep_reason"}},
		{"never drained", false, map[string]string{"state": "suspended", "held_until": suspended, "sleep_intent": "user-hold"}, []string{"held_until", "sleep_intent"}},
		{"drained without a ticket", false, map[string]string{"state": "drained", "held_until": suspended, "sleep_intent": "user-hold"}, []string{"held_until", "sleep_intent"}},
		{"suspended during a wait", false, map[string]string{"state": "asleep", "held_until": suspended, "sleep_intent": "wait-hold", "wait_hold": "true"}, []string{"held_until"}},
		{"heartbeat", false, map[string]string{"state": "asleep", "held_until": heartbeat}, nil},
		{"quarantine and pin", false, map[string]string{"state": "asleep", "quarantined_until": heartbeat, "pin_awake": "true"}, nil},
		{"drain not begun", true, map[string]string{"state": "suspended", "held_until": suspended, "sleep_intent": "user-hold"}, nil},
		{"drain under way", true, map[string]string{"state": "awake", "held_until": suspended, "sleep_intent": "user-hold"}, nil},
	} {
		for how, start := range starts {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				store, sp := beads.NewMemStore(), runtime.NewFake()
				mgr := NewManagerWithOptions(store, sp)
				info, err := mgr.CreateSession(context.Background(), CreateOptions{Template: "helper", Command: "claude", WorkDir: "/tmp", Provider: "claude"})
				if err != nil {
					t.Fatalf("CreateSession: %v", err)
				}
				if !tc.running {
					if err := sp.Stop(info.SessionName); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.SetMetadataBatch(info.ID, tc.before); err != nil {
					t.Fatal(err)
				}
				if err := start(mgr, info.ID); err != nil {
					t.Fatalf("%s: %v", how, err)
				}
				got, err := store.Get(info.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !sp.IsRunning(info.SessionName) {
					t.Fatal("the session does not run")
				}
				for key, want := range tc.before {
					if key == "state" {
						continue
					}
					if slices.Contains(tc.wantCleared, key) {
						want = ""
					}
					if got.Metadata[key] != want {
						t.Errorf("%s = %q, want %q", key, got.Metadata[key], want)
					}
				}
			})
		}
	}
}

// TestEndedSuspendPatch tells a session that was started again since its
// suspend from one whose suspend is still in force.
func TestEndedSuspendPatch(t *testing.T) {
	suspended := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	now := suspended.Add(time.Hour)
	at := func(d time.Duration) string { return suspended.Add(d).Format(time.RFC3339) }
	resumed := Info{
		MetadataState: "active", StateReason: "creation_complete",
		HeldUntil: at(SuspendHoldDuration), SleptAt: at(time.Minute), SleepReason: "user-hold",
	}
	all := MetadataPatch{"held_until": "", "sleep_reason": ""}
	withIntent := MetadataPatch{"held_until": "", "sleep_intent": "", "sleep_reason": ""}
	onlyReason := MetadataPatch{"sleep_reason": ""}
	for _, tc := range []struct {
		name string
		edit func(*Info)
		want MetadataPatch
	}{
		{"started again", func(*Info) {}, all},
		{"started again, seen by a pass", func(i *Info) { i.MetadataState = "awake" }, all},
		{"slept in the second of the suspend", func(i *Info) { i.SleptAt = at(0) }, all},
		{"started again after a drain that kept the intent", func(i *Info) { i.SleepIntent = "user-hold" }, withIntent},
		{"started again, now in a wait", func(i *Info) { i.SleepIntent, i.WaitHold = "wait-hold", "true" }, all},
		{"only the sleep reason left", func(i *Info) { i.HeldUntil = "" }, onlyReason},
		{"sleep reason beside a heartbeat", func(i *Info) { i.HeldUntil = at(MaxHeartbeatDuration) }, onlyReason},
		{"nothing left", func(i *Info) { i.HeldUntil, i.SleepReason = "", "" }, nil},

		{"down after its drain", func(i *Info) { i.MetadataState, i.StateReason = "asleep", "" }, nil},
		{"down, its last start still on the row", func(i *Info) { i.MetadataState = "asleep" }, nil},
		{"slept, but a process still shows", func(i *Info) { i.MetadataState, i.StateReason = "awake", "" }, nil},
		{"kill under way", func(i *Info) { i.MetadataState, i.StateReason = "awake", KillPendingReason }, nil},
		{"suspend just written", func(i *Info) { i.MetadataState, i.SleptAt, i.SleepIntent = "suspended", at(-time.Minute), "user-hold" }, nil},
		{"drain under way", func(i *Info) { i.SleptAt, i.SleepIntent = at(-time.Minute), "user-hold" }, nil},
		{"suspended in the second of its last sleep", func(i *Info) { i.SleptAt, i.SleepIntent = at(0), "user-hold" }, nil},
		{"drain under way, intent cleared", func(i *Info) { i.SleptAt = at(-time.Second) }, nil},
		{"drain under way, never slept", func(i *Info) { i.SleptAt = "" }, nil},
		{"suspend shortened by a heartbeat", func(i *Info) { i.HeldUntil, i.SleepIntent = at(2*time.Hour), "user-hold" }, nil},
		{"sleep ahead of the clock", func(i *Info) { i.SleptAt = at(2 * time.Hour) }, nil},
		{"intent without a hold", func(i *Info) { i.HeldUntil, i.SleepIntent = "", "user-hold" }, nil},
	} {
		info := resumed
		tc.edit(&info)
		if got := EndedSuspendPatch(info, now); !maps.Equal(got, tc.want) {
			t.Errorf("%s: EndedSuspendPatch = %v, want %v", tc.name, got, tc.want)
		}
	}
}
