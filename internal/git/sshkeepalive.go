package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// SSHKeepaliveInterval is the ssh ServerAliveInterval (seconds) that
	// keeps an idle git-over-SSH transport alive during a long pre-push hook.
	// GitHub drops idle SSH sessions in well under the ~13 minute hook run
	// that produced ga-2i5 / SIGPIPE 141.
	SSHKeepaliveInterval = 20
	// SSHKeepaliveCountMax is ssh ServerAliveCountMax. 20s * 90 = 30 minutes
	// of unanswered keepalives before ssh gives up — long enough for the
	// heavy pre-push gate, short enough to notice a truly dead peer.
	SSHKeepaliveCountMax = 90

	// repoSSHCommandTimeout bounds the read of a repository's core.sshCommand,
	// so a work folder that does not answer cannot hold up a session start.
	repoSSHCommandTimeout = 5 * time.Second
)

// SSHKeepaliveOptions returns the ssh -o flags that hold the transport open.
func SSHKeepaliveOptions() string {
	return fmt.Sprintf("-o ServerAliveInterval=%d -o ServerAliveCountMax=%d",
		SSHKeepaliveInterval, SSHKeepaliveCountMax)
}

// SSHKeepaliveCommand is the canonical core.sshCommand / GIT_SSH_COMMAND value
// for a clone that does not already wrap ssh.
func SSHKeepaliveCommand() string {
	return "ssh " + SSHKeepaliveOptions()
}

// HasSSHKeepalive reports whether cmd already sends ssh keepalives.
func HasSSHKeepalive(cmd string) bool {
	return strings.Contains(cmd, "ServerAliveInterval")
}

// EnsureSSHKeepaliveCommand returns cmd with keepalive flags. An empty or
// bare `ssh` command becomes SSHKeepaliveCommand. An ssh invocation that
// already has other -o flags keeps them and gains keepalive. A custom
// wrapper (anything that is not ssh) is left unchanged so a deploy-key
// helper is not silently replaced.
func EnsureSSHKeepaliveCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if HasSSHKeepalive(cmd) || !isPlainSSHCommand(cmd) {
		return cmd
	}
	if cmd == "" {
		return SSHKeepaliveCommand()
	}
	return cmd + " " + SSHKeepaliveOptions()
}

// isPlainSSHCommand reports whether a trimmed ssh command runs ssh itself,
// with or without options, rather than a custom wrapper. No command at all is
// git's default, which is ssh.
func isPlainSSHCommand(cmd string) bool {
	return cmd == "" || cmd == "ssh" || strings.HasPrefix(cmd, "ssh ")
}

// ApplySSHKeepaliveEnv sets GIT_SSH_COMMAND on the env of a session that works
// in workDir, so agent-shell git push (including polecat worktrees of a
// different clone) keeps the SSH transport alive. git documents that the
// variable overrides core.sshCommand, so an unconditional write would shadow a
// deploy-key wrapper the session depends on. The keepalive is therefore merged
// into the command the session would use without us: the caller's
// GIT_SSH_COMMAND on env, else the operator's in our own environment, else the
// repository's core.sshCommand, else ssh.
//
// A custom (non-ssh) wrapper from our environment or the repository is left
// absent from the returned map rather than copied through. The wrapper keeps
// working untouched where the session can reach it, a second repository the
// session visits does not get the first one's wrapper, and a container is not
// told to run a binary it does not have. The session then runs without our
// keepalive; gc doctor names the repositories concerned.
func ApplySSHKeepaliveEnv(env map[string]string, workDir string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	if explicit, ok := env["GIT_SSH_COMMAND"]; ok {
		out["GIT_SSH_COMMAND"] = EnsureSSHKeepaliveCommand(explicit)
		return out
	}
	ambient := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND"))
	// A gc command run inside a session finds the default that gc set for that
	// session. It is nobody's choice, so it must not outrank the repository.
	inheritsDefault := ambient == SSHKeepaliveCommand()
	if ambient != "" && !inheritsDefault {
		if merged := EnsureSSHKeepaliveCommand(ambient); HasSSHKeepalive(merged) {
			out["GIT_SSH_COMMAND"] = merged
		}
		return out
	}
	repoCommand := sessionRepoSSHCommand(env, workDir)
	switch {
	case isPlainSSHCommand(repoCommand):
		out["GIT_SSH_COMMAND"] = EnsureSSHKeepaliveCommand(repoCommand)
	case inheritsDefault:
		// A local session inherits our environment, so leaving the wrapper
		// absent would hand it the default. An empty value would not remove it
		// everywhere: git runs an empty command as it stands.
		out["GIT_SSH_COMMAND"] = repoCommand
	}
	return out
}

// sessionRepoSSHCommand returns the core.sshCommand git finds in a session's
// work folder. A folder that cannot be read counts as one without the setting:
// git itself reports a broken repository to the session, and gc doctor to a
// person, so the start goes on.
func sessionRepoSSHCommand(env map[string]string, workDir string) string {
	// A new lane's folder is missing or empty here, because pre_start makes its
	// worktree later. The worktree will share the configuration of its rig.
	if rigRoot := env["GC_RIG_ROOT"]; rigRoot != "" {
		if _, err := os.Stat(filepath.Join(workDir, ".git")); err != nil {
			workDir = rigRoot
		}
	}
	command, err := RepoSSHCommand(workDir)
	if err != nil {
		return ""
	}
	return command
}

// ErrCustomSSHCommand is returned by ApplySSHKeepaliveConfig when
// core.sshCommand is a non-ssh wrapper we must not overwrite.
var ErrCustomSSHCommand = errors.New("core.sshCommand is a custom wrapper; add ServerAliveInterval by hand")

// ApplySSHKeepaliveConfig stamps core.sshCommand on the repo at dir so every
// worktree of that clone inherits the keepalive. It is a no-op when keepalive
// is already configured. A custom wrapper is left untouched and returns
// ErrCustomSSHCommand.
func ApplySSHKeepaliveConfig(dir string) error {
	current, err := RepoSSHCommand(dir)
	if err != nil {
		return err
	}
	next := EnsureSSHKeepaliveCommand(current)
	if !HasSSHKeepalive(next) {
		return fmt.Errorf("%w: %s", ErrCustomSSHCommand, current)
	}
	if next == current {
		return nil
	}
	cmd := exec.Command("git", "config", "core.sshCommand", next)
	cmd.Dir = dir
	cmd.Env = SanitizedEnv()
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		return fmt.Errorf("setting core.sshCommand in %s: %s: %w", dir, strings.TrimSpace(string(out)), runErr)
	}
	return nil
}

// RepoSSHCommand returns the core.sshCommand in force in dir, or "" when it has
// no value.
func RepoSSHCommand(dir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), repoSSHCommandTimeout)
	defer cancel()
	return repoSSHCommand(ctx, dir)
}

func repoSSHCommand(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "config", "--get", "core.sshCommand")
	cmd.Dir = dir
	cmd.Env = SanitizedEnv()
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
		return "", nil // git's answer when the setting has no value
	case exitErr != nil:
		err = fmt.Errorf("%s: %w", strings.TrimSpace(string(exitErr.Stderr)), err)
	}
	return "", fmt.Errorf("reading core.sshCommand in %s: %w", dir, err)
}
