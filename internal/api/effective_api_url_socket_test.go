package api

import (
	"os"
	"path/filepath"
	"testing"
)

// TestConfigEffectiveAPIURLHasNoTCPAddressWithTheListenersOff pins that the
// config API advertises no TCP address when neither the supervisor's nor the
// city's TCP listener serves.
func TestConfigEffectiveAPIURLHasNoTCPAddressWithTheListenersOff(t *testing.T) {
	gcHome := t.TempDir()
	t.Setenv("GC_HOME", gcHome)
	body := "[supervisor]\nport = 1\nlegacy_tcp_listener = false\n"
	if err := os.WriteFile(filepath.Join(gcHome, "supervisor.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	state := newFakeState(t)
	off := false
	state.cfg.API.Port = 9443
	state.cfg.API.LegacyTCPListener = &off
	if got := configEffectiveAPIURL(state); got != "" {
		t.Fatalf("configEffectiveAPIURL = %q, want empty with both TCP listeners off", got)
	}
}
