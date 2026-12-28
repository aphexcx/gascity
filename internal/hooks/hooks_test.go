package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func claudeHookCommand(t *testing.T, data []byte, event string) string {
	t.Helper()
	entries := claudeHookEntries(t, data, event)
	if len(entries) == 0 || len(entries[0].Hooks) == 0 {
		t.Fatalf("missing claude hook for %s", event)
	}
	return entries[0].Hooks[0].Command
}

type claudeHookEntry struct {
	Matcher string `json:"matcher"`
	Hooks   []struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	} `json:"hooks"`
}

// claudeTemplateCommand returns the first command the Claude template has today
// under event.
func claudeTemplateCommand(t *testing.T, event string) string {
	t.Helper()
	data, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	return claudeHookCommand(t, data, event)
}

func claudeHookEntries(t *testing.T, data []byte, event string) []claudeHookEntry {
	t.Helper()
	var cfg struct {
		Hooks map[string][]claudeHookEntry `json:"hooks"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal claude hooks: %v", err)
	}
	return cfg.Hooks[event]
}

// claudeSettingsHomeFoldersFirst is, byte for byte, the last Claude template that
// put the home folders ahead of $PATH and called plain gc in four of its lines; the
// fifth, slack context-reset, had no guard for a GC_BIN that is gone. Cities still
// hold settings files written from it.
const claudeSettingsHomeFoldersFirst = `{
  "skipDangerousModePermissionPrompt": true,
  "enableAllProjectMcpServers": true,
  "editorMode": "normal",
  "awaySummaryEnabled": false,
  "promptSuggestionEnabled": false,
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
          }
        ]
      },
      {
        "matcher": "compact|clear",
        "hooks": [
          {
            "type": "command",
            "command": "export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && \"${GC_BIN:-gc}\" hook run --timeout 5s --timeout-exit-code 0 --optional-pack -- slack context-reset"
          }
        ]
      }
    ],
    "PreCompact": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc handoff --auto \"context cycle\""
          }
        ]
      }
    ],
    "UserPromptSubmit": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject"
          },
          {
            "type": "command",
            "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject"
          }
        ]
      }
    ]
  }
}
`

func codexHookCommand(t *testing.T, data []byte, event string) string {
	t.Helper()
	entries := claudeHookEntries(t, data, event)
	if len(entries) == 0 || len(entries[0].Hooks) == 0 {
		t.Fatalf("missing codex hook for %s", event)
	}
	return entries[0].Hooks[0].Command
}

func TestSupportedProviders(t *testing.T) {
	got := SupportedProviders()
	want := map[string]bool{
		"claude": true, "codex": true, "gemini": true, "kiro": true, "opencode": true,
		"mimocode": true, "groq": true, "cerebras": true, "copilot": true, "cursor": true,
		"pi": true, "omp": true, "antigravity": true, "kimi": true,
	}
	if len(got) != len(want) {
		t.Fatalf("SupportedProviders() = %v, want %d entries", got, len(want))
	}
	for _, p := range got {
		if !want[p] {
			t.Errorf("unexpected provider %q", p)
		}
	}
}

func TestValidateAcceptsSupported(t *testing.T) {
	if err := Validate([]string{"claude", "codex", "gemini", "antigravity"}); err != nil {
		t.Errorf("Validate([claude codex gemini antigravity]) = %v, want nil", err)
	}
}

func TestValidateRejectsUnsupported(t *testing.T) {
	err := Validate([]string{"claude", "amp", "auggie", "bogus"})
	if err == nil {
		t.Fatal("Validate should reject amp, auggie, and bogus")
	}
	// Amp and Auggie CLIs both DO expose hook mechanisms in their own
	// docs; Gas Town just has not wired hook installation for them yet.
	// The error message must reflect that accurately so users know to
	// track gap 4 of #672 instead of believing the providers themselves
	// are hookless.
	if !strings.Contains(err.Error(), "amp (hooks not yet wired") {
		t.Errorf("error should mention amp is unwired: %v", err)
	}
	if !strings.Contains(err.Error(), "auggie (hooks not yet wired") {
		t.Errorf("error should mention auggie is unwired: %v", err)
	}
	if !strings.Contains(err.Error(), "#672") {
		t.Errorf("error should reference the tracking audit issue: %v", err)
	}
	if !strings.Contains(err.Error(), "bogus (unknown)") {
		t.Errorf("error should mention bogus: %v", err)
	}
}

func TestValidateEmpty(t *testing.T) {
	if err := Validate(nil); err != nil {
		t.Errorf("Validate(nil) = %v, want nil", err)
	}
}

func TestInstallClaude(t *testing.T) {
	fs := fsys.NewFake()
	err := Install(fs, "/city", "/work", []string{"claude"})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Post stale-mirror fix: hooks/claude.json is no longer seeded on
	// fresh installs. The gc-managed .gc/settings.json is the sole
	// Install output for a claude-only fresh install.
	if _, ok := fs.Files["/city/hooks/claude.json"]; ok {
		t.Fatal("hooks/claude.json should NOT be written on fresh install (stale-mirror risk)")
	}
	runtimeData, ok := fs.Files["/city/.gc/settings.json"]
	if !ok {
		t.Fatal("expected /city/.gc/settings.json to be written")
	}
	s := string(runtimeData)
	if !strings.Contains(s, "SessionStart") {
		t.Error("claude settings should contain SessionStart hook")
	}
	lines := claudeHookLines(t, runtimeData)
	if len(lines) != 8 {
		t.Errorf("fresh claude settings hold %d hook lines, want 8", len(lines))
	}
	for _, line := range lines {
		if !strings.HasPrefix(line.Command, claudeHookPrefix) {
			t.Errorf("%s does not start with %q: %s", line.Where, claudeHookPrefix, line.Command)
		}
	}
	sessionStartCommand := claudeHookCommand(t, runtimeData, "SessionStart")
	if !strings.Contains(sessionStartCommand, managedGCBinInvocation+" prime --hook --hook-format codex") {
		t.Error("claude SessionStart hook should contain gc prime --hook --hook-format codex")
	}
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Error("claude SessionStart hook should mark managed hook event")
	}
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Error("claude SessionStart hook should mark managed hook invocation")
	}
	if entries := claudeHookEntries(t, runtimeData, "SessionStart"); len(entries) == 0 || entries[0].Matcher != "startup" {
		t.Errorf("claude SessionStart matcher should be \"startup\" to avoid re-injecting prompt on resume/clear/compact, got %q", func() string {
			if len(entries) == 0 {
				return ""
			}
			return entries[0].Matcher
		}())
	}
	if !strings.Contains(claudeHookCommand(t, runtimeData, "PreCompact"), managedGCBinInvocation+` handoff --auto "context cycle"`) {
		t.Error("claude PreCompact hook should use gc handoff --auto (not gc prime or restart handoff) on compaction")
	}
	if !strings.Contains(s, `\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`) {
		t.Error("claude settings should run nudge drain through gc hook run")
	}
	if !strings.Contains(s, `\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`) {
		t.Error("claude settings should run mail check through gc hook run")
	}
	if strings.Contains(s, " hook --inject") {
		t.Error("fresh claude settings should not install no-op gc hook --inject")
	}
	if !strings.Contains(s, `"skipDangerousModePermissionPrompt": true`) {
		t.Error("claude settings should contain skipDangerousModePermissionPrompt")
	}
	if !strings.Contains(s, `"enableAllProjectMcpServers": true`) {
		t.Error("claude settings should pre-approve project MCP servers (enableAllProjectMcpServers) so managed agents don't block on the 'New MCP server found' trust modal (#3466)")
	}
	if !strings.Contains(s, `"editorMode": "normal"`) {
		t.Error("claude settings should contain editorMode")
	}
	if !strings.Contains(s, `"awaySummaryEnabled": false`) {
		t.Error("claude settings should disable awaySummaryEnabled to prevent idle stalls (gh-1962)")
	}
	if !strings.Contains(s, `"promptSuggestionEnabled": false`) {
		t.Error("claude settings should disable promptSuggestionEnabled: an idle session's suggestion fills the input box a nudge types into")
	}
	if !strings.Contains(s, `$HOME/go/bin`) {
		t.Error("claude hook commands should include PATH export")
	}
}

func TestInstallClaudeSessionStartContextReset(t *testing.T) {
	fs := fsys.NewFake()
	const path = "/city/.gc/settings.json"
	const startup = claudeHookPrefix + `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart ` + managedGCBinInvocation + ` prime --hook --hook-format codex`
	const reset = claudeHookPrefix + managedGCBinInvocation + ` hook run --timeout 5s --timeout-exit-code 0 --optional-pack -- slack context-reset`
	for _, phase := range []string{"install", "reinstall"} {
		if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		entries := claudeHookEntries(t, fs.Files[path], "SessionStart")
		if len(entries) != 2 {
			t.Fatalf("%s: got %d SessionStart entries, want startup and compact|clear", phase, len(entries))
		}
		for i, want := range []struct{ matcher, command string }{{"startup", startup}, {"compact|clear", reset}} {
			entry := entries[i]
			if entry.Matcher != want.matcher || len(entry.Hooks) != 1 || entry.Hooks[0].Type != "command" || entry.Hooks[0].Command != want.command {
				t.Errorf("%s: SessionStart[%d] = %+v, want one %q command %q", phase, i, entry, want.matcher, want.command)
			}
		}
	}
}

// TestInstallClaudeOverSettingsWithHomeFoldersFirst says what an install does in
// a city whose settings hold the lines of the template before today's: the five
// old lines get the template's form, in .gc/settings.json and in
// hooks/claude.json. A line that is older still gets there in the same install.
// Everything the city wrote itself stays, and so does the whole of a
// hooks/claude.json next to a .claude/settings.json, which is the source then. A
// second install finds nothing left to do, and in no case does an event run a
// managed line twice.
func TestInstallClaudeOverSettingsWithHomeFoldersFirst(t *testing.T) {
	const (
		runtimePath = "/city/.gc/settings.json"
		hookPath    = "/city/hooks/claude.json"
		cityPath    = "/city/.claude/settings.json"
		cityOwn     = `{"model": "own-model", "hooks": {"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "own stop hook"}]}]}}`
	)
	embedded, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	template := string(embedded)
	replaceOnce := func(settings, old, replacement string) string {
		t.Helper()
		if n := strings.Count(settings, old); n != 1 {
			t.Fatalf("the settings hold %q %d times, want once", old, n)
		}
		return strings.Replace(settings, old, replacement, 1)
	}
	// withOwn adds a setting, a hook in an entry of gc's, an entry under one of
	// gc's events and an event to settings.
	withOwn := func(settings string) string {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal([]byte(settings), &doc); err != nil {
			t.Fatalf("parsing settings: %v", err)
		}
		own := func(command string) map[string]any { return map[string]any{"type": "command", "command": command} }
		doc["model"] = "own-model"
		hooks := doc["hooks"].(map[string]any)
		prompt := hooks["UserPromptSubmit"].([]any)[0].(map[string]any)
		prompt["hooks"] = append(prompt["hooks"].([]any), own("own prompt hook"))
		hooks["PreCompact"] = append(hooks["PreCompact"].([]any), map[string]any{"matcher": "manual", "hooks": []any{own("own compact hook")}})
		hooks["Stop"] = []any{map[string]any{"matcher": "", "hooks": []any{own("own stop hook")}}}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshaling settings: %v", err)
		}
		return string(data)
	}
	merged := func(base, over string) string {
		t.Helper()
		data, err := overlay.MergeSettingsJSON([]byte(base), []byte(over), overlay.WithWrapBareHooks())
		if err != nil {
			t.Fatalf("merging settings: %v", err)
		}
		return string(data)
	}
	canonical := func(settings string) string {
		t.Helper()
		data, err := overlay.CanonicalJSON([]byte(settings))
		if err != nil {
			t.Fatalf("canonical settings: %v", err)
		}
		return string(data)
	}

	templateWithOwn := merged(template, withOwn(template))
	for _, own := range []string{`"own prompt hook"`, `"own compact hook"`, `"own stop hook"`, `"own-model"`} {
		if n := strings.Count(templateWithOwn, own); n != 1 {
			t.Fatalf("the wanted settings hold %s %d times, want once", own, n)
		}
	}

	beforeKey := replaceOnce(claudeSettingsHomeFoldersFirst, "  \"promptSuggestionEnabled\": false,\n", "")
	stillOlder := claudeSettingsHomeFoldersFirst
	for _, line := range [][2]string{
		{`"matcher": "startup"`, `"matcher": ""`},
		{`GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex`, `gc prime --hook`},
		{`gc handoff --auto \"context cycle\"`, `gc handoff \"context cycle\"`},
		{`gc hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`, `gc nudge drain --inject`},
		{`gc hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`, `gc mail check --inject`},
	} {
		stillOlder = replaceOnce(stillOlder, line[0], line[1])
	}

	contextReset := func(settings string) string {
		t.Helper()
		for _, line := range claudeHookLines(t, []byte(settings)) {
			if strings.Contains(line.Command, "slack context-reset") {
				return strconv.Quote(line.Command)
			}
		}
		t.Fatalf("no slack context-reset line in the settings:\n%s", settings)
		return ""
	}
	oldContextReset := replaceOnce(template, contextReset(template), contextReset(claudeSettingsHomeFoldersFirst))

	for _, tc := range []struct {
		name        string
		files, want map[string]string
	}{
		{
			name:  "written by the old template",
			files: map[string]string{runtimePath: claudeSettingsHomeFoldersFirst},
			want:  map[string]string{runtimePath: canonical(template)},
		},
		{
			name:  "with hooks and a setting of the city's own",
			files: map[string]string{runtimePath: withOwn(claudeSettingsHomeFoldersFirst)},
			want:  map[string]string{runtimePath: templateWithOwn},
		},
		{
			name:  "written by a still older template",
			files: map[string]string{runtimePath: stillOlder},
			want:  map[string]string{runtimePath: canonical(template)},
		},
		{
			name:  "old in the slack context-reset line only",
			files: map[string]string{runtimePath: oldContextReset},
			want:  map[string]string{runtimePath: canonical(template)},
		},
		{
			name:  "older hooks/claude.json, with hooks and a setting of the city's own",
			files: map[string]string{hookPath: withOwn(claudeSettingsHomeFoldersFirst), runtimePath: claudeSettingsHomeFoldersFirst},
			want:  map[string]string{hookPath: templateWithOwn, runtimePath: templateWithOwn},
		},
		{
			name:  "older hooks/claude.json equal to .gc/settings.json, from before a key of the template",
			files: map[string]string{hookPath: beforeKey, runtimePath: beforeKey},
			want:  map[string]string{hookPath: canonical(template), runtimePath: canonical(template)},
		},
		{
			name:  "city with its own .claude/settings.json",
			files: map[string]string{cityPath: cityOwn, runtimePath: merged(claudeSettingsHomeFoldersFirst, cityOwn)},
			want:  map[string]string{cityPath: cityOwn, runtimePath: merged(template, cityOwn)},
		},
		{
			name:  "city with its own .claude/settings.json beside its own hooks/claude.json",
			files: map[string]string{cityPath: cityOwn, hookPath: withOwn(claudeSettingsHomeFoldersFirst)},
			want:  map[string]string{cityPath: cityOwn, hookPath: withOwn(claudeSettingsHomeFoldersFirst), runtimePath: merged(template, cityOwn)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			for path, data := range tc.files {
				fs.Files[path] = []byte(data)
			}
			for _, phase := range []string{"first install", "second install"} {
				if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
					t.Fatalf("%s: %v", phase, err)
				}
				for path, want := range tc.want {
					assertSameSettings(t, phase+": "+path, string(fs.Files[path]), want)
				}
				assertNoManagedClaudeLineTwice(t, fs.Files[runtimePath])
			}
		})
	}
}

// TestInstallClaudeKeepsLineCityDotClaudeSettingsHolds holds that no event has two
// texts for one gc call in a city's .claude/settings.json and .gc/settings.json
// together. A session in the city's root reads both files, and Claude Code runs a
// command once only when both hold the same text. gc never writes the first file,
// so an old line in it stays as it is in the second.
func TestInstallClaudeKeepsLineCityDotClaudeSettingsHolds(t *testing.T) {
	const (
		cityPath    = "/city/.claude/settings.json"
		hookPath    = "/city/hooks/claude.json"
		runtimePath = "/city/.gc/settings.json"
	)
	calls := []struct{ event, args string }{
		{"SessionStart", "prime --hook --hook-format codex"},
		{"SessionStart", "slack context-reset"},
		{"PreCompact", `handoff --auto "context cycle"`},
		{"UserPromptSubmit", "nudge drain --inject"},
		{"UserPromptSubmit", "mail check --inject"},
	}
	// commands returns every command of the settings that makes the call.
	commands := func(settings []byte, event, args string) []string {
		t.Helper()
		var found []string
		for _, line := range claudeHookLines(t, settings) {
			if line.Event == event && strings.Contains(line.Command, args) {
				found = append(found, line.Command)
			}
		}
		return found
	}
	template, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	const ownStop = `"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "own stop hook"}]}]`
	oldPreCompact := `"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": ` +
		strconv.Quote(claudeHookCommand(t, []byte(claudeSettingsHomeFoldersFirst), "PreCompact")) + `}]}]`

	for _, tc := range []struct {
		name, city string
		old        []string // the calls that keep the text of the old template
	}{
		{
			name: "all five old lines and a hook of the city's own",
			city: strings.Replace(claudeSettingsHomeFoldersFirst, `"hooks": {`, `"hooks": {`+ownStop+`,`, 1),
			old:  []string{calls[0].args, calls[1].args, calls[2].args, calls[3].args, calls[4].args},
		},
		{
			name: "only the old PreCompact line",
			city: `{"hooks": {` + oldPreCompact + `, ` + ownStop + `}}`,
			old:  []string{calls[2].args},
		},
		{
			name: "none of gc's lines",
			city: `{"hooks": {` + ownStop + `}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			fs.Files[cityPath] = []byte(tc.city)
			fs.Files[hookPath] = []byte(claudeSettingsHomeFoldersFirst)
			var first string
			for _, phase := range []string{"first install", "second install"} {
				if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
					t.Fatalf("%s: %v", phase, err)
				}
				runtime := fs.Files[runtimePath]
				for _, call := range calls {
					source := template
					if slices.Contains(tc.old, call.args) {
						source = []byte(claudeSettingsHomeFoldersFirst)
					}
					want := commands(source, call.event, call.args)
					if len(want) != 1 {
						t.Fatalf("%s %s: %d lines to compare with, want one", call.event, call.args, len(want))
					}
					got := commands(runtime, call.event, call.args)
					if !slices.Equal(got, want) {
						t.Errorf("%s: %s in .gc/settings.json\n got:  %q\n want: %q", phase, call.event, got, want)
					}
					texts := slices.Concat(commands(fs.Files[cityPath], call.event, call.args), got)
					slices.Sort(texts)
					if texts = slices.Compact(texts); len(texts) != 1 {
						t.Errorf("%s: %s has %d texts for one call over the two files:\n %s", phase, call.event, len(texts), strings.Join(texts, "\n "))
					}
				}
				if got := commands(runtime, "Stop", "own stop hook"); len(got) != 1 {
					t.Errorf("%s: the city's own hook stands %d times in .gc/settings.json, want once", phase, len(got))
				}
				if string(fs.Files[cityPath]) != tc.city {
					t.Errorf("%s: .claude/settings.json was written", phase)
				}
				if string(fs.Files[hookPath]) != claudeSettingsHomeFoldersFirst {
					t.Errorf("%s: hooks/claude.json was written", phase)
				}
				if first == "" {
					first = string(runtime)
				}
				assertSameSettings(t, phase+": "+runtimePath, string(runtime), first)
			}
		})
	}
}

// TestInstallClaudeKeepsEveryCommandOfTheCity holds what one event looks like after
// two installs and after four, in each file they write: every command the city wrote
// is there with its fields and in its order, and gc's own line stands beside them
// once. From the third install on none writes anything. The city's file has the same
// entries in each of the three places an install takes them from.
func TestInstallClaudeKeepsEveryCommandOfTheCity(t *testing.T) {
	const (
		projectPath = "/city/.claude/settings.json"
		hookPath    = "/city/hooks/claude.json"
		runtimePath = "/city/.gc/settings.json"
	)
	template, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	// line returns the one command under event that has the words in it.
	line := func(settings []byte, event, words string) string {
		t.Helper()
		var found []string
		for _, line := range claudeHookLines(t, settings) {
			if line.Event == event && strings.Contains(line.Command, words) {
				found = append(found, line.Command)
			}
		}
		if len(found) != 1 {
			t.Fatalf("%d %s lines with %q, want one", len(found), event, words)
		}
		return found[0]
	}
	old := []byte(claudeSettingsHomeFoldersFirst)
	var (
		handoff, oldHandoff = line(template, "PreCompact", "handoff"), line(old, "PreCompact", "handoff")
		nudge, oldNudge     = line(template, "UserPromptSubmit", "nudge drain"), line(old, "UserPromptSubmit", "nudge drain")
		mail, oldMail       = line(template, "UserPromptSubmit", "mail check"), line(old, "UserPromptSubmit", "mail check")
		prime, oldPrime     = line(template, "SessionStart", "prime --hook"), line(old, "SessionStart", "prime --hook")
		reset, oldReset     = line(template, "SessionStart", "slack context-reset"), line(old, "SessionStart", "slack context-reset")
	)
	const (
		plainHandoff   = `gc handoff --auto "context cycle"`
		programHandoff = `"${GC_BIN:-gc}" handoff --auto "context cycle"`
		limit          = canonicalGCPathPrefixAppend
	)
	// guardedFor returns a line of the template with another city in it.
	guardedFor := func(city, line string) string {
		return strings.Replace(line, `"${GC_BIN:-gc}" `, `"${GC_BIN:-gc}" --city `+city+` `, 1)
	}

	type hook = map[string]any
	bare := func(command string) hook { return hook{"type": "command", "command": command} }
	limited := func(command string) hook { return hook{"type": "command", "command": command, "timeout": 7} }
	unmatched := func(hooks ...hook) hook { return hook{"hooks": hooks} }
	wrapped := func(matcher string, hooks ...hook) hook { return hook{"matcher": matcher, "hooks": hooks} }
	// stands returns the hooks of the event, each with the matcher it stands under.
	stands := func(settings []byte, event string) []string {
		t.Helper()
		var doc struct {
			Hooks map[string][]struct {
				Matcher string
				Hooks   []struct {
					Command string
					Timeout int
				}
			}
		}
		if err := json.Unmarshal(settings, &doc); err != nil {
			t.Fatalf("parsing settings: %v", err)
		}
		var found []string
		for _, entry := range doc.Hooks[event] {
			if len(entry.Hooks) == 0 {
				t.Errorf("%s: an entry without a hook under matcher %q", event, entry.Matcher)
			}
			for _, h := range entry.Hooks {
				text := fmt.Sprintf("%q: %s", entry.Matcher, h.Command)
				if h.Timeout != 0 {
					text += fmt.Sprintf(" (timeout %d)", h.Timeout)
				}
				found = append(found, text)
			}
		}
		return found
	}

	for _, tc := range []struct {
		name, event string
		entries     []hook
		want        []string
		wantProject []string // where .claude/settings.json is the source, if it differs
	}{
		{
			name: "two bare commands", event: "PreCompact",
			entries: []hook{limited("first"), bare("second")},
			want:    []string{`"": ` + handoff, `"": first (timeout 7)`, `"": second`},
		},
		{
			name: "two wrapped commands that share a matcher", event: "PreCompact",
			entries: []hook{wrapped("manual", limited("first")), wrapped("manual", bare("second"))},
			want:    []string{`"": ` + handoff, `"manual": first (timeout 7)`, `"manual": second`},
		},
		{
			name: "one bare command", event: "PreCompact",
			entries: []hook{bare("first")},
			want:    []string{`"": ` + handoff, `"": first`},
		},
		{
			name: "two commands under the matcher of gc's own line, in its place", event: "PreCompact",
			entries: []hook{wrapped("", bare("first")), wrapped("", bare("second"))},
			want:    []string{`"": first`, `"": second`},
		},
		{
			name: "gc's line, bare and with a timeout, beside a bare command", event: "PreCompact",
			entries: []hook{bare("first"), limited(handoff)},
			want:    []string{`"": first`, `"": ` + handoff + ` (timeout 7)`},
		},
		{
			name: "gc's old line, bare", event: "PreCompact",
			entries:     []hook{bare(oldHandoff), bare("first")},
			want:        []string{`"": ` + handoff, `"": first`},
			wantProject: []string{`"": ` + oldHandoff, `"": first`},
		},
		{
			name: "gc's line without its prefix, bare", event: "PreCompact",
			entries: []hook{bare(plainHandoff)},
			want:    []string{`"": ` + plainHandoff},
		},
		{
			name: "gc's line without its prefix, the program as in the template", event: "PreCompact",
			entries: []hook{unmatched(bare(programHandoff))},
			want:    []string{`"": ` + programHandoff},
		},
		{
			name: "gc's line, bare, after a command under another matcher", event: "PreCompact",
			entries: []hook{wrapped("manual", bare("first")), bare(handoff)},
			want:    []string{`"manual": first`, `"": ` + handoff},
		},
		{
			name: "gc's old line under another matcher for every time", event: "PreCompact",
			entries:     []hook{wrapped("*", bare(oldHandoff))},
			want:        []string{`"*": ` + handoff},
			wantProject: []string{`"*": ` + oldHandoff},
		},
		{
			name: "gc's line under a matcher that is not for every time", event: "PreCompact",
			entries: []hook{wrapped("manual", bare(handoff))},
			want:    []string{`"": ` + handoff, `"manual": ` + handoff},
		},
		{
			name: "a command of the city's own around gc's call, bare", event: "PreCompact",
			entries: []hook{bare("own-wrapper " + plainHandoff)},
			want:    []string{`"": ` + handoff, `"": own-wrapper ` + plainHandoff},
		},
		{
			name: "gc's line, bare, beside a command in its place", event: "PreCompact",
			entries: []hook{wrapped("", bare("first")), bare(handoff)},
			want:    []string{`"": first`, `"": ` + handoff},
		},
		{
			name: "gc's line today and before", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(oldHandoff))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line today and without its prefix", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(plainHandoff))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line without its prefix and today", event: "PreCompact",
			entries: []hook{bare(plainHandoff), wrapped("", bare(handoff))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line in two texts, neither of today", event: "PreCompact",
			entries:     []hook{wrapped("", bare(oldHandoff)), wrapped("", bare(plainHandoff))},
			want:        []string{`"": ` + handoff},
			wantProject: []string{`"": ` + oldHandoff},
		},
		{
			name: "gc's line in two texts under two matchers for every time", event: "PreCompact",
			entries: []hook{wrapped("*", bare(plainHandoff)), unmatched(bare(handoff))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line in two texts under one matcher that is not for every time", event: "PreCompact",
			entries: []hook{wrapped("manual", bare(handoff)), wrapped("manual", bare(plainHandoff))},
			want:    []string{`"": ` + handoff, `"manual": ` + handoff},
		},
		{
			name: "gc's line in two texts in one entry", event: "PreCompact",
			entries: []hook{wrapped("", bare(plainHandoff), limited("first"), bare(handoff))},
			want:    []string{`"": first (timeout 7)`, `"": ` + handoff},
		},
		{
			name: "gc's line in two texts, one between commands of the city's own", event: "PreCompact",
			entries: []hook{wrapped("", limited("first"), bare(plainHandoff), bare("second")), wrapped("", bare(handoff))},
			want:    []string{`"": first (timeout 7)`, `"": second`, `"": ` + handoff},
		},
		{
			name: "gc's line in two texts, one with a timeout", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", limited(plainHandoff))},
			want:    []string{`"": ` + plainHandoff + ` (timeout 7)`},
		},
		{
			name: "gc's line today and a restarting one with a timeout", event: "PreCompact",
			entries:     []hook{wrapped("", limited(`gc handoff "context cycle"`)), wrapped("", bare(handoff))},
			want:        []string{`"": ` + plainHandoff + ` (timeout 7)`},
			wantProject: []string{`"": ` + handoff}, // the other is no text of the project file
		},
		{
			name: "gc's two prompt lines today and before", event: "UserPromptSubmit",
			entries: []hook{unmatched(bare(oldNudge), bare(oldMail)), wrapped("", bare(nudge), bare(mail))},
			want:    []string{`"": ` + nudge, `"": ` + mail},
		},
		{
			name: "gc's start line today and before", event: "SessionStart",
			entries: []hook{wrapped("startup", bare(prime)), wrapped("", bare(`gc prime --hook`))},
			want:    []string{`"startup": ` + prime, `"compact|clear": ` + reset},
		},
		{
			name: "gc's call for another city beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(`gc --city /elsewhere handoff --auto "context cycle"`))},
			want:    []string{`"": ` + handoff, `"": gc --city /elsewhere handoff --auto "context cycle"`},
		},
		{
			name: "gc's prompt call for another city beside gc's lines", event: "UserPromptSubmit",
			entries: []hook{wrapped("", bare(`gc --city /elsewhere nudge drain --inject`)), wrapped("", bare(nudge), bare(mail))},
			want:    []string{`"": gc --city /elsewhere nudge drain --inject`, `"": ` + nudge, `"": ` + mail},
		},
		{
			name: "gc's prompt calls for another city in the entry of gc's lines", event: "UserPromptSubmit",
			entries: []hook{wrapped("", bare(nudge), bare(limit+`gc --city=/elsewhere nudge drain --inject`), bare(mail), bare(guardedFor("/elsewhere", mail)))},
			want: []string{
				`"": ` + nudge, `"": ` + limit + `gc --city=/elsewhere nudge drain --inject`,
				`"": ` + mail, `"": ` + guardedFor("/elsewhere", mail),
			},
		},
		{
			name: "gc's prompt call marked for another event beside gc's lines", event: "UserPromptSubmit",
			entries: []hook{wrapped("", bare(`GC_HOOK_EVENT_NAME=SessionStart gc nudge drain --inject`), bare(nudge), bare(mail))},
			want:    []string{`"": GC_HOOK_EVENT_NAME=SessionStart gc nudge drain --inject`, `"": ` + nudge, `"": ` + mail},
		},
		{
			name: "gc's prompt call marked for another event alone, bare", event: "UserPromptSubmit",
			entries: []hook{bare(`GC_HOOK_EVENT_NAME=SessionStart gc nudge drain --inject`)},
			want:    []string{`"": ` + nudge, `"": ` + mail, `"": GC_HOOK_EVENT_NAME=SessionStart gc nudge drain --inject`},
		},
		{
			name: "gc's prompt call for another city alone, bare", event: "UserPromptSubmit",
			entries: []hook{bare(`gc --city /elsewhere nudge drain --inject`)},
			want:    []string{`"": ` + nudge, `"": ` + mail, `"": gc --city /elsewhere nudge drain --inject`},
		},
		{
			name: "gc's handoff for another city alone, bare", event: "PreCompact",
			entries: []hook{bare(`gc --city /elsewhere handoff --auto "context cycle"`)},
			want:    []string{`"": ` + handoff, `"": gc --city /elsewhere handoff --auto "context cycle"`},
		},
		{
			name: "gc's start line for another city, for every start", event: "SessionStart",
			entries: []hook{wrapped("", bare(`gc --city /elsewhere prime --hook`))},
			want:    []string{`"startup": ` + prime, `"compact|clear": ` + reset, `"": gc --city /elsewhere prime --hook`},
		},
		{
			name: "gc's prompt line in two texts that the upgrade changes both", event: "UserPromptSubmit",
			entries:     []hook{wrapped("", bare(`gc nudge drain --inject`)), wrapped("", bare(canonicalGCPathPrefix+`gc nudge drain --inject`), bare(mail))},
			want:        []string{`"": ` + nudge, `"": ` + mail},
			wantProject: []string{`"": gc nudge drain --inject`, `"": ` + mail},
		},
		{
			name: "gc's restarting handoff in two texts", event: "PreCompact",
			entries:     []hook{wrapped("", bare(`gc handoff "context cycle"`)), wrapped("", bare(canonicalGCPathPrefix+`gc handoff "context cycle"`))},
			want:        []string{`"": ` + handoff},
			wantProject: []string{`"": ` + plainHandoff}, // neither text of the file: each ends the session
		},
		{
			name: "gc's line in other quotes and other blanks beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(`gc handoff --auto 'context cycle'`)), wrapped("", bare(`gc  handoff "--auto"  "context cycle"`))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line for this very city beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(`gc --city '/city' handoff --auto "context cycle"`)), wrapped("", bare(`gc --city=/city handoff --auto "context cycle"`))},
			want:    []string{`"": ` + handoff},
		},
		{
			name: "gc's line in a time limit of the city's own beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff), bare(`gc hook run --timeout 15s --timeout-exit-code 0 -- handoff --auto "context cycle"`))},
			want:    []string{`"": ` + handoff, `"": gc hook run --timeout 15s --timeout-exit-code 0 -- handoff --auto "context cycle"`},
		},
		{
			name: "gc's start line marked for another event, without a matcher", event: "SessionStart",
			entries: []hook{unmatched(bare(`GC_HOOK_EVENT_NAME=PreCompact gc prime --hook --hook-format codex`))},
			want:    []string{`"startup": ` + prime, `"compact|clear": ` + reset, `"": GC_HOOK_EVENT_NAME=PreCompact gc prime --hook --hook-format codex`},
		},
		{
			name: "gc's start line in two entries around commands of the city's own", event: "SessionStart",
			entries: []hook{wrapped("startup", bare(`gc prime --hook`)), wrapped("", bare("first")), wrapped("startup", bare(prime), bare("second"))},
			want:    []string{`"": first`, `"compact|clear": ` + reset, `"startup": ` + prime, `"startup": second`},
		},
		{
			name: "two commands in an order the template does not have", event: "SessionStart",
			entries: []hook{wrapped("", bare("first")), wrapped("startup", bare(prime), bare("second"))},
			want:    []string{`"": first`, `"compact|clear": ` + reset, `"startup": ` + prime, `"startup": second`},
		},
		{
			name: "a command beside gc's second text and once more by itself, bare", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(plainHandoff), bare("first")), bare("first")},
			want:    []string{`"": ` + handoff, `"": first`},
		},
		{
			name: "a command of the city's own around gc's call beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare("own-wrapper "+plainHandoff)), wrapped("", bare(plainHandoff+" && first"))},
			want:    []string{`"": ` + handoff, `"": own-wrapper ` + plainHandoff, `"": ` + plainHandoff + ` && first`},
		},
		{
			name: "gc's line beside one under a matcher that is not for every time", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("manual", bare(plainHandoff))},
			want:    []string{`"": ` + handoff, `"manual": ` + plainHandoff},
		},
		{
			name: "gc's call with other arguments beside gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", bare(`gc handoff --auto "other words"`))},
			want:    []string{`"": ` + handoff, `"": gc handoff --auto "other words"`},
		},
		{
			name: "another kind of hook with the words of gc's line", event: "PreCompact",
			entries: []hook{wrapped("", bare(handoff)), wrapped("", hook{"type": "prompt", "command": plainHandoff})},
			want:    []string{`"": ` + handoff, `"": ` + plainHandoff},
		},
		{
			name: "one of gc's two old lines, bare", event: "UserPromptSubmit",
			entries:     []hook{bare(oldNudge)},
			want:        []string{`"": ` + mail, `"": ` + nudge},
			wantProject: []string{`"": ` + mail, `"": ` + oldNudge},
		},
		{
			name: "gc's two old lines in an entry without a matcher", event: "UserPromptSubmit",
			entries:     []hook{unmatched(bare(oldNudge), bare(oldMail), bare("first"))},
			want:        []string{`"": ` + nudge, `"": ` + mail, `"": first`},
			wantProject: []string{`"": ` + oldNudge, `"": ` + oldMail, `"": first`},
		},
		{
			name: "gc's old start line, bare", event: "SessionStart",
			entries:     []hook{bare(oldPrime)},
			want:        []string{`"startup": ` + prime, `"compact|clear": ` + reset},
			wantProject: []string{`"startup": ` + oldPrime, `"compact|clear": ` + reset},
		},
		{
			name: "gc's old reset line, bare", event: "SessionStart",
			entries:     []hook{bare(oldReset)},
			want:        []string{`"startup": ` + prime, `"": ` + reset},
			wantProject: []string{`"startup": ` + prime, `"": ` + oldReset},
		},
		{
			name: "gc's start line for every start", event: "SessionStart",
			entries: []hook{wrapped("", bare(prime))},
			want:    []string{`"compact|clear": ` + reset, `"": ` + prime},
		},
	} {
		settings, err := json.Marshal(map[string]any{"hooks": map[string]any{tc.event: tc.entries}})
		if err != nil {
			t.Fatalf("marshaling settings: %v", err)
		}
		wantProject := tc.wantProject
		if wantProject == nil {
			wantProject = tc.want
		}
		for _, source := range []struct {
			name    string
			in      []string
			written []string
			want    []string
		}{
			{"hook and runtime file equal", []string{hookPath, runtimePath}, []string{hookPath, runtimePath}, tc.want},
			{"runtime file alone", []string{runtimePath}, []string{runtimePath}, tc.want},
			{"project file", []string{projectPath}, []string{runtimePath}, wantProject},
		} {
			t.Run(tc.name+"/"+source.name, func(t *testing.T) {
				fs := fsys.NewFake()
				for _, path := range source.in {
					fs.Files[path] = settings
				}
				for n := 1; n <= 5; n++ {
					fs.Calls = nil
					if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
						t.Fatalf("install %d: %v", n, err)
					}
					for _, call := range fs.Calls {
						if n > 2 && (call.Method == "WriteFile" || call.Method == "Rename") {
							t.Errorf("install %d: %s %s, want no write", n, call.Method, call.Path)
						}
					}
					if n != 2 && n != 4 {
						continue
					}
					for _, path := range source.written {
						if got := stands(fs.Files[path], tc.event); !slices.Equal(got, source.want) {
							t.Errorf("after %d installs %s has under %s\n got:\n  %s\n want:\n  %s", n, path, tc.event, strings.Join(got, "\n  "), strings.Join(source.want, "\n  "))
						}
					}
				}
				if data, ok := fs.Files[projectPath]; ok && !bytes.Equal(data, settings) {
					t.Errorf("%s was written", projectPath)
				}
			})
		}
	}
}

// TestInstallClaudeTakesOutSecondTextOfEarlierInstall holds that the files an earlier
// install left come to rest with one handoff. That install put the template's line
// beside a bare one of the city's file without the prefix, and both make the same call.
func TestInstallClaudeTakesOutSecondTextOfEarlierInstall(t *testing.T) {
	template, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	bare := []byte(`{"hooks":{"PreCompact":[{"type":"command","command":"gc handoff --auto \"context cycle\""}]}}`)
	left, err := overlay.MergeSettingsJSON(template, bare, overlay.WithWrapBareHooks())
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	if n := bytes.Count(left, []byte("handoff --auto")); n != 2 {
		t.Fatalf("the earlier install left %d handoffs, want 2", n)
	}
	for _, paths := range [][]string{{"/city/.gc/settings.json"}, {"/city/hooks/claude.json", "/city/.gc/settings.json"}} {
		fs := fsys.NewFake()
		for _, path := range paths {
			fs.Files[path] = left
		}
		for n := 1; n <= 5; n++ {
			fs.Calls = nil
			if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
				t.Fatalf("install %d: %v", n, err)
			}
			for _, call := range fs.Calls {
				if n > 2 && (call.Method == "WriteFile" || call.Method == "Rename") {
					t.Errorf("install %d: %s %s, want no write", n, call.Method, call.Path)
				}
			}
			for _, path := range paths {
				if n != 2 && n != 4 {
					continue
				}
				got, want := claudeHookEntries(t, fs.Files[path], "PreCompact"), claudeHookEntries(t, template, "PreCompact")
				if !reflect.DeepEqual(got, want) {
					t.Errorf("after %d installs %s has under PreCompact\n got:  %v\n want: %v", n, path, got, want)
				}
			}
		}
	}
}

// TestStagingKnowsCodexHooksOfInstall holds that a session start puts the pack's hooks in
// the place of the ones an install left, which has written the city into gc's calls, and
// leaves a person's alone. The folder may be from before gc kept a record of them.
func TestStagingKnowsCodexHooksOfInstall(t *testing.T) {
	const (
		city = "/a city/of ours"
		file = "per-provider/codex/.codex/hooks.json"
		own  = `{"type":"command","command":"own"}`
		call = `gc handoff --auto --hook-format codex "context cycle"`
	)
	shipped, err := core.PackFS.ReadFile("overlay/" + file)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	hook := func(command, more string) string {
		return `{"type":"command","command":` + strconv.Quote(command) + more + `}`
	}
	under := func(event, matcher string, hooks ...string) string {
		return `{"hooks":{"` + event + `":[{"matcher":"` + matcher + `","hooks":[` + strings.Join(hooks, ",") + `]}]}}`
	}
	for _, tc := range []struct {
		name, folder, pack, agent string
		// older says that a layer has gc's call in words the install does more to than write
		// the city into them. Only the record can say then that the hook is gc's.
		older bool
		want  map[string][]string // a word of each hook
		// unknown is what stands there without a record, if it differs: a command of the
		// pack's is then of unknown hand and stays where it is.
		unknown map[string][]string
	}{
		{
			name:   "the hooks gc ships",
			folder: `{"hooks":{"PreCompact":[{"matcher":"","hooks":[` + own + `]}],"UserPromptSubmit":[{"matcher":"","hooks":[` + own + `]}]}}`,
			pack:   string(shipped),
			want:   map[string][]string{"PreCompact": {"own", "handoff"}, "UserPromptSubmit": {"own", "nudge drain", "mail check"}},
		},
		{
			name:   "gc's call beside another command of the pack",
			folder: under("PreCompact", "", own), pack: under("PreCompact", "", hook(call, ""), hook("pack-tool", "")),
			want:    map[string][]string{"PreCompact": {"own", "handoff", "pack-tool"}},
			unknown: map[string][]string{"PreCompact": {"own", "pack-tool", "handoff"}},
		},
		{
			name:   "gc's call with a timeout of the pack",
			folder: under("PreCompact", "", own), pack: under("PreCompact", "", hook(call, `,"timeout":30`)),
			want: map[string][]string{"PreCompact": {"own", "handoff"}},
		},
		{
			name:   "a variable of a person's before gc's call",
			folder: under("PreCompact", "", hook(canonicalGCPathPrefixAppend+"FOO=1 "+call, "")), pack: string(shipped),
			want: map[string][]string{"PreCompact": {"FOO=1", "handoff"}},
		},
		{
			name:   "a handoff that a person has marked for another event",
			folder: under("PreCompact", "", hook("GC_HOOK_EVENT_NAME=SessionStart "+call, "")), pack: string(shipped),
			want: map[string][]string{"PreCompact": {"GC_HOOK_EVENT_NAME=SessionStart gc handoff", "handoff"}},
		},
		{
			name:   "a prompt line that a person has marked for another event",
			folder: under("UserPromptSubmit", "", hook("GC_HOOK_EVENT_NAME=SessionStart gc nudge drain --inject --hook-format codex", "")), pack: string(shipped),
			want: map[string][]string{"UserPromptSubmit": {"GC_HOOK_EVENT_NAME=SessionStart gc nudge drain", "nudge drain", "mail check"}},
		},
		{
			name:   "an older prompt line of the agent's, with a timeout and beside another command",
			folder: under("UserPromptSubmit", "", own), pack: string(shipped),
			agent: under("UserPromptSubmit", "", hook("gc nudge drain --inject", `,"timeout":30`), hook("tool", "")), older: true,
			want: map[string][]string{"PreCompact": {"handoff"}, "UserPromptSubmit": {"own", "nudge drain", "tool"}},
		},
		{
			name:   "an older handoff of the agent's under another matcher",
			folder: under("PreCompact", "manual", own), pack: string(shipped),
			agent: under("PreCompact", "manual", hook(`gc handoff 'context cycle'`, ""), hook("tool", "")), older: true,
			want: map[string][]string{"PreCompact": {"own", "handoff --auto", "handoff", "tool"}},
		},
		{
			name:   "a variable of the agent's before gc's call",
			folder: under("PreCompact", "", own), pack: string(shipped),
			agent: under("PreCompact", "", hook(canonicalGCPathPrefixAppend+"FOO=1 "+call, "")), older: true,
			want: map[string][]string{"PreCompact": {"own", "FOO=1"}},
		},
	} {
		for _, record := range []bool{true, false} {
			if tc.older && !record {
				continue
			}
			t.Run(fmt.Sprintf("%s/record kept %t", tc.name, record), func(t *testing.T) {
				pack, agent, work := t.TempDir(), t.TempDir(), t.TempDir()
				path := filepath.Join(work, ".codex", "hooks.json")
				files := map[string]string{filepath.Join(pack, file): tc.pack, path: tc.folder}
				if tc.agent != "" {
					files[filepath.Join(agent, file)] = tc.agent
				}
				for name, data := range files {
					if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
						t.Fatalf("MkdirAll: %v", err)
					}
					if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
				}
				for n := 1; n <= 4; n++ {
					if n == 2 && !record && tc.unknown != nil {
						tc.want = tc.unknown
					}
					if err := runtime.StageSessionWorkDir(runtime.Config{
						WorkDir: work, ProviderName: "codex", PackOverlayDirs: []string{pack}, OverlayDir: agent,
						Env: map[string]string{"GC_CITY_PATH": city},
					}); err != nil {
						t.Fatalf("StageSessionWorkDir: %v", err)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("ReadFile: %v", err)
					}
					for event, want := range tc.want {
						var got []string
						for _, entry := range claudeHookEntries(t, data, event) {
							for _, hook := range entry.Hooks {
								got = append(got, hook.Command)
							}
						}
						if !slices.EqualFunc(got, want, strings.Contains) {
							t.Errorf("staging %d: under %s are\n%s\nwant one with each of %q", n, event, strings.Join(got, "\n"), want)
						}
					}
					if err := Install(fsys.OSFS{}, city, work, []string{"codex"}); err != nil {
						t.Fatalf("Install: %v", err)
					}
					if !record {
						if err := os.RemoveAll(filepath.Join(work, ".codex", ".gc-staged")); err != nil {
							t.Fatalf("RemoveAll: %v", err)
						}
					}
				}
			})
		}
	}
}

// TestStagingFollowsCodexHooksThroughInstall holds that a layer's Codex hook takes the
// place of gc's own that an install has bound to the city, moved under another matcher or
// written itself, and that a person's stays.
func TestStagingFollowsCodexHooksThroughInstall(t *testing.T) {
	const (
		city = "/a city/of ours"
		file = "per-provider/codex/.codex/hooks.json"
		own  = `{"matcher":"startup","hooks":[{"type":"command","command":"own"}]}`
		next = `{"matcher":"startup","hooks":[{"type":"command","command":"c"}]}`
	)
	shipped, err := core.PackFS.ReadFile("overlay/" + file)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	starts := func(entries ...string) string {
		return `{"hooks":{"SessionStart":[` + strings.Join(entries, ",") + `]}}`
	}
	for _, tc := range []struct {
		name   string
		folder string // the hook file before gc came, if there is one
		steps  string // what comes before the layer has another start line: s(taging) or i(nstall)
		want   []string
	}{
		{"staged, then installed", "", "si", []string{"startup c"}},
		{"installed, then staged", "", "is", []string{"startup c"}},
		{"installed alone", "", "i", []string{"startup c"}},
		{"several starts and installs", "", "sisisi", []string{"startup c"}},
		{"beside a person's hook", starts(own), "sisi", []string{"startup own", "startup c"}},
		{"beside a person's hook for every start", starts(strings.Replace(own, "startup", "", 1)), "sisi", []string{" own", "startup c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pack, work := t.TempDir(), t.TempDir()
			path := filepath.Join(work, ".codex", "hooks.json")
			write := func(name, data string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			stage := func() {
				t.Helper()
				if err := runtime.StageSessionWorkDir(runtime.Config{
					WorkDir: work, ProviderName: "codex", PackOverlayDirs: []string{pack}, Env: map[string]string{"GC_CITY_PATH": city},
				}); err != nil {
					t.Fatalf("StageSessionWorkDir: %v", err)
				}
			}
			if tc.folder != "" {
				write(path, tc.folder)
			}
			write(filepath.Join(pack, file), string(shipped))
			for _, step := range tc.steps {
				if step == 's' {
					stage()
				} else if err := Install(fsys.OSFS{}, city, work, []string{"codex"}); err != nil {
					t.Fatalf("Install: %v", err)
				}
			}
			want := tc.want
			if strings.HasSuffix(tc.steps, "s") {
				// The staging after the install has put the pack's line for every start beside it.
				want = append([]string{" prime"}, want...)
			}
			for n := 1; n <= 3; n++ {
				write(filepath.Join(pack, file), starts(next))
				stage()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				var got []string
				for _, entry := range claudeHookEntries(t, data, "SessionStart") {
					for _, hook := range entry.Hooks {
						word := hook.Command
						if strings.Contains(word, "prime --hook") {
							word = "prime"
						}
						got = append(got, entry.Matcher+" "+word)
					}
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("after staging %d of the new start line under SessionStart stand %q, want %q", n, got, want)
				}
			}
		})
	}
}

// TestStagingAndInstallKeepOneLineOfAPersons holds for the hook files whose lines stand
// bare that gc's line with a person's time limit gets its guard and stays the only one,
// whichever of a session start and an install comes first.
func TestStagingAndInstallKeepOneLineOfAPersons(t *testing.T) {
	const guard = `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
	for _, provider := range []struct{ name, file, event, field, limit string }{
		{"copilot", ".github/hooks/gascity.json", "preCompact", "bash", "timeoutSec"},
		{"cursor", ".cursor/hooks.json", "preCompact", "command", "timeout"},
	} {
		shipped, err := core.PackFS.ReadFile("overlay/per-provider/" + provider.name + "/" + provider.file)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		line := func(data []byte) map[string]any {
			t.Helper()
			var doc struct{ Hooks map[string][]map[string]any }
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatalf("parsing hooks: %v", err)
			}
			if lines := doc.Hooks[provider.event]; len(lines) != 1 {
				t.Fatalf("%d lines under %s, want one:\n%s", len(lines), provider.event, data)
			}
			return doc.Hooks[provider.event][0]
		}
		today := line(shipped)[provider.field].(string)
		for _, steps := range []string{"sisi", "isis"} {
			for _, text := range []string{today, strings.Replace(today, guard, "", 1)} {
				t.Run(fmt.Sprintf("%s/%s/guarded %t", provider.name, steps, text == today), func(t *testing.T) {
					pack, work := t.TempDir(), t.TempDir()
					person := map[string]any{provider.field: text, provider.limit: 99}
					folder, err := json.Marshal(map[string]any{"hooks": map[string]any{provider.event: []any{person}}})
					if err != nil {
						t.Fatalf("marshaling hooks: %v", err)
					}
					path := filepath.Join(work, provider.file)
					for name, data := range map[string][]byte{path: folder, filepath.Join(pack, "per-provider", provider.name, provider.file): shipped} {
						if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
							t.Fatalf("MkdirAll: %v", err)
						}
						if err := os.WriteFile(name, data, 0o644); err != nil {
							t.Fatalf("WriteFile: %v", err)
						}
					}
					for n, step := range steps {
						if step == 's' {
							err = runtime.StageSessionWorkDir(runtime.Config{WorkDir: work, ProviderName: provider.name, PackOverlayDirs: []string{pack}})
						} else {
							err = Install(fsys.OSFS{}, t.TempDir(), work, []string{provider.name})
						}
						if err != nil {
							t.Fatalf("step %d of %s: %v", n+1, steps, err)
						}
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatalf("ReadFile: %v", err)
						}
						if got := line(data); got[provider.field] != today || got[provider.limit] != 99.0 {
							t.Errorf("after step %d of %s the line is %v, want today's with the person's limit", n+1, steps, got)
						}
					}
				})
			}
		}
	}
}

// TestInstallClaudeRewritesStillOlderLineOfCityDotClaudeSettings holds that the
// older rewrites still run on what .claude/settings.json holds: a restarting
// handoff becomes the one that does not restart, in the form of the template before
// today's. Only the last step, to the template's line, is left out there.
func TestInstallClaudeRewritesStillOlderLineOfCityDotClaudeSettings(t *testing.T) {
	want := claudeHookCommand(t, []byte(claudeSettingsHomeFoldersFirst), "PreCompact")
	stillOlder := strings.Replace(want, " --auto", "", 1)
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{"hooks": {"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": ` +
		strconv.Quote(stillOlder) + `}]}]}}`)
	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := claudeHookCommand(t, fs.Files["/city/.gc/settings.json"], "PreCompact"); got != want {
		t.Errorf("PreCompact in .gc/settings.json\n got:  %s\n want: %s", got, want)
	}
}

// TestInstallClaudeLeavesOldLineChangedByOneCharacter holds the match on the
// whole line: an old line with one character changed or added, at whatever place,
// is somebody's own and stays byte for byte. The x is no blank on purpose: the
// older rewrite of the UserPromptSubmit lines (upgradeManagedPromptHookCommand)
// compares words and drops a blank that is one too many.
func TestInstallClaudeLeavesOldLineChangedByOneCharacter(t *testing.T) {
	lines := oldClaudeTemplateLines(t)
	for _, line := range lines {
		for at := 0; at <= len(line.Command); at++ {
			changed := []string{line.Command[:at] + "x" + line.Command[at:]}
			if at < len(line.Command) && line.Command[at] != 'x' {
				changed = append(changed, line.Command[:at]+"x"+line.Command[at+1:])
			}
			for _, own := range changed {
				settings, err := json.Marshal(map[string]any{"hooks": map[string]any{
					line.Event: []any{map[string]any{"matcher": "own", "hooks": []any{map[string]any{"type": "command", "command": own}}}},
				}})
				if err != nil {
					t.Fatalf("marshaling settings: %v", err)
				}
				if data, upgraded, err := upgradeClaudeFile(settings); err != nil || upgraded || string(data) != string(settings) {
					t.Errorf("%s: upgradeClaudeFile = %s, %t, %v, want the same bytes and no change", line.Event, data, upgraded, err)
				}
				fs := fsys.NewFake()
				fs.Files["/city/.gc/settings.json"] = settings
				if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
					t.Fatalf("Install: %v", err)
				}
				if !slices.Contains(claudeCommands(t, string(fs.Files["/city/.gc/settings.json"])), line.Event+": "+own) {
					t.Errorf("%s: the city's own line is gone after an install: %s", line.Event, own)
				}
			}
		}
	}
}

// TestUpgradeClaudeFileLeavesSettingsWithoutOldLineAlone holds that the upgrade
// hands back a file with nothing to upgrade as it is, down to its layout.
func TestUpgradeClaudeFileLeavesSettingsWithoutOldLineAlone(t *testing.T) {
	for name, settings := range map[string]string{
		"no hooks":              "{\"model\":   \"own-model\"}\n\n",
		"empty hooks":           `{"model": "own-model", "hooks": {}}`,
		"only hooks of its own": `{"hooks": {"Stop": [{"hooks": [{"command": "own stop hook", "type": "command"}]}]}}`,
		"old line under an event it was not written for": `{"hooks": {"SessionEnd": [{"matcher": "", "hooks": [{"type": "command", "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc handoff --auto \"context cycle\""}]}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			data, upgraded, err := upgradeClaudeFile([]byte(settings))
			if err != nil {
				t.Fatalf("upgradeClaudeFile: %v", err)
			}
			if upgraded || string(data) != settings {
				t.Errorf("upgradeClaudeFile = %q, %t, want the same bytes and no change", data, upgraded)
			}
		})
	}
}

// assertSameSettings fails on every line of a settings file that is not the
// wanted one, byte for byte.
func assertSameSettings(t *testing.T, where, got, want string) {
	t.Helper()
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	if len(gotLines) != len(wantLines) {
		t.Errorf("%s has %d lines, want %d\n got:\n%s\n want:\n%s", where, len(gotLines), len(wantLines), got, want)
		return
	}
	for i := range wantLines {
		if gotLines[i] != wantLines[i] {
			t.Errorf("%s:%d\n got:  %s\n want: %s", where, i+1, strings.TrimSpace(gotLines[i]), strings.TrimSpace(wantLines[i]))
		}
	}
}

// oldClaudeTemplateLines returns the five lines of the template before today's.
func oldClaudeTemplateLines(t *testing.T) []claudeHookLine {
	t.Helper()
	lines := claudeHookLines(t, []byte(claudeSettingsHomeFoldersFirst))
	if len(lines) != 5 {
		t.Fatalf("the old template has %d hook lines, want 5", len(lines))
	}
	return lines
}

// claudeCommands returns the settings' hook commands as "event: command".
func claudeCommands(t *testing.T, settings string) []string {
	t.Helper()
	var commands []string
	for _, line := range claudeHookLines(t, []byte(settings)) {
		commands = append(commands, line.Event+": "+line.Command)
	}
	return commands
}

// assertNoManagedClaudeLineTwice fails when one event runs the same managed gc
// call twice, whichever way each copy finds gc, and when it can read no managed
// call at all.
func assertNoManagedClaudeLineTwice(t *testing.T, settings []byte) {
	t.Helper()
	seen := map[string]string{}
	for _, line := range claudeHookLines(t, settings) {
		_, _, _, args, ok := parseManagedGCCommand(line.Command)
		if !ok {
			continue
		}
		call := line.Event + ": gc " + shellquote.Join(args)
		if first, twice := seen[call]; twice {
			t.Errorf("%s runs at %s and at %s", call, first, line.Where)
		}
		seen[call] = line.Where
	}
	if len(seen) == 0 {
		t.Error("read no managed gc line in the settings; this check has lost its subject")
	}
}

func TestInstallClaudeUpgradesStaleGeneratedFile(t *testing.T) {
	fs := fsys.NewFake()
	// Build a realistic stale fixture: the embedded file stores the command
	// as JSON, so the literal bytes contain escaped quotes. Matching that
	// shape is what claudeFileNeedsUpgrade expects.
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `gc handoff --auto \"context cycle\"`, `gc prime --hook`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check stale pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	if claudeHookCommand(t, hookData, "PreCompact") != claudeTemplateCommand(t, "PreCompact") {
		t.Fatalf("upgraded claude hook missing gc handoff:\n%s", string(hookData))
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded hook settings:\n%s", string(runtimeData))
	}
}

// A city whose generated settings predate promptSuggestionEnabled gets the
// key at its next install, and a city that turned suggestions on keeps them:
// gc's default only fills a key the city has not set.
func TestInstallClaudeTurnsPromptSuggestionsOffUnlessCitySetsThem(t *testing.T) {
	current, err := readEmbedded("config/claude.json")
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	previous := strings.Replace(string(current), "  \"promptSuggestionEnabled\": false,\n", "", 1)
	if previous == string(current) {
		t.Fatal("previous fixture did not diverge from current embedded config — check the key's line")
	}
	for _, tc := range []struct {
		name, settings string
		want           bool
	}{
		{"generated before the key", previous, false},
		{"city turned suggestions on", strings.Replace(previous, "\"awaySummaryEnabled\": false,", "\"awaySummaryEnabled\": false,\n  \"promptSuggestionEnabled\": true,", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			fs.Files["/city/.gc/settings.json"] = []byte(tc.settings)
			if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
				t.Fatalf("Install: %v", err)
			}
			var got struct {
				PromptSuggestionEnabled *bool `json:"promptSuggestionEnabled"`
			}
			if err := json.Unmarshal(fs.Files["/city/.gc/settings.json"], &got); err != nil {
				t.Fatalf("parsing installed settings: %v", err)
			}
			if got.PromptSuggestionEnabled == nil || *got.PromptSuggestionEnabled != tc.want {
				t.Fatalf("promptSuggestionEnabled = %v, want %v:\n%s", got.PromptSuggestionEnabled, tc.want, fs.Files["/city/.gc/settings.json"])
			}
		})
	}
}

func TestInstallClaudeUpgradesRestartingPreCompactHandoff(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `gc handoff --auto \"context cycle\"`, `gc handoff \"context cycle\"`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check stale pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	if claudeHookCommand(t, hookData, "PreCompact") != claudeTemplateCommand(t, "PreCompact") {
		t.Fatalf("upgraded claude hook missing gc handoff --auto:\n%s", string(hookData))
	}
}

func TestInstallClaudeUpgradesGeneratedFileMissingManagedSessionMarkers(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex`, `gc prime --hook`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check SessionStart marker pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	sessionStartCommand := claudeHookCommand(t, hookData, "SessionStart")
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Fatalf("upgraded SessionStart missing event marker: %s", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("upgraded SessionStart missing managed marker: %s", sessionStartCommand)
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded hook settings:\n%s", string(runtimeData))
	}
}

func TestInstallClaudeUpgradesPreviousCanonicalSessionStart(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, sessionStartCurrentFormBody("", "gc"), sessionStartPreviousManagedFormBody, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check previous SessionStart pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	sessionStartCommand := claudeHookCommand(t, hookData, "SessionStart")
	if want := claudeTemplateCommand(t, "SessionStart"); sessionStartCommand != want {
		t.Fatalf("upgraded SessionStart command = %q, want %q", sessionStartCommand, want)
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded hook settings:\n%s", string(runtimeData))
	}
}

func TestInstallClaudeUpgradesGeneratedFileSessionStartMatcher(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `"matcher": "startup"`, `"matcher": ""`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check SessionStart matcher pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	if entries := claudeHookEntries(t, hookData, "SessionStart"); len(entries) == 0 || entries[0].Matcher != "startup" {
		t.Fatalf("upgraded hook SessionStart matcher = %q, want startup", func() string {
			if len(entries) == 0 {
				return ""
			}
			return entries[0].Matcher
		}())
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded hook settings:\n%s", string(runtimeData))
	}
}

func TestInstallCodexUpgradesGeneratedFileMissingHookFormat(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc prime --hook"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, "--hook-format codex") {
		t.Errorf("upgraded codex hooks missing Codex hook output format:\n%s", got)
	}
	if !strings.Contains(got, "GC_MANAGED_SESSION_HOOK=1") {
		t.Errorf("upgraded codex hooks missing managed SessionStart marker:\n%s", got)
	}
	if !strings.Contains(got, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Errorf("upgraded codex hooks missing SessionStart event marker:\n%s", got)
	}
	if !strings.Contains(got, `"PreCompact"`) {
		t.Errorf("upgraded codex hooks missing PreCompact:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/city' handoff --auto --hook-format codex \"context cycle\"`) {
		t.Errorf("upgraded codex PreCompact missing auto handoff command:\n%s", got)
	}
}

func TestInstallCodexUpgradesSessionStartMissingManagedMarker(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	sessionStartCommand := codexHookCommand(t, fs.Files["/work/.codex/hooks.json"], "SessionStart")
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("upgraded codex SessionStart missing managed marker: %s", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Fatalf("upgraded codex SessionStart missing event marker: %s", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "gc --city '/city' prime --hook --hook-format codex") {
		t.Fatalf("upgraded codex SessionStart missing hook format: %s", sessionStartCommand)
	}
}

func TestInstallCodexDedupesManagedSessionStartDrift(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "matcher": "startup",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
      }]
    }, {
      "matcher": "startup",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
      }]
    }, {
      "matcher": "",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc hook run --timeout 15s --timeout-exit-code 0 -- prime --hook --hook-format codex"
      }]
    }],
    "UserPromptSubmit": [{
      "matcher": "",
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex"
      }, {
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format codex"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	entries := claudeHookEntries(t, fs.Files["/work/.codex/hooks.json"], "SessionStart")
	if len(entries) != 1 {
		t.Fatalf("SessionStart entries = %d, want 1:\n%s", len(entries), string(fs.Files["/work/.codex/hooks.json"]))
	}
	if entries[0].Matcher != "startup" {
		t.Fatalf("SessionStart matcher = %q, want startup", entries[0].Matcher)
	}
	sessionStartCommand := codexHookCommand(t, fs.Files["/work/.codex/hooks.json"], "SessionStart")
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("SessionStart missing managed marker: %s", sessionStartCommand)
	}
	if strings.Contains(string(fs.Files["/work/.codex/hooks.json"]), "gc hook run --timeout 15s --timeout-exit-code 0 -- prime --hook") {
		t.Fatalf("legacy hook-run prime SessionStart survived:\n%s", string(fs.Files["/work/.codex/hooks.json"]))
	}
}

func TestInstallCodexUpgradesManagedFileMissingPreCompact(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc prime --hook --hook-format codex"
      }]
    }],
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc mail check --inject --hook-format codex"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, `"PreCompact"`) {
		t.Errorf("upgraded codex hooks missing PreCompact:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/city' handoff --auto --hook-format codex \"context cycle\"`) {
		t.Errorf("upgraded codex PreCompact missing auto handoff command:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/city' hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format codex`) {
		t.Errorf("upgraded codex UserPromptSubmit missing bounded mail check command:\n%s", got)
	}
}

func TestInstallCodexWritesCanonicalHookBytes(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := fs.Files["/work/.codex/hooks.json"]
	normalized, changed, err := normalizeCodexHookCommands(got, "/city")
	if err != nil {
		t.Fatalf("normalizeCodexHookCommands: %v", err)
	}
	if changed || !bytes.Equal(normalized, got) {
		t.Fatalf("codex hook install should write canonical bytes")
	}
}

func TestInstallCodexBindsExplicitCity(t *testing.T) {
	fs := fsys.NewFake()
	cityDir := "/city with spaces"
	if err := Install(fs, cityDir, "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	wantCity := `--city ` + shellquote.Quote(cityDir)
	if !strings.Contains(got, wantCity) {
		t.Fatalf("codex hooks missing explicit city binding %q:\n%s", wantCity, got)
	}
}

func TestInstallCodexIsByteStableAcrossRepeatedInstalls(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("first Install: %v", err)
	}
	before := append([]byte(nil), fs.Files["/work/.codex/hooks.json"]...)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	after := fs.Files["/work/.codex/hooks.json"]
	if !bytes.Equal(before, after) {
		t.Fatalf("second Install rewrote codex hooks:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCodexHooksMissingManagedPreCompact(t *testing.T) {
	staleManaged := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"gc prime --hook --hook-format codex"}]}]}}`)
	if !CodexHooksMissingManagedPreCompact(staleManaged) {
		t.Fatal("managed Codex hooks without PreCompact were not reported stale")
	}

	currentManaged := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"gc prime --hook --hook-format codex"}]}],"PreCompact":[{"hooks":[{"type":"command","command":"gc handoff --auto --hook-format codex"}]}]}}`)
	if CodexHooksMissingManagedPreCompact(currentManaged) {
		t.Fatal("managed Codex hooks with PreCompact were reported stale")
	}

	customOnly := []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"printf custom"}]}]}}`)
	if CodexHooksMissingManagedPreCompact(customOnly) {
		t.Fatal("custom-only Codex hooks were reported stale")
	}

	if CodexHooksMissingManagedPreCompact([]byte(`{not-json`)) {
		t.Fatal("malformed Codex hooks were reported stale")
	}
}

func TestCodexHooksNeedManagedUpgrade(t *testing.T) {
	wrongCity := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc --city /old/city prime --hook --hook-format codex"}]}],"PreCompact":[{"hooks":[{"type":"command","command":"export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc --city /old/city handoff --auto --hook-format codex \"context cycle\""}]}]}}`)
	if !CodexHooksNeedManagedUpgrade(wrongCity, "/new city") {
		t.Fatal("managed Codex hooks with stale city binding were not reported stale")
	}

	currentCity := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc --city '/old/city' prime --hook --hook-format codex"}]}],"PreCompact":[{"hooks":[{"type":"command","command":"export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc --city '/old/city' handoff --auto --hook-format codex \"context cycle\""}]}]}}`)
	if CodexHooksNeedManagedUpgrade(currentCity, "/old/city") {
		t.Fatal("managed Codex hooks already bound to requested city were reported stale")
	}

	custom := []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"FOO=1 gc mail check --inject --hook-format codex"}]}]}}`)
	if CodexHooksNeedManagedUpgrade(custom, "/city") {
		t.Fatal("env-prefixed custom Codex hooks were reported stale")
	}
}

func TestInstallCodexPreservesCustomOnlyHooksByteForByte(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"printf custom-codex-hook","type":"command"}]}]}}`)
	fs.Files["/work/.codex/hooks.json"] = append([]byte(nil), custom...)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got := fs.Files["/work/.codex/hooks.json"]
	if !bytes.Equal(custom, got) {
		t.Fatalf("custom-only codex hooks were rewritten:\nbefore:\n%s\nafter:\n%s", custom, got)
	}
}

func TestInstallCodexUpgradePreservesCustomHooks(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc prime --hook"
      }]
    }],
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "printf custom-codex-hook"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, "--hook-format codex") {
		t.Errorf("upgraded codex hooks missing Codex hook output format:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/city' prime --hook --hook-format codex`) {
		t.Errorf("upgraded codex hooks missing explicit city binding:\n%s", got)
	}
	if !strings.Contains(got, "printf custom-codex-hook") {
		t.Errorf("custom codex hook was not preserved:\n%s", got)
	}
	if !strings.Contains(got, `"PreCompact"`) {
		t.Errorf("managed codex upgrade should add PreCompact while preserving custom hooks:\n%s", got)
	}
}

func TestInstallCodexRebindsManagedHooksAndAddsPreCompact(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc --city /old/city prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	if err := Install(fs, "/new city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, `gc --city '/new city' prime --hook --hook-format codex`) {
		t.Fatalf("SessionStart not rebound to current city:\n%s", got)
	}
	if !strings.Contains(got, `"PreCompact"`) {
		t.Fatalf("managed codex upgrade missing PreCompact:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/new city' handoff --auto --hook-format codex \"context cycle\"`) {
		t.Fatalf("PreCompact not added for current city:\n%s", got)
	}
	if strings.Contains(got, "/old/city") {
		t.Fatalf("stale city binding survived:\n%s", got)
	}
}

func TestInstallCodexRebindsManagedHooksToCurrentCity(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc --city /old/city prime --hook --hook-format codex"
      }]
    }],
    "PreCompact": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && gc --city /old/city handoff --auto --hook-format codex \"context cycle\""
      }]
    }]
  }
}`)

	if err := Install(fs, "/new city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, `gc --city '/new city' prime --hook --hook-format codex`) {
		t.Fatalf("SessionStart not rebound to current city:\n%s", got)
	}
	if !strings.Contains(got, `gc --city '/new city' handoff --auto --hook-format codex \"context cycle\"`) {
		t.Fatalf("PreCompact not rebound to current city:\n%s", got)
	}
	if strings.Contains(got, "/old/city") {
		t.Fatalf("stale city binding survived:\n%s", got)
	}
}

func TestInstallCodexPreservesFullyCustomHooks(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`{
  "hooks": {
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "printf custom-codex-hook"
      }]
    }]
  }
}`)
	fs.Files["/work/.codex/hooks.json"] = custom

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if got := string(fs.Files["/work/.codex/hooks.json"]); got != string(custom) {
		t.Fatalf("fully custom codex hooks were overwritten:\n%s", got)
	}
}

func TestInstallCodexPreservesEnvPrefixedManagedLookingCustomHooks(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`{
  "hooks": {
    "UserPromptSubmit": [{
      "hooks": [{
        "type": "command",
        "command": "FOO=1 gc mail check --inject --hook-format codex"
      }]
    }]
  }
}`)
	fs.Files["/work/.codex/hooks.json"] = custom

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if got := string(fs.Files["/work/.codex/hooks.json"]); got != string(custom) {
		t.Fatalf("env-prefixed custom codex hooks were rewritten:\n%s", got)
	}
}

func TestInstallCodexPreservesExtraEnvOnManagedHooks(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.codex/hooks.json"] = []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\" && FOO=1 GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
      }]
    }]
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	got := string(fs.Files["/work/.codex/hooks.json"])
	if !strings.Contains(got, `FOO=1 GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc --city '/city' prime --hook --hook-format codex`) {
		t.Fatalf("managed codex hook lost extra env prefix:\n%s", got)
	}
	if !strings.Contains(got, `"PreCompact"`) {
		t.Fatalf("managed codex hook with extra env missing PreCompact:\n%s", got)
	}
}

func TestUpgradeCodexHooksSkipsWhenDesiredPreCompactUnavailable(t *testing.T) {
	existing := []byte(`{
  "hooks": {
    "SessionStart": [{
      "hooks": [{
        "type": "command",
        "command": "GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex"
      }]
    }]
  }
}`)
	for name, desired := range map[string][]byte{
		"malformed": []byte(`{not-json`),
		"missing":   []byte(`{"hooks":{}}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, changed, err := upgradeCodexHooks(existing, desired, ""); err != nil || changed {
				t.Fatalf("changed = %v, err = %v, want unchanged without error", changed, err)
			}
		})
	}
}

func TestUpgradeCodexHooksPreservesLegacyShapeWhenAddingPreCompact(t *testing.T) {
	desired, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatalf("read embedded codex overlay: %v", err)
	}
	for _, tc := range []struct {
		name            string
		sessionStart    string
		wantPrefix      string
		wantGCToken     string
		forbidSubstring string
	}{
		{
			name:            "legacy prepend and bare gc",
			sessionStart:    canonicalGCPathPrefix + `gc prime --hook --hook-format codex`,
			wantPrefix:      canonicalGCPathPrefix,
			wantGCToken:     "gc",
			forbidSubstring: "${GC_BIN",
		},
		{
			name:            "current append and GC_BIN",
			sessionStart:    canonicalGCPathPrefixAppend + managedGCBinInvocation + ` prime --hook --hook-format codex`,
			wantPrefix:      canonicalGCPathPrefixAppend + overlay.GCBinGuard,
			wantGCToken:     managedGCBinInvocation,
			forbidSubstring: canonicalGCPathPrefix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing, err := json.Marshal(map[string]any{
				"hooks": map[string]any{
					"SessionStart": []any{map[string]any{
						"hooks": []any{map[string]any{"type": "command", "command": tc.sessionStart}},
					}},
				},
			})
			if err != nil {
				t.Fatalf("marshal fixture: %v", err)
			}
			got, changed, err := upgradeCodexHooks(existing, desired, "/city")
			if err != nil {
				t.Fatalf("upgradeCodexHooks: %v", err)
			}
			if !changed {
				t.Fatal("upgradeCodexHooks changed = false, want true")
			}
			if want := tc.wantPrefix + preCompactCurrentFormBody("/city", tc.wantGCToken); codexHookCommand(t, got, "PreCompact") != want {
				t.Fatalf("PreCompact command = %q, want %q", codexHookCommand(t, got, "PreCompact"), want)
			}
			if want := tc.wantPrefix + sessionStartCurrentFormBody("/city", tc.wantGCToken); codexHookCommand(t, got, "SessionStart") != want {
				t.Fatalf("SessionStart command = %q, want %q", codexHookCommand(t, got, "SessionStart"), want)
			}
			if strings.Contains(string(got), tc.forbidSubstring) {
				t.Fatalf("upgraded hooks switched shape, found %q:\n%s", tc.forbidSubstring, got)
			}
		})
	}
}

func TestAddCodexPreCompactHookRejectsInvalidRoots(t *testing.T) {
	desired := []byte(`{"hooks":{"PreCompact":[{"hooks":[{"type":"command","command":"gc handoff --auto"}]}]}}`)
	for name, root := range map[string]any{
		"non-map-root": []any{},
		"custom-only": map[string]any{
			"hooks": map[string]any{
				"UserPromptSubmit": []any{map[string]any{
					"hooks": []any{map[string]any{"command": "printf custom"}},
				}},
			},
		},
		"missing-hooks-map": map[string]any{
			"other": []any{map[string]any{"command": "gc prime --hook"}},
		},
		"already-has-precompact": map[string]any{
			"hooks": map[string]any{
				"SessionStart": []any{map[string]any{
					"hooks": []any{map[string]any{"command": "gc prime --hook"}},
				}},
				"PreCompact": []any{},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if addCodexPreCompactHook(root, desired, "") {
				t.Fatalf("addCodexPreCompactHook(%s) = true, want false", name)
			}
		})
	}
}

func TestDesiredCodexPreCompactHookFallsBackToEmbeddedOverlay(t *testing.T) {
	if got := desiredCodexPreCompactHook(nil); got == nil {
		t.Fatal("desiredCodexPreCompactHook(nil) = nil, want embedded PreCompact hook")
	}
}

func TestInstallCodexPreservesUnreadableExistingHooks(t *testing.T) {
	workDir := t.TempDir()
	hookDir := filepath.Join(workDir, ".codex")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks dir: %v", err)
	}
	hookPath := filepath.Join(hookDir, "hooks.json")
	custom := []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"printf custom"}]}]}}`)
	if err := os.WriteFile(hookPath, custom, 0o644); err != nil {
		t.Fatalf("write hooks: %v", err)
	}
	if err := os.Chmod(hookPath, 0); err != nil {
		t.Fatalf("chmod hooks unreadable: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(hookPath, 0o644)
	})

	if err := Install(fsys.OSFS{}, "/city", workDir, []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if err := os.Chmod(hookPath, 0o644); err != nil {
		t.Fatalf("restore hooks mode: %v", err)
	}
	got, err := os.ReadFile(hookPath)
	if err != nil {
		t.Fatalf("read hooks: %v", err)
	}
	if string(got) != string(custom) {
		t.Fatalf("unreadable codex hooks were overwritten:\n%s", string(got))
	}
}

func TestInstallClaudeUpgradesGeneratedFileWithCombinedKnownDrift(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex`, `gc prime --hook`, 1)
	stale = strings.Replace(stale, `"matcher": "startup"`, `"matcher": ""`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check combined SessionStart drift pattern")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	sessionStartCommand := claudeHookCommand(t, hookData, "SessionStart")
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Fatalf("upgraded combined-drift SessionStart missing event marker: %s", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("upgraded combined-drift SessionStart missing managed marker: %s", sessionStartCommand)
	}
	if entries := claudeHookEntries(t, hookData, "SessionStart"); len(entries) == 0 || entries[0].Matcher != "startup" {
		t.Fatalf("upgraded combined-drift hook SessionStart matcher = %q, want startup", func() string {
			if len(entries) == 0 {
				return ""
			}
			return entries[0].Matcher
		}())
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded combined-drift hook settings:\n%s", string(runtimeData))
	}
}

func TestInstallClaudeUpgradesGeneratedFileWithAllKnownDrift(t *testing.T) {
	fs := fsys.NewFake()
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `gc handoff --auto \"context cycle\"`, `gc prime --hook`, 1)
	stale = strings.Replace(stale, `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex`, `gc prime --hook --hook-format codex`, 1)
	stale = strings.Replace(stale, `"matcher": "startup"`, `"matcher": ""`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("stale fixture did not diverge from the older settings file — check all known Claude drift patterns")
	}
	fs.Files["/city/hooks/claude.json"] = []byte(stale)
	fs.Files["/city/.gc/settings.json"] = []byte(stale)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	runtimeData := fs.Files["/city/.gc/settings.json"]
	sessionStartCommand := claudeHookCommand(t, hookData, "SessionStart")
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Fatalf("upgraded all-drift SessionStart missing event marker: %s", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("upgraded all-drift SessionStart missing managed marker: %s", sessionStartCommand)
	}
	if entries := claudeHookEntries(t, hookData, "SessionStart"); len(entries) == 0 || entries[0].Matcher != "startup" {
		t.Fatalf("upgraded all-drift hook SessionStart matcher = %q, want startup", func() string {
			if len(entries) == 0 {
				return ""
			}
			return entries[0].Matcher
		}())
	}
	if claudeHookCommand(t, hookData, "PreCompact") != claudeTemplateCommand(t, "PreCompact") {
		t.Fatalf("upgraded all-drift PreCompact hook missing gc handoff:\n%s", string(hookData))
	}
	if string(runtimeData) != string(hookData) {
		t.Fatalf("runtime Claude settings should mirror upgraded all-drift hook settings:\n%s", string(runtimeData))
	}
}

// TestInstallClaudeUpgradesPreCompactPreservingCustomHookEvent verifies that
// a settings.json containing a stale managed PreCompact command (no --auto)
// AND a custom user-added hook event (e.g. Stop) gets the managed command
// upgraded while the custom hook event is preserved verbatim.
//
// Regression for the byte-enumerated claudeFileNeedsUpgrade brittleness
// observed in pipex-city: the prior implementation matched files byte-exact
// against 16 transforms of the embedded template; any custom addition
// defeated every variant match, so the file fell through to "user override"
// and never received upstream fixes (notably commit 7b3b913a's --auto patch).
// The JSON-aware upgradeClaudeFile rewrite handles this case correctly.
func TestInstallClaudeUpgradesPreCompactPreservingCustomHookEvent(t *testing.T) {
	fs := fsys.NewFake()
	// Start from the older settings file, downgrade PreCompact to the
	// bare-handoff legacy form, and inject a custom Stop hook event that
	// is not part of the managed set.
	stale := strings.Replace(claudeSettingsHomeFoldersFirst, `gc handoff --auto \"context cycle\"`, `gc handoff \"context cycle\"`, 1)
	if stale == claudeSettingsHomeFoldersFirst {
		t.Fatal("PreCompact downgrade did not modify the fixture — check the legacy form pattern")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stale), &doc); err != nil {
		t.Fatalf("parsing stale fixture: %v", err)
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("stale fixture has no hooks map")
	}
	hooks["Stop"] = []any{
		map[string]any{
			"matcher": "",
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && gc hook --inject`,
				},
			},
		},
	}
	staleWithCustom, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("re-marshaling stale fixture: %v", err)
	}
	fs.Files["/city/.gc/settings.json"] = staleWithCustom

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := fs.Files["/city/.gc/settings.json"]

	// The managed PreCompact command must be upgraded to include --auto.
	preCompactCmd := claudeHookCommand(t, runtime, "PreCompact")
	if preCompactCmd != claudeTemplateCommand(t, "PreCompact") {
		t.Fatalf("PreCompact command not upgraded to include --auto:\n%s", preCompactCmd)
	}

	// The custom Stop hook must survive the upgrade verbatim, beside gc's own:
	// a session whose tool hooks were replaced would get its messages late.
	var stopCmds []string
	for _, entry := range claudeHookEntries(t, runtime, "Stop") {
		for _, hook := range entry.Hooks {
			stopCmds = append(stopCmds, hook.Command)
		}
	}
	if all := strings.Join(stopCmds, "\n"); !strings.Contains(all, `gc hook --inject`) || !strings.Contains(all, `nudge drain --tool-hook`) {
		t.Fatalf("Stop hooks after the upgrade = %q, want the custom one and gc's, in:\n%s", stopCmds, string(runtime))
	}

	// Sanity: the canonical SessionStart and UserPromptSubmit managed hooks
	// must still be present (merged from base).
	if !strings.Contains(string(runtime), "SessionStart") {
		t.Fatalf("runtime lost SessionStart after upgrade:\n%s", string(runtime))
	}
	if !strings.Contains(string(runtime), "UserPromptSubmit") {
		t.Fatalf("runtime lost UserPromptSubmit after upgrade:\n%s", string(runtime))
	}
}

// TestInstallClaudeDoesNotClobberUserWrappedCommand is the regression test
// for the heuristic-tightening fixup applied after PR #2072's adversarial
// review surfaced two majors via Codex. The pre-fixup upgrade used bare
// strings.Contains on "gc prime --hook", which would rewrite user-authored
// wrapper variants like "my-wrapper gc prime --hook --foo" on every gc run.
// The token-anchored fixup blocks this.
func TestInstallClaudeDoesNotClobberUserWrappedCommand(t *testing.T) {
	fs := fsys.NewFake()
	userOwned := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "my-wrapper gc prime --hook --foo"
          }
        ]
      }
    ]
  }
}`
	fs.Files["/city/hooks/claude.json"] = []byte(userOwned)
	fs.Files["/city/.gc/settings.json"] = []byte(userOwned)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := fs.Files["/city/hooks/claude.json"]
	if !strings.Contains(string(hookData), `my-wrapper gc prime --hook --foo`) {
		t.Fatalf("user-wrapped SessionStart command was rewritten — gc must not touch wrapped variants:\n%s", string(hookData))
	}
}

// TestInstallClaudeDoesNotNormalizeUserAuthoredEmptyMatcher is the second
// regression for the heuristic-tightening fixup. Codex's major finding #2
// flagged that upgradeClaudeHookEntry would rewrite ANY SessionStart entry
// with matcher:"" to matcher:"startup", regardless of whether the entry's
// commands were GC-managed. A user-authored entry with matcher:"" and a
// non-managed command must survive untouched.
func TestInstallClaudeDoesNotNormalizeUserAuthoredEmptyMatcher(t *testing.T) {
	fs := fsys.NewFake()
	userOwned := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "echo user-wrote-this"
          }
        ]
      }
    ]
  }
}`
	fs.Files["/city/.gc/settings.json"] = []byte(userOwned)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := fs.Files["/city/.gc/settings.json"]
	entries := claudeHookEntries(t, runtime, "SessionStart")
	// The user-authored SessionStart entry should survive with matcher
	// unchanged; merge may add the managed entry separately but the
	// user-authored matcher:"" must not be normalized away.
	foundUserOwned := false
	for _, e := range entries {
		if e.Matcher == "" {
			foundUserOwned = true
			break
		}
	}
	if !foundUserOwned {
		t.Fatalf("user-authored SessionStart entry with matcher:\"\" was rewritten — gc must not normalize matcher unless entry is identifiably GC-managed:\n%s", string(runtime))
	}
}

// TestInstallClaudeDoesNotClobberUserSuffixAppendedCommand is the regression
// test for the suffix-append class of silent rewrites surfaced by Codex's
// pass-2 review of PR #2072. The pass-1 fixup blocked wrapper prefixes
// via token-anchored prefix matching, but accepted any whitespace-bounded
// suffix after the legacy token — so user-authored commands like
// "gc prime --hook --my-flag" still matched as managed and were rewritten
// to "GC_MANAGED_SESSION_HOOK=1 ... gc prime --hook --my-flag" plus an
// unconditional matcher:"" → "startup" normalization. The exact-body
// match fixup blocks the suffix-append class entirely.
func TestInstallClaudeDoesNotClobberUserSuffixAppendedCommand(t *testing.T) {
	fs := fsys.NewFake()
	userOwned := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "gc prime --hook --my-flag"
          }
        ]
      }
    ]
  }
}`
	fs.Files["/city/.gc/settings.json"] = []byte(userOwned)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := fs.Files["/city/.gc/settings.json"]
	entries := claudeHookEntries(t, runtime, "SessionStart")
	foundUserOwned := false
	for _, e := range entries {
		if e.Matcher != "" {
			continue
		}
		for _, h := range e.Hooks {
			if h.Command == "gc prime --hook --my-flag" {
				foundUserOwned = true
			}
		}
	}
	if !foundUserOwned {
		t.Fatalf("user-authored SessionStart command 'gc prime --hook --my-flag' was rewritten — gc must not mutate suffix-appended commands:\n%s", string(runtime))
	}
}

// TestInstallClaudeDoesNotClobberUserChainedCommand is the second regression
// for the suffix-append class. A user who chained their own step after the
// legacy command body via "&&" must survive the upgrade verbatim. The
// pass-1 token-anchored prefix accepted whitespace as a token boundary
// and would have rewritten this; the exact-body match blocks it.
func TestInstallClaudeDoesNotClobberUserChainedCommand(t *testing.T) {
	fs := fsys.NewFake()
	userOwned := `{
  "hooks": {
    "PreCompact": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "gc prime --hook && echo user-chained-step"
          }
        ]
      }
    ]
  }
}`
	fs.Files["/city/.gc/settings.json"] = []byte(userOwned)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := fs.Files["/city/.gc/settings.json"]
	entries := claudeHookEntries(t, runtime, "PreCompact")
	foundUserOwned := false
	for _, e := range entries {
		for _, h := range e.Hooks {
			if h.Command == "gc prime --hook && echo user-chained-step" {
				foundUserOwned = true
			}
		}
	}
	if !foundUserOwned {
		t.Fatalf("user-authored PreCompact chained command was rewritten — gc must not mutate &&-chained commands:\n%s", string(runtime))
	}
}

// TestInstallClaudeDoesNotClobberUserSuffixAppendedCurrentForm covers the
// current-form variant of the suffix-append class. A user-authored command
// that begins with the canonical current-form env-var preamble but appends
// extra arguments (e.g. a custom flag the user added on top of the
// managed body) must not be classified as managed by isLegacyGCManagedCommand,
// which would otherwise drive matcher normalization on the user-authored
// entry. The fix tightens the current-form recognition path to exact-body
// match.
func TestInstallClaudeDoesNotClobberUserSuffixAppendedCurrentForm(t *testing.T) {
	fs := fsys.NewFake()
	userOwned := `{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --my-flag"
          }
        ]
      }
    ]
  }
}`
	fs.Files["/city/.gc/settings.json"] = []byte(userOwned)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := fs.Files["/city/.gc/settings.json"]
	entries := claudeHookEntries(t, runtime, "SessionStart")
	foundUserOwned := false
	for _, e := range entries {
		if e.Matcher != "" {
			continue
		}
		for _, h := range e.Hooks {
			if h.Command == "GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --my-flag" {
				foundUserOwned = true
			}
		}
	}
	if !foundUserOwned {
		t.Fatalf("user-authored current-form SessionStart command with trailing arg was rewritten or had its matcher normalized — gc must require exact-body match for current-form recognition:\n%s", string(runtime))
	}
}

// TestInstallClaudeIdempotent verifies that a second Install call on an
// already-upgraded file is byte-stable. Matches the
// TestInstallCodexIsByteStableAcrossRepeatedInstalls pattern in the Codex
// path; was missing for the Claude path and surfaced by code-reviewer in
// the #2072 adversarial review.
func TestInstallClaudeIdempotent(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("first Install: %v", err)
	}
	first := append([]byte(nil), fs.Files["/city/.gc/settings.json"]...)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	second := fs.Files["/city/.gc/settings.json"]

	if string(first) != string(second) {
		t.Fatalf("second Install produced different bytes — upgrade is not idempotent:\nfirst:\n%s\n\nsecond:\n%s", string(first), string(second))
	}
}

func TestInstallClaudeMergesCityDotClaudeSettings(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{
  "custom": true,
  "mcpServers": {
    "notes": {
      "command": "notes-mcp"
    }
  }
}`)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(data, `"custom": true`) {
		t.Fatalf("runtime settings missing custom top-level key:\n%s", data)
	}
	if !strings.Contains(data, `"mcpServers"`) {
		t.Fatalf("runtime settings missing merged mcpServers:\n%s", data)
	}
	if !strings.Contains(data, "SessionStart") {
		t.Fatalf("runtime settings lost default hooks during merge:\n%s", data)
	}
	// With the stale-mirror fix, installClaude no longer writes to
	// hooks/claude.json when the source is .claude/settings.json.
	// Writing a mirror would produce a stale file: if the user later
	// removes .claude/settings.json, desiredClaudeSettings would fall
	// back to the mirror as "legacy hook" and ship previous-generation
	// settings instead of current defaults.
	if _, ok := fs.Files["/city/hooks/claude.json"]; ok {
		t.Fatalf("hooks/claude.json should NOT be written when source is .claude/settings.json (stale-mirror risk)")
	}
}

func TestInstallClaudePrefersCityDotClaudeSettingsOverLegacyHookSource(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{"preferred": true}`)
	fs.Files["/city/hooks/claude.json"] = []byte(`{"legacy": true}`)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(data, `"preferred": true`) {
		t.Fatalf("runtime settings missing preferred city .claude override:\n%s", data)
	}
	if strings.Contains(data, `"legacy": true`) {
		t.Fatalf("legacy hooks source should not win over city .claude/settings.json:\n%s", data)
	}
}

// TestInstallClaudePreservesUserOwnedHookFile verifies that when both
// .claude/settings.json and a hand-written hooks/claude.json are present,
// Install writes only the runtime settings file and leaves the user-owned
// hook file untouched. The old behavior silently rewrote hooks/claude.json
// with merged bytes, violating the "hook file is user-authored" contract.
func TestInstallClaudePreservesUserOwnedHookFile(t *testing.T) {
	fs := fsys.NewFake()
	userHook := []byte(`{"user_authored": true}`)
	fs.Files["/city/hooks/claude.json"] = userHook
	fs.Files["/city/.claude/settings.json"] = []byte(`{"custom": true}`)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	if got := string(fs.Files["/city/hooks/claude.json"]); got != string(userHook) {
		t.Errorf("user-owned hooks/claude.json was clobbered:\n  want: %q\n  got:  %q", userHook, got)
	}
	runtime := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(runtime, `"custom": true`) {
		t.Errorf("runtime settings missing .claude override merge:\n%s", runtime)
	}
	if !strings.Contains(runtime, "SessionStart") {
		t.Errorf("runtime settings missing embedded base hooks:\n%s", runtime)
	}
}

// TestInstallClaudeTolerantToUnreadableLegacyCandidate verifies that a
// non-chosen legacy candidate whose ReadFile fails (simulated by injecting
// a read error) does not block installation when .claude/settings.json is
// a valid higher-priority source. Previously readClaudeSettingsCandidate
// returned a hard error for any existing-but-unreadable candidate,
// aborting resolution even when the preferred source was perfectly fine.
func TestInstallClaudeTolerantToUnreadableLegacyCandidate(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{"custom": true}`)
	// Inject a read error on the legacy hook path so any attempt to read
	// it fails. This models a permission-denied or i/o-error file that
	// would otherwise have made readClaudeSettingsCandidate abort source
	// selection.
	fs.Errors["/city/hooks/claude.json"] = errors.New("permission denied")

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install must tolerate unreadable non-chosen legacy candidate: %v", err)
	}

	runtime := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(runtime, `"custom": true`) {
		t.Errorf("runtime settings missing .claude override:\n%s", runtime)
	}
}

// TestInstallClaudePinnedHookFileOutranksRuntime verifies that when a user
// pins hooks/claude.json to content that happens to match the embedded
// defaults byte-for-byte, it still wins over .gc/settings.json per the
// documented precedence. Earlier versions disqualified any
// bytes-equal-base hook file, silently letting a stale .gc/settings.json
// override the user's chosen source.
func TestInstallClaudePinnedHookFileOutranksRuntime(t *testing.T) {
	fs := fsys.NewFake()
	base, err := readEmbedded("config/claude.json")
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	// User has pinned their hook file to exactly the embedded defaults
	// and separately has a stale .gc/settings.json with a custom key that
	// they intended to remove when they pinned the hook file.
	fs.Files["/city/hooks/claude.json"] = base
	fs.Files["/city/.gc/settings.json"] = []byte(`{"stale_override": true}`)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	runtime := string(fs.Files["/city/.gc/settings.json"])
	if strings.Contains(runtime, `"stale_override": true`) {
		t.Errorf("runtime must reflect pinned hook source, not stale runtime override:\n%s", runtime)
	}
	if !strings.Contains(runtime, "SessionStart") {
		t.Errorf("runtime must contain embedded default hooks:\n%s", runtime)
	}
}

// TestInstallClaudeUnreadableHookBlocksRuntimeFallback verifies that when
// hooks/claude.json exists but cannot be read, .gc/settings.json does not
// become the source in its place, and nothing takes the place of the city's
// settings: the install stops, names the file, and leaves .gc/settings.json as
// it is.
func TestInstallClaudeUnreadableHookBlocksRuntimeFallback(t *testing.T) {
	const runtimeSettings = `{"stale_runtime_override": true}`
	fs := fsys.NewFake()
	fs.Errors["/city/hooks/claude.json"] = errors.New("permission denied")
	fs.Files["/city/.gc/settings.json"] = []byte(runtimeSettings)

	err := Install(fs, "/city", "/work", []string{"claude"})
	if err == nil || !strings.Contains(err.Error(), "/city/hooks/claude.json") {
		t.Errorf("Install = %v, want an error that names hooks/claude.json", err)
	}
	if got := string(fs.Files["/city/.gc/settings.json"]); got != runtimeSettings {
		t.Errorf(".gc/settings.json was written:\n%s", got)
	}
}

// failingReadFS fails one read of one file, the failAt-th, and works otherwise.
type failingReadFS struct {
	*fsys.Fake
	path   string
	failAt int
	reads  int
}

func (f *failingReadFS) ReadFile(name string) ([]byte, error) {
	if name == f.path {
		if f.reads++; f.reads == f.failAt {
			return nil, &os.PathError{Op: "read", Path: name, Err: errors.New("input/output error")}
		}
	}
	return f.Fake.ReadFile(name)
}

// TestInstallClaudeFailedReadWritesNothing holds that a settings file the install
// could not read is not taken for a file that is not there: the install stops,
// names the file and writes nothing, however well the next read of the same file
// would go. Else the bare template takes the place of what the city wrote, and gc
// keeps no copy of it.
func TestInstallClaudeFailedReadWritesNothing(t *testing.T) {
	const (
		cityPath    = "/city/.claude/settings.json"
		hookPath    = "/city/hooks/claude.json"
		runtimePath = "/city/.gc/settings.json"
		cityOwn     = `{"model": "own-model"}`
	)
	withOwnHook := strings.Replace(claudeSettingsHomeFoldersFirst, `"hooks": {`,
		`"hooks": {"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "own stop hook"}]}],`, 1)
	twoFiles := map[string]string{hookPath: withOwnHook, runtimePath: withOwnHook}
	threeFiles := map[string]string{cityPath: cityOwn, hookPath: withOwnHook, runtimePath: withOwnHook}
	seeded := func(files map[string]string) *fsys.Fake {
		fs := fsys.NewFake()
		for path, data := range files {
			fs.Files[path] = []byte(data)
		}
		return fs
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		path  string
	}{
		{"hooks/claude.json", twoFiles, hookPath},
		{".gc/settings.json", twoFiles, runtimePath},
		{".claude/settings.json", threeFiles, cityPath},
		{".gc/settings.json beside .claude/settings.json", threeFiles, runtimePath},
	} {
		undisturbed := seeded(tc.files)
		if err := Install(undisturbed, "/city", "/work", []string{"claude"}); err != nil {
			t.Fatalf("%s: install without a failing read: %v", tc.name, err)
		}
		// The second and third reads are here for a file that is read more than once.
		for failAt := 1; failAt <= 3; failAt++ {
			t.Run(tc.name+", read "+strconv.Itoa(failAt), func(t *testing.T) {
				fs := &failingReadFS{Fake: seeded(tc.files), path: tc.path, failAt: failAt}
				err := Install(fs, "/city", "/work", []string{"claude"})
				if fs.reads < failAt {
					if failAt == 1 {
						t.Fatalf("the install never read %s; this test has lost its subject", tc.path)
					}
					if err != nil {
						t.Fatalf("Install without a failing read: %v", err)
					}
					for path := range tc.files {
						assertSameSettings(t, path, string(fs.Files[path]), string(undisturbed.Files[path]))
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.path) {
					t.Errorf("Install = %v, want an error that names %s", err, tc.path)
				}
				for path, want := range tc.files {
					if got := string(fs.Files[path]); got != want {
						t.Errorf("%s has changed; the city's own hook stands in it %d times", path, strings.Count(got, "own stop hook"))
					}
				}
				for _, call := range fs.Calls {
					if call.Method == "WriteFile" || call.Method == "Rename" {
						t.Errorf("%s %s after a failed read, want no write", call.Method, call.Path)
					}
				}
			})
		}
	}
}

// failingStatFS fails to say what one path is: Lstat of it, or else Stat.
type failingStatFS struct {
	*fsys.Fake
	path  string
	lstat bool
}

func (f *failingStatFS) Stat(name string) (os.FileInfo, error) {
	if name == f.path && !f.lstat {
		return nil, &os.PathError{Op: "stat", Path: name, Err: errors.New("input/output error")}
	}
	return f.Fake.Stat(name)
}

func (f *failingStatFS) Lstat(name string) (os.FileInfo, error) {
	if name == f.path && f.lstat {
		return nil, &os.PathError{Op: "lstat", Path: name, Err: errors.New("input/output error")}
	}
	return f.Fake.Lstat(name)
}

// TestInstallClaudeFailedStatWritesNothing holds that the install knows the mode and
// the link of every file it is going to write before it writes the first: when
// .gc/settings.json does not give them, hooks/claude.json is not written either.
func TestInstallClaudeFailedStatWritesNothing(t *testing.T) {
	for _, call := range []string{"Stat", "Lstat"} {
		t.Run(call, func(t *testing.T) {
			fs := &failingStatFS{Fake: fsys.NewFake(), path: "/city/.gc/settings.json", lstat: call == "Lstat"}
			paths := []string{"/city/hooks/claude.json", fs.path}
			for _, path := range paths {
				fs.Files[path] = []byte(claudeSettingsHomeFoldersFirst)
			}
			err := Install(fs, "/city", "/work", []string{"claude"})
			if err == nil || !strings.Contains(err.Error(), fs.path) {
				t.Errorf("Install = %v, want an error that names %s", err, fs.path)
			}
			for _, path := range paths {
				if string(fs.Files[path]) != claudeSettingsHomeFoldersFirst {
					t.Errorf("%s was written", path)
				}
			}
		})
	}
}

// TestInstallClaudeWritesByRename holds that no settings file is ever written in
// place: a plain write empties the file first, and an install that reads it at that
// moment takes it for a file without settings.
func TestInstallClaudeWritesByRename(t *testing.T) {
	const (
		hookPath    = "/city/hooks/claude.json"
		runtimePath = "/city/.gc/settings.json"
	)
	for _, tc := range []struct {
		name  string
		files map[string]string
		wrote []string
	}{
		{"both files are old", map[string]string{hookPath: claudeSettingsHomeFoldersFirst, runtimePath: claudeSettingsHomeFoldersFirst}, []string{hookPath, runtimePath}},
		{"no file yet", nil, []string{runtimePath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			for path, data := range tc.files {
				fs.Files[path] = []byte(data)
			}
			if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
				t.Fatalf("Install: %v", err)
			}
			var renamed []string
			written := map[string]bool{}
			for _, call := range fs.Calls {
				switch call.Method {
				case "WriteFile":
					if slices.Contains(tc.wrote, call.Path) {
						t.Errorf("%s was written in place", call.Path)
					}
					written[call.Path] = true
				case "Rename":
					if !written[call.Path] {
						t.Errorf("%s was renamed before it was written", call.Path)
					}
					renamed = append(renamed, call.Path)
				}
			}
			if len(renamed) != len(tc.wrote) {
				t.Fatalf("%d renames %q, want one for each of %q", len(renamed), renamed, tc.wrote)
			}
			for i, path := range tc.wrote {
				if !strings.HasPrefix(renamed[i], path+".") {
					t.Errorf("%s was renamed from %s, want a file beside it", path, renamed[i])
				}
				if got, want := claudeHookCommand(t, fs.Files[path], "PreCompact"), claudeTemplateCommand(t, "PreCompact"); got != want {
					t.Errorf("%s: PreCompact = %q, want %q", path, got, want)
				}
			}
			if len(fs.Files) != len(tc.wrote) {
				t.Errorf("%d files after the install, want %d: a temp file was left", len(fs.Files), len(tc.wrote))
			}

			fs.Calls = nil
			if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
				t.Fatalf("second Install: %v", err)
			}
			for _, call := range fs.Calls {
				if call.Method == "WriteFile" || call.Method == "Rename" {
					t.Errorf("second install: %s %s, want no write", call.Method, call.Path)
				}
			}
		})
	}
}

// TestInstallClaudeKeepsModeAndLinkOSFS holds what a rename would lose by itself:
// the mode the file has, and the link where the city keeps a link.
func TestInstallClaudeKeepsModeAndLinkOSFS(t *testing.T) {
	const linked = "own/settings.json"
	for _, tc := range []struct{ plain, link string }{
		{plain: "hooks/claude.json", link: ".gc/settings.json"},
		{plain: ".gc/settings.json", link: "hooks/claude.json"},
	} {
		t.Run(tc.link+" is a link", func(t *testing.T) {
			cityDir := t.TempDir()
			for _, dir := range []string{"hooks", ".gc", "own"} {
				if err := os.Mkdir(filepath.Join(cityDir, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			modes := map[string]os.FileMode{tc.plain: 0o600, linked: 0o640}
			for name, mode := range modes {
				path := filepath.Join(cityDir, name)
				if err := os.WriteFile(path, []byte(claudeSettingsHomeFoldersFirst), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join("..", linked)
			if err := os.Symlink(target, filepath.Join(cityDir, tc.link)); err != nil {
				t.Fatal(err)
			}

			before := map[string]os.FileInfo{}
			for _, phase := range []string{"first install", "second install"} {
				if err := Install(fsys.OSFS{}, cityDir, cityDir, []string{"claude"}); err != nil {
					t.Fatalf("%s: %v", phase, err)
				}
				if got, err := os.Readlink(filepath.Join(cityDir, tc.link)); err != nil || got != target {
					t.Errorf("%s: the link %s = %q, %v, want %q", phase, tc.link, got, err, target)
				}
				for name, mode := range modes {
					path := filepath.Join(cityDir, name)
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					if got := info.Mode().Perm(); got != mode {
						t.Errorf("%s: the mode of %s = %o, want %o", phase, name, got, mode)
					}
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if got, want := claudeHookCommand(t, data, "PreCompact"), claudeTemplateCommand(t, "PreCompact"); got != want {
						t.Errorf("%s: PreCompact in %s = %q, want %q", phase, name, got, want)
					}
					if first, ok := before[name]; ok && (!os.SameFile(first, info) || !first.ModTime().Equal(info.ModTime())) {
						t.Errorf("%s wrote %s again", phase, name)
					}
					before[name] = info
				}
				for dir, want := range map[string]int{"hooks": 1, ".gc": 1, "own": 1} {
					entries, err := os.ReadDir(filepath.Join(cityDir, dir))
					if err != nil {
						t.Fatal(err)
					}
					if len(entries) != want {
						t.Errorf("%s: %d entries in %s, want %d: %v", phase, len(entries), dir, want, entries)
					}
				}
			}
		})
	}
}

// TestInstallClaudeCreatesRuntimeFileOSFS holds what a city without a
// .gc/settings.json gets: a file with mode 0644, and behind a link whose target is
// not there yet, that target.
func TestInstallClaudeCreatesRuntimeFileOSFS(t *testing.T) {
	for _, target := range []string{"", filepath.Join("..", "own.json")} {
		name := "no file"
		if target != "" {
			name = "a link to a missing file"
		}
		t.Run(name, func(t *testing.T) {
			cityDir := t.TempDir()
			runtimePath := filepath.Join(cityDir, ".gc", "settings.json")
			if target != "" {
				if err := os.Mkdir(filepath.Dir(runtimePath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, runtimePath); err != nil {
					t.Fatal(err)
				}
			}
			if err := Install(fsys.OSFS{}, cityDir, cityDir, []string{"claude"}); err != nil {
				t.Fatalf("Install: %v", err)
			}
			if target != "" {
				if got, err := os.Readlink(runtimePath); err != nil || got != target {
					t.Errorf("the link = %q, %v, want %q", got, err, target)
				}
			}
			info, err := os.Stat(runtimePath)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o644 {
				t.Errorf("mode = %o, want 644", got)
			}
		})
	}
}

// TestInstallClaudeUnreadableRuntimeDoesNotDemoteValidHook verifies that
// when hooks/claude.json is readable and .gc/settings.json is unreadable,
// the hook file still wins source selection — the runtime file is gc-owned,
// not user-owned, so its unreadability must not demote a legitimate user
// hook to "no source." A prior fixup blocked on either candidate being
// unreadable, which inverted precedence for this case.
func TestInstallClaudeUnreadableRuntimeDoesNotDemoteValidHook(t *testing.T) {
	fs := fsys.NewFake()
	// User pins hooks/claude.json with a custom key (not stale, not base).
	fs.Files["/city/hooks/claude.json"] = []byte(`{"user_hook": true}`)
	// The gc-managed runtime file is present but unreadable.
	fs.Errors["/city/.gc/settings.json"] = errors.New("permission denied")

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		// Install may surface an error from the force-overwrite write if
		// the injected error also blocks WriteFile (it does, in the Fake).
		// That's acceptable: a failed write surfaces loudly. What must NOT
		// happen is silent success with the stale unreadable runtime kept.
		if !strings.Contains(err.Error(), ".gc/settings.json") {
			t.Fatalf("unexpected error (expected a write failure surfacing the runtime path): %v", err)
		}
		return
	}
	// If Install succeeded, the runtime file must now contain the merged
	// hook-source content (which includes the user_hook key).
	runtime := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(runtime, `"user_hook": true`) {
		t.Errorf("runtime must reflect hook source even when prior runtime was unreadable:\n%s", runtime)
	}
}

// TestInstallClaudeStopsAtUnreadableRuntimeOSFS verifies on a real file system
// that a .gc/settings.json gc may write but not read (mode 0o200) stops the
// install: the error names the file, and its bytes and its mode stay. The Fake
// cannot express a file that is there and only cannot be read (its Errors map
// holds for ReadFile, Stat and WriteFile alike).
//
// Skipped as root (root bypasses unix permission checks).
func TestInstallClaudeStopsAtUnreadableRuntimeOSFS(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses unix permission checks; cannot simulate stat-ok/read-fail")
	}
	const runtimeSettings = `{"stale": true}`
	cityDir := t.TempDir()
	claudeDir := filepath.Join(cityDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"custom": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gcDir := filepath.Join(cityDir, ".gc")
	if err := os.MkdirAll(gcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runtimePath := filepath.Join(gcDir, "settings.json")
	if err := os.WriteFile(runtimePath, []byte(runtimeSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runtimePath, 0o200); err != nil {
		t.Fatal(err)
	}

	err := Install(fsys.OSFS{}, cityDir, cityDir, []string{"claude"})
	if err == nil || !strings.Contains(err.Error(), runtimePath) {
		t.Errorf("Install = %v, want an error that names %s", err, runtimePath)
	}

	info, err := os.Stat(runtimePath)
	if err != nil {
		t.Fatalf("stat runtime after Install: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o200 {
		t.Errorf("the mode of .gc/settings.json = %o, want it left at 200", got)
	}
	if err := os.Chmod(runtimePath, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != runtimeSettings {
		t.Errorf(".gc/settings.json was written:\n%s", data)
	}
}

// TestInstallClaudePreservesTightenedRuntimeMode verifies that a user who
// intentionally tightened .gc/settings.json permissions (e.g. 0o600 for
// privacy) keeps that mode after Install rewrites the file. The
// force-overwrite policy must only ADD owner-read when absent, never
// widen existing permissions.
//
// Skipped as root (root bypasses unix permission checks).
func TestInstallClaudePreservesTightenedRuntimeMode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses unix permission checks")
	}
	cityDir := t.TempDir()
	claudeDir := filepath.Join(cityDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"custom": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gcDir := filepath.Join(cityDir, ".gc")
	if err := os.MkdirAll(gcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runtimePath := filepath.Join(gcDir, "settings.json")
	// User-tightened: readable, but private (no group/other access).
	if err := os.WriteFile(runtimePath, []byte(`{"stale": true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Install(fsys.OSFS{}, cityDir, cityDir, []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	info, err := os.Stat(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	// Must preserve the user's 0o600, not widen to 0o644.
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("runtime mode widened from 0o600 to %o; force-overwrite must not override user tightening", got)
	}
}

// TestInstallClaudeSurfacesEmptyPreferredOverride verifies that a
// zero-byte .claude/settings.json is treated as malformed and surfaces a
// descriptive error rather than silently degrading to embedded defaults.
// A truncated or mid-edit file that happens to be zero bytes is
// indistinguishable from a valid "empty config" intent — strict behavior
// is to fail loudly so the user notices the truncation.
func TestInstallClaudeSurfacesEmptyPreferredOverride(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte{}

	err := Install(fs, "/city", "/work", []string{"claude"})
	if err == nil {
		t.Fatal("Install must surface empty .claude/settings.json as an error")
	}
	if !strings.Contains(err.Error(), ".claude/settings.json") {
		t.Errorf("error must name the offending path: %v", err)
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("error must indicate emptiness: %v", err)
	}
}

// TestInstallClaudeSurfacesMalformedOverride verifies that a syntactically
// invalid .claude/settings.json surfaces a descriptive error rather than
// silently falling back to a legacy source or the embedded base. The error
// message must (a) name the offending path and (b) clearly identify the
// file as having invalid JSON — previously this path surfaced a cryptic
// "merging Claude settings from %s: invalid character ..." that obscured
// the root cause. See gastownhall/gascity#2109.
func TestInstallClaudeSurfacesMalformedOverride(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/.claude/settings.json"] = []byte(`{not valid json`)

	err := Install(fs, "/city", "/work", []string{"claude"})
	if err == nil {
		t.Fatal("Install must surface malformed .claude/settings.json as an error")
	}
	if !strings.Contains(err.Error(), ".claude/settings.json") {
		t.Errorf("error must name the offending path: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid Claude settings override") {
		t.Errorf("error must identify the bad user-owned Claude settings override: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("error must clearly identify the file as invalid JSON (not bury it in a generic merge error): %v", err)
	}
	if strings.Contains(err.Error(), "merging Claude settings") {
		t.Errorf("error must not surface as a generic 'merging Claude settings' wrap — that hides the JSON-parse root cause from operators: %v", err)
	}
}

// TestInstallClaudeSurfacesNonObjectOverride verifies that a valid JSON
// value with the wrong top-level shape is reported as an invalid Claude
// settings override, not as a generic merge failure.
func TestInstallClaudeSurfacesNonObjectOverride(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "array", data: []byte(`["not", "an", "object"]`)},
		{name: "string", data: []byte(`"not an object"`)},
		{name: "number", data: []byte(`42`)},
		{name: "bool", data: []byte(`true`)},
		{name: "null", data: []byte(`null`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := fsys.NewFake()
			fs.Files["/city/.claude/settings.json"] = tt.data

			err := Install(fs, "/city", "/work", []string{"claude"})
			if err == nil {
				t.Fatal("Install must surface non-object .claude/settings.json as an error")
			}
			if !strings.Contains(err.Error(), ".claude/settings.json") {
				t.Errorf("error must name the offending path: %v", err)
			}
			if !strings.Contains(err.Error(), "Claude settings override is not a JSON object") {
				t.Errorf("error must identify the top-level shape issue distinctly: %v", err)
			}
			if strings.Contains(err.Error(), "invalid JSON") {
				t.Errorf("error must not describe syntactically valid non-object JSON as invalid JSON: %v", err)
			}
			if !strings.Contains(err.Error(), "expected a JSON object") {
				t.Errorf("error must explain the expected top-level shape: %v", err)
			}
			if strings.Contains(err.Error(), "merging Claude settings") {
				t.Errorf("error must not surface as a generic 'merging Claude settings' wrap: %v", err)
			}
		})
	}
}

// TestInstallOverlayManagedProviders verifies that overlay-managed providers
// are materialized from the embedded core pack overlay into the workdir.
func TestInstallOverlayManagedProviders(t *testing.T) {
	fs := fsys.NewFake()
	providers := []string{"codex", "gemini", "opencode", "mimocode", "copilot", "cursor", "kiro", "pi", "omp", "antigravity", "kimi"}
	if err := Install(fs, "/city", "/work", providers); err != nil {
		t.Fatalf("Install: %v", err)
	}
	for _, rel := range []string{
		"/work/.codex/hooks.json",
		"/work/.gemini/settings.json",
		"/work/.opencode/plugins/gascity.js",
		"/work/.mimocode/plugin/gascity.js",
		"/work/.github/hooks/gascity.json",
		"/work/.github/copilot-instructions.md",
		"/work/.cursor/hooks.json",
		"/work/.kiro/agents/gascity.json",
		"/work/AGENTS.md",
		"/work/.pi/extensions/gc-hooks.js",
		"/work/.omp/hooks/gc-hook.ts",
		"/work/.agents/hooks.json",
		"/work/.kimi/config.toml",
		"/work/.kimi/hooks/gascity-session-start.py",
	} {
		if _, ok := fs.Files[rel]; !ok {
			t.Errorf("expected overlay-managed provider file %s to be written", rel)
		}
	}
	codexHooks := fs.Files["/work/.codex/hooks.json"]
	codexHooksText := string(codexHooks)
	sessionStartCommand := codexHookCommand(t, codexHooks, "SessionStart")
	if !strings.Contains(sessionStartCommand, `"${GC_BIN:-gc}" --city '/city' prime --hook --hook-format codex`) {
		t.Fatalf("codex SessionStart hook command = %q, want city-bound gc prime --hook --hook-format codex", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_HOOK_EVENT_NAME=SessionStart") {
		t.Fatalf("codex SessionStart hook command = %q, want GC_HOOK_EVENT_NAME=SessionStart", sessionStartCommand)
	}
	if !strings.Contains(sessionStartCommand, "GC_MANAGED_SESSION_HOOK=1") {
		t.Fatalf("codex SessionStart hook command = %q, want GC_MANAGED_SESSION_HOOK=1", sessionStartCommand)
	}
	if !strings.Contains(codexHooksText, `"PreCompact"`) {
		t.Error("codex hooks should include PreCompact")
	}
	if !strings.Contains(codexHooksText, `\"${GC_BIN:-gc}\" --city '/city' handoff --auto --hook-format codex \"context cycle\"`) {
		t.Error("codex PreCompact should use auto handoff with Codex hook output format")
	}
	for _, want := range []string{
		`\"${GC_BIN:-gc}\" --city '/city' hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex`,
		`\"${GC_BIN:-gc}\" --city '/city' hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format codex`,
	} {
		if !strings.Contains(codexHooksText, want) {
			t.Errorf("codex prompt hooks missing bounded command %q:\n%s", want, codexHooksText)
		}
	}
	geminiHooks := string(fs.Files["/work/.gemini/settings.json"])
	for _, want := range []string{
		`\"${GC_BIN-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format gemini`,
		`\"${GC_BIN-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format gemini`,
	} {
		if !strings.Contains(geminiHooks, want) {
			t.Errorf("gemini prompt hooks missing bounded command %q:\n%s", want, geminiHooks)
		}
	}
	for path, wants := range map[string][]string{
		"/work/.github/hooks/gascity.json": {
			`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
			`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
		},
		"/work/.cursor/hooks.json": {
			`hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
			`hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
		},
		"/work/.kiro/agents/gascity.json": {
			`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
			`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
		},
	} {
		data := string(fs.Files[path])
		for _, want := range wants {
			if !strings.Contains(data, want) {
				t.Errorf("%s prompt hooks missing bounded command %q:\n%s", path, want, data)
			}
		}
	}
	cursorHooks := string(fs.Files["/work/.cursor/hooks.json"])
	if !strings.Contains(cursorHooks, `\"${GC_BIN:-gc}\" prime --hook`) {
		t.Errorf("Cursor sessionStart hook must use GC_BIN before PATH fallback:\n%s", cursorHooks)
	}
	if !strings.Contains(cursorHooks, `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"`) {
		t.Errorf("Cursor hooks must preserve the inherited workspace PATH ahead of user tool fallbacks:\n%s", cursorHooks)
	}
	if strings.Contains(cursorHooks, `export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\"`) {
		t.Errorf("Cursor hooks must not select ambient user tools ahead of the inherited workspace PATH:\n%s", cursorHooks)
	}
	if !strings.Contains(cursorHooks, `if [ -n \"${BD_BIN:-}\" ]; then export PATH=\"${BD_BIN%/*}:$PATH\"; fi`) {
		t.Errorf("Cursor hooks must put the configured bd binary directory ahead of provider PATH entries:\n%s", cursorHooks)
	}
	if strings.Contains(cursorHooks, ` && gc `) {
		t.Errorf("Cursor hooks must use GC_BIN so provider PATH changes cannot select another gc:\n%s", cursorHooks)
	}
	// Copilot CLI documents preCompact (camelCase). The hook fires before
	// context compaction starts so handoff can capture state; without it,
	// long Copilot sessions silently lose context at compact boundaries.
	// See gastownhall/gascity#672 gap 3.
	copilotHooks := string(fs.Files["/work/.github/hooks/gascity.json"])
	if !strings.Contains(copilotHooks, `"preCompact"`) {
		t.Error("copilot hooks should include preCompact (closes #672 gap 3)")
	}
	if !strings.Contains(copilotHooks, `\"${GC_BIN:-gc}\" handoff --auto \"context cycle\"`) {
		t.Error("copilot preCompact should use auto handoff")
	}
	antigravityHooks := string(fs.Files["/work/.agents/hooks.json"])
	for hookName, wantCommand := range map[string]string{
		"gascity-prime":       `GC_PROVIDER_SESSION_ID_REQUIRED=antigravity GC_PROVIDER_SESSION_ID=\"${ANTIGRAVITY_CONVERSATION_ID:-}\" GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" prime --hook --hook-format antigravity`,
		"gascity-nudge-drain": `\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format antigravity`,
		"gascity-mail-check":  `\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format antigravity`,
	} {
		if !strings.Contains(antigravityHooks, `"`+hookName+`"`) {
			t.Errorf("Antigravity hooks missing hook %q:\n%s", hookName, antigravityHooks)
		}
		if !strings.Contains(antigravityHooks, wantCommand) {
			t.Errorf("Antigravity hook %q missing command %q:\n%s", hookName, wantCommand, antigravityHooks)
		}
	}
	if strings.Contains(antigravityHooks, "PreCompact") {
		t.Error("Antigravity hooks should not install unsupported compaction hooks")
	}
	opencodeHooks := string(fs.Files["/work/.opencode/plugins/gascity.js"])
	for _, want := range []string{
		"const GC_OPENCODE_HOOK_VERSION = 7",
		"pending.child.stdin?.end();",
		`const gc = env.GC_BIN || "gc";`,
		`PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),`,
		`"experimental.session.compacting"`,
		`runWithWarning(directory, "handoff", "--auto", "context cycle")`,
		"output.context.push(handoff)",
		"logRunFailure",
		"logRunStderr",
		"mirrorTranscript(directory, client",
		"providerSessionEnv(sessionID)",
		"GC_PROVIDER_SESSION_ID",
		"GC_PROVIDER_SESSION_ID_REQUIRED",
	} {
		if !strings.Contains(opencodeHooks, want) {
			t.Errorf("OpenCode plugin missing marker %q:\n%s", want, opencodeHooks)
		}
	}
	for _, unwanted := range []string{
		`run(directory, "handoff", "context cycle")`,
		`"session", "reset"`,
		`"session.deleted"`,
	} {
		if strings.Contains(opencodeHooks, unwanted) {
			t.Errorf("OpenCode plugin contains obsolete marker %q:\n%s", unwanted, opencodeHooks)
		}
	}
	mimocodeHooks := string(fs.Files["/work/.mimocode/plugin/gascity.js"])
	for _, want := range []string{
		"Gas City hooks for MiMo Code.",
		"const GC_MIMOCODE_HOOK_VERSION = 3",
		`const gc = env.GC_BIN || "gc";`,
		"process.env.GC_MIMOCODE_TRANSCRIPT_DIR || defaultTranscriptDir()",
		`path.join(home, ".local", "share", "gascity", "mimocode-transcripts")`,
		`"experimental.session.compacting"`,
		`runWithWarning(directory, "handoff", "--auto", "context cycle")`,
		"output.context.push(handoff)",
		"logRunFailure",
		"logRunStderr",
		"mirrorTranscript(directory, client",
		"providerSessionEnv(sessionID)",
		"GC_PROVIDER_SESSION_ID",
		`GC_PROVIDER_SESSION_ID_REQUIRED: "mimocode"`,
	} {
		if !strings.Contains(mimocodeHooks, want) {
			t.Errorf("MiMo Code plugin missing marker %q:\n%s", want, mimocodeHooks)
		}
	}
	if strings.Contains(mimocodeHooks, "GC_OPENCODE_TRANSCRIPT_DIR") {
		t.Errorf("MiMo Code plugin must not read the OpenCode transcript env var:\n%s", mimocodeHooks)
	}
	for _, rel := range []string{
		"/work/.codex/hooks.json",
		"/work/.gemini/settings.json",
		"/work/.opencode/plugins/gascity.js",
		"/work/.github/hooks/gascity.json",
		"/work/.cursor/hooks.json",
		"/work/.kiro/agents/gascity.json",
		"/work/AGENTS.md",
		"/work/.omp/hooks/gc-hook.ts",
		"/work/.agents/hooks.json",
	} {
		data := strings.NewReplacer(`\"${GC_BIN:-gc}\"`, "gc", `\"${GC_BIN-gc}\"`, "gc").Replace(string(fs.Files[rel]))
		if strings.Contains(data, "gc hook --inject") {
			t.Errorf("fresh overlay-managed provider file %s should not install no-op gc hook --inject", rel)
		}
	}
	kimiConfig := string(fs.Files["/work/.kimi/config.toml"])
	for _, want := range []string{
		`event = "SessionStart"`,
		`command = "python3 .kimi/hooks/gascity-session-start.py"`,
	} {
		if !strings.Contains(kimiConfig, want) {
			t.Errorf("Kimi config missing marker %q:\n%s", want, kimiConfig)
		}
	}
	kimiHook := string(fs.Files["/work/.kimi/hooks/gascity-session-start.py"])
	for _, want := range []string{
		`payload.get("session_id")`,
		`GC_PROVIDER_SESSION_ID`,
		`GC_PROVIDER_SESSION_ID_REQUIRED`,
		`GC_MANAGED_SESSION_HOOK`,
		`GC_HOOK_EVENT_NAME`,
		`gc", "prime", "--hook`,
	} {
		if !strings.Contains(kimiHook, want) {
			t.Errorf("Kimi SessionStart hook missing marker %q:\n%s", want, kimiHook)
		}
	}
	var kiroAgent struct {
		Name   string `json:"name"`
		Prompt string `json:"prompt"`
		Hooks  map[string][]struct {
			Command string `json:"command"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(fs.Files["/work/.kiro/agents/gascity.json"], &kiroAgent); err != nil {
		t.Fatalf("unmarshal Kiro agent config: %v", err)
	}
	if kiroAgent.Name != "gascity" {
		t.Errorf("Kiro agent name = %q, want gascity", kiroAgent.Name)
	}
	switch {
	case kiroAgent.Prompt == "":
		t.Error("Kiro agent config missing prompt")
	case !strings.HasPrefix(kiroAgent.Prompt, "file://"):
		t.Errorf("Kiro prompt = %q, want file:// URI", kiroAgent.Prompt)
	default:
		promptRel := strings.TrimPrefix(kiroAgent.Prompt, "file://")
		promptPath := filepath.Clean(filepath.Join(filepath.Dir("/work/.kiro/agents/gascity.json"), promptRel))
		if promptPath != "/work/AGENTS.md" {
			t.Errorf("Kiro prompt resolves to %q, want /work/AGENTS.md", promptPath)
		}
		if _, ok := fs.Files[promptPath]; !ok {
			t.Errorf("Kiro prompt target %s was not installed", promptPath)
		}
	}
	for _, trigger := range []string{"agentSpawn", "userPromptSubmit"} {
		if len(kiroAgent.Hooks[trigger]) == 0 {
			t.Errorf("Kiro agent config missing documented %s hook", trigger)
		}
	}
	for trigger := range kiroAgent.Hooks {
		switch trigger {
		case "agentSpawn", "userPromptSubmit", "preToolUse", "postToolUse", "stop":
		default:
			t.Errorf("Kiro agent config uses undocumented hook trigger %q", trigger)
		}
	}
	if strings.Contains(string(fs.Files["/work/.kiro/agents/gascity.json"]), "handoff") {
		t.Error("Kiro agent config should not install unsupported compaction handoff hooks")
	}
}

func TestInstallAntigravityMergesExistingHooks(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/work/.agents/hooks.json"] = []byte(`{
  "custom-reminder": {
    "PreInvocation": [
      {
        "type": "command",
        "command": "echo custom"
      }
    ]
  }
}
`)

	if err := Install(fs, "/city", "/work", []string{"antigravity"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.agents/hooks.json"])
	for _, want := range []string{
		`"custom-reminder"`,
		`"command": "echo custom"`,
		`"gascity-prime"`,
		`\"${GC_BIN:-gc}\" prime --hook --hook-format antigravity`,
		`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format antigravity`,
		`\"${GC_BIN:-gc}\" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format antigravity`,
	} {
		if !strings.Contains(data, want) {
			t.Errorf("merged Antigravity hooks missing %q:\n%s", want, data)
		}
	}
}

func TestInstallCerebrasUsesOpenCodeOverlay(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"cerebras"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, ok := fs.Files["/work/.opencode/plugins/gascity.js"]; !ok {
		t.Fatal("expected Cerebras provider to materialize the OpenCode hook plugin")
	}
}

func TestInstallGroqUsesOpenCodeOverlay(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"groq"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, ok := fs.Files["/work/.opencode/plugins/gascity.js"]; !ok {
		t.Fatal("expected Groq provider to materialize the OpenCode hook plugin")
	}
}

func TestInstallPiHookUsesCurrentExtensionAPI(t *testing.T) {
	fs := fsys.NewFake()
	if err := Install(fs, "/city", "/work", []string{"pi"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.pi/extensions/gc-hooks.js"])
	for _, want := range []string{
		"module.exports = function gascityPiExtension(pi)",
		`pi.on("session_start"`,
		`pi.on("session_compact"`,
		`pi.on("before_agent_start"`,
		"const GC_PI_HOOK_VERSION = 10",
		"gc hook --inject",
		`run(["prime", "--hook"], ctx.cwd, hookEnv(ctx, "SessionStart"))`,
		`run(["prime", "--hook"], ctx.cwd, hookEnv(ctx, "PreCompact"))`,
		"GC_MANAGED_SESSION_HOOK",
		"GC_HOOK_EVENT_NAME",
		"pendingPrimeContext",
		"GC_PROVIDER_SESSION_ID",
		"GC_PROVIDER_SESSION_ID_REQUIRED",
		`stdio: ["ignore", "pipe", "inherit"]`,
		"gc handoff --auto",
		"mirrorTempCounter",
		"fs.rmSync(tmp",
		"gc-hooks run:",
		"gc-hooks mirrorTranscript:",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("Pi hook missing current extension API marker %q:\n%s", want, data)
		}
	}
	for _, legacy := range []string{
		"module.exports = {",
		`"session.created"`,
		`"session.compacted"`,
		`"session.deleted"`,
		`"experimental.chat.system.transform"`,
	} {
		if strings.Contains(data, legacy) {
			t.Errorf("Pi hook still contains legacy API marker %q:\n%s", legacy, data)
		}
	}
}

func TestInstallPiHookUpgradesLegacyObjectExport(t *testing.T) {
	fs := fsys.NewFake()
	legacy := []byte(`// Gas City hooks for Pi Coding Agent.
module.exports = {
  name: "gascity",
  events: { "session.created": () => "" },
  hooks: { "experimental.chat.system.transform": (system) => system },
};
`)
	fs.Files["/work/.pi/extensions/gc-hooks.js"] = legacy

	if err := Install(fs, "/city", "/work", []string{"pi"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.pi/extensions/gc-hooks.js"])
	if data == string(legacy) {
		t.Fatal("legacy Pi object-export hook was preserved; expected managed upgrade")
	}
	if !strings.Contains(data, `pi.on("session_start"`) {
		t.Fatalf("upgraded Pi hook does not use current extension API:\n%s", data)
	}
	backup := string(fs.Files["/work/.pi/extensions/gc-hooks.js.bak"])
	if backup != string(legacy) {
		t.Fatalf("legacy Pi hook backup = %q, want original legacy content", backup)
	}
}

func TestPiHookNeedsUpgradeComparesParsedVersion(t *testing.T) {
	current := []byte(`// Gas City hooks for Pi Coding Agent.
// gc prime --hook
// gc hook --inject
// gc handoff --auto
const GC_PI_HOOK_VERSION = 10;
pendingPrimeContext = run(["prime", "--hook"], ctx.cwd, hookEnv(ctx, "SessionStart"));
run(["hook", "--inject"], ctx.cwd);
run(["handoff", "--auto", "context cycle"], ctx.cwd);
let mirrorTempCounter = 0;
GC_PROVIDER_SESSION_ID;
GC_PROVIDER_SESSION_ID_REQUIRED;
GC_MANAGED_SESSION_HOOK;
GC_HOOK_EVENT_NAME;
stdio: ["ignore", "pipe", "inherit"];
function providerSessionEnv(ctx) {}
`)
	stale := bytes.Replace(current, []byte("GC_PI_HOOK_VERSION = 10"), []byte("GC_PI_HOOK_VERSION = 9"), 1)
	future := bytes.Replace(current, []byte("GC_PI_HOOK_VERSION = 10"), []byte("GC_PI_HOOK_VERSION = 11"), 1)
	missingStderrForward := bytes.Replace(current, []byte(`stdio: ["ignore", "pipe", "inherit"];
`), nil, 1)
	missingManagedHookMarkers := bytes.Replace(current, []byte(`GC_MANAGED_SESSION_HOOK;
`), nil, 1)
	missingPendingPrimeContext := bytes.Replace(current, []byte("pendingPrimeContext = "), nil, 1)

	if !piHookNeedsUpgrade(stale) {
		t.Fatal("stale Pi hook version did not request upgrade")
	}
	if piHookNeedsUpgrade(current) {
		t.Fatal("current Pi hook version requested upgrade")
	}
	if piHookNeedsUpgrade(future) {
		t.Fatal("newer Pi hook version requested downgrade")
	}
	if !piHookNeedsUpgrade(missingStderrForward) {
		t.Fatal("Pi hook without child stderr forwarding did not request upgrade")
	}
	if !piHookNeedsUpgrade(missingManagedHookMarkers) {
		t.Fatal("Pi hook without managed-session hook markers did not request upgrade")
	}
	if !piHookNeedsUpgrade(missingPendingPrimeContext) {
		t.Fatal("Pi hook that discards the SessionStart prime output did not request upgrade")
	}
}

func TestInstallOMPHookUpgradesLegacyObjectExport(t *testing.T) {
	fs := fsys.NewFake()
	legacy := []byte(`// Gas City hooks for Oh My Pi (OMP).
export default {
  name: "gascity",
  events: {
    "session.created": () => "",
    "session.compacted": () => "",
  },
  hooks: {
    "experimental.chat.system.transform": (system: string): string => system,
  },
};
`)
	fs.Files["/work/.omp/hooks/gc-hook.ts"] = legacy

	if err := Install(fs, "/city", "/work", []string{"omp"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.omp/hooks/gc-hook.ts"])
	if data == string(legacy) {
		t.Fatal("legacy OMP object-export hook was preserved; expected managed upgrade")
	}
	for _, want := range []string{
		"const GC_OMP_HOOK_VERSION = 3",
		`export default function gascityOmpExtension(pi: ExtensionAPI)`,
		`pi.on("session_start"`,
		`pi.on("session_compact"`,
		`pi.on("before_agent_start"`,
		"GC_PROVIDER_SESSION_ID",
		"GC_PROVIDER_SESSION_ID_REQUIRED",
		`stdio: ["ignore", "pipe", "inherit"]`,
		"logRunFailure",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("upgraded OMP hook missing marker %q:\n%s", want, data)
		}
	}
	backup := string(fs.Files["/work/.omp/hooks/gc-hook.ts.bak"])
	if backup != string(legacy) {
		t.Fatalf("legacy OMP hook backup = %q, want original legacy content", backup)
	}
}

func TestOMPHookNeedsUpgradeComparesParsedVersion(t *testing.T) {
	current := []byte(`// Gas City hooks for Oh My Pi (OMP).
const GC_OMP_HOOK_VERSION = 3;
function logRunFailure(args: string[], cwd: string | undefined, err: unknown) {}
function providerSessionEnv(ctx: { sessionManager?: { getSessionId?: () => string } }): Record<string, string> {}
export default function gascityOmpExtension(pi: ExtensionAPI) {
  pi.on("session_start", () => {});
  pi.on("session_compact", () => {});
  pi.on("before_agent_start", () => {});
}
GC_PROVIDER_SESSION_ID;
GC_PROVIDER_SESSION_ID_REQUIRED;
stdio: ["ignore", "pipe", "inherit"];
`)
	stale := bytes.Replace(current, []byte("GC_OMP_HOOK_VERSION = 3"), []byte("GC_OMP_HOOK_VERSION = 2"), 1)
	future := bytes.Replace(current, []byte("GC_OMP_HOOK_VERSION = 3"), []byte("GC_OMP_HOOK_VERSION = 4"), 1)
	missingRequiredProvider := bytes.Replace(current, []byte("GC_PROVIDER_SESSION_ID_REQUIRED;\n"), nil, 1)

	if !ompHookNeedsUpgrade(stale) {
		t.Fatal("stale OMP hook version did not request upgrade")
	}
	if ompHookNeedsUpgrade(current) {
		t.Fatal("current OMP hook version requested upgrade")
	}
	if ompHookNeedsUpgrade(future) {
		t.Fatal("newer OMP hook version requested downgrade")
	}
	if !ompHookNeedsUpgrade(missingRequiredProvider) {
		t.Fatal("OMP hook without required provider session marker did not request upgrade")
	}
}

func TestInstallOMPHookPreservesUserAuthoredFile(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`export default function customOmpExtension(pi: ExtensionAPI) {
  pi.on("session_start", () => {});
}
`)
	fs.Files["/work/.omp/hooks/gc-hook.ts"] = custom

	if err := Install(fs, "/city", "/work", []string{"omp"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := string(fs.Files["/work/.omp/hooks/gc-hook.ts"]); got != string(custom) {
		t.Fatalf("user-authored OMP hook was overwritten:\n%s", got)
	}
}

func TestInstallOpenCodeHookUpgradesStaleManagedPlugin(t *testing.T) {
	fs := fsys.NewFake()
	legacy := []byte(`// Gas City hooks for OpenCode.
import { execFile } from "node:child_process";
async function run(directory, ...args) {
  const { stdout } = await execFileAsync("gc", args, { cwd: directory });
  return stdout.trim();
}
export default async function gascityPlugin() {
  return {
    "experimental.chat.system.transform": async () => {},
  };
}
`)
	fs.Files["/work/.opencode/plugins/gascity.js"] = legacy

	if err := Install(fs, "/city", "/work", []string{"opencode"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.opencode/plugins/gascity.js"])
	if data == string(legacy) {
		t.Fatal("stale OpenCode managed plugin was preserved; expected managed upgrade")
	}
	for _, want := range []string{
		"const GC_OPENCODE_HOOK_VERSION = 7",
		"pending.child.stdin?.end();",
		`const gc = env.GC_BIN || "gc";`,
		`PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),`,
		`"experimental.session.compacting"`,
		`runWithWarning(directory, "handoff", "--auto", "context cycle")`,
		"logRunFailure",
		"logRunStderr",
		"GC_PROVIDER_SESSION_ID",
		"GC_PROVIDER_SESSION_ID_REQUIRED",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("upgraded OpenCode plugin missing marker %q:\n%s", want, data)
		}
	}
	backup := string(fs.Files["/work/.opencode/plugins/gascity.js.bak"])
	if backup != string(legacy) {
		t.Fatalf("legacy OpenCode plugin backup = %q, want original legacy content", backup)
	}
}

func TestOpenCodeHookNeedsUpgradeComparesParsedVersion(t *testing.T) {
	current := []byte(`// Gas City hooks for OpenCode.
const GC_OPENCODE_HOOK_VERSION = 7;
const gc = env.GC_BIN || "gc";
PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),
function logRunFailure(args, directory, err) {}
function logRunStderr(stderr) {}
async function runWithWarning(directory, ...args) {}
function providerSessionEnv(sessionID) {}
"experimental.session.compacting";
logRunStderr(stderr);
runWithWarning(directory, "handoff", "--auto", "context cycle");
output.context.push(handoff);
GC_PROVIDER_SESSION_ID;
GC_PROVIDER_SESSION_ID_REQUIRED;
pending.child.stdin?.end();
`)
	stale := bytes.Replace(current, []byte("GC_OPENCODE_HOOK_VERSION = 7"), []byte("GC_OPENCODE_HOOK_VERSION = 6"), 1)
	future := bytes.Replace(current, []byte("GC_OPENCODE_HOOK_VERSION = 7"), []byte("GC_OPENCODE_HOOK_VERSION = 8"), 1)
	missingStderrLog := bytes.Replace(current, []byte("logRunStderr(stderr);\n"), nil, 1)
	openStdin := bytes.Replace(current, []byte("pending.child.stdin?.end();\n"), nil, 1)

	if !opencodeHookNeedsUpgrade(stale) {
		t.Fatal("stale OpenCode hook version did not request upgrade")
	}
	if opencodeHookNeedsUpgrade(current) {
		t.Fatal("current OpenCode hook version requested upgrade")
	}
	if opencodeHookNeedsUpgrade(future) {
		t.Fatal("newer OpenCode hook version requested downgrade")
	}
	if !opencodeHookNeedsUpgrade(missingStderrLog) {
		t.Fatal("OpenCode hook without child stderr logging did not request upgrade")
	}
	if !opencodeHookNeedsUpgrade(openStdin) {
		t.Fatal("OpenCode hook leaving child stdin open did not request upgrade")
	}
}

func TestInstallOpenCodeHookPreservesUserAuthoredPlugin(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`export default async function customPlugin() {
  return {
    "experimental.chat.system.transform": async () => {},
  };
}
`)
	fs.Files["/work/.opencode/plugins/gascity.js"] = custom

	if err := Install(fs, "/city", "/work", []string{"opencode"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := string(fs.Files["/work/.opencode/plugins/gascity.js"]); got != string(custom) {
		t.Fatalf("user-authored OpenCode plugin was overwritten:\n%s", got)
	}
}

func TestMimoCodeHookNeedsUpgradeComparesParsedVersion(t *testing.T) {
	current := []byte(`// Gas City hooks for MiMo Code.
const GC_MIMOCODE_HOOK_VERSION = 3;
const gc = env.GC_BIN || "gc";
`)
	versionless := []byte(`// Gas City hooks for MiMo Code.
const gc = env.GC_BIN || "gc";
`)
	stale := bytes.Replace(current, []byte("GC_MIMOCODE_HOOK_VERSION = 3"), []byte("GC_MIMOCODE_HOOK_VERSION = 2"), 1)
	future := bytes.Replace(current, []byte("GC_MIMOCODE_HOOK_VERSION = 3"), []byte("GC_MIMOCODE_HOOK_VERSION = 4"), 1)

	if !mimocodeHookNeedsUpgrade(versionless) {
		t.Fatal("versionless managed MiMo Code hook did not request upgrade")
	}
	if !mimocodeHookNeedsUpgrade(stale) {
		t.Fatal("stale MiMo Code hook version did not request upgrade")
	}
	if mimocodeHookNeedsUpgrade(current) {
		t.Fatal("current MiMo Code hook version requested upgrade")
	}
	if mimocodeHookNeedsUpgrade(future) {
		t.Fatal("newer MiMo Code hook version requested downgrade")
	}
}

func TestInstallMimoCodeHookUpgradesStaleManagedPlugin(t *testing.T) {
	fs := fsys.NewFake()
	legacy := []byte(`// Gas City hooks for MiMo Code.
export default async function gascityPlugin() {
  return {};
}
`)
	fs.Files["/work/.mimocode/plugin/gascity.js"] = legacy

	if err := Install(fs, "/city", "/work", []string{"mimocode"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := string(fs.Files["/work/.mimocode/plugin/gascity.js"])
	if data == string(legacy) {
		t.Fatal("stale MiMo Code managed plugin was preserved; expected managed upgrade")
	}
	if !strings.Contains(data, "const GC_MIMOCODE_HOOK_VERSION = 3") {
		t.Errorf("upgraded MiMo Code plugin missing version marker:\n%s", data)
	}
	backup := string(fs.Files["/work/.mimocode/plugin/gascity.js.bak"])
	if backup != string(legacy) {
		t.Fatalf("legacy MiMo Code plugin backup = %q, want original legacy content", backup)
	}
}

func TestInstallMimoCodeHookPreservesUserAuthoredPlugin(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`export default async function customPlugin() {
  return {};
}
`)
	fs.Files["/work/.mimocode/plugin/gascity.js"] = custom

	if err := Install(fs, "/city", "/work", []string{"mimocode"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := string(fs.Files["/work/.mimocode/plugin/gascity.js"]); got != string(custom) {
		t.Fatalf("user-authored MiMo Code plugin was overwritten:\n%s", got)
	}
}

func TestWriteEmbeddedManagedDoesNotClobberExistingBackup(t *testing.T) {
	fs := fsys.NewFake()
	dst := "/work/.pi/extensions/gc-hooks.js"
	firstBackup := []byte("first customized hook")
	existing := []byte("second customized hook")
	fs.Files[dst] = existing
	fs.Files[dst+".bak"] = firstBackup

	if err := writeEmbeddedManaged(fs, dst, []byte("managed hook"), func([]byte) bool { return true }); err != nil {
		t.Fatalf("writeEmbeddedManaged: %v", err)
	}
	if got := string(fs.Files[dst+".bak"]); got != string(firstBackup) {
		t.Fatalf("first backup was clobbered: %q", got)
	}
	if got := string(fs.Files[dst+".bak.1"]); got != string(existing) {
		t.Fatalf("second backup = %q, want existing hook", got)
	}
}

// TestInstallCursorHookUpgradesHistoricalManagedFile pins the most recently
// released managed .cursor/hooks.json shape (#3457): bare gc commands with
// provider tool paths prepended by &&. Documents released before #3457 differ
// in the command body, so no transformation of today's document reproduces
// them; they are intentionally left un-upgraded, which makes this the only
// shape Install adopts today.
func TestInstallCursorHookUpgradesHistoricalManagedFile(t *testing.T) {
	desired, err := core.PackFS.ReadFile("overlay/per-provider/cursor/.cursor/hooks.json")
	if err != nil {
		t.Fatalf("read embedded Cursor hooks: %v", err)
	}
	variants := cursorHookLegacyVariants(desired)
	if len(variants) != 1 {
		t.Fatalf("cursorHookLegacyVariants() = %d, want exactly the most recent released shape (#3457); adopting an older released shape is a deliberate widening, not a bug fix", len(variants))
	}
	legacy := variants[0]
	if bytes.Contains(legacy, []byte("BD_BIN")) {
		t.Fatalf("legacy variant carries a BD_BIN clause no released managed hook contains:\n%s", legacy)
	}

	fs := fsys.NewFake()
	const dst = "/work/.cursor/hooks.json"
	fs.Files[dst] = legacy
	if err := Install(fs, "/city", "/work", []string{"cursor"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := string(fs.Files[dst]); !strings.Contains(got, `\"${GC_BIN:-gc}\" prime --hook`) {
		t.Fatalf("historical Cursor hook was not upgraded:\n%s", got)
	}
	if got := fs.Files[dst+".bak"]; !bytes.Equal(got, legacy) {
		t.Fatalf("historical Cursor hook backup = %q, want original managed content", got)
	}
}

// TestInstallCursorHookPreservesUnreleasedIntermediateShapes guards the
// narrowing above: documents that only ever existed mid-development are not
// managed content, so Install must leave them alone rather than silently
// overwrite whatever a user has on disk.
func TestInstallCursorHookPreservesUnreleasedIntermediateShapes(t *testing.T) {
	desired, err := core.PackFS.ReadFile("overlay/per-provider/cursor/.cursor/hooks.json")
	if err != nil {
		t.Fatalf("read embedded Cursor hooks: %v", err)
	}
	const (
		workspaceFirst = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"`
		ambientFirst   = `export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\"`
	)
	unreleased := map[string][]byte{
		"bare sessionStart with the pin clause": bytes.Replace(desired,
			[]byte(`\"${GC_BIN:-gc}\" prime --hook`), []byte(`gc prime --hook`), 1),
		"ambient-first PATH with the pin clause": bytes.ReplaceAll(desired,
			[]byte(workspaceFirst), []byte(ambientFirst)),
	}
	for name, existing := range unreleased {
		t.Run(name, func(t *testing.T) {
			if bytes.Equal(existing, desired) {
				t.Fatal("embedded Cursor hook no longer differs from this intermediate shape")
			}
			fs := fsys.NewFake()
			const dst = "/work/.cursor/hooks.json"
			fs.Files[dst] = existing
			if err := Install(fs, "/city", "/work", []string{"cursor"}); err != nil {
				t.Fatalf("Install: %v", err)
			}
			if got := fs.Files[dst]; !bytes.Equal(got, existing) {
				t.Fatalf("unreleased Cursor hook shape was overwritten:\n%s", got)
			}
		})
	}
}

func TestInstallCursorHookPreservesUserAuthoredFile(t *testing.T) {
	fs := fsys.NewFake()
	const dst = "/work/.cursor/hooks.json"
	custom := []byte(`{"version":1,"hooks":{"sessionStart":[{"command":"my-cursor-hook"}]}}`)
	fs.Files[dst] = custom

	if err := Install(fs, "/city", "/work", []string{"cursor"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := fs.Files[dst]; !bytes.Equal(got, custom) {
		t.Fatalf("user-authored Cursor hook was overwritten:\n%s", got)
	}
}

func TestInstallPiHookPreservesUserAuthoredFile(t *testing.T) {
	fs := fsys.NewFake()
	custom := []byte(`module.exports = function customPiExtension(pi) {
  pi.on("session_start", () => {});
};
`)
	fs.Files["/work/.pi/extensions/gc-hooks.js"] = custom

	if err := Install(fs, "/city", "/work", []string{"pi"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := string(fs.Files["/work/.pi/extensions/gc-hooks.js"]); got != string(custom) {
		t.Fatalf("user-authored Pi hook was overwritten:\n%s", got)
	}
}

func TestInstallMultipleProviders(t *testing.T) {
	fs := fsys.NewFake()
	// Claude writes city-level files; overlay-managed names write their
	// provider hook files into workDir.
	err := Install(fs, "/city", "/work", []string{"claude", "codex", "gemini", "copilot"})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Post stale-mirror fix: hooks/claude.json is no longer written on
	// fresh installs (only when the user explicitly uses it as the
	// source). The gc-managed .gc/settings.json is what Install produces.
	if _, ok := fs.Files["/city/.gc/settings.json"]; !ok {
		t.Error("missing claude runtime settings")
	}
	for _, rel := range []string{
		"/work/.codex/hooks.json",
		"/work/.gemini/settings.json",
		"/work/.github/hooks/gascity.json",
	} {
		if _, ok := fs.Files[rel]; !ok {
			t.Errorf("expected overlay-managed provider file %s via Install", rel)
		}
	}
}

func TestInstallCodexWritesCanonicalJSON(t *testing.T) {
	fs := fsys.NewFake()

	if err := Install(fs, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	data := fs.Files["/work/.codex/hooks.json"]
	if bytes.Contains(data, []byte(`\u0026`)) {
		t.Fatalf("codex hook escaped command operator:\n%s", data)
	}
	if !bytes.Contains(data, []byte(` && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart \"${GC_BIN:-gc}\" --city '/city' prime`)) {
		t.Fatalf("codex hook missing literal command operator:\n%s", data)
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		t.Fatalf("codex hook missing trailing newline:\n%s", data)
	}
}

func TestInstallIdempotent(t *testing.T) {
	fs := fsys.NewFake()
	// Pre-populate with a legacy hook file that carries a custom key. Under
	// the current contract this is treated as the chosen source and merged
	// against the embedded base so future default hooks land for users who
	// stayed on hooks/claude.json.
	fs.Files["/city/hooks/claude.json"] = []byte(`{"custom": true}`)

	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	hookData := string(fs.Files["/city/hooks/claude.json"])
	runtimeData := string(fs.Files["/city/.gc/settings.json"])
	if !strings.Contains(hookData, `"custom": true`) {
		t.Errorf("merge must preserve user-authored custom key in hook file:\n%s", hookData)
	}
	if !strings.Contains(hookData, "SessionStart") {
		t.Errorf("merge must pull embedded default hooks into hook file:\n%s", hookData)
	}
	if hookData != runtimeData {
		t.Error("runtime settings must mirror merged hook settings")
	}

	// A second Install must be a true no-op: bytes already match the merged
	// result, so writeClaudeSettings short-circuits.
	if err := Install(fs, "/city", "/work", []string{"claude"}); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	if got := string(fs.Files["/city/hooks/claude.json"]); got != hookData {
		t.Errorf("second Install changed hook file bytes:\n  before: %q\n  after:  %q", hookData, got)
	}
	if got := string(fs.Files["/city/.gc/settings.json"]); got != runtimeData {
		t.Errorf("second Install changed runtime file bytes:\n  before: %q\n  after:  %q", runtimeData, got)
	}
}

func TestInstallUnknownProvider(t *testing.T) {
	fs := fsys.NewFake()
	err := Install(fs, "/city", "/work", []string{"bogus"})
	if err == nil {
		t.Fatal("Install should reject unknown provider")
	}
	if !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("error should mention unsupported: %v", err)
	}
}

// TestSupportsHooksSyncWithProviderSpec verifies that the hooks supported list
// stays in sync with ProviderSpec.SupportsHooks across all builtin providers.
func TestSupportsHooksSyncWithProviderSpec(t *testing.T) {
	sup := make(map[string]bool, len(SupportedProviders()))
	for _, p := range SupportedProviders() {
		sup[p] = true
	}

	providers := config.BuiltinProviders()
	for name, spec := range providers {
		supports := spec.SupportsHooks != nil && *spec.SupportsHooks
		if supports && !sup[name] {
			t.Errorf("provider %q has SupportsHooks=true but is not in hooks.SupportedProviders()", name)
		}
		if !supports && sup[name] {
			t.Errorf("provider %q is in hooks.SupportedProviders() but has SupportsHooks=false", name)
		}
	}
	// Reverse check: every supported provider must be a known builtin.
	for _, p := range SupportedProviders() {
		if _, ok := providers[p]; !ok {
			t.Errorf("hooks.SupportedProviders() contains %q which is not a builtin provider", p)
		}
	}
}

func TestInstallEmpty(t *testing.T) {
	fs := fsys.NewFake()
	err := Install(fs, "/city", "/work", nil)
	if err != nil {
		t.Fatalf("Install(nil): %v", err)
	}
	if len(fs.Files) != 0 {
		t.Errorf("Install(nil) should not write files; got %v", fs.Files)
	}
}
