package session

import (
	"context"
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
