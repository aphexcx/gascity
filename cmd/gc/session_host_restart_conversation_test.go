package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// These tests hold what a host restart does to a named session's conversation.
//
// A host restart (a container restarted for an image update) kills the
// supervisor and every session at once, with no graceful city stop: the
// session bead keeps state=active, an empty sleep_reason and the last_woke_at
// of its last wake. The next supervisor's first reconcile tick finds the
// runtime gone and classifies the death by Now - last_woke_at
// (sessionpkg.DecideSessionExit). That age includes the minutes the host was
// down, and the death was never observed: it is the host's, not the session's.
//
// The conversation on disk is intact, so the next start must resume it
// (--resume <key>). A death classified in the churn band
// [stabilityThreshold, churnProductivityThreshold) instead runs recordChurn,
// which clears session_key on the first event, and the next start mints a key
// and launches --session-id <new>: a new conversation.

const hostRestartConversationKey = "00000000-0000-4000-8000-00000000c0de"

// hostRestartNamedSessionEnv builds a configured named session (mode always)
// on a provider that can both resume (--resume) and start a keyed fresh
// conversation (--session-id), as a hosted overseer session is. Its bead is the shape a
// host restart leaves: active, not running, keyed, started under the current
// config, woken wokeAgo before the first tick of the new supervisor.
func hostRestartNamedSessionEnv(t *testing.T, wokeAgo time.Duration, extra map[string]string) (*reconcilerTestEnv, beads.Bead, string) {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Providers: map[string]config.ProviderSpec{
			"keyed-provider": {
				Command:       "claude",
				PromptMode:    "none",
				ResumeFlag:    "--resume",
				ResumeStyle:   "flag",
				SessionIDFlag: "--session-id",
			},
		},
		Agents:        []config.Agent{{Name: "overseer", Provider: "keyed-provider"}},
		NamedSessions: []config.NamedSession{{Template: "overseer", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "overseer")
	tp := TemplateParams{
		Command:                 "claude",
		SessionName:             sessionName,
		TemplateName:            "overseer",
		InstanceName:            "overseer",
		Alias:                   "overseer",
		ConfiguredNamedIdentity: "overseer",
		ConfiguredNamedMode:     "always",
		WorkDir:                 t.TempDir(),
		ResolvedProvider: &config.ResolvedProvider{
			Name:          "keyed-provider",
			Command:       "claude",
			PromptMode:    "none",
			ResumeFlag:    "--resume",
			ResumeStyle:   "flag",
			SessionIDFlag: "--session-id",
		},
	}
	env.desiredState[sessionName] = tp
	session := env.createSessionBead(sessionName, "overseer")
	agentCfg := sessionCoreConfigForHashInfo(tp, env.sessionInfo(session.ID))
	meta := map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "overseer",
		namedSessionModeMetadata:     "always",
		"state":                      "active",
		"work_dir":                   tp.WorkDir,
		"session_key":                hostRestartConversationKey,
		"started_config_hash":        runtime.CoreFingerprint(agentCfg),
		"last_woke_at":               env.clk.Now().Add(-wokeAgo).UTC().Format(time.RFC3339),
	}
	for k, v := range extra {
		meta[k] = v
	}
	env.setSessionMetadata(&session, meta)
	return env, session, sessionName
}

// keyedTranscriptOnDisk models the conversation the host restart left on disk:
// the provider's keyed transcript for the bead's key is present.
func keyedTranscriptOnDisk(t *testing.T) {
	t.Helper()
	prev := staleResumeKeyProbe
	staleResumeKeyProbe = func(_, _, sessionKey string) (present, probeable bool) {
		return sessionKey == hostRestartConversationKey, true
	}
	t.Cleanup(func() { staleResumeKeyProbe = prev })
}

// firstLaunchAfterHostRestart runs the new supervisor's ticks until the session
// is launched and returns the launch command and the bead's session_key.
func firstLaunchAfterHostRestart(t *testing.T, env *reconcilerTestEnv, session beads.Bead, sessionName string) (string, string) {
	t.Helper()
	current := session
	for tick := 0; tick < 3; tick++ {
		env.reconcile([]beads.Bead{current})
		for i := len(env.sp.Calls) - 1; i >= 0; i-- {
			call := env.sp.Calls[i]
			if call.Method == "Start" && call.Name == sessionName {
				reloaded, err := env.store.Get(session.ID)
				if err != nil {
					t.Fatalf("Get(%s): %v", session.ID, err)
				}
				return call.Config.Command, reloaded.Metadata["session_key"]
			}
		}
		reloaded, err := env.store.Get(session.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", session.ID, err)
		}
		current = reloaded
		env.clk.Time = env.clk.Time.Add(5 * time.Second)
	}
	final, _ := env.store.Get(session.ID)
	t.Fatalf("session %q never launched in 3 ticks; state=%q sleep_reason=%q session_key=%q churn_count=%q wake_attempts=%q",
		sessionName, final.Metadata["state"], final.Metadata["sleep_reason"], final.Metadata["session_key"],
		final.Metadata["churn_count"], final.Metadata["wake_attempts"])
	return "", ""
}

// TestHostRestartResumesNamedSessionConversation: a host restart whose new
// supervisor ticked first about four and a half minutes after the session woke
// brought the session back in a new conversation. Every age must resume the
// conversation the host restart left on disk.
func TestHostRestartResumesNamedSessionConversation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wokeAgo time.Duration
	}{
		{"inside the stability window", 20 * time.Second},
		{"just past the stability window", stabilityThreshold + time.Second},
		{"four and a half minutes", 4*time.Minute + 30*time.Second},
		{"one second under the productivity threshold", churnProductivityThreshold - time.Second},
		{"at the productivity threshold", churnProductivityThreshold},
		{"well past the productivity threshold", 9 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyedTranscriptOnDisk(t)
			env, session, sessionName := hostRestartNamedSessionEnv(t, tc.wokeAgo, nil)

			command, key := firstLaunchAfterHostRestart(t, env, session, sessionName)

			wantResume := "--resume " + hostRestartConversationKey
			if !strings.Contains(command, wantResume) {
				t.Errorf("woken %s before the first tick: launch = %q, want it to carry %q (the conversation on disk)", tc.wokeAgo, command, wantResume)
			}
			if key != hostRestartConversationKey {
				t.Errorf("woken %s before the first tick: session_key = %q, want %q kept", tc.wokeAgo, key, hostRestartConversationKey)
			}
		})
	}
}

// TestHostRestartAfterGracefulCityStopResumesConversation holds the guard that
// already works: when the old supervisor's shutdown reached
// markCityStopSessionSleepReason before the host went down, sleep_reason
// city-stop marks the death deliberate and the churn band is skipped.
func TestHostRestartAfterGracefulCityStopResumesConversation(t *testing.T) {
	keyedTranscriptOnDisk(t)
	env, session, sessionName := hostRestartNamedSessionEnv(t, 4*time.Minute+30*time.Second, map[string]string{
		"sleep_reason": "city-stop",
	})

	command, key := firstLaunchAfterHostRestart(t, env, session, sessionName)

	if want := "--resume " + hostRestartConversationKey; !strings.Contains(command, want) {
		t.Fatalf("launch = %q, want %q", command, want)
	}
	if key != hostRestartConversationKey {
		t.Fatalf("session_key = %q, want %q kept", key, hostRestartConversationKey)
	}
}

// TestHostRestartChurnBandBoundaries pins where the new conversation begins
// at this head, as a table of ages a reader can check against a host.s
// timeline: the path is recordChurn, from the first death in the band.
func TestHostRestartChurnBandBoundaries(t *testing.T) {
	t.Logf("stabilityThreshold=%s churnProductivityThreshold=%s", stabilityThreshold, churnProductivityThreshold)
	for _, wokeAgo := range []time.Duration{
		stabilityThreshold - time.Second,
		stabilityThreshold,
		churnProductivityThreshold - time.Second,
		churnProductivityThreshold,
	} {
		t.Run(fmt.Sprintf("woken %s before the first tick", wokeAgo), func(t *testing.T) {
			keyedTranscriptOnDisk(t)
			env, session, sessionName := hostRestartNamedSessionEnv(t, wokeAgo, nil)
			command, key := firstLaunchAfterHostRestart(t, env, session, sessionName)
			reloaded, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			t.Logf("launch=%q session_key_kept=%v churn_count=%q", command, key == hostRestartConversationKey, reloaded.Metadata["churn_count"])
			if strings.Contains(command, "--session-id") && reloaded.Metadata["churn_count"] != "1" {
				t.Errorf("a new conversation without a churn event: churn_count=%q, want 1 (the path is recordChurn)", reloaded.Metadata["churn_count"])
			}
		})
	}
}
