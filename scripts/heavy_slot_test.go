package scripts_test

import (
	"context"
	"errors"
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

// heavySlotStandIn answers the call that scripts/lib/heavy-slot.sh makes. It
// has two slots (or HEAVY_SLOTS) below HEAVY_SLOTS_BASE, gives them in the order
// of asking and notes who had one. A stopped waiter's place, with its time of
// asking, is kept for its ticket and command, and --same takes the ticket's
// oldest one. GC_TEST_HEAVY_SLOT_TOOL puts a real tool in its place.
const heavySlotStandIn = `#!/usr/bin/env bash
set -u
[ "${1-}" = run ] || exit 64
shift
ticket= minutes= same= lane=${GC_TEMPLATE-}${GC_AGENT-}
while [ "$1" != -- ]; do
  case "$1" in
    --same) same=1; shift; continue ;;
    --ticket) ticket=$2 ;;
    --minutes) minutes=$2 ;;
    --lane) lane=$2 ;;
    *) exit 64 ;;
  esac
  shift 2
done
shift
[ -n "$ticket" ] && [ "$minutes" -gt 10 ] && [ -n "$lane" ] || exit 64
[ -z "${STAND_IN_RESULT-}" ] || exit "$STAND_IN_RESULT"

# A command is all of its words, each with its end: "a b" is not "a" and "b".
end=$(printf '\037') queue=$HEAVY_SLOTS_BASE-queue
job=$(printf "%s$end" "$@")
mkdir -p "$queue"
printf '%s\n' "$job" >> "$queue/commands.txt"

# A place is a file that has the time of asking in its name: waits.N, and kept.N
# when its waiter was stopped. The oldest comes first.
asked= notices=
for place in "$queue"/kept.*; do
  { read -r _; read -r of; read -r was; } 2>/dev/null < "$place" || continue
  if [ "$of" != "$ticket" ]; then continue; fi
  if [ -n "$same" ] || [ "$was" = "$job" ]; then asked=${place##*.}; break; fi
  notices="$notices"$(printf '\nheavy-slot: the place of %s is kept for another job of this ticket: %s. If this is that job, stop this and ask with --same' "${place##*.}" "${was//$end/ }")
done
if [ -z "$asked" ]; then
  echo $$ >> "$queue/asked.txt"
  asked=$(printf '%06d' "$(grep -nx $$ "$queue/asked.txt" | tail -n 1 | cut -d : -f 1)")
  if [ -n "$notices" ]; then echo "${notices#?}" >&2; fi
fi
printf '%s\n' $$ "$ticket" "$job" > "$queue/part.$$"
mv -f "$queue/part.$$" "$queue/waits.$asked"
rm -f "$queue/kept.$asked"
leave() { mv -f "$queue/waits.$asked" "$queue/kept.$asked"; exit "$1"; }
trap 'leave 143' TERM INT HUP

# Who else waits now: how many asked before, and whether one has this ticket.
look() {
  local place pid of
  ahead=0 twin=
  for place in "$queue"/waits.*; do
    { read -r pid; read -r of; } 2>/dev/null < "$place" || continue
    if [ "$pid" = $$ ] || ! kill -0 "$pid" 2>/dev/null; then continue; fi
    if [ "$of" = "$ticket" ]; then twin=$pid; fi
    if [[ ${place##*.} < $asked ]]; then ahead=$((ahead + 1)); fi
  done
}
look
if [ -n "$twin" ]; then echo "heavy-slot: this ticket waits already: process $twin of $lane" >&2; fi
echo "heavy-slot: asked for a slot" >&2
told= slot=
while :; do
  kill -0 $PPID 2>/dev/null || leave 129
  if [ "$ahead" -eq 0 ]; then
    for n in ${HEAVY_SLOTS:-1 2}; do
      if mkdir "$HEAVY_SLOTS_BASE-$n.lock" 2>/dev/null; then slot=$n; break 2; fi
    done
  fi
  if [ -z "$told" ]; then
    told=1
    if [ "$ahead" -eq 0 ]; then echo "heavy-slot: you are the first in line"; else echo "heavy-slot: $ahead ahead of you"; fi >&2
  fi
  sleep 0.05
  look
done
rm -f "$queue/waits.$asked"
echo "TAKEN slot $slot: $ticket, $lane" >> "$queue/log.txt"
echo "heavy-slot: slot $slot is yours after 0 min" >&2
exec 3<&0
set -m
"$@" <&3 &
child=$!
set +m
trap 'kill -TERM -- -$child' TERM INT HUP
result=0
wait $child || result=$?
if kill -0 $child 2>/dev/null; then wait $child || result=$?; fi
while kill -0 -- -$child 2>/dev/null; do sleep 0.05; done
rmdir "$HEAVY_SLOTS_BASE-$slot.lock"
echo "heavy-slot: slot $slot is given back, the run's result is $result" >&2
exit $result
`

// heavyQueue is a queue of its own for one test, never the machine's.
type heavyQueue struct {
	tool, base string
}

func newHeavyQueue(t *testing.T) heavyQueue {
	t.Helper()
	dir := t.TempDir()
	// A name of its own: these tests themselves run below the machine's tool
	// when a hook or a suite runs them.
	q := heavyQueue{tool: filepath.Join(dir, "test-queue-tool"), base: filepath.Join(dir, "queue")}
	body := heavySlotStandIn
	if tool := os.Getenv("GC_TEST_HEAVY_SLOT_TOOL"); tool != "" {
		content, err := os.ReadFile(tool)
		if err != nil {
			t.Fatal(err)
		}
		body = string(content)
	}
	writeExecutable(t, q.tool, body)
	return q
}

// env is what a lane on a Mac with this queue has. The setting comes by the
// caller's Git configuration, as `git config --global` would give it.
func (q heavyQueue) env(t *testing.T) []string {
	t.Helper()
	return append(heavySlotSetting(t, q.tool), "HEAVY_SLOTS_BASE="+q.base, "GC_TEMPLATE=example/worker", "GC_WORKTREE_BEAD_ID=ex-lane1")
}

// oneSlot leaves the queue one slot, so a second ask from below would wait for
// ever.
func (q heavyQueue) oneSlot(t *testing.T) string {
	t.Helper()
	writeTestFile(t, q.base+"-slots.txt", "1\n")
	return "HEAVY_SLOTS=1"
}

// taken lists the tickets that had a slot, in order.
func (q heavyQueue) taken(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(q.base + "-queue/log.txt")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var tickets []string
	for _, match := range regexp.MustCompile(`TAKEN slot \d: ([^,]+),`).FindAllStringSubmatch(string(body), -1) {
		tickets = append(tickets, match[1])
	}
	return tickets
}

// held lists the slots that somebody has now.
func (q heavyQueue) held(t *testing.T) []string {
	t.Helper()
	slots, err := filepath.Glob(q.base + "-[0-9].lock")
	if err != nil {
		t.Fatal(err)
	}
	return slots
}

// requireOne fails unless one run took one slot, and gave it back.
func (q heavyQueue) requireOne(t *testing.T, ticket string) {
	t.Helper()
	if got := q.taken(t); !slices.Equal(got, []string{ticket}) {
		t.Errorf("slots taken by %v, want one by %s", got, ticket)
	}
	if held := q.held(t); len(held) != 0 {
		t.Errorf("not given back: %v", held)
	}
}

// heavySlotSetting writes a Git configuration that names the tool. Some tests
// start the runners of this checkout, whose clone can have the setting too and
// would come before a global one. What the environment gives comes last.
func heavySlotSetting(t *testing.T, tool string) []string {
	t.Helper()
	config := filepath.Join(t.TempDir(), "gitconfig")
	content := "[user]\n\tname = test\n\temail = test@example.invalid\n"
	env := []string{"GC_HEAVY_SLOT=", "GITHUB_ACTIONS=", "GIT_CONFIG_GLOBAL=" + config}
	if tool != "" {
		content += "[gascity]\n\theavySlotTool = " + tool + "\n"
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=gascity.heavySlotTool", "GIT_CONFIG_VALUE_0="+tool)
	}
	writeTestFile(t, config, content)
	return env
}

// heavyMakeFixture has the repository's GNUmakefile before a Makefile whose
// targets only record that they ran.
type heavyMakeFixture struct {
	repo, record string
	env          []string
}

func newHeavyMakeFixture(t *testing.T, makefile string) *heavyMakeFixture {
	t.Helper()
	dir := t.TempDir()
	f := &heavyMakeFixture{repo: filepath.Join(dir, "repo"), record: filepath.Join(dir, "ran")}
	bin := filepath.Join(dir, "bin")
	copyHeavySlotFiles(t, f.repo, "GNUmakefile", "scripts/test-path", "scripts/test-gitconfig-path")
	writeTestFile(t, filepath.Join(f.repo, "Makefile"), makefile)
	// The fixture's go.mod names a language version, not a toolchain.
	writeTestFile(t, filepath.Join(f.repo, "go.mod"), "module example.com/fixture\n\ngo 1.23\n")
	standInMac(t, bin)
	f.env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "GC_") || strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "MAKE") ||
			strings.HasPrefix(entry, "HEAVY_SLOT") || strings.HasPrefix(entry, "BEADS_") || strings.HasPrefix(entry, "PATH=")
	})
	f.env = append(f.env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GOTOOLCHAIN=local", "RECORD="+f.record)
	init := testCommand("git", "init", "-q", "-b", "main", f.repo)
	init.Env = f.env
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return f
}

func (f *heavyMakeFixture) make(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	return runBounded(t, f.repo, append(slices.Clone(f.env), env...), "", "make", args...)
}

func (f *heavyMakeFixture) ran(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(f.record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(body)
}

// standInMac makes every host a Mac for the fixture.
func standInMac(t *testing.T, bin string) {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(bin, "uname"), "#!/bin/sh\necho Darwin\n")
}

// copyHeavySlotFiles copies the parts under test, and more, into a fixture. A
// part that is gone is left out: the run then shows what is lost with it.
func copyHeavySlotFiles(t *testing.T, repo string, more ...string) {
	t.Helper()
	for _, path := range append([]string{"scripts/with-heavy-slot", "scripts/lib/heavy-slot.sh"}, more...) {
		body, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeExecutable(t, filepath.Join(repo, path), string(body))
	}
}

// runBounded ends a run that waits for ever, with all that it started.
func runBounded(t *testing.T, dir string, env []string, stdin, name string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := testCommand(name, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) })
	err := cmd.Wait()
	if !stop() {
		t.Errorf("%s %v waited for ever\n%s", name, args, out.String())
	}
	var exit *exec.ExitError
	if err != nil && !asExitError(err, &exit) && !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out.String())
	}
	return cmd.ProcessState.ExitCode(), out.String()
}

// requireRefusal wants a red end, one line that says why, and no work done.
func requireRefusal(t *testing.T, code int, out, want, ran string) {
	t.Helper()
	var said []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "heavy-slot:") {
			said = append(said, line)
		}
	}
	if code == 0 || len(said) != 1 || !strings.Contains(said[0], want) {
		t.Errorf("exit %d, lines %q, want a red end and one line with %q\n%s", code, said, want, out)
	}
	if ran != "" {
		t.Errorf("ran without a slot: %s", ran)
	}
}

// Two hooked commits at once, the third waits for its turn and then runs too.
func TestHeavySlotThirdCommitWaits(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	dir := t.TempDir()
	open := filepath.Join(dir, "open")
	type run struct {
		f    *hookModeFixture
		log  string
		done chan error
	}
	said := func(r run) string {
		body, err := os.ReadFile(r.log)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	var runs []run
	for i := range 3 {
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
		f.git(t, "add", "-A")
		f.reset(t)
		cmd := testCommand("git", "commit", "-qm", "change")
		cmd.Dir = f.repo
		cmd.Env = append(slices.Clone(f.env), q.env(t)...)
		cmd.Env = append(cmd.Env, "OPEN="+open, "INSIDE="+dir, "PLANT_AT="+callVet,
			`PLANT_DO=: > "$INSIDE/inside.$$"; while [ ! -e "$OPEN" ]; do sleep 0.05; done; rm -f "$INSIDE/inside.$$"`)
		r := run{f: f, log: filepath.Join(dir, "commit."+strconv.Itoa(i)), done: make(chan error, 1)}
		log, err := os.Create(r.log)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
		go func() { r.done <- cmd.Wait() }()
		runs = append(runs, r)
	}
	t.Cleanup(func() { writeTestFile(t, open, "") })

	inside := func() int {
		found, err := filepath.Glob(filepath.Join(dir, "inside.*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(found)
	}
	waiting := func() int {
		n := 0
		for _, r := range runs {
			if heavySlotWaits(said(r)) && !slices.Contains(r.f.calls(t), callVet) {
				n++
			}
		}
		return n
	}
	look := time.NewTicker(20 * time.Millisecond)
	defer look.Stop()
	deadline := time.Now().Add(time.Minute)
	for (inside() != 2 || waiting() != 1) && inside() != 3 && time.Now().Before(deadline) {
		<-look.C
	}
	if in, wait := inside(), waiting(); in != 2 || wait != 1 {
		t.Errorf("%d commits vet at once and %d say that they wait, want 2 and 1", in, wait)
	}
	writeTestFile(t, open, "")
	for _, r := range runs {
		if err := <-r.done; err != nil {
			t.Errorf("commit: %v\n%s", err, said(r))
		}
		if !slices.Contains(r.f.calls(t), callVet) {
			t.Errorf("a commit ended green without vet:\n%s", said(r))
		}
	}
	if got := q.taken(t); len(got) != 3 {
		t.Errorf("slots taken by %v, want one for each commit", got)
	}
	if held := q.held(t); len(held) != 0 {
		t.Errorf("not given back: %v", held)
	}
}

// heavySlotWaits reads the tool's own line about the place in the queue.
func heavySlotWaits(out string) bool {
	return regexp.MustCompile(`(?m)^heavy-slot: .*(ahead of you|you are the first in line)`).MatchString(out) &&
		!strings.Contains(out, "is yours after")
}

// A Mac that does not say where its tool is must not run unslotted, and a
// result of the tool's own is never a green run.
func TestHeavySlotRefusesWithoutTheTool(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "gone.py")
	plain := filepath.Join(t.TempDir(), "plain.py")
	writeTestFile(t, plain, "#!/bin/sh\n")
	settings := map[string]struct{ tool, want string }{
		"setting missing":     {"", "git config --global gascity.heavySlotTool"},
		"tool missing":        {missing, missing},
		"tool not executable": {plain, plain},
		"tool is a folder":    {t.TempDir(), "cannot run"},
		"tool path relative":  {"heavy-slot.py", "heavy-slot.py"},
	}
	for name, tc := range settings {
		lane := func(t *testing.T) []string {
			return append(heavySlotSetting(t, tc.tool), "GC_TEMPLATE=example/worker", "GC_WORKTREE_BEAD_ID=ex-lane1")
		}
		t.Run(name+"/commit", func(t *testing.T) {
			t.Parallel()
			f := newHookModeFixture(t)
			f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
			out, err := f.commit(t, lane(t)...)
			requireRefusal(t, exitCodeOf(err), out, tc.want, strings.Replace(strings.Join(f.calls(t), "\n"), callBeads, "", 1))
			if head := f.git(t, "rev-parse", "HEAD"); head != f.base {
				t.Error("the commit was made")
			}
		})
		t.Run(name+"/push", func(t *testing.T) {
			t.Parallel()
			f := newPrePushFixture(t)
			standInMac(t, f.binDir)
			f.env = append(f.env, lane(t)...)
			code, out := f.run(t, "HEAD "+f.commitNew+" refs/heads/main "+f.commitOld+"\n")
			requireRefusal(t, code, out, tc.want, f.read(t, f.makeRuns))
		})
		t.Run(name+"/make", func(t *testing.T) {
			t.Parallel()
			f := newHeavyMakeFixture(t, "vet:\n\t@echo vet >> \"$$RECORD\"\n")
			code, out := f.make(t, lane(t), "vet")
			requireRefusal(t, code, out, tc.want, f.ran(t))
		})
		t.Run(name+"/parallel runner", func(t *testing.T) {
			t.Parallel()
			f := newHeavyMakeFixture(t, "")
			copyHeavySlotFiles(t, f.repo, "scripts/test-local-parallel")
			writeTestFile(t, filepath.Join(f.repo, "scripts/lib/go-toolchain.sh"), "echo toolchain >> \"$RECORD\"; exit 9\n")
			// Bash reads the script. Linux refuses to start a file that another
			// test's fork still has open from writing it.
			code, out := runBounded(t, f.repo, append(slices.Clone(f.env), lane(t)...), "", "bash", "scripts/test-local-parallel", "fast")
			requireRefusal(t, code, out, tc.want, f.ran(t))
		})
	}
	if os.Getenv("GC_TEST_HEAVY_SLOT_TOOL") != "" {
		return // Only the stand-in can be told how to end.
	}
	for _, result := range []string{"64", "70", "75"} {
		t.Run("result "+result, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHeavyMakeFixture(t, "vet:\n\t@echo vet >> \"$$RECORD\"\n")
			if code, out := f.make(t, append(q.env(t), "STAND_IN_RESULT="+result), "vet"); code == 0 || f.ran(t) != "" {
				t.Errorf("exit %d, ran %q\n%s", code, f.ran(t), out)
			}
		})
	}
}

func exitCodeOf(err error) int {
	var exit *exec.ExitError
	if asExitError(err, &exit) {
		return exit.ExitCode()
	}
	return 0
}

// The queue here has one slot. Whoever asks again below a run that holds it
// waits for ever, also behind an environment that was cleared.
func TestHeavySlotIsTakenOnce(t *testing.T) {
	t.Parallel()
	t.Run("target below TEST_ENV", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHeavyMakeFixture(t, "include "+filepath.Join(repoRoot(t), "Makefile")+`
test-integration-probe:
	@$(TEST_ENV) RECORD="$$RECORD" $(MAKE) -s test-cover-probe
test-cover-probe:
	@echo "probe $$GC_HEAVY_SLOT" >> "$$RECORD"
`)
		code, out := f.make(t, append(q.env(t), q.oneSlot(t), "SYS_USR_CGO_FALLBACK=0"), "test-integration-probe")
		if code != 0 || f.ran(t) != "probe held\n" {
			t.Errorf("exit %d, ran %q\n%s", code, f.ran(t), out)
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("prerequisites and several goals", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHeavyMakeFixture(t, "check: lint vet\nlint vet test:\n\t@echo $@ $(X) >> \"$$RECORD\"\n")
		code, out := f.make(t, append(q.env(t), q.oneSlot(t)), "check", "test", "X=a b")
		if code != 0 || f.ran(t) != "lint a b\nvet a b\ntest a b\n" {
			t.Errorf("exit %d, ran %q\n%s", code, f.ran(t), out)
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("commit in a slot taken by hand", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
		f.git(t, "add", "-A")
		f.reset(t)
		env := append(slices.Clone(f.env), q.env(t)...)
		// The lane's script starts the commit in an environment of its own.
		command := []string{"run", "--ticket", "ex-hand2", "--minutes", "20", "--", "env", "-u", "HEAVY_SLOT", "-u", "HEAVY_SLOT_ID", "git", "commit", "-qm", "change"}
		code, out := runBounded(t, f.repo, append(env, q.oneSlot(t)), "", q.tool, command...)
		if code != 0 || !slices.Contains(f.calls(t), callVet) {
			t.Errorf("exit %d, steps %v\n%s", code, f.calls(t), out)
		}
		q.requireOne(t, "ex-hand2")
	})
	t.Run("commit runs the beads chain once", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHookModeFixture(t)
		f.changeEverything(t)
		out, err := f.commit(t, append(q.env(t), q.oneSlot(t))...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		f.requireCalls(t,
			callBeads, callInventories, callFormat,
			"make lint-changed LINT_CHANGED_SCOPE=staged LINT_FLAGS=--new-from-rev=HEAD --whole-files",
			callCGO, callSpec, callClient, callSchema, callVet, callDocs,
			"npm ci --silent", "npm run generate:client", callDashboard)
		q.requireOne(t, "ex-lane1")
	})
	t.Run("whole run over a range", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
		f.lightCommit(t)
		out, err := f.checkRange(t, f.base, append(q.env(t), q.oneSlot(t))...)
		if err != nil || !strings.Contains(out, "result=passed") {
			t.Fatalf("%v\n%s", err, out)
		}
		if calls := f.calls(t); len(calls) == 0 || calls[0] != callBeads || slices.Contains(calls[1:], callBeads) || !slices.Contains(calls, callVet) {
			t.Errorf("steps: %v", calls)
		}
		q.requireOne(t, "ex-lane1")
	})
}

// The fork's own two slots are for machines without the tool. On this one a
// run must not hold one queue and wait for the other.
func TestHeavySlotTakesThePlaceOfThePushGate(t *testing.T) {
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("slot contention requires flock")
	}
	for _, tool := range []bool{true, false} {
		f := newPrePushFixture(t)
		if err := os.Symlink(flock, filepath.Join(f.binDir, "flock")); err != nil {
			t.Fatal(err)
		}
		standInMac(t, f.binDir)
		q := newHeavyQueue(t)
		setting := q.env(t)
		if !tool {
			setting = heavySlotSetting(t, "none")
		}
		f.env = append(append(f.env, setting...), "PUSH_GATE_MAX_CONCURRENT=1", "PUSH_GATE_MAX_WAIT_SECONDS=0", "GC_PUSH_GATE_NO_CAP=")
		// The only slot of the push gate is taken for as long as the hook runs.
		code, out := runBounded(t, f.repo, f.env, "HEAD "+f.commitNew+" refs/heads/main "+f.commitOld+"\n",
			"scripts/with-push-gate-slot", "--", ".githooks/pre-push", "origin", "fixture")
		calls := f.read(t, f.makeRuns)
		if tool {
			if code != 0 || !strings.Contains(calls, "vet\n") {
				t.Errorf("with the tool: exit %d, make %q\n%s", code, calls, out)
			}
			q.requireOne(t, "ex-lane1")
		} else if code != 75 || calls != "" {
			t.Errorf("without a tool the push gate counts: exit %d, make %q\n%s", code, calls, out)
		}
	}
}

func TestHeavySlotKeepsARedResult(t *testing.T) {
	t.Parallel()
	const faulty = "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$MAKE_RECORD\"\nif [ \"$2\" = vet ]; then echo planted fault; exit 7; fi\n"
	t.Run("push", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newPrePushFixture(t)
		standInMac(t, f.binDir)
		writeExecutable(t, filepath.Join(f.binDir, "make"), faulty)
		f.env = append(f.env, q.env(t)...)
		if code, out := f.run(t, "HEAD "+f.commitNew+" refs/heads/main "+f.commitOld+"\n"); code != 7 || !strings.Contains(out, "planted fault") {
			t.Errorf("exit %d, want 7\n%s", code, out)
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("commit", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHookModeFixture(t)
		f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
		out, err := f.commit(t, append(q.env(t), "PLANT_AT=lint-changed", "PLANT_DO=echo planted fault; exit 7")...)
		if err == nil || !strings.Contains(out, "planted fault") || !strings.Contains(out, "Lint failed") || slices.Contains(f.calls(t), callVet) {
			t.Errorf("err %v, steps %v\n%s", err, f.calls(t), out)
		}
		if head := f.git(t, "rev-parse", "HEAD"); head != f.base {
			t.Error("the commit was made")
		}
		q.requireOne(t, "ex-lane1")
	})
	t.Run("make", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHeavyMakeFixture(t, "lint:\n\t@echo planted fault; exit 7\n")
		if code, out := f.make(t, q.env(t), "lint"); code != 2 || !strings.Contains(out, "planted fault") || !strings.Contains(out, "Error 7") {
			t.Errorf("exit %d, want make's own 2 for a failed recipe\n%s", code, out)
		}
		q.requireOne(t, "ex-lane1")
	})
}

// A signal to the hook must end the checks below the tool, and their files.
func TestHeavySlotPassesOnTheEnd(t *testing.T) {
	t.Parallel()
	q := newHeavyQueue(t)
	f := newPrePushFixture(t)
	standInMac(t, f.binDir)
	record := t.TempDir()
	f.env = append(append(f.env, q.env(t)...), "RECORD="+record, "TMPDIR="+t.TempDir())
	writeExecutable(t, filepath.Join(f.binDir, "make"), `#!/bin/sh
if [ "$2" = test-pkg ]; then
    echo "$GC_PREPUSH_TEST_HOME" > "$RECORD/home"
    echo $$ > "$RECORD/pid"
    exec sleep 60
fi
`)
	cmd := testCommand(".githooks/pre-push", "origin", "fixture")
	cmd.Dir, cmd.Env = f.repo, f.env
	cmd.Stdin = strings.NewReader("HEAD " + f.commitNew + " refs/heads/main " + f.commitOld + "\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	pid := waitForPIDFile(t, filepath.Join(record, "pid"), 30*time.Second)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("a stopped hook returned success")
		}
	case <-time.After(45 * time.Second):
		t.Fatal("the hook did not end")
	}
	if !processGone(pid, time.Second) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Error("the package test went on")
	}
	if home := strings.TrimSpace(f.read(t, filepath.Join(record, "home"))); home == "" {
		t.Error("the hook's checks did not get their program")
	} else if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the private HOME was left behind: %v", err)
	}
	q.requireOne(t, "ex-lane1")
}

// Short work goes on without a slot, and so does every machine that has none.
func TestHeavySlotIsNotAskedFor(t *testing.T) {
	t.Parallel()
	goChange := func(t *testing.T, f *hookModeFixture) {
		f.write(t, "alpha/alpha.go", "package alpha\n\nfunc Value() int { return 1 }\n")
	}
	for name, tc := range map[string]struct {
		change func(*testing.T, *hookModeFixture)
		env    []string
		slots  int
	}{
		"documents only":           {change: func(t *testing.T, f *hookModeFixture) { f.write(t, "README.md", "changed\n") }},
		"light, only formatting":   {change: goChange, env: []string{"GC_PRECOMMIT=light"}},
		"light, a file for a Mac":  {change: func(t *testing.T, f *hookModeFixture) { f.write(t, "alpha/spawn_darwin.go", "package alpha\n") }, env: []string{"GC_PRECOMMIT=light"}, slots: 1},
		"light, a schema's source": {change: func(t *testing.T, f *hookModeFixture) { f.write(t, "internal/docgen/schema.go", "package docgen\n") }, env: []string{"GC_PRECOMMIT=light"}, slots: 1},
		"every check":              {change: goChange, slots: 1},
		"hosted CI":                {change: goChange, env: []string{"GITHUB_ACTIONS=true"}},
		"another system":           {change: goChange, env: []string{"UNAME=Linux"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHookModeFixture(t)
			tc.change(t, f)
			out, err := f.commit(t, append(q.env(t), tc.env...)...)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := q.taken(t); len(got) != tc.slots {
				t.Errorf("slots taken by %v, want %d\n%s", got, tc.slots, out)
			}
		})
	}
	t.Run("hosted CI without the setting, make", func(t *testing.T) {
		t.Parallel()
		f := newHeavyMakeFixture(t, "test:\n\t@echo \"level $$MAKELEVEL\" >> \"$$RECORD\"\n\t@env -i PATH=\"$$PATH\" RECORD=\"$$RECORD\" GC_HEAVY_SLOT=\"$$GC_HEAVY_SLOT\" $(MAKE) vet\nvet:\n\t@echo vet >> \"$$RECORD\"\n")
		code, out := f.make(t, append(heavySlotSetting(t, ""), "GITHUB_ACTIONS=true"), "test")
		if code != 0 || f.ran(t) != "level 1\nvet\n" {
			t.Errorf("exit %d, ran %q\n%s", code, f.ran(t), out)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		t.Parallel()
		q := newHeavyQueue(t)
		f := newHeavyMakeFixture(t, "vet:\n\techo vet >> \"$$RECORD\"\n")
		code, out := f.make(t, q.env(t), "-n", "vet")
		if code != 0 || f.ran(t) != "" || !strings.Contains(out, "echo vet") || len(q.taken(t)) != 0 {
			t.Errorf("exit %d, ran %q, taken %v\n%s", code, f.ran(t), q.taken(t), out)
		}
	})
}

// The queue shows whose run it is. A wrong name is worse than none.
func TestHeavySlotTicket(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		branch string
		env    []string
		want   string
	}{
		"branch is the ticket":                 {branch: "ex-ab12", want: "ex-ab12"},
		"branch names the ticket":              {branch: "builder/ex-ab12.3-slug", want: "ex-ab12.3"},
		"branch before the lane's bead":        {branch: "ex-ab12", env: []string{"GC_WORKTREE_BEAD_ID=ex-lane1"}, want: "ex-ab12"},
		"named by hand":                        {branch: "ex-ab12", env: []string{"GC_HEAVY_SLOT_TICKET=ex-hand2"}, want: "ex-hand2"},
		"lane's bead":                          {branch: "fix-queue", env: []string{"GC_WORKTREE_BEAD_ID=ex-lane1"}, want: "ex-lane1"},
		"branch that only looks like a ticket": {branch: "fix-queue"},
		"prefix inside a word":                 {branch: "complex-queue"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHeavyMakeFixture(t, "vet:\n\t@echo vet >> \"$$RECORD\"\n")
			writeTestFile(t, filepath.Join(f.repo, ".beads/config.yaml"), "issue_prefix: ex\nissue-prefix: ex\n")
			writeTestFile(t, filepath.Join(f.repo, ".git/HEAD"), "ref: refs/heads/"+tc.branch+"\n")
			code, out := f.make(t, append(append(q.env(t), "GC_WORKTREE_BEAD_ID="), tc.env...), "vet")
			if tc.want == "" {
				requireRefusal(t, code, out, "GC_HEAVY_SLOT_TICKET", f.ran(t))
				return
			}
			if code != 0 {
				t.Errorf("exit %d\n%s", code, out)
			}
			q.requireOne(t, tc.want)
		})
	}
}

// The list in GNUmakefile is by name, so a new target with a whole run in it
// has to be added there.
func TestHeavySlotMakeTargets(t *testing.T) {
	t.Parallel()
	heavy := []string{
		"", "build", "install", "check-self-contained", "check-native-dependency-surface", "check", "check-all", "vet",
		"lint", "lint-full", "lint-new", "lint-changed", "lint-affected", "lint-fix",
		"test", "test-mac", "test-fast-parallel", "test-local-full-parallel",
		"test-cmd-gc-process", "test-cmd-gc-process-shard", "test-cmd-gc-process-parallel",
		"test-integration", "test-integration-shards", "test-integration-shards-parallel", "test-integration-rest-full",
		"test-acceptance", "test-acceptance-b", "test-acceptance-all", "test-beads-topology-matrix", "test-tutorial-goldens", "test-tutorial",
		"test-worker-core", "test-worker-core-phase2-all", "test-worker-inference",
		"test-cover", "test-cover-mac", "test-cover-cmdgc-shard", "cover",
	}
	light := []string{"test-pkg", "fmt", "fmt-check", "fmt-check-changed", "fmt-staged-go", "test-fsys-darwin-compile", "check-docs", "check-inventories", "check-range", "print-cgo-env", "install-tools", "help", "clean"}

	list := heavyMakeGoals(t)
	matches := func(target string) bool {
		return slices.ContainsFunc(list, func(pattern string) bool {
			prefix, suffix, wild := strings.Cut(pattern, "%")
			return pattern == target || wild && len(target) >= len(prefix)+len(suffix) && strings.HasPrefix(target, prefix) && strings.HasSuffix(target, suffix)
		})
	}
	for _, target := range heavy[1:] {
		if !matches(target) {
			t.Errorf("make %s takes no slot", target)
		}
	}
	for _, target := range light {
		if matches(target) {
			t.Errorf("make %s takes a slot", target)
		}
	}

	// Every target whose recipe, or a prerequisite's, holds a whole run.
	body, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	whole := regexp.MustCompile(`\bgo build -[^\n]*\./cmd/gc|\bgo vet |\$\(GOLANGCI_LINT\) run|lint-affected "|scripts/test-(integration-shard|go-test-shard|local-parallel) [^-]|\bgo test [^\n]*(\$\$pkgs|\$\$\{?pkgs|/\.\.\.)|go-test-observable [^\n]*\$\$pkgs`)
	recipes, needs := map[string]string{}, map[string][]string{}
	var current []string
	for line := range strings.Lines(strings.ReplaceAll(string(body), "\\\n", " ")) {
		if strings.HasPrefix(line, "\t") {
			for _, target := range current {
				recipes[target] += line
			}
			continue
		}
		rule := regexp.MustCompile(`^([a-z][\w -]*):([^=]*)$`).FindStringSubmatch(strings.TrimRight(line, "\n"))
		if rule == nil {
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
				current = nil
			}
			continue
		}
		current = strings.Fields(rule[1])
		for _, target := range current {
			needs[target] = append(needs[target], strings.Fields(rule[2])...)
		}
	}
	var isWhole func(string) bool
	isWhole = func(target string) bool {
		return whole.MatchString(recipes[target]) || slices.ContainsFunc(needs[target], isWhole)
	}
	found := 0
	// Tests of the dashboard's two packages, run with its own build.
	small := []string{"dashboard-check", "dashboard-ci", "dashboard-e2e-go", "dashboard-e2e", "test-ci-policy"}
	for target := range needs {
		if !isWhole(target) || slices.Contains(small, target) {
			continue
		}
		found++
		if !matches(target) {
			t.Errorf("make %s holds a whole run and is not in GNUmakefile's list", target)
		}
	}
	if found < 40 {
		t.Errorf("only %d targets with a whole run read from the Makefile", found)
	}

	// One target of each kind through make itself, and make without a target.
	for goal, slots := range map[string]int{"": 1, "lint-affected": 1, "test-pkg": 0} {
		t.Run("make "+goal, func(t *testing.T) {
			t.Parallel()
			q := newHeavyQueue(t)
			f := newHeavyMakeFixture(t, "build lint-affected test-pkg:\n\t@echo $@ >> \"$$RECORD\"\n")
			var args []string
			if goal != "" {
				args = []string{goal}
			}
			if code, out := f.make(t, q.env(t), args...); code != 0 || f.ran(t) == "" || len(q.taken(t)) != slots {
				t.Errorf("exit %d, ran %q, slots %v, want %d\n%s", code, f.ran(t), q.taken(t), slots, out)
			}
		})
	}
}

func heavyMakeGoals(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRoot(t), "GNUmakefile"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.ReplaceAll(string(body), "\\\n", " ")
	var goals []string
	for _, match := range regexp.MustCompile(`(?m)^HEAVY_\w+ :=(.*)$`).FindAllStringSubmatch(joined, -1) {
		goals = append(goals, strings.Fields(match[1])...)
	}
	return goals
}
