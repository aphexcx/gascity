package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func TestReconcilerRebaselinesGeneratedHookAdditionOnce(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addDesired("worker", "worker", true)
	tp := env.desiredState["worker"]
	tp.WorkDir = t.TempDir()
	tp.Hints.ProviderName = "codex"
	tp.Hints.PackOverlayDirs = []string{seedCodexOverlay(t)}
	tp.Hints.InstallAgentHooks = []string{"pi"}
	laterOverlay := t.TempDir()
	laterSource := filepath.Join(laterOverlay, "per-provider", "pi", ".pi", "extensions", "gc-hooks.js")
	if err := os.MkdirAll(filepath.Dir(laterSource), 0o700); err != nil {
		t.Fatal(err)
	}
	tp.Hints.PackOverlayDirs = append(tp.Hints.PackOverlayDirs, laterOverlay)
	before := templateParamsToConfig(tp)
	sess := env.createSessionBead("worker", "worker")
	env.markSessionActive(&sess)
	baseline, err := sessionHashRebaselineMetadata(before)
	if err != nil {
		t.Fatal(err)
	}
	env.setSessionMetadata(&sess, baseline)
	// A separate overlay changes after startup, before its first probe. Repair
	// of the delayed Codex hook must not turn this new source into baseline data.
	if err := os.WriteFile(laterSource, []byte("export default function gcHooks() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.StageSessionWorkDirWithWarnings(before, io.Discard); err != nil {
		t.Fatal(err)
	}
	tp.Hints.CopyFiles = stageHookFiles(nil, tp.WorkDir, tp.WorkDir, []string{"codex"})
	// A simultaneous live edit must still run after the core-only repair.
	tp.Hints.SessionLive = []string{"echo updated live configuration"}
	env.desiredState["worker"] = tp
	env.reconcile([]beads.Bead{sess})
	if ds := env.dt.get(sess.ID); ds != nil {
		t.Fatalf("generated hook drained live session: %+v; %s", ds, env.stderr.String())
	}
	if count := strings.Count(env.stderr.String(), "rebaselined generated hooks for worker"); count != 1 {
		t.Fatalf("rebaseline count=%d; %s", count, env.stderr.String())
	}
	updated, err := env.store.Get(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Metadata["started_config_hash"] != runtime.CoreFingerprint(templateParamsToConfig(tp)) {
		t.Fatal("baseline was not persisted")
	}
	for _, key := range []string{"live_hash", "started_live_hash"} {
		if updated.Metadata[key] != baseline[key] {
			t.Fatalf("generated-hook repair overwrote unapplied %s", key)
		}
	}
	env.reconcile([]beads.Bead{updated})
	if count := strings.Count(env.stderr.String(), "rebaselined generated hooks for worker"); count != 1 {
		t.Fatalf("repeated rebaseline: %s", env.stderr.String())
	}
	liveRuns := 0
	for _, call := range env.sp.SnapshotCalls() {
		if call.Method == "RunLive" {
			liveRuns++
		}
	}
	if liveRuns != 1 {
		t.Fatalf("live update executions=%d, want 1", liveRuns)
	}
	updated, err = env.store.Get(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	tp.Hints.CopyFiles = stageHookFiles(nil, tp.WorkDir, tp.WorkDir, []string{"codex", "pi"})
	env.desiredState["worker"] = tp
	env.reconcile([]beads.Bead{updated})
	if ds := env.dt.get(sess.ID); ds == nil {
		t.Fatalf("repair replaced startup evidence for the later overlay: %s", env.stderr.String())
	}
}

func TestGeneratedHookAdditionDoesNotMaskOperatorDrift(t *testing.T) {
	before := runtime.Config{WorkDir: t.TempDir(), ProviderName: "codex", Command: "original", PackOverlayDirs: []string{seedCodexOverlay(t)}}
	stored := runtime.CoreFingerprint(before)
	breakdown, err := json.Marshal(runtime.CoreFingerprintBreakdown(before))
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.StageSessionWorkDirWithWarnings(before, io.Discard); err != nil {
		t.Fatal(err)
	}
	current := before
	current.CopyFiles = stageHookFiles(nil, before.WorkDir, before.WorkDir, []string{"codex"})
	if !generatedHookFilesAdded(stored, string(breakdown), current) {
		t.Fatal("fixture did not identify generated hook")
	}
	for _, kind := range []string{"command", "content", "source", "foreign", "missing breakdown", "missing source evidence", "removal", "changed overlay"} {
		t.Run(kind, func(t *testing.T) {
			changed := current
			changed.CopyFiles = append([]runtime.CopyEntry(nil), current.CopyFiles...)
			oldJSON, oldHash := string(breakdown), stored
			switch kind {
			case "command":
				changed.Command = "operator change"
			case "content":
				changed.CopyFiles[0].ContentHash = "operator change"
			case "source":
				changed.CopyFiles[0].Src = filepath.Join(t.TempDir(), ".codex", "hooks.json")
			case "foreign":
				changed.CopyFiles = append(changed.CopyFiles, runtime.CopyEntry{Src: "foreign", RelDst: "foreign"})
			case "missing breakdown":
				oldJSON = ""
			case "missing source evidence":
				var old runtime.BreakdownV1
				if err := json.Unmarshal(breakdown, &old); err != nil {
					t.Fatal(err)
				}
				old.OverlaySources = nil
				data, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				oldJSON = string(data)
			case "changed overlay":
				source := filepath.Join(before.PackOverlayDirs[0], "per-provider", "codex", ".codex", "hooks.json")
				if err := os.WriteFile(source, []byte(`{"hooks":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				changed.CopyFiles[0].ContentHash = runtime.HashHookSettingsContent(source, ".codex/hooks.json")
			case "removal":
				withOld := before
				withOld.CopyFiles = []runtime.CopyEntry{{Src: "old", RelDst: "old"}}
				oldHash = runtime.CoreFingerprint(withOld)
				data, err := json.Marshal(runtime.CoreFingerprintBreakdown(withOld))
				if err != nil {
					t.Fatal(err)
				}
				oldJSON = string(data)
			}
			if generatedHookFilesAdded(oldHash, oldJSON, changed) {
				t.Fatal("operator drift was exempted")
			}
		})
	}
}

func TestReconcilerDrainsNewOverlayHookSource(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			env := newReconcilerTestEnv()
			env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
			env.addDesired("worker", "worker", true)
			tp := env.desiredState["worker"]
			tp.WorkDir = t.TempDir()
			tp.Hints.ProviderName = "pi"
			overlayDir := t.TempDir()
			if kind == "symlink" {
				if err := os.MkdirAll(filepath.Join(overlayDir, "per-provider"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Join(overlayDir, "per-provider", "pi")); err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(overlayDir, "per-provider", "pi", ".pi", "extensions", "gc-hooks.js")
			if err := os.MkdirAll(filepath.Dir(source), 0o700); err != nil {
				t.Fatal(err)
			}
			tp.Hints.PackOverlayDirs = []string{overlayDir}
			before := templateParamsToConfig(tp)
			sess := env.createSessionBead("worker", "worker")
			env.markSessionActive(&sess)
			baseline, err := sessionHashRebaselineMetadata(before)
			if err != nil {
				t.Fatal(err)
			}
			env.setSessionMetadata(&sess, baseline)
			// This extension did not exist when the running process loaded its hooks.
			if err := os.WriteFile(source, []byte("export default function gcHooks() {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := runtime.StageSessionWorkDirWithWarnings(before, io.Discard); err != nil {
				t.Fatal(err)
			}
			tp.Hints.CopyFiles = stageHookFiles(nil, tp.WorkDir, tp.WorkDir, []string{"pi"})
			env.desiredState["worker"] = tp
			env.reconcile([]beads.Bead{sess})
			if ds := env.dt.get(sess.ID); ds == nil {
				t.Fatalf("new startup-loaded extension did not drain: %s", env.stderr.String())
			}
			if strings.Contains(env.stderr.String(), "rebaselined generated hooks") || !strings.Contains(env.stderr.String(), "config-drift") {
				t.Fatalf("new overlay source was silently accepted: %s", env.stderr.String())
			}
		})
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
	runtime runtime.Provider // what the passes start sessions on, env.sp when nil
	async   bool             // the starts run beside the passes, as in the controller
	ctx     context.Context  // the controller's own, the test's when nil
	work    []beads.Bead     // the tickets the passes find assigned
	routed  bool             // the passes find routed work for the session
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

// wantResume runs passes until the session is awake and checks that it went on
// with its conversation. It returns log with what these passes wrote.
func (c *hookRollCity) wantResume(log string) string {
	c.t.Helper()
	for range 3 {
		log += c.pass()
	}
	if !c.env.sp.IsRunning(c.name) {
		c.t.Fatalf("the session did not wake: %s", log)
	}
	if got := c.env.sp.LastStartConfig(c.name).Command; !strings.Contains(got, " --session "+hookRollConversation) {
		c.t.Errorf("the wake ran %q, want it to resume %s", got, hookRollConversation)
	}
	return log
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
	var stderr synchronizedBuffer
	env := c.env
	options, starts := env.startOptions, &asyncStartTracker{}
	if c.async {
		options = append(slices.Clone(options), withAsyncStartExecution(), withAsyncStartTracker(starts))
	}
	sp := c.runtime
	if sp == nil {
		sp = env.sp
	}
	c.desired = buildDesiredState("test-city", c.path, env.clk.Now(), env.cfg, sp, env.store, &stderr).State
	for _, change := range changes {
		tp := c.desired[c.name]
		change(&tp)
		c.desired[c.name] = tp
	}
	names := configuredSessionNames(env.cfg, "test-city", env.store)
	syncSessionBeads(c.path, env.store, c.desired, sp, names, env.cfg, env.clk, io.Discard, true)
	rows, err := loadSessionBeads(env.store)
	if err != nil {
		c.t.Fatal(err)
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = c.t.Context()
	}
	snap := newSessionBeadSnapshotFromReconcileRows(sessionpkg.ReconcileRowsFromBeads(rows))
	reconcileSessionBeadsAtPathWithNamedDemand(ctx, c.path, snap.OpenForReconcile(), snap, c.desired, names, env.cfg, sp, env.store, newDrainOps(sp), c.work, nil, nil, env.dt,
		nil, nil, nil, map[string]bool{"worker": c.routed}, false, nil, "test-city", nil, env.clk, env.rec, 0, 0, io.Discard, &stderr, options...)
	if !starts.wait(time.Minute) {
		c.t.Fatalf("a start did not end: %s", stderr.String())
	}
	env.clk.Time = env.clk.Now().Add(10 * time.Second)
	return stderr.String()
}

// startedOn makes the session one whose last start found text at rel: an install
// of today's gc has no other way to leave behind what an earlier one wrote.
func (c *hookRollCity) startedOn(rel string, text []byte) {
	c.t.Helper()
	file := filepath.Join(c.workDir, filepath.FromSlash(rel))
	if err := os.WriteFile(file, text, 0o644); err != nil {
		c.t.Fatal(err)
	}
	tp := c.desired[c.name]
	tp.Hints.CopyFiles = slices.Clone(tp.Hints.CopyFiles)
	at := slices.IndexFunc(tp.Hints.CopyFiles, func(entry runtime.CopyEntry) bool { return entry.Src == file })
	if at < 0 {
		c.t.Fatalf("%s is not probed: %+v", rel, tp.Hints.CopyFiles)
	}
	tp.Hints.CopyFiles[at].ContentHash = runtime.HashHookSettingsContent(file, rel)
	hashes, err := sessionHashRebaselineMetadata(sessionCoreConfigForHashInfo(tp, c.env.sessionInfo(c.id)))
	if err != nil {
		c.t.Fatal(err)
	}
	c.set(hashes)
}

func (c *hookRollCity) hookFile(rel string) string {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.workDir, filepath.FromSlash(rel)))
	if err != nil {
		c.t.Fatal(err)
	}
	return string(data)
}

// bundledHookTemplate returns the template gc ships for one hook file.
func bundledHookTemplate(t *testing.T, provider, rel string) []byte {
	t.Helper()
	data, err := core.PackFS.ReadFile(path.Join("overlay", "per-provider", provider, rel))
	if err != nil {
		t.Fatalf("no bundled template for %s: %v", rel, err)
	}
	return data
}

// hookOverlay writes the bundled overlay of provider into a folder of its own, as
// a release does with its pack, with text in place of the template at rel.
func hookOverlay(t *testing.T, provider, rel string, text []byte) string {
	t.Helper()
	dir := t.TempDir()
	root := path.Join("overlay", "per-provider", provider)
	err := iofs.WalkDir(core.PackFS, root, func(name string, entry iofs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := core.PackFS.ReadFile(name)
		if err != nil {
			return err
		}
		if name == path.Join(root, rel) {
			data = text
		}
		dst := filepath.Join(dir, "per-provider", provider, filepath.FromSlash(strings.TrimPrefix(name, root+"/")))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

var hookVersionPattern = regexp.MustCompile(`\b(GC_[A-Z]+_HOOK_VERSION)(\s*=\s*)([0-9]+)\b`)

// hookTemplateVersion returns the version a hook template carries, 0 for none.
func hookTemplateVersion(t *testing.T, text []byte) int {
	t.Helper()
	match := hookVersionPattern.FindSubmatch(text)
	if match == nil {
		return 0
	}
	version, err := strconv.Atoi(string(match[3]))
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// earlierHookText returns text as an earlier release had it: one version lower,
// or, for a file without a version, with a line gc knows as its own older one.
func earlierHookText(t *testing.T, rel string, text []byte) []byte {
	t.Helper()
	if version := hookTemplateVersion(t, text); version > 0 {
		return hookVersionPattern.ReplaceAll(text, []byte("${1}${2}"+strconv.Itoa(version-1)))
	}
	replace := func(old, earlier string) []byte {
		if !bytes.Contains(text, []byte(old)) {
			t.Fatalf("%s has no %q to take back", rel, old)
		}
		return bytes.ReplaceAll(text, []byte(old), []byte(earlier))
	}
	switch path.Ext(rel) {
	case ".json":
		if rel == ".cursor/hooks.json" {
			text = replace(strings.ReplaceAll(overlay.GCBinGuard, `"`, `\"`), "")
			text = replace(`export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"; if [ -n \"${BD_BIN:-}\" ]; then export PATH=\"${BD_BIN%/*}:$PATH\"; fi; `,
				`export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && `)
			return replace(`\"${GC_BIN:-gc}\"`, "gc")
		}
		return replace("hook run --timeout 15s --timeout-exit-code 0 -- ", "")
	default:
		return append([]byte("# earlier\n"), text...)
	}
}

// A release changes a hook template. The first pass under it writes the new text
// into the work folder of a sleeping named session before it takes the session's
// fingerprint. That is no change of the session's configuration: it keeps its
// conversation, and its next wake goes on with it.
func TestAsleepNamedSessionResumesAfterHookTemplateChange(t *testing.T) {
	for _, tc := range []struct {
		provider, rel string
		install       bool
	}{
		{provider: "pi", rel: ".pi/extensions/gc-hooks.js"},                            // carries a version
		{provider: "kimi", rel: ".kimi/hooks/gascity-session-start.py", install: true}, // carries none
	} {
		t.Run(tc.provider, func(t *testing.T) {
			bundled := bundledHookTemplate(t, tc.provider, tc.rel)
			earlier := earlierHookText(t, tc.rel, bundled)
			c := newHookRollCity(t, tc.provider, tc.install, hookOverlay(t, tc.provider, tc.rel, earlier))
			if c.hookFile(tc.rel) != string(earlier) {
				t.Fatal("the session did not start on the earlier hook file")
			}
			startedHash := c.metadata("started_config_hash")
			c.sleep()

			c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, tc.provider, tc.rel, bundled)}
			log := c.pass()

			if c.hookFile(tc.rel) != string(bundled) {
				t.Fatal("the pass did not write the new hook file")
			}
			if got := c.metadata("session_key"); got != hookRollConversation {
				t.Errorf("session_key after the first pass = %q, want %q", got, hookRollConversation)
			}
			current := runtime.CoreFingerprint(sessionCoreConfigForHashInfo(c.desired[c.name], c.env.sessionInfo(c.id)))
			if got := c.metadata("started_config_hash"); got != current || got == startedHash {
				t.Errorf("started_config_hash = %q, want the new content's %q (started on %q)", got, current, startedHash)
			}
			log = c.wantResume(log)
			if got := strings.Count(log, "rebaselined generated hooks for "+c.name); got != 1 {
				t.Errorf("the repair was reported %d times, want once: %s", got, log)
			}
		})
	}
}

// Without room for the comparison nobody can say whether the changed hook file is
// gc's own. A conversation is not given up on that: neither by a reset nor by a
// start that would meet the same fault. The session waits for a pass that can tell.
func TestAsleepNamedSessionResumesWhenHookFilesCannotBeCompared(t *testing.T) {
	const rel = ".kimi/hooks/gascity-session-start.py"
	bundled := bundledHookTemplate(t, "kimi", rel)
	c := newHookRollCity(t, "kimi", true, hookOverlay(t, "kimi", rel, earlierHookText(t, rel, bundled)))
	c.sleep()
	c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, "kimi", rel, bundled)}
	tmp := os.TempDir()
	t.Setenv("TMPDIR", filepath.Join(c.path, "no-such-folder"))

	log := c.pass() + c.pass()

	if got := c.metadata("session_key"); got != hookRollConversation {
		t.Errorf("session_key = %q, want %q", got, hookRollConversation)
	}
	if c.env.sp.IsRunning(c.name) {
		t.Error("the session was started while its hook files could not be compared")
	}
	if got := strings.Count(log, "leaving "+c.name+" asleep for this pass"); got != 2 {
		t.Errorf("the failed comparison was reported %d times in two passes: %s", got, log)
	}
	t.Setenv("TMPDIR", tmp)
	c.wantResume(log)
}

// What a running session loaded cannot be told from the files, so a hook file
// that a release changed under it is still drift.
func TestRunningNamedSessionHookChangeIsDrift(t *testing.T) {
	const rel = ".kimi/hooks/gascity-session-start.py"
	bundled := bundledHookTemplate(t, "kimi", rel)
	c := newHookRollCity(t, "kimi", true, hookOverlay(t, "kimi", rel, earlierHookText(t, rel, bundled)))
	c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, "kimi", rel, bundled)}

	log := c.pass()

	if strings.Contains(log, "rebaselined") || !strings.Contains(log, "config-drift "+c.name) {
		t.Errorf("the change was accepted under a running session: %s", log)
	}
}

// Every hook file a pass can probe, with and without install_agent_hooks. Where
// the pass brings the file to today's text, the sleeping session keeps its
// conversation; where it leaves the file to the session's next start, nothing
// changes at all. A template edited in the tree is walked here with its new text.
func TestAsleepNamedSessionKeepsConversationForEveryHookFile(t *testing.T) {
	// Only a session's start merges these.
	leftToStart := []string{".gemini/settings.json", ".github/hooks/gascity.json"}
	// Only the install of install_agent_hooks writes these over.
	leftWithoutInstall := []string{".codex/hooks.json", ".agents/hooks.json", ".cursor/hooks.json"}
	for _, provider := range orderedWorkDirHookProviders {
		for _, rel := range provider.relPaths {
			for _, install := range []bool{false, true} {
				t.Run(provider.name+"/"+path.Base(rel)+"/install="+strconv.FormatBool(install), func(t *testing.T) {
					bundled := bundledHookTemplate(t, provider.name, rel)
					earlier := earlierHookText(t, rel, bundled)
					c := newHookRollCity(t, provider.name, install, hookOverlay(t, provider.name, rel, earlier))
					c.sleep()
					c.startedOn(rel, earlier)

					c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, provider.name, rel, bundled)}
					log := c.pass()

					wantLines := 1
					if slices.Contains(leftToStart, rel) || !install && slices.Contains(leftWithoutInstall, rel) {
						wantLines = 0
					}
					if rewritten := c.hookFile(rel) != string(earlier); rewritten != (wantLines == 1) {
						t.Fatalf("the pass rewrote the file: %v, want %v", rewritten, wantLines == 1)
					}
					if got := c.metadata("session_key"); got != hookRollConversation {
						t.Errorf("session_key = %q, want %q", got, hookRollConversation)
					}
					current := runtime.CoreFingerprint(sessionCoreConfigForHashInfo(c.desired[c.name], c.env.sessionInfo(c.id)))
					if got := c.metadata("started_config_hash"); got != current {
						t.Errorf("started_config_hash = %q, want %q", got, current)
					}
					if got := strings.Count(log, "rebaselined generated hooks for "+c.name); got != wantLines {
						t.Errorf("the repair was reported %d times, want %d: %s", got, wantLines, log)
					}
				})
			}
		}
	}
}

// underOwnName gives the session a provider that has the name of its hook slot.
// Such a name in install_agent_hooks adds nothing to the slots a fingerprint
// holds, so the fingerprint does not see it come or go. Only Kimi's start command
// changes with it.
func underOwnName(provider string) func(*config.City) {
	return func(city *config.City) {
		city.Providers = map[string]config.ProviderSpec{provider: city.Providers["seat"]}
		city.Agents[0].Provider = provider
	}
}

// installHooks sets the agent's install_agent_hooks, as an edit of the city's
// configuration does.
func (c *hookRollCity) installHooks(providers ...string) {
	c.env.cfg.Agents[0].InstallAgentHooks = providers
}

// Somebody switches on install_agent_hooks for the session's own provider while it
// sleeps. The next pass binds the hook file to the city, and the file then holds
// just what gc writes. That is still a change of the session's configuration: the
// session starts afresh, as after any other.
func TestAsleepNamedSessionStartsAfreshAfterHookInstallIsSwitchedOn(t *testing.T) {
	const rel = ".codex/hooks.json"
	c := newHookRollCity(t, "codex", false, hookOverlay(t, "codex", rel, bundledHookTemplate(t, "codex", rel)), underOwnName("codex"))
	started := c.hookFile(rel)
	c.sleep()

	c.installHooks("codex")
	log := c.pass()

	if c.hookFile(rel) == started {
		t.Fatal("the pass did not install the hook file")
	}
	c.wantReset(log)
	for range 3 {
		log += c.pass()
	}
	if !c.env.sp.IsRunning(c.name) {
		t.Fatalf("the session did not wake: %s", log)
	}
	if got := c.env.sp.LastStartConfig(c.name).Command; strings.Contains(got, hookRollConversation) {
		t.Errorf("the wake ran %q, want a start without the earlier conversation", got)
	}
}

// A release changes a hook template and somebody switched install_agent_hooks on
// or off for the session's own provider since its start. Where a pass rewrites the
// file, the session is reset. Where it leaves the file alone nothing happens, and
// with the same setting the conversation is kept.
func TestAsleepNamedSessionHookChangeWithChangedInstall(t *testing.T) {
	for _, provider := range orderedWorkDirHookProviders {
		rel := provider.relPaths[0]
		for _, installs := range [][2]bool{{false, true}, {true, false}, {false, false}, {true, true}} {
			changed := installs[0] != installs[1]
			if !changed && provider.name != "codex" && provider.name != "pi" {
				continue // one file gc merges and one it writes whole
			}
			t.Run(fmt.Sprintf("%s/install=%t then %t", provider.name, installs[0], installs[1]), func(t *testing.T) {
				bundled := bundledHookTemplate(t, provider.name, rel)
				earlier := earlierHookText(t, rel, bundled)
				c := newHookRollCity(t, provider.name, installs[0], hookOverlay(t, provider.name, rel, earlier), underOwnName(provider.name))
				c.sleep()
				c.startedOn(rel, earlier)
				startedHash := c.metadata("started_config_hash")

				c.installHooks()
				if installs[1] {
					c.installHooks(provider.name)
				}
				c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, provider.name, rel, bundled)}
				log := c.pass()

				rewritten := c.hookFile(rel) != string(earlier)
				// A pass writes a file gc merges only through its install. From these
				// earlier texts it leaves Gemini's and Copilot's to the session's start.
				want := !overlay.IsMergeablePath(rel) || installs[1] && provider.name != "gemini" && provider.name != "copilot"
				if rewritten != want {
					t.Fatalf("the pass rewrote the file: %t, want %t", rewritten, want)
				}
				if changed && rewritten {
					c.wantReset(log)
					return
				}
				if got := c.metadata("session_key"); got != hookRollConversation {
					t.Errorf("session_key = %q, want %q: %s", got, hookRollConversation, log)
				}
				if moved := c.metadata("started_config_hash") != startedHash; moved != rewritten {
					t.Errorf("the stored hash moved: %t, want %t: %s", moved, rewritten, log)
				}
			})
		}
	}
}

const piHookFile = ".pi/extensions/gc-hooks.js"

// earlierPiRelease writes the overlay of a release that shipped Pi's hook file some
// versions before today's.
func earlierPiRelease(t *testing.T, versions int) string {
	t.Helper()
	text := bundledHookTemplate(t, "pi", piHookFile)
	for range versions {
		text = earlierHookText(t, piHookFile, text)
	}
	return hookOverlay(t, "pi", piHookFile, text)
}

// A session can sleep through several releases. Each repair keeps the record of
// the start for the next one: the same setting keeps the conversation again, and a
// changed one still resets the session.
func TestAsleepNamedSessionHookInstallIsRememberedOverRepairs(t *testing.T) {
	for _, switched := range []bool{false, true} {
		t.Run("switched on="+strconv.FormatBool(switched), func(t *testing.T) {
			c := newHookRollCity(t, "pi", false, earlierPiRelease(t, 3), underOwnName("pi"))
			c.sleep()
			var log string
			for versions := 2; versions > 0; versions-- {
				c.env.cfg.PackOverlayDirs = []string{earlierPiRelease(t, versions)}
				log += c.pass()
			}
			if got := strings.Count(log, "rebaselined generated hooks for "+c.name); got != 2 || c.metadata("session_key") != hookRollConversation {
				t.Fatalf("%d repairs in two releases, session_key %q: %s", got, c.metadata("session_key"), log)
			}

			if switched {
				c.installHooks("pi")
			}
			c.env.cfg.PackOverlayDirs = []string{earlierPiRelease(t, 0)}
			log = c.pass()

			if switched {
				c.wantReset(log)
				return
			}
			c.wantResume(log)
		})
	}
}

// The setting can name several providers, and the workspace can set it for every
// agent. The same names in another order are no change, one name less is.
func TestAsleepNamedSessionHookChangeWithSeveralInstalls(t *testing.T) {
	for _, tc := range []struct {
		name  string
		today []string
		reset bool
	}{
		{name: "other order", today: []string{"pi", "codex"}},
		{name: "one less", today: []string{"codex"}, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := earlierPiRelease(t, 0)
			c := newHookRollCity(t, "pi", false, release, underOwnName("pi"), func(city *config.City) {
				city.Workspace.InstallAgentHooks = []string{"codex", "pi"}
			})
			c.sleep()
			c.startedOn(piHookFile, earlierHookText(t, piHookFile, []byte(c.hookFile(piHookFile))))

			c.env.cfg.Workspace.InstallAgentHooks = tc.today
			log := c.pass()

			if tc.reset {
				c.wantReset(log)
				return
			}
			log = c.wantResume(log)
			if got := strings.Count(log, "rebaselined generated hooks for "+c.name); got != 1 {
				t.Errorf("%d repairs, want 1: %s", got, log)
			}
		})
	}
}

// startedByEarlierRelease makes the session one that a gc started which did not
// record the installs yet.
func (c *hookRollCity) startedByEarlierRelease() {
	c.t.Helper()
	var breakdown map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c.metadata("core_hash_breakdown")), &breakdown); err != nil {
		c.t.Fatal(err)
	}
	delete(breakdown, "install_agent_hooks")
	data, err := json.Marshal(breakdown)
	if err != nil {
		c.t.Fatal(err)
	}
	c.set(map[string]string{"core_hash_breakdown": string(data)})
}

// Nobody can say which installs a session was started with when the gc that
// started it did not record them. It keeps its conversation over gc's own rewrite
// of its hook file until its next start, also when a repair came between, and
// every other change resets it as before.
func TestAsleepNamedSessionHookChangeWithoutInstallRecord(t *testing.T) {
	start := func(t *testing.T, versions int) *hookRollCity {
		c := newHookRollCity(t, "pi", false, earlierPiRelease(t, versions), underOwnName("pi"))
		c.sleep()
		c.startedByEarlierRelease()
		return c
	}
	t.Run("rewritten twice", func(t *testing.T) {
		c := start(t, 2)
		c.env.cfg.PackOverlayDirs = []string{earlierPiRelease(t, 1)}
		log := c.pass()
		if got := hookInstallRecord(t, c.metadata("core_hash_breakdown")); got != "" {
			t.Errorf("the repair recorded installs %s that nobody saw at the start", got)
		}
		c.installHooks("pi")
		c.env.cfg.PackOverlayDirs = []string{earlierPiRelease(t, 0)}
		log = c.wantResume(log + c.pass())
		if got := strings.Count(log, "rebaselined generated hooks for "+c.name); got != 2 {
			t.Errorf("%d repairs, want 2: %s", got, log)
		}
	})
	t.Run("rewritten beside another change", func(t *testing.T) {
		c := start(t, 2)
		c.env.cfg.PackOverlayDirs = []string{earlierPiRelease(t, 1)}
		c.wantReset(c.pass(func(tp *TemplateParams) { tp.Command += " --changed" }))
	})
	t.Run("person's edit of a current file", func(t *testing.T) {
		c := start(t, 0)
		file := filepath.Join(c.workDir, piHookFile)
		if err := os.WriteFile(file, []byte(c.hookFile(piHookFile)+"// a line of the operator's own\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c.wantReset(c.pass())
	})
}

// Every start records the installs it was made with, and none is a record too.
func TestSessionStartRecordsHookInstalls(t *testing.T) {
	const rel = ".codex/hooks.json"
	for install, want := range map[bool]string{false: `[]`, true: `["codex"]`} {
		c := newHookRollCity(t, "codex", install, hookOverlay(t, "codex", rel, bundledHookTemplate(t, "codex", rel)), underOwnName("codex"))
		if got := hookInstallRecord(t, c.metadata("core_hash_breakdown")); got != want {
			t.Errorf("install=%t: the start recorded %q, want %q", install, got, want)
		}
	}
}

// hookInstallRecord returns the record of a stored breakdown, "" when it has none.
func hookInstallRecord(t *testing.T, breakdown string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(breakdown), &fields); err != nil {
		t.Fatal(err)
	}
	return string(fields["install_agent_hooks"])
}

// A repair stores a new breakdown, but it is no start: the installs stay those of
// the start, and unrecorded ones stay unrecorded.
func TestGeneratedHookRepairKeepsHookInstallRecord(t *testing.T) {
	repair, err := sessionHashRebaselineMetadata(runtime.Config{ProviderName: "codex", InstallAgentHooks: []string{"codex"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []string{``, `[]`, `["pi"]`} {
		stored := `{"version":"` + runtime.FingerprintVersion + `"}`
		if record != "" {
			stored = `{"version":"` + runtime.FingerprintVersion + `","install_agent_hooks":` + record + `}`
		}
		patch := maps.Clone(repair)
		if err := preserveGeneratedHookSourceBaseline(patch, stored); err != nil {
			t.Fatal(err)
		}
		if got := hookInstallRecord(t, patch["core_hash_breakdown"]); got != record {
			t.Errorf("a repair of a session with the record %q left %q", record, got)
		}
	}
}

// A hook file gc rewrote excuses nothing else: each other difference, beside the
// rewritten file or in the file itself, resets the sleeping session as before: no
// conversation file lies on this disk that could be taken up again.
func TestAsleepNamedSessionHookChangeDoesNotMaskOperatorDrift(t *testing.T) {
	const rel = ".kimi/hooks/gascity-session-start.py"
	write := func(t *testing.T, file, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		drift  func(*testing.T, *hookRollCity)
		change func(*TemplateParams)
	}{
		{name: "command", change: func(tp *TemplateParams) { tp.Command += " --changed" }},
		{name: "file is not the overlay's", change: func(tp *TemplateParams) {
			at := slices.IndexFunc(tp.Hints.CopyFiles, func(entry runtime.CopyEntry) bool { return strings.HasSuffix(entry.RelDst, rel) })
			tp.Hints.CopyFiles[at].ContentHash = "operator change"
		}},
		{name: "file could not be read", change: func(tp *TemplateParams) {
			at := slices.IndexFunc(tp.Hints.CopyFiles, func(entry runtime.CopyEntry) bool { return strings.HasSuffix(entry.RelDst, rel) })
			tp.Hints.CopyFiles[at].ContentHash = ""
		}},
		{name: "foreign file", drift: func(t *testing.T, c *hookRollCity) {
			write(t, filepath.Join(c.path, "scripts", "helper.sh"), "echo helper\n")
		}},
		{name: "other file changed", drift: func(t *testing.T, c *hookRollCity) {
			scripts := filepath.Join(c.path, "scripts")
			write(t, filepath.Join(scripts, "helper.sh"), "echo helper\n")
			tp := c.desired[c.name]
			tp.Hints.CopyFiles = slices.Concat([]runtime.CopyEntry{{Src: scripts, RelDst: ".gc/scripts", Probed: true, ContentHash: "earlier scripts"}}, tp.Hints.CopyFiles)
			c.desired[c.name] = tp
			c.startedOn(rel, []byte(c.hookFile(rel)))
		}},
		{name: "removed file", change: func(tp *TemplateParams) {
			tp.Hints.CopyFiles = slices.DeleteFunc(tp.Hints.CopyFiles, func(entry runtime.CopyEntry) bool { return path.Base(entry.RelDst) == "config.toml" })
		}},
		{name: "hook file that was not there", drift: func(_ *testing.T, c *hookRollCity) {
			tp := c.desired[c.name]
			tp.Hints.CopyFiles = slices.DeleteFunc(slices.Clone(tp.Hints.CopyFiles), func(entry runtime.CopyEntry) bool { return path.Base(entry.RelDst) == "config.toml" })
			c.desired[c.name] = tp
			c.startedOn(rel, []byte(c.hookFile(rel)))
		}},
		{name: "missing breakdown", drift: func(_ *testing.T, c *hookRollCity) {
			c.set(map[string]string{"core_hash_breakdown": ""})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundled := bundledHookTemplate(t, "kimi", rel)
			c := newHookRollCity(t, "kimi", true, hookOverlay(t, "kimi", rel, earlierHookText(t, rel, bundled)))
			c.sleep()
			if tc.drift != nil {
				tc.drift(t, c)
			}
			c.env.cfg.PackOverlayDirs = []string{hookOverlay(t, "kimi", rel, bundled)}
			var changes []func(*TemplateParams)
			if tc.change != nil {
				changes = append(changes, tc.change)
			}
			c.wantReset(c.pass(changes...))
		})
	}
	t.Run("person's edit of a current file", func(t *testing.T) {
		const rel = ".pi/extensions/gc-hooks.js"
		c := newHookRollCity(t, "pi", true, hookOverlay(t, "pi", rel, bundledHookTemplate(t, "pi", rel)))
		c.sleep()
		write(t, filepath.Join(c.workDir, rel), c.hookFile(rel)+"// a line of the operator's own\n")
		c.wantReset(c.pass())
	})
}

func (c *hookRollCity) wantReset(log string) {
	c.t.Helper()
	if key, hash := c.metadata("session_key"), c.metadata("started_config_hash"); key != "" || hash != "" {
		c.t.Errorf("drift was accepted: session_key %q, started_config_hash %q: %s", key, hash, log)
	}
	if strings.Contains(log, "rebaselined") {
		c.t.Errorf("drift was reported as a repair: %s", log)
	}
}

type recordedHookTemplate struct {
	version int // 0 for a file that carries none
	content string
}

// recordedHookTemplates holds, for every hook file a pass writes whole or not at
// all, the template the tree had when somebody last took the step that
// TestHookTemplateChangeIsRecorded asks for. A file gc merges can become a mixture
// of its earlier text and the template, so the templates of these are kept as they
// were, numbered from the oldest, in testdata/hook_templates.
var recordedHookTemplates = map[string]recordedHookTemplate{
	"opencode/.opencode/plugins/gascity.js":     {7, "302ed5a1601603f6"},
	"mimocode/.mimocode/plugin/gascity.js":      {3, "2d33c6ade013d279"},
	"copilot/.github/copilot-instructions.md":   {0, "0abb05ca183ac8e4"},
	"pi/.pi/extensions/gc-hooks.js":             {10, "453b7159bfc79cf0"},
	"omp/.omp/hooks/gc-hook.ts":                 {3, "7680360edd5a37b2"},
	"kimi/.kimi/config.toml":                    {0, "9e4c8f05b63a8ec1"},
	"kimi/.kimi/hooks/gascity-session-start.py": {0, "3cd4bf8f5dd83eb9"},
}

// hookTemplateRecord names the n-th recorded text of a merged hook file.
func hookTemplateRecord(provider, rel string, n int) string {
	base, ext := path.Base(rel), path.Ext(rel)
	return filepath.Join("testdata", "hook_templates", provider, strings.TrimSuffix(base, ext)+"."+strconv.Itoa(n)+ext)
}

// installedHookText returns what an install that shipped text left in a work
// folder of the city: it bound Codex's lines to the city and wrote the other
// files as they are.
func installedHookText(provider string, text []byte, cityPath string) []byte {
	if provider != "codex" {
		return text
	}
	text = bytes.ReplaceAll(text, []byte(`\"${GC_BIN:-gc}\" `), []byte(`\"${GC_BIN:-gc}\" --city `+shellquote.Quote(cityPath)+` `))
	return regexp.MustCompile(`("SessionStart": \[\s*\{\s*"matcher": )""`).ReplaceAll(text, []byte(`${1}"startup"`))
}

// sameJSON compares two hook files as a fingerprint does, without their layout.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	canonicalA, errA := overlay.CanonicalJSON(a)
	canonicalB, errB := overlay.CanonicalJSON(b)
	if err := errors.Join(errA, errB); err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(canonicalA, canonicalB)
}

// checkMergedHookTemplate takes a sleeping session from each recorded text of a
// merged hook file onto the present one and asks for a record of a changed one. It
// returns the records it read.
func checkMergedHookTemplate(t *testing.T, provider, rel string, text []byte) (read []string) {
	t.Helper()
	name := provider + "/" + rel
	var last []byte
	for {
		record := hookTemplateRecord(provider, rel, len(read)+1)
		earlier, err := os.ReadFile(record)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		read, last = append(read, record), earlier
		c := newHookRollCity(t, provider, true, hookOverlay(t, provider, rel, text))
		installed := installedHookText(provider, earlier, c.path)
		if sameJSON(t, earlier, text) && !sameJSON(t, installed, []byte(c.hookFile(rel))) {
			t.Errorf("%s: installedHookText is not what an install writes; bring it up to date, for this test takes it for the file an earlier release left behind", name)
		}
		c.sleep()
		c.startedOn(rel, installed)
		c.pass()
		if c.metadata("session_key") != hookRollConversation {
			t.Errorf("%s: a pass turns the text of cmd/gc/%s into something else than the present one, which costs a sleeping session its conversation: make internal/hooks bring it to the present one or leave it alone", name, record)
		}
	}
	next := "cmd/gc/" + hookTemplateRecord(provider, rel, len(read)+1)
	if len(read) == 0 {
		t.Errorf("%s is new in the fingerprint of its provider's sessions: raise runtime.FingerprintVersion, as every new input of a fingerprint asks, and add a copy of the template as %s", name, next)
	} else if !sameJSON(t, last, text) {
		t.Errorf("%s changed: add a copy of the template as %s and leave the earlier ones there, for this test takes a sleeping session from each of them onto the new text", name, next)
	}
	return read
}

// A changed hook template reaches the work folder of every sleeping named session
// at the next release, and the file's content is part of the session's
// fingerprint. The repair of a sleeping session accepts a file that holds just
// what a pass writes into an empty work folder, so an editor has to see to it that
// a pass brings the file there from its earlier text, or leaves it alone. This test
// asks for that, file by file.
func TestHookTemplateChangeIsRecorded(t *testing.T) {
	recorded := maps.Clone(recordedHookTemplates)
	records, err := filepath.Glob(filepath.Join("testdata", "hook_templates", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range orderedWorkDirHookProviders {
		for _, rel := range provider.relPaths {
			name := provider.name + "/" + rel
			text := bundledHookTemplate(t, provider.name, rel)
			if overlay.IsMergeablePath(rel) {
				read := checkMergedHookTemplate(t, provider.name, rel, text)
				records = slices.DeleteFunc(records, func(record string) bool { return slices.Contains(read, record) })
				continue
			}
			file := filepath.Join(hookOverlay(t, provider.name, rel, text), "per-provider", provider.name, rel)
			got := recordedHookTemplate{version: hookTemplateVersion(t, text), content: runtime.HashHookSettingsContent(file, rel)[:16]}
			want, known := recorded[name]
			delete(recorded, name)
			row := fmt.Sprintf("record it here as %q: {%d, %q}", name, got.version, got.content)
			switch {
			case !known:
				t.Errorf("%s is new in the fingerprint of its provider's sessions: raise runtime.FingerprintVersion, as every new input of a fingerprint asks, and %s", name, row)
			case got == want:
			case got.version > 0 && got.version <= want.version:
				t.Errorf("%s changed under its old version %d: raise the version in the template and its constant in internal/hooks/hooks.go, or a pass leaves a sleeping session the old file and it wakes on a fingerprint that is already out of date; this test then names the record to write", name, got.version)
			default:
				t.Errorf("%s changed: run TestAsleepNamedSessionKeepsConversationForEveryHookFile, which walks a sleeping session onto the new text, and when it is green %s", name, row)
			}
		}
	}
	for name := range recorded {
		t.Errorf("%s left the fingerprint of its provider's sessions: raise runtime.FingerprintVersion, as every lost input of a fingerprint asks, and remove its record here", name)
	}
	for _, record := range records {
		t.Errorf("cmd/gc/%s is no record of a hook file: number the records of a file from 1 without a gap, or, when its file left orderedWorkDirHookProviders, raise runtime.FingerprintVersion and remove its records", record)
	}
}
