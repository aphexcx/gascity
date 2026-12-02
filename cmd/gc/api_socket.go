package main

import (
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// setEnvForProcessLifetime sets key=value in this process's environment, so
// the children it starts inherit it, and returns a function that restores the
// previous value. A long-running server calls the restore on its way out so an
// in-process caller (a test) is left as it was.
func setEnvForProcessLifetime(key, value string) func() {
	prev, had := os.LookupEnv(key)
	_ = os.Setenv(key, value)
	return func() {
		if had {
			_ = os.Setenv(key, prev)
			return
		}
		_ = os.Unsetenv(key)
	}
}

// writeLegacyTCPListenerWarning tells the operator, at every start, that gc's
// API is also served on a TCP port and how to turn that off once the callers
// that dial the port have moved to the socket.
func writeLegacyTCPListenerWarning(w io.Writer, who, addr, configPath, table string) {
	fmt.Fprintf(w, "%s: WARNING: the API is also served on TCP %s because legacy_tcp_listener is on (the default). "+ //nolint:errcheck
		"gc's own commands use the socket; once nothing else dials %s, set legacy_tcp_listener = false under %s in %s. "+
		"This setting is transitional and will be removed.\n", who, addr, addr, table, configPath)
}

// supervisorAPISocketPath is where the supervisor serves gc's API socket.
func supervisorAPISocketPath() string {
	return apisocket.Path(apisocket.SupervisorFolder(supervisor.DefaultHome()))
}

// cityAPISocketPath is where a standalone controller serves its API socket.
func cityAPISocketPath(cityPath string) string {
	return apisocket.Path(apisocket.CityFolder(cityPath))
}

// supervisorAPIEndpoint resolves how gc's own commands reach the supervisor's
// API: over its socket when the socket file is there (socketPath set),
// otherwise over the TCP base URL supervisorAPIBaseURLHook resolves, which is
// the legacy listener while legacy_tcp_listener is on, or an older supervisor
// still running before its restart. That fallback goes with the setting.
func supervisorAPIEndpoint() (baseURL, socketPath string, err error) {
	if path := supervisorAPISocketPath(); apisocket.Present(path) {
		return apisocket.BaseURL, path, nil
	}
	baseURL, err = supervisorAPIBaseURLHook()
	return baseURL, "", err
}

// standaloneAPIEndpoint resolves how gc's commands reach a standalone
// controller's API: over the city's socket when it is there, otherwise over
// its [api] TCP port while [api] legacy_tcp_listener is on. ok is false when
// neither serves.
func standaloneAPIEndpoint(cfg *config.City, cityPath string) (baseURL, socketPath string, ok bool) {
	if path := cityAPISocketPath(cityPath); apisocket.Present(path) {
		return apisocket.BaseURL, path, true
	}
	if cfg.API.Port <= 0 || !cfg.API.LegacyTCPListenerEnabled() {
		return "", "", false
	}
	return standaloneAPIBaseURL(cfg), "", true
}

// endpointTransport is the HTTP transport for an endpoint: the API socket's
// when socketPath is set, else nil (the default network transport).
func endpointTransport(socketPath string) http.RoundTripper {
	if socketPath == "" {
		return nil
	}
	return apisocket.Transport(socketPath)
}

// apiClientAt returns an API client (city scoped when cityName is set) for an
// endpoint that supervisorAPIEndpoint or standaloneAPIEndpoint resolved.
func apiClientAt(baseURL, socketPath, cityName string) *api.Client {
	switch {
	case socketPath != "" && cityName == "":
		return api.NewSocketClient(socketPath)
	case socketPath != "":
		return api.NewCityScopedSocketClient(socketPath, cityName)
	case cityName == "":
		return api.NewClient(baseURL)
	default:
		return api.NewCityScopedClient(baseURL, cityName)
	}
}

// supervisorAPIClient returns a client for the supervisor's API (city scoped
// when cityName is set) at supervisorAPIEndpoint.
func supervisorAPIClient(cityName string) (*api.Client, error) {
	baseURL, socketPath, err := supervisorAPIEndpoint()
	if err != nil {
		return nil, err
	}
	return apiClientAt(baseURL, socketPath, cityName), nil
}

// standaloneAPIClient returns a per-city client for a standalone controller's
// API at standaloneAPIEndpoint. Nil when neither its socket nor its TCP port
// serves.
func standaloneAPIClient(cfg *config.City, cityPath string) *api.Client {
	baseURL, socketPath, ok := standaloneAPIEndpoint(cfg, cityPath)
	if !ok {
		return nil
	}
	return apiClientAt(baseURL, socketPath, standaloneControllerCityName(cfg, cityPath))
}

// effectiveAPISocketPath is the socket a pack command should use for the
// city at cityPath: a live standalone controller's own socket, else the
// supervisor's. Empty when neither socket is there.
func effectiveAPISocketPath(cityPath string, cfg *config.City) string {
	if cfg != nil && cfg.API.Port > 0 && controllerAlive(cityPath) != 0 {
		if path := cityAPISocketPath(cityPath); apisocket.Present(path) {
			return path
		}
	}
	if path := supervisorAPISocketPath(); apisocket.Present(path) {
		return path
	}
	return ""
}
