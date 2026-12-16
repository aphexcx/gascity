package config

import (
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
