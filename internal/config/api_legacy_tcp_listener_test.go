package config

import "testing"

func TestAPILegacyTCPListenerDefaultsOn(t *testing.T) {
	cfg, err := Parse([]byte("[workspace]\nname = \"alpha\"\n\n[api]\nport = 9443\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.API.LegacyTCPListenerEnabled() {
		t.Fatal("API.LegacyTCPListenerEnabled() = false with the setting absent, want true so an install stops no caller")
	}
}

func TestAPILegacyTCPListenerFollowsTheSetting(t *testing.T) {
	for body, want := range map[string]bool{
		"[workspace]\nname = \"alpha\"\n\n[api]\nport = 9443\nlegacy_tcp_listener = false\n": false,
		"[workspace]\nname = \"alpha\"\n\n[api]\nport = 9443\nlegacy_tcp_listener = true\n":  true,
	} {
		cfg, err := Parse([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.API.LegacyTCPListenerEnabled(); got != want {
			t.Fatalf("%q: API.LegacyTCPListenerEnabled() = %v, want %v", body, got, want)
		}
	}
}
