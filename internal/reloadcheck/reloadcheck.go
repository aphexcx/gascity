// Package reloadcheck holds the checks a city applies to a freshly composed
// configuration before it adopts it. The controller's config reload and the
// pack-import add both run them, so a configuration the reload would refuse is
// refused before an import writes it.
package reloadcheck

import (
	"fmt"
	"path/filepath"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

// Options parameterizes one check.
type Options struct {
	// Strict refuses a configuration that carries a fatal-kind load warning
	// (see SplitStrictWarnings).
	Strict bool
	// LockedWorkspaceName is the workspace name the running city was started
	// with; a configuration that would change it is refused.
	LockedWorkspaceName string
	// CityPath is the city directory. Its base name stands in for an unset
	// workspace name.
	CityPath string
	// PackRuntimes vets pack-declared runtimes against the builtin runtime
	// names of the binary. Nil skips that check.
	PackRuntimes func(*config.City) error
}

// StrictWarningsError reports the fatal-kind warnings that refused a
// configuration in strict mode.
type StrictWarningsError struct {
	// Fatal lists the warnings that stay fatal in strict mode.
	Fatal []string
}

// Error implements error with the reload's wording.
func (e *StrictWarningsError) Error() string {
	return fmt.Sprintf("strict mode: %d collision warning(s)", len(e.Fatal))
}

// Validate runs the reload's checks on cfg: the strict split (when
// opts.Strict) over warnings, then agents, services, webhooks, service runtime
// support, pack runtimes, and the workspace-name refusal. warnings are the
// load warnings the strict split judges: all of a load's, or, for a caller
// that judges a change, only those the change adds. The first failure is
// returned; a strict refusal is a *StrictWarningsError.
func Validate(cfg *config.City, warnings []string, opts Options) error {
	if opts.Strict {
		if fatal, _ := SplitStrictWarnings(warnings); len(fatal) > 0 {
			return &StrictWarningsError{Fatal: fatal}
		}
	}
	if err := config.ValidateAgents(cfg.Agents); err != nil {
		return fmt.Errorf("validating agents: %w", err)
	}
	if err := config.ValidateServices(cfg.Services); err != nil {
		return fmt.Errorf("validating services: %w", err)
	}
	if err := config.ValidateWebhooks(cfg.Webhooks); err != nil {
		return fmt.Errorf("validating webhooks: %w", err)
	}
	if err := workspacesvc.ValidateRuntimeSupport(cfg.Services); err != nil {
		return fmt.Errorf("validating services: %w", err)
	}
	if opts.PackRuntimes != nil {
		if err := opts.PackRuntimes(cfg); err != nil {
			return fmt.Errorf("validating pack runtimes: %w", err)
		}
	}
	if name := WorkspaceName(cfg, opts.CityPath); name != opts.LockedWorkspaceName {
		return fmt.Errorf("workspace.name changed from %q to %q (restart controller to apply)", opts.LockedWorkspaceName, name)
	}
	return nil
}

// WorkspaceName is the effective workspace name of cfg for the city at
// cityPath: the configured name, or the directory's base name.
func WorkspaceName(cfg *config.City, cityPath string) string {
	fallback := ""
	if cityPath != "" {
		fallback = filepath.Base(filepath.Clean(cityPath))
	}
	return config.EffectiveCityName(cfg, fallback)
}

// SplitStrictWarnings separates warnings that stay fatal in strict mode from
// compatibility and migration guidance that stays a warning.
func SplitStrictWarnings(warnings []string) (fatal []string, nonFatal []string) {
	for _, warning := range warnings {
		if nonFatalWarning(warning) {
			nonFatal = append(nonFatal, warning)
			continue
		}
		fatal = append(fatal, warning)
	}
	return fatal, nonFatal
}

func nonFatalWarning(warning string) bool {
	return config.IsNonFatalSiteBindingWarning(warning) ||
		config.IsLegacyV1SurfaceWarning(warning) ||
		config.IsLegacyWorkspaceFieldWarning(warning) ||
		config.IsIdleSleepMaskedByIdleTimeoutWarning(warning) ||
		config.IsAlwaysFreshWakeModeWarning(warning) ||
		config.IsRetiredKeyWarning(warning) ||
		config.IsSessionSetupTimeoutAdvisory(warning)
}
