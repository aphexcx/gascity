//go:build integration

package tmux

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/testutil"
)

const (
	nudgeProcessJob    = "NUDGE_PROCESS_JOB" // "deliver" or "hold"; set only in a started process
	nudgeProcessRoot   = "NUDGE_PROCESS_TMUX_TMPDIR"
	nudgeProcessSocket = "NUDGE_PROCESS_SOCKET"
	nudgeProcessText   = "NUDGE_PROCESS_TEXT"
	nudgeProcessReady  = "nudge process ready"
	nudgeProcessPane   = "agent"
)

// TestNudgeProcess is the other gc process of the tests below. It says when it
// is ready, does its job when its stdin closes, and skips in an ordinary run.
func TestNudgeProcess(t *testing.T) {
	job := os.Getenv(nudgeProcessJob)
	if job == "" {
		t.Skip("started by the tests of the shared nudge lock")
	}
	t.Setenv("TMUX_TMPDIR", os.Getenv(nudgeProcessRoot))
	tm := NewTmuxWithConfig(nudgeProcessConfig(os.Getenv(nudgeProcessSocket)))
	if job == "hold" {
		unlock, ok := tm.lockNudges(nudgeProcessPane, time.Second)
		if !ok {
			t.Fatal("the nudge lock was not free")
		}
		defer unlock()
	}
	fmt.Println(nudgeProcessReady)
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
	if job == "deliver" {
		if err := tm.NudgeSession(nudgeProcessPane, os.Getenv(nudgeProcessText)); err != nil {
			t.Fatalf("NudgeSession: %v", err)
		}
	}
}

func nudgeProcessConfig(socket string) Config {
	return Config{SocketName: socket, NudgeReadyTimeout: 10 * time.Second, NudgeLockTimeout: 30 * time.Second}
}

type nudgeProcess struct {
	cmd    *exec.Cmd
	stdin  io.Closer
	output *bufio.Reader
}

// wait returns what the process said since it was ready, and how it ended.
func (p *nudgeProcess) wait() (string, error) {
	said, readErr := io.ReadAll(p.output)
	return string(said), errors.Join(readErr, p.cmd.Wait())
}

// startNudgeProcess starts TestNudgeProcess in a process of its own and
// returns when it is ready.
func startNudgeProcess(t *testing.T, job, socket, text string) *nudgeProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestNudgeProcess$", "-test.count=1", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), nudgeProcessJob+"="+job, nudgeProcessRoot+"="+os.Getenv("TMUX_TMPDIR"),
		nudgeProcessSocket+"="+socket, nudgeProcessText+"="+text)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	p := &nudgeProcess{cmd: cmd, stdin: stdin, output: bufio.NewReader(stdout)}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	var said strings.Builder
	for {
		line, err := p.output.ReadString('\n')
		if strings.TrimSpace(line) == nudgeProcessReady {
			return p
		}
		said.WriteString(line)
		if err != nil {
			t.Fatalf("the %s process never got ready: %v\n%s", job, err, &said)
		}
	}
}

// Two gc processes deliver to one idle agent in the same moment. Without a
// lock they share, both pastes land in one input line, neither process knows
// the line for its own, and no Enter is sent.
func TestTwoProcessesNudgeOneSessionAtTheSameMoment(t *testing.T) {
	if !hasTmux() {
		t.Skip("tmux not installed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 required for the fake TUI")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "nudge_faketui.py"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "tui.log")
	tm := NewTmuxWithConfig(nudgeProcessConfig(privateSocketName("two")))
	t.Cleanup(func() { _ = tm.KillServer() })
	command := fmt.Sprintf("python3 %s %s 0.1 30", shellQuote(script), shellQuote(logPath))
	if _, err := tm.run("new-session", "-d", "-s", nudgeProcessPane, "-x", "120", "-y", "30", command); err != nil {
		t.Fatalf("creating the private pane: %v", err)
	}
	if err := tm.SetEnvironment(nudgeProcessPane, "GC_PROVIDER", "claude"); err != nil {
		t.Fatal(err)
	}
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	deadline := time.After(testutil.ExecRaceTimeout)
	for {
		if pane, err := tm.CapturePane(nudgeProcessPane, 40); err == nil && strings.Contains(pane, "fake-claude-tui") {
			break
		}
		select {
		case <-poll.C:
		case <-deadline:
			t.Fatal("the fake TUI never painted")
		}
	}

	// A nudge to the pane takes the lock of its session. A name that is only
	// the start of the session's must not pass for it.
	paneID, err := tm.GetPaneID(nudgeProcessPane)
	if err != nil {
		t.Fatal(err)
	}
	for pane, want := range map[string]string{paneID: nudgeProcessPane, nudgeProcessPane[:3]: nudgeProcessPane[:3]} {
		if got := tm.paneSession(pane); got != want {
			t.Errorf("session of pane %q = %q, want %q", pane, got, want)
		}
	}

	messages := []string{"first reminder", "second reminder"}
	processes := make([]*nudgeProcess, len(messages))
	for i, message := range messages {
		processes[i] = startNudgeProcess(t, "deliver", tm.cfg.SocketName, message)
	}
	for _, p := range processes {
		_ = p.stdin.Close()
	}
	for i, p := range processes {
		if said, err := p.wait(); err != nil {
			t.Errorf("delivery of %q: %v\n%s", messages[i], err, said)
		}
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if got := strings.Count(string(raw), "\tSUBMIT\t"+message+"\n"); got != 1 {
			t.Errorf("%q was submitted %d times on its own, want once", message, got)
		}
	}
	pane, err := tm.CapturePane(nudgeProcessPane, 40)
	if err != nil {
		t.Fatal(err)
	}
	if draft, observed := nudgeComposer(pane, "❯ "); !observed || draft != "" {
		t.Errorf("input line = %q (read: %t), want it empty", draft, observed)
	}
	if t.Failed() {
		t.Logf("keys:\n%s\npane:\n%s", raw, pane)
	}
}

// The shared lock is the kernel's: it ends with the process that holds it.
func TestAKilledProcessLeavesTheNudgeLockFree(t *testing.T) {
	tm := NewTmuxWithConfig(nudgeProcessConfig(privateSocketName("killed")))
	holder := startNudgeProcess(t, "hold", tm.cfg.SocketName, "")
	if _, ok := tm.lockNudges(nudgeProcessPane, 100*time.Millisecond); ok {
		t.Fatal("the nudge lock is free while another process holds it")
	}
	if err := holder.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = holder.wait()
	unlock, ok := tm.lockNudges(nudgeProcessPane, time.Second)
	if !ok {
		t.Fatal("the nudge lock outlived the process that held it")
	}
	unlock()
}
