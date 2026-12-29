//go:build integration

package hooks

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// TestHookCommandsFindGCWithTheRealShell asks testHookCommandsFindGC of the
// machine's own /bin/sh and /bin/bash.
func TestHookCommandsFindGCWithTheRealShell(t *testing.T) {
	testHookCommandsFindGC(t, runProgram)
}

// TestOverlayProviderHooksRunTheSessionsGCWithTheRealPrograms asks
// testOverlayProviderHooksRunTheSessionsGC of sh, python3, node and bun. It is
// the only run of the provider files that are scripts.
func TestOverlayProviderHooksRunTheSessionsGCWithTheRealPrograms(t *testing.T) {
	testOverlayProviderHooksRunTheSessionsGC(t, runProgram, sessionGCProviders)
}

// runProgram is the hookRunner that starts the program itself.
func runProgram(t *testing.T, run hookRun) (output string, exitCode int) {
	t.Helper()
	cmd := exec.Command(run.argv[0], run.argv[1:]...)
	cmd.Dir = run.dir
	cmd.Env = run.env
	cmd.Stdin = strings.NewReader(run.stdin)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("starting %q: %v", run.argv, err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}
