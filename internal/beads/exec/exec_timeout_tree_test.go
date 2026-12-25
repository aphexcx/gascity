//go:build !windows

package exec //nolint:revive // internal package, always imported with alias

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/processgroup/processgrouptest"
)

// TestTimeoutKillsTheScriptsChildren pins that a provider call which times out
// takes the script's children down with it. A provider script runs bd, and bd
// holds the store query: killing only the script left bd, and the query it was
// running, alive after the caller gave up.
func TestTimeoutKillsTheScriptsChildren(t *testing.T) {
	processgrouptest.RequireRealProcessSignals(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := writeScript(t, dir, `sleep 30 &
echo "$!" > "`+pidFile+`"
wait
`)
	s := NewStore(script)
	s.timeout = 500 * time.Millisecond

	start := time.Now()
	if _, err := s.ListOpen(); err == nil {
		t.Fatal("ListOpen error = nil, want a timeout")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ListOpen returned %s after start, want soon after its %s timeout", elapsed, s.timeout)
	}
	processgrouptest.RequireProcessGoneFromPIDFile(t, pidFile, 3*time.Second)
}
