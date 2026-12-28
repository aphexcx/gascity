package hooks

import (
	"bytes"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

// TestInstallClaudeWithToolHooks: asked for, gc's three hooks stand beside whatever
// a person has, once, however often the install runs. Without the question they go
// again and leave the file as it was.
func TestInstallClaudeWithToolHooks(t *testing.T) {
	const runtimePath = "/city/.gc/settings.json"
	install := func(fs *fsys.Fake, options ...Option) []byte {
		t.Helper()
		if err := Install(fs, "/city", "/city", []string{"claude"}, options...); err != nil {
			t.Fatal(err)
		}
		return bytes.Clone(fs.Files[runtimePath])
	}
	mine := hookEntryOf(".*", "mine")
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		want  string
	}{
		{"a fresh city", nil, "GC"},
		{"beside a person's own with the same matcher", map[string][]byte{runtimePath: settingsWithToolEntries(t, mine)}, "mine | GC"},
		{"beside the city's own settings file", map[string][]byte{"/city/.claude/settings.json": settingsWithToolEntries(t, mine)}, "mine | GC"},
		{"beside the older hook file", map[string][]byte{"/city/hooks/claude.json": settingsWithToolEntries(t, mine)}, "mine | GC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			for path, data := range tc.files {
				fs.Files[path] = bytes.Clone(data)
			}
			without := install(fs)
			with := install(fs, ClaudeToolHooks)
			for _, event := range toolHookEvents {
				if got := toolEventCommands(t, with, event); got != tc.want {
					t.Errorf("%s runs %q, want %q", event, got, tc.want)
				}
			}
			for range 2 {
				if again := install(fs, ClaudeToolHooks); !bytes.Equal(again, with) {
					t.Errorf("another install changed the settings:\n%s", again)
				}
			}
			if back := install(fs); !bytes.Equal(back, without) {
				t.Errorf("the way back left\n%s\nwant\n%s", back, without)
			}
		})
	}
}
