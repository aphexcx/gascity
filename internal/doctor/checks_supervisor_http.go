package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// httpDoer abstracts the HTTP client so tests can inject a mock.
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// SupervisorHTTPCheck verifies that the supervisor HTTP API answers: on its
// owner-only API socket when the socket is there, otherwise on its TCP port
// while legacy_tcp_listener is on. The check is skipped when the supervisor
// control socket is already known to be down so the operator sees one clear
// problem rather than two.
type SupervisorHTTPCheck struct {
	supervisorRunning bool
	loadConfig        func(string) (supervisor.Config, error)
	configPath        func() string
	// socketPath returns the supervisor's API socket path; nil skips the
	// socket and asks the TCP port alone.
	socketPath func() string
	client     httpDoer
}

// NewSupervisorHTTPCheck returns a check configured to probe the supervisor
// HTTP API. supervisorRunning should come from the unix-socket probe result.
func NewSupervisorHTTPCheck(supervisorRunning bool) *SupervisorHTTPCheck {
	return &SupervisorHTTPCheck{
		supervisorRunning: supervisorRunning,
		loadConfig:        supervisor.LoadConfig,
		configPath:        supervisor.ConfigPath,
		socketPath: func() string {
			return apisocket.Path(apisocket.SupervisorFolder(supervisor.DefaultHome()))
		},
		client: &http.Client{Timeout: 3 * time.Second},
	}
}

// Name returns the check identifier.
func (c *SupervisorHTTPCheck) Name() string { return "supervisor-http-api" }

// CanFix reports that this check does not support automatic remediation.
func (c *SupervisorHTTPCheck) CanFix() bool { return false }

// Fix is a no-op; CanFix returns false.
func (c *SupervisorHTTPCheck) Fix(_ *CheckContext) error { return nil }

// Run checks that the supervisor HTTP API answers, on its socket when the
// socket is there, else on its TCP port while legacy_tcp_listener is on. The
// OK line names which one answered.
func (c *SupervisorHTTPCheck) Run(_ *CheckContext) *CheckResult {
	r := &CheckResult{Name: c.Name()}
	if !c.supervisorRunning {
		r.Status = StatusOK
		r.Message = "supervisor socket not running — HTTP API check skipped"
		return r
	}

	var socketPath string
	if c.socketPath != nil {
		socketPath = c.socketPath()
		if apisocket.Present(socketPath) {
			client := &http.Client{Transport: apisocket.Transport(socketPath), Timeout: 3 * time.Second}
			return c.probe(r, client, apisocket.BaseURL+"/v0/cities", "on its socket "+socketPath)
		}
	}

	cfg, err := c.loadConfig(c.configPath())
	if err != nil {
		r.Status = StatusError
		r.Message = fmt.Sprintf("cannot load supervisor config: %v", err)
		return r
	}
	if !cfg.Supervisor.LegacyTCPListenerEnabled() {
		r.Status = StatusError
		r.Message = fmt.Sprintf("supervisor HTTP API: no socket at %s, and legacy_tcp_listener = false in %s serves no TCP port", socketPath, c.configPath())
		return r
	}
	url, port := legacyTCPURL(cfg)
	return c.probe(r, c.client, url, fmt.Sprintf("on port %d", port))
}

// legacyTCPURL is the supervisor's /v0/cities address on its TCP port, which
// serves only while legacy_tcp_listener is on.
func legacyTCPURL(cfg supervisor.Config) (string, int) {
	port := cfg.Supervisor.PortOrDefault()
	return fmt.Sprintf("http://127.0.0.1:%d/v0/cities", port), port
}

// probe GETs url with client and fills r; where says which listener it asked
// ("on port N" or "on its socket PATH").
func (c *SupervisorHTTPCheck) probe(r *CheckResult, client httpDoer, url, where string) *CheckResult {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		r.Status = StatusError
		r.Message = fmt.Sprintf("supervisor HTTP API %s: %v", where, err)
		return r
	}

	resp, err := client.Do(req)
	if err != nil {
		r.Status = StatusError
		switch {
		case isConnectionRefused(err):
			r.Message = fmt.Sprintf("supervisor HTTP API %s: connection refused", where)
		case isTimeout(err):
			r.Message = fmt.Sprintf("supervisor HTTP API %s: timeout", where)
		default:
			r.Message = fmt.Sprintf("supervisor HTTP API %s: %v", where, err)
		}
		return r
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort body close

	if resp.StatusCode/100 != 2 {
		r.Status = StatusError
		r.Message = fmt.Sprintf("supervisor HTTP API %s: non-2xx HTTP %d", where, resp.StatusCode)
		return r
	}

	r.Status = StatusOK
	r.Message = fmt.Sprintf("supervisor socket OK, HTTP API reachable %s", where)
	return r
}

func isConnectionRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(err.Error(), "connection refused")
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
