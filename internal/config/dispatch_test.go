package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
)

func TestDispatchConfigDefaults(t *testing.T) {
	var dc DispatchConfig
	if dc.ConfirmEnabled() {
		t.Fatal("ConfirmEnabled() = true on zero value, want false")
	}
	if got := dc.ClaimBoundDuration(); got != 3*time.Minute {
		t.Fatalf("ClaimBoundDuration() = %v, want 3m", got)
	}
	if got := dc.QueueBoundDuration(); got != 30*time.Minute {
		t.Fatalf("QueueBoundDuration() = %v, want 30m", got)
	}
}

func TestDispatchConfigParseTOML(t *testing.T) {
	tests := []struct {
		name           string
		toml           string
		wantEnabled    bool
		wantClaimBound time.Duration
		wantQueueBound time.Duration
		wantWarnSubstr string
	}{
		{
			name:           "absent table defaults off",
			toml:           "[workspace]\nname = \"city-a\"\n",
			wantEnabled:    false,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
		},
		{
			name:           "confirm on with default bounds",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nconfirm = \"on\"\n",
			wantEnabled:    true,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
		},
		{
			name:           "confirm off explicitly",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nconfirm = \"off\"\n",
			wantEnabled:    false,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
		},
		{
			name:           "custom bounds",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nconfirm = \"on\"\nclaim_bound = \"2m\"\nqueue_bound = \"45m\"\n",
			wantEnabled:    true,
			wantClaimBound: 2 * time.Minute,
			wantQueueBound: 45 * time.Minute,
		},
		{
			name:           "invalid confirm stays off and warns",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nconfirm = \"maybe\"\n",
			wantEnabled:    false,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
			wantWarnSubstr: "confirm",
		},
		{
			name:           "invalid claim_bound falls back and warns",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nclaim_bound = \"not-a-dur\"\n",
			wantEnabled:    false,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
			wantWarnSubstr: "claim_bound",
		},
		{
			name:           "non-positive queue_bound falls back and warns",
			toml:           "[workspace]\nname = \"city-a\"\n\n[dispatch]\nqueue_bound = \"0s\"\n",
			wantEnabled:    false,
			wantClaimBound: 3 * time.Minute,
			wantQueueBound: 30 * time.Minute,
			wantWarnSubstr: "queue_bound",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.toml))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if got := cfg.Dispatch.ConfirmEnabled(); got != tc.wantEnabled {
				t.Errorf("ConfirmEnabled() = %v, want %v", got, tc.wantEnabled)
			}
			if got := cfg.Dispatch.ClaimBoundDuration(); got != tc.wantClaimBound {
				t.Errorf("ClaimBoundDuration() = %v, want %v", got, tc.wantClaimBound)
			}
			if got := cfg.Dispatch.QueueBoundDuration(); got != tc.wantQueueBound {
				t.Errorf("QueueBoundDuration() = %v, want %v", got, tc.wantQueueBound)
			}
			warnings := ValidateDispatchConfig(cfg, "city.toml")
			if tc.wantWarnSubstr == "" {
				if len(warnings) != 0 {
					t.Errorf("ValidateDispatchConfig() = %v, want no warnings", warnings)
				}
			} else {
				joined := strings.Join(warnings, "\n")
				if !strings.Contains(joined, tc.wantWarnSubstr) {
					t.Errorf("ValidateDispatchConfig() = %q, want substring %q", joined, tc.wantWarnSubstr)
				}
			}
		})
	}
}

func TestDispatchConfigLoadCityDefaultOff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "city.toml")
	if err := os.WriteFile(path, []byte("[workspace]\nname = \"default-city\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(fsys.OSFS{}, path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Dispatch.ConfirmEnabled() {
		t.Fatal("ConfirmEnabled() = true when [dispatch] omitted, want false")
	}
	if got := cfg.Dispatch.ClaimBoundDuration(); got != DefaultDispatchClaimBound {
		t.Fatalf("ClaimBoundDuration() = %v, want %v", got, DefaultDispatchClaimBound)
	}
	if got := cfg.Dispatch.QueueBoundDuration(); got != DefaultDispatchQueueBound {
		t.Fatalf("QueueBoundDuration() = %v, want %v", got, DefaultDispatchQueueBound)
	}
}

func TestT1Opus5T5Opus1DispatchAndLaneGroupsOmittedFromJSONWhenUnconfigured(t *testing.T) {
	cfg, err := Parse([]byte("[workspace]\nname = \"plain-city\"\n"))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if val, ok := m["Dispatch"]; ok {
		t.Errorf("JSON output unexpectedly contains Dispatch key when unconfigured: %v", val)
	}
	if val, ok := m["LaneGroups"]; ok {
		t.Errorf("JSON output unexpectedly contains LaneGroups key when unconfigured: %v", val)
	}

	// Configured values must still marshal cleanly.
	cfg2, err := Parse([]byte("[workspace]\nname = \"on-city\"\n[dispatch]\nconfirm = \"on\"\n[[lane_group]]\nname = \"builders\"\nlanes = [\"worker-a\"]\n"))
	if err != nil {
		t.Fatalf("Parse(configured) error = %v", err)
	}
	raw2, err := json.Marshal(cfg2)
	if err != nil {
		t.Fatalf("json.Marshal(configured) error = %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(raw2, &m2); err != nil {
		t.Fatalf("json.Unmarshal(configured) error = %v", err)
	}
	if _, ok := m2["Dispatch"]; !ok {
		t.Errorf("JSON output missing Dispatch key when configured")
	}
	if _, ok := m2["LaneGroups"]; !ok {
		t.Errorf("JSON output missing LaneGroups key when configured")
	}
}

func TestT1Codex5IncludedDispatchConfigMerged(t *testing.T) {
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "city.toml")
	fragPath := filepath.Join(dir, "dispatch.toml")
	overridePath := filepath.Join(dir, "bounds.toml")

	rootTOML := "include = [\"dispatch.toml\", \"bounds.toml\"]\n\n[workspace]\nname = \"inc-city\"\n"
	fragTOML := "[dispatch]\nconfirm = \"on\"\nclaim_bound = \"2m\"\nqueue_bound = \"45m\"\n"
	// Partial override sets only claim_bound and must preserve confirm and queue_bound.
	overrideTOML := "[dispatch]\nclaim_bound = \"90s\"\n"

	if err := os.WriteFile(rootPath, []byte(rootTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fragPath, []byte(fragTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, []byte(overrideTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, _, err := LoadWithIncludes(fsys.OSFS{}, rootPath)
	if err != nil {
		t.Fatalf("LoadWithIncludes() error = %v", err)
	}
	if !cfg.Dispatch.ConfirmEnabled() {
		t.Errorf("ConfirmEnabled() = false after merging included [dispatch], want true (confirm=%q)", cfg.Dispatch.Confirm)
	}
	if got := cfg.Dispatch.ClaimBoundDuration(); got != 90*time.Second {
		t.Errorf("ClaimBoundDuration() = %v, want 90s", got)
	}
	if got := cfg.Dispatch.QueueBoundDuration(); got != 45*time.Minute {
		t.Errorf("QueueBoundDuration() = %v, want 45m", got)
	}
}

func TestT1Codex12LoadWithIncludesSurfacesDispatchWarnings(t *testing.T) {
	dir := t.TempDir()
	rootPath := filepath.Join(dir, "city.toml")
	raw := "[workspace]\nname = \"bad-dispatch\"\n[dispatch]\nconfirm = \"maybe\"\nclaim_bound = \"not-a-dur\"\nqueue_bound = \"0s\"\n"
	if err := os.WriteFile(rootPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	_, prov, err := LoadWithIncludes(fsys.OSFS{}, rootPath)
	if err != nil {
		t.Fatalf("LoadWithIncludes() error = %v", err)
	}
	joined := strings.Join(prov.Warnings, "\n")
	for _, want := range []string{"confirm", "claim_bound", "queue_bound"} {
		if !strings.Contains(joined, want) {
			t.Errorf("LoadWithIncludes() prov.Warnings missing %q; got: %v", want, prov.Warnings)
		}
	}
}
