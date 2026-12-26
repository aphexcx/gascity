package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
)

var (
	validServiceName      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
	validPublicationLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Service declares a workspace-owned HTTP service mounted under /svc/{name}.
type Service struct {
	// Name is the unique service identifier within a workspace.
	Name string `toml:"name" jsonschema:"required"`
	// Kind selects how the service is implemented.
	Kind string `toml:"kind,omitempty" jsonschema:"enum=workflow,enum=proxy_process"`
	// PublishMode declares how the service is intended to be published.
	// v0 supports private services and direct reuse of the API listener.
	PublishMode string `toml:"publish_mode,omitempty" jsonschema:"enum=private,enum=direct"`
	// StateRoot overrides the managed service state root. Defaults to
	// .gc/services/{name}. The path must stay within .gc/services/.
	StateRoot string `toml:"state_root,omitempty"`
	// DrainTimeout is how long the calls running in the service may take to
	// finish when it is ended, as a duration string (e.g., "25s", "5m"): on a
	// restart, and when a config reload replaces or removes it. A call that is
	// still running then is canceled. State the longest time that one call can
	// rightly take; it is no limit on a call while the service is not ended.
	// Defaults to "10s"; at most "10m". A city's stop never waits longer than 10
	// seconds, whatever is set here, and neither does any ending for an upgraded
	// connection (a WebSocket).
	DrainTimeout string `toml:"drain_timeout,omitempty" jsonschema:"default=10s"`
	// Publication declares generic publication intent. The platform decides
	// whether and how that intent becomes a public route.
	Publication ServicePublicationConfig `toml:"publication,omitempty"`
	// Workflow configures controller-owned workflow services.
	Workflow ServiceWorkflowConfig `toml:"workflow,omitempty"`
	// Process configures controller-supervised proxy services.
	Process ServiceProcessConfig `toml:"process,omitempty"`
	// SourceDir records pack provenance for pack-stamped services.
	SourceDir string `toml:"-" json:"-"`
}

// ServicePublicationConfig declares platform-neutral publication intent.
type ServicePublicationConfig struct {
	// Visibility selects whether the service is private to the workspace,
	// available publicly, or gated by tenant auth at the platform edge.
	Visibility string `toml:"visibility,omitempty" jsonschema:"enum=private,enum=public,enum=tenant"`
	// Hostname overrides the default hostname label derived from service.name.
	Hostname string `toml:"hostname,omitempty"`
	// AllowWebSockets permits websocket upgrades on the published route.
	AllowWebSockets bool `toml:"allow_websockets,omitempty"`
}

// KindOrDefault returns the normalized service kind.
func (s Service) KindOrDefault() string {
	if s.Kind == "" {
		return "workflow"
	}
	return s.Kind
}

// MountPathOrDefault returns the service mount path.
func (s Service) MountPathOrDefault() string {
	return "/svc/" + s.Name
}

// PublishModeOrDefault returns the normalized publish mode.
func (s Service) PublishModeOrDefault() string {
	if s.PublishMode == "" {
		return "private"
	}
	return s.PublishMode
}

// PublicationVisibilityOrDefault returns the normalized publication visibility.
// Legacy publish_mode=direct maps to public publication intent for backward
// compatibility with pre-supervisor workspace services.
func (s Service) PublicationVisibilityOrDefault() string {
	if v := strings.TrimSpace(strings.ToLower(s.Publication.Visibility)); v != "" {
		return v
	}
	if s.PublishModeOrDefault() == "direct" {
		return "public"
	}
	return "private"
}

// PublicationHostnameOrDefault returns the hostname label used for published
// service URLs.
func (s Service) PublicationHostnameOrDefault() string {
	if v := strings.TrimSpace(strings.ToLower(s.Publication.Hostname)); v != "" {
		return v
	}
	return NormalizePublicationLabel(s.Name, "service")
}

// StateRootOrDefault returns the managed runtime root for the service.
func (s Service) StateRootOrDefault() string {
	if s.StateRoot != "" {
		return filepath.Clean(s.StateRoot)
	}
	return filepath.Join(citylayout.RuntimeServicesRoot, s.Name)
}

// MaxServiceDrainTimeout is the longest drain_timeout a service may state. It
// bounds how long an ended service can stay beside the one that replaced it.
const MaxServiceDrainTimeout = 10 * time.Minute

// DrainTimeoutOr returns the service's drain_timeout, or def when it states
// none.
func (s Service) DrainTimeoutOr(def time.Duration) time.Duration {
	return durationOr(s.DrainTimeout, def)
}

// NormalizePublicationLabel converts arbitrary input into a bounded DNS label.
func NormalizePublicationLabel(value, fallback string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	var b strings.Builder
	prevDash := false
	for _, ch := range value {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
			b.WriteRune(ch)
			prevDash = false
		case ch == '-' || ch == '_':
			if b.Len() == 0 || prevDash {
				continue
			}
			b.WriteByte('-')
			prevDash = true
		default:
			if b.Len() == 0 || prevDash {
				continue
			}
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	if out == "" {
		return fallback
	}
	return out
}

// ServiceWorkflowConfig configures controller-owned workflow services.
type ServiceWorkflowConfig struct {
	// Contract selects the built-in workflow handler.
	Contract string `toml:"contract,omitempty"`
}

// ServiceProcessConfig configures a controller-supervised local process
// that is reverse-proxied under /svc/{name}.
type ServiceProcessConfig struct {
	// Command is the argv used to start the local service process.
	Command []string `toml:"command,omitempty"`
	// HealthPath, when set, is probed on the local listener before the
	// service is marked ready, and again on every supervisor tick. A
	// non-2xx (or unreachable) probe marks the service degraded and stops
	// routing. A 2xx response may additionally carry an advisory
	// "X-GC-Health: degraded" header (with "X-GC-Health-Reason") to
	// surface a partial failure — e.g. a dead inbound stream while
	// outbound still works — as State=degraded WITHOUT stopping routing.
	HealthPath string `toml:"health_path,omitempty"`
}

// ValidateServices checks workspace service declarations for configuration
// errors that would prevent runtime activation.
func ValidateServices(services []Service) error {
	seen := make(map[string]bool, len(services))
	seenRoots := make(map[string]Service, len(services))
	for i, svc := range services {
		if svc.Name == "" {
			return fmt.Errorf("service[%d]: name is required", i)
		}
		if !validServiceName.MatchString(svc.Name) {
			return fmt.Errorf("service %q: name must match [a-zA-Z0-9][a-zA-Z0-9_-]*", svc.Name)
		}
		if seen[svc.Name] {
			if svc.SourceDir != "" {
				return fmt.Errorf("service %q: duplicate name (from %q)", svc.Name, svc.SourceDir)
			}
			return fmt.Errorf("service %q: duplicate name", svc.Name)
		}
		seen[svc.Name] = true

		switch svc.KindOrDefault() {
		case "workflow", "proxy_process":
		default:
			return fmt.Errorf("service %q: kind must be \"workflow\" or \"proxy_process\", got %q", svc.Name, svc.Kind)
		}
		switch svc.PublishModeOrDefault() {
		case "private", "direct":
		default:
			return fmt.Errorf("service %q: publish_mode must be \"private\" or \"direct\", got %q", svc.Name, svc.PublishMode)
		}
		switch svc.PublicationVisibilityOrDefault() {
		case "private", "public", "tenant":
		default:
			return fmt.Errorf("service %q: publication.visibility must be \"private\", \"public\", or \"tenant\", got %q", svc.Name, svc.Publication.Visibility)
		}
		if svc.PublishMode == "direct" && svc.Publication.Visibility != "" && svc.PublicationVisibilityOrDefault() != "public" {
			return fmt.Errorf("service %q: publish_mode=direct requires publication.visibility to be omitted or \"public\"", svc.Name)
		}
		if hostname := strings.TrimSpace(strings.ToLower(svc.Publication.Hostname)); hostname != "" && !validPublicationLabel.MatchString(hostname) {
			return fmt.Errorf("service %q: publication.hostname must be a single DNS label, got %q", svc.Name, svc.Publication.Hostname)
		}

		if svc.DrainTimeout != "" {
			drain, err := time.ParseDuration(svc.DrainTimeout)
			if err != nil {
				return fmt.Errorf("service %q: drain_timeout %q is not a duration: %w", svc.Name, svc.DrainTimeout, err)
			}
			if drain <= 0 || drain > MaxServiceDrainTimeout {
				return fmt.Errorf("service %q: drain_timeout must be above 0 and at most %s, got %q", svc.Name, MaxServiceDrainTimeout, svc.DrainTimeout)
			}
		}

		root := filepath.ToSlash(filepath.Clean(svc.StateRootOrDefault()))
		prefix := filepath.ToSlash(citylayout.RuntimeServicesRoot) + "/"
		if !strings.HasPrefix(root, prefix) {
			return fmt.Errorf("service %q: state_root must stay under %s/, got %q", svc.Name, filepath.ToSlash(citylayout.RuntimeServicesRoot), svc.StateRootOrDefault())
		}
		if strings.Contains(root, "../") || strings.HasSuffix(root, "/..") {
			return fmt.Errorf("service %q: state_root may not traverse upward, got %q", svc.Name, svc.StateRootOrDefault())
		}
		if existing, ok := seenRoots[root]; ok {
			// Shared state roots are allowed only when both services come from the
			// same pack source. This preserves the intended multi-service pack use
			// case without letting one pack or a manual service collide with another.
			if existing.SourceDir == "" || svc.SourceDir == "" || existing.SourceDir != svc.SourceDir {
				return fmt.Errorf(
					"service %q: state_root %q already used by service %q; shared state_root is only allowed within the same pack source",
					svc.Name,
					svc.StateRootOrDefault(),
					existing.Name,
				)
			}
		} else {
			seenRoots[root] = svc
		}

		switch svc.KindOrDefault() {
		case "workflow":
			if svc.Workflow.Contract == "" {
				return fmt.Errorf("service %q: workflow.contract is required for workflow services", svc.Name)
			}
		case "proxy_process":
			if len(svc.Process.Command) == 0 || strings.TrimSpace(svc.Process.Command[0]) == "" {
				return fmt.Errorf("service %q: process.command is required for proxy_process services", svc.Name)
			}
		}
	}
	return nil
}
