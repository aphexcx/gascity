package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	// setupCommandOutputLimit bounds how much stdout/stderr tail is retained
	// per stream and folded into a setup-command failure message.
	setupCommandOutputLimit = 4096
	// setupCommandWaitDelay is how long after the command exits (or the
	// timeout fires) Go forcibly closes the capture pipes, so background
	// descendants that inherited stdio cannot block the wait indefinitely.
	setupCommandWaitDelay = 2 * time.Second
)

// ShellCommand constructs a configured launcher using the runtime's POSIX shell
// semantics. The caller supplies cwd, environment overrides, and process policy;
// an unset Env inherits the caller's environment, including pre-start exports.
func ShellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", command)
}

// GitSSHCommandEnv is the variable that makes git use its command instead of
// the core.sshCommand of whatever repository it works in.
const GitSSHCommandEnv = "GIT_SSH_COMMAND"

// WithoutEmptyGitSSHCommand returns env without a GIT_SSH_COMMAND that is empty.
// An empty value in a session env withholds the variable, but git runs an empty
// command as it stands, so whatever passes KEY= on has to leave this key out.
// env itself is not changed.
func WithoutEmptyGitSSHCommand(env map[string]string) map[string]string {
	if value, ok := env[GitSSHCommandEnv]; !ok || value != "" {
		return env
	}
	env = maps.Clone(env)
	delete(env, GitSSHCommandEnv)
	return env
}

// SetupCommandEnviron returns the environment of a lifecycle command that runs
// host-side: this process's own with the session env on top. An empty value
// reaches the command as KEY=, which setup scripts read under `set -u`. A
// withheld GIT_SSH_COMMAND is the exception and is taken away, the inherited one
// included; see [WithoutEmptyGitSSHCommand].
func SetupCommandEnviron(env map[string]string) []string {
	environ := os.Environ()
	if value, ok := env[GitSSHCommandEnv]; ok && value == "" {
		environ = slices.DeleteFunc(environ, func(entry string) bool {
			return strings.HasPrefix(entry, GitSSHCommandEnv+"=")
		})
	}
	for k, v := range WithoutEmptyGitSSHCommand(env) {
		environ = append(environ, k+"="+v)
	}
	return environ
}

// RunSetupCommand executes one session lifecycle shell command (pre_start,
// session_setup, session_setup_script, session_live) host-side — "in gc's
// process via sh -c", per the Config field contracts — with a per-command
// timeout. The command's working directory is env["GC_DIR"] when set; env is
// appended to the inherited process environment (last wins). On failure, a
// bounded tail of the command's stdout/stderr is folded into the returned
// error so operators can see why a setup command failed without hunting for
// logs.
//
// Extracted from the tmux adapter as the shared core that host-side providers
// (tmux, herdr) will delegate to, so lifecycle commands run with one set of
// semantics: same GC_DIR cwd contract, same daemonizing-child tolerance, same
// failure detail. As of this commit it has no callers — tmux
// (internal/runtime/tmux/adapter.go) and herdr (internal/runtime/herdr/provider.go)
// still run their own copies.
//
// PARITY REQUIRED BEFORE WIRING (tracked as gastownhall/gascity#5637): both current callers
// have since grown an execgrace layer this snapshot predates. Before either
// delegates here, this runner must regain: execgrace.NewMonitor budgets under
// [session] setup_max_timeout (this version has a single fixed deadline),
// execgrace.Apply cooperative process-group SIGTERM so shell rollback traps
// run before SIGKILL (see adapter.go's note on stranded staged state), and
// context.Cause in the failure wrap so the reported error names which budget
// fired. Provider-specific behavior is also not covered here: tmux's
// GC_TMUX_SOCKET injection and herdr's GC_DIR-exists-else-cityRoot fallback.
func RunSetupCommand(ctx context.Context, command string, env map[string]string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := ShellCommand(ctx, command)
	if workDir := strings.TrimSpace(env["GC_DIR"]); workDir != "" {
		c.Dir = workDir
	}
	c.Env = SetupCommandEnviron(env)
	stdout := newCommandOutputTail(setupCommandOutputLimit)
	stderr := newCommandOutputTail(setupCommandOutputLimit)
	c.Stdout = stdout
	c.Stderr = stderr
	// WaitDelay ensures Go forcibly closes the capture pipes after the
	// command exits or the timeout fires, even if background descendants
	// spawned by the command still hold them open.
	c.WaitDelay = setupCommandWaitDelay
	if err := c.Run(); err != nil {
		// ErrWaitDelay means the command itself exited successfully and
		// only the force-closed pipes ended the wait: a setup command that
		// daemonizes a child holding inherited stdio and exits 0 succeeded.
		if errors.Is(err, exec.ErrWaitDelay) {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = fmt.Errorf("%w: %w", ctxErr, err)
		}
		return setupCommandFailure(err, stdout, stderr, SetupCommandSecrets(env))
	}
	return nil
}

// commandOutputTail is a bounded io.Writer that reports only the last limit
// bytes written, for folding command output into failure messages. It retains
// [OutputTailRetention] bytes rather than limit so redaction runs on a whole
// value before the reported window is cut out of it.
type commandOutputTail struct {
	limit   int
	retain  int
	written int
	buf     []byte
}

func newCommandOutputTail(limit int) *commandOutputTail {
	return &commandOutputTail{limit: limit, retain: OutputTailRetention(limit)}
}

func (b *commandOutputTail) Write(p []byte) (int, error) {
	b.written += len(p)
	if b.retain <= 0 {
		return len(p), nil
	}
	if len(p) >= b.retain {
		b.buf = append(b.buf[:0], p[len(p)-b.retain:]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.retain {
		copy(b.buf, b.buf[len(b.buf)-b.retain:])
		b.buf = b.buf[:b.retain]
	}
	return len(p), nil
}

// Detail renders the tail with secrets scrubbed. Redaction is this type's job
// rather than the caller's because only it knows the retained buffer is wider
// than the window it reports, and [RedactSecretsTail] has to see the wider one.
func (b *commandOutputTail) Detail(label string, secrets []string) string {
	text, trimmed := RedactSecretsTail(string(b.buf), b.limit, secrets)
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if trimmed || b.written > len(b.buf) {
		text = "... " + text
	}
	return label + ": " + text
}

// setupCommandFailure folds a bounded tail of both streams into the failure.
// The tails are scrubbed because this error is durable — it reaches logs, the
// event bus and bead notes — and a setup command echoing a credential it was
// handed (a `set -x` trace, a failing curl printing its header) would otherwise
// park that credential there permanently.
func setupCommandFailure(err error, stdout, stderr *commandOutputTail, secrets []string) error {
	stderrDetail := stderr.Detail("stderr", secrets)
	stdoutDetail := stdout.Detail("stdout", secrets)
	switch {
	case stderrDetail != "" && stdoutDetail != "":
		return fmt.Errorf("%w; %s; %s", err, stderrDetail, stdoutDetail)
	case stderrDetail != "":
		return fmt.Errorf("%w; %s", err, stderrDetail)
	case stdoutDetail != "":
		return fmt.Errorf("%w; %s", err, stdoutDetail)
	default:
		return err
	}
}
