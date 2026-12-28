package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sessionlog"
)

// These tests restart a city on an image that changed a named session's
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
		{name: "its last start delivered a skill that was incomplete then", update: func(t *testing.T, c *updatedCity) {
			source := sessionpkg.StartupContentSource{Path: filepath.Join(c.skills, "same")}
			source.Hash = startupSourceHash(source)
			content := sessionpkg.StartupContent{Sources: []sessionpkg.StartupContentSource{source}}
			content.Baseline = startupContentBaseline(sessionCoreConfigForHashInfo(c.desired[c.name], c.env.sessionInfo(c.id)))
			c.set(sessionpkg.StartupContentPatch(content))
			c.set(sessionpkg.StartupContentBaselinePatch(content))
			c.changeSkill(t)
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
				"wake_attempts": "5", "sleep_reason": "quarantine",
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

// hookRollCity is a city with one configured named session, driven by whole
// controller passes: desired state with its staging and probing, sync, reconcile.
type hookRollCity struct {
	t       *testing.T
	env     *reconcilerTestEnv
	path    string
	workDir string
	desired map[string]TemplateParams
	name    string
	id      string
}

const hookRollConversation = "conversation-1"

// newHookRollCity starts the session under the hook files of overlayDir, in a city
// with the given changes. It has a saved conversation.
func newHookRollCity(t *testing.T, provider string, install bool, overlayDir string, changes ...func(*config.City)) *hookRollCity {
	t.Helper()
	// The provider still has the saved conversation on its disk.
	prevProbe := staleResumeKeyProbe
	staleResumeKeyProbe = func(_, _, _ string) (present, probeable bool) { return true, true }
	t.Cleanup(func() { staleResumeKeyProbe = prevProbe })
	base := "builtin:" + provider
	seat := config.ProviderSpec{Base: &base, Command: "/bin/echo"}
	if provider == "codex" {
		seat.ResumeCommand = "/bin/echo resume {{.SessionKey}}" // a wrapped Codex has to name its own
	}
	agent := config.Agent{Name: "worker", Provider: "seat", Session: "tmux", WorkDir: "seat", MaxActiveSessions: intPtr(1)}
	if install {
		agent.InstallAgentHooks = []string{provider}
	}
	c := &hookRollCity{t: t, env: newReconcilerTestEnv(), path: t.TempDir()}
	c.workDir = filepath.Join(c.path, "seat")
	c.env.cfg = &config.City{
		Workspace:       config.Workspace{Name: "test-city"},
		Providers:       map[string]config.ProviderSpec{"seat": seat},
		Agents:          []config.Agent{agent},
		NamedSessions:   []config.NamedSession{{Template: "worker", Mode: "always"}},
		PackOverlayDirs: []string{overlayDir},
	}
	for _, change := range changes {
		change(c.env.cfg)
	}
	c.name = config.NamedSessionRuntimeName("test-city", c.env.cfg.Workspace, "worker")
	log := c.pass()
	if !c.env.sp.IsRunning(c.name) {
		t.Fatalf("the session did not start: %s", log)
	}
	rows, err := loadSessionBeads(c.env.store)
	if err != nil || len(rows) != 1 {
		t.Fatalf("session rows = %d, err %v", len(rows), err)
	}
	c.id = rows[0].ID
	c.set(map[string]string{"session_key": hookRollConversation})
	return c
}

func (c *hookRollCity) sleep() {
	c.t.Helper()
	if err := c.env.sp.Stop(c.name); err != nil {
		c.t.Fatal(err)
	}
	c.set(map[string]string{"state": "asleep", "sleep_reason": "idle", "last_woke_at": ""})
}

func (c *hookRollCity) set(metadata map[string]string) {
	c.t.Helper()
	if err := c.env.store.SetMetadataBatch(c.id, metadata); err != nil {
		c.t.Fatal(err)
	}
}

func (c *hookRollCity) metadata(key string) string {
	c.t.Helper()
	row, err := c.env.store.Get(c.id)
	if err != nil {
		c.t.Fatal(err)
	}
	return row.Metadata[key]
}

// pass runs one controller pass and returns what it wrote to the error log. Each
// change is made to the desired session between the probe and the comparison.
func (c *hookRollCity) pass(changes ...func(*TemplateParams)) string {
	c.t.Helper()
	var stderr bytes.Buffer
	env := c.env
	c.desired = buildDesiredState("test-city", c.path, env.clk.Now(), env.cfg, env.sp, env.store, &stderr).State
	for _, change := range changes {
		tp := c.desired[c.name]
		change(&tp)
		c.desired[c.name] = tp
	}
	names := configuredSessionNames(env.cfg, "test-city", env.store)
	syncSessionBeads(c.path, env.store, c.desired, env.sp, names, env.cfg, env.clk, io.Discard, true)
	rows, err := loadSessionBeads(env.store)
	if err != nil {
		c.t.Fatal(err)
	}
	reconcileSessionBeadsAtPath(c.t.Context(), c.path, rows, c.desired, names, env.cfg, env.sp, env.store, newDrainOps(env.sp), nil, nil, nil, env.dt,
		nil, false, nil, "test-city", nil, env.clk, env.rec, 0, 0, io.Discard, &stderr, env.startOptions...)
	env.clk.Time = env.clk.Now().Add(10 * time.Second)
	return stderr.String()
}
