package scripts_test

import (
	"os"
	"testing"
)

// TestPushPastHook runs the Python proofs of scripts/push-past-hook.py, the
// command that pushes past the pre-push hook only when no changed line or path
// may delete stored data. Hermetic: temp git repositories, and every push goes
// to a bare one beside them.
func TestPushPastHook(t *testing.T) {
	cmd := testCommand("python3", "-S", "-m", "unittest", "discover", "-s", "scripts", "-p", "test_push_past_hook.py")
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1", "TMPDIR="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("test_push_past_hook.py failed: %v\n%s", err, out)
	}
}
