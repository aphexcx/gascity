package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doctor"
)

func jsonUnmarshalString(s string, v interface{}) error {
	return json.Unmarshal([]byte(s), v)
}

type stubArchiveEnv struct {
	vars map[string]string
}

func (s stubArchiveEnv) get(key string) string { return s.vars[key] }

func initBareArchiveRepo(t *testing.T, dir string, withOrigin bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if withOrigin {
		if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", "https://example.invalid/archive.git").CombinedOutput(); err != nil {
			t.Fatalf("git remote add: %v\n%s", err, out)
		}
	}
}

func writeArchiveState(t *testing.T, stateDir, body string) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	path := filepath.Join(stateDir, "jsonl-export-state.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func runJsonlArchiveCheck(t *testing.T, cityPath string, env map[string]string) *doctor.CheckResult {
	t.Helper()
	return runJsonlArchiveCheckWithSleep(t, cityPath, env, func(time.Duration) {})
}

// runJsonlArchiveCheckWithSleep runs the check with sleep in place of its real
// pauses, so a test decides what happens to the archive while the check waits.
func runJsonlArchiveCheckWithSleep(t *testing.T, cityPath string, env map[string]string, sleep func(time.Duration)) *doctor.CheckResult {
	t.Helper()
	check := newJsonlArchiveDoctorCheck(cityPath)
	check.getenv = stubArchiveEnv{vars: env}.get
	check.sleep = sleep
	return check.Run(&doctor.CheckContext{CityPath: cityPath})
}

// halfMadeArchiveStates are the archives a look can meet while jsonl-export.sh
// creates one, in the order it happens: the script makes the folder, then
// git init makes .git first and objects/ last. A state holds everything the
// states before it hold. git calls none of them a repository.
var halfMadeArchiveStates = []struct {
	name string
	// add makes this state out of the one before it.
	add func(t *testing.T, gitDir string)
}{
	{"folder without .git", func(*testing.T, string) {}},
	{"empty .git", func(t *testing.T, gitDir string) { mkdirArchivePart(t, gitDir) }},
	{"templates", func(t *testing.T, gitDir string) {
		mkdirArchivePart(t, filepath.Join(gitDir, "info"))
		writeArchivePart(t, filepath.Join(gitDir, "description"), "unnamed\n")
	}},
	{"config", func(t *testing.T, gitDir string) {
		writeArchivePart(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	}},
	{"refs", func(t *testing.T, gitDir string) { mkdirArchivePart(t, filepath.Join(gitDir, "refs", "heads")) }},
	{"HEAD", func(t *testing.T, gitDir string) {
		writeArchivePart(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	}},
}

func mkdirArchivePart(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
}

func writeArchivePart(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// makeHalfMadeArchive builds halfMadeArchiveStates[state] in dir.
func makeHalfMadeArchive(t *testing.T, dir string, state int) {
	t.Helper()
	mkdirArchivePart(t, dir)
	for _, s := range halfMadeArchiveStates[:state+1] {
		s.add(t, filepath.Join(dir, ".git"))
	}
}

func TestJsonlArchiveDoctorCheck_NoStateNoArchive(t *testing.T) {
	cityDir := t.TempDir()
	result := runJsonlArchiveCheck(t, cityDir, map[string]string{})
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "no archive activity yet") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_MalformedArchiveRepo(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// No .git subdir → malformed per the check.
	env := map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusError {
		t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "malformed (no .git)") {
		t.Fatalf("message = %q", result.Message)
	}
	if result.FixHint == "" {
		t.Fatalf("expected a fix hint on malformed archive")
	}
}

// TestJsonlArchiveDoctorCheck_ArchiveBeingCreatedIsNoError covers a doctor run
// on a fresh city: the first jsonl-export run is still creating the archive
// when the check looks at it.
func TestJsonlArchiveDoctorCheck_ArchiveBeingCreatedIsNoError(t *testing.T) {
	for i, state := range halfMadeArchiveStates {
		t.Run(state.name, func(t *testing.T) {
			cityDir := t.TempDir()
			archiveDir := filepath.Join(cityDir, "archive")
			makeHalfMadeArchive(t, archiveDir, i)

			pauses := 0
			result := runJsonlArchiveCheckWithSleep(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}, func(time.Duration) {
				pauses++
				if pauses == 2 {
					initBareArchiveRepo(t, archiveDir, false)
				}
			})
			if result.Status != doctor.StatusWarning {
				t.Fatalf("status = %v, want Warning; result=%#v", result.Status, result)
			}
			if !strings.Contains(result.Message, "local-only mode") {
				t.Fatalf("message = %q, want the answer for the finished archive", result.Message)
			}
			if pauses != 2 {
				t.Fatalf("pauses = %d, want 2: the check goes on as soon as the archive is whole", pauses)
			}
		})
	}
}

// TestJsonlArchiveDoctorCheck_ArchiveThatStaysHalfMadeIsAnError covers a
// git init that was cut off: the export script does not run it again once
// .git exists, so nothing but the operator repairs the archive.
func TestJsonlArchiveDoctorCheck_ArchiveThatStaysHalfMadeIsAnError(t *testing.T) {
	for i, state := range halfMadeArchiveStates {
		t.Run(state.name, func(t *testing.T) {
			cityDir := t.TempDir()
			archiveDir := filepath.Join(cityDir, "archive")
			makeHalfMadeArchive(t, archiveDir, i)

			var waited time.Duration
			result := runJsonlArchiveCheckWithSleep(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}, func(d time.Duration) {
				waited += d
			})
			if result.Status != doctor.StatusError || result.Severity != doctor.SeverityBlocking {
				t.Fatalf("status = %v severity = %v, want a blocking Error; result=%#v", result.Status, result.Severity, result)
			}
			want := "not a git repository"
			if i == 0 {
				want = "malformed (no .git)"
			}
			if !strings.Contains(result.Message, want) {
				t.Fatalf("message = %q, want it to say %q", result.Message, want)
			}
			if !strings.Contains(result.FixHint, "so the next export run recreates it") {
				t.Fatalf("fix hint = %q, want the way to a new archive", result.FixHint)
			}
			if waited != 10*time.Second {
				t.Fatalf("waited %v, want the whole 10s and no more", waited)
			}
		})
	}
}

// TestJsonlArchiveDoctorCheck_BrokenArchiveIsAnErrorAtOnce covers archives git
// refuses although no part of them is missing. git init leaves nothing like
// them behind, so there is nothing to wait for.
func TestJsonlArchiveDoctorCheck_BrokenArchiveIsAnErrorAtOnce(t *testing.T) {
	for _, tt := range []struct {
		name, file, body, want string
	}{
		{"garbage HEAD", "HEAD", "garbage\n", "not a git repository"},
		{"unreadable config", "config", "[core\n", "bad config line 1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cityDir := t.TempDir()
			archiveDir := filepath.Join(cityDir, "archive")
			initBareArchiveRepo(t, archiveDir, true)
			writeArchivePart(t, filepath.Join(archiveDir, ".git", tt.file), tt.body)

			result := runJsonlArchiveCheckWithSleep(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}, func(time.Duration) {
				t.Error("the check waited for an archive that has all its parts")
			})
			if result.Status != doctor.StatusError {
				t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
			}
			if !strings.Contains(result.Message, tt.want) {
				t.Fatalf("message = %q, want git's own words %q", result.Message, tt.want)
			}
		})
	}
}

// TestJsonlArchiveDoctorCheck_LinkedHEADIsNotWaitedFor covers a HEAD that is a
// symbolic link (core.preferSymlinkRefs). Before the first commit it points at
// a branch file that does not exist yet, and git takes the archive as whole.
func TestJsonlArchiveDoctorCheck_LinkedHEADIsNotWaitedFor(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	makeHalfMadeArchive(t, archiveDir, len(halfMadeArchiveStates)-2)
	mkdirArchivePart(t, filepath.Join(archiveDir, ".git", "objects"))
	if err := os.Symlink("refs/heads/main", filepath.Join(archiveDir, ".git", "HEAD")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	result := runJsonlArchiveCheckWithSleep(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}, func(time.Duration) {
		t.Error("the check waited for an archive that git takes as whole")
	})
	if result.Status != doctor.StatusWarning || !strings.Contains(result.Message, "local-only mode") {
		t.Fatalf("result = %#v, want the local-only Warning", result)
	}
}

// TestJsonlArchiveDoctorCheck_BrokenArchiveInsideAnotherRepository covers a
// city that is itself a git repository with an origin. git looks for a
// repository in the parent folders too, and must not answer for the city.
func TestJsonlArchiveDoctorCheck_BrokenArchiveInsideAnotherRepository(t *testing.T) {
	for _, tt := range []struct {
		name string
		link bool
	}{
		{"direct path", false},
		{"path through a symbolic link", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cityDir := t.TempDir()
			initBareArchiveRepo(t, cityDir, true)
			archiveDir := filepath.Join(cityDir, "archive")
			makeHalfMadeArchive(t, archiveDir, len(halfMadeArchiveStates)-1)
			if tt.link {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(archiveDir, link); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
				archiveDir = link
			}

			result := runJsonlArchiveCheck(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir})
			if result.Status != doctor.StatusError {
				t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
			}
			if !strings.Contains(result.Message, "not a git repository") {
				t.Fatalf("message = %q", result.Message)
			}
		})
	}
}

func TestJsonlArchiveDoctorCheck_WaitEndsWithTheRun(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	makeHalfMadeArchive(t, archiveDir, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pauses := 0
	check := newJsonlArchiveDoctorCheck(cityDir)
	check.getenv = stubArchiveEnv{vars: map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}}.get
	check.sleep = func(time.Duration) {
		pauses++
		cancel()
	}
	result := check.Run(&doctor.CheckContext{CityPath: cityDir, Context: ctx})
	if pauses != 1 {
		t.Fatalf("pauses = %d, want 1: the wait ends when the run is canceled", pauses)
	}
	if result.Status != doctor.StatusError {
		t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
	}
}

// TestJsonlArchiveDoctorCheck_AnswersWithinAShortCheckTimeout runs the check
// under a doctor timeout shorter than its longest wait. A check the doctor
// abandons is advisory, so the wait must leave time for the blocking error.
func TestJsonlArchiveDoctorCheck_AnswersWithinAShortCheckTimeout(t *testing.T) {
	const checkTimeout = 18 * time.Second
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	makeHalfMadeArchive(t, archiveDir, 1)

	var waited time.Duration
	check := newJsonlArchiveDoctorCheck(cityDir)
	check.getenv = stubArchiveEnv{vars: map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir}}.get
	check.sleep = func(d time.Duration) { waited += d }
	d := &doctor.Doctor{CheckTimeout: checkTimeout}
	d.Register(check)
	report := d.RunCollect(&doctor.CheckContext{CityPath: cityDir}, false)
	if report.BlockingFailed != 1 {
		t.Fatalf("BlockingFailed = %d, want 1; report=%#v", report.BlockingFailed, report)
	}
	if waited == 0 || waited > checkTimeout/2+archiveCreationPoll {
		t.Fatalf("waited %v, want some of the timeout's %v and at most half", waited, checkTimeout)
	}
}

// TestJsonlArchiveDoctorCheck_GitWordsWithoutRemoteAddress uses a git that
// really prints an address: it names a config key it cannot read, and the key
// of an insteadOf rule is a remote's address.
func TestJsonlArchiveDoctorCheck_GitWordsWithoutRemoteAddress(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchivePart(t, filepath.Join(archiveDir, ".git", "config"),
		"[url \"https://operator7:pa55phrase@example.invalid/\"]\n\tinsteadOf\n")

	result := runJsonlArchiveCheck(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir})
	if result.Status != doctor.StatusError {
		t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
	}
	for _, want := range []string{"exit status 128", "bad config variable"} {
		if !strings.Contains(result.Message, want) {
			t.Errorf("message = %q, want it to say %q", result.Message, want)
		}
	}
	for _, private := range []string{"pa55phrase", "operator7", "example.invalid", "https:"} {
		if strings.Contains(result.Message+result.FixHint, private) {
			t.Errorf("message = %q, hint = %q: must not carry %q of the address", result.Message, result.FixHint, private)
		}
	}
	if strings.Contains(result.Message, "\n") {
		t.Errorf("message = %q, want one line", result.Message)
	}
}

// TestJsonlArchiveDoctorCheck_GitSpeaksEnglish pins the locale of the git
// call: describeGitFailure reads git's messages by their untranslated form.
func TestJsonlArchiveDoctorCheck_GitSpeaksEnglish(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte("#!/bin/sh\necho \"fatal: locale $LC_ALL\" >&2\nexit 128\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "de_DE.UTF-8")

	result := runJsonlArchiveCheck(t, cityDir, map[string]string{"GC_JSONL_ARCHIVE_REPO": archiveDir})
	if !strings.HasSuffix(result.Message, "fatal: locale C") {
		t.Fatalf("message = %q, want git to run in the C locale", result.Message)
	}
}

func TestDescribeGitFailure(t *testing.T) {
	for _, tt := range []struct {
		// want is what follows the exit status.
		name, stderr, want string
	}{
		{"no words", "", ""},
		{"no value", "fatal: not a git repository (or any of the parent directories): .git\n", ": fatal: not a git repository (or any of the parent directories): .git"},
		{"file and line", "fatal: bad config line 8 in file .git/config\n", ": fatal: bad config line 8 in file .git/config"},
		{"several messages", "warning: one\n\nerror: two\nfatal: three\n", ": warning: one; error: two; fatal: three"},
		{"quoted value", "fatal: bad config variable 'url.https://user:secret@host.invalid/.insteadof' in file '.git/config' at line 9", ": fatal: bad config variable <not shown>"},
		{"quote and space in the value", "fatal: invalid refspec 'https://host.invalid/it's/a b'c.git?token=secret'", ": fatal: invalid refspec <not shown>"},
		{"quote at the start of the value", "fatal: invalid refspec ''https://host.invalid/a b.git?token=secret''", ": fatal: invalid refspec <not shown>"},
		{"value without a scheme", "fatal: invalid refspec '//host.invalid/a.git?token=secret'", ": fatal: invalid refspec <not shown>"},
		{"line break in the value", "fatal: invalid refspec 'https://host.invalid/a?token=sec\nret'\n", ": fatal: invalid refspec <not shown>"},
		{"address without quotes", "fatal: cannot use https://user:sec ret@host.invalid/a.git now", ": fatal: cannot use <not shown>"},
		{"user and host without quotes", "fatal: cannot use git@host.invalid:org/a.git now", ": fatal: cannot use <not shown>"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exitErr := &exec.ExitError{ProcessState: &os.ProcessState{}, Stderr: []byte(tt.stderr)}
			want := exitErr.Error() + tt.want
			if got := describeGitFailure(exitErr); got != want {
				t.Fatalf("describeGitFailure = %q, want %q", got, want)
			}
		})
	}
	if got := describeGitFailure(exec.ErrNotFound); got != exec.ErrNotFound.Error() {
		t.Errorf("describeGitFailure(git missing) = %q", got)
	}
}

func TestJsonlArchiveDoctorCheck_LocalOnlyWarning(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, false)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusWarning {
		t.Fatalf("status = %v, want Warning; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "local-only mode") {
		t.Fatalf("message = %q", result.Message)
	}
	if !strings.Contains(result.FixHint, "remote add origin") {
		t.Fatalf("fix hint = %q", result.FixHint)
	}
}

// TestJsonlArchiveDoctorCheck_ArchiveHasOriginIgnoresPoisonedGitEnv proves the
// archive remote query resolves from the archive repo passed via -C even when
// git-locating environment variables point at an unrelated repository. Running
// gc doctor inside a pre-commit hook or nested worktree exports
// GIT_DIR/GIT_WORK_TREE for the parent repo; without git.SanitizedEnv() the
// leaked GIT_DIR redirects `git -C <archive> remote -v` to the poisoned repo, so
// the check would report push-mode health for the wrong repository.
func TestJsonlArchiveDoctorCheck_ArchiveHasOriginIgnoresPoisonedGitEnv(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	// Archive repo has an origin remote → push mode.
	initBareArchiveRepo(t, archiveDir, true)

	// Unrelated repo with no origin whose git-locating env vars would make
	// archiveHasOrigin read its (empty) remote list if inherited.
	poison := t.TempDir()
	initBareArchiveRepo(t, poison, false)
	t.Setenv("GIT_DIR", filepath.Join(poison, ".git"))
	t.Setenv("GIT_WORK_TREE", poison)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(poison, ".git", "index"))

	// Real git path (no runGit stub) exercises cmd.Env = git.SanitizedEnv().
	check := newJsonlArchiveDoctorCheck(cityDir)
	hasOrigin, err := check.archiveHasOrigin(archiveDir)
	if err != nil {
		t.Fatalf("archiveHasOrigin with poisoned git env: %v", err)
	}
	if !hasOrigin {
		t.Fatalf("archiveHasOrigin = false, want true (must query archive repo via -C, not poisoned GIT_DIR)")
	}
}

func TestJsonlArchiveDoctorCheck_PushModeHealthyWithTimestamp(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `{"consecutive_push_failures":0,"last_push_at":"2026-05-11T12:00:00Z"}`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "last successful push 2026-05-11T12:00:00Z") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_PushModeHealthyNoTimestamp(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `{}`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "no pushes attempted yet") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_PushModeFailuresSurfaceStderr(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `{"consecutive_push_failures":3,"last_push_stderr":"fatal: remote rejected"}`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusError {
		t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "3 consecutive push failure") {
		t.Fatalf("message = %q (missing failure count)", result.Message)
	}
	if !strings.Contains(result.Message, "fatal: remote rejected") {
		t.Fatalf("message = %q (missing stderr)", result.Message)
	}
	if !strings.Contains(result.FixHint, "verify credentials") {
		t.Fatalf("fix hint = %q", result.FixHint)
	}
}

func TestJsonlArchiveDoctorCheck_PushModeFailuresWithoutStderr(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `{"consecutive_push_failures":2}`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusError {
		t.Fatalf("status = %v, want Error; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "2 consecutive push failure") {
		t.Fatalf("message = %q", result.Message)
	}
	if strings.Contains(result.Message, "Last stderr") {
		t.Fatalf("message %q should not include stderr when stderr is empty", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_MalformedStateTreatedAsEmpty(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `not-json`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK (malformed state must not escalate); result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "no pushes attempted yet") {
		t.Fatalf("message = %q", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_StateInLegacyLocation(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)

	// Legacy state path: <cityPath>/.gc/jsonl-export-state.json
	legacyDir := filepath.Join(cityDir, ".gc")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	legacyPath := filepath.Join(legacyDir, "jsonl-export-state.json")
	if err := os.WriteFile(legacyPath, []byte(`{"last_push_at":"2026-05-11T00:00:00Z"}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	env := map[string]string{
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "2026-05-11T00:00:00Z") {
		t.Fatalf("message = %q (legacy state path ignored?)", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_StateInCoreRuntimePackLocation(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, filepath.Join(cityDir, ".gc", "runtime", "packs", "core"), `{"last_push_at":"2026-06-09T00:00:00Z"}`)

	env := map[string]string{
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "2026-06-09T00:00:00Z") {
		t.Fatalf("message = %q (core state path ignored?)", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_StateInLegacyMaintenancePackLocation(t *testing.T) {
	cityDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, filepath.Join(cityDir, ".gc", "runtime", "packs", "maintenance"), `{"last_push_at":"2026-05-30T00:00:00Z"}`)

	env := map[string]string{
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "2026-05-30T00:00:00Z") {
		t.Fatalf("message = %q (legacy maintenance state path ignored?)", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_StateEnvOverridesRuntimePackLocations(t *testing.T) {
	cityDir := t.TempDir()
	stateDir := t.TempDir()
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, true)
	writeArchiveState(t, stateDir, `{"last_push_at":"2026-06-09T12:00:00Z"}`)
	writeArchiveState(t, filepath.Join(cityDir, ".gc", "runtime", "packs", "core"), `{"last_push_at":"2026-06-09T00:00:00Z"}`)

	env := map[string]string{
		"GC_PACK_STATE_DIR":     stateDir,
		"GC_JSONL_ARCHIVE_REPO": archiveDir,
	}
	result := runJsonlArchiveCheck(t, cityDir, env)
	if result.Status != doctor.StatusOK {
		t.Fatalf("status = %v, want OK; result=%#v", result.Status, result)
	}
	if !strings.Contains(result.Message, "2026-06-09T12:00:00Z") {
		t.Fatalf("message = %q (GC_PACK_STATE_DIR did not win?)", result.Message)
	}
}

func TestJsonlArchiveDoctorCheck_ArchiveRepoRuntimePackPrecedence(t *testing.T) {
	for _, tt := range []struct {
		name              string
		coreExists        bool
		maintenanceExists bool
		legacyExists      bool
		want              string
	}{
		{
			name:       "core wins",
			coreExists: true,
			want:       "core",
		},
		{
			name:              "maintenance fallback",
			maintenanceExists: true,
			legacyExists:      true,
			want:              "maintenance",
		},
		{
			name:         "pre-pack fallback",
			legacyExists: true,
			want:         "legacy",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cityDir := t.TempDir()
			runtimeDir := filepath.Join(cityDir, ".gc", "runtime")
			paths := map[string]string{
				"core":        filepath.Join(runtimeDir, "packs", "core", "jsonl-archive"),
				"maintenance": filepath.Join(runtimeDir, "packs", "maintenance", "jsonl-archive"),
				"legacy":      filepath.Join(cityDir, ".gc", "jsonl-archive"),
			}
			if tt.coreExists {
				initBareArchiveRepo(t, paths["core"], true)
			}
			if tt.maintenanceExists {
				initBareArchiveRepo(t, paths["maintenance"], true)
			}
			if tt.legacyExists {
				initBareArchiveRepo(t, paths["legacy"], true)
			}

			check := newJsonlArchiveDoctorCheck(cityDir)
			check.getenv = stubArchiveEnv{vars: map[string]string{
				"GC_CITY_RUNTIME_DIR": runtimeDir,
			}}.get
			if got := check.resolveArchiveRepo(); got != paths[tt.want] {
				t.Fatalf("resolveArchiveRepo() = %q, want %q", got, paths[tt.want])
			}
		})
	}
}

func TestDoDoctorRegistersJsonlArchiveCheck(t *testing.T) {
	clearGCEnv(t)
	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeCityToml(t, cityDir, `[workspace]
name = "demo"

[beads]
provider = "file"
`)
	writePackToml(t, cityDir, `[pack]
name = "demo"
schema = 1
`)
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, false)
	t.Setenv("GC_JSONL_ARCHIVE_REPO", archiveDir)

	prevCityFlag := cityFlag
	prevCityDoltCheck := newDoctorDoltServerCheck
	prevRigDoltCheck := newDoctorRigDoltServerCheck
	t.Cleanup(func() {
		cityFlag = prevCityFlag
		newDoctorDoltServerCheck = prevCityDoltCheck
		newDoctorRigDoltServerCheck = prevRigDoltCheck
	})
	cityFlag = cityDir
	newDoctorDoltServerCheck = func(cityPath string, _ bool) *doctor.DoltServerCheck {
		return doctor.NewDoltServerCheck(cityPath, true)
	}
	newDoctorRigDoltServerCheck = func(cityPath string, rig config.Rig, _ bool) *doctor.RigDoltServerCheck {
		return doctor.NewRigDoltServerCheck(cityPath, rig, true)
	}

	var stdout, stderr strings.Builder
	_ = doDoctor(doctorOpts{Verbose: true}, &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if !strings.Contains(out, "jsonl-archive") {
		t.Fatalf("doctor output missing jsonl-archive check:\n%s", out)
	}
	if !strings.Contains(out, "local-only mode") {
		t.Fatalf("doctor output missing local-only warning:\n%s", out)
	}
}

func TestDoDoctorJSONOutputIncludesArchiveCheck(t *testing.T) {
	clearGCEnv(t)
	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeCityToml(t, cityDir, `[workspace]
name = "demo"

[beads]
provider = "file"
`)
	writePackToml(t, cityDir, `[pack]
name = "demo"
schema = 1
`)
	archiveDir := filepath.Join(cityDir, "archive")
	initBareArchiveRepo(t, archiveDir, false)
	t.Setenv("GC_JSONL_ARCHIVE_REPO", archiveDir)

	prevCityFlag := cityFlag
	prevCityDoltCheck := newDoctorDoltServerCheck
	prevRigDoltCheck := newDoctorRigDoltServerCheck
	t.Cleanup(func() {
		cityFlag = prevCityFlag
		newDoctorDoltServerCheck = prevCityDoltCheck
		newDoctorRigDoltServerCheck = prevRigDoltCheck
	})
	cityFlag = cityDir
	newDoctorDoltServerCheck = func(cityPath string, _ bool) *doctor.DoltServerCheck {
		return doctor.NewDoltServerCheck(cityPath, true)
	}
	newDoctorRigDoltServerCheck = func(cityPath string, rig config.Rig, _ bool) *doctor.RigDoltServerCheck {
		return doctor.NewRigDoltServerCheck(cityPath, rig, true)
	}

	var stdout, stderr strings.Builder
	_ = doDoctor(doctorOpts{JSON: true}, &stdout, &stderr)

	out := stdout.String()
	if !strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("expected JSON object, got:\n%s", out)
	}
	var decoded struct {
		Passed  int
		Warned  int
		Failed  int
		Results []struct {
			Name    string
			Status  string
			Message string
			FixHint string `json:"fix_hint"`
		}
	}
	if err := jsonUnmarshalString(out, &decoded); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v\n%s", err, out)
	}
	var found *struct {
		Name    string
		Status  string
		Message string
		FixHint string `json:"fix_hint"`
	}
	for i := range decoded.Results {
		if decoded.Results[i].Name == "jsonl-archive" {
			found = &decoded.Results[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("jsonl-archive check missing from JSON output:\n%s", out)
	}
	if found.Status != "warning" {
		t.Fatalf("jsonl-archive status = %q, want \"warning\"", found.Status)
	}
	if !strings.Contains(found.Message, "local-only mode") {
		t.Fatalf("jsonl-archive message = %q", found.Message)
	}
	if found.FixHint == "" {
		t.Fatalf("expected fix_hint in JSON result")
	}
}

func TestFormatArchivePushFailureMessage(t *testing.T) {
	tests := []struct {
		count  int
		stderr string
		want   string
	}{
		{1, "", "push mode, 1 consecutive push failure(s)"},
		{5, "  ", "push mode, 5 consecutive push failure(s)"},
		{2, "fatal: remote rejected", "push mode, 2 consecutive push failure(s). Last stderr: fatal: remote rejected"},
	}
	for _, tt := range tests {
		got := formatArchivePushFailureMessage(tt.count, tt.stderr)
		if got != tt.want {
			t.Errorf("formatArchivePushFailureMessage(%d, %q) = %q, want %q", tt.count, tt.stderr, got, tt.want)
		}
	}
}
