package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	// DispatchConfirmOff disables dispatch confirmation behavior (the default).
	DispatchConfirmOff = "off"
	// DispatchConfirmOn enables dispatch confirmation checks, status output,
	// and health file emission.
	DispatchConfirmOn = "on"

	// DefaultDispatchClaimBound is the default time allowed for an ordinary
	// routed ticket or non-Claude notified mail to be claimed or acknowledged
	// before becoming overdue.
	DefaultDispatchClaimBound = 3 * time.Minute

	// DefaultDispatchQueueBound is the default time allowed for a ticket
	// waiting behind a busy, full, or held lane—or notified mail to a Claude
	// session observed in turn—before becoming overdue.
	DefaultDispatchQueueBound = 30 * time.Minute
)

// DispatchConfig configures the [dispatch] table for dispatch confirmation
// checks and overdue bounds. When omitted, confirm defaults to "off" so
// existing verbs preserve their exact output and side effects.
type DispatchConfig struct {
	// Confirm enables dispatch confirmation ("on" or "off"). Defaults to "off".
	Confirm string `toml:"confirm,omitempty" jsonschema:"enum=off,enum=on,default=off"`
	// ClaimBound is the maximum wait for a routed ticket or unqueued notified
	// mail to be claimed or acknowledged before becoming overdue. Duration
	// string (e.g., "3m"). Defaults to "3m".
	ClaimBound string `toml:"claim_bound,omitempty" jsonschema:"default=3m"`
	// QueueBound is the maximum wait for queued work (busy lane, full pool,
	// held lane) or a Claude session observed in turn before becoming overdue.
	// Duration string (e.g., "30m"). Defaults to "30m".
	QueueBound string `toml:"queue_bound,omitempty" jsonschema:"default=30m"`
}

// LaneGroup defines a named ordered list of configured lanes that can be
// targeted as a group by gc sling. A sling to the group's name picks the first
// lane with no ticket in progress and none routed and waiting, or routes a
// ticket back to the lane whose worktree holds its branch (refusing if that
// lane is outside the group). A sling to a lane by name is never moved.
type LaneGroup struct {
	// Name is the group identifier passed to gc sling <group> <bead>.
	Name string `toml:"name" jsonschema:"required"`
	// Lanes is the ordered list of lane qualified names in this group.
	Lanes []string `toml:"lanes" jsonschema:"required"`
}

// FindLaneGroup resolves a configured [[lane_group]] by name. When name has no
// rig prefix and rigContext is non-empty, it checks "<rigContext>/<name>" first
// before falling back to an exact literal match. Returns false when no lane
// group matches or when cfg declares no lane groups.
func FindLaneGroup(cfg *City, name, rigContext string) (LaneGroup, bool) {
	if cfg == nil || len(cfg.LaneGroups) == 0 {
		return LaneGroup{}, false
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return LaneGroup{}, false
	}
	if !strings.Contains(target, "/") && strings.TrimSpace(rigContext) != "" {
		qualified := strings.TrimSpace(rigContext) + "/" + target
		for _, g := range cfg.LaneGroups {
			if strings.TrimSpace(g.Name) == qualified {
				return g, true
			}
		}
	}
	for _, g := range cfg.LaneGroups {
		if strings.TrimSpace(g.Name) == target {
			return g, true
		}
	}
	return LaneGroup{}, false
}

// ConfirmEnabled reports whether dispatch confirmation is explicitly enabled
// via [dispatch] confirm = "on". Unset, empty, "off", and invalid values all
// evaluate to false.
func (d DispatchConfig) ConfirmEnabled() bool {
	return strings.TrimSpace(d.Confirm) == DispatchConfirmOn
}

// ClaimBoundDuration returns the configured claim bound as a time.Duration,
// falling back to DefaultDispatchClaimBound when unset, invalid, or
// non-positive.
func (d DispatchConfig) ClaimBoundDuration() time.Duration {
	if raw := strings.TrimSpace(d.ClaimBound); raw != "" {
		if dur, err := time.ParseDuration(raw); err == nil && dur > 0 {
			return dur
		}
	}
	return DefaultDispatchClaimBound
}

// QueueBoundDuration returns the configured queue bound as a time.Duration,
// falling back to DefaultDispatchQueueBound when unset, invalid, or
// non-positive.
func (d DispatchConfig) QueueBoundDuration() time.Duration {
	if raw := strings.TrimSpace(d.QueueBound); raw != "" {
		if dur, err := time.ParseDuration(raw); err == nil && dur > 0 {
			return dur
		}
	}
	return DefaultDispatchQueueBound
}

// ValidateDispatchConfig checks [dispatch] settings and returns non-fatal
// validation warnings for unknown confirm values or invalid/non-positive
// bounds. Invalid values stay off or fall back to their defaults.
func ValidateDispatchConfig(cfg *City, source string) []string {
	if cfg == nil {
		return nil
	}
	var warnings []string
	dc := cfg.Dispatch
	if confirm := strings.TrimSpace(dc.Confirm); confirm != "" && confirm != DispatchConfirmOff && confirm != DispatchConfirmOn {
		warnings = append(warnings, fmt.Sprintf("%s: [dispatch].confirm = %q is invalid (want %q or %q); staying %q",
			source, confirm, DispatchConfirmOff, DispatchConfirmOn, DispatchConfirmOff))
	}
	if raw := strings.TrimSpace(dc.ClaimBound); raw != "" {
		if dur, err := time.ParseDuration(raw); err != nil || dur <= 0 {
			warnings = append(warnings, fmt.Sprintf("%s: [dispatch].claim_bound = %q must be a positive duration; falling back to %s",
				source, raw, DefaultDispatchClaimBound))
		}
	}
	if raw := strings.TrimSpace(dc.QueueBound); raw != "" {
		if dur, err := time.ParseDuration(raw); err != nil || dur <= 0 {
			warnings = append(warnings, fmt.Sprintf("%s: [dispatch].queue_bound = %q must be a positive duration; falling back to %s",
				source, raw, DefaultDispatchQueueBound))
		}
	}
	warnings = append(warnings, validateLaneGroups(cfg, source)...)
	return warnings
}

func mergeDispatchConfig(base, fragment *City, fragMeta toml.MetaData) {
	if base == nil || fragment == nil {
		return
	}
	if fragMeta.IsDefined("dispatch", "confirm") {
		base.Dispatch.Confirm = fragment.Dispatch.Confirm
	}
	if fragMeta.IsDefined("dispatch", "claim_bound") {
		base.Dispatch.ClaimBound = fragment.Dispatch.ClaimBound
	}
	if fragMeta.IsDefined("dispatch", "queue_bound") {
		base.Dispatch.QueueBound = fragment.Dispatch.QueueBound
	}
	if len(fragment.LaneGroups) > 0 {
		base.LaneGroups = append(base.LaneGroups, fragment.LaneGroups...)
	}
}

func validateLaneGroups(cfg *City, source string) []string {
	if cfg == nil || len(cfg.LaneGroups) == 0 {
		return nil
	}
	agentByKey := make(map[string]*Agent, len(cfg.Agents)*2)
	bareCounts := make(map[string]int, len(cfg.Agents))
	bareAgents := make(map[string]*Agent, len(cfg.Agents))
	for i := range cfg.Agents {
		ag := &cfg.Agents[i]
		if q := strings.TrimSpace(ag.QualifiedName()); q != "" {
			agentByKey[q] = ag
		}
		if n := strings.TrimSpace(ag.Name); n != "" {
			bareCounts[n]++
			bareAgents[n] = ag
			if ag.Dir == "" {
				agentByKey[n] = ag
			}
		}
	}
	for n, count := range bareCounts {
		if count == 1 {
			agentByKey[n] = bareAgents[n]
		}
	}
	rigSuspended := make(map[string]bool, len(cfg.Rigs))
	for _, r := range cfg.Rigs {
		if r.Suspended {
			rigSuspended[strings.TrimSpace(r.Name)] = true
		}
	}

	var warnings []string
	seen := make(map[string]bool, len(cfg.LaneGroups))
	for i, g := range cfg.LaneGroups {
		name := strings.TrimSpace(g.Name)
		if name == "" {
			warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]][%d]: name is required", source, i))
			continue
		}
		if seen[name] {
			warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: duplicate lane group name", source, name))
		}
		seen[name] = true
		if _, collides := agentByKey[name]; collides {
			warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q collides with configured agent %q; a sling to a lane by name is never moved", source, name, name))
		}
		if len(g.Lanes) == 0 {
			warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: lanes must list at least one lane", source, name))
			continue
		}
		groupRig := ""
		if dir, _, ok := strings.Cut(name, "/"); ok {
			groupRig = strings.TrimSpace(dir)
		}
		seenLanes := make(map[string]bool, len(g.Lanes))
		for j, rawLane := range g.Lanes {
			lane := strings.TrimSpace(rawLane)
			if lane == "" {
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: lanes[%d] is empty", source, name, j))
				continue
			}
			ag := agentByKey[lane]
			if ag == nil && groupRig != "" && !strings.Contains(lane, "/") {
				ag = agentByKey[groupRig+"/"+lane]
			}
			if ag == nil {
				if seenLanes[lane] {
					warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: duplicate lane %q", source, name, lane))
				}
				seenLanes[lane] = true
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: unknown lane %q", source, name, lane))
				continue
			}
			qn := ag.QualifiedName()
			if seenLanes[qn] {
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: duplicate lane %q", source, name, lane))
				continue
			}
			seenLanes[qn] = true
			if isLaneGroupPoolAgent(cfg, ag) {
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: lane %q refers to pool %q; lane groups target single-session lanes", source, name, lane, qn))
			}
			if ag.Suspended {
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: lane %q is suspended", source, name, qn))
			} else if ag.Dir != "" && rigSuspended[strings.TrimSpace(ag.Dir)] {
				warnings = append(warnings, fmt.Sprintf("%s: [[lane_group]] %q: lane %q belongs to suspended rig %q", source, name, qn, ag.Dir))
			}
		}
	}
	return warnings
}

func isLaneGroupPoolAgent(cfg *City, ag *Agent) bool {
	if ag == nil {
		return false
	}
	if !ag.SupportsExpandedSessionIdentities() {
		return false
	}
	if strings.TrimSpace(ag.Namepool) != "" || len(ag.NamepoolNames) > 0 {
		return true
	}
	if resolved := ag.ResolvedMaxActiveSessions(cfg); resolved != nil && *resolved == 1 {
		return false
	}
	return true
}
