package config

import (
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestToolContextOn(t *testing.T) {
	env := func(value string) map[string]string { return map[string]string{runtime.ToolContextEnv: value} }
	claude := "builtin:claude"
	t.Setenv("SWITCH_FOR_THIS_TEST", "1")
	for _, tc := range []struct {
		name          string
		city          *City
		on, sessionOn bool // somewhere in the city, and for a session of its agent "seat"
	}{
		{"no configuration", nil, false, false},
		{"nowhere", &City{Agents: []Agent{{Name: "seat"}}}, false, false},
		{"another value", &City{Agents: []Agent{{Name: "seat", Env: env("true")}}}, false, false},
		{"its own", &City{Agents: []Agent{{Name: "seat", Env: env("1")}}}, true, true},
		{"a variable, which each process reads for itself", &City{Agents: []Agent{{Name: "seat", Env: env("$SWITCH_FOR_THIS_TEST")}}}, false, false},
		{"another agent's", &City{Agents: []Agent{{Name: "seat"}, {Name: "other", Env: env("1")}}}, true, false},
		{"the workspace's", &City{Workspace: Workspace{Env: env("1")}, Agents: []Agent{{Name: "seat"}}}, true, true},
		{"the workspace's, taken back", &City{Workspace: Workspace{Env: env("1")}, Agents: []Agent{{Name: "seat", Env: env("0")}}}, true, false},
		{"its provider's parent's", &City{Agents: []Agent{{Name: "seat", Provider: "leaf"}}, Providers: map[string]ProviderSpec{
			"leaf": {Base: strPtr("parent")}, "parent": {Base: &claude, Env: env("1")},
		}}, true, true},
		{"another provider's", &City{Agents: []Agent{{Name: "seat", Provider: "leaf"}}, Providers: map[string]ProviderSpec{
			"leaf": {Base: &claude}, "parent": {Base: &claude, Env: env("1")},
		}}, true, false},
		{"its upstream's", &City{Agents: []Agent{{Name: "seat", Upstream: "gateway"}}, Upstreams: map[string]UpstreamSpec{"gateway": {Env: env("1")}}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.city.ToolContextOn(); got != tc.on {
				t.Errorf("on in the city = %t, want %t", got, tc.on)
			}
			seat := Agent{Name: "seat"}
			if tc.city != nil {
				seat = tc.city.Agents[0]
			}
			if got := tc.city.SessionToolContextOn(seat, ""); got != tc.sessionOn {
				t.Errorf("on for its session = %t, want %t", got, tc.sessionOn)
			}
		})
	}

	// A session that was started from a provider has no agent.
	city := &City{Providers: map[string]ProviderSpec{"on": {Base: &claude, Env: env("1")}, "off": {Base: &claude}}}
	for provider, want := range map[string]bool{"on": true, "off": false} {
		if got := city.SessionToolContextOn(Agent{}, provider); got != want {
			t.Errorf("a session of the provider %q: %t, want %t", provider, got, want)
		}
	}
}
