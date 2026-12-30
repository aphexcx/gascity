package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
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

// The tests below are the same restart with an image that changed the session's
// configuration. They drive whole controller passes over real skill files, and
// the conversation lies in a real file where its provider keeps it.

// updatedCity is a city whose named session slept over an update.
type updatedCity struct {
	*hookRollCity
	home, skills string
	started      string // the fingerprint of the session's last start
	before       int    // runtime calls made before the update
	release      int
	wanted       func(*TemplateParams) // a change of the wanted session at every pass
}

// newUpdatedCity starts a named session of provider with the skills "same" and
// "mail", gives it a conversation on disk and stops it with its city.
func newUpdatedCity(t *testing.T, provider string) *updatedCity {
	t.Helper()
	home, pack := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", "")
	probe := staleResumeKeyProbe
	c := &updatedCity{home: home, skills: filepath.Join(pack, "skills"), wanted: func(*TemplateParams) {}}
	c.writeFile(t, filepath.Join(c.skills, "same", "SKILL.md"), "---\nname: same\ndescription: stays\n---\n")
	c.writeFile(t, filepath.Join(c.skills, "mail", "SKILL.md"), "---\nname: mail\ndescription: old\n---\n")
	c.writeFile(t, filepath.Join(pack, "prompt.md"), "the prompt of the old image")
	c.hookRollCity = newHookRollCity(t, provider, false, t.TempDir(), func(cfg *config.City) {
		cfg.PackSkillsDir = c.skills
		cfg.Agents[0].PromptTemplate = filepath.Join(pack, "prompt.md")
	})
	staleResumeKeyProbe = probe // these tests have the files themselves
	switch provider {
	case "claude":
		c.writeFile(t, c.claudeConversation(c.workDir), "{}\n")
	case "codex":
		c.writeCodexConversation(t, filepath.Join(home, ".codex", "sessions"), c.workDir)
	}
	if log := c.pass(); strings.Contains(log, "drift") {
		t.Fatalf("the session drifted before the update: %s", log)
	}
	c.sleep()
	c.set(map[string]string{"sleep_reason": "city-stop"})
	c.started = c.metadata("started_config_hash")
	c.before = len(c.env.sp.SnapshotCalls())
	c.writeFile(t, filepath.Join(pack, "prompt.md"), "the prompt of the new image")
	return c
}

func (c *updatedCity) claudeConversation(workDir string) string {
	return filepath.Join(c.home, ".claude", "projects", sessionlog.ProjectSlug(workDir), hookRollConversation+".jsonl")
}

func (c *updatedCity) writeCodexConversation(t *testing.T, root, workDir string) {
	t.Helper()
	c.writeFile(t, filepath.Join(root, "2026", "12", "27", "rollout-2026-12-27T10-00-00-"+hookRollConversation+".jsonl"),
		fmt.Sprintf(`{"timestamp":"2026-12-27T10:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", hookRollConversation, workDir))
}

func (c *updatedCity) writeFile(t *testing.T, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (c *updatedCity) changeSkill(t *testing.T) {
	t.Helper()
	c.release++
	c.writeFile(t, filepath.Join(c.skills, "mail", "SKILL.md"), fmt.Sprintf("---\nname: mail\ndescription: release %d\n---\n", c.release))
}

// refuseStarts changes a skill and lets pre_start refuse every start of the next
// passes. The next update comes while the session is down.
func (c *updatedCity) refuseStarts(t *testing.T) {
	t.Helper()
	c.changeSkill(t)
	c.env.sp.StartErrors[c.name] = runtime.PreStartFailed(errors.New("exit status 1"))
	log, _, _ := c.passes(2)
	delete(c.env.sp.StartErrors, c.name)
	c.wantFailedStart(t, log)
}

// dieAfterStart changes a skill, and the session that resumed ends ten seconds
// after its start. The next update comes while it is down.
func (c *updatedCity) dieAfterStart(t *testing.T) {
	t.Helper()
	c.changeSkill(t)
	log := c.pass() + c.pass()
	if got := c.env.sp.LastStartConfig(c.name); got == nil || !strings.Contains(got.Command, "--resume "+hookRollConversation) {
		t.Fatalf("the session did not resume: %s", log)
	}
	if err := c.env.sp.Stop(c.name); err != nil {
		t.Fatal(err)
	}
	c.wantFailedStart(t, log+c.pass())
}

func (c *updatedCity) wantFailedStart(t *testing.T, log string) {
	t.Helper()
	if attempts, key := c.metadata("wake_attempts"), c.metadata("session_key"); attempts == "" || attempts == "0" || key != hookRollConversation {
		t.Fatalf("wake_attempts %q, session_key %q, want a counted failure and the conversation: %s", attempts, key, log)
	}
	c.before = len(c.env.sp.SnapshotCalls())
	c.changeSkill(t)
}

// linkWorkDir gives the session's row a work folder behind a symbolic link, as
// in a box whose home is linked, and returns the folder it stands for.
func (c *updatedCity) linkWorkDir(t *testing.T) string {
	t.Helper()
	target, err := filepath.EvalSymlinks(c.workDir)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c.set(map[string]string{"work_dir": link})
	return target
}

// passes runs n controller passes a minute apart. It returns what gc wrote and
// the session's starts and stops since the update.
func (c *updatedCity) passes(n int) (log string, starts []runtime.Config, stops int) {
	for range n {
		log += c.pass(c.wanted)
		c.env.clk.Time = c.env.clk.Time.Add(time.Minute)
	}
	for _, call := range c.env.sp.SnapshotCalls()[c.before:] {
		switch {
		case call.Name != c.name:
		case call.Method == "Start":
			starts = append(starts, call.Config)
		case call.Method == "Stop":
			stops++
		}
	}
	return log, starts, stops
}

// An update that changed the session's configuration wakes it once, in the
// conversation it had, and the next passes find nothing left to do.
func TestUpdateKeepsTheConversationOfASleepingNamedSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		update   func(*testing.T, *updatedCity)
		want     string
	}{
		{name: "a skill changed", update: func(t *testing.T, c *updatedCity) { c.changeSkill(t) }},
		{name: "a skill came", update: func(t *testing.T, c *updatedCity) {
			c.writeFile(t, filepath.Join(c.skills, "chat", "SKILL.md"), "---\nname: chat\ndescription: new\n---\n")
		}},
		{name: "a skill went", update: func(t *testing.T, c *updatedCity) {
			if err := os.RemoveAll(filepath.Join(c.skills, "mail")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the box was cut off instead of stopped", update: func(t *testing.T, c *updatedCity) {
			c.changeSkill(t)
			c.set(map[string]string{"state": "active", "sleep_reason": "", "last_woke_at": c.env.clk.Now().Add(-time.Hour).UTC().Format(time.RFC3339)})
		}},
		{name: "another model of the provider", want: "/bin/echo --model later", update: func(_ *testing.T, c *updatedCity) {
			seat := c.env.cfg.Providers["seat"]
			seat.Command = "/bin/echo --model later"
			c.env.cfg.Providers["seat"] = seat
		}},
		{name: "from one claude provider to claude-opus", update: func(_ *testing.T, c *updatedCity) {
			c.env.cfg.Providers["claude-opus"] = c.env.cfg.Providers["seat"]
			c.env.cfg.Agents[0].Provider = "claude-opus"
		}},
		{name: "a row that still has the agent's earlier name", update: func(t *testing.T, c *updatedCity) {
			c.changeSkill(t)
			c.set(map[string]string{"template": "earlier-name"})
		}},
		{name: "the agent moved into a pack", update: func(_ *testing.T, c *updatedCity) {
			c.env.cfg.Agents[0].BindingName = "crew"
			c.env.cfg.NamedSessions[0] = config.NamedSession{Name: "worker", Template: "crew.worker", Mode: "always"}
		}},
		{name: "a second update before the start that its pre_start refused", update: func(t *testing.T, c *updatedCity) {
			c.refuseStarts(t)
		}},
		{name: "its last start delivered a skill that was incomplete then", update: func(t *testing.T, c *updatedCity) {
			source := sessionpkg.StartupContentSource{Path: filepath.Join(c.skills, "same")}
			source.Hash = startupSourceHash(source)
			content := sessionpkg.StartupContent{Sources: []sessionpkg.StartupContentSource{source}}
			content.Baseline = startupContentBaseline(sessionCoreConfigForHashInfo(c.desired[c.name], c.env.sessionInfo(c.id)))
			c.set(sessionpkg.StartupContentPatch(content))
			c.set(sessionpkg.StartupContentBaselinePatch(content))
			c.changeSkill(t)
		}},
		{name: "a second update before the start that a full disk stopped", update: func(t *testing.T, c *updatedCity) {
			c.changeSkill(t)
			c.starts(t, 2, errsBeforeLaunch["a full disk"], false)
			c.wantFailedStart(t, "")
		}},
		{name: "a work folder behind a link", update: func(t *testing.T, c *updatedCity) {
			c.writeFile(t, c.claudeConversation(c.linkWorkDir(t)), "{}\n")
			c.changeSkill(t)
		}},
		{name: "codex", provider: "codex", want: "/bin/echo resume ", update: func(t *testing.T, c *updatedCity) { c.changeSkill(t) }},
		{name: "codex with a work folder behind a link", provider: "codex", want: "/bin/echo resume ", update: func(t *testing.T, c *updatedCity) {
			c.writeCodexConversation(t, filepath.Join(c.home, ".codex", "sessions"), c.linkWorkDir(t))
			c.changeSkill(t)
		}},
		{name: "codex with a home of its own that the city observes", provider: "codex", want: "/bin/echo resume ", update: func(t *testing.T, c *updatedCity) {
			own := filepath.Join(c.home, "codex-home", "sessions")
			if err := os.RemoveAll(filepath.Join(c.home, ".codex")); err != nil {
				t.Fatal(err)
			}
			c.writeCodexConversation(t, own, c.workDir)
			c.env.cfg.Daemon.ObservePaths = []string{own}
			c.changeSkill(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := tc.provider
			if provider == "" {
				provider = "claude"
			}
			c := newUpdatedCity(t, provider)
			tc.update(t, c)

			log, starts, stops := c.passes(8)
			if len(starts) != 1 || stops != 0 {
				t.Fatalf("the update started the session %d times and stopped it %d times, want one start: %s", len(starts), stops, log)
			}
			for _, want := range []string{tc.want, hookRollConversation} {
				if !strings.Contains(starts[0].Command, want) || strings.Contains(starts[0].Command, "--session-id") {
					t.Errorf("start = %q, want it to resume with %q: %s", starts[0].Command, want, log)
				}
			}
			if !strings.Contains(starts[0].Nudge, "the prompt of the new image") {
				t.Errorf("the resumed session was told %q, want the new image's prompt", starts[0].Nudge)
			}
			if got := c.metadata("session_key"); got != hookRollConversation {
				t.Errorf("session_key = %q, want %q", got, hookRollConversation)
			}
			want := runtime.CoreFingerprint(sessionCoreConfigForHashInfo(c.desired[c.name], c.env.sessionInfo(c.id)))
			if got := c.metadata("started_config_hash"); got == c.started || got != want {
				t.Errorf("started_config_hash = %q, want the new %q, not the old %q", got, want, c.started)
			}
			if got := c.metadata("continuation_reset_pending"); got == "true" {
				t.Error("the kept conversation is marked for a reset")
			}
			if count := strings.Count(log, "keeping the conversation of "+c.name); count != 1 {
				t.Errorf("gc said %d times that it kept the conversation, want once: %s", count, log)
			}
		})
	}
}

// A session that nobody asks for keeps its conversation too, and stays asleep.
func TestUpdateDoesNotWakeAnOnDemandNamedSession(t *testing.T) {
	c := newUpdatedCity(t, "claude")
	c.env.cfg.NamedSessions[0].Mode = "on_demand"
	c.changeSkill(t)
	log, starts, _ := c.passes(4)
	if len(starts) != 0 {
		t.Errorf("the update started the session: %s", log)
	}
	if key, hash := c.metadata("session_key"), c.metadata("started_config_hash"); key != hookRollConversation || hash == c.started || hash == "" {
		t.Errorf("session_key %q, started_config_hash %q, want the conversation under the new fingerprint: %s", key, hash, log)
	}
	if count := strings.Count(log, "keeping the conversation of "); count != 1 {
		t.Errorf("gc said %d times that it kept the conversation, want once: %s", count, log)
	}
}

// Where the conversation cannot be taken up again the changed configuration
// starts a new one, as before, and gc says why.
func TestUpdateResetsAConversationThatCannotBeTakenUpAgain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		update   func(*testing.T, *updatedCity)
		reason   string
	}{
		{name: "another provider family", reason: "conversation_not_found", update: func(_ *testing.T, c *updatedCity) {
			base := "builtin:codex"
			c.env.cfg.Providers["later-seat"] = config.ProviderSpec{Base: &base, Command: "/bin/echo", ResumeCommand: "/bin/echo resume {{.SessionKey}}"}
			c.env.cfg.Agents[0].Provider = "later-seat"
		}},
		{name: "its file is gone", reason: "conversation_not_found", update: func(t *testing.T, c *updatedCity) {
			if err := os.Remove(c.claudeConversation(c.workDir)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "it died right after its last start", reason: "last_start_died", update: func(t *testing.T, c *updatedCity) {
			c.dieAfterStart(t)
		}},
		{name: "its starts died until a quarantine that is over", reason: "last_start_died", update: func(_ *testing.T, c *updatedCity) {
			c.set(map[string]string{
				"wake_attempts": "5", "sleep_reason": "quarantine", "failed_resumes": hookRollConversation + ":2",
				"quarantined_until": c.env.clk.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			})
		}},
		{name: "another agent behind the name", reason: "template_changed", update: func(_ *testing.T, c *updatedCity) {
			successor := c.env.cfg.Agents[0]
			successor.Name = "successor"
			c.env.cfg.Agents = append(c.env.cfg.Agents, successor)
			c.env.cfg.NamedSessions = []config.NamedSession{{Name: "worker", Template: "successor", Mode: "always"}}
		}},
		{name: "every wake is a new conversation", reason: "wake_mode_fresh", update: func(_ *testing.T, c *updatedCity) {
			c.env.cfg.Agents[0].WakeMode = "fresh"
		}},
		{name: "a provider that cannot resume", reason: "provider_cannot_resume", update: func(_ *testing.T, c *updatedCity) {
			c.env.cfg.Providers["seat"] = config.ProviderSpec{Command: "/bin/echo"}
		}},
		{name: "a transport that cannot resume", reason: "provider_cannot_resume", update: func(_ *testing.T, c *updatedCity) {
			c.wanted = func(tp *TemplateParams) { tp.IsACP = true }
		}},
		{name: "no conversation yet", provider: "codex", reason: "no_conversation", update: func(_ *testing.T, c *updatedCity) {
			c.set(map[string]string{"session_key": ""})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := tc.provider
			if provider == "" {
				provider = "claude"
			}
			c := newUpdatedCity(t, provider)
			c.changeSkill(t)
			tc.update(t, c)

			log, _, _ := c.passes(1)
			if key, hash, pending := c.metadata("session_key"), c.metadata("started_config_hash"), c.metadata("continuation_reset_pending"); key == hookRollConversation || hash != "" || pending != "true" {
				t.Errorf("session_key %q, started_config_hash %q, continuation_reset_pending %q, want a reset: %s", key, hash, pending, log)
			}
			if want := "new conversation for " + c.name + ": " + tc.reason; !strings.Contains(log, want) {
				t.Errorf("gc did not say %q: %s", want, log)
			}
			more, starts, _ := c.passes(4)
			if len(starts) != 1 || strings.Contains(starts[0].Command, hookRollConversation) {
				t.Errorf("starts = %+v, want one, in a new conversation: %s%s", starts, log, more)
			}
		})
	}
}

// Every update keeps the conversation, not only the first.
func TestUpdateAfterUpdateKeepsTheConversation(t *testing.T) {
	c := newUpdatedCity(t, "claude")
	for release := range 3 {
		c.changeSkill(t)
		log, starts, stops := c.passes(8)
		if len(starts) != 1 || stops != 0 || !strings.Contains(starts[0].Command, "--resume "+hookRollConversation) {
			t.Fatalf("update %d: starts %+v, %d stops, want one start that resumes: %s", release+1, starts, stops, log)
		}
		c.sleep()
		c.before = len(c.env.sp.SnapshotCalls())
	}
}

// starts runs passes until n starts were tried, or a start that does not resume
// the old conversation, and jumps over every quarantine. A start that err fails
// never reaches the provider. The others bring it up, and each one that resumes
// ends at once: during its start with atStart, else right after it. It returns
// how many resumed, the start of a new conversation and gc's log.
func (c *updatedCity) starts(t *testing.T, n int, err error, atStart bool) (resumed int, fresh *runtime.Config, log string) {
	t.Helper()
	options := c.env.startOptions
	defer func() { c.env.startOptions = options }()
	if atStart {
		c.env.startOptions = append(slices.Clone(options), withStartStabilityWaiter(func(context.Context, string) bool {
			if strings.Contains(c.env.sp.LastStartConfig(c.name).Command, hookRollConversation) {
				if err := c.env.sp.Stop(c.name); err != nil {
					t.Error(err)
				}
			}
			return true
		}))
	}
	if err != nil {
		c.env.sp.StartErrors[c.name] = err
		defer delete(c.env.sp.StartErrors, c.name)
	}
	for range 5 * n {
		if until, parseErr := time.Parse(time.RFC3339, c.metadata("quarantined_until")); parseErr == nil {
			c.env.clk.Time = until.Add(time.Second)
		}
		seen := len(c.env.sp.SnapshotCalls())
		log += c.pass()
		for _, call := range c.env.sp.SnapshotCalls()[seen:] {
			if call.Method != "Start" || call.Name != c.name {
				continue
			}
			if !strings.Contains(call.Config.Command, hookRollConversation) {
				return resumed, &call.Config, log
			}
			resumed++
			if err == nil && !atStart {
				if stopErr := c.env.sp.Stop(c.name); stopErr != nil {
					t.Fatal(stopErr)
				}
			}
		}
		if resumed == n {
			return resumed, nil, log + c.settle()
		}
	}
	return resumed, nil, log
}

// settle runs the pass that sees the end of the last start and no further start.
func (c *updatedCity) settle() string {
	c.env.sp.StartErrors[c.name] = runtime.NotLaunched(errors.New("no further start in this pass"))
	defer delete(c.env.sp.StartErrors, c.name)
	return c.pass()
}

// errsBeforeLaunch are failures in which the provider never ran.
var errsBeforeLaunch = map[string]error{
	"staging a file":         runtime.NotLaunched(errors.New("staging overlay: is a directory")),
	"a full disk":            runtime.NotLaunched(fmt.Errorf("creating session: %w", syscall.ENOSPC)),
	"no answer in time":      fmt.Errorf("starting session: %w", context.DeadlineExceeded),
	"refused in pre_start":   runtime.PreStartFailed(errors.New("exit status 1")),
	"the runtime was absent": runtime.NotLaunched(errors.New("tmux: no server running")),
}

// A start that failed before its launch says nothing about the conversation. It
// uses up no try, through a quarantine and over a further update.
func TestFailuresBeforeTheLaunchKeepTheConversation(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for name, startErr := range errsBeforeLaunch {
			if provider == "codex" && errors.Is(startErr, context.DeadlineExceeded) {
				continue // it may have run, and Codex has no count for a resume that hangs
			}
			t.Run(name+"/"+provider, func(t *testing.T) {
				c := newUpdatedCity(t, provider)
				c.changeSkill(t)
				tried, fresh, log := c.starts(t, 7, startErr, false)
				if tried != 7 || fresh != nil || c.metadata("session_key") != hookRollConversation {
					t.Fatalf("after %d failed starts: session_key %q, new conversation %+v, want 7 and the conversation: %s", tried, c.metadata("session_key"), fresh, log)
				}
				c.changeSkill(t)
				if until, err := time.Parse(time.RFC3339, c.metadata("quarantined_until")); err == nil {
					c.env.clk.Time = until.Add(time.Second)
				}
				c.before = len(c.env.sp.SnapshotCalls())
				more, starts, stops := c.passes(4)
				if len(starts) != 1 || stops != 0 || !strings.Contains(starts[0].Command, hookRollConversation) || strings.Contains(starts[0].Command, "--session-id") {
					t.Errorf("starts %+v, %d stops, want one start that resumes: %s", starts, stops, more)
				}
			})
		}
	}
}

// A wake that left its stamp and never came up, as when gc could not write the
// end of a start that failed, is no death of the conversation.
func TestWakeThatNeverCameUpKeepsTheConversation(t *testing.T) {
	c := newUpdatedCity(t, "claude")
	c.env.cfg.NamedSessions[0].Mode = "on_demand"
	c.env.clk.Time = c.env.clk.Time.Add(time.Hour)
	c.set(map[string]string{"sleep_reason": "", "last_woke_at": c.env.clk.Now().UTC().Format(time.RFC3339)})
	log := c.pass()
	if got := c.metadata("failed_resumes"); got != "" || c.metadata("wake_attempts") != "1" || c.metadata("session_key") != hookRollConversation {
		t.Errorf("failed_resumes %q, wake_attempts %q, session_key %q, want a counted wake and the conversation without a count: %s", got, c.metadata("wake_attempts"), c.metadata("session_key"), log)
	}
}

// A conversation that ends right after every start is given up at the third in a
// row, or the session would stay silent for good. It is given up once.
func TestConversationThatDiesAtEveryStartIsGivenUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider string
		atStart  bool
		between  error // two of these between the second and the third
		resumed  int
		said     int
	}{
		{name: "it ends after its start", resumed: 3, said: 1},
		{name: "it ends during its start", atStart: true, resumed: 3, said: 1},
		{name: "failures before the launch and a quarantine lie between", between: errsBeforeLaunch["a full disk"], resumed: 3, said: 1},
		{name: "codex, whose conversation goes at the first failure", provider: "codex", resumed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := tc.provider
			if provider == "" {
				provider = "claude"
			}
			c := newUpdatedCity(t, provider)
			c.changeSkill(t)
			died, log := 0, ""
			if tc.between != nil {
				died, _, log = c.starts(t, 2, nil, tc.atStart)
				if tried, fresh, more := c.starts(t, 3, tc.between, false); tried != 3 || fresh != nil || c.metadata("failed_resumes") != hookRollConversation+":2" {
					t.Fatalf("%d starts failed before the launch, failed_resumes %q, want 3 and a count of two: %s%s", tried, c.metadata("failed_resumes"), log, more)
				}
			}
			resumed, fresh, more := c.starts(t, 12, nil, tc.atStart)
			log += more
			if died += resumed; fresh == nil || died != tc.resumed {
				t.Fatalf("%d starts resumed, then %+v, want %d and then a new conversation: %s", died, fresh, tc.resumed, log)
			}
			if said := strings.Count(log, "gave up the conversation of "+c.name+" after 3 failed starts"); said != tc.said {
				t.Errorf("gc said %d times that it gave the conversation up, want %d: %s", said, tc.said, log)
			}
			kept, lines := c.metadata("given_up_conversations"), 0
			if kept != "" {
				lines = strings.Count(kept, "\n") + 1
			}
			if lines != tc.said || tc.said == 1 && !regexp.MustCompile(`^20\S+Z session_key="`+hookRollConversation+`" started_config_hash="[^"]+"$`).MatchString(kept) {
				t.Errorf("given_up_conversations = %q, want %d line with the time, the key and the hash", kept, tc.said)
			}
			key := c.metadata("session_key")
			c.before = len(c.env.sp.SnapshotCalls())
			more, starts, stops := c.passes(4)
			if len(starts) != 0 || stops != 0 || c.metadata("session_key") != key || key == hookRollConversation {
				t.Errorf("the new conversation %q: %d starts, %d stops, then %q: %s", key, len(starts), stops, c.metadata("session_key"), more)
			}
		})
	}
}

// Deaths that a good start parts are not added up.
func TestConversationSurvivesDeathsThatAGoodStartParts(t *testing.T) {
	c := newUpdatedCity(t, "claude")
	c.changeSkill(t)
	for range 2 {
		if resumed, fresh, log := c.starts(t, 2, nil, false); resumed != 2 || fresh != nil || c.metadata("failed_resumes") != hookRollConversation+":2" {
			t.Fatalf("%d starts resumed, then %+v, failed_resumes %q, want a count of two: %s", resumed, fresh, c.metadata("failed_resumes"), log)
		}
		if log, _, _ := c.passes(4); !c.env.sp.IsRunning(c.name) || c.metadata("failed_resumes") != "" {
			t.Fatalf("running %v, failed_resumes %q, want a session that lives and no count: %s", c.env.sp.IsRunning(c.name), c.metadata("failed_resumes"), log)
		}
		if err := c.env.sp.Stop(c.name); err != nil {
			t.Fatal(err)
		}
		c.env.clk.Time = c.env.clk.Time.Add(churnProductivityThreshold)
	}
	if key := c.metadata("session_key"); key != hookRollConversation {
		t.Errorf("session_key = %q, want %q", key, hookRollConversation)
	}
}

// metadataUpdates records each write of a row's metadata and fails it with err.
type metadataUpdates struct {
	beads.Store
	err    error
	writes []map[string]string
}

func (s *metadataUpdates) Update(id string, opts beads.UpdateOpts) error {
	s.writes = append(s.writes, opts.Metadata)
	if s.err != nil {
		return s.err
	}
	return s.Store.Update(id, opts)
}

func (s *metadataUpdates) SetMetadataBatch(id string, patch map[string]string) error {
	s.writes = append(s.writes, patch)
	return s.Store.SetMetadataBatch(id, patch)
}

// The key of a conversation that is given up goes onto the session's own record in
// the write that clears it, behind the lines that stand there. A write that fails
// clears nothing.
func TestGivenUpConversationStaysOnTheRecord(t *testing.T) {
	const earlier = `2026-01-01T00:00:00Z session_key="key-1" started_config_hash="hash-1"`
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name, before, want string
		err                error
	}{
		{name: "the first", want: `2026-01-02T03:04:05Z session_key="key-2" started_config_hash="hash-2"`},
		{name: "a second", before: earlier, want: earlier + "\n" + `2026-01-02T03:04:05Z session_key="key-2" started_config_hash="hash-2"`},
		{name: "a write that fails", before: earlier, want: earlier, err: errors.New("the store is away")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &metadataUpdates{Store: beads.NewMemStore(), err: tc.err}
			row, err := store.Create(beads.Bead{Type: sessionpkg.BeadType, Labels: []string{sessionpkg.LabelSession}, Metadata: map[string]string{
				"session_name": "mayor", "configured_named_session": "true", "session_key": "key-2", "started_config_hash": "hash-2",
				"failed_resumes": "key-2:2", "given_up_conversations": tc.before,
			}})
			if err != nil {
				t.Fatal(err)
			}
			front := sessionFrontDoor(store)
			info, err := front.Get(row.ID)
			if err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			got := countFailedResume(info, front, "mayor", &clock.Fake{Time: now}, &log)
			after, err := store.Get(row.ID)
			if err != nil {
				t.Fatal(err)
			}
			key, hash := "", ""
			if tc.err != nil {
				key, hash = "key-2", "hash-2"
			}
			if after.Metadata["given_up_conversations"] != tc.want || got.GivenUpConversations != tc.want {
				t.Errorf("given_up_conversations = %q on the record and %q in hand, want %q", after.Metadata["given_up_conversations"], got.GivenUpConversations, tc.want)
			}
			if after.Metadata["session_key"] != key || got.SessionKey != key || after.Metadata["started_config_hash"] != hash {
				t.Errorf("session_key = %q on the record and %q in hand, started_config_hash = %q, want %q and %q: %s",
					after.Metadata["session_key"], got.SessionKey, after.Metadata["started_config_hash"], key, hash, log.String())
			}
			if len(store.writes) != 1 {
				t.Errorf("%d writes, want one that clears the key and keeps it: %v", len(store.writes), store.writes)
			}
		})
	}
}

// The count belongs to one conversation, and to a configured named session.
func TestFailedResumesCountOneConversation(t *testing.T) {
	named := sessionpkg.Info{ID: "b1", SessionKey: "key-2", FailedResumes: "key-1:2", ConfiguredNamedSession: true}
	if got := sessionpkg.FailedResumes(named); got != 0 {
		t.Errorf("the count of another conversation = %d, want 0", got)
	}
	named.SessionKey = "key-1"
	if got := sessionpkg.FailedResumes(named); got != 2 {
		t.Errorf("the count = %d, want 2", got)
	}
	pool := named
	pool.ConfiguredNamedSession = false
	var log strings.Builder
	if got := countFailedResume(pool, sessionFrontDoor(newTestStore()), "pool-1", &clock.Fake{}, &log); got.SessionKey != "key-1" || log.Len() != 0 {
		t.Errorf("the pool session's key = %q, want it kept: %s", got.SessionKey, log.String())
	}
}
