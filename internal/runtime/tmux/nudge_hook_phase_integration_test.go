//go:build integration

package tmux

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// TestNudgeHookPhaseOnRealTmux runs gc's nudge against a stand-in program in a
// private tmux server (its own -L socket, stopped on cleanup). The stand-in
// shows the status a gc seat shows while a prompt's UserPromptSubmit hooks run
// and logs each paste and Enter with the phase the pane showed when it came.
func TestNudgeHookPhaseOnRealTmux(t *testing.T) {
	if os.Getenv("GC_TMUX_INTEGRATION") != "1" {
		t.Skip("set GC_TMUX_INTEGRATION=1 to run against a throwaway tmux server")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for the stand-in")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "nudge_faketui_hookphase.py"))
	if err != nil {
		t.Fatal(err)
	}
	const session = "hookphase"

	type event struct {
		at          time.Duration
		kind, phase string
	}
	// await polls the pane until it shows want.
	await := func(t *testing.T, tm *Tmux, want string) {
		t.Helper()
		poll := time.NewTicker(50 * time.Millisecond)
		defer poll.Stop()
		deadline := time.After(5 * time.Second)
		for {
			if out, err := tm.CapturePane(session, 20); err == nil && strings.Contains(out, want) {
				return
			}
			select {
			case <-poll.C:
			case <-deadline:
				t.Fatalf("the stand-in never showed %q", want)
			}
		}
	}
	start := func(t *testing.T, tag string, lockTimeout time.Duration) (*Tmux, func(string), func() []event) {
		t.Helper()
		dir := t.TempDir()
		logPath, ctlPath := filepath.Join(dir, "tui.log"), filepath.Join(dir, "control")
		if err := os.WriteFile(ctlPath, []byte("busy"), 0o600); err != nil {
			t.Fatal(err)
		}
		tm := NewTmuxWithConfig(Config{
			SocketName:        privateSocketName(tag),
			NudgeReadyTimeout: 10 * time.Second,
			NudgeLockTimeout:  lockTimeout,
		})
		t.Cleanup(func() {
			if err := tm.KillServer(); err != nil {
				t.Errorf("stopping private tmux server %s: %v", tm.cfg.SocketName, err)
			}
			if err := os.Remove(namedSocketPath(tm.cfg.SocketName)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("removing private tmux socket: %v", err)
			}
		})
		cmd := fmt.Sprintf("python3 %s %s %s", shellQuote(script), shellQuote(logPath), shellQuote(ctlPath))
		if _, err := tm.run("new-session", "-d", "-s", session, "-x", "100", "-y", "20",
			"-e", "GC_PROVIDER=claude", "-e", sessionReadyPromptEnvKey+"="+DefaultReadyPromptPrefix, cmd); err != nil {
			t.Skipf("cannot create tmux session: %v", err)
		}
		await(t, tm, "Stewing")
		// control sets the stand-in's phase and waits until the pane shows it.
		control := func(v string) {
			t.Helper()
			if err := os.WriteFile(ctlPath, []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
			if v == "hook" {
				await(t, tm, "running UserPromptSubmit hooks")
				return
			}
			await(t, tm, "Stewing")
		}
		events := func() []event {
			t.Helper()
			raw, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var got []event
			var origin float64
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				f := strings.SplitN(line, "\t", 3)
				if len(f) < 3 {
					continue
				}
				at, _ := strconv.ParseFloat(f[0], 64)
				if f[1] == "START" {
					origin = at
					continue
				}
				got = append(got, event{at: time.Duration((at - origin) * float64(time.Second)), kind: f[1], phase: f[2]})
			}
			t.Logf("stand-in log: %+v", got)
			return got
		}
		return tm, control, events
	}
	count := func(events []event, kind string) int {
		n := 0
		for _, e := range events {
			if e.kind == kind {
				n++
			}
		}
		return n
	}
	const message = "gc-hook-phase-probe one line"

	t.Run("the hook phase before the paste: neither paste nor Enter", func(t *testing.T) {
		tm, control, events := start(t, "hpbefore", 30*time.Second)
		control("hook")
		err := tm.NudgeSession(session, message)
		if !errors.Is(err, ErrNudgePromptHookPhase) || errors.Is(err, runtime.ErrNudgeDraftUnowned) || errors.Is(err, runtime.ErrNudgeDraftUnmatched) {
			t.Fatalf("err = %v, want the plain hook-phase deferral", err)
		}
		if got := events(); len(got) != 0 {
			t.Fatalf("the stand-in received %+v, want nothing", got)
		}
		// A plain busy pane is delivered as before: one paste, one Enter.
		control("busy")
		if err := tm.NudgeSession(session, message); err != nil {
			t.Fatalf("busy pane: %v", err)
		}
		if got := events(); count(got, "PASTE") != 1 || count(got, "ENTER") != 1 || count(got, "SUBMIT") != 1 {
			t.Fatalf("busy pane events = %+v", got)
		}
	})

	t.Run("the phase opens at the paste and ends inside the budget: one Enter, after it", func(t *testing.T) {
		tm, control, events := start(t, "hpinside", 30*time.Second)
		control("hook-after-paste:3")
		if err := tm.NudgeSession(session, message); err != nil {
			t.Fatalf("NudgeSession = %v", err)
		}
		got := events()
		if count(got, "PASTE") != 1 || count(got, "ENTER") != 1 || count(got, "SUBMIT") != 1 {
			t.Fatalf("events = %+v, want one paste, one Enter, one submit", got)
		}
		for _, e := range got {
			if e.kind == "ENTER" && e.phase != "busy" {
				t.Fatalf("the Enter arrived while the pane showed %q", e.phase)
			}
		}
	})

	t.Run("the phase outlasts the budget: no Enter, unconfirmed, and the retry submits the draft it finds", func(t *testing.T) {
		tm, control, events := start(t, "hpoutlast", 6*time.Second)
		control("hook-after-paste:60")
		began := time.Now()
		d, err := tm.deliverNudge(session, message, "", tm.sendKeysLiteralWithRetry, nil)
		t.Logf("first attempt returned after %s: %+v %v", time.Since(began).Round(time.Millisecond), d, err)
		if !errors.Is(err, errNudgeAwaitingRender) || d.Submit != runtime.NudgeSubmitUnconfirmed || !d.Landed() {
			t.Fatalf("delivery=%+v err=%v, want unconfirmed with errNudgeAwaitingRender", d, err)
		}
		if got := events(); count(got, "PASTE") != 1 || count(got, "ENTER") != 0 {
			t.Fatalf("events = %+v, want the paste and no Enter", got)
		}
		control("busy") // the phase ends
		if err := tm.NudgeSession(session, message); err != nil {
			t.Fatalf("retry: %v", err)
		}
		got := events()
		if count(got, "PASTE") != 1 || count(got, "ENTER") != 1 || count(got, "SUBMIT") != 1 {
			t.Fatalf("events = %+v, want the one paste submitted once", got)
		}
	})
}
