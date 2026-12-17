//go:build !windows

package dashboardbff

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/processgroup/processgrouptest"
)

// TestExecBdPingTimeoutKillsBdsChildren pins that a bd ping the probe gives up
// on is killed with its process group, so no child keeps a store query running
// after the timeout, and the probe returns soon after the timeout rather than
// when the last child lets go of its output.
func TestExecBdPingTimeoutKillsBdsChildren(t *testing.T) {
	processgrouptest.RequireRealProcessSignals(t)
	root := t.TempDir()
	beadsPath := filepath.Join(root, ".beads")
	if err := os.Mkdir(beadsPath, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "child.pid")
	script := "#!/bin/sh\nsleep 30 &\necho \"$!\" > \"" + pidFile + "\"\nwait\n"
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMIN_PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := newExecRunner()
	r.bdPingTimeout = 500 * time.Millisecond
	start := time.Now()
	if _, err := r.execBdPing(context.Background(), beadsPath); err == nil {
		t.Fatal("execBdPing error = nil, want a timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("execBdPing returned %s after start, want soon after its %s timeout", elapsed, r.bdPingTimeout)
	}
	processgrouptest.RequireProcessGoneFromPIDFile(t, pidFile, 3*time.Second)
}
