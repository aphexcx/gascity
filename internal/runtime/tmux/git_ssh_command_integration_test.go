//go:build integration

package tmux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A tmux server keeps the environment it was started with and hands it to every
// new pane. One that holds an old GIT_SSH_COMMAND must not pass it to a session
// whose repository names its own ssh command: git would let it win.
func checkRepositorySSHCommandRulesOverTheServersEnv(t *testing.T) {
	const old = "ssh -i /made-up/old-key"
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := t.TempDir()
	for _, dir := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(repo, ".git", dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"HEAD":   "ref: refs/heads/main\n",
		"config": "[core]\n\trepositoryformatversion = 0\n\tsshCommand = /made-up/wrapper\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, ".git", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(t.TempDir(), "marker")
	report := func(tag string) string {
		return fmt.Sprintf(`sh -c 'printf %%s "%s=[${GIT_SSH_COMMAND-ABSENT}]" > %s; sleep 300'`, tag, marker)
	}

	// The first session starts the server from this process, so the server's
	// own environment holds the old value from here on.
	t.Setenv("GIT_SSH_COMMAND", old)
	cfg := DefaultConfig()
	cfg.SocketName = privateSocketName("gs")
	p := NewProviderWithConfig(cfg)
	start := func(name, tag string, env map[string]string) {
		t.Helper()
		t.Cleanup(func() { _ = p.Stop(name) })
		if err := p.Start(context.Background(), name, runtime.Config{Command: report(tag), WorkDir: repo, Env: env}); err != nil {
			t.Fatalf("Start(%s): %v", name, err)
		}
	}
	start("gc-test-ssh-server", "server", nil)
	waitForMarker(t, marker, "server=["+old+"]")
	if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
		t.Fatal(err)
	}

	env := git.ApplySSHKeepaliveEnv(nil, repo)
	relaunch := func(name, tag string) {
		t.Helper()
		if err := p.Relaunch(context.Background(), name, runtime.Config{Command: report(tag), WorkDir: repo, Env: env}); err != nil {
			t.Fatalf("Relaunch(%s): %v", name, err)
		}
		waitForMarker(t, marker, tag+"=[ABSENT]")
	}
	start("gc-test-ssh-fresh", "fresh", env)
	waitForMarker(t, marker, "fresh=[ABSENT]")
	relaunch("gc-test-ssh-fresh", "relaunched")

	// A box that an older gc started carries gc's default in its session.
	start("gc-test-ssh-warm", "warm", map[string]string{"GIT_SSH_COMMAND": git.SSHKeepaliveCommand()})
	waitForMarker(t, marker, "warm=["+git.SSHKeepaliveCommand()+"]")
	relaunch("gc-test-ssh-warm", "rewarmed")
}
