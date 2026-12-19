package hooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func TestAppendCodexTrustPreservesConfig(t *testing.T) {
	// The incident's MCP transport is valid TOML but rejected by Codex's
	// config/batchWrite. Trust must not rewrite or validate unrelated settings.
	original := []byte("# operator comment\n[mcp_servers.node_repl]\ntransport = 'unknown-app-transport'\n")
	record := codexTrustRecord{Key: "/lane/.codex/hooks.json:session_start:0:0", Hash: "sha256:" + strings.Repeat("a", 64)}
	got, count, err := appendCodexTrust(original, []codexTrustRecord{record})
	if err != nil || count != 1 {
		t.Fatalf("append: count=%d err=%v", count, err)
	}
	if !bytes.HasPrefix(got, original) {
		t.Fatal("existing user configuration was rewritten")
	}
	var parsed struct {
		Hooks struct {
			State map[string]struct {
				TrustedHash string `toml:"trusted_hash"`
			}
		}
	}
	if _, err := toml.Decode(string(got), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Hooks.State[record.Key].TrustedHash != record.Hash {
		t.Fatal("missing exact Codex trust record")
	}
	again, count, err := appendCodexTrust(got, []codexTrustRecord{record})
	if err != nil || count != 0 || !bytes.Equal(again, got) {
		t.Fatalf("repeat must be a byte-preserving no-op: count=%d err=%v", count, err)
	}
}

func TestAppendCodexTrustPreservesExistingDecision(t *testing.T) {
	record := codexTrustRecord{Key: "/lane/.codex/hooks.json:session_start:0:0", Hash: "sha256:" + strings.Repeat("a", 64)}
	for _, existing := range []string{
		"[hooks.state.\"/lane/.codex/hooks.json:session_start:0:0\"]\nenabled = false\n",
		"[hooks.state.\"/lane/.codex/hooks.json:session_start:0:0\"]\ntrusted_hash = 'sha256:old'\n",
		"[broken",
	} {
		got, count, err := appendCodexTrust([]byte(existing), []codexTrustRecord{record})
		if err == nil || count != 0 || !bytes.Equal(got, []byte(existing)) {
			t.Fatalf("must preserve existing decision/malformed config: count=%d err=%v got=%q", count, err, got)
		}
	}
}

func TestManagedCodexTrustRequiresExactBundledDefinition(t *testing.T) {
	work := t.TempDir()
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	command := doc.Hooks["SessionStart"][0].Hooks[0].Command
	original := codexHook{Key: "managed", CurrentHash: "sha256:" + strings.Repeat("a", 64), SourcePath: filepath.Join(work, ".codex", "hooks.json"), EventName: "sessionStart", HandlerType: "command", Command: command, Enabled: true, TimeoutSec: 600}
	for _, kind := range []string{"bundled", "appended shell", "user hook", "disabled", "async", "timeout", "matcher"} {
		t.Run(kind, func(t *testing.T) {
			hook := original
			switch kind {
			case "appended shell":
				hook.Command += "; echo custom"
			case "user hook":
				hook.SourcePath = "/home/.codex/hooks.json"
			case "disabled":
				hook.Enabled = false
			case "async":
				hook.Async = true
			case "timeout":
				hook.TimeoutSec = 1
			case "matcher":
				matcher := "custom"
				hook.Matcher = &matcher
			}
			payload, err := json.Marshal(map[string]any{"data": []any{map[string]any{"cwd": work, "hooks": []codexHook{hook}}}})
			if err != nil {
				t.Fatal(err)
			}
			var listed codexHooksList
			if err := json.Unmarshal(payload, &listed); err != nil {
				t.Fatal(err)
			}
			records, disabled, err := managedCodexTrustRecords(listed, t.TempDir(), work)
			if err != nil {
				t.Fatal(err)
			}
			want, wantDisabled := 0, 0
			switch kind {
			case "bundled":
				want = 1
			case "disabled":
				wantDisabled = 1
			}
			if len(records) != want || len(disabled) != wantDisabled {
				t.Fatalf("trusted %d definitions and noted %d disabled, want %d and %d", len(records), len(disabled), want, wantDisabled)
			}
		})
	}
	if _, _, err := managedCodexTrustRecords(codexHooksList{}, t.TempDir(), work); err == nil {
		t.Fatal("missing inspection must fail")
	}
}

func TestCodexInspectionKeepsLauncherAndDropsRuntimeFlags(t *testing.T) {
	got, err := codexInspectionCommand(`CODEX_HOME='/account home' '/wrapper path/codex' -p city --dangerously-bypass-approvals-and-sandbox --model gpt-6-astra -c 'features.hooks=true'`)
	want := "CODEX_HOME='/account home' '/wrapper path/codex' -c 'features.hooks=true' app-server"
	if err != nil || strings.TrimSpace(got) != want {
		t.Fatalf("command=%q err=%v", got, err)
	}
	for _, invalid := range []string{"", "codex --profile", "codex &", "'unclosed"} {
		if _, err := codexInspectionCommand(invalid); err == nil {
			t.Fatalf("accepted unsupported launcher %q", invalid)
		}
	}
}

func TestCodexInspectionPreservesShellLaunchers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	// A protocol fixture proves the shell actually expands the executable and
	// account home, rather than only comparing a rendered command string.
	script := `#!/bin/sh
[ "$#" = 1 ] && [ "$1" = app-server ] || exit 21
read -r request || exit 22
printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$CODEX_HOME"
read -r request || exit 23
read -r request || exit 24
printf '{"id":2,"result":{"data":[]}}\n'
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, launcher string }{
		{"executable expansion", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" -p city`},
		{"home expansion", `CODEX_HOME="$HOME/.codex-team" ` + shellquote.Quote(bin) + ` --model=gpt-6-astra`},
		{"shell operator", `export CODEX_HOME="$HOME/.codex-team"; test -d "$HOME" && "$HOME/.local/bin/codex" --full-auto`},
		{"quoted options", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --profile="city" '--model' "$MODEL" "--full-auto"`},
		{"expanded option values", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --model="$MODEL" "--profile=$PROFILE"`},
		{"escaped options", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --pro\file\=city --mo\del="$MODEL"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := inspectCodexHooks(t.Context(), tc.launcher, home)
			if err != nil || got != filepath.Join(home, ".codex-team") {
				t.Fatalf("inspection home=%q err=%v", got, err)
			}
		})
	}
}

func TestCodexInspectionFailureNamesLauncher(t *testing.T) {
	launcher := "exit 27"
	_, _, err := inspectCodexHooks(context.Background(), launcher, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), launcher) {
		t.Fatalf("inspection must name the failed launcher: %v", err)
	}
}

// fakeCodexLauncher is a Codex app-server stand-in for TrustCodexManagedHooks.
// It counts its launches and answers hooks/list from hooks-list.json, so a test
// can tell whether trust was verified on record or re-inspected through the
// launcher.
type fakeCodexLauncher struct {
	dir, home, launcher string
}

func newFakeCodexLauncher(t *testing.T) fakeCodexLauncher {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "codex")
	body := `#!/bin/sh
[ "$#" = 1 ] && [ "$1" = app-server ] || exit 21
echo launched >> "$FAKE_CODEX_DIR/launches"
read -r request || exit 22
home="$FAKE_CODEX_DIR/home"
[ "${FAKE_CODEX_ENV_HOME:-}" = 1 ] && home="$CODEX_HOME"
printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$home"
read -r request || exit 23
read -r request || exit 24
if [ -f "$FAKE_CODEX_DIR/edit-during-inspection" ]; then
  printf ' ' >> "$(cat "$FAKE_CODEX_DIR/edit-during-inspection")"
fi
printf '{"id":2,"result":%s}\n' "$(cat "$FAKE_CODEX_DIR/hooks-list.json")"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return fakeCodexLauncher{dir: dir, home: home, launcher: "FAKE_CODEX_DIR=" + shellquote.Quote(dir) + " " + shellquote.Quote(script)}
}

func (f fakeCodexLauncher) script() string {
	return filepath.Join(f.dir, "codex")
}

// replaceScript rewrites the fake launcher's executable, as an upgrade would.
func (f fakeCodexLauncher) replaceScript(t *testing.T) {
	t.Helper()
	body, err := os.ReadFile(f.script())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.script(), append(body, "# upgraded build\n"...), 0o700); err != nil {
		t.Fatal(err)
	}
}

func (f fakeCodexLauncher) list(t *testing.T, workDir string, hooks []codexHook) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"data": []any{map[string]any{"cwd": workDir, "hooks": hooks}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "hooks-list.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f fakeCodexLauncher) launches(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "launches"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "launched\n")
}

func (f fakeCodexLauncher) trustedHashes(t *testing.T) map[string]codexHookState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	states, err := codexHookStates(data)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func (f fakeCodexLauncher) writeConfig(t *testing.T, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// bundledCodexHookList is the hooks/list answer Codex gives for a lane whose
// hooks.json is the bundled overlay: one entry per managed handler, keyed the
// way Codex keys them, with a stand-in definition hash.
func bundledCodexHookList(t *testing.T, workDir string) []codexHook {
	t.Helper()
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(workDir, ".codex", "hooks.json")
	var hooks []codexHook
	for _, event := range []struct{ name, label, key string }{
		{"SessionStart", "sessionStart", "session_start"},
		{"PreCompact", "preCompact", "pre_compact"},
		{"UserPromptSubmit", "userPromptSubmit", "user_prompt_submit"},
	} {
		for g, entry := range doc.Hooks[event.name] {
			for h, hook := range entry.Hooks {
				key := fmt.Sprintf("%s:%s:%d:%d", source, event.key, g, h)
				hooks = append(hooks, codexHook{Key: key, CurrentHash: fakeCodexHash(key + hook.Command), SourcePath: source, EventName: event.label, HandlerType: "command", Command: hook.Command, Enabled: true, TimeoutSec: 600})
			}
		}
	}
	if len(hooks) == 0 {
		t.Fatal("bundled overlay has no managed Codex hooks")
	}
	return hooks
}

func fakeCodexHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeLaneCodexHooks(t *testing.T, workDir string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(workDir, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".codex", "hooks.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func bundledCodexHooksFile(t *testing.T) []byte {
	t.Helper()
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// newTrustedCodexLane writes a lane hooks.json, lists the bundled hooks for it
// and runs one trust pass through the launcher, as the first start does.
func newTrustedCodexLane(t *testing.T) (fake fakeCodexLauncher, cityDir, workDir string, hooks []codexHook) {
	t.Helper()
	return newTrustedCodexLaneWith(t, "")
}

// newTrustedCodexLaneWith is newTrustedCodexLane with shell words (such as
// environment assignments) placed before the fake launcher's command.
func newTrustedCodexLaneWith(t *testing.T, prefix string) (fake fakeCodexLauncher, cityDir, workDir string, hooks []codexHook) {
	t.Helper()
	fake = newFakeCodexLauncher(t)
	fake.launcher = prefix + fake.launcher
	cityDir, workDir = t.TempDir(), t.TempDir()
	writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
	hooks = bundledCodexHookList(t, workDir)
	fake.list(t, workDir, hooks)
	first, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil {
		t.Fatalf("first trust: %v", err)
	}
	if first.Outcome != CodexHookTrustInspected || first.Appended != len(hooks) || first.ListingErr != nil || fake.launches(t) != 1 {
		t.Fatalf("first trust must inspect and append every managed hook: %+v launches=%d", first, fake.launches(t))
	}
	return fake, cityDir, workDir, hooks
}

func TestTrustCodexManagedHooksSkipsLauncherWhenTrustIsOnRecord(t *testing.T) {
	fake, cityDir, workDir, _ := newTrustedCodexLane(t)
	before, err := os.ReadFile(filepath.Join(fake.home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
		if err != nil || got.Outcome != CodexHookTrustVerified || got.Appended != 0 || got.ListingErr != nil {
			t.Fatalf("restart %d must verify trust on record: %+v err=%v", i, got, err)
		}
	}
	if fake.launches(t) != 1 {
		t.Fatalf("launcher started %d times; unchanged trusted hooks need only the first", fake.launches(t))
	}
	after, err := os.ReadFile(filepath.Join(fake.home, "config.toml"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("verifying trust must not rewrite Codex config: err=%v", err)
	}
}

func TestTrustCodexManagedHooksRetrustsChangedHooks(t *testing.T) {
	fake, cityDir, workDir, hooks := newTrustedCodexLane(t)
	// The installer adds a managed group: hooks.json changes and Codex lists
	// the handler under a key with no trust decision yet.
	writeLaneCodexHooks(t, workDir, append(bundledCodexHooksFile(t), '\n'))
	added := hooks[0]
	added.Key = strings.TrimSuffix(added.Key, ":0:0") + ":1:0"
	added.CurrentHash = fakeCodexHash("added " + added.Key)
	fake.list(t, workDir, append(append([]codexHook(nil), hooks...), added))
	got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil || got.Outcome != CodexHookTrustInspected || got.Appended != 1 {
		t.Fatalf("changed hooks.json must be re-inspected and its new hook trusted: %+v err=%v", got, err)
	}
	if state := fake.trustedHashes(t)[added.Key]; state.TrustedHash != added.CurrentHash {
		t.Fatalf("new managed hook trust = %q, want %q", state.TrustedHash, added.CurrentHash)
	}
	again, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil || again.Outcome != CodexHookTrustVerified || fake.launches(t) != 2 {
		t.Fatalf("re-trusted hooks must then verify on record: %+v err=%v launches=%d", again, err, fake.launches(t))
	}
}

func TestTrustCodexManagedHooksDoesNotSkipChangedDefinition(t *testing.T) {
	fake, cityDir, workDir, hooks := newTrustedCodexLane(t)
	// Same key, new definition: Codex reports a new hash for a recorded key.
	// The launcher must run so the existing decision is surfaced, not skipped.
	writeLaneCodexHooks(t, workDir, bytes.Replace(bundledCodexHooksFile(t), []byte("context cycle"), []byte("context cycled"), 1))
	changed := append([]codexHook(nil), hooks...)
	changed[0].CurrentHash = fakeCodexHash("changed " + changed[0].Key)
	fake.list(t, workDir, changed)
	_, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err == nil || !strings.Contains(err.Error(), "existing trust decision") || fake.launches(t) != 2 {
		t.Fatalf("changed definition must be re-inspected and refused: err=%v launches=%d", err, fake.launches(t))
	}
}

func TestTrustCodexManagedHooksReinspectsWhenTrustRecordChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(record string) string
		wantErr string
	}{
		{name: "record removed", edit: func(string) string { return "" }},
		{name: "record disabled", edit: func(record string) string { return record + "enabled = false\n" }, wantErr: "explicitly disabled"},
		{name: "record re-approved for another definition", edit: func(record string) string {
			return regexp.MustCompile(`sha256:[0-9a-f]{64}`).ReplaceAllString(record, fakeCodexHash("other"))
		}, wantErr: "existing trust decision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, cityDir, workDir, hooks := newTrustedCodexLane(t)
			config, err := os.ReadFile(filepath.Join(fake.home, "config.toml"))
			if err != nil {
				t.Fatal(err)
			}
			record := "[hooks.state." + strconv.Quote(hooks[0].Key) + "]\ntrusted_hash = " + strconv.Quote(hooks[0].CurrentHash) + "\n"
			if !strings.Contains(string(config), record) {
				t.Fatalf("config lacks the first record:\n%s", config)
			}
			fake.writeConfig(t, strings.Replace(string(config), record, tc.edit(record), 1))
			got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
			if fake.launches(t) != 2 {
				t.Fatalf("a changed trust record must be re-inspected: launches=%d", fake.launches(t))
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Appended != 1 || fake.trustedHashes(t)[hooks[0].Key].TrustedHash != hooks[0].CurrentHash {
				t.Fatalf("removed trust must be recorded again: %+v err=%v", got, err)
			}
		})
	}
}

func TestTrustCodexManagedHooksVerificationIsPerLauncher(t *testing.T) {
	fake, cityDir, workDir, _ := newTrustedCodexLane(t)
	// Another launcher may report another CODEX_HOME; trust verified for one
	// launcher says nothing about the other.
	got, err := TrustCodexManagedHooks(t.Context(), "CODEX_PROFILE_SELECTOR=team "+fake.launcher, cityDir, workDir)
	if err != nil || got.Outcome != CodexHookTrustInspected || fake.launches(t) != 2 {
		t.Fatalf("a different launcher must be inspected: %+v err=%v launches=%d", got, err, fake.launches(t))
	}
}

// TestTrustCodexManagedHooksReinspectsWhenALaunchInputChanges is the class
// test for the saved listing: it is reused only while every input that
// decides what the launcher's Codex reports is unchanged, not only the
// launcher text and the workdir.
func TestTrustCodexManagedHooksReinspectsWhenALaunchInputChanges(t *testing.T) {
	newHome := func(t *testing.T) string {
		t.Helper()
		home := filepath.Join(t.TempDir(), "codex-home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		return home
	}
	for _, tc := range []struct {
		name   string
		prefix string
		before func(t *testing.T)
		change func(t *testing.T, fake fakeCodexLauncher, cityDir string) string
	}{
		{
			name:   "inherited CODEX_HOME",
			prefix: "FAKE_CODEX_ENV_HOME=1 ",
			before: func(t *testing.T) { t.Setenv("CODEX_HOME", newHome(t)) },
			change: func(t *testing.T, _ fakeCodexLauncher, cityDir string) string {
				t.Setenv("CODEX_HOME", newHome(t))
				return cityDir
			},
		},
		{
			name:   "variable the launcher expands",
			prefix: `CODEX_HOME="$FAKE_CODEX_SEAT_HOME" FAKE_CODEX_ENV_HOME=1 `,
			before: func(t *testing.T) { t.Setenv("FAKE_CODEX_SEAT_HOME", newHome(t)) },
			change: func(t *testing.T, _ fakeCodexLauncher, cityDir string) string {
				t.Setenv("FAKE_CODEX_SEAT_HOME", newHome(t))
				return cityDir
			},
		},
		{
			name: "terminal executable replaced",
			change: func(t *testing.T, fake fakeCodexLauncher, cityDir string) string {
				fake.replaceScript(t)
				return cityDir
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.before != nil {
				tc.before(t)
			}
			fake, cityDir, workDir, _ := newTrustedCodexLaneWith(t, tc.prefix)
			if got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir); err != nil || got.Outcome != CodexHookTrustVerified {
				t.Fatalf("unchanged inputs must verify on record: %+v err=%v", got, err)
			}
			cityDir = tc.change(t, fake, cityDir)
			got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
			if err != nil || got.Outcome != CodexHookTrustInspected || got.InspectReason != "launch inputs changed since the saved listing" || fake.launches(t) != 2 {
				t.Fatalf("a changed launch input must be inspected: %+v err=%v launches=%d", got, err, fake.launches(t))
			}
		})
	}
}

// TestTrustCodexManagedHooksTracksTheExecutableAShellLauncherRuns covers the
// shell forms a launcher can take. The listing is reused only when gc can
// name, without running the shell, every executable file the terminal command
// runs; otherwise every start inspects.
func TestTrustCodexManagedHooksTracksTheExecutableAShellLauncherRuns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		launcher func(fake fakeCodexLauncher) string
		reusable bool
	}{
		{name: "absolute path", reusable: true, launcher: func(f fakeCodexLauncher) string { return shellquote.Quote(f.script()) }},
		{name: "env pass-through", reusable: true, launcher: func(f fakeCodexLauncher) string { return "env " + shellquote.Quote(f.script()) }},
		{name: "bare name found on PATH", reusable: true, launcher: func(fakeCodexLauncher) string { return "env FAKE_CODEX_PASS=1 codex" }},
		{name: "exec builtin", launcher: func(f fakeCodexLauncher) string { return "exec " + shellquote.Quote(f.script()) }},
		{name: "inline PATH", launcher: func(f fakeCodexLauncher) string { return "PATH=" + shellquote.Quote(f.dir) + `:"$PATH" codex` }},
		{name: "PATH set by an earlier statement", launcher: func(f fakeCodexLauncher) string {
			return "export PATH=" + shellquote.Quote(f.dir) + `:"$PATH"; codex`
		}},
		{name: "command substitution", launcher: func(f fakeCodexLauncher) string { return `"$(printf %s ` + shellquote.Quote(f.script()) + `)"` }},
		{name: "shell function", launcher: func(f fakeCodexLauncher) string {
			return "codex() { " + shellquote.Quote(f.script()) + ` "$@"; }; codex`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCodexLauncher(t)
			t.Setenv("FAKE_CODEX_DIR", fake.dir)
			t.Setenv("PATH", fake.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cityDir, workDir := t.TempDir(), t.TempDir()
			writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
			fake.list(t, workDir, bundledCodexHookList(t, workDir))
			launcher := tc.launcher(fake)
			if first, err := TrustCodexManagedHooks(t.Context(), launcher, cityDir, workDir); err != nil || first.Outcome != CodexHookTrustInspected {
				t.Fatalf("first start: %+v err=%v", first, err)
			}
			got, err := TrustCodexManagedHooks(t.Context(), launcher, cityDir, workDir)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.reusable {
				if got.Outcome != CodexHookTrustInspected || fake.launches(t) != 2 {
					t.Fatalf("a launcher whose executable gc cannot name must inspect every start: %+v launches=%d", got, fake.launches(t))
				}
				return
			}
			if got.Outcome != CodexHookTrustVerified {
				t.Fatalf("unchanged launcher must verify on record: %+v", got)
			}
			fake.replaceScript(t)
			got, err = TrustCodexManagedHooks(t.Context(), launcher, cityDir, workDir)
			if err != nil || got.Outcome != CodexHookTrustInspected || fake.launches(t) != 2 {
				t.Fatalf("replacing the executable must inspect again: %+v err=%v launches=%d", got, err, fake.launches(t))
			}
		})
	}
}

// TestTrustCodexManagedHooksReinspectsWhenADisabledManagedHookIsReenabled
// covers the managed hooks Codex lists but gc does not trust because the user
// disabled them: the listing must notice when that decision changes.
func TestTrustCodexManagedHooksReinspectsWhenADisabledManagedHookIsReenabled(t *testing.T) {
	stale := fakeCodexHash("stale definition")
	for _, tc := range []struct {
		name         string
		disabled     string
		reenable     func(config, block string) string
		wantErr      string
		wantAppended int
	}{
		{
			name:     "stale trust kept",
			disabled: "trusted_hash = " + strconv.Quote(stale) + "\nenabled = false\n",
			reenable: func(config, block string) string {
				return strings.Replace(config, block, strings.Replace(block, "enabled = false\n", "", 1), 1)
			},
			wantErr: "existing trust decision",
		},
		{
			name:         "decision removed",
			disabled:     "enabled = false\n",
			reenable:     func(config, block string) string { return strings.Replace(config, block, "", 1) },
			wantAppended: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeCodexLauncher(t)
			cityDir, workDir := t.TempDir(), t.TempDir()
			writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
			hooks := bundledCodexHookList(t, workDir)
			block := "[hooks.state." + strconv.Quote(hooks[1].Key) + "]\n" + tc.disabled
			fake.writeConfig(t, block)
			listed := append([]codexHook(nil), hooks...)
			listed[1].Enabled = false
			fake.list(t, workDir, listed)
			first, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
			if err != nil || first.Appended != len(hooks)-1 {
				t.Fatalf("first start must trust every enabled managed hook: %+v err=%v", first, err)
			}
			config, err := os.ReadFile(filepath.Join(fake.home, "config.toml"))
			if err != nil {
				t.Fatal(err)
			}
			fake.writeConfig(t, tc.reenable(string(config), block))
			fake.list(t, workDir, hooks)
			got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
			if fake.launches(t) != 2 || got.Outcome != CodexHookTrustInspected {
				t.Fatalf("a re-enabled managed hook must be re-inspected: %+v err=%v launches=%d", got, err, fake.launches(t))
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Appended != tc.wantAppended || fake.trustedHashes(t)[hooks[1].Key].TrustedHash != hooks[1].CurrentHash {
				t.Fatalf("re-enabled hook must be trusted: %+v err=%v", got, err)
			}
		})
	}
}

func TestTrustCodexManagedHooksDoesNotRecordHooksEditedDuringInspection(t *testing.T) {
	fake := newFakeCodexLauncher(t)
	cityDir, workDir := t.TempDir(), t.TempDir()
	writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
	fake.list(t, workDir, bundledCodexHookList(t, workDir))
	hooksPath := filepath.Join(workDir, ".codex", "hooks.json")
	if err := os.WriteFile(filepath.Join(fake.dir, "edit-during-inspection"), []byte(hooksPath), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(fake.dir, "edit-during-inspection")); err != nil {
		t.Fatal(err)
	}
	// Codex may have listed bytes that are no longer on disk, so the next
	// start must inspect the current file rather than reuse that answer.
	got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil || got.Outcome != CodexHookTrustInspected || fake.launches(t) != 2 {
		t.Fatalf("hooks edited during inspection must be re-inspected: %+v err=%v launches=%d", got, err, fake.launches(t))
	}
}

func TestTrustCodexManagedHooksReinspectsWhenNoManagedHookWasListed(t *testing.T) {
	fake := newFakeCodexLauncher(t)
	cityDir, workDir := t.TempDir(), t.TempDir()
	writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
	// Codex lists nothing for an untrusted project; once the project is
	// trusted it lists the managed hooks for the same file, so an empty answer
	// is never taken as settled.
	fake.list(t, workDir, nil)
	for i := 1; i <= 2; i++ {
		got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
		if err != nil || got.Outcome != CodexHookTrustInspected || fake.launches(t) != i {
			t.Fatalf("pass %d: %+v err=%v launches=%d", i, got, err, fake.launches(t))
		}
	}
}

func TestTrustCodexManagedHooksWithoutHooksFileStartsNothing(t *testing.T) {
	fake := newFakeCodexLauncher(t)
	got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, t.TempDir(), t.TempDir())
	if err != nil || got.Outcome != CodexHookTrustNoHooksFile || got.Appended != 0 || fake.launches(t) != 0 {
		t.Fatalf("no hooks.json must start nothing: %+v err=%v launches=%d", got, err, fake.launches(t))
	}
}

func TestTrustCodexManagedHooksReportsUnwritableListing(t *testing.T) {
	fake := newFakeCodexLauncher(t)
	cityDir, workDir := t.TempDir(), t.TempDir()
	writeLaneCodexHooks(t, workDir, bundledCodexHooksFile(t))
	hooks := bundledCodexHookList(t, workDir)
	fake.list(t, workDir, hooks)
	// A file where the cache directory belongs makes the listing unwritable.
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "cache"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil || got.Appended != len(hooks) || got.ListingErr == nil {
		t.Fatalf("trust must be recorded and the unwritable listing reported: %+v err=%v", got, err)
	}
	if state := fake.trustedHashes(t)[hooks[0].Key]; state.TrustedHash != hooks[0].CurrentHash {
		t.Fatal("trust missing after an unwritable listing")
	}
	again, err := TrustCodexManagedHooks(t.Context(), fake.launcher, cityDir, workDir)
	if err != nil || again.Outcome != CodexHookTrustInspected || again.Appended != 0 || fake.launches(t) != 2 {
		t.Fatalf("without a saved listing the next start must inspect again: %+v err=%v launches=%d", again, err, fake.launches(t))
	}
}

func TestCodexLaunchInputsCoverManagedAllowList(t *testing.T) {
	// The allow-list is normalized for the city, so a city whose managed
	// definitions differ must yield different inputs for the same launcher.
	launcher := shellquote.Quote(newFakeCodexLauncher(t).script()) + " -p city"
	cityA, cityB := t.TempDir(), t.TempDir()
	a, err := codexLaunchInputs(launcher, cityA)
	if err != nil {
		t.Fatal(err)
	}
	again, err := codexLaunchInputs(launcher, cityA)
	if err != nil || again != a {
		t.Fatalf("launch inputs must be deterministic: %q then %q err=%v", a, again, err)
	}
	allowA, errA := codexManagedHookAllowList(cityA)
	allowB, errB := codexManagedHookAllowList(cityB)
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if fmt.Sprint(slices.Sorted(maps.Keys(allowA))) == fmt.Sprint(slices.Sorted(maps.Keys(allowB))) {
		t.Fatal("fixture cities share an allow-list; the test needs city-bound managed definitions")
	}
	b, err := codexLaunchInputs(launcher, cityB)
	if err != nil || b == a {
		t.Fatalf("a different managed allow-list must change the launch inputs: %q err=%v", b, err)
	}
}
