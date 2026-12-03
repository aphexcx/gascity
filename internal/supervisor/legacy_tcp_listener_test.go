package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyTCPListenerDefaultsOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "supervisor.toml")
	if err := os.WriteFile(path, []byte("[supervisor]\nport = 9090\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Supervisor.LegacyTCPListenerEnabled() {
		t.Fatal("LegacyTCPListenerEnabled() = false with the setting absent, want true so an install stops no caller")
	}
}

func TestLegacyTCPListenerFollowsTheSetting(t *testing.T) {
	for body, want := range map[string]bool{
		"[supervisor]\nlegacy_tcp_listener = false\n": false,
		"[supervisor]\nlegacy_tcp_listener = true\n":  true,
	} {
		path := filepath.Join(t.TempDir(), "supervisor.toml")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Supervisor.LegacyTCPListenerEnabled(); got != want {
			t.Fatalf("%q: LegacyTCPListenerEnabled() = %v, want %v", body, got, want)
		}
	}
}
