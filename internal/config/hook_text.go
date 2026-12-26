package config

import (
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	// HookTextAlways repeats prompt-hook context on every prompt (default).
	HookTextAlways = "always"
	// HookTextNew emits prompt-hook mail blocks only when new and confirmed in
	// the session's transcript.
	HookTextNew = "new"
	// HookTextEnvVar is the per-session environment override. Setting it to
	// "new" turns hook_text="new" on for that session; "always" forces
	// today's repeat behavior for that session.
	HookTextEnvVar = "GC_HOOK_TEXT"
)

// ValidateHookText checks an authored [agent_defaults].hook_text value.
func ValidateHookText(value string) error {
	switch value {
	case "", HookTextAlways, HookTextNew:
		return nil
	default:
		return fmt.Errorf("agent_defaults.hook_text must be %q, %q, or empty, got %q", HookTextAlways, HookTextNew, value)
	}
}

func validateHookText(cfg *City) error {
	if cfg == nil {
		return nil
	}
	return ValidateHookText(cfg.AgentDefaults.HookText)
}

func mergeHookText(dst *string, src, label string, prov *Provenance) {
	if src == "" {
		return
	}
	if prov != nil && *dst != "" && *dst != src {
		prov.Warnings = append(prov.Warnings, fmt.Sprintf("agent_defaults.hook_text redefined by %q", label))
	}
	*dst = src
}

func mergeHookTextAliasPreferCanonical(dst *AgentDefaults, src AgentDefaults, meta toml.MetaData) {
	if !meta.IsDefined("agent_defaults", "hook_text") {
		dst.HookText = src.HookText
	}
}

// ResolveHookText resolves the effective hook_text mode from city config and
// the per-session GC_HOOK_TEXT environment override. GC_HOOK_TEXT=always
// forces HookTextAlways and GC_HOOK_TEXT=new forces HookTextNew for that
// session; any other override value leaves the city config in charge. Absent
// or unrecognized config values default to HookTextAlways.
func ResolveHookText(configured, envOverride string) string {
	override := strings.TrimSpace(envOverride)
	switch {
	case strings.EqualFold(override, HookTextAlways):
		return HookTextAlways
	case strings.EqualFold(override, HookTextNew):
		return HookTextNew
	}
	if strings.EqualFold(strings.TrimSpace(configured), HookTextNew) {
		return HookTextNew
	}
	return HookTextAlways
}

// HookTextEnabled reports whether hook_text="new" is active after applying the
// per-session environment override.
func HookTextEnabled(configured, envOverride string) bool {
	return ResolveHookText(configured, envOverride) == HookTextNew
}
