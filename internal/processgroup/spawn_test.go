//go:build !windows

package processgroup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunCommandPreservesDirEnvSetpgidAndStreams(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realDir = dir
	}

	cmd := exec.Command("sh", "-c", `
		read -r line
		printf 'cwd=%s env=%s stdin=%s pgid=%s pid=%s\n' "$(pwd -P)" "$GC_SPAWN_TEST" "$line" "$(ps -o pgid= -p $$ | tr -d ' ')" "$$"
		printf 'err-out\n' >&2
	`)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GC_SPAWN_TEST=ok-value")
	cmd.Stdin = strings.NewReader("from-stdin\n")
	StartCommandInNewGroup(cmd)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := RunCommand(context.Background(), cmd); err != nil {
		t.Fatalf("RunCommand: %v (stderr=%q)", err, stderr.String())
	}

	gotOut := strings.TrimSpace(stdout.String())
	if !strings.Contains(gotOut, "cwd="+realDir) {
		t.Errorf("stdout %q missing cwd=%s", gotOut, realDir)
	}
	if !strings.Contains(gotOut, "env=ok-value") {
		t.Errorf("stdout %q missing env=ok-value", gotOut)
	}
	if !strings.Contains(gotOut, "stdin=from-stdin") {
		t.Errorf("stdout %q missing stdin=from-stdin", gotOut)
	}
	if strings.TrimSpace(stderr.String()) != "err-out" {
		t.Errorf("stderr = %q, want err-out", stderr.String())
	}

	// Verify Setpgid placed the child in its own process group (pgid == pid != parent pgid).
	var childPID, childPGID int
	for _, field := range strings.Fields(gotOut) {
		if v, ok := strings.CutPrefix(field, "pid="); ok {
			childPID, _ = strconv.Atoi(v)
		}
		if v, ok := strings.CutPrefix(field, "pgid="); ok {
			childPGID, _ = strconv.Atoi(v)
		}
	}
	if childPID <= 0 || childPGID != childPID {
		t.Fatalf("expected child pgid == pid, got pid=%d pgid=%d (out=%q)", childPID, childPGID, gotOut)
	}
	if childPGID == syscall.Getpgrp() {
		t.Fatalf("child pgid %d matched parent pgid %d", childPGID, syscall.Getpgrp())
	}
}

func TestOutputAndCombinedOutputReturnExitError(t *testing.T) {
	out, err := OutputCommand(context.Background(), exec.Command("sh", "-c", "printf 'out'; printf 'boom' >&2; exit 7"))
	if string(out) != "out" {
		t.Fatalf("OutputCommand stdout = %q, want out", string(out))
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("OutputCommand err = %v, want ExitError(7)", err)
	}
	if string(exitErr.Stderr) != "boom" {
		t.Fatalf("ExitError.Stderr = %q, want boom", string(exitErr.Stderr))
	}

	combined, err := CombinedOutputCommand(context.Background(), exec.Command("sh", "-c", "printf 'a'; printf 'b' >&2"))
	if err != nil {
		t.Fatalf("CombinedOutputCommand: %v", err)
	}
	if string(combined) != "ab" && string(combined) != "ba" {
		t.Fatalf("CombinedOutputCommand = %q, want ab", string(combined))
	}
}

func TestRunCommandRespectsPreexistingCmdErr(t *testing.T) {
	sentinel := errors.New("blocked before spawn")
	cmd := exec.Command("/usr/bin/true")
	cmd.Err = sentinel
	if err := RunCommand(context.Background(), cmd); !errors.Is(err, sentinel) {
		t.Fatalf("RunCommand err = %v, want %v", err, sentinel)
	}
}

func TestRunCommandCancelKillsProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30")
	StartCommandInNewGroup(cmd)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond

	start := time.Now()
	err := RunCommand(ctx, cmd)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error on canceled command")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("canceled command took %v, want prompt group kill", elapsed)
	}
}
