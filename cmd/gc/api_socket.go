package main

import (
	"fmt"
	"io"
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

// supervisorAPIClientVia returns a client for the supervisor's API (city
// scoped when cityName is set): over the supervisor's socket when it is
// there, otherwise over the TCP base URL that baseURL resolves, which is the
// legacy listener while legacy_tcp_listener is on, or an older supervisor
// still running before its restart. That fallback goes with the setting.
func supervisorAPIClientVia(baseURL func() (string, error), cityName string) (*api.Client, error) {
	if path := supervisorAPISocketPath(); apisocket.Present(path) {
		if cityName == "" {
			return api.NewSocketClient(path), nil
		}
		return api.NewCityScopedSocketClient(path, cityName), nil
	}
	url, err := baseURL()
	if err != nil {
		return nil, err
	}
	if cityName == "" {
		return api.NewClient(url), nil
	}
	return api.NewCityScopedClient(url, cityName), nil
}

// standaloneAPIClient returns a per-city client for a standalone controller's
// API: over the city's socket when it is there, otherwise over its [api] TCP
// port while [api] legacy_tcp_listener is on. Nil when neither serves.
func standaloneAPIClient(cfg *config.City, cityPath string) *api.Client {
	name := standaloneControllerCityName(cfg, cityPath)
	if path := cityAPISocketPath(cityPath); apisocket.Present(path) {
		return api.NewCityScopedSocketClient(path, name)
	}
	if cfg.API.Port <= 0 || !cfg.API.LegacyTCPListenerEnabled() {
		return nil
	}
	return api.NewCityScopedClient(standaloneAPIBaseURL(cfg), name)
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
