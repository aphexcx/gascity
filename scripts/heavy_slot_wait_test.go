package scripts_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests look at a run while every slot is taken: what it says, what it
// has done already, and what it makes of a change in the meantime.

// fill takes every slot, so that whoever asks has to wait.
func (q heavyQueue) fill(t *testing.T) {
	t.Helper()
	for _, slot := range []string{"1", "2"} {
		if err := os.Mkdir(q.base+"-"+slot+".lock", 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// open gives back what fill took, or the slots that it names of it.
func (q heavyQueue) open(t *testing.T, slots ...string) {
	t.Helper()
	if len(slots) == 0 {
		slots = []string{"1", "2"}
	}
	for _, slot := range slots {
		if err := os.Remove(q.base + "-" + slot + ".lock"); err != nil {
			t.Error(err)
		}
	}
}

// slotRun is a run that a test watches while it goes on.
type slotRun struct {
	cmd  *exec.Cmd
	log  string
	done chan struct{}
}

func startSlotRun(t *testing.T, dir string, env []string, name string, args ...string) *slotRun {
	t.Helper()
	r := &slotRun{cmd: testCommand(name, args...), log: filepath.Join(t.TempDir(), "said"), done: make(chan struct{})}
	log, err := os.Create(r.log)
	if err != nil {
		t.Fatal(err)
	}
	r.cmd.Dir, r.cmd.Env, r.cmd.Stdout, r.cmd.Stderr = dir, env, log, log
	r.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = r.cmd.Wait() // ProcessState has the result.
		close(r.done)
	}()
	t.Cleanup(r.stop)
	return r
}

// stop ends the run as a lane's command limit does: all that it started, at once.
// The tool still writes to its queue then, so this waits for the last of them.
func (r *slotRun) stop() {
	select {
	case <-r.done:
	default:
		_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGTERM)
		<-r.done
		processGone(-r.cmd.Process.Pid, 20*time.Second)
	}
}

func (r *slotRun) said(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(r.log)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// watch returns when the run has ended or ready holds, and says which.
func (r *slotRun) watch(t *testing.T, ready func() bool) (ended bool) {
	t.Helper()
	look := time.NewTicker(20 * time.Millisecond)
	defer look.Stop()
	limit := time.After(time.Minute)
	for {
		select {
		case <-r.done:
			return true
		case <-limit:
			r.stop()
			t.Errorf("%v went on for ever\n%s", r.cmd.Args, r.said(t))
			return true
		case <-look.C:
			if ready() {
				return false
			}
		}
	}
}

// waits fails unless the run says that it waits.
func (r *slotRun) waits(t *testing.T) {
	t.Helper()
	if r.watch(t, func() bool { return heavySlotWaits(r.said(t)) }) {
		t.Errorf("%v ended without a wait\n%s", r.cmd.Args, r.said(t))
	}
}

// ends returns the run's result, and fails when it waits for a slot first.
func (r *slotRun) ends(t *testing.T) (int, string) {
	t.Helper()
	if !r.watch(t, func() bool { return heavySlotWaits(r.said(t)) }) {
		t.Errorf("%v waits for a slot", r.cmd.Args)
		r.stop()
	}
	return r.cmd.ProcessState.ExitCode(), r.said(t)
}

// result waits for the end of a run that has its slot now.
func (r *slotRun) result(t *testing.T) (int, string) {
	t.Helper()
	r.watch(t, func() bool { return false })
	return r.cmd.ProcessState.ExitCode(), r.said(t)
}

// indexTree names the content of the index, as `git commit` would take it.
func (f *hookModeFixture) indexTree(t *testing.T) string {
	t.Helper()
	return f.git(t, "write-tree")
}

const (
	callLintStaged = "make lint-changed LINT_CHANGED_SCOPE=staged LINT_FLAGS=--new-from-rev=HEAD --whole-files"
	callLintMac    = "make lint-changed LINT_CHANGED_SCOPE=tracked LINT_FLAGS=--allow-serial-runners --new-from-rev=HEAD --whole-files"
	askedContent   = "package alpha\n\n// asked for\n"
	laterContent   = "package alpha\n\n// saved later\n"
)

// askedFor is askedContent for a file of any folder, whose package has its name.
func askedFor(path string) string {
	return strings.Replace(askedContent, "alpha", filepath.Base(filepath.Dir(path)), 1)
}

// A lane works on while its commit waits. What it saved, staged or committed
// in the meantime is not what it asked to commit, so the commit is refused
// before its first step, and everything stays as the lane has it.
func TestHeavySlotWaitingCommitRefusesAChange(t *testing.T) {
	t.Parallel()
	light := []string{"GC_PRECOMMIT=light"}
	saves := func(path string) func(*testing.T, *hookModeFixture) {
		return func(t *testing.T, f *hookModeFixture) { f.write(t, path, laterContent) }
	}
	stages := func(path string) func(*testing.T, *hookModeFixture) {
		return func(t *testing.T, f *hookModeFixture) {
			f.write(t, path, laterContent)
			f.git(t, "add", path)
		}
	}
	deletes := func(path string) func(*testing.T, *hookModeFixture) {
		return func(t *testing.T, f *hookModeFixture) {
			if err := os.Remove(filepath.Join(f.repo, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A dashboard whose build takes a setting from a file that Git ignores.
	const web = "internal/api/dashboardspa/web/frontend/"
	builds := []string{"PLANT_AT=" + callDashboard, "PLANT_DO=cat " + web + ".env* > internal/api/dashboardspa/dist/app.js"}
	for name, tc := range map[string]struct {
		file   string // The commit's only file.
		before func(*testing.T, *hookModeFixture)
		env    []string
		change func(*testing.T, *hookModeFixture)
		names  string
	}{
		"full, a file saved before is staged": {file: "alpha/alpha.go", before: saves("alpha/new.go"), change: stages("alpha/new.go"), names: "alpha/new.go"},
		"light, its renamed file is saved again": {file: "alpha/moved_darwin.go", env: light, change: saves("alpha/moved_darwin.go"), names: "alpha/moved_darwin.go", before: func(t *testing.T, f *hookModeFixture) {
			f.git(t, "mv", "-f", "alpha/spawn_darwin.go", "alpha/moved_darwin.go")
		}},
		"light, its file is saved again":  {file: "alpha/spawn_darwin.go", env: light, change: saves("alpha/spawn_darwin.go"), names: "alpha/spawn_darwin.go"},
		"light, something is staged":      {file: "alpha/spawn_darwin.go", env: light, change: stages("README.md"), names: "README.md"},
		"light, a generator reads it":     {file: "internal/supervisor/config.go", env: light, change: saves("alpha/alpha.go"), names: "alpha/alpha.go"},
		"full, its file is saved again":   {file: "alpha/alpha.go", change: saves("alpha/alpha.go"), names: "alpha/alpha.go"},
		"full, one staged and one saved":  {file: "alpha/alpha.go", change: func(t *testing.T, f *hookModeFixture) { stages("README.md")(t, f); saves("alpha/alpha.go")(t, f) }, names: "README.md alpha/alpha.go"},
		"full, something is staged":       {file: "alpha/alpha.go", change: stages("README.md"), names: "README.md"},
		"full, a generated file is saved": {file: "alpha/alpha.go", change: saves("docs/reference/cli.md"), names: "docs/reference/cli.md"},
		"full, an embedded file is saved": {file: "alpha/alpha.go", change: saves("internal/supervisor/unit.tmpl"), names: "internal/supervisor/unit.tmpl"},
		"full, an ignored embedded file":  {file: "alpha/alpha.go", change: saves("internal/supervisor/host.local.tmpl"), names: "internal/supervisor/host.local.tmpl"},
		"full, the client's script":       {file: "alpha/alpha.go", change: saves("scripts/gen-client.sh"), names: "scripts/gen-client.sh"},
		"full, the dashboard's source":    {file: "alpha/alpha.go", change: saves(web + "src/app.ts"), names: web + "src/app.ts"},
		"full, the dashboard's settings":  {file: "alpha/alpha.go", before: stages(web + "src/app.ts"), env: builds, change: saves(hookModeWebSettings), names: hookModeWebSettings},
		"full, more dashboard settings":   {file: "alpha/alpha.go", before: stages(web + "src/app.ts"), env: builds, change: saves(web + ".env.production.local"), names: web + ".env.production.local"},
		"light, the formatter's settings": {file: "alpha/spawn_darwin.go", env: light, change: saves(".golangci.yml"), names: ".golangci.yml"},
		"light, the formatter's script":   {file: "alpha/spawn_darwin.go", env: light, change: saves("scripts/precommit-format-staged-go"), names: "scripts/precommit-format-staged-go"},
		"light, the formatter's target":   {file: "alpha/spawn_darwin.go", env: light, change: saves("GNUmakefile"), names: "GNUmakefile"},
		"full, its file is deleted":       {file: "alpha/alpha.go", change: deletes("alpha/alpha.go"), names: "alpha/alpha.go"},
		// Go still finds what the pattern matches, and no longer names this one.
		"full, one of its embedded files is deleted": {file: "alpha/alpha.go", change: deletes("internal/supervisor/unit.tmpl"), names: "internal/supervisor/unit.tmpl"},
		// Without it Go names no embedded file of the package at all.
		"light, the only file of a pattern is deleted": {file: "internal/supervisor/config.go", env: light, change: deletes("internal/supervisor/notice.txt"), names: "internal/supervisor/notice.txt"},
		// Asked by a go.mod for a Go that it is not, Go names nothing at all.
		"full, another version of Go": {file: "alpha/alpha.go", names: "go.mod", change: func(t *testing.T, f *hookModeFixture) {
			f.write(t, "go.mod", "module example.com/fixture\n\ngo 1.999\n")
		}},
		"full, a generator reads it": {
			file: "alpha/alpha.go", change: saves("alpha/new.go"), names: "alpha/new.go",
			env: []string{"PLANT_AT=genspec", "PLANT_DO=cat alpha/new.go > " + hookModeSpec},
		},
		"full, HEAD names another branch": {file: "alpha/alpha.go", names: "HEAD", change: func(t *testing.T, f *hookModeFixture) {
			f.git(t, "switch", "-q", "-c", "other")
		}},
		"full, HEAD moves": {file: "alpha/alpha.go", names: "HEAD", change: func(t *testing.T, f *hookModeFixture) {
			f.git(t, "update-ref", "HEAD", f.git(t, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "another"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHookModeFixture(t)
			f.write(t, tc.file, askedFor(tc.file))
			f.git(t, "add", tc.file)
			if tc.before != nil {
				tc.before(t, f)
			}
			f.reset(t)
			q.fill(t)
			run := startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), tc.env...), "git", "commit", "-qm", "change")
			run.waits(t)
			tc.change(t, f)
			head, index, folder := f.git(t, "rev-parse", "HEAD"), f.indexTree(t), f.git(t, "status", "--porcelain")
			q.open(t)
			code, out := run.result(t)

			said := regexp.MustCompile(`(?m)^pre-commit: refused.*$`).FindAllString(out, -1)
			if code == 0 || len(said) != 1 || !strings.Contains(said[0], "these changed: "+tc.names+". Stage what belongs to it and commit again") {
				t.Errorf("exit %d, lines %q, want a red end and one line that names %q\n%s", code, said, tc.names, out)
			}
			if now := f.git(t, "rev-parse", "HEAD"); now != head {
				t.Errorf("a commit was made:\n%s", f.git(t, "show", now))
			}
			if now := f.indexTree(t); now != index {
				t.Errorf("the index changed:\n%s", f.git(t, "diff-tree", "-p", index, now))
			}
			if now := f.git(t, "status", "--porcelain"); now != folder {
				t.Errorf("the folder was\n%s\nand is\n%s", folder, now)
			}
			f.requireCalls(t, callBeads)
			q.requireOne(t, "ex-lane1")
		})
	}
}

// Beside it the commits that a wait must not stop, each step of them once.
func TestHeavySlotWaitingCommitRunsEachStepOnce(t *testing.T) {
	t.Parallel()
	light := []string{"GC_PRECOMMIT=light"}
	unrelated := append([]string{"README.md", "docs/guides/guide.md", "notes.txt", "internal/supervisor/config.go.orig", "scripts/test-output/run.log"}, hookModeDocuments...)
	formats := func(path string) []string {
		return []string{"PLANT_AT=fmt-staged-go", "PLANT_DO=echo '// formatted' >> " + path}
	}
	full := []string{callBeads, callInventories, callFormat, callLintStaged, callCGO, callSpec, callClient, callSchema, callVet}
	webSettings := []string{hookModeWebSettings, hookModeWebSettings + ".local", hookModeWebSettings + ".production", hookModeWebSettings + ".production.local"}
	for name, tc := range map[string]struct {
		file   string
		before string // Content that stands unstaged when the commit begins.
		args   []string
		env    []string
		steps  []string
		saved  []string // Files that the lane saves in the wait.
		gone   string   // A file that the lane deletes in the wait.
		want   string   // What the commit then holds of file.
		more   string   // Another file that the commit holds.
	}{
		"light": {
			file: "alpha/spawn_darwin.go", env: append(formats("alpha/spawn_darwin.go"), light...),
			steps: []string{callBeads, callFormat, callCGO, callLintMac, "go vet ./alpha"},
			saved: append([]string{"alpha/alpha.go", "alpha/new.go", hookModeWebSettings}, unrelated...), want: askedContent + "// formatted\n",
		},
		"light, with the schema": {
			file: "internal/supervisor/config.go", env: light,
			steps: []string{callBeads, callFormat, callCGO, callSchema},
			saved: append([]string{"internal/api/dashboardspa/web/frontend/src/app.ts", hookModeWebSettings}, unrelated...), want: askedFor("internal/supervisor/config.go"),
			gone: "scripts/check-inventories.py",
		},
		"full": {
			// It builds no dashboard, so the settings of one do not count.
			file: "alpha/alpha.go", env: formats("alpha/alpha.go"), steps: full,
			saved: append(webSettings, unrelated...), want: askedContent + "// formatted\n",
		},
		"full, unstaged before it began": {
			file: "alpha/alpha.go", before: askedContent + "// not staged\n", steps: full,
			want: askedContent + "// not staged\n",
		},
		"full, the beads chain stages": {
			file: "alpha/alpha.go", steps: full, want: askedContent, more: "ledger.txt",
			env: []string{"PLANT_AT=" + callBeads, "PLANT_DO=echo entry > ledger.txt; git add ledger.txt"},
		},
		"full, a step finds no pipe of the wait": {
			file: "alpha/alpha.go", steps: full, want: askedContent,
			env: []string{"PLANT_AT=" + callVet, "PLANT_DO=if [ -e /dev/fd/63 ]; then exit 1; fi"},
		},
		"full, all changes":  {file: "alpha/alpha.go", args: []string{"-a"}, steps: full, saved: []string{"README.md"}, want: askedContent},
		"full, a named path": {file: "alpha/alpha.go", args: []string{"--", "alpha/alpha.go"}, steps: full, saved: []string{"README.md"}, want: askedContent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHookModeFixture(t)
			f.write(t, tc.file, askedFor(tc.file))
			if tc.args == nil {
				f.git(t, "add", tc.file)
			}
			if tc.before != "" {
				f.write(t, tc.file, tc.before)
			}
			f.reset(t)
			q.fill(t)
			env := append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t))
			run := startSlotRun(t, f.repo, append(env, tc.env...), "git", append([]string{"commit", "-qm", "change"}, tc.args...)...)
			run.waits(t)
			f.requireCalls(t, callBeads)
			for _, path := range tc.saved {
				f.write(t, path, laterContent)
			}
			if tc.gone != "" {
				if err := os.Remove(filepath.Join(f.repo, tc.gone)); err != nil {
					t.Fatal(err)
				}
			}
			q.open(t)
			if code, out := run.result(t); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			f.requireCalls(t, tc.steps...)
			q.requireOne(t, "ex-lane1")
			files := strings.Fields(tc.file + " " + tc.more)
			slices.Sort(files)
			if got := strings.Fields(f.git(t, "diff", "--name-only", f.base, "HEAD")); !slices.Equal(got, files) {
				t.Errorf("the commit holds %v, want %v", got, files)
			}
			if got := f.git(t, "show", "HEAD:"+tc.file) + "\n"; got != tc.want {
				t.Errorf("the commit holds %q, want %q", got, tc.want)
			}
			for _, path := range tc.saved {
				body, err := os.ReadFile(filepath.Join(f.repo, path))
				if err != nil || string(body) != laterContent {
					t.Errorf("%s is no longer what the lane saved: %q, %v", path, body, err)
				}
			}
		})
	}
}

// Whether a commit of Go files moves the API, and with it the dashboard, shows
// when the generators have run. A setting that changed in the wait still refuses
// it then, before a build takes the setting in.
func TestHeavySlotWaitingCommitRefusesSettingsOfALateDashboard(t *testing.T) {
	t.Parallel()
	q, f := newHeavyQueue(t), newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", askedContent)
	f.git(t, "add", "alpha/alpha.go")
	f.reset(t)
	q.fill(t)
	env := append(append(slices.Clone(f.env), q.env(t)...), "PLANT_AT="+callSpec, "PLANT_DO=echo moved > "+hookModeSpec)
	run := startSlotRun(t, f.repo, env, "git", "commit", "-qm", "change")
	run.waits(t)
	f.write(t, hookModeWebSettings, laterContent)
	q.open(t)
	code, out := run.result(t)
	said := regexp.MustCompile(`(?m)^pre-commit: refused.*$`).FindAllString(out, -1)
	if code == 0 || len(said) != 1 || !strings.Contains(said[0], "these changed: "+hookModeWebSettings+". ") {
		t.Errorf("exit %d, lines %q, want a red end and one line that names the settings\n%s", code, said, out)
	}
	f.requireCalls(t, callBeads, callInventories, callFormat, callLintStaged, callCGO, callSpec, callClient, callSchema, callVet)
	if now := f.git(t, "rev-parse", "HEAD"); now != f.base {
		t.Errorf("a commit was made:\n%s", f.git(t, "show", now))
	}
	q.requireOne(t, "ex-lane1")
}

// Before it waits the hook asks Go what its generators are built from. That is
// the Go that they run with later, also for a lane whose GOROOT names a folder
// that is gone, which the toolchain script repairs.
func TestHeavySlotWaitingCommitAsksTheGoOfItsGenerators(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, q heavyQueue, f *hookModeFixture, env ...string) *slotRun {
		f.write(t, "alpha/alpha.go", askedContent)
		f.git(t, "add", "alpha/alpha.go")
		f.reset(t)
		q.fill(t)
		return startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), env...), "git", "commit", "-qm", "change")
	}
	t.Run("an inherited root is gone", func(t *testing.T) {
		t.Parallel()
		q, f := newHeavyQueue(t), newHookModeFixture(t)
		copyHeavySlotFiles(t, f.repo, "scripts/lib/go-toolchain.sh")
		// Both installations of Go note who was asked for what, and name the
		// second one as the root. In the wait that one moves, as an update does it.
		dir, first := t.TempDir(), filepath.Join(f.bin, "go")
		goroot, asked, fixture, git := filepath.Join(dir, "goroot"), filepath.Join(dir, "asked"), filepath.Join(dir, "fixture-go"), filepath.Join(dir, "git")
		if err := os.Rename(first, fixture); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(goroot, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		second := filepath.Join(goroot, "bin", "go")
		for _, path := range []string{first, second} {
			writeExecutable(t, path, `#!/usr/bin/env bash
root=`+shellQuote(goroot)+`
if [ ! -d "$root" ]; then root=$root.new; fi
if [ "$*" = "env GOROOT" ]; then echo "$root"; exit; fi
echo "$1 $0" >> `+shellQuote(asked)+`
if [ "${GOROOT-}" = "$root" ]; then unset GOROOT; fi
if [ "$1" = list ]; then export GIT_TRACE=`+shellQuote(git)+`; fi
exec `+shellQuote(fixture)+` "$@"
`)
		}
		run := start(t, q, f, "GOROOT="+filepath.Join(dir, "removed"), "PLANT_AT="+callSchema, "PLANT_DO=echo by another Go > docs/reference/cli.md")
		run.waits(t)
		if err := os.Rename(goroot, goroot+".new"); err != nil {
			t.Fatal(err)
		}
		q.open(t)
		code, out := run.result(t)
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		requireWrittenOver(t, out, "docs/reference/cli.md")
		body, err := os.ReadFile(asked)
		if err != nil {
			t.Fatal(err)
		}
		// The look after the wait asks what PATH still has, for the version that
		// the first one had.
		moved := filepath.Join(goroot+".new", "bin", "go")
		want := []string{"list " + second, "list " + first, "run " + moved, "generate " + moved, "run " + moved}
		if got := regexp.MustCompile(`(?m)^(list|run|generate) .*$`).FindAllString(string(body), -1); !slices.Equal(got, want) {
			t.Errorf("Go was asked for\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		// It would take the lock of the index in which the hook collects the names.
		if started, err := os.ReadFile(git); err == nil {
			t.Errorf("Go started Git during the look:\n%s", started)
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("Go gives no answer", func(t *testing.T) {
		t.Parallel()
		q, f := newHeavyQueue(t), newHookModeFixture(t)
		writeExecutable(t, filepath.Join(f.bin, "go"), "#!/bin/sh\necho \"go: planted fault in $1\" >&2\nexit 1\n")
		if code, out := start(t, q, f).ends(t); code == 0 || !strings.Contains(out, "go: planted fault in list") {
			t.Errorf("exit %d, want a red end in Go's own words\n%s", code, out)
		}
		f.requireCalls(t, callBeads)
	})
}

// A checkout can lack an embedded file already when its commit begins. Go then
// names no embedded file of that package, and another one that goes in the wait
// would not be missed. Its generators cannot run anyway, so it does not wait.
func TestHeavySlotCommitThatCannotBeReadDoesNotWait(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ file, env string }{
		"the schema docs alone": {file: "internal/supervisor/config.go", env: "GC_PRECOMMIT=light"},
		"all generators":        {file: "alpha/alpha.go", env: "GC_PRECOMMIT="},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, f := newHeavyQueue(t), newHookModeFixture(t)
			f.write(t, tc.file, askedFor(tc.file))
			f.git(t, "add", tc.file)
			if err := os.Remove(filepath.Join(f.repo, "internal/supervisor/notice.txt")); err != nil {
				t.Fatal(err)
			}
			f.reset(t)
			index, folder := f.indexTree(t), f.git(t, "status", "--porcelain")
			q.fill(t)
			run := startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), tc.env), "git", "commit", "-qm", "change")
			code, out := run.ends(t)
			said := regexp.MustCompile(`(?m)^pre-commit: refused.*$`).FindAllString(out, -1)
			if code == 0 || len(said) != 1 || !strings.Contains(out, "pattern notice.txt: no matching files found") {
				t.Errorf("exit %d, lines %q, want a red end, one line of the hook, and Go's own words\n%s", code, said, out)
			}
			f.requireCalls(t, callBeads)
			if now := f.indexTree(t); now != index {
				t.Errorf("the index changed:\n%s", f.git(t, "diff-tree", "-p", index, now))
			}
			if now := f.git(t, "status", "--porcelain"); now != folder {
				t.Errorf("the folder was\n%s\nand is\n%s", folder, now)
			}
			if got := q.taken(t); len(got) != 0 {
				t.Errorf("slots taken by %v, want none", got)
			}
		})
	}
}

// The formatter can bring a light commit to its first check that needs a slot.
// What it did is staged when the wait begins, and stays done.
func TestHeavySlotLightCommitWaitsAfterItsFormatter(t *testing.T) {
	t.Parallel()
	const formatted = "//go:build darwin\n\npackage alpha\n\n// formatted\n"
	// Refused for the setting it has no wait. "Nothing ran" is of the slot's run.
	t.Run("no setting", func(t *testing.T) {
		t.Parallel()
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", askedContent)
		f.git(t, "add", "alpha/alpha.go")
		out, err := f.try(append(heavySlotSetting(t, ""), "GC_PRECOMMIT=light", "PLANT_AT=fmt-staged-go", "FORMATTED="+formatted, `PLANT_DO=printf %s "$FORMATTED" > alpha/alpha.go`), "git", "commit", "-qm", "change")
		if err == nil || !strings.Contains(out, "heavy-slot: nothing ran: ") || !strings.HasSuffix(out, "\npre-commit: before that the hook formatted this commit's Go files and staged them") {
			t.Errorf("%v, want a red end that says what the hook did\n%s", err, out)
		}
	})
	for name, tc := range map[string]struct {
		change  func(*testing.T, *hookModeFixture)
		steps   []string
		refused string
	}{
		"made": {steps: []string{callBeads, callFormat, callCGO, callLintMac, "go vet ./alpha"}},
		"refused": {steps: []string{callBeads, callFormat}, refused: "these changed: README.md. Stage what belongs to it and commit again", change: func(t *testing.T, f *hookModeFixture) {
			f.write(t, "README.md", laterContent)
			f.git(t, "add", "README.md")
		}},
		"refused, what the hook staged is no longer staged": {steps: []string{callBeads, callFormat}, refused: "these changed: alpha/alpha.go. Stage what belongs to it and commit again", change: func(t *testing.T, f *hookModeFixture) {
			f.git(t, "reset", "-q", "--", "alpha/alpha.go")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q, f := newHeavyQueue(t), newHookModeFixture(t)
			f.write(t, "alpha/alpha.go", askedContent)
			f.git(t, "add", "alpha/alpha.go")
			f.reset(t)
			q.fill(t)
			env := append(append(slices.Clone(f.env), q.env(t)...), "GC_PRECOMMIT=light", "PLANT_AT=fmt-staged-go", "FORMATTED="+formatted, `PLANT_DO=printf %s "$FORMATTED" > alpha/alpha.go`)
			run := startSlotRun(t, f.repo, env, "git", "commit", "-qm", "change")
			run.waits(t)
			if got := f.git(t, "show", ":alpha/alpha.go") + "\n"; got != formatted {
				t.Errorf("the index holds %q in the wait, want %q", got, formatted)
			}
			if tc.change != nil {
				tc.change(t, f)
			}
			q.open(t)
			code, out := run.result(t)
			said := regexp.MustCompile(`(?m)^pre-commit: (this commit has to wait|refused).*$`).FindAllString(out, -1)
			// The lane reads this later, when the index can hold something else. What
			// the hook did stays true.
			for _, line := range said {
				if !strings.Contains(line, "the hook formatted this commit's Go files and staged them") || regexp.MustCompile(`(?i)\b(is|are) (formatted|staged)`).MatchString(line) {
					t.Errorf("says %q, want what the hook did and not what the index holds\n%s", line, out)
				}
			}
			if match := regexp.MustCompile(`(?i)nothing (is|was) formatted`).FindString(out); match != "" {
				t.Errorf("says %q after the formatter\n%s", match, out)
			}
			lines := 1
			if tc.refused != "" {
				lines = 2
			}
			if (code != 0) != (tc.refused != "") || len(said) != lines || !strings.Contains(said[lines-1], tc.refused) {
				t.Errorf("exit %d, says %q, want %d lines, the last with %q\n%s", code, said, lines, tc.refused, out)
			}
			f.requireCalls(t, tc.steps...)
			q.requireOne(t, "ex-lane1")
		})
	}
}

// A light commit that gets no slot leaves the lane's files and index alone.
func TestHeavySlotRefusedLightCommitChangesNothing(t *testing.T) {
	t.Parallel()
	for name, setting := range map[string]func(*testing.T) []string{
		"setting missing": func(t *testing.T) []string { return heavySlotSetting(t, "") },
		"tool missing":    func(t *testing.T) []string { return heavySlotSetting(t, filepath.Join(t.TempDir(), "gone.py")) },
		"no slot": func(t *testing.T) []string {
			if os.Getenv("GC_TEST_HEAVY_SLOT_TOOL") != "" {
				t.Skip("only the stand-in can be told how to end")
			}
			return append(newHeavyQueue(t).env(t), "STAND_IN_RESULT=75")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			const file = "alpha/spawn_darwin.go"
			f.write(t, file, askedContent)
			f.git(t, "add", file)
			f.reset(t)
			index := f.indexTree(t)
			env := append(setting(t), "GC_TEMPLATE=example/worker", "GC_WORKTREE_BEAD_ID=ex-lane1",
				"GC_PRECOMMIT=light", "PLANT_AT=fmt-staged-go", "PLANT_DO=echo '// formatted' >> "+file)
			out, err := f.try(env, "git", "commit", "-qm", "change")
			if err == nil || f.git(t, "rev-parse", "HEAD") != f.base {
				t.Errorf("the commit was made\n%s", out)
			}
			f.requireCalls(t, callBeads)
			body, err := os.ReadFile(filepath.Join(f.repo, file))
			if err != nil || string(body) != askedContent {
				t.Errorf("the file is now %q, %v", body, err)
			}
			if now := f.indexTree(t); now != index {
				t.Errorf("the index changed:\n%s", f.git(t, "diff-tree", "-p", index, now))
			}
		})
	}
}

// pathWithoutBazel is the PATH of these tests, with links in place of a folder
// that has a bazel. The fixture's own is then the only one.
func pathWithoutBazel(t *testing.T) string {
	t.Helper()
	folders := filepath.SplitList(os.Getenv("PATH"))
	for i, folder := range folders {
		if _, err := os.Stat(filepath.Join(folder, "bazel")); err != nil {
			continue
		}
		programs, err := os.ReadDir(folder)
		if err != nil {
			t.Fatal(err)
		}
		folders[i] = t.TempDir()
		for _, program := range programs {
			if program.Name() == "bazel" {
				continue
			}
			if err := os.Symlink(filepath.Join(folder, program.Name()), filepath.Join(folders[i], program.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	return strings.Join(folders, string(os.PathListSeparator))
}

// The last line of a whole run vouches for the commit it was started on, and for
// checks that had what they need.
func TestHeavySlotWaitingRangeRefusesAChange(t *testing.T) {
	t.Parallel()
	path := pathWithoutBazel(t)
	for name, tc := range map[string]struct {
		change     func(*testing.T, *hookModeFixture)
		says, step string
	}{
		"another commit": {says: "HEAD moved from ", step: "unchanged tree", change: func(t *testing.T, f *hookModeFixture) {
			f.write(t, "README.md", laterContent)
			f.git(t, "add", "README.md")
			f.git(t, "-c", "core.hooksPath=/dev/null", "commit", "-qm", "another")
		}},
		"a commit below the base": {says: "HEAD moved from ", step: "unchanged tree", change: func(t *testing.T, f *hookModeFixture) {
			f.git(t, "update-ref", "HEAD", f.git(t, "commit-tree", "HEAD^{tree}", "-m", "another"))
		}},
		"a file is saved": {says: "alpha/alpha.go", step: "files to commit", change: func(t *testing.T, f *hookModeFixture) { f.write(t, "alpha/alpha.go", laterContent) }},
		// Without it the inventory check leaves the BUILD files out and still passes.
		"bazel is gone": {says: "bazel is not on PATH", step: "inventories", change: func(t *testing.T, f *hookModeFixture) {
			if err := os.Remove(filepath.Join(f.bin, "bazel")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHookModeFixture(t)
			f.write(t, "alpha/alpha.go", askedContent)
			f.lightCommit(t)
			f.reset(t)
			head, tree := f.git(t, "rev-parse", "HEAD"), f.git(t, "rev-parse", "HEAD^{tree}")
			q.fill(t)
			env := append(append(slices.Clone(f.env), q.env(t)...), "PATH="+f.bin+string(os.PathListSeparator)+path)
			run := startSlotRun(t, f.repo, env, filepath.Join(f.repo, ".githooks", "pre-commit"), "--range", f.base)
			run.waits(t)
			tc.change(t, f)
			q.open(t)
			code, out := run.result(t)
			if code == 0 || !strings.Contains(out, tc.says) {
				t.Errorf("exit %d, want a red end that says %q\n%s", code, tc.says, out)
			}
			requireLastLine(t, out, "check-range: result=failed head="+head+" tree="+tree+" base="+f.base+` step="`+tc.step+`"`)
			f.requireCalls(t)
			q.requireOne(t, "ex-lane1")
		})
	}
}

// A lane whose commit has to wait reads at once where it stands and what to do,
// and nothing of its commit is touched before that.
func TestHeavySlotWaitingCommitSaysWhatToDo(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	q.fill(t)
	line := regexp.MustCompile(`(?m)^pre-commit: .*\bwait.*$`)
	var runs []*slotRun
	var fixtures []*hookModeFixture
	for place, mode := range []string{"light", ""} {
		f := newHookModeFixture(t)
		f.write(t, "alpha/spawn_darwin.go", askedContent)
		f.git(t, "add", "-A")
		f.reset(t)
		index := f.indexTree(t)
		run := startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), "GC_PRECOMMIT="+mode, "GC_WORKTREE_BEAD_ID=ex-lane"+strconv.Itoa(place+1)), "git", "commit", "-qm", "change")
		run.waits(t)
		said := line.FindAllString(run.said(t), -1)
		if len(said) != 1 || !strings.HasPrefix(run.said(t), said[0]) {
			t.Fatalf("mode %q says %q, want one line ahead of all others\n%s", mode, said, run.said(t))
		}
		for _, part := range []string{"number " + strconv.Itoa(place+1) + " in the queue", "for an hour", "in the foreground is cut", "in the background"} {
			if !strings.Contains(said[0], part) {
				t.Errorf("mode %q: %q does not say %q", mode, said[0], part)
			}
		}
		f.requireCalls(t, callBeads)
		if now := f.indexTree(t); now != index {
			t.Errorf("mode %q: the index changed before the wait", mode)
		}
		runs, fixtures = append(runs, run), append(fixtures, f)
	}

	// The first lane's command is cut: Git ends, and nothing may wait on for a
	// commit that is gone. The other lane goes on.
	if err := runs[0].cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-runs[0].done
	if !processGone(-runs[0].cmd.Process.Pid, 20*time.Second) {
		t.Errorf("the wait goes on without its commit\n%s", runs[0].said(t))
		_ = syscall.Kill(-runs[0].cmd.Process.Pid, syscall.SIGKILL)
	}
	fixtures[0].requireCalls(t, callBeads)
	q.open(t)
	if code, out := runs[1].result(t); code != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
	q.requireOne(t, "ex-lane2")

	// With a free slot nobody waits, and nobody says so.
	fixtures[0].reset(t)
	out, err := fixtures[0].try(q.env(t), "git", "commit", "-qm", "change")
	if said := line.FindString(out); err != nil || said != "" {
		t.Errorf("a free slot: %v, says %q\n%s", err, said, out)
	}
}

// shardRunnerFixture runs the repository's own Makefile and shard runners on a
// Mac whose Go only records what it was asked.
type shardRunnerFixture struct {
	root, record string
	env          []string
}

func newShardRunnerFixture(t *testing.T) *shardRunnerFixture {
	t.Helper()
	dir := t.TempDir()
	f := &shardRunnerFixture{root: repoRoot(t), record: filepath.Join(dir, "asked")}
	runner, err := os.ReadFile(filepath.Join(f.root, "scripts/test-integration-shard"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"TestAlpha", "TestBeta"}
	for _, match := range regexp.MustCompile(`(?m)^  (Test\w+)$`).FindAllStringSubmatch(string(runner), -1) {
		names = append(names, match[1])
	}
	slices.Sort(names)
	names = slices.Compact(names)
	bin, goroot := filepath.Join(dir, "bin"), filepath.Join(dir, "goroot")
	standInMac(t, bin)
	writeExecutable(t, filepath.Join(bin, "brew"), "#!/bin/sh\nexit 1\n")
	body := `#!/usr/bin/env bash
if [ "$1" = env ]; then
  case "$2" in GOROOT) echo ` + shellQuote(goroot) + ` ;; GOTMPDIR) ;; GOOS) echo darwin ;; GOARCH) echo arm64 ;; *) echo ` + shellQuote(dir) + `/"$2" ;; esac
  exit 0
fi
printf '%s\n' "$*" >> ` + shellQuote(f.record) + `
echo "${GC_HEAVY_SLOT-unset}" >> ` + shellQuote(f.record+".answers") + `
case " $* " in
  " list ./... ") echo github.com/gastownhall/gascity/example ;;
  *" -list "*) printf '%s\n' ` + strings.Join(names, " ") + ` ;;
esac
`
	if err := os.MkdirAll(filepath.Join(goroot, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(bin, "go"), body)
	writeExecutable(t, filepath.Join(goroot, "bin", "go"), body)
	f.env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "SHELL=/bin/sh",
		"GIT_CONFIG_NOSYSTEM=1", "GC_TEST_NO_SLICE=1", "SYS_USR_CGO_FALLBACK=0", "GC_HEAVY_SLOT_TICKET=ex-lane1",
	}
	return f
}

// tests counts the calls that build or run tests.
func (f *shardRunnerFixture) tests(t *testing.T) int {
	t.Helper()
	body, err := os.ReadFile(f.record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return len(regexp.MustCompile(`(?m)^(test|build|vet|run) `).FindAll(body, -1))
}

// answers lists what the runs of Go were told about a slot, each word once.
func (f *shardRunnerFixture) answers(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(f.record + ".answers")
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(string(body))
	slices.Sort(words)
	return slices.Compact(words)
}

// The commands that TESTING.md gives a lane for one shard, started by hand.
func TestHeavySlotShardRunnersWait(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		command []string
		tests   int
	}{
		"one package":                  {[]string{"scripts/test-go-test-shard", "./cmd/gc", "1", "2"}, 2},
		"integration, through another": {[]string{"scripts/test-integration-shard", "packages-cmd-gc-1-of-2"}, 2},
		"integration, one bucket":      {[]string{"scripts/test-integration-shard", "bdstore"}, 1},
		"integration, all":             {[]string{"scripts/test-integration-shard", "all"}, 12},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			env := append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t))
			run := startSlotRun(t, f.root, env, filepath.Join(f.root, tc.command[0]), tc.command[1:]...)
			run.waits(t)
			if got := f.tests(t); got != 0 {
				t.Errorf("%d Go runs before the slot", got)
			}
			q.open(t)
			if code, out := run.result(t); code != 0 || f.tests(t) != tc.tests {
				t.Errorf("exit %d, %d Go runs, want %d\n%s", code, f.tests(t), tc.tests, out)
			}
			// The one thing that a slot changes for the tests: they are told.
			if got := f.answers(t); !slices.Equal(got, []string{"held"}) {
				t.Errorf("the tests were told %q, want held", got)
			}
			q.requireOne(t, "ex-lane1")
		})
	}
	for name, tc := range map[string]struct {
		env    []string
		slots  int
		answer string
	}{
		"in hosted CI":            {env: []string{"GITHUB_ACTIONS=true"}, answer: "none"},
		"on a Mac with no tool":   {env: heavySlotSetting(t, "none"), answer: "none"},
		"below a run with none":   {env: []string{"GC_HEAVY_SLOT=none"}, answer: "none"},
		"below a run with a slot": {env: []string{"GC_HEAVY_SLOT=held"}, answer: "held"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			for _, command := range [][]string{{"scripts/test-go-test-shard", "./cmd/gc", "1", "2"}, {"scripts/test-integration-shard", "bdstore"}} {
				run := startSlotRun(t, f.root, append(append(slices.Clone(f.env), q.env(t)...), tc.env...), filepath.Join(f.root, command[0]), command[1:]...)
				if code, out := run.ends(t); code != 0 {
					t.Errorf("%v: exit %d\n%s", command, code, out)
				}
			}
			if got := q.taken(t); len(got) != tc.slots {
				t.Errorf("slots taken by %v, want none", got)
			}
			if got := f.answers(t); !slices.Equal(got, []string{tc.answer}) {
				t.Errorf("the tests were told %q, want %s", got, tc.answer)
			}
		})
	}
	t.Run("below a Make goal", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newShardRunnerFixture(t)
		env := append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t))
		run := startSlotRun(t, f.root, env, "make", "test-integration-bdstore", "test-cmd-gc-process-shard")
		if code, out := run.ends(t); code != 0 || f.tests(t) != 3 {
			t.Errorf("exit %d, %d Go runs\n%s", code, f.tests(t), out)
		}
		q.requireOne(t, "ex-lane1")
	})
	// What the checkout's own Git configuration says must not reach these tests:
	// they start the runners where they stand, and a clone can say none.
	t.Run("in a clone that says none", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newShardRunnerFixture(t)
		f.root = filepath.Join(t.TempDir(), "clone")
		copyHeavySlotFiles(t, f.root, "go.mod", "scripts/test-go-test-shard", "scripts/test-path", "scripts/test-gitconfig-path",
			"scripts/lib/go-toolchain.sh", "scripts/lib/common.sh", "scripts/lib/test-slice.sh", "scripts/lib/harness-reap.sh")
		for _, args := range [][]string{{"init", "-q"}, {"config", "gascity.heavySlotTool", "none"}} {
			if code, out := runBounded(t, f.root, f.env, "", "git", args...); code != 0 {
				t.Fatalf("git %v: exit %d\n%s", args, code, out)
			}
		}
		q.fill(t)
		run := startSlotRun(t, f.root, append(slices.Clone(f.env), q.env(t)...), "bash", "scripts/test-go-test-shard", "./cmd/gc", "1", "2")
		run.waits(t)
		q.open(t)
		if code, out := run.result(t); code != 0 || f.tests(t) != 2 {
			t.Errorf("exit %d, %d Go runs\n%s", code, f.tests(t), out)
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("in a slot taken by hand", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newShardRunnerFixture(t)
		env := append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t))
		run := startSlotRun(t, f.root, env, q.tool, "run", "--ticket", "ex-hand2", "--minutes", "20", "--", filepath.Join(f.root, "scripts/test-integration-shard"), "bdstore")
		if code, out := run.ends(t); code != 0 || f.tests(t) != 1 {
			t.Errorf("exit %d, %d Go runs\n%s", code, f.tests(t), out)
		}
		q.requireOne(t, "ex-hand2")
	})
}

// A signal to a runner in a slot ends the tests below the tool.
func TestHeavySlotShardRunnerPassesOnTheEnd(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	f := newReapFixture(t, "    echo $$ > "+shellQuote(pidFile)+"\n    exec sleep 60")
	standInMac(t, f.binDir)
	cmd := f.start(t, append(q.env(t), "GC_HEAVY_SLOT_TICKET=ex-lane1")...)
	pid := waitForPIDFile(t, pidFile, 30*time.Second)
	if got := q.taken(t); len(got) != 1 {
		t.Errorf("slots taken by %v, want one", got)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("a stopped runner returned success")
	}
	if !processGone(pid, 5*time.Second) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Error("the tests went on")
	}
	q.requireOne(t, "ex-lane1")
}

func TestHeavySlotNativeDependencyCheckWaits(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	f := newHeavyMakeFixture(t, "check-native-dependency-surface:\n\tbash scripts/check-native-dependency-surface.sh\n")
	copyHeavySlotFiles(t, f.repo, "scripts/check-native-dependency-surface.sh")
	writeExecutable(t, filepath.Join(filepath.Dir(f.record), "bin", "go"), `#!/usr/bin/env bash
echo "$1 $2" >> "$RECORD"
case "$1 $2" in
  "list -m") echo "github.com/steveyegge/beads v1.0.0" ;;
  "build -trimpath") printf '#!/bin/sh\n' > "$4"; chmod +x "$4" ;;
esac
`)
	q.fill(t)
	run := startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t)), "make", "check-native-dependency-surface")
	run.waits(t)
	if ran := f.ran(t); ran != "" {
		t.Errorf("ran before the slot: %s", ran)
	}
	q.open(t)
	if code, out := run.result(t); code != 0 || !strings.Contains(f.ran(t), "build -trimpath") {
		t.Errorf("exit %d, ran %q\n%s", code, f.ran(t), out)
	}
	q.requireOne(t, "ex-lane1")
}

// What was refused at once without the queue is refused at once with it, and
// in the same words.
func TestHeavySlotWrongGoalDoesNotWait(t *testing.T) {
	t.Parallel()
	const (
		index, number = "invalid shard ", "shard index and total must be positive integers"
		jobs, shards  = "LOCAL_TEST_JOBS must be a positive integer", "CMD_GC_PROCESS_TOTAL must be a positive integer"
		core, budget  = "CORE_SHARD_TOTAL must be a positive integer without leading zeros", "GO_TEST_TIMEOUT must be a Go duration of the form <n>s, <n>m, or <n>h"
	)
	for _, tc := range []struct {
		want string
		args []string
	}{
		{index + "0 of 6", []string{"test-cmd-gc-process-shard", "CMD_GC_PROCESS_SHARD=0"}},
		{index + "7 of 6", []string{"test-cmd-gc-process-shard", "CMD_GC_PROCESS_SHARD=7"}},
		{index + "3 of 2", []string{"test-cmd-gc-process-shard", "CMD_GC_PROCESS_SHARD=3", "CMD_GC_PROCESS_TOTAL=2"}},
		{number, []string{"test-cmd-gc-process-shard", "CMD_GC_PROCESS_TOTAL=six"}},
		{index + "0 of 6", []string{"test-cover-cmdgc-shard", "CMD_GC_COVER_SHARD=0"}},
		{"No rule to make target", []string{"lint-missing"}},
		{"No rule to make target", []string{"vet", "lint-missing"}},
		{"No rule to make target", []string{"test-missing-parallel"}},
		{"No rule to make target", []string{"nosuch", "vet"}},
		{"No rule to make target", []string{"vet", "nosuch"}},
		{index + "8 of 6", []string{"test-cmd-gc-process-shard", "CMD_GC_PROCESS_SHARD=08"}},
		{index + "9 of 8", []string{"test-cover-cmdgc-shard", "CMD_GC_COVER_SHARD=9", "CMD_GC_COVER_TOTAL=08"}},
		{"unknown LINT_CHANGED_SCOPE=nosuch; expected staged, tracked, or worktree", []string{"lint-changed", "LINT_CHANGED_SCOPE=nosuch"}},
		{jobs, []string{"test-fast-parallel", "LOCAL_TEST_JOBS=0"}},
		{shards, []string{"test-fast-parallel", "CMD_GC_PROCESS_TOTAL=six"}},
		{core, []string{"test-fast-parallel", "CORE_SHARD_TOTAL=06"}},
		{budget, []string{"test-fast-parallel", "GO_TEST_TIMEOUT=20"}},
		{shards, []string{"test-cmd-gc-process-parallel", "CMD_GC_PROCESS_TOTAL=0"}},
		{jobs, []string{"test-integration-shards-parallel", "LOCAL_TEST_JOBS=many"}},
		{core, []string{"test-local-full-parallel", "CORE_SHARD_TOTAL=0"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			run := startSlotRun(t, f.root, append(slices.Clone(f.env), q.env(t)...), "make", tc.args...)
			code, out := run.ends(t)
			if code == 0 || !strings.Contains(out, tc.want) || strings.Contains(out, "heavy-slot:") || f.tests(t) != 0 {
				t.Errorf("exit %d, %d Go runs, want %q at once\n%s", code, f.tests(t), tc.want, out)
			}
		})
	}
	// A setting comes by the environment too. Make hands it on as the one value
	// that it is, ahead of the wait and without one, and no shell reads a part of
	// it as a command.
	const fast, process, shardGoal, full = "test-fast-parallel", "test-cmd-gc-process-parallel", "test-integration-shards-parallel", "test-local-full-parallel"
	const command = `20m; : >"$$RAN";`
	for _, tc := range []struct {
		goal, setting, value, want string
		direct                     bool // On a machine without a queue.
	}{
		{fast, "GO_TEST_TIMEOUT", command, budget, false},
		{process, "GO_TEST_TIMEOUT", command, budget, false},
		{shardGoal, "GO_TEST_TIMEOUT", command, budget, false},
		{full, "GO_TEST_TIMEOUT", command, budget, false},
		{fast, "GO_TEST_TIMEOUT", "20 m", budget, false},
		{shardGoal, "GO_TEST_TIMEOUT", "20m ", budget, false},
		{full, "GO_TEST_TIMEOUT", "20\nm", budget, false},
		{fast, "GO_TEST_TIMEOUT", "20 m", budget, true},
		{fast, "CORE_SHARD_TOTAL", "4 x", core, true},
		{process, "LOCAL_TEST_JOBS", "4 x", jobs, true},
		{shardGoal, "LOCAL_TEST_JOBS", "4 x", jobs, true},
		{full, "CMD_GC_PROCESS_TOTAL", "4 x", shards, true},
	} {
		t.Run(fmt.Sprintf("%s=%q %s, no queue %v", tc.setting, tc.value, tc.goal, tc.direct), func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			ran := filepath.Join(filepath.Dir(f.record), "ran")
			env := append(append(slices.Clone(f.env), q.env(t)...), tc.setting+"="+tc.value, "RAN="+ran)
			if tc.direct {
				env = append(env, "GC_HEAVY_SLOT=none")
			}
			code, out := startSlotRun(t, f.root, env, "make", tc.goal).ends(t)
			if code == 0 || !strings.Contains(out, tc.want) || strings.Contains(out, "not found") || f.tests(t) != 0 {
				t.Errorf("exit %d, %d Go runs, want %q at once\n%s", code, f.tests(t), tc.want, out)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Errorf("a shell ran a part of %q", tc.value)
			}
		})
	}
	const one, integration, parallel = "scripts/test-go-test-shard", "scripts/test-integration-shard", "scripts/test-local-parallel"
	manifest := func(content string) string {
		path := filepath.Join(dirWithSpace(t), "tests.manifest")
		writeTestFile(t, path, content)
		return "GO_TEST_MANIFEST=" + path
	}
	for name, tc := range map[string]struct {
		want    string
		command []string
		env     string
	}{
		"one package, shard 0":           {index + "0 of 6", []string{one, "./cmd/gc", "0", "6"}, ""},
		"one package, shard 08 of 6":     {index + "8 of 6", []string{one, "./cmd/gc", "08", "6"}, ""},
		"one package, no number":         {"usage: ", []string{one, "./cmd/gc"}, ""},
		"one package, no such manifest":  {"go test manifest is not readable: /no/such/file", []string{one, "./cmd/gc", "1", "6"}, "GO_TEST_MANIFEST=/no/such/file"},
		"one package, wrong manifest":    {"invalid go test manifest entry in ", []string{one, "./cmd/gc", "1", "6"}, manifest("TestAlpha\nBeta\n")},
		"one package, a name twice":      {"duplicate go test manifest entry: TestAlpha", []string{one, "./cmd/gc", "1", "6"}, manifest("TestAlpha\nTestAlpha\n")},
		"one package, empty manifest":    {"go test manifest contains no tests: ", []string{one, "./cmd/gc", "1", "6"}, manifest("# none\n")},
		"integration, no shard":          {"usage: ", []string{integration}, ""},
		"integration, unknown shard":     {"unknown shard: nosuch", []string{integration, "nosuch"}, ""},
		"integration, a bucket's number": {"unknown shard: bdstore-1-of-2", []string{integration, "bdstore-1-of-2"}, ""},
		"integration, cmd/gc 0 of 6":     {index + "0 of 6", []string{integration, "packages-cmd-gc-0-of-6"}, ""},
		"integration, cmd/gc 08 of 6":    {index + "8 of 6", []string{integration, "packages-cmd-gc-08-of-6"}, ""},
		"integration, core 5 of 4":       {index + "5 of 4", []string{integration, "packages-core-5-of-4"}, ""},
		"integration, tmux 1 of 0":       {index + "1 of 0", []string{integration, "packages-runtime-tmux-1-of-0"}, ""},
		"integration, rest 9 of 8":       {index + "9 of 8", []string{integration, "rest-full-9-of-8"}, ""},
		"integration, smoke 0 of 2":      {index + "0 of 2", []string{integration, "rest-smoke-0-of-2"}, ""},
		"integration, basic 3 of 2":      {index + "3 of 2", []string{integration, "review-formulas-basic-3-of-2"}, ""},
		"integration, retries 0 of 2":    {index + "0 of 2", []string{integration, "review-formulas-retries-0-of-2"}, ""},
		"parallel, no mode":              {"usage: ", []string{parallel}, ""},
		"parallel, unknown mode":         {"usage: ", []string{parallel, "nosuch"}, ""},
		"parallel, wrong number of jobs": {jobs, []string{parallel, "fast"}, "LOCAL_TEST_JOBS=0"},
		"parallel, wrong cmd/gc total":   {shards, []string{parallel, "cmd-gc-process"}, "CMD_GC_PROCESS_TOTAL=0"},
		"parallel, wrong core total":     {core, []string{parallel, "full"}, "CORE_SHARD_TOTAL=06"},
		"parallel, wrong budget":         {budget, []string{parallel, "integration"}, "GO_TEST_TIMEOUT=20x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			env := append(slices.Clone(f.env), q.env(t)...)
			if tc.env != "" {
				env = append(env, tc.env)
			}
			run := startSlotRun(t, f.root, env, filepath.Join(f.root, tc.command[0]), tc.command[1:]...)
			if code, out := run.ends(t); code != 1 || !strings.Contains(out, tc.want) || strings.Contains(out, "heavy-slot:") || f.tests(t) != 0 {
				t.Errorf("exit %d, %d Go runs, want %q at once\n%s", code, f.tests(t), tc.want, out)
			}
		})
	}
	// One small job, and no look at the machine's other processes.
	small := []string{"LOCAL_TEST_JOBS=1", "CMD_GC_PROCESS_TOTAL=1", "GC_TEST_NO_ORPHAN_SWEEP=1"}
	for name, command := range map[string][]string{
		"a right parallel run waits":  {filepath.Join(repoRoot(t), parallel), "cmd-gc-process"},
		"a right parallel goal waits": append([]string{"make", "test-cmd-gc-process-parallel"}, small...),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newShardRunnerFixture(t)
			q.fill(t)
			env := append(append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t)), small...)
			run := startSlotRun(t, f.root, env, command[0], command[1:]...)
			run.waits(t)
			if got := f.tests(t); got != 0 {
				t.Errorf("%d Go runs before the slot", got)
			}
			q.open(t)
			if code, out := run.result(t); code != 0 || f.tests(t) == 0 {
				t.Errorf("exit %d, %d Go runs\n%s", code, f.tests(t), out)
			}
			q.requireOne(t, "ex-lane1")
		})
	}
	t.Run("a right shard waits", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newShardRunnerFixture(t)
		q.fill(t)
		env := append(append(slices.Clone(f.env), q.env(t)...), q.oneSlot(t))
		run := startSlotRun(t, f.root, env, "make", "test-cmd-gc-process-shard", "CMD_GC_PROCESS_SHARD=08", "CMD_GC_PROCESS_TOTAL=09")
		run.waits(t)
		if got := f.tests(t); got != 0 {
			t.Errorf("%d Go runs before the slot", got)
		}
		q.open(t)
		if code, out := run.result(t); code != 0 || f.tests(t) != 2 {
			t.Errorf("exit %d, %d Go runs\n%s", code, f.tests(t), out)
		}
		q.requireOne(t, "ex-lane1")
	})
}
