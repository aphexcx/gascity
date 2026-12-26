package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureSSHKeepaliveCommand(t *testing.T) {
	wantDefault := "ssh -o ServerAliveInterval=20 -o ServerAliveCountMax=90"
	if got := EnsureSSHKeepaliveCommand(""); got != wantDefault {
		t.Fatalf("empty = %q, want %q", got, wantDefault)
	}
	if got := EnsureSSHKeepaliveCommand("ssh"); got != wantDefault {
		t.Fatalf("bare ssh = %q, want %q", got, wantDefault)
	}

	already := "ssh -o ServerAliveInterval=30 -o IdentitiesOnly=yes"
	if got := EnsureSSHKeepaliveCommand(already); got != already {
		t.Fatalf("existing keepalive rewritten: %q", got)
	}

	withKey := "ssh -i /keys/id -o IdentitiesOnly=yes -o BatchMode=yes"
	got := EnsureSSHKeepaliveCommand(withKey)
	if !HasSSHKeepalive(got) {
		t.Fatalf("key command missing keepalive: %q", got)
	}
	if !strings.Contains(got, "-i /keys/id") || !strings.Contains(got, "IdentitiesOnly=yes") {
		t.Fatalf("key command dropped auth flags: %q", got)
	}

	wrapper := "/usr/local/bin/ssh-wrapper --policy"
	if got := EnsureSSHKeepaliveCommand(wrapper); got != wrapper {
		t.Fatalf("wrapper rewritten: %q", got)
	}
}

func TestApplySSHKeepaliveEnv(t *testing.T) {
	isolateSSHCommand(t)
	got := ApplySSHKeepaliveEnv(nil, t.TempDir())
	if !HasSSHKeepalive(got["GIT_SSH_COMMAND"]) {
		t.Fatalf("nil env GIT_SSH_COMMAND = %q", got["GIT_SSH_COMMAND"])
	}

	env := map[string]string{"GIT_SSH_COMMAND": "ssh -i /k", "OTHER": "keep"}
	got = ApplySSHKeepaliveEnv(env, t.TempDir())
	if got["OTHER"] != "keep" {
		t.Fatalf("unrelated env dropped: %#v", got)
	}
	if !HasSSHKeepalive(got["GIT_SSH_COMMAND"]) || !strings.Contains(got["GIT_SSH_COMMAND"], "-i /k") {
		t.Fatalf("merged GIT_SSH_COMMAND = %q", got["GIT_SSH_COMMAND"])
	}
	if env["GIT_SSH_COMMAND"] != "ssh -i /k" {
		t.Fatalf("input env mutated: %#v", env)
	}
}

// An ambient GIT_SSH_COMMAND belongs to the operator. git documents that the
// environment variable overrides core.sshCommand, so writing it unconditionally
// would shadow whatever auth the ambient value carries.
func TestApplySSHKeepaliveEnvRespectsAmbientCommand(t *testing.T) {
	t.Run("custom wrapper is not shadowed", func(t *testing.T) {
		t.Setenv("GIT_SSH_COMMAND", "/usr/local/bin/ssh-wrapper --policy")
		got := ApplySSHKeepaliveEnv(map[string]string{"OTHER": "keep"}, t.TempDir())
		if _, ok := got["GIT_SSH_COMMAND"]; ok {
			t.Fatalf("GIT_SSH_COMMAND = %q, want absent so the ambient wrapper survives", got["GIT_SSH_COMMAND"])
		}
		if got["OTHER"] != "keep" {
			t.Fatalf("unrelated env dropped: %#v", got)
		}
	})

	t.Run("plain ssh gains keepalive and keeps its flags", func(t *testing.T) {
		t.Setenv("GIT_SSH_COMMAND", "ssh -i /k")
		got := ApplySSHKeepaliveEnv(nil, t.TempDir())["GIT_SSH_COMMAND"]
		if !HasSSHKeepalive(got) || !strings.Contains(got, "-i /k") {
			t.Fatalf("GIT_SSH_COMMAND = %q, want merged keepalive with -i /k", got)
		}
	})

	t.Run("explicit env wins over ambient", func(t *testing.T) {
		t.Setenv("GIT_SSH_COMMAND", "/usr/local/bin/ssh-wrapper")
		got := ApplySSHKeepaliveEnv(map[string]string{"GIT_SSH_COMMAND": "ssh -i /explicit"}, t.TempDir())["GIT_SSH_COMMAND"]
		if !HasSSHKeepalive(got) || !strings.Contains(got, "-i /explicit") {
			t.Fatalf("GIT_SSH_COMMAND = %q, want the caller's command plus keepalive", got)
		}
	})

	t.Run("no ambient value yields the canonical default", func(t *testing.T) {
		isolateSSHCommand(t)
		if got := ApplySSHKeepaliveEnv(nil, t.TempDir())["GIT_SSH_COMMAND"]; got != SSHKeepaliveCommand() {
			t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, SSHKeepaliveCommand())
		}
	})
}

// A repository can pick its own ssh command in core.sshCommand, and git lets
// GIT_SSH_COMMAND win over it. These cases run a real git connection in the
// environment a local session gets. Both commands git could pick are scripts
// that only write down that they were called, so nothing reaches a host.
func TestApplySSHKeepaliveEnvLeavesRepositoryWrapperInForce(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	for name, tc := range map[string]struct {
		ambient string
		// session returns the work folder and the session's own variables.
		session func(t *testing.T, repo string) (string, map[string]string)
	}{
		"work folder is the repository": {
			session: func(_ *testing.T, repo string) (string, map[string]string) { return repo, nil },
		},
		"work folder is inside the repository": {
			session: func(t *testing.T, repo string) (string, map[string]string) {
				return makeDir(t, repo, "docs"), nil
			},
		},
		// pre_start makes the lane's worktree after the environment is built,
		// so on the lane's first start only the rig can answer.
		"lane folder does not exist yet": {
			session: func(t *testing.T, repo string) (string, map[string]string) {
				return filepath.Join(t.TempDir(), "lane"), map[string]string{"GC_RIG_ROOT": repo}
			},
		},
		"lane folder is still empty inside another repository": {
			session: func(t *testing.T, repo string) (string, map[string]string) {
				return makeDir(t, initTestRepo(t), "lane"), map[string]string{"GC_RIG_ROOT": repo}
			},
		},
		// A gc command run inside a session inherits the value gc itself put
		// there. Nobody chose it, and a local child would inherit it again.
		"gc's own default is inherited": {
			ambient: SSHKeepaliveCommand(),
			session: func(_ *testing.T, repo string) (string, map[string]string) { return repo, nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateSSHCommand(t)
			t.Setenv("GIT_SSH_COMMAND", tc.ambient)
			bin := t.TempDir()
			calls := filepath.Join(bin, "calls")
			writeCallRecorder(t, filepath.Join(bin, "ssh"), calls, "plain ssh")
			wrapper := filepath.Join(bin, "deploy-key-wrapper")
			writeCallRecorder(t, wrapper, calls, "wrapper")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			repo := initTestRepo(t)
			runGit(t, repo, "config", "core.sshCommand", wrapper)

			workDir, sessionEnv := tc.session(t, repo)
			env := localSessionEnviron(ApplySSHKeepaliveEnv(sessionEnv, workDir))
			// The recorders end with an error, so the connection always fails.
			out, err := runGitWithEnv(t, repo, env, "ls-remote", "ssh://git@host.invalid/repo.git")
			if err == nil {
				t.Fatalf("ls-remote succeeded, want the recorder's failure: %s", out)
			}

			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatalf("no ssh command was called: %v\ngit said: %s", err, out)
			}
			if lines := string(got); strings.Contains(lines, "plain ssh") || !strings.Contains(lines, "wrapper") {
				t.Fatalf("git called %q, want only the repository's wrapper", lines)
			}
		})
	}
}

func TestApplySSHKeepaliveEnvKeepsRepositorySSHOptions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	for name, tc := range map[string]struct{ repoCommand, want string }{
		"no command":           {"", SSHKeepaliveCommand()},
		"bare ssh":             {"ssh", SSHKeepaliveCommand()},
		"key and port":         {"ssh -i /k -p 2222", "ssh -i /k -p 2222 " + SSHKeepaliveOptions()},
		"keepalive of its own": {"ssh -i /k -o ServerAliveInterval=5", "ssh -i /k -o ServerAliveInterval=5"},
	} {
		for ambientName, ambient := range map[string]string{
			"no ambient value":         "",
			"gc's own default ambient": SSHKeepaliveCommand(),
		} {
			t.Run(name+"/"+ambientName, func(t *testing.T) {
				isolateSSHCommand(t)
				t.Setenv("GIT_SSH_COMMAND", ambient)
				repo := initTestRepo(t)
				if tc.repoCommand != "" {
					runGit(t, repo, "config", "core.sshCommand", tc.repoCommand)
				}
				if got := ApplySSHKeepaliveEnv(nil, repo)["GIT_SSH_COMMAND"]; got != tc.want {
					t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// A command the caller or the operator set still wins over the repository's.
func TestApplySSHKeepaliveEnvSetCommandWinsOverRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	isolateSSHCommand(t)
	repo := initTestRepo(t)
	runGit(t, repo, "config", "core.sshCommand", "ssh -i /repository")

	explicit := map[string]string{"GIT_SSH_COMMAND": "ssh -i /caller"}
	if got, want := ApplySSHKeepaliveEnv(explicit, repo)["GIT_SSH_COMMAND"], "ssh -i /caller "+SSHKeepaliveOptions(); got != want {
		t.Errorf("caller's GIT_SSH_COMMAND = %q, want %q", got, want)
	}
	t.Setenv("GIT_SSH_COMMAND", "ssh -i /operator")
	if got, want := ApplySSHKeepaliveEnv(nil, repo)["GIT_SSH_COMMAND"], "ssh -i /operator "+SSHKeepaliveOptions(); got != want {
		t.Errorf("operator's GIT_SSH_COMMAND = %q, want %q", got, want)
	}
	t.Setenv("GIT_SSH_COMMAND", "/operator/wrapper")
	if got, ok := ApplySSHKeepaliveEnv(nil, repo)["GIT_SSH_COMMAND"]; ok {
		t.Errorf("GIT_SSH_COMMAND = %q, want absent so the operator's wrapper survives", got)
	}
}

func TestApplySSHKeepaliveEnvWithoutReadableRepository(t *testing.T) {
	for name, workDir := range map[string]func(t *testing.T) string{
		"missing folder": func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") },
		"no repository":  func(t *testing.T) string { return t.TempDir() },
		"broken configuration": func(t *testing.T) string {
			repo := initTestRepo(t)
			if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[core\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return repo
		},
	} {
		t.Run(name, func(t *testing.T) {
			isolateSSHCommand(t)
			if got := ApplySSHKeepaliveEnv(nil, workDir(t))["GIT_SSH_COMMAND"]; got != SSHKeepaliveCommand() {
				t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, SSHKeepaliveCommand())
			}
		})
	}
}

// A stuck read is not "no value": ApplySSHKeepaliveConfig would write over a
// wrapper it could not see.
func TestRepoSSHCommandGivesUpOnAStuckGit(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got, err := repoSSHCommand(ctx, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("repoSSHCommand = %q, %v; want the deadline's error", got, err)
	}
}

func TestApplySSHKeepaliveConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	dir := initTestRepo(t)

	if err := ApplySSHKeepaliveConfig(dir); err != nil {
		t.Fatalf("ApplySSHKeepaliveConfig: %v", err)
	}
	got := strings.TrimSpace(runGit(t, dir, "config", "--get", "core.sshCommand"))
	if !HasSSHKeepalive(got) {
		t.Fatalf("core.sshCommand = %q, want keepalive", got)
	}

	runGit(t, dir, "config", "core.sshCommand", "ssh -i /k -o IdentitiesOnly=yes")
	if err := ApplySSHKeepaliveConfig(dir); err != nil {
		t.Fatalf("ApplySSHKeepaliveConfig merge: %v", err)
	}
	got = strings.TrimSpace(runGit(t, dir, "config", "--get", "core.sshCommand"))
	if !HasSSHKeepalive(got) || !strings.Contains(got, "-i /k") {
		t.Fatalf("merged core.sshCommand = %q", got)
	}
}

func TestApplySSHKeepaliveConfigLeavesCustomWrapper(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	dir := initTestRepo(t)
	runGit(t, dir, "config", "core.sshCommand", "/usr/local/bin/ssh-wrapper")
	if err := ApplySSHKeepaliveConfig(dir); err == nil {
		t.Fatal("expected error for custom wrapper")
	}
	got := strings.TrimSpace(runGit(t, dir, "config", "--get", "core.sshCommand"))
	if got != "/usr/local/bin/ssh-wrapper" {
		t.Fatalf("wrapper overwritten: %q", got)
	}
}

// isolateSSHCommand hides the ssh command of the machine that runs the test:
// the one in its environment and the one in its own git configuration.
func isolateSSHCommand(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_SSH_COMMAND", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// localSessionEnviron overlays a session's variables on our own environment,
// as a local runtime does. t.Setenv can blank GIT_SSH_COMMAND but not remove
// it, and git would run the blank command, so a blank one is dropped here.
func localSessionEnviron(session map[string]string) []string {
	var env []string
	for _, entry := range sanitizeGitEnv(os.Environ()) {
		key, _, _ := strings.Cut(entry, "=")
		if _, ok := session[key]; ok || entry == "GIT_SSH_COMMAND=" {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range session {
		env = append(env, key+"="+value)
	}
	return env
}

// writeCallRecorder writes an ssh stand-in that notes its name and fails.
func writeCallRecorder(t *testing.T, path, calls, name string) {
	t.Helper()
	script := "#!/bin/sh\necho '" + name + "' >> '" + calls + "'\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func makeDir(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
