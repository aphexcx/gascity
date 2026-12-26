package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/git"
)

func TestRigSSHKeepaliveCheck_NoHookOK(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %d (%s), want OK", r.Status, r.Message)
	}
	if c.CanFix() {
		t.Fatal("CanFix = true, want false when there is nothing to stamp")
	}
}

func TestRigSSHKeepaliveCheck_ShortHookOK(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\necho ok\n")
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %d (%s), want OK for short hook", r.Status, r.Message)
	}
}

func TestRigSSHKeepaliveCheck_LongHookWithoutKeepaliveWarns(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\nexec make test-fast-parallel\n")
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %d (%s), want Warning", r.Status, r.Message)
	}
	if r.Severity != SeverityAdvisory {
		t.Fatalf("severity = %d, want Advisory", r.Severity)
	}
	if !strings.Contains(r.Message, "keepalive") {
		t.Errorf("message = %q, want keepalive", r.Message)
	}
	if !c.CanFix() {
		t.Fatal("CanFix = false, want true")
	}
	if r.FixHint == "" {
		t.Fatal("FixHint empty")
	}
}

func TestRigSSHKeepaliveCheck_LongHookWithKeepaliveOK(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\nexec make test-fast-parallel\n")
	runGitForRigRootBranchTest(t, rigPath, "config", "core.sshCommand", git.SSHKeepaliveCommand())
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %d (%s), want OK", r.Status, r.Message)
	}
}

func TestRigSSHKeepaliveCheck_FixStampsCoreSSHCommand(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\nexec make test-fast-parallel\n")
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	if status := c.Run(&CheckContext{}); status.Status != StatusWarning {
		t.Fatalf("pre-fix status = %d (%s), want Warning", status.Status, status.Message)
	}
	if err := c.Fix(&CheckContext{}); err != nil {
		t.Fatalf("Fix: %v", err)
	}
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("post-fix status = %d (%s), want OK", r.Status, r.Message)
	}
	got := strings.TrimSpace(runGitForRigRootBranchTest(t, rigPath, "config", "--get", "core.sshCommand"))
	if !git.HasSSHKeepalive(got) {
		t.Fatalf("core.sshCommand = %q", got)
	}
}

func TestRigSSHKeepaliveCheck_CustomWrapperNotAutoFixed(t *testing.T) {
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\nexec make test-fast-parallel\n")
	runGitForRigRootBranchTest(t, rigPath, "config", "core.sshCommand", "/usr/local/bin/ssh-wrapper")
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: rigPath})
	r := c.Run(&CheckContext{})
	if r.Status != StatusWarning {
		t.Fatalf("status = %d (%s), want Warning", r.Status, r.Message)
	}
	if c.CanFix() {
		t.Fatal("CanFix = true, want false for custom wrapper")
	}
}

func TestRigSSHKeepaliveCheck_WarmupEligible(t *testing.T) {
	c := NewRigSSHKeepaliveCheck(config.Rig{Name: "testrig", Path: t.TempDir()})
	if !c.WarmupEligible() {
		t.Fatal("WarmupEligible = false, want true")
	}
}

func TestSessionSSHCommandCheckNamesRepositoriesWithoutGCsKeepalive(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := func(sshCommand string) string {
		dir := t.TempDir()
		runGitForRigRootBranchTest(t, dir, "init")
		if sshCommand != "" {
			runGitForRigRootBranchTest(t, dir, "config", "core.sshCommand", sshCommand)
		}
		return dir
	}
	broken := repo("")
	if err := os.WriteFile(filepath.Join(broken, ".git", "config"), []byte("[core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	quietRigs := []config.Rig{
		{Name: "bare", Path: repo("ssh")},
		{Name: "unset", Path: repo("")},
		{Name: "missing", Path: filepath.Join(t.TempDir(), "missing")},
	}

	for name, tc := range map[string]struct {
		cityPath string
		rigs     []config.Rig
		status   CheckStatus
		want     []string
	}{
		"nothing to say": {
			cityPath: repo(""), rigs: quietRigs, status: StatusOK,
			want: []string{"no custom core.sshCommand"},
		},
		"commands of the city and three rigs": {
			cityPath: repo("/opt/city-wrapper"),
			rigs: append([]config.Rig{
				{Name: "app", Path: repo("/opt/app-wrapper")},
				{Name: "keyed", Path: repo("ssh -i /made-up/key")},
				{Name: "stamped", Path: repo(git.SSHKeepaliveCommand())},
			}, quietRigs...),
			status: StatusOK,
			want:   []string{`gc adds no SSH keepalive to: city, rig "app", rig "keyed", rig "stamped"`},
		},
		"unreadable repository beside a wrapper": {
			cityPath: repo("/opt/city-wrapper"),
			rigs:     []config.Rig{{Name: "broken", Path: broken}},
			status:   StatusWarning,
			want:     []string{`could not read core.sshCommand: rig "broken" (git exited with status 128)`, "gc adds no SSH keepalive to: city"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewSessionSSHCommandCheck(tc.cityPath, tc.rigs).Run(&CheckContext{})
			if r.Status != tc.status || r.Severity != SeverityAdvisory {
				t.Errorf("status = %d, severity = %d (%s), want status %d, advisory", r.Status, r.Severity, r.Message, tc.status)
			}
			for _, want := range tc.want {
				if !strings.Contains(r.Message, want) {
					t.Errorf("message = %q, want %q in it", r.Message, want)
				}
			}
			for _, rig := range quietRigs {
				if strings.Contains(r.Message, rig.Name) {
					t.Errorf("message = %q names rig %q, which has no ssh command of its own", r.Message, rig.Name)
				}
			}
		})
	}
}

// Whatever a repository writes into core.sshCommand can hold a secret, so no
// check shows any part of it.
func TestSSHChecksNeverShowACommand(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	rigPath := initGitRepoOnBranch(t, "main")
	writePrePush(t, rigPath, "#!/bin/sh\nexec make test-fast-parallel\n")
	runGitForRigRootBranchTest(t, rigPath, "config", "core.sshCommand", "TOKEN=plumeria /opt/quillfeather --as marzipan")
	rig := config.Rig{Name: "app", Path: rigPath}
	unread := config.Rig{Name: "broken", Path: initGitRepoOnBranch(t, "main")}
	if err := os.WriteFile(filepath.Join(unread.Path, ".git", "config"), []byte("[core]\n\tsshCommand = \"/opt/quillfeather --as marzipan\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, check := range []Check{NewRigSSHKeepaliveCheck(rig), NewSessionSSHCommandCheck(rigPath, []config.Rig{rig, unread})} {
		t.Run(check.Name(), func(t *testing.T) {
			r := check.Run(&CheckContext{})
			if !strings.Contains(r.Message, `rig "app"`) {
				t.Errorf("message = %q, want it to name the rig", r.Message)
			}
			shown := strings.Join(append([]string{r.Message, r.FixHint, r.FixError}, r.Details...), "\n")
			if err := check.Fix(&CheckContext{}); err != nil {
				shown += "\n" + err.Error()
			}
			for _, secret := range []string{"plumeria", "quillfeather", "marzipan", unread.Path} {
				if strings.Contains(shown, secret) {
					t.Errorf("the check shows %q:\n%s", secret, shown)
				}
			}
		})
	}
}

func writePrePush(t *testing.T, repoPath, content string) {
	t.Helper()
	dir := filepath.Join(repoPath, ".githooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	path := filepath.Join(dir, "pre-push")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write pre-push: %v", err)
	}
	runGitForRigRootBranchTest(t, repoPath, "config", "core.hooksPath", ".githooks")
}
