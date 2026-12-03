package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// stubDashboardOpen replaces the browser-open hook with a recorder for the
// duration of the test and returns a function that reports what was opened
// ("" if nothing was).
func stubDashboardOpen(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var opened string
	old := openDashboardURLHook
	openDashboardURLHook = func(target string) error {
		mu.Lock()
		defer mu.Unlock()
		opened = target
		return nil
	}
	t.Cleanup(func() { openDashboardURLHook = old })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return opened
	}
}

// stubDashboardTerminal makes gc dashboard see (or not see) a terminal on its
// standard output.
func stubDashboardTerminal(t *testing.T, isTerminal bool) {
	t.Helper()
	old := dashboardOutputIsTerminal
	dashboardOutputIsTerminal = func(io.Writer) bool { return isTerminal }
	t.Cleanup(func() { dashboardOutputIsTerminal = old })
}

// isolateDashboard gives the test its own gc home with no supervisor and no
// city, and resets the global city flags.
func isolateDashboard(t *testing.T) {
	t.Helper()
	configureIsolatedRuntimeEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv(apisocket.EnvVar, "")
	oldAlive := supervisorAliveHook
	oldCityFlag := cityFlag
	oldRigFlag := rigFlag
	t.Cleanup(func() {
		supervisorAliveHook = oldAlive
		cityFlag = oldCityFlag
		rigFlag = oldRigFlag
	})
	supervisorAliveHook = func() int { return 0 }
	cityFlag = ""
	rigFlag = ""
}

// runDashboardToEnd runs gc dashboard with args and fails the test if it does
// not end on its own.
func runDashboardToEnd(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	out, errOut := newSyncBuffer(), newSyncBuffer()
	cmd := newDashboardCmd(out, errOut)
	cmd.SetArgs(args)
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- cmd.ExecuteContext(ctx) }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		cancel()
		<-done
		t.Fatalf("gc dashboard %v did not end on its own; stdout %q", args, out.String())
	}
	return out.String(), errOut.String(), err
}

// TestDashboardWithoutATerminalPrintsOneLineAndEnds pins mark D2 as ruled:
// with no terminal on standard output (an agent running it from the skill),
// gc dashboard, its --no-open form and its second name "serve" each print one
// line that names the command to run in a terminal, open nothing, serve
// nothing and end.
func TestDashboardWithoutATerminalPrintsOneLineAndEnds(t *testing.T) {
	isolateDashboard(t)
	supervisorAliveHook = func() int { return 4242 }
	opened := stubDashboardOpen(t)
	stubDashboardTerminal(t, false)

	for _, args := range [][]string{nil, {"--no-open"}, {"serve"}, {"serve", "--no-open"}} {
		stdout, stderr, err := runDashboardToEnd(t, args...)
		if err != nil {
			t.Fatalf("gc dashboard %v: %v", args, err)
		}
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], `"gc dashboard"`) || !strings.Contains(lines[0], "terminal") {
			t.Fatalf("gc dashboard %v without a terminal printed %q, want one line naming \"gc dashboard\" and a terminal", args, stdout)
		}
		if strings.Contains(stdout+stderr, "http://") {
			t.Fatalf("gc dashboard %v without a terminal printed an address: %q", args, stdout+stderr)
		}
	}
	if got := opened(); got != "" {
		t.Fatalf("gc dashboard without a terminal opened %q, want nothing", got)
	}
}

// TestDashboardSeesTheTerminalBehindGcsStdoutWriter pins that the terminal
// check looks through the writer gc wraps os.Stdout in, so a person at a
// terminal gets the dashboard and not the no-terminal line.
func TestDashboardSeesTheTerminalBehindGcsStdoutWriter(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() //nolint:errcheck
	defer w.Close() //nolint:errcheck
	old := dashboardIsTerminalFD
	dashboardIsTerminalFD = func(fd int) bool { return fd == int(w.Fd()) }
	t.Cleanup(func() { dashboardIsTerminalFD = old })

	if !dashboardStdoutIsTerminal(&switchableWriter{target: w}) {
		t.Fatal("the terminal check did not reach the file behind gc's stdout writer")
	}
	if dashboardStdoutIsTerminal(&switchableWriter{target: io.Discard}) || dashboardStdoutIsTerminal(io.Discard) {
		t.Fatal("the terminal check took a writer with no file behind it for a terminal")
	}
}

func TestDashboardSaysHowToStartTheSupervisorWhenNoneRuns(t *testing.T) {
	isolateDashboard(t)
	opened := stubDashboardOpen(t)
	stubDashboardTerminal(t, true)

	stdout, _, err := runDashboardToEnd(t)
	if err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if !strings.Contains(stdout, "gc supervisor start") || strings.Contains(stdout, "http://") {
		t.Fatalf("gc dashboard with no supervisor printed %q, want how to start it and no address", stdout)
	}
	if got := opened(); got != "" {
		t.Fatalf("gc dashboard with no supervisor opened %q, want nothing", got)
	}
}

// TestDashboardNamesAMissingSupervisorOrSocketWithOrWithoutATerminal pins
// order 2 of the first review's fix round: gc dashboard finds out whether a
// dashboard can be served before it checks for a terminal, so with no
// supervisor running, or with a running supervisor whose socket is missing
// and that has no TCP address, the caller gets that case's own line whether
// standard output is a terminal or not.
func TestDashboardNamesAMissingSupervisorOrSocketWithOrWithoutATerminal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
		want  func() string
	}{
		{
			name:  "no supervisor",
			setup: func(*testing.T) {},
			want: func() string {
				return "The dashboard needs the gc supervisor; start it with \"gc supervisor start\", then run \"gc dashboard\" again.\n"
			},
		},
		{
			name: "supervisor without its socket",
			setup: func(t *testing.T) {
				supervisorAliveHook = func() int { return 4242 }
				if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nlegacy_tcp_listener = false\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: func() string {
				return "The supervisor runs, but its API socket is not at " + supervisorAPISocketPath() +
					"; restart it (\"gc supervisor stop\", then \"gc supervisor start\"), then run \"gc dashboard\" again.\n"
			},
		},
	} {
		for _, terminal := range []bool{true, false} {
			for _, args := range [][]string{nil, {"--no-open"}} {
				t.Run(fmt.Sprintf("%s/terminal=%t/%v", tc.name, terminal, args), func(t *testing.T) {
					isolateDashboard(t)
					opened := stubDashboardOpen(t)
					stubDashboardTerminal(t, terminal)
					tc.setup(t)
					if apisocket.Present(supervisorAPISocketPath()) {
						t.Fatalf("the supervisor's socket is at %s; the test needs it missing", supervisorAPISocketPath())
					}

					stdout, stderr, err := runDashboardToEnd(t, args...)
					if err != nil {
						t.Fatalf("gc dashboard %v: %v", args, err)
					}
					if want := tc.want(); stdout != want {
						t.Fatalf("gc dashboard %v printed %q (stderr %q), want %q", args, stdout, stderr, want)
					}
					if got := opened(); got != "" {
						t.Fatalf("gc dashboard %v opened %q, want nothing", args, got)
					}
				})
			}
		}
	}
}

func TestDashboardUpstreamFollowsTheAPIOverride(t *testing.T) {
	isolateDashboard(t)
	up, err := resolveDashboardUpstream("http://127.0.0.1:9999/")
	if err != nil {
		t.Fatalf("resolveDashboardUpstream: %v", err)
	}
	if up.base != "http://127.0.0.1:9999" || up.transport == nil {
		t.Fatalf("upstream = %+v, want the --api address", up)
	}
}

// TestDashboardInAStandaloneCitySaysTheDashboardNeedsTheSupervisor pins that
// a city run by its own controller, with no supervisor, gets the start hint:
// only the supervisor serves the dashboard's page.
func TestDashboardInAStandaloneCitySaysTheDashboardNeedsTheSupervisor(t *testing.T) {
	isolateDashboard(t)
	opened := stubDashboardOpen(t)
	stubDashboardTerminal(t, true)
	cityDir := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(cityDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\nname = \"alpha\"\n\n[api]\nport = 9123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cityFlag = cityDir

	if _, err := resolveDashboardUpstream(""); err == nil {
		t.Fatal("resolveDashboardUpstream in a standalone city = nil error, want none to serve")
	}
	stdout, _, err := runDashboardToEnd(t)
	if err != nil {
		t.Fatalf("gc dashboard: %v", err)
	}
	if !strings.Contains(stdout, "gc supervisor start") || strings.Contains(stdout, "http://") {
		t.Fatalf("gc dashboard in a standalone city printed %q, want how to start the supervisor", stdout)
	}
	if got := opened(); got != "" {
		t.Fatalf("gc dashboard in a standalone city opened %q, want nothing", got)
	}
}

// TestDashboardUpstreamUsesASupervisorsTCPAddressUntilItHasASocket pins that
// a running supervisor with no socket yet (one not restarted onto this
// version) is reached over its TCP address.
func TestDashboardUpstreamUsesASupervisorsTCPAddressUntilItHasASocket(t *testing.T) {
	isolateDashboard(t)
	supervisorAliveHook = func() int { return 4242 }

	up, err := resolveDashboardUpstream("")
	if err != nil {
		t.Fatalf("resolveDashboardUpstream: %v", err)
	}
	want, err := supervisorAPIBaseURL()
	if err != nil {
		t.Fatal(err)
	}
	if up.base != strings.TrimRight(want, "/") {
		t.Fatalf("upstream base = %q, want the supervisor's TCP address %q", up.base, want)
	}
}
