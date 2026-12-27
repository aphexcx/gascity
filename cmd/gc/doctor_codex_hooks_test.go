package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func TestCodexHooksDriftCheckReportsManagedMissingPreCompact(t *testing.T) {
	dir := t.TempDir()
	writeCodexHooksForDoctorTest(t, dir, `{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(dir, []string{dir})
	result := check.Run(&doctor.CheckContext{})

	if result.Status != doctor.StatusWarning {
		t.Fatalf("status = %v, want warning; message=%s", result.Status, result.Message)
	}
	if !strings.Contains(result.Message, "need upgrade") {
		t.Fatalf("message = %q, want need upgrade", result.Message)
	}
}

func TestCodexHooksDriftCheckPassesCurrentHooks(t *testing.T) {
	dir := t.TempDir()
	writeCodexHooksForDoctorTest(t, dir, fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" --city %s prime --hook --hook-format codex"
      }]
    }],
    "PreCompact": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" --city %s handoff --auto --hook-format codex \"context cycle\""
      }]
    }]
  }
}`, shellquote.Quote(dir), shellquote.Quote(dir)))

	check := newCodexHooksDriftCheck(dir, []string{dir})
	result := check.Run(&doctor.CheckContext{})

	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want ok; message=%s", result.Status, result.Message)
	}
}

// A line that calls gc by GC_BIN without the guard is one an older gc wrote. The
// check reports the file, and its fix gives each line the guard, once.
func TestCodexHooksDriftCheckGuardsGCBinLines(t *testing.T) {
	dir := t.TempDir()
	city := shellquote.Quote(dir)
	writeCodexHooksForDoctorTest(t, dir, fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{
      "matcher": "startup",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" --city %s prime --hook --hook-format codex"
      }]
    }],
    "PreCompact": [{
      "matcher": "",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && \"${GC_BIN:-gc}\" --city %s handoff --auto --hook-format codex \"context cycle\""
      }]
    }]
  }
}`, city, city))

	check := newCodexHooksDriftCheck(dir, []string{dir})
	if result := check.Run(&doctor.CheckContext{}); result.Status != doctor.StatusWarning {
		t.Fatalf("status = %v, want warning; message=%s", result.Status, result.Message)
	}
	if err := check.Fix(&doctor.CheckContext{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}
	if result := check.Run(&doctor.CheckContext{}); result.Status != doctor.StatusOK {
		t.Fatalf("status after fix = %v, want ok; message=%s", result.Status, result.Message)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), `{ [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && `); got != 2 {
		t.Fatalf("the fixed file has %d guards, want one for each of its two lines:\n%s", got, data)
	}
}

// The file is current but for the guard, and a person chose when its SessionStart
// groups run: they gave one another matcher and a command of their own, and added
// a second one like it. The fix puts the guard into gc's lines and leaves every
// matcher and every other command alone, and so do the starts and ticks after it.
func TestCodexHooksDriftCheckFixKeepsAPersonsGroups(t *testing.T) {
	const mine = `./notes.sh --when "$PWD" && echo 'a > b'`
	type hookLine struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	type group struct {
		Matcher string     `json:"matcher"`
		Hooks   []hookLine `json:"hooks"`
	}
	for _, tc := range []struct {
		name     string
		matchers []string
		sibling  bool
		last     []group // behind those with gc's line
	}{
		{"a matcher and a command beside gc's", []string{"resume"}, true, nil},
		{"two groups that differ in their matcher", []string{"resume", "clear"}, true, nil},
		{"two groups with gc's line alone", []string{"resume", "clear"}, false, nil},
		{"gc's matcher, with a command beside gc's", []string{""}, true, nil},
		{"gc's matcher, with a command beside gc's and a group behind it", []string{""}, true, []group{{Hooks: []hookLine{{"command", mine}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			line := func(guard, call string) string {
				return `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && ` + guard + call
			}
			prime := `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" --city ` + shellquote.Quote(dir) + ` prime --hook --hook-format codex`
			cycle := `"${GC_BIN:-gc}" --city ` + shellquote.Quote(dir) + ` handoff --auto --hook-format codex "context cycle"`
			groups := func(guard string) map[string][]group {
				var starts []group
				for _, matcher := range tc.matchers {
					g := group{Matcher: matcher, Hooks: []hookLine{{"command", line(guard, prime)}}}
					if tc.sibling {
						g.Hooks = append(g.Hooks, hookLine{"command", mine})
					}
					starts = append(starts, g)
				}
				return map[string][]group{
					"SessionStart": append(starts, tc.last...),
					"PreCompact":   append([]group{{Hooks: []hookLine{{"command", line(guard, cycle)}}}}, tc.last...),
				}
			}
			before, err := json.Marshal(map[string]any{"hooks": groups("")})
			if err != nil {
				t.Fatal(err)
			}
			writeCodexHooksForDoctorTest(t, dir, string(before))

			check := newCodexHooksDriftCheck(dir, []string{dir})
			if result := check.Run(&doctor.CheckContext{}); result.Status != doctor.StatusWarning {
				t.Fatalf("status = %v, want warning; message=%s", result.Status, result.Message)
			}
			if err := check.Fix(&doctor.CheckContext{}); err != nil {
				t.Fatalf("Fix: %v", err)
			}
			fixed, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Hooks map[string][]group `json:"hooks"`
			}
			if err := json.Unmarshal(fixed, &got); err != nil {
				t.Fatal(err)
			}
			want := groups(overlay.GCBinGuard)
			if !reflect.DeepEqual(got.Hooks, want) {
				t.Fatalf("the fixed file\n got:  %+v\n want: %+v", got.Hooks, want)
			}

			if result := check.Run(&doctor.CheckContext{}); result.Status != doctor.StatusOK {
				t.Fatalf("status after fix = %v, want ok; message=%s", result.Status, result.Message)
			}
			if err := check.Fix(&doctor.CheckContext{}); err != nil {
				t.Fatalf("second Fix: %v", err)
			}
			again, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
			if err != nil {
				t.Fatal(err)
			}
			if string(again) != string(fixed) {
				t.Fatalf("a second fix changed the file\n before: %s\n after:  %s", fixed, again)
			}

			// Each start stages the shipped file over this one, and the next tick
			// installs it again. gc's own group comes beside those of other matchers,
			// and the event that the file does not have yet comes with the first.
			if tc.matchers[0] != "" {
				want["SessionStart"] = append(want["SessionStart"], group{"startup", []hookLine{{"command", line(overlay.GCBinGuard, prime)}}})
			}
			prompt := `"${GC_BIN:-gc}" --city ` + shellquote.Quote(dir) + ` hook run --timeout 15s --timeout-exit-code 0 -- `
			want["UserPromptSubmit"] = []group{{Hooks: []hookLine{
				{"command", line(overlay.GCBinGuard, prompt+"nudge drain --inject --hook-format codex")},
				{"command", line(overlay.GCBinGuard, prompt+"mail check --inject --hook-format codex")},
			}}}
			shipped := seedCodexOverlay(t)
			for round := 1; round <= 3; round++ {
				if err := runtime.StageProviderOverlayDir(shipped, dir, []string{"codex"}, io.Discard); err != nil {
					t.Fatalf("staging: %v", err)
				}
				staged, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := strings.Count(string(staged), "./notes.sh"), strings.Count(string(fixed), "./notes.sh"); got != want {
					t.Fatalf("start %d left %d of the person's %d commands:\n%s", round, got, want, staged)
				}
				if err := hooks.Install(fsys.OSFS{}, dir, dir, []string{"codex"}); err != nil {
					t.Fatalf("Install: %v", err)
				}
				installed, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
				if err != nil {
					t.Fatal(err)
				}
				got.Hooks = nil
				if err := json.Unmarshal(installed, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Hooks, want) {
					t.Fatalf("the groups after start %d and an install\n got:  %+v\n want: %+v", round, got.Hooks, want)
				}
			}
		})
	}
}

func TestCodexHooksDriftCheckIgnoresCustomHooks(t *testing.T) {
	dir := t.TempDir()
	writeCodexHooksForDoctorTest(t, dir, `{
  "hooks": {
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "printf custom-codex-hook"
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(dir, []string{dir})
	result := check.Run(&doctor.CheckContext{})

	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want ok for user-owned hooks; message=%s", result.Status, result.Message)
	}
}

func TestCodexHooksDriftCheckFixUpgradesManagedHooks(t *testing.T) {
	dir := t.TempDir()
	writeCodexHooksForDoctorTest(t, dir, `{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(dir, []string{dir})
	if err := check.Fix(&doctor.CheckContext{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}
	result := check.Run(&doctor.CheckContext{})
	if result.Status != doctor.StatusOK {
		t.Fatalf("status after fix = %v, want ok; message=%s", result.Status, result.Message)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks: %v", err)
	}
	if !strings.Contains(string(data), "PreCompact") {
		t.Fatalf("fixed hooks missing PreCompact:\n%s", string(data))
	}
}

func TestNewCodexHooksDriftCheckCleansDedupesAndSortsDirs(t *testing.T) {
	check := newCodexHooksDriftCheck("/city", []string{" /z/../z ", "", "/a", "/a/."})

	if got, want := strings.Join(check.dirs, ","), "/a,/z"; got != want {
		t.Fatalf("dirs = %q, want %q", got, want)
	}
	if got, want := check.Name(), "codex-hooks-drift"; got != want {
		t.Fatalf("Name = %q, want %q", got, want)
	}
	if !check.CanFix() {
		t.Fatal("CanFix = false, want true")
	}
}

func TestCodexHooksDriftCheckFixBindsAgentWorkDirToCityRoot(t *testing.T) {
	cityDir := t.TempDir()
	agentDir := filepath.Join(cityDir, ".gc", "agents", "reviewer")
	writeCodexHooksForDoctorTest(t, agentDir, `{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(cityDir, []string{agentDir})
	if err := check.Fix(&doctor.CheckContext{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(agentDir, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, `\"${GC_BIN:-gc}\" --city `) {
		t.Fatalf("fixed hooks missing explicit --city binding:\n%s", got)
	}
	if !strings.Contains(got, shellquote.Quote(cityDir)) {
		t.Fatalf("fixed hooks missing city root %q:\n%s", cityDir, got)
	}
	if strings.Contains(got, shellquote.Quote(agentDir)) {
		t.Fatalf("fixed hooks rebound to agent workdir %q:\n%s", agentDir, got)
	}
}

func TestCodexHooksDriftCheckReportsManagedWrongCityBinding(t *testing.T) {
	cityDir := t.TempDir()
	writeCodexHooksForDoctorTest(t, cityDir, `{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" --city /old/city prime --hook --hook-format codex"
      }]
    }],
    "PreCompact": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" --city /old/city handoff --auto --hook-format codex \"context cycle\""
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(cityDir, []string{cityDir})
	result := check.Run(&doctor.CheckContext{})
	if result.Status != doctor.StatusWarning {
		t.Fatalf("status = %v, want warning; message=%s", result.Status, result.Message)
	}
}

func TestCodexHooksDriftCheckFixRebindsManagedWrongCityBinding(t *testing.T) {
	cityDir := t.TempDir()
	writeCodexHooksForDoctorTest(t, cityDir, `{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" --city /old/city prime --hook --hook-format codex"
      }]
    }],
    "PreCompact": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" --city /old/city handoff --auto --hook-format codex \"context cycle\""
      }]
    }]
  }
}`)

	check := newCodexHooksDriftCheck(cityDir, []string{cityDir})
	if err := check.Fix(&doctor.CheckContext{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(cityDir, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, shellquote.Quote(cityDir)) {
		t.Fatalf("fixed hooks missing city root %q:\n%s", cityDir, got)
	}
	if strings.Contains(got, "/old/city") {
		t.Fatalf("stale city binding survived:\n%s", got)
	}
}

func TestCodexHookWorkDirsIncludesActiveRigPaths(t *testing.T) {
	cfg := &config.City{
		Rigs: []config.Rig{
			{Name: "active", Path: "/rig/active"},
			{Name: "blank", Path: " "},
			{Name: "suspended", Path: "/rig/suspended", SuspendedOnStart: true},
		},
	}

	got := codexHookWorkDirs("/city", cfg)
	if strings.Join(got, ",") != "/city,/rig/active" {
		t.Fatalf("work dirs = %#v, want city plus active rig only", got)
	}
	if got := codexHookWorkDirs("/city", nil); len(got) != 1 || got[0] != "/city" {
		t.Fatalf("nil config work dirs = %#v, want city only", got)
	}
}

func TestCodexHookWorkDirsIncludesResolvedAgentWorkDirs(t *testing.T) {
	cityDir := t.TempDir()
	activeRig := filepath.Join(cityDir, "rigs", "active")
	suspendedRig := filepath.Join(cityDir, "rigs", "suspended")
	agentWorkDir := filepath.Join(cityDir, ".gc", "agents", "reviewer")
	cfg := &config.City{
		Workspace: config.Workspace{InstallAgentHooks: []string{"codex"}},
		Rigs: []config.Rig{
			{Name: "active", Path: activeRig},
			{Name: "suspended", Path: suspendedRig, SuspendedOnStart: true},
		},
		Agents: []config.Agent{
			{Name: "reviewer", Dir: "active", WorkDir: agentWorkDir},
			{Name: "gemini", Dir: "active", InstallAgentHooks: []string{"gemini"}, WorkDir: filepath.Join(cityDir, ".gc", "agents", "gemini")},
			{Name: "parked", Dir: "active", WorkDir: filepath.Join(cityDir, ".gc", "agents", "parked"), Suspended: true},
			{Name: "codex", Dir: "suspended", WorkDir: filepath.Join(cityDir, ".gc", "agents", "suspended")},
		},
	}

	got := codexHookWorkDirs(cityDir, cfg)

	assertDoctorPathPresent(t, got, cityDir)
	assertDoctorPathPresent(t, got, activeRig)
	assertDoctorPathPresent(t, got, agentWorkDir)
	assertDoctorPathAbsent(t, got, suspendedRig)
	assertDoctorPathAbsent(t, got, filepath.Join(cityDir, ".gc", "agents", "gemini"))
	assertDoctorPathAbsent(t, got, filepath.Join(cityDir, ".gc", "agents", "parked"))
	assertDoctorPathAbsent(t, got, filepath.Join(cityDir, ".gc", "agents", "suspended"))
}

func TestCodexHookWorkDirsIncludesBoundedPoolInstanceWorkDirs(t *testing.T) {
	cityDir := t.TempDir()
	rigDir := filepath.Join(cityDir, "rigs", "active")
	maxSessions := 2
	cfg := &config.City{
		Workspace: config.Workspace{InstallAgentHooks: []string{"codex"}},
		Rigs:      []config.Rig{{Name: "active", Path: rigDir}},
		Agents: []config.Agent{{
			Name:              "worker",
			Dir:               "active",
			WorkDir:           filepath.Join(".gc", "worktrees", "{{.Rig}}", "{{.AgentBase}}"),
			MaxActiveSessions: &maxSessions,
		}},
	}

	got := codexHookWorkDirs(cityDir, cfg)

	assertDoctorPathPresent(t, got, filepath.Join(cityDir, ".gc", "worktrees", "active", "worker"))
	assertDoctorPathPresent(t, got, filepath.Join(cityDir, ".gc", "worktrees", "active", "worker.pool-1"))
	assertDoctorPathPresent(t, got, filepath.Join(cityDir, ".gc", "worktrees", "active", "worker.pool-2"))
}

func TestCodexHooksMissingPreCompactRejectsUnreadableAndMalformedFiles(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, ".codex", "hooks.json")
	if codexHooksMissingPreCompact(missingPath) {
		t.Fatal("missing file reported as stale")
	}

	writeCodexHooksForDoctorTest(t, dir, `{not-json`)
	if codexHooksMissingPreCompact(missingPath) {
		t.Fatal("malformed JSON reported as stale")
	}

	writeCodexHooksForDoctorTest(t, dir, `{"notHooks": {}}`)
	if codexHooksMissingPreCompact(missingPath) {
		t.Fatal("file without hooks map reported as stale")
	}
}

func TestCodexHooksMissingPreCompactRequiresManagedCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".codex", "hooks.json")
	writeCodexHooksForDoctorTest(t, dir, `{
  "hooks": {
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "printf custom"
      }]
    }]
  }
}`)

	if codexHooksMissingPreCompact(path) {
		t.Fatal("custom-only hooks reported as missing managed PreCompact")
	}
}

func TestCodexHooksNeedUpgradeRejectsUnreadableMalformedAndCustomFiles(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, ".codex", "hooks.json")
	if codexHooksNeedUpgrade(missingPath, "/city") {
		t.Fatal("missing file reported stale")
	}

	writeCodexHooksForDoctorTest(t, dir, `{not-json`)
	if codexHooksNeedUpgrade(missingPath, "/city") {
		t.Fatal("malformed JSON reported stale")
	}

	writeCodexHooksForDoctorTest(t, dir, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"FOO=1 gc mail check --inject --hook-format codex"}]}]}}`)
	if codexHooksNeedUpgrade(missingPath, "/city") {
		t.Fatal("env-prefixed custom hooks reported stale")
	}
}

func assertDoctorPathPresent(t *testing.T, paths []string, want string) {
	t.Helper()
	want = filepath.Clean(want)
	for _, path := range paths {
		if filepath.Clean(path) == want {
			return
		}
	}
	t.Fatalf("paths = %#v, want %s present", paths, want)
}

func assertDoctorPathAbsent(t *testing.T, paths []string, want string) {
	t.Helper()
	want = filepath.Clean(want)
	for _, path := range paths {
		if filepath.Clean(path) == want {
			t.Fatalf("paths = %#v, want %s absent", paths, want)
		}
	}
}

func writeCodexHooksForDoctorTest(t *testing.T, dir, data string) {
	t.Helper()
	hookDir := filepath.Join(dir, ".codex")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "hooks.json"), []byte(data), 0o644); err != nil {
		t.Fatalf("write hooks: %v", err)
	}
}
