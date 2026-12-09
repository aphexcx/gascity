package reloadcheck

import (
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

const (
	idleSleepWarning = `/city/city.toml: agent "p.w": idle_timeout and sleep_after_idle are both set; idle_timeout takes precedence and sleep_after_idle only applies when the session survives the idle_timeout check`
	collisionWarning = `provider "claude".command redefined by "/city/frag.toml"`
)

func cityNamed(name string) *config.City {
	cfg := &config.City{}
	cfg.Workspace.Name = name
	return cfg
}

func TestSplitStrictWarningsKeepsTheSevenSoftKindsNonFatal(t *testing.T) {
	fatal, nonFatal := SplitStrictWarnings([]string{idleSleepWarning, collisionWarning})
	if len(fatal) != 1 || fatal[0] != collisionWarning {
		t.Fatalf("fatal = %q, want only the collision", fatal)
	}
	if len(nonFatal) != 1 || nonFatal[0] != idleSleepWarning {
		t.Fatalf("nonFatal = %q, want only the idle-sleep warning", nonFatal)
	}
}

func TestValidateStrictRefusesAFatalKindWarning(t *testing.T) {
	err := Validate(cityNamed("demo"), []string{idleSleepWarning, collisionWarning}, Options{
		Strict:              true,
		LockedWorkspaceName: "demo",
		CityPath:            "/city",
	})
	var strictErr *StrictWarningsError
	if !errors.As(err, &strictErr) {
		t.Fatalf("Validate = %v, want *StrictWarningsError", err)
	}
	if len(strictErr.Fatal) != 1 || strictErr.Fatal[0] != collisionWarning {
		t.Fatalf("Fatal = %q", strictErr.Fatal)
	}
	if got := err.Error(); got != "strict mode: 1 collision warning(s)" {
		t.Fatalf("Error() = %q, want the reload's wording", got)
	}
}

func TestValidateNotStrictLetsAFatalKindWarningThrough(t *testing.T) {
	err := Validate(cityNamed("demo"), []string{collisionWarning}, Options{
		LockedWorkspaceName: "demo",
		CityPath:            "/city",
	})
	if err != nil {
		t.Fatalf("Validate = %v, want nil when strict is off", err)
	}
}

func TestValidateStrictLetsANonFatalWarningThrough(t *testing.T) {
	err := Validate(cityNamed("demo"), []string{idleSleepWarning}, Options{
		Strict:              true,
		LockedWorkspaceName: "demo",
		CityPath:            "/city",
	})
	if err != nil {
		t.Fatalf("Validate = %v, want nil for a soft-kind warning", err)
	}
}

func TestValidateRunsTheReloadChecks(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*config.City)
		runtimes func(*config.City) error
		prefix   string
	}{
		{
			name:   "agents",
			mutate: func(c *config.City) { c.Agents = []config.Agent{{Name: "bad name"}} },
			prefix: "validating agents: ",
		},
		{
			name:   "services",
			mutate: func(c *config.City) { c.Services = []config.Service{{Name: "svc", Kind: "bogus"}} },
			prefix: "validating services: ",
		},
		{
			name: "service runtime support",
			mutate: func(c *config.City) {
				c.Services = []config.Service{{Name: "svc", Kind: "workflow", Workflow: config.ServiceWorkflowConfig{Contract: "no-such-contract"}}}
			},
			prefix: "validating services: ",
		},
		{
			name:   "webhooks",
			mutate: func(c *config.City) { c.Webhooks = []config.Webhook{{Name: "bad name!"}} },
			prefix: "validating webhooks: ",
		},
		{
			name:     "pack runtimes",
			mutate:   func(*config.City) {},
			runtimes: func(*config.City) error { return errors.New("runtime \"tmux\" collides") },
			prefix:   "validating pack runtimes: ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cityNamed("demo")
			tc.mutate(cfg)
			err := Validate(cfg, nil, Options{
				Strict:              true,
				LockedWorkspaceName: "demo",
				CityPath:            "/city",
				PackRuntimes:        tc.runtimes,
			})
			if err == nil || !strings.HasPrefix(err.Error(), tc.prefix) {
				t.Fatalf("Validate = %v, want prefix %q", err, tc.prefix)
			}
		})
	}
}

func TestValidateRefusesAWorkspaceNameChange(t *testing.T) {
	err := Validate(cityNamed("renamed"), nil, Options{
		Strict:              true,
		LockedWorkspaceName: "demo",
		CityPath:            "/city",
	})
	want := `workspace.name changed from "demo" to "renamed" (restart controller to apply)`
	if err == nil || err.Error() != want {
		t.Fatalf("Validate = %v, want %q", err, want)
	}
}

func TestValidateFallsBackToTheCityDirectoryName(t *testing.T) {
	if err := Validate(&config.City{}, nil, Options{LockedWorkspaceName: "town", CityPath: "/srv/town"}); err != nil {
		t.Fatalf("Validate = %v, want the directory name to stand in for an unset workspace name", err)
	}
}
