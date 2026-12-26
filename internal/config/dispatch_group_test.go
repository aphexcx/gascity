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

[[agent]]
name = "worker-b"
dir = "rig"

[[agent]]
name = "worker-c"
dir = "rig"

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
