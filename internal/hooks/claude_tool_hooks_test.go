package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/overlay"
)

// toolHookLine is gc's tool hook as earlier installs wrote it into settings files.
const toolHookLine = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && if [ "${GC_TOOL_CONTEXT:-}" = 1 ]; then for f in "${GC_CITY_PATH:-}/.gc/tool-context/${GC_SESSION_ID:-}@"*.ready; do if [ -f "$f" ]; then exec "${GC_BIN:-gc}" nudge drain --tool-hook; fi; done; fi; exit 0`

var toolHookEvents = []string{"PostToolUse", "PostToolUseFailure", "Stop"}

func hookEntryOf(matcher string, commands ...string) map[string]any {
	var list []any
	for _, command := range commands {
		hook := map[string]any{"type": "command", "command": command}
		if command == toolHookLine {
			hook["timeout"] = 15
		}
		list = append(list, hook)
	}
	return map[string]any{"matcher": matcher, "hooks": list}
}

// settingsWithToolEntries is the template with these entries for each of the
// events that gc's tool hooks use, and nothing else for them.
func settingsWithToolEntries(t *testing.T, entries ...map[string]any) []byte {
	t.Helper()
	data, err := readEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	for _, event := range toolHookEvents {
		var list []any
		for _, entry := range entries {
			list = append(list, entry)
		}
		root["hooks"].(map[string]any)[event] = list
	}
	data, err = json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// toolEventCommands lists the commands for one of the events, in their order.
func toolEventCommands(t *testing.T, settings []byte, event string) string {
	t.Helper()
	var commands []string
	for _, line := range claudeHookLines(t, settings) {
		if line.Event == event {
			commands = append(commands, strings.Replace(line.Command, toolHookLine, "GC", 1))
		}
	}
	return strings.Join(commands, " | ")
}

// TestInstallClaudeLeavesNoToolHooks: a shell after every tool call is a price for
// nothing while no session of the city takes messages there. So an install leaves
// gc's three hooks out, and takes out those of an earlier one. What a person has
// for the same events stays.
func TestInstallClaudeLeavesNoToolHooks(t *testing.T) {
	const runtimePath, hookPath, cityPath = "/city/.gc/settings.json", "/city/hooks/claude.json", "/city/.claude/settings.json"
	gc := hookEntryOf(".*", toolHookLine)
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		want  string
	}{
		{"a fresh city", nil, ""},
		{"after an install that wrote them", map[string][]byte{runtimePath: settingsWithToolEntries(t, gc)}, ""},
		{"in the older hook file too", map[string][]byte{runtimePath: settingsWithToolEntries(t, gc), hookPath: settingsWithToolEntries(t, gc)}, ""},
		{"beside a person's own", map[string][]byte{runtimePath: settingsWithToolEntries(t, hookEntryOf("Bash", "mine"), gc)}, "mine"},
		{"a person's own in gc's entry", map[string][]byte{runtimePath: settingsWithToolEntries(t, hookEntryOf(".*", "before", toolHookLine, "after"))}, "before | after"},
		{"a person's own with gc's matcher", map[string][]byte{cityPath: []byte(`{"hooks":{"PostToolUse":[{"matcher":".*","hooks":[{"type":"command","command":"mine"}]}],"PostToolUseFailure":[{"matcher":".*","hooks":[{"type":"command","command":"mine"}]}],"Stop":[{"matcher":".*","hooks":[{"type":"command","command":"mine"}]}]}}`)}, "mine"},
		{"a person's copy that differs", map[string][]byte{runtimePath: settingsWithToolEntries(t, hookEntryOf(".*", toolHookLine+" # mine"))}, "GC # mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			for path, data := range tc.files {
				fs.Files[path] = bytes.Clone(data)
			}
			if err := Install(fs, "/city", "/city", []string{"claude"}); err != nil {
				t.Fatal(err)
			}
			first := bytes.Clone(fs.Files[runtimePath])
			for path, data := range fs.Files {
				if path == cityPath {
					if !bytes.Equal(data, tc.files[path]) {
						t.Errorf("%s is the person's file and was written", path)
					}
					continue
				}
				for _, event := range toolHookEvents {
					if got := toolEventCommands(t, data, event); got != tc.want {
						t.Errorf("%s: %s runs %q, want %q", path, event, got, tc.want)
					}
				}
			}
			if err := Install(fs, "/city", "/city", []string{"claude"}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(fs.Files[runtimePath], first) {
				t.Errorf("a second install changed the settings again:\n%s", fs.Files[runtimePath])
			}
		})
	}
}

// TestInstallClaudeKeepsAlteredToolHooks: an entry is gc's own only as gc writes it.
// Whoever gives it another matcher, another timeout or a field more has made it
// theirs, and keeps it as they wrote it, in every file the settings come from and
// whether or not the city asks for gc's own.
func TestInstallClaudeKeepsAlteredToolHooks(t *testing.T) {
	const runtimePath, hookPath, cityPath = "/city/.gc/settings.json", "/city/hooks/claude.json", "/city/.claude/settings.json"
	gc := func() map[string]any { return hookEntryOf(".*", toolHookLine) }
	altered := func(alter func(entry, hook map[string]any)) map[string]any {
		entry := gc()
		alter(entry, entry["hooks"].([]any)[0].(map[string]any))
		return entry
	}
	// What a file holds for each of the events, as JSON has it.
	entriesIn := func(t *testing.T, settings []byte, event string) []any {
		t.Helper()
		var root struct {
			Hooks map[string][]any `json:"hooks"`
		}
		if err := json.Unmarshal(settings, &root); err != nil {
			t.Fatal(err)
		}
		return root.Hooks[event]
	}
	for name, tc := range map[string]struct{ have, keep []map[string]any }{
		"another matcher and another timeout": {
			have: []map[string]any{altered(func(entry, hook map[string]any) { entry["matcher"], hook["timeout"] = "Bash", 45 })},
		},
		"another matcher":             {have: []map[string]any{altered(func(entry, _ map[string]any) { entry["matcher"] = "Bash" })}},
		"no matcher":                  {have: []map[string]any{altered(func(entry, _ map[string]any) { delete(entry, "matcher") })}},
		"another timeout":             {have: []map[string]any{altered(func(_, hook map[string]any) { hook["timeout"] = 45 })}},
		"no timeout":                  {have: []map[string]any{altered(func(_, hook map[string]any) { delete(hook, "timeout") })}},
		"a field more in the hook":    {have: []map[string]any{altered(func(_, hook map[string]any) { hook["statusMessage"] = "mine" })}},
		"a field more in the entry":   {have: []map[string]any{altered(func(entry, _ map[string]any) { entry["description"] = "mine" })}},
		"a command beside it":         {have: []map[string]any{hookEntryOf("Bash", "before", toolHookLine, "after")}},
		"gc's own beside it":          {have: []map[string]any{altered(func(entry, _ map[string]any) { entry["matcher"] = "Bash" }), gc()}, keep: []map[string]any{altered(func(entry, _ map[string]any) { entry["matcher"] = "Bash" })}},
		"a command in gc's own entry": {have: []map[string]any{hookEntryOf(".*", "before", toolHookLine, "after")}, keep: []map[string]any{hookEntryOf(".*", "before", "after")}},
	} {
		if tc.keep == nil {
			tc.keep = tc.have
		}
		// In the form in which gc writes a file, so that a second install has no
		// reason to write it again.
		settings, err := overlay.CanonicalJSON(settingsWithToolEntries(t, tc.have...))
		if err != nil {
			t.Fatal(err)
		}
		for source, files := range map[string][]string{
			"the older hook file alone": {hookPath},
			"both of gc's files":        {hookPath, runtimePath},
			"the settings gc wrote":     {runtimePath},
			"the city's own settings":   {cityPath},
		} {
			for _, options := range [][]Option{nil, {ClaudeToolHooks}} {
				t.Run(fmt.Sprintf("%s/%s/asked for: %t", name, source, options != nil), func(t *testing.T) {
					keep := tc.keep
					if options != nil {
						keep = append(slices.Clone(keep), gc())
					}
					want := settingsWithToolEntries(t, keep...)
					fs := fsys.NewFake()
					for _, path := range files {
						fs.Files[path] = bytes.Clone(settings)
					}
					var first map[string][]byte
					for range 2 {
						if err := Install(fs, "/city", "/city", []string{"claude"}, options...); err != nil {
							t.Fatal(err)
						}
						if first == nil {
							first = map[string][]byte{}
							for path, data := range fs.Files {
								first[path] = bytes.Clone(data)
							}
						}
					}
					if _, written := fs.Files[runtimePath]; !written {
						t.Fatal("the install wrote no settings")
					}
					for path, data := range fs.Files {
						if !bytes.Equal(data, first[path]) {
							t.Errorf("%s: a second install changed it again:\n%s", path, data)
						}
						if path == cityPath {
							if !bytes.Equal(data, settings) {
								t.Errorf("%s is the person's file and was written", path)
							}
							continue
						}
						for _, event := range toolHookEvents {
							if got, want := entriesIn(t, data, event), entriesIn(t, want, event); !reflect.DeepEqual(got, want) {
								t.Errorf("%s: %s has\n%v\nwant\n%v", path, event, got, want)
							}
						}
					}
				})
			}
		}
	}
}
