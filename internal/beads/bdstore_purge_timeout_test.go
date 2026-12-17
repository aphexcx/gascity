//go:build !windows

package beads

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/processgroup/processgrouptest"
)

// TestExecPurgeTimeoutKillsBdsChildren pins that a bd purge which outlives
// bdPurgeTimeout is killed with its process group: purge deletes through the
// store, and a child left running keeps that work going after the caller gave
// up on it. The call itself returns soon after the timeout rather than when
// the last child lets go of its output.
func TestExecPurgeTimeoutKillsBdsChildren(t *testing.T) {
	processgrouptest.RequireRealProcessSignals(t)
	previous := bdPurgeTimeout
	bdPurgeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { bdPurgeTimeout = previous })

	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	writeExecutable(t, filepath.Join(binDir, "bd"), `#!/bin/sh
sleep 30 &
echo "$!" > "`+pidFile+`"
wait
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	start := time.Now()
	if _, err := execPurge(t.TempDir(), os.Environ(), []string{"purge", "--json"}); err == nil {
		t.Fatal("execPurge error = nil, want a timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("execPurge returned %s after start, want soon after its %s timeout", elapsed, bdPurgeTimeout)
	}
	processgrouptest.RequireProcessGoneFromPIDFile(t, pidFile, 3*time.Second)
}
