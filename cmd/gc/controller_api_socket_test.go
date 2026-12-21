//go:build (linux && !android) || (darwin && !ios)

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// standaloneAPICity makes a city folder whose [api] port is a free loopback
// port, plus legacy (nil = absent) and any services. run runs its standalone
// controller in the calling goroutine until it stops and returns its code.
func standaloneAPICity(t *testing.T, legacy *bool, services ...config.Service) (dir, port string, run func(stdout, stderr io.Writer) int) {
	t.Helper()
	t.Setenv(apisocket.EnvVar, "")
	dir = shortSocketTempDir(t, "gc-api-sock-")
	if err := os.MkdirAll(filepath.Join(dir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	port = freeLoopbackPort(t)
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test"},
		Beads:     config.BeadsConfig{Provider: "file"},
		API:       config.APIConfig{Port: portNum, LegacyTCPListener: legacy},
		Services:  services,
	}
	tomlPath := writeCityTOML(t, dir, "test")
	buildFn := func(_ *config.City, _ runtime.Provider, _ beads.Store) DesiredStateResult {
		return DesiredStateResult{State: map[string]TemplateParams{}}
	}
	return dir, port, func(stdout, stderr io.Writer) int {
		return runController(dir, nil, tomlPath, cfg, "", buildFn, nil, runtime.NewFake(), nil, nil, nil, nil, events.Discard, nil, stdout, stderr)
	}
}

// startStandaloneControllerWithAPI runs a standalone controller for a
// standaloneAPICity and waits until its API socket exists.
func startStandaloneControllerWithAPI(t *testing.T, legacy *bool, services ...config.Service) (dir, port string, stderr *lockedBuffer) {
	t.Helper()
	dir, port, run := standaloneAPICity(t, legacy, services...)
	var stdout lockedBuffer
	stderr = &lockedBuffer{}
	done := make(chan struct{})
	go func() {
		run(&stdout, stderr)
		close(done)
	}()
	t.Cleanup(func() {
		tryStopController(dir, &bytes.Buffer{})
		awaitClose(t, done, "controller to exit after stop")
	})
	waitForController(t, dir)
	path := apisocket.Path(apisocket.CityFolder(dir))
	awaitCond(t, func() bool { return apisocket.Present(path) }, "the controller's API socket")
	return dir, port, stderr
}

func TestStandaloneControllerServesItsAPIOnAnOwnerOnlySocket(t *testing.T) {
	off := false
	dir, port, stderr := startStandaloneControllerWithAPI(t, &off)
	path := apisocket.Path(apisocket.CityFolder(dir))

	folder, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if got := folder.Mode().Perm(); got != 0o700 {
		t.Fatalf("socket folder mode = %o, want 700", got)
	}
	cities, err := api.NewSocketClient(path).ListCities()
	if err != nil {
		t.Fatalf("ListCities over the city's socket: %v; stderr=%q", err, stderr.String())
	}
	if len(cities) != 1 || cities[0].Name != "test" {
		t.Fatalf("cities = %+v, want the one city", cities)
	}
	if portAnswers(port) {
		t.Fatalf("something answers on the city's api port %s with legacy_tcp_listener = false", port)
	}
	if strings.Contains(stderr.String(), "legacy_tcp_listener") {
		t.Fatalf("stderr = %q, want no legacy warning with the listener off", stderr.String())
	}
}

func TestStandaloneControllerKeepsItsTCPListenerByDefault(t *testing.T) {
	dir, port, stderr := startStandaloneControllerWithAPI(t, nil)
	awaitCond(t, func() bool { return portAnswers(port) }, "the city's api port")
	if _, err := api.NewSocketClient(apisocket.Path(apisocket.CityFolder(dir))).ListCities(); err != nil {
		t.Fatalf("ListCities over the socket beside TCP: %v", err)
	}
	awaitCond(t, func() bool { return strings.Contains(stderr.String(), "legacy_tcp_listener") },
		"the warning that names legacy_tcp_listener")
}
