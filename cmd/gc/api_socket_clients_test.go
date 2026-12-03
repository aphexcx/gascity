//go:build (linux && !android) || (darwin && !ios)

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// serveAPISocketOnly serves an API mux answering for cities on the owner-only
// socket in folder and nowhere else.
func serveAPISocketOnly(t *testing.T, folder string, cities []api.CityInfo) string {
	t.Helper()
	sm := api.NewSupervisorMux(fakeDashResolver{cities: cities}, nil, false, "test", "", time.Now())
	lis, path, err := apisocket.Listen(folder, nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	go sm.Serve(lis) //nolint:errcheck
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sm.Shutdown(ctx)
	})
	return path
}

// supervisorOnSocketOnly sets up a gc home whose supervisor.toml turns the TCP
// listener off (its port is free, so a TCP dial fails) and whose supervisor
// API is served on the socket alone, with one registered, running city. It
// returns the city's path and the socket's path.
func supervisorOnSocketOnly(t *testing.T) (cityPath, socketPath string) {
	t.Helper()
	gcHome := shortTempDir(t, "gc-home-")
	t.Setenv("GC_HOME", gcHome)
	t.Setenv("XDG_RUNTIME_DIR", shortTempDir(t, "gc-run-"))
	t.Setenv(apisocket.EnvVar, "")
	t.Setenv("GC_API_BASE_URL", "")
	t.Setenv("GC_NO_API", "")
	// Port 1: nothing listens there, so a TCP dial fails at once.
	if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nport = 1\nlegacy_tcp_listener = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cityPath = filepath.Join(shortTempDir(t, "gc-city-"), "bright-lights")
	if err := os.MkdirAll(cityPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"bright-lights\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := supervisor.NewRegistry(supervisor.RegistryPath()).Register(cityPath, "bright-lights"); err != nil {
		t.Fatal(err)
	}
	socketPath = serveAPISocketOnly(t, apisocket.SupervisorFolder(gcHome), []api.CityInfo{{
		Name: "bright-lights", Path: cityPath, Running: true, Status: "running", Error: "the last start said hello",
	}})
	oldAlive := supervisorAliveHook
	supervisorAliveHook = func() int { return 4242 }
	t.Cleanup(func() { supervisorAliveHook = oldAlive })
	return cityPath, socketPath
}

func TestSupervisorCityHelpersReachTheAPIOverTheSocketWithTCPOff(t *testing.T) {
	cityPath, _ := supervisorOnSocketOnly(t)

	running, status, known := supervisorCityRunning(cityPath)
	if !known || !running || status != "running" {
		t.Fatalf("supervisorCityRunning = %v %q %v, want running and known", running, status, known)
	}
	if got := supervisorCityError(cityPath); got != "the last start said hello" {
		t.Fatalf("supervisorCityError = %q, want the city's error from the API", got)
	}
	if info, ok := supervisorCityInfo(cityPath); !ok || info.Name != "bright-lights" {
		t.Fatalf("supervisorCityInfo (gc reload) = %+v %v, want the city", info, ok)
	}
	client := supervisorCityAPIClient(cityPath)
	if client == nil {
		t.Fatal("supervisorCityAPIClient = nil, want the city's client over the socket")
	}
	if cities, err := client.ListCities(); err != nil || len(cities) != 1 {
		t.Fatalf("the city client's ListCities = %v, %v; want one city over the socket", cities, err)
	}
	if !supervisorAPIReachable() {
		t.Fatal("supervisorAPIReachable (gc supervisor start/status) = false, want true over the socket")
	}
}

func TestAPIClientRoutesASupervisorManagedCityOverTheSocketWithTCPOff(t *testing.T) {
	cityPath, _ := supervisorOnSocketOnly(t)
	oldControllerAlive := apiRouteControllerAliveHook
	apiRouteControllerAliveHook = func(string) int { return 0 }
	t.Cleanup(func() { apiRouteControllerAliveHook = oldControllerAlive })

	client := apiClient(cityPath)
	if client == nil {
		t.Fatal("apiClient = nil, want the supervisor-managed client over the socket")
	}
	if _, err := client.ListCities(); err != nil {
		t.Fatalf("apiClient's ListCities: %v", err)
	}
}

func TestEventsScopeReachesTheSupervisorOverTheSocketWithTCPOff(t *testing.T) {
	supervisorOnSocketOnly(t)
	t.Chdir(t.TempDir())

	scope, err := resolveEventsScope("")
	if err != nil {
		t.Fatalf("resolveEventsScope: %v", err)
	}
	gen, err := scope.client()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := gen.GetV0CitiesWithResponse(context.Background())
	if err != nil {
		t.Fatalf("gc events' client over the socket: %v", err)
	}
	if resp.StatusCode() != 200 {
		t.Fatalf("gc events' client got %d, want 200", resp.StatusCode())
	}
}

func TestPackCommandsGetTheAPISocketWithTCPOff(t *testing.T) {
	_, socketPath := supervisorOnSocketOnly(t)
	dir := t.TempDir()
	sourceDir := filepath.Join(dir, "pack", "commands", "status")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(sourceDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"socket=$GC_API_SOCKET\"\necho \"apibase=$GC_API_BASE_URL\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := config.DiscoveredCommand{
		BindingName: "gs", PackName: "mypack", Command: []string{"status"},
		RunScript: script, PackDir: filepath.Join(dir, "pack"), SourceDir: sourceDir,
	}
	var stdout, stderr bytes.Buffer
	if code := runDiscoveredCommand(entry, dir, "testcity", nil, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "socket="+socketPath+"\n") {
		t.Fatalf("stdout = %q, want GC_API_SOCKET=%s", stdout.String(), socketPath)
	}
	if !strings.Contains(stdout.String(), "apibase=\n") {
		t.Fatalf("stdout = %q, want no GC_API_BASE_URL with the TCP listener off", stdout.String())
	}
}

func TestStandaloneControllerClientUsesTheCitysSocket(t *testing.T) {
	dir := shortTempDir(t, "gc-city-")
	writeCityTOMLForRoute(t, dir, "[workspace]\nname = \"t\"\n[api]\nport = 9443\nlegacy_tcp_listener = false\n")
	if got := standaloneControllerClient(dir); got != nil {
		t.Fatal("standaloneControllerClient with no socket and the TCP listener off = non-nil, want nil")
	}
	serveAPISocketOnly(t, apisocket.CityFolder(dir), []api.CityInfo{{Name: "t", Path: dir, Running: true}})
	client := standaloneControllerClient(dir)
	if client == nil {
		t.Fatal("standaloneControllerClient = nil, want the city's socket client")
	}
	if cities, err := client.ListCities(); err != nil || len(cities) != 1 {
		t.Fatalf("ListCities over the city's socket = %v, %v", cities, err)
	}
}

func TestDashboardNamesTheTCPSettingWhenTheListenerIsOff(t *testing.T) {
	supervisorOnSocketOnly(t)
	_, err := resolveDashboardAPI("", nil, "")
	if err == nil || !strings.Contains(err.Error(), "legacy_tcp_listener") {
		t.Fatalf("resolveDashboardAPI = %v, want an error that names legacy_tcp_listener", err)
	}
}

// TestSessionsInheritTheAPISocket pins that a session started by a supervisor
// or controller receives GC_API_SOCKET, the documented way for a script that
// runs as the city's account to reach the API.
func TestSessionsInheritTheAPISocket(t *testing.T) {
	t.Setenv(apisocket.EnvVar, "/home/city/.gc/api/api.sock")
	if got := passthroughEnv()[apisocket.EnvVar]; got != "/home/city/.gc/api/api.sock" {
		t.Fatalf("passthroughEnv()[%s] = %q, want the socket path", apisocket.EnvVar, got)
	}
}
