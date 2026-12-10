package session

import (
	"context"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// sessionIDFlagValue returns the value cmd passes for flag, in either the
// "<flag> <value>" or the "<flag>=<value>" form, and "" when cmd carries none.
func sessionIDFlagValue(cmd, flag string) string {
	fields := strings.Fields(cmd)
	for i, field := range fields {
		if field == flag && i+1 < len(fields) {
			return fields[i+1]
		}
		if value, ok := strings.CutPrefix(field, flag+"="); ok {
			return value
		}
	}
	return ""
}

// TestStaleKeyRetryLeavesOnlyAKeyTheRelaunchWasGiven drives the start that dies
// with a stale key through the retry, the way a nudge reaches it right after a
// handoff reset: the bead holds the key the reset minted, the command names it,
// and the provider exits during startup because no conversation exists under it
// (or rejects a first-start id). Afterwards the bead's session_key must be the
// --session-id the relaunched process received, or empty — never a key that no
// running process was given. The runtime env must agree with the bead.
func TestStaleKeyRetryLeavesOnlyAKeyTheRelaunchWasGiven(t *testing.T) {
	cases := []struct {
		name        string
		commandWith func(key string) string
	}{
		{name: "resume of a key with no conversation", commandWith: func(key string) string { return "claude --dangerously --resume " + key }},
		{name: "first start whose id the provider rejects", commandWith: func(key string) string { return "claude --dangerously --session-id " + key }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewMemStore()
			base := runtime.NewFake()
			sp := &recordingStartupDeathProvider{Fake: base}
			mgr := NewManagerWithOptions(store, sp, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter))

			info, err := mgr.CreateSession(context.Background(), CreateOptions{
				Template: "worker",
				Command:  "claude --dangerously",
				WorkDir:  "/tmp",
				Provider: "claude",
				Resume: ProviderResume{
					ResumeFlag:    "--resume",
					SessionIDFlag: "--session-id",
				},
				ExtraMeta: map[string]string{"session_origin": "manual"},
			})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			created, err := store.Get(info.ID)
			if err != nil {
				t.Fatalf("Get bead: %v", err)
			}
			staleKey := created.Metadata["session_key"]
			if staleKey == "" {
				t.Fatal("precondition: CreateSession minted no session_key")
			}
			if err := mgr.Suspend(info.ID); err != nil {
				t.Fatalf("Suspend: %v", err)
			}
			sp.commands = nil
			sp.armed = true

			if _, err := mgr.Send(context.Background(), info.ID, "hello", tc.commandWith(staleKey), runtime.Config{WorkDir: "/tmp"}); err != nil {
				t.Fatalf("Send: the retry should have relaunched after the startup death: %v", err)
			}
			if len(sp.commands) != 2 {
				t.Fatalf("runtime saw %d launches %q, want the dying start and one relaunch", len(sp.commands), sp.commands)
			}
			relaunch := sp.commands[1]
			if strings.Contains(relaunch, staleKey) {
				t.Fatalf("relaunch %q still names the dead key %q", relaunch, staleKey)
			}

			after, err := store.Get(info.ID)
			if err != nil {
				t.Fatalf("Get bead after retry: %v", err)
			}
			stored := after.Metadata["session_key"]
			given := sessionIDFlagValue(relaunch, "--session-id")
			if stored != "" && stored != given {
				t.Fatalf("bead session_key = %q, but the relaunched process got --session-id %q (command %q): the registry names a transcript that can never exist", stored, given, relaunch)
			}
			if cfg := base.LastStartConfig(info.SessionName); cfg == nil || cfg.Env["GC_SESSION_KEY"] != stored {
				t.Fatalf("relaunch env GC_SESSION_KEY disagrees with the bead's session_key %q: %+v", stored, cfg)
			}
		})
	}
}
