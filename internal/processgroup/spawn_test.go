//go:build !windows

package processgroup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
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

func shellCommand(ctx context.Context, script string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", script)
}

type cancelOnOutput struct {
	cancel context.CancelFunc
}

func (w cancelOnOutput) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestRunCommandParity(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	nonexec := filepath.Join(dir, "nonexec")
	if err := os.WriteFile(nonexec, []byte("exit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badInterpreter := filepath.Join(dir, "invalid")
	if err := os.WriteFile(badInterpreter, []byte("#!/no/such/interpreter\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	const groupCheck = `test "$(ps -o pgid= -p $$ | tr -d ' ')" = "$$" && echo leader || echo inherited`
	inputErr := errors.New("stdin reader failed")
	for _, tc := range []struct {
		name, script string
		setup        func(*exec.Cmd)
		terminate    bool
	}{
		{"same process group", groupCheck, nil, false},
		{"new process group", groupCheck, func(c *exec.Cmd) { StartCommandInNewGroup(c) }, false},
		{"nil stdin", "cat", nil, false},
		{"stdin", "wc -c", func(c *exec.Cmd) { c.Stdin = strings.NewReader(strings.Repeat("payload", 50000)) }, false},
		{"stdin copy error", "cat", func(c *exec.Cmd) { c.Stdin = iotest.ErrReader(inputErr) }, false},
		{"early exit", "exit 0", func(c *exec.Cmd) { c.Stdin = strings.NewReader(strings.Repeat("x", 1<<20)) }, false},
		{"exit status", "printf out; printf err >&2; exit 7", nil, false},
		{"working directory", "pwd; echo \"$PWD\"", func(c *exec.Cmd) { c.Dir = dir }, false},
		{"dir and environment", "pwd; echo \"$V\"", func(c *exec.Cmd) { c.Dir = dir; c.Env = []string{"V=a", "V=b"} }, false},
		{"missing dir", ":", func(c *exec.Cmd) { c.Dir = missing }, false},
		{"missing dir in group", ":", func(c *exec.Cmd) { c.Dir = missing; StartCommandInNewGroup(c) }, false},
		{"missing executable", ":", func(c *exec.Cmd) { c.Path = missing }, false},
		{"not executable", ":", func(c *exec.Cmd) { c.Path = nonexec }, false},
		{"missing interpreter", ":", func(c *exec.Cmd) { c.Path = badInterpreter }, false},
		{"invalid argument", ":\x00ignored", nil, false},
		{"invalid environment", ":", func(c *exec.Cmd) { c.Env = []string{"V=a\x00b"} }, false},
		{"invalid executable", ":", func(c *exec.Cmd) { c.Path += "\x00ignored" }, false},
		{"invalid directory", ":", func(c *exec.Cmd) { c.Dir = dir + "\x00ignored" }, false},
		{"inherited pipe", "sleep 1 & printf done", nil, false},
		{"ignored termination", "trap '' TERM; printf ready; exec sleep 1", nil, true},
		{"successful cancel with inherited pipe", "trap 'exit 0' TERM; sleep 1 & printf ready; wait", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(spawn bool) string {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cmd := shellCommand(ctx, tc.script)
				if tc.setup != nil {
					tc.setup(cmd)
				}
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				cmd.WaitDelay = 150 * time.Millisecond
				if tc.terminate {
					// The child signals readiness only after installing its trap.
					cmd.Stdout = io.MultiWriter(&stdout, cancelOnOutput{cancel})
					cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
				}
				var err error
				if spawn {
					err = RunCommand(ctx, cmd)
				} else {
					err = cmd.Run()
				}
				return fmt.Sprintf("%T %v canceled=%t stdin=%t stdout=%q stderr=%q", err, err, errors.Is(err, context.Canceled), errors.Is(err, inputErr), stdout.String(), stderr.String())
			}
			want, got := run(false), run(true)
			if got != want {
				t.Fatalf("cmd.Run: %s\nRunCommand: %s", want, got)
			}
		})
	}
}

func TestRunCommandCancelKillsProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	cmd := shellCommand(ctx, "sleep 30")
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
