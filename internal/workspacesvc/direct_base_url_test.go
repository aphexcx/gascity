package workspacesvc

import (
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func TestDirectBaseURLFollowsTheCitysTCPListener(t *testing.T) {
	on := &config.City{API: config.APIConfig{Port: 9443}}
	if got := directBaseURL(on); got != "http://127.0.0.1:9443" {
		t.Fatalf("directBaseURL with the TCP listener on = %q, want http://127.0.0.1:9443", got)
	}
	off := false
	cfg := &config.City{API: config.APIConfig{Port: 9443, LegacyTCPListener: &off}}
	if got := directBaseURL(cfg); got != "" {
		t.Fatalf("directBaseURL with legacy_tcp_listener = false = %q, want empty (no TCP listener serves)", got)
	}
}
