package hooks

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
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
