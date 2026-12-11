package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestLaneGroupParseTOML(t *testing.T) {
	t.Run("no lane_group keeps zero slice and no warnings", func(t *testing.T) {
		cfg, err := Parse([]byte("[workspace]\nname = \"plain-city\"\n"))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		if len(cfg.LaneGroups) != 0 {
			t.Fatalf("LaneGroups = %#v, want empty", cfg.LaneGroups)
		}
		if _, ok := FindLaneGroup(cfg, "builders", ""); ok {
			t.Fatalf("FindLaneGroup(builders) = true, want false when no groups declared")
		}
		if warnings := ValidateDispatchConfig(cfg, "city.toml"); len(warnings) != 0 {
			t.Fatalf("ValidateDispatchConfig() = %v, want no warnings", warnings)
		}
	})

	t.Run("parses ordered lane_group list and resolves exact and rig-scoped names", func(t *testing.T) {
		raw := `[workspace]
name = "group-city"

[[agent]]
name = "worker-a"
dir = "rig"
max_active_sessions = 1

[[agent]]
name = "worker-b"
dir = "rig"
max_active_sessions = 1

[[agent]]
name = "worker-c"
dir = "rig"
max_active_sessions = 1

[[lane_group]]
name = "builders"
lanes = ["rig/worker-a", "rig/worker-b", "rig/worker-c"]

[[lane_group]]
name = "rig/reviewers"
lanes = ["rig/worker-b", "rig/worker-c"]
`
		cfg, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		want := []LaneGroup{
			{Name: "builders", Lanes: []string{"rig/worker-a", "rig/worker-b", "rig/worker-c"}},
			{Name: "rig/reviewers", Lanes: []string{"rig/worker-b", "rig/worker-c"}},
		}
		if !reflect.DeepEqual(cfg.LaneGroups, want) {
			t.Fatalf("LaneGroups = %#v, want %#v", cfg.LaneGroups, want)
		}

		g, ok := FindLaneGroup(cfg, "builders", "")
		if !ok || !reflect.DeepEqual(g, want[0]) {
			t.Fatalf("FindLaneGroup(builders) = (%#v, %v), want (%#v, true)", g, ok, want[0])
		}
		g2, ok := FindLaneGroup(cfg, "reviewers", "rig")
		if !ok || !reflect.DeepEqual(g2, want[1]) {
			t.Fatalf("FindLaneGroup(reviewers, rig) = (%#v, %v), want (%#v, true)", g2, ok, want[1])
		}
		g3, ok := FindLaneGroup(cfg, "rig/reviewers", "")
		if !ok || !reflect.DeepEqual(g3, want[1]) {
			t.Fatalf("FindLaneGroup(rig/reviewers) = (%#v, %v), want (%#v, true)", g3, ok, want[1])
		}
		if _, ok := FindLaneGroup(cfg, "unknown", ""); ok {
			t.Fatalf("FindLaneGroup(unknown) = true, want false")
		}
		if warnings := ValidateDispatchConfig(cfg, "city.toml"); len(warnings) != 0 {
			t.Fatalf("ValidateDispatchConfig() = %v, want no warnings", warnings)
		}
	})

	t.Run("load city with lane_group succeeds without undecoded key errors", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "city.toml")
		raw := "[workspace]\nname = \"group-load\"\n\n[[lane_group]]\nname = \"builders\"\nlanes = [\"rig/worker-a\", \"rig/worker-b\"]\n"
		if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(fsys.OSFS{}, path)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.LaneGroups) != 1 || cfg.LaneGroups[0].Name != "builders" {
			t.Fatalf("Load() LaneGroups = %#v, want 1 builders group", cfg.LaneGroups)
		}
	})

	t.Run("validation warns on invalid lane_group definitions", func(t *testing.T) {
		raw := `[workspace]
name = "warn-city"

[[agent]]
name = "worker-a"
dir = "rig"

[[lane_group]]
name = ""
lanes = ["rig/worker-a"]

[[lane_group]]
name = "dup"
lanes = ["rig/worker-a"]

[[lane_group]]
name = "dup"
lanes = ["rig/worker-a"]

[[lane_group]]
name = "empty-lanes"
lanes = []

[[lane_group]]
name = "blank-entry"
lanes = ["rig/worker-a", "  "]

[[lane_group]]
name = "rig/worker-a"
lanes = ["rig/worker-a"]
`
		cfg, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		warnings := strings.Join(ValidateDispatchConfig(cfg, "city.toml"), "\n")
		for _, wantSub := range []string{"name is required", "duplicate", "empty-lanes", "blank-entry", "collides with configured agent"} {
			if !strings.Contains(warnings, wantSub) {
				t.Errorf("ValidateDispatchConfig() warnings missing %q:\n%s", wantSub, warnings)
			}
		}
	})
}

func TestT5Codex10IncludedLaneGroupsMerged(t *testing.T) {
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "city.toml")
	incPath := filepath.Join(dir, "lanes.toml")
	extraPath := filepath.Join(dir, "extra.toml")

	rootTOML := `include = ["lanes.toml"]

[workspace]
name = "group-inc"

[[agent]]
name = "worker-a"
max_active_sessions = 1

[[agent]]
name = "worker-b"
max_active_sessions = 1

[[lane_group]]
name = "root-group"
lanes = ["worker-a"]
`
	incTOML := `[[lane_group]]
name = "inc-group"
lanes = ["worker-a", "worker-b"]
`
	extraTOML := `[[lane_group]]
name = "extra-group"
lanes = ["worker-b"]
`
	if err := os.WriteFile(rootPath, []byte(rootTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(incPath, []byte(incTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraPath, []byte(extraTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := LoadWithIncludes(fsys.OSFS{}, rootPath, extraPath)
	if err != nil {
		t.Fatalf("LoadWithIncludes() error = %v", err)
	}
	want := []LaneGroup{
		{Name: "root-group", Lanes: []string{"worker-a"}},
		{Name: "inc-group", Lanes: []string{"worker-a", "worker-b"}},
		{Name: "extra-group", Lanes: []string{"worker-b"}},
	}
	if !reflect.DeepEqual(cfg.LaneGroups, want) {
		t.Fatalf("LoadWithIncludes() LaneGroups = %#v, want %#v", cfg.LaneGroups, want)
	}
}

func TestT5Codex11Opus8LoadWithIncludesValidatesLaneGroups(t *testing.T) {
	t.Run("surfaces all lane group warnings through LoadWithIncludes", func(t *testing.T) {
		dir := t.TempDir()
		rootPath := filepath.Join(dir, "city.toml")
		raw := `[workspace]
name = "group-warn"

[[agent]]
name = "worker-a"
dir = "rig"
max_active_sessions = 1

[[agent]]
name = "worker-susp"
dir = "rig"
max_active_sessions = 1
suspended = true

[[agent]]
name = "pool-a"
dir = "rig"
max_active_sessions = 3

[[lane_group]]
name = "dup"
lanes = ["rig/worker-a"]

[[lane_group]]
name = "dup"
lanes = ["rig/worker-a"]

[[lane_group]]
name = "rig/worker-a"
lanes = ["rig/worker-a"]

[[lane_group]]
name = "problems"
lanes = ["rig/worker-a", "rig/worker-a", "rig/missing", "rig/pool-a", "rig/worker-susp"]
`
		if err := os.WriteFile(rootPath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		_, prov, err := LoadWithIncludes(fsys.OSFS{}, rootPath)
		if err != nil {
			t.Fatalf("LoadWithIncludes() error = %v", err)
		}
		joined := strings.Join(prov.Warnings, "\n")
		for _, want := range []string{
			"duplicate lane group name",
			"collides with configured agent",
			"duplicate lane",
			"unknown lane",
			"pool",
			"suspended",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("LoadWithIncludes() prov.Warnings missing %q; got:\n%s", want, joined)
			}
		}
	})

	t.Run("plain city with no dispatch or lane groups emits zero dispatch warnings", func(t *testing.T) {
		dir := t.TempDir()
		rootPath := filepath.Join(dir, "city.toml")
		raw := "[workspace]\nname = \"clean\"\n\n[[agent]]\nname = \"worker-a\"\nmax_active_sessions = 1\n"
		if err := os.WriteFile(rootPath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		_, prov, err := LoadWithIncludes(fsys.OSFS{}, rootPath)
		if err != nil {
			t.Fatalf("LoadWithIncludes() error = %v", err)
		}
		for _, w := range prov.Warnings {
			if strings.Contains(w, "dispatch") || strings.Contains(w, "lane_group") {
				t.Errorf("unexpected dispatch/lane_group warning on clean city: %s", w)
			}
		}
	})
}
