package scripts_test

import (
	"os"
	ossignal "os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests look at the two starts of a hook that waits: what the second one
// is, what the first one tells the tool and the lane, and who speaks last.

// startRange commits one Go file and starts a whole run over it, below caller if
// there is one. facts is what the run's last line has to say of the commit.
func startRange(t *testing.T, q heavyQueue, caller []string, env ...string) (f *hookModeFixture, run *slotRun, facts string) {
	t.Helper()
	f = newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", askedContent)
	f.lightCommit(t)
	f.reset(t)
	facts = " head=" + f.git(t, "rev-parse", "HEAD") + " tree=" + f.git(t, "rev-parse", "HEAD^{tree}") + " base=" + f.base
	command := append(slices.Clone(caller), filepath.Join(f.repo, ".githooks", "pre-commit"), "--range", f.base)
	return f, startSlotRun(t, f.repo, append(append(slices.Clone(f.env), q.env(t)...), env...), command[0], command[1:]...), facts
}

// dirWithSpace is a temp folder of a kind that a lane's TMPDIR can be too.
func dirWithSpace(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "run area")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// requireLastLine wants the run's one receipt, with nothing after it.
func requireLastLine(t *testing.T, out, want string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if last := lines[len(lines)-1]; last != want || strings.Count(out, "check-range: result=") != 1 {
		t.Errorf("the last line is\n%s\nwant once, and last\n%s\nin\n%s", last, want, out)
	}
}

// What looks at a whole run reads its last line. The queue's tool speaks after
// the checks too, and when it never starts them. Both streams go into one file.
func TestHeavySlotRangeReceiptComesLast(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env          []string
		code         int
		result, step string
		ran          bool
	}{
		"passed":               {result: "passed", ran: true},
		"a check failed":       {env: []string{"PLANT_AT=" + callVet, "PLANT_DO=echo planted fault; exit 7"}, code: 7, result: "failed", step: ` step="vet"`, ran: true},
		"the tool gave up":     {env: []string{"STAND_IN_RESULT=75"}, code: 75, result: "failed", step: ` step="heavy slot"`},
		"the tool ran nothing": {env: []string{"STAND_IN_RESULT=0"}, code: 1, result: "failed", step: ` step="heavy slot"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !tc.ran && os.Getenv("GC_TEST_HEAVY_SLOT_TOOL") != "" {
				t.Skip("only the stand-in can be told how to end")
			}
			q := newHeavyQueue(t)
			scratch := t.TempDir()
			f, run, facts := startRange(t, q, nil, append(tc.env, "TMPDIR="+scratch)...)
			code, out := run.result(t)
			requireLastLine(t, out, "check-range: result="+tc.result+facts+tc.step)
			if code != tc.code {
				t.Errorf("exit %d, want %d\n%s", code, tc.code, out)
			}
			if ran := slices.Contains(f.calls(t), callVet); ran != tc.ran {
				t.Errorf("vet ran: %v, want %v", ran, tc.ran)
			}
			if tc.ran {
				q.requireOne(t, "ex-lane1")
			}
			if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
		})
	}
	t.Run("stopped in the wait", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		q.fill(t)
		f, run, facts := startRange(t, q, nil)
		run.waits(t)
		if err := run.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		code, out := run.result(t)
		if code != 128+int(syscall.SIGTERM) {
			t.Errorf("exit %d, want the signal's", code)
		}
		requireLastLine(t, out, "check-range: result=failed"+facts+` step="heavy slot"`)
		f.requireCalls(t)
		q.open(t)
		if got := q.taken(t); len(got) != 0 {
			t.Errorf("slots taken by %v, want none", got)
		}
	})
	t.Run("stopped in a check", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		pidFile := filepath.Join(t.TempDir(), "pid")
		_, run, facts := startRange(t, q, nil, "PLANT_AT="+callVet, "PLANT_DO=echo $$ > "+shellQuote(pidFile)+"; exec sleep 60")
		pid := waitForPIDFile(t, pidFile, 30*time.Second)
		if err := run.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		code, out := run.result(t)
		if code == 0 {
			t.Error("a stopped run returned success")
		}
		requireLastLine(t, out, "check-range: result=failed"+facts+` step="vet"`)
		if !processGone(pid, 5*time.Second) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Error("the check went on")
		}
		q.requireOne(t, "ex-lane1")
	})
	// Ctrl-C and a lane's command limit reach every process of the group. The
	// command returns when the checks have ended, and not before.
	for name, signal := range map[string]syscall.Signal{"Ctrl-C": syscall.SIGINT, "a command limit": syscall.SIGTERM} {
		t.Run("stopped in a check by "+name, func(t *testing.T) {
			t.Parallel()
			if ossignal.Ignored(signal) {
				t.Skipf("whoever started these tests has them ignore %s, and so does all that they start", signal)
			}
			q := newHeavyQueue(t)
			scratch, notes := dirWithSpace(t), dirWithSpace(t)
			pidFile, ended := filepath.Join(notes, "pid"), filepath.Join(notes, "ended")
			_, run, facts := startRange(t, q, nil, "TMPDIR="+scratch, "PID_FILE="+pidFile, "ENDED="+ended, "PLANT_AT="+callVet,
				`PLANT_DO=trap 'sleep 2 || true; : > "$ENDED"; exit 1' TERM INT; echo $$ > "$PID_FILE"; while :; do sleep 0.1; done`)
			waitForPIDFile(t, pidFile, 30*time.Second)
			if err := syscall.Kill(-run.cmd.Process.Pid, signal); err != nil {
				t.Fatal(err)
			}
			code, out := run.result(t)
			if _, err := os.Stat(ended); err != nil {
				t.Error("the command returned while its check went on")
			}
			if code == 0 {
				t.Error("a stopped run returned success")
			}
			requireLastLine(t, out, "check-range: result=failed"+facts+` step="vet"`)
			q.requireOne(t, "ex-lane1")
			if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
		})
	}
	// A lane's command limit can end the shell alone. Nobody reads the run then,
	// and it must not take a slot for nobody. A run below nohup is meant to go on.
	// Whoever started the shell collects its exit status, or does so much later.
	for name, tc := range map[string]struct{ nohup, uncollected bool }{
		"its caller is gone, nohup false":            {},
		"its caller is gone, nohup true":             {nohup: true},
		"its caller is gone, and nobody collects it": {uncollected: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !tc.nohup && ossignal.Ignored(syscall.SIGHUP) {
				t.Skip("whoever started these tests did so below nohup, and so runs all that they start")
			}
			q := newHeavyQueue(t)
			q.fill(t)
			caller, end := []string{"bash", "-c", `"$@"; exit $?`, "caller"}, "failed"
			if tc.nohup {
				caller, end = append(caller, "nohup"), "passed"
			}
			pidFile := filepath.Join(t.TempDir(), "pid")
			if tc.uncollected {
				// This shell becomes a program that never asks for its children.
				caller = append([]string{"bash", "-c", `"$@" & echo $! > "$PID_FILE"; exec sleep 90`, "parent"}, caller...)
			}
			f, run, facts := startRange(t, q, caller, "PID_FILE="+pidFile)
			run.waits(t)
			pid := run.cmd.Process.Pid
			if tc.uncollected {
				pid = waitForPIDFile(t, pidFile, 30*time.Second)
			}
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if !tc.uncollected {
				<-run.done
			}
			// Nobody but this test would end a hook that goes on here.
			defer func() { _ = syscall.Kill(-run.cmd.Process.Pid, syscall.SIGTERM) }()
			look := time.NewTicker(50 * time.Millisecond)
			defer look.Stop()
			for begin := time.Now(); !strings.Contains(run.said(t), "check-range: result=") && time.Since(begin) < 30*time.Second; <-look.C {
				// The hook looks for its caller once a second.
				if tc.nohup && len(q.held(t)) == 2 && time.Since(begin) > 3*time.Second {
					q.open(t)
				}
			}
			if tc.nohup {
				requireLastLine(t, run.said(t), "check-range: result="+end+facts)
				q.requireOne(t, "ex-lane1")
				return
			}
			requireLastLine(t, run.said(t), "check-range: result="+end+facts+` step="heavy slot"`)
			f.requireCalls(t)
			if err := syscall.Kill(pid, 0); tc.uncollected && err != nil {
				t.Errorf("the caller was collected: %v", err)
			}
		})
	}
}

// The number of a process that has ended can be another one's right after. Here
// the tool ends while the hook sleeps, a signal comes in the same moment, and by
// what `kill -0` says every number is in use.
func TestHeavySlotRangeSignalsOnlyItsTool(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	q.fill(t)
	dir := dirWithSpace(t)
	shell, inUse, signals := filepath.Join(dir, "shell"), filepath.Join(dir, "in-use"), filepath.Join(dir, "signals")
	writeTestFile(t, inUse, "")
	writeTestFile(t, shell, `case $0 in */pre-commit)
  kill() {
    if [ "$1" = -0 ] && [ -e "$IN_USE" ]; then return 0; fi
    printf '%s\n' "$*" >> "$SIGNALS"
    builtin kill "$@"
  } ;;
esac
`)
	f, run, facts := startRange(t, q, nil, "BASH_ENV="+shell, "IN_USE="+inUse, "SIGNALS="+signals)
	run.waits(t)
	hook := run.cmd.Process.Pid
	// A stopped hook would not hear the end of this test, and one that takes every
	// number for its tool would not end.
	t.Cleanup(func() {
		_ = os.Remove(inUse)
		_ = syscall.Kill(hook, syscall.SIGCONT)
	})
	processes := func() string {
		out, err := testCommand("ps", "-A", "-ww", "-o", "pid=,ppid=,stat=,command=").Output()
		if err != nil {
			t.Fatalf("ps: %v", err)
		}
		return string(out)
	}
	match := regexp.MustCompile(`(?m)^ *(\d+) +` + strconv.Itoa(hook) + ` .*` + regexp.QuoteMeta(q.tool) + ` run `).FindStringSubmatch(processes())
	if match == nil {
		t.Fatalf("the hook has no tool below it\n%s", run.said(t))
	}
	tool, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	// shown is the state of a process, and nothing when it is gone.
	shown := func(pid int) string {
		if row := regexp.MustCompile(`(?m)^ *` + strconv.Itoa(pid) + ` +\d+ +(\S)`).FindStringSubmatch(processes()); row != nil {
			return row[1]
		}
		return ""
	}
	for _, step := range []struct {
		pid    int
		signal syscall.Signal
		until  string // The state that shows that it came.
	}{{hook, syscall.SIGSTOP, "T"}, {tool, syscall.SIGKILL, "Z"}, {hook, syscall.SIGTERM, ""}, {hook, syscall.SIGCONT, ""}} {
		if err := syscall.Kill(step.pid, step.signal); err != nil {
			t.Fatal(err)
		}
		for begin := time.Now(); step.until != "" && !strings.Contains(step.until, shown(step.pid)); time.Sleep(20 * time.Millisecond) {
			if time.Since(begin) > 30*time.Second {
				t.Fatalf("process %d is in state %q after signal %v", step.pid, shown(step.pid), step.signal)
			}
		}
	}
	for begin := time.Now(); !strings.Contains(run.said(t), "check-range: result=") && time.Since(begin) < 30*time.Second; {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(run.said(t), "check-range: result=") {
		t.Error("the hook waits for another process that has the number of its tool")
	}
	_ = os.Remove(inUse) // The hook of a red run ends now too.
	code, out := run.result(t)
	if code != 128+int(syscall.SIGKILL) {
		t.Errorf("exit %d, want the tool's own end", code)
	}
	requireLastLine(t, out, "check-range: result=failed"+facts+` step="heavy slot"`)
	f.requireCalls(t)
	if sent, err := os.ReadFile(signals); err == nil {
		t.Errorf("sent to a process after the tool, %s, had ended: kill %s", match[1], sent)
	}
}

// The place is kept under the command's own words, so a lane that asks again for
// the same must give the tool the same words.
func TestHeavySlotAsksInTheSameWords(t *testing.T) {
	t.Parallel()
	if os.Getenv("GC_TEST_HEAVY_SLOT_TOOL") != "" {
		t.Skip("only the stand-in notes the words")
	}
	q := newHeavyQueue(t)
	f := newHookModeFixture(t)
	for _, content := range []string{askedContent, laterContent} {
		f.write(t, "alpha/alpha.go", content)
		if out, err := f.commit(t, q.env(t)...); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := f.checkRange(t, f.base, q.env(t)...); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	body, err := os.ReadFile(q.base + "-queue/commands.txt")
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(words) != 4 || words[0] != words[2] || words[1] != words[3] || words[0] == words[1] {
		t.Errorf("asked with %q, want the commit's words twice and the whole run's twice", words)
	}
	// Other words take every place away that a lane has at the moment of the
	// change. TESTING.md says what a lane does then.
	want := `bash -c eval "$GC_PRECOMMIT_TEXT" ` + f.git(t, "rev-parse", "--show-toplevel") + "/.githooks/pre-commit --in-slot"
	if words[0] != want || words[1] != want+" --range "+f.base {
		t.Errorf("asked with %q, want %q, and the same with the range", words[:2], want)
	}
}

// The hook of before 2026-12-28 asked with other words. A lane whose checkout
// got the new hook in the meantime gets the place back as TESTING.md says.
func TestHeavySlotTakesOverThePlaceOfAnOlderHook(t *testing.T) {
	t.Parallel()
	q, f := newHeavyQueue(t), newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", askedContent)
	f.git(t, "add", "alpha/alpha.go")
	f.reset(t)
	q.fill(t)
	env := append(slices.Clone(f.env), q.env(t)...)
	asks := func(ticket string, command ...string) *slotRun {
		run := startSlotRun(t, f.repo, env, q.tool, append([]string{"run", "--ticket", ticket, "--minutes", "60", "--"}, command...)...)
		run.waits(t)
		return run
	}
	asks("ex-lane1", filepath.Join(f.repo, ".githooks", "pre-commit"), "--in-slot").stop()
	other := asks("ex-other2", "true")

	again := startSlotRun(t, f.repo, env, "git", "commit", "-qm", "change")
	again.waits(t)
	if said := again.said(t); !strings.Contains(said, "it is number 2 in the queue") || !strings.Contains(said, "is kept for another job of this ticket") || !strings.Contains(said, "ask with --same") {
		t.Errorf("want the end of the line and the tool's own word on the place\n%s", said)
	}
	again.stop()

	guide, err := os.ReadFile(filepath.Join(repoRoot(t), "TESTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	typed := regexp.MustCompile(`(?m)^heavy-slot\.py (run --same .* --) git commit$`).FindSubmatch(guide)
	if typed == nil {
		t.Fatal("TESTING.md does not say how a lane takes over the place that is kept for the command of an older hook")
	}
	args := strings.Fields(strings.Replace(string(typed[1]), " ID ", " ex-lane1 ", 1))
	over := startSlotRun(t, f.repo, env, q.tool, append(args, "git", "commit", "-qm", "change")...)
	over.waits(t)
	if said := over.said(t); !strings.Contains(said, "you are the first in line") {
		t.Errorf("the old place is not taken over\n%s", said)
	}
	q.open(t)
	for _, run := range []*slotRun{over, other} {
		if code, out := run.result(t); code != 0 {
			t.Errorf("exit %d\n%s", code, out)
		}
	}
	taken := q.taken(t)
	slices.Sort(taken)
	if !slices.Equal(taken, []string{"ex-lane1", "ex-other2"}) {
		t.Errorf("slots taken by %v, want one for each ticket", taken)
	}
	if f.git(t, "rev-parse", "HEAD") == f.base {
		t.Error("no commit was made")
	}
}

// The checkout can hold another hook when the slot comes. The run that waited is
// the one that looks whether it may go on.
func TestHeavySlotWaitingRunKeepsItsHook(t *testing.T) {
	t.Parallel()
	for name, hook := range map[string]string{
		"another hook": "#!/usr/bin/env bash\necho \"another hook\" >> \"$CALLS\"\necho \"check-range: result=passed head=other tree=other base=other\"\n",
		"no hook":      "",
	} {
		// The branch "earlier" has the other hook. The run starts on main.
		revisions := func(t *testing.T) *hookModeFixture {
			f := newHookModeFixture(t)
			f.git(t, "switch", "-q", "-c", "earlier")
			f.git(t, "rm", "-q", ".githooks/pre-commit")
			if hook != "" {
				writeExecutable(t, filepath.Join(f.repo, ".githooks/pre-commit"), hook)
				f.git(t, "add", ".githooks/pre-commit")
			}
			f.git(t, "-c", "core.hooksPath=/dev/null", "commit", "-qm", "earlier")
			f.git(t, "switch", "-q", "main")
			return f
		}
		t.Run(name+", range", func(t *testing.T) {
			t.Parallel()
			q, f := newHeavyQueue(t), revisions(t)
			f.write(t, "alpha/alpha.go", askedContent)
			f.lightCommit(t)
			f.reset(t)
			want := "check-range: result=failed head=" + f.git(t, "rev-parse", "HEAD") + " tree=" + f.git(t, "rev-parse", "HEAD^{tree}") + " base=" + f.base + ` step="unchanged tree"`
			q.fill(t)
			run := startSlotRun(t, f.repo, append(slices.Clone(f.env), q.env(t)...), filepath.Join(f.repo, ".githooks", "pre-commit"), "--range", f.base)
			run.waits(t)
			f.git(t, "switch", "-q", "earlier")
			q.open(t)
			code, out := run.result(t)
			if receipts := regexp.MustCompile(`(?m)^check-range: result=.*$`).FindAllString(out, -1); code == 0 || !slices.Equal(receipts, []string{want}) {
				t.Errorf("exit %d, receipts %q, want %q\n%s", code, receipts, want, out)
			}
			f.requireCalls(t)
			q.requireOne(t, "ex-lane1")
		})
		t.Run(name+", commit", func(t *testing.T) {
			t.Parallel()
			q, f := newHeavyQueue(t), revisions(t)
			f.write(t, "alpha/alpha.go", askedContent)
			f.git(t, "add", "alpha/alpha.go")
			f.reset(t)
			q.fill(t)
			run := startSlotRun(t, f.repo, append(slices.Clone(f.env), q.env(t)...), "git", "commit", "-qm", "change")
			run.waits(t)
			f.git(t, "switch", "-q", "earlier")
			head := f.git(t, "rev-parse", "HEAD")
			q.open(t)
			code, out := run.result(t)
			if code == 0 || !strings.Contains(out, "these changed: .githooks/pre-commit HEAD. Stage what belongs to it and commit again") {
				t.Errorf("exit %d, want a red end and one line that names what changed\n%s", code, out)
			}
			if now := f.git(t, "rev-parse", "HEAD"); now != head {
				t.Errorf("a commit was made:\n%s", f.git(t, "show", "--stat", now))
			}
			f.requireCalls(t, callBeads)
			q.requireOne(t, "ex-lane1")
		})
	}
}

// To see what changes in the wait the hook looks at files that the commit does
// not hold, and at some that Git ignores, where a password can stand. Their
// content does not go into the repository.
func TestHeavySlotWaitingCommitStoresNoContent(t *testing.T) {
	t.Parallel()
	q, f := newHeavyQueue(t), newHookModeFixture(t)
	f.write(t, "alpha/alpha.go", askedContent)
	f.git(t, "add", "alpha/alpha.go")
	f.write(t, hookModeWebSettings, "VITE_GC_SUPERVISOR_URL=not-for-git\n")
	f.write(t, "alpha/new.go", "package alpha\n\n// not staged\n")
	f.reset(t)
	if out, err := f.try(q.env(t), "git", "commit", "-qm", "change"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	q.requireOne(t, "ex-lane1")
	for _, path := range []string{hookModeWebSettings, "alpha/new.go"} {
		if out, err := f.try(nil, "git", "cat-file", "-p", f.git(t, "hash-object", path)); err == nil {
			t.Errorf("the repository has the content of %s: %q", path, out)
		}
	}
}

// The tool has more to say first when the ticket has another run in the queue.
func TestHeavySlotInstructionComesFirst(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	q.fill(t)
	for place := 1; place <= 2; place++ {
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", askedContent)
		f.git(t, "add", "-A")
		run := startSlotRun(t, f.repo, append(slices.Clone(f.env), q.env(t)...), "git", "commit", "-qm", "change")
		run.waits(t)
		said := run.said(t)
		if !strings.HasPrefix(said, "pre-commit: this commit has to wait for a heavy slot: it is number "+strconv.Itoa(place)+" in the queue") {
			t.Errorf("number %d: the instruction is not the first line:\n%s", place, said)
		}
		if notice := strings.Contains(said, "waits already"); notice != (place == 2) {
			t.Errorf("number %d: the tool's own notice: %v\n%s", place, notice, said)
		}
	}
}

// The place in the queue comes from the tool's own line about it. Its other
// lines quote what a lane wrote, which can read the same.
func TestHeavySlotPlace(t *testing.T) {
	t.Parallel()
	const at = "heavy-slot: 15:09:30Z 12/27 "
	const kept = at + "the place of 15:00:00Z 12/27 is kept for another job of this ticket: "
	for line, want := range map[string]string{
		"heavy-slot: 3 ahead of you":                             "4",
		at + "12 ahead of you":                                   "13",
		at + "you are the first in line":                         "1",
		at + "slot 2 is yours after 4 min":                       "0",
		at + "asked for a slot; the whole line: /opt/tool queue": "",
		kept + "echo 3 ahead of you. If this is that job, stop this and ask with --same": "",
		kept + "echo you are the first in line":                                          "",
		at + "this ticket waits already: process 7 of a lane that is 2 ahead of you":     "",
		at + "2 ahead of you had no turn":                                                "",
		"make: 3 ahead of you":                                                           "",
	} {
		_, out := runBounded(t, repoRoot(t), os.Environ(), "", "bash", "-c", `source scripts/lib/heavy-slot.sh; gc_heavy_slot_place "$1"`, "place", line)
		if got := strings.TrimSpace(out); got != want {
			t.Errorf("%q gives place %q, want %q", line, got, want)
		}
	}
}

// A lane names its ticket for its own work and later runs these tests from the
// same shell. The push fixture keeps the caller's environment.
func TestHeavySlotIgnoresTheCallersTicket(t *testing.T) {
	t.Setenv("GC_HEAVY_SLOT_TICKET", "ex-caller9")
	q := newHeavyQueue(t)
	f := newPrePushFixture(t)
	standInMac(t, f.binDir)
	f.env = append(f.env, q.env(t)...)
	if code, out := f.run(t, "HEAD "+f.commitNew+" refs/heads/main "+f.commitOld+"\n"); code != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
	q.requireOne(t, "ex-lane1")
}
