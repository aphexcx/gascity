//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/supervisor"
	"github.com/gastownhall/gascity/test/tmuxtest"
)

// scratchTmuxServer hands out one made-up tmux socket under the test binary's
// private TMUX_TMPDIR and names it in the test's output. It refuses to run on
// any other socket: these tests stop sessions and servers, so a socket a real
// city could hold must never reach them.
func scratchTmuxServer(t *testing.T) (*tmuxtest.Guard, *tmux.Tmux) {
	t.Helper()
	guard := tmuxtest.NewGuard(t)
	name, root := guard.SocketName(), os.Getenv("TMUX_TMPDIR")
	if !strings.HasPrefix(name, "gctest-") || root == "" || filepath.Clean(root) == "/tmp" {
		t.Fatalf("refusing to run on tmux socket %q under TMUX_TMPDIR %q: not a scratch socket", name, root)
	}
	t.Logf("tmux socket used: %s", filepath.Join(root, fmt.Sprintf("tmux-%d", os.Getuid()), name))
	cfg := tmux.DefaultConfig()
	cfg.SocketName = name
	return guard, tmux.NewTmuxWithConfig(cfg)
}

// scratchCity writes a bootstrapped city with a file bead store and no agents.
// An empty socket leaves [session] socket unset, so the city's name picks it.
func scratchCity(t *testing.T, name, socket string) (string, *config.City) {
	t.Helper()
	clearInheritedBeadsEnv(t)
	t.Setenv("GC_SESSION", "tmux")
	cityPath := filepath.Join(shortSocketTempDir(t, "gc-owner-"), name)
	if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[workspace]\nname = %q\n\n[beads]\nprovider = \"file\"\n\n[daemon]\nshutdown_timeout = \"100ms\"\n\n[session]\nprovider = \"tmux\"\n", name)
	if socket != "" {
		body += fmt.Sprintf("socket = %q\n", socket)
	}
	body += "\n[orders]\nskip = [\"beads-health\", \"cross-rig-deps\", \"gate-sweep\", \"jsonl-export\", \"reaper\", \"order-tracking-sweep\", \"orphan-sweep\", \"prune-branches\", \"spawn-storm-detect\", \"wisp-compact\"]\n"
	tomlPath := filepath.Join(cityPath, "city.toml")
	if err := os.WriteFile(tomlPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(osFS{}, tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	return cityPath, cfg
}

// startLegacySession starts a session the way a gc without ownership marks
// did: the city travels only in the session's GC_CITY_PATH.
func startLegacySession(t *testing.T, tm *tmux.Tmux, cityPath, name string) {
	t.Helper()
	env := citylayout.CityRuntimeEnvMap(cityPath)
	env["GC_SESSION_ID"] = "gc-" + name
	env["GC_INSTANCE_TOKEN"] = "token-" + name
	if err := tm.NewSessionWithCommandAndEnv(name, cityPath, "exec sleep 300", env); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
}

func scratchCityProvider(t *testing.T, cfg *config.City, cityPath string) runtime.Provider {
	t.Helper()
	sp, err := newSessionProviderForCityByName(cfg, "tmux", cfg.Session, loadedCityName(cfg, cityPath), cityPath)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

func requireSessionsUntouched(t *testing.T, tm *tmux.Tmux, names ...string) {
	t.Helper()
	for _, name := range names {
		if alive, err := tm.HasSession(name); err != nil || !alive {
			t.Errorf("session %q of the first city is gone: alive=%v error=%v", name, alive, err)
			continue
		}
		env, err := tm.GetAllEnvironment(name)
		if err != nil {
			t.Errorf("reading %q: %v", name, err)
			continue
		}
		for key := range env {
			if strings.HasPrefix(key, "GC_DRAIN") {
				t.Errorf("session %q of the first city was marked %s", name, key)
			}
		}
	}
}

// runScratchCity drives one whole controller life of a city: adoption, the
// startup reconcile, then a full (not preserving) shutdown.
func runScratchCity(t *testing.T, cityPath string, cfg *config.City, sp runtime.Provider) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var out, errOut lockedBuffer
	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath: cityPath,
		CityName: loadedCityName(cfg, cityPath),
		TomlPath: filepath.Join(cityPath, "city.toml"),
		Cfg:      cfg,
		SP:       sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops:      newDrainOps(sp),
		Rec:       events.Discard,
		OnStarted: cancel,
		Stdout:    &out,
		Stderr:    &errOut,
	})
	cr.run(ctx)
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("city did not start in time\nstdout: %s\nstderr: %s", out.String(), errOut.String())
	}
	t.Logf("city %s stdout:\n%s", filepath.Base(cityPath), out.String())
	return out.String(), errOut.String()
}

// Rule 1: ownership is proven per session. A second city on the same socket
// lists, adopts, drains and stops none of the first city's sessions.
func TestSecondCityOnTheSameSocketLeavesTheFirstAlone(t *testing.T) {
	guard, tm := scratchTmuxServer(t)
	firstPath, firstCfg := scratchCity(t, "alpha", guard.SocketName())
	secondPath, secondCfg := scratchCity(t, "beta", guard.SocketName())
	startLegacySession(t, tm, firstPath, "one")
	startLegacySession(t, tm, firstPath, "two")
	first := scratchCityProvider(t, firstCfg, firstPath)
	second := scratchCityProvider(t, secondCfg, secondPath)

	if names, err := second.ListRunning(""); len(names) != 0 {
		t.Errorf("second city lists %v (error %v), want none of the first city's sessions", names, err)
	}
	if second.IsRunning("one") {
		t.Error("second city takes the first city's session \"one\" for its own")
	}
	if names, err := first.ListRunning(""); err != nil || len(names) != 2 {
		t.Errorf("first city lists %v (error %v), want its own two", names, err)
	}

	store := beads.NewMemStore()
	front := sessionFrontDoor(store)
	var stderr bytes.Buffer
	result, _ := runAdoptionBarrier(secondPath, front, second, secondCfg, "beta", clock.Real{}, &stderr, false)
	infos, err := front.ListAll(session.ListAllOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Adopted != 0 || result.Total != 0 || len(infos) != 0 {
		t.Errorf("second city adopted %d of %d sessions and wrote %d records, want none", result.Adopted, result.Total, len(infos))
	}
	if lines := strings.Split(strings.TrimSpace(stderr.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], firstPath) {
		t.Errorf("adoption log = %q, want one line that names the first city", stderr.String())
	}

	// The stop roads by name: a drain mark, an interrupt, a kill, a sweep.
	_ = newDrainOps(second).setDrain("one")
	_ = second.Interrupt("one")
	_ = second.Stop("one")
	gracefulStopAll([]string{"one", "two"}, second, 0, events.Discard, secondCfg, beads.SessionStore{Store: store}, io.Discard, io.Discard)
	requireSessionsUntouched(t, tm, "one", "two")

	// A session of the second city that an older gc put beside them is only its
	// own.
	startLegacySession(t, tm, secondPath, "three")
	if names, err := second.ListRunning(""); err != nil || !slices.Equal(names, []string{"three"}) {
		t.Errorf("second city lists %v (error %v), want its own session only", names, err)
	}
	if names, err := first.ListRunning(""); err != nil || slices.Contains(names, "three") {
		t.Errorf("first city lists %v (error %v), want none of the second's", names, err)
	}
	// A name the first city holds is taken, not recycled.
	if err := second.Start(context.Background(), "one", runtime.Config{WorkDir: secondPath, Command: "exec sleep 300", ProcessNames: []string{"no-such-agent"}}); err == nil {
		t.Error("second city started a session under a name the first city holds")
	}
	requireSessionsUntouched(t, tm, "one", "two")
}

// Rule 2: a start on a socket in use is refused in one line, on each road
// that starts a city, by the explicit socket and by the city's name.
func TestStartOnASocketInUseIsRefused(t *testing.T) {
	roads := map[string]func(*testing.T, string) string{
		"gc register": func(t *testing.T, cityPath string) string {
			prev := registerCityWithSupervisorTestHook
			registerCityWithSupervisorTestHook = func(string, string, io.Writer, io.Writer) (bool, int) {
				t.Error("gc register reached the registry")
				return true, 0
			}
			t.Cleanup(func() { registerCityWithSupervisorTestHook = prev })
			var stdout, stderr lockedBuffer
			if code := registerCityWithSupervisorNamed(cityPath, "", &stdout, &stderr, "gc register", false); code == 0 {
				t.Errorf("gc register exited 0, want a refusal; stdout: %s", stdout.String())
			}
			return stderr.String()
		},
		"gc start": func(t *testing.T, cityPath string) string {
			var stdout, stderr lockedBuffer
			if code := doStartStandalone([]string{cityPath}, false, &stdout, &stderr); code == 0 {
				t.Errorf("gc start exited 0, want a refusal; stdout: %s", stdout.String())
			}
			return stderr.String()
		},
		"gc supervisor run": func(t *testing.T, cityPath string) string {
			reg := supervisor.NewRegistry(supervisor.RegistryPath())
			if err := reg.Register(cityPath, filepath.Base(cityPath)); err != nil {
				t.Fatal(err)
			}
			cities := newCityRegistry()
			var stdout, stderr lockedBuffer
			reconcileCities(context.Background(), reg, cities, supervisor.PublicationConfig{}, &stdout, &stderr)
			var started []*managedCity
			cities.ReadCallback(func(running map[string]*managedCity, _ map[string]cityInitProgress, _ map[string]*initFailRecord, _ map[string]*panicRecord) {
				for _, mc := range running {
					started = append(started, mc)
				}
			})
			for _, mc := range started {
				t.Error("the supervisor started the city")
				if err := stopManagedCity(mc, cityPath, io.Discard); err != nil {
					t.Error(err)
				}
				_ = mc.closer.Close()
			}
			return stderr.String()
		},
	}
	for road, start := range roads {
		for _, by := range []string{"socket", "name"} {
			t.Run(road+"/by "+by, func(t *testing.T) {
				guard, tm := scratchTmuxServer(t)
				t.Setenv("GC_HOME", t.TempDir())
				t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
				name, socket := "beta", guard.SocketName()
				if by == "name" {
					name, socket = guard.SocketName(), ""
				}
				secondPath, _ := scratchCity(t, name, socket)
				firstPath, _ := scratchCity(t, "alpha", guard.SocketName())
				startLegacySession(t, tm, firstPath, "one")

				stderr := start(t, secondPath)
				refused := false
				for _, line := range strings.Split(stderr, "\n") {
					refused = refused || (strings.Contains(line, guard.SocketName()) && strings.Contains(line, firstPath) && strings.Contains(line, "[session] socket"))
				}
				if !refused {
					t.Errorf("no single line names the socket, the first city's path and [session] socket:\n%s", stderr)
				}
				requireSessionsUntouched(t, tm, "one")
				names, err := tm.ListSessions()
				if err != nil || !slices.Equal(names, []string{"one"}) {
					t.Errorf("sessions on the socket = %v (error %v), want only the first city's", names, err)
				}
			})
		}
	}
}

// Rules 1 and 3: a whole controller life of a second city on the socket, with
// a full shutdown, leaves the first city's sessions and the server alive.
func TestSecondCityShutdownLeavesTheFirstCityAndItsServer(t *testing.T) {
	guard, tm := scratchTmuxServer(t)
	firstPath, _ := scratchCity(t, "alpha", guard.SocketName())
	secondPath, secondCfg := scratchCity(t, "beta", guard.SocketName())
	startLegacySession(t, tm, firstPath, "one")
	startLegacySession(t, tm, firstPath, "two")
	second := scratchCityProvider(t, secondCfg, secondPath)
	startLegacySession(t, tm, secondPath, "three")

	stdout, _ := runScratchCity(t, secondPath, secondCfg, second)

	requireSessionsUntouched(t, tm, "one", "two")
	if alive, _ := tm.HasSession("three"); alive {
		t.Error("the second city's shutdown left its own session")
	}
	if strings.Contains(stdout, "Adopted 2") || strings.Contains(stdout, "Adopted 3") || strings.Contains(stdout, "'one'") || strings.Contains(stdout, "'two'") {
		t.Errorf("the second city acted on the first city's sessions:\n%s", stdout)
	}

	// gc stop without a controller, by a second city that wants a session of
	// the same name.
	oldFactory := sessionProviderForStopCity
	t.Cleanup(func() { sessionProviderForStopCity = oldFactory })
	sessionProviderForStopCity = func(*config.City, string) (runtime.Provider, error) { return second, nil }
	overrideShutdownBeadsProviderForStop(t, func(string) error { return nil })
	stopCfg := *secondCfg
	stopCfg.Agents = []config.Agent{{Name: "one", MaxActiveSessions: intPtr(1)}}
	var out, errOut lockedBuffer
	code := cmdStopBody(secondPath, &stopCfg, true, &out, &errOut)
	t.Logf("gc stop: code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	requireSessionsUntouched(t, tm, "one", "two")
}

// Rule 5: a restarted supervisor adopts its own sessions, those of this gc and
// those a gc without ownership marks started.
func TestRestartAdoptsTheCitysOwnSessions(t *testing.T) {
	guard, tm := scratchTmuxServer(t)
	cityPath, cfg := scratchCity(t, "alpha", guard.SocketName())
	startLegacySession(t, tm, cityPath, "old-gc")
	sp := scratchCityProvider(t, cfg, cityPath)
	if err := sp.Start(context.Background(), "new-gc", runtime.Config{WorkDir: cityPath, Command: "exec sleep 300"}); err != nil {
		t.Fatal(err)
	}

	// The restart: a fresh provider, a fresh store, nothing kept in memory.
	restarted := scratchCityProvider(t, cfg, cityPath)
	front := sessionFrontDoor(beads.NewMemStore())
	result, passed := runAdoptionBarrier(cityPath, front, restarted, cfg, "alpha", clock.Real{}, io.Discard, false)
	if result.Adopted != 2 || !passed {
		t.Errorf("restart adopted %d session(s) (passed=%v), want its own 2", result.Adopted, passed)
	}
	for _, name := range []string{"old-gc", "new-gc"} {
		if !restarted.IsRunning(name) {
			t.Errorf("restarted city does not see its own session %q", name)
		}
	}
}
