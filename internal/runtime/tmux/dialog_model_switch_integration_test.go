//go:build integration

package tmux

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// startModelSwitchTUI starts the Codex-shaped TUI of testdata in a new session,
// with the "approaching rate limits — switch model?" modal on its screen, and
// returns the session's name once the modal is drawn.
func startModelSwitchTUI(t *testing.T, tm *Tmux) string {
	t.Helper()
	if !hasTmux() {
		t.Skip("tmux not installed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for the fake TUI")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "codex_model_switch_tui.py"))
	if err != nil {
		t.Fatalf("resolving fake TUI: %v", err)
	}
	sessionName := fmt.Sprintf("gt-test-modal-%d", time.Now().UnixNano()%100000)
	_ = tm.KillSession(sessionName)
	if err := tm.NewSessionWithCommandAndEnv(sessionName, t.TempDir(), "python3 "+shellQuote(script), map[string]string{
		"GC_PROVIDER":            "codex",
		sessionReadyPromptEnvKey: "› ",
	}); err != nil {
		t.Fatalf("NewSessionWithCommandAndEnv: %v", err)
	}
	t.Cleanup(func() { _ = tm.KillSession(sessionName) })
	awaitModelSwitchScreen(t, tm, sessionName, "› 1. Switch to ", "2. Keep current model")
	return sessionName
}

// awaitModelSwitchScreen waits until the pane shows every one of wants and
// returns the screen.
func awaitModelSwitchScreen(t *testing.T, tm *Tmux, sessionName string, wants ...string) string {
	t.Helper()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	deadline := time.After(10 * time.Second)
	for {
		screen, err := tm.CapturePaneAll(sessionName)
		if err == nil && !slices.ContainsFunc(wants, func(want string) bool { return !strings.Contains(screen, want) }) {
			return screen
		}
		select {
		case <-poll.C:
		case <-deadline:
			t.Fatalf("pane never showed %q (last error %v):\n%s", wants, err, screen)
		}
	}
}

// TestDismissModelSwitchModalIfPresentClearsModalOnRealTmux proves ga-3syh's fix
// end-to-end on real tmux: a session showing the mid-session model-switch modal
// is dismissed to "Keep current model" (Down+Enter) so it stops hanging.
func TestDismissModelSwitchModalIfPresentClearsModalOnRealTmux(t *testing.T) {
	tm := testTmux()
	sessionName := startModelSwitchTUI(t, tm)

	if err := tm.DismissModelSwitchModalIfPresent(sessionName); err != nil {
		t.Fatalf("DismissModelSwitchModalIfPresent: %v", err)
	}
	awaitModelSwitchScreen(t, tm, sessionName, "MODEL_KEPT")
}

// TestNudgeKeepsTheCurrentModelOnRealTmux delivers a message to a session that
// stands at the modal, over real tmux: gc keeps the current model, and the
// message reaches the composer behind the modal and is submitted once.
func TestNudgeKeepsTheCurrentModelOnRealTmux(t *testing.T) {
	tm := testTmux()
	sessionName := startModelSwitchTUI(t, tm)

	if err := tm.NudgeSession(sessionName, "please run the tests"); err != nil {
		t.Fatalf("NudgeSession: %v", err)
	}
	screen := awaitModelSwitchScreen(t, tm, sessionName, "MODEL_KEPT", "SUBMITTED please run the tests")
	if strings.Contains(screen, "LOST") || strings.Contains(screen, "MODEL_SWITCHED") || strings.Count(screen, "SUBMITTED") != 1 {
		t.Fatalf("want the message submitted once and the model kept:\n%s", screen)
	}
}
