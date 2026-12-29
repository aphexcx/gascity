package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

// TestReportWaitingMessages looks at one queued message in passes a minute apart. Each
// letter of passes is one pass: r the session runs, a it is asleep, c it is being
// created, - there is none, ? the sessions could not be read.
func TestReportWaitingMessages(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		source string
		agent  string
		passes string
		want   int
	}{
		{"no session for less than five minutes", "session", "rig/seat", "-----", 0},
		{"no session for five minutes", "session", "rig/seat", "------", 1},
		{"named once", "session", "rig/seat", "----------------", 1},
		{"asleep", "session", "rig/seat", "aaaaaa", 1},
		{"one failed create after another", "session", "rig/seat", "c-c-c-", 1},
		{"runs and is busy", "session", "rig/seat", "rrrrrrrrrr", 0},
		{"runs in between", "session", "rig/seat", "aaaaaraaaaa", 0},
		{"stops after it ran", "session", "rig/seat", "rrrrrraaaaaa", 1},
		{"sessions not read", "session", "rig/seat", "??????????", 0},
		{"sessions not read in between", "session", "rig/seat", "--???-", 1},
		{"line that a tool hook gave back", "slack", "rig/seat", "------", 1},
		{"nudge of an order", "order", "rig/seat", "------", 1},
		{"reminder of a mail", "mail", "rig/seat", "----------", 0},
		{"reminder of a wait", "wait", "rig/seat", "----------", 0},
		{"reminder of a sling", "sling", "rig/seat", "----------", 0},
		{"name not configured", "session", "rig/other", "----------", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log strings.Builder
			cr := &CityRuntime{cityPath: t.TempDir(), stderr: &log}
			until := start.Add(24 * time.Hour)
			if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
				queue.Pending = []nudgequeue.Item{{
					ID: "nudge-1", Agent: tc.agent, SessionID: "gc-1", Source: tc.source, Message: "a private word", CreatedAt: start, ExpiresAt: until,
				}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			states := map[rune]session.State{'r': session.StateActive, 'a': session.StateAsleep, 'c': session.StateCreating}
			for minute, pass := range []rune(tc.passes) {
				// An archived row of the name stays open for good.
				open := []session.Info{{ID: "gc-0", ConfiguredNamedIdentity: tc.agent, State: session.StateArchived}}
				if state, ok := states[pass]; ok {
					open = append(open, session.Info{ID: "gc-1", ConfiguredNamedIdentity: tc.agent, State: state})
				}
				sessions := newSessionBeadSnapshotFromInfos(open)
				if pass == '?' {
					sessions = newSessionBeadSnapshotWithError(errors.New("the store is away"))
				}
				cr.reportWaitingMessages(map[string]bool{"rig/seat": true}, sessions, start.Add(time.Duration(minute)*time.Minute))
			}
			entry := `message nudge-1 for "rig/seat" waits since 2026-01-02T03:04:05Z and no session of that name runs; it goes to the next one that starts before 2026-01-03T03:04:05Z` + "\n"
			if got := log.String(); strings.Count(got, entry) != tc.want || strings.Count(got, "\n") != tc.want || strings.Contains(got, "private") {
				t.Errorf("the city's log names the message %d times, want %d:\n%s", strings.Count(got, entry), tc.want, got)
			}
		})
	}
}

// TestReportWaitingMessagesForgetsOneThatLeftTheQueue keeps the controller's memory to
// the messages that still wait.
func TestReportWaitingMessagesForgetsOneThatLeftTheQueue(t *testing.T) {
	cr := &CityRuntime{cityPath: t.TempDir(), stderr: &strings.Builder{}}
	for _, waiting := range [][]nudgequeue.Item{{{ID: "nudge-1", Agent: "seat", Source: "session"}}, nil} {
		if err := nudgequeue.WithState(cr.cityPath, func(queue *nudgequeue.State) error {
			queue.Pending = waiting
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		cr.reportWaitingMessages(map[string]bool{"seat": true}, newSessionBeadSnapshotFromInfos(nil), time.Now())
		if len(cr.messageWaits) != len(waiting) {
			t.Errorf("the controller remembers %d messages, want the %d in the queue", len(cr.messageWaits), len(waiting))
		}
	}
}
