//go:build acceptance_a

// Dashboard acceptance tests.
//
// gc dashboard serves the supervisor's dashboard on a local port of its own,
// behind a one-time token, for as long as it runs in a terminal. Run with its
// output captured, as these tests and agents run it, there is no terminal to
// keep it running, so it prints one line naming the command to run in a
// terminal and exits 0 without serving. These tests assert that contract
// against a city running under the supervisor. Serving through the port is
// covered in-process by cmd/gc/cmd_dashboard_proxy_test.go and
// internal/dashboardproxy.
package acceptance_test

import (
	"os"
	"strings"
	"testing"
	"time"

	helpers "github.com/gastownhall/gascity/test/acceptance/helpers"
)

func TestDashboard_WithoutATerminalPrintsOneLineAndExits(t *testing.T) {
	c := newShortDashboardCity(t)
	startCityUnderSupervisor(t, c)

	// c.GCStdout captures the output, so gc dashboard has no terminal: each form
	// prints its one line and exits 0 instead of serving in the background,
	// even while the supervisor serves the city.
	for _, args := range [][]string{
		{"dashboard", "--city", c.Dir},
		{"dashboard", "--no-open", "--city", c.Dir},
		{"dashboard", "serve", "--city", c.Dir},
	} {
		out, err := c.GCStdout(args...)
		if err != nil {
			t.Fatalf("gc %v failed: %v\n%s", args, err, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 1 || !strings.Contains(lines[0], `"gc dashboard"`) || !strings.Contains(lines[0], "terminal") {
			t.Fatalf("gc %v printed %q, want one line naming \"gc dashboard\" and a terminal", args, out)
		}
		if strings.Contains(out, "http://") {
			t.Fatalf("gc %v printed an address without a terminal:\n%s", args, out)
		}
	}
}

func newShortDashboardCity(t *testing.T) *helpers.City {
	t.Helper()

	shortRoot, err := os.MkdirTemp("", "gca-dashboard-*")
	if err != nil {
		t.Fatalf("creating short city root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortRoot) })

	c := helpers.NewCityInRoot(t, testEnv, shortRoot)
	c.InitNoStart("claude")
	return c
}

func startCityUnderSupervisor(t *testing.T, c *helpers.City) string {
	t.Helper()

	stopOut, stopErr := c.GC("stop", c.Dir)
	if stopErr != nil {
		t.Fatalf("gc stop before supervisor handoff failed: %v\n%s", stopErr, stopOut)
	}

	if !c.WaitForCondition(func() bool {
		out, err := c.GC("status", c.Dir)
		if err != nil {
			return false
		}
		return !strings.Contains(out, "Controller: standalone-managed")
	}, 20*time.Second) {
		out, err := c.GC("status", c.Dir)
		t.Fatalf("standalone controller did not stop before supervisor handoff: %v\n%s", err, out)
	}

	startOut, startErr := c.GC("start", c.Dir)
	if startErr != nil {
		t.Fatalf("gc start under supervisor failed: %v\n%s", startErr, startOut)
	}
	return startOut
}
