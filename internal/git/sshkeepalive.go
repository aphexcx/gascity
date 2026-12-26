package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// HasOwnSSHCommand reports whether a repository's core.sshCommand names
// anything of the repository's own: a wrapper, or ssh with a key, a port or any
// other option. gc leaves such a command to git. Only no command and bare
// `ssh` say nothing that gc's keepalive could displace.
func HasOwnSSHCommand(command string) bool {
	command = strings.TrimSpace(command)
	return command != "" && command != "ssh"
}

// ApplySSHKeepaliveEnv sets GIT_SSH_COMMAND on the env of a session that works
// in workDir, so agent-shell git push (including polecat worktrees of a
// different clone) keeps the SSH transport alive. git lets the variable win
// over core.sshCommand in every repository the session visits, so gc sets it
// only where nothing is displaced:
//
//   - A command the caller put on env, or the operator in our own environment,
//     is theirs and gains the keepalive. An operator's custom wrapper stays
//     absent from the map, so the session keeps the one it can reach.
//   - A repository with a command of its own (see HasOwnSSHCommand) keeps it.
//     The variable is withheld, and git reads each repository's own setting. No
//     key, port or wrapper goes into the map, where a second repository or a
//     session started from inside this one would find it. gc doctor names the
//     repositories concerned.
//   - Everywhere else the session gets plain ssh with the keepalive.
//
// Withheld means present and empty, which a runtime takes as "remove it from
// the session": a key that is merely missing arrives with the value the tmux
// server or gc itself holds. No runtime may hand the empty value on, because
// git runs an empty command as it stands. A start can pass here twice, so an
// empty value on env stays as it is.
func ApplySSHKeepaliveEnv(env map[string]string, workDir string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	if explicit, ok := env["GIT_SSH_COMMAND"]; ok {
		if explicit != "" {
			out["GIT_SSH_COMMAND"] = EnsureSSHKeepaliveCommand(explicit)
		}
		return out
	}
	ambient := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND"))
	// A gc command run inside a session finds the default that gc set for that
	// session. It is nobody's choice, so it must not outrank the repository.
	if ambient != "" && ambient != SSHKeepaliveCommand() {
		if merged := EnsureSSHKeepaliveCommand(ambient); HasSSHKeepalive(merged) {
			out["GIT_SSH_COMMAND"] = merged
		}
		return out
	}
	out["GIT_SSH_COMMAND"] = SSHKeepaliveCommand()
	// A folder that cannot be read counts as one without the setting: git itself
	// reports a broken repository to the session, and gc doctor to a person, so
	// the start goes on.
	command, err := RepoSSHCommand(LaneRepository(workDir, env["GC_RIG_ROOT"]))
	if err == nil && HasOwnSSHCommand(command) {
		out["GIT_SSH_COMMAND"] = ""
	}
	return out
}

// LaneRepository returns the folder whose repository answers for a session that
// works in workDir: workDir itself, or rigRoot while workDir has no .git of its
// own. A new lane's folder is missing or empty when its start is prepared,
// because pre_start makes its worktree later, and that worktree will share the
// configuration of the rig at rigRoot. rigRoot is empty when no rig is known.
func LaneRepository(workDir, rigRoot string) string {
	if rigRoot == "" {
		return workDir
	}
	if workDir != "" {
		if _, err := os.Stat(filepath.Join(workDir, ".git")); err == nil {
			return workDir
		}
	}
	return rigRoot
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
		return ErrCustomSSHCommand // without the command, which can hold a secret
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
// no value. An empty dir is a folder that does not exist, never the one gc runs
// in.
func RepoSSHCommand(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("reading core.sshCommand: no folder given: %w", fs.ErrNotExist)
	}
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
