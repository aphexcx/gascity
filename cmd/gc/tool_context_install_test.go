package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestConfigurationDecidesAboutToolHooks: the settings file is one for the city, and
// the start of a session and the setup of the city write the same into it.
func TestConfigurationDecidesAboutToolHooks(t *testing.T) {
	city := t.TempDir()
	lines := func() int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(city, ".gc", "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "nudge drain --tool-hook")
	}
	for _, setting := range []string{"", "1", "0"} {
		want := 0
		if setting == "1" {
			want = 3
		}
		toml := "[workspace]\nname = \"made-up\"\n\n[workspace.env]\n" + runtime.ToolContextEnv + " = \"" + setting + "\"\n"
		if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte(toml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &config.City{Workspace: config.Workspace{Env: map[string]string{runtime.ToolContextEnv: setting}}}
		if _, err := ensureClaudeSettingsArgs(nil, city, cfg, "claude", io.Discard); err != nil {
			t.Fatal(err)
		}
		if got := lines(); got != want {
			t.Errorf("setting %q: a session's start left %d tool hooks, want %d", setting, got, want)
		}
		if code := installClaudeHooks(fsys.OSFS{}, city, io.Discard); code != 0 {
			t.Fatalf("installClaudeHooks = %d", code)
		}
		if got := lines(); got != want {
			t.Errorf("setting %q: the city's setup left %d tool hooks, want %d", setting, got, want)
		}
	}
}
