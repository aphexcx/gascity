package config

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestHookTextConfigLoadAcceptsKnownValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
		want string
	}{
		{
			name: "absent",
			toml: "[workspace]\nname = \"test\"\n",
			want: "",
		},
		{
			name: "always",
			toml: "[workspace]\nname = \"test\"\n\n[agent_defaults]\nhook_text = \"always\"\n",
			want: HookTextAlways,
		},
		{
			name: "new",
			toml: "[workspace]\nname = \"test\"\n\n[agent_defaults]\nhook_text = \"new\"\n",
			want: HookTextNew,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			fs.Files["/city/city.toml"] = []byte(tc.toml)
			cfg, prov, err := LoadWithIncludes(fs, "/city/city.toml")
			if err != nil {
				t.Fatalf("LoadWithIncludes(%s): %v", tc.name, err)
			}
			if cfg.AgentDefaults.HookText != tc.want {
				t.Fatalf("AgentDefaults.HookText = %q, want %q", cfg.AgentDefaults.HookText, tc.want)
			}
			for _, w := range prov.Warnings {
				if strings.Contains(w, "hook_text") {
					t.Errorf("unexpected warning for hook_text: %q", w)
				}
			}
		})
	}
}

func TestHookTextConfigParseRejectsInvalidValue(t *testing.T) {
	_, err := Parse([]byte(`
[workspace]
name = "test"

[agent_defaults]
hook_text = "sometimes"
`))
	if err == nil {
		t.Fatal("Parse accepted invalid agent_defaults.hook_text value")
	}

	fs := fsys.NewFake()
	fs.Files["/city/city.toml"] = []byte("[workspace]\nname = \"test\"\n\n[agent_defaults]\nhook_text = \"sometimes\"\n")
	if _, _, err := LoadWithIncludes(fs, "/city/city.toml"); err == nil {
		t.Fatal("LoadWithIncludes accepted invalid agent_defaults.hook_text value")
	}
}

// TestHookTextInPackAgentDefaultsIsRefused verifies that hook_text is a city
// key only: a pack's agent_defaults never reach the prompt hooks, so a pack
// that sets it, the city's own pack.toml or an imported pack, is refused at
// load with a word naming city.toml.
func TestHookTextInPackAgentDefaultsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		value    string
		imported bool
	}{
		{name: "city_pack_new", value: "new"},
		{name: "city_pack_out_of_range", value: "sometimes"},
		{name: "imported_pack_new", value: "new", imported: true},
		{name: "imported_pack_out_of_range", value: "sometimes", imported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewFake()
			packBody := "[pack]\nname = \"test\"\nschema = 2\n\n[agent_defaults]\nhook_text = \"" + tc.value + "\"\n"
			if tc.imported {
				fs.Files["/city/city.toml"] = []byte("[workspace]\nname = \"test\"\n\n[imports.local]\nsource = \"packs/local\"\n")
				fs.Files["/city/packs/local/pack.toml"] = []byte(strings.Replace(packBody, "name = \"test\"", "name = \"local\"", 1))
			} else {
				fs.Files["/city/city.toml"] = []byte("[workspace]\nname = \"test\"\n")
				fs.Files["/city/pack.toml"] = []byte(packBody)
			}
			_, _, err := LoadWithIncludes(fs, "/city/city.toml")
			if err == nil {
				t.Fatalf("LoadWithIncludes accepted [agent_defaults].hook_text = %q in a pack", tc.value)
			}
			if want := "[agent_defaults].hook_text is only valid in city.toml"; !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want it to contain %q", err, want)
			}
		})
	}

	t.Run("city_key_beside_a_pack_still_loads", func(t *testing.T) {
		fs := fsys.NewFake()
		fs.Files["/city/city.toml"] = []byte("[workspace]\nname = \"test\"\n\n[agent_defaults]\nhook_text = \"new\"\n")
		fs.Files["/city/pack.toml"] = []byte("[pack]\nname = \"test\"\nschema = 2\n\n[agent_defaults]\nprovider = \"claude\"\n")
		cfg, _, err := LoadWithIncludes(fs, "/city/city.toml")
		if err != nil {
			t.Fatalf("LoadWithIncludes: %v", err)
		}
		if cfg.AgentDefaults.HookText != HookTextNew {
			t.Fatalf("AgentDefaults.HookText = %q, want %q", cfg.AgentDefaults.HookText, HookTextNew)
		}
	})
}

func TestResolveHookTextValuesAndEnvOverride(t *testing.T) {
	for _, tc := range []struct {
		name        string
		configured  string
		envOverride string
		wantMode    string
		wantEnabled bool
	}{
		{"default_absent", "", "", HookTextAlways, false},
		{"explicit_always", "always", "", HookTextAlways, false},
		{"explicit_new", "new", "", HookTextNew, true},
		{"trimmed_case_insensitive_new", " NEW ", "", HookTextNew, true},
		{"env_always_forces_off", "new", "always", HookTextAlways, false},
		{"env_always_case_and_space_forces_off", "new", " ALWAYS ", HookTextAlways, false},
		{"env_new_enables_when_absent", "", "new", HookTextNew, true},
		{"env_new_enables_when_always", "always", "new", HookTextNew, true},
		{"env_new_case_and_space_enables", "", " NEW ", HookTextNew, true},
		{"env_new_keeps_configured_new", "new", "new", HookTextNew, true},
		{"env_unknown_keeps_configured_new", "new", "bogus", HookTextNew, true},
		{"env_unknown_keeps_absent_off", "", "bogus", HookTextAlways, false},
		{"env_unknown_keeps_always_off", "always", "bogus", HookTextAlways, false},
		{"unknown_config_falls_back_to_always", "bogus", "", HookTextAlways, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveHookText(tc.configured, tc.envOverride); got != tc.wantMode {
				t.Errorf("ResolveHookText(%q, %q) = %q, want %q", tc.configured, tc.envOverride, got, tc.wantMode)
			}
			if got := HookTextEnabled(tc.configured, tc.envOverride); got != tc.wantEnabled {
				t.Errorf("HookTextEnabled(%q, %q) = %v, want %v", tc.configured, tc.envOverride, got, tc.wantEnabled)
			}
		})
	}
}

func TestHookTextMergeAndAliasFolding(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/city/city.toml"] = []byte(`
include = ["a.toml", "b.toml"]

[workspace]
name = "test"
`)
	fs.Files["/city/a.toml"] = []byte("[agent_defaults]\nhook_text = \"always\"\n")
	fs.Files["/city/b.toml"] = []byte("[agent_defaults]\nhook_text = \"new\"\n")
	cfg, prov, err := LoadWithIncludes(fs, "/city/city.toml")
	if err != nil {
		t.Fatalf("LoadWithIncludes: %v", err)
	}
	if cfg.AgentDefaults.HookText != HookTextNew {
		t.Fatalf("merged HookText = %q, want %q", cfg.AgentDefaults.HookText, HookTextNew)
	}
	foundWarn := false
	for _, w := range prov.Warnings {
		if strings.Contains(w, "agent_defaults.hook_text redefined by") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Errorf("expected redefinition warning, got %v", prov.Warnings)
	}

	// Legacy [agents] alias folds into [agent_defaults] when canonical key absent,
	// and canonical [agent_defaults] wins when both are set.
	cfgAlias, err := Parse([]byte("[agents]\nhook_text = \"new\"\n"))
	if err != nil {
		t.Fatalf("Parse alias: %v", err)
	}
	if cfgAlias.AgentDefaults.HookText != HookTextNew {
		t.Fatalf("alias HookText = %q, want %q", cfgAlias.AgentDefaults.HookText, HookTextNew)
	}

	cfgBoth, err := Parse([]byte("[agent_defaults]\nhook_text = \"always\"\n[agents]\nhook_text = \"new\"\n"))
	if err != nil {
		t.Fatalf("Parse both: %v", err)
	}
	if cfgBoth.AgentDefaults.HookText != HookTextAlways {
		t.Fatalf("canonical HookText = %q, want %q", cfgBoth.AgentDefaults.HookText, HookTextAlways)
	}
}
