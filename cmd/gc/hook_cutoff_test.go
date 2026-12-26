package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// These tests stop a prompt hook the way a slow store does: gc hook run starts
// the real command in a process of its own (the test binary again,
// maybeRunHookChild), one call to the store does not return, and gc hook run
// sends its real signals.

const (
	hookChildEnv      = "HOOK_CHILD"       // set in the process that plays the hook
	hookChildStallEnv = "HOOK_CHILD_STALL" // the store call that does not return
	hookChildMarkEnv  = "HOOK_CHILD_MARK"  // the file the child writes when it gets there
	hookChildUntilEnv = "HOOK_CHILD_UNTIL" // when a read that is only slow returns, Unix ms
)

// The store calls a hookStallStore can stall.
const (
	stallSessionRead = "session read"
	stallMailRead    = "mail read"
	stallWrite       = "write"
	stallSecondWrite = "second write"
	slowSessionRead  = "slow session read"
)

// maybeRunHookChild runs a prompt hook instead of the tests when a cut-off test
// started this process.
func maybeRunHookChild() {
	if os.Getenv(hookChildEnv) == "" {
		return
	}
	mailCheckAPIClient = func(string) (*api.Client, string) { return nil, "test" }
	startNudgePoller = func(string, string, string) error { return nil }
	openScopeStore = func(_ context.Context, opts beads.StoreOpenOptions) (beads.StoreOpenResult, error) {
		store, err := opts.OpenFileStore()
		if err != nil {
			return beads.StoreOpenResult{}, err
		}
		return beads.StoreOpenResult{Store: &hookStallStore{Store: store, stall: os.Getenv(hookChildStallEnv)}}, nil
	}
	switch os.Getenv(hookChildEnv) {
	case "nudge drain":
		os.Exit(cmdNudgeDrainWithFormat(nil, true, "", os.Stdout, os.Stderr))
	case "mail check":
		os.Exit(cmdMailCheckWithFormat(nil, true, "", os.Stdout, os.Stderr))
	}
	os.Exit(3)
}

// hookStallStore is a store one of whose calls does not return. Like a write of
// the native store, which has a context of its own, the call cannot be canceled
// by the hook.
type hookStallStore struct {
	beads.Store
	stall  string
	writes int
}

func (s *hookStallStore) reached(call string) {
	if s.stall != call {
		return
	}
	if err := os.WriteFile(os.Getenv(hookChildMarkEnv), nil, 0o600); err != nil {
		panic(err)
	}
	if call == slowSessionRead {
		until, err := strconv.ParseInt(os.Getenv(hookChildUntilEnv), 10, 64)
		if err != nil {
			panic(err)
		}
		<-time.After(time.Until(time.UnixMilli(until)))
		return
	}
	select {}
}

func (s *hookStallStore) write() {
	s.writes++
	s.reached(stallWrite)
	if s.writes == 2 {
		s.reached(stallSecondWrite)
	}
}

func (s *hookStallStore) Get(id string) (beads.Bead, error) {
	if id == os.Getenv("GC_SESSION_ID") {
		s.reached(stallSessionRead)
		s.reached(slowSessionRead)
	}
	return s.Store.Get(id)
}

func (s *hookStallStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	for _, id := range query.IDs {
		if id == os.Getenv("GC_SESSION_ID") {
			s.reached(stallSessionRead)
			s.reached(slowSessionRead)
		} else {
			s.reached(stallMailRead)
		}
	}
	return s.Store.List(query)
}

func (s *hookStallStore) Update(id string, opts beads.UpdateOpts) error {
	s.write()
	return s.Store.Update(id, opts)
}

func (s *hookStallStore) SetMetadata(id, key, value string) error {
	s.write()
	return s.Store.SetMetadata(id, key, value)
}

func (s *hookStallStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.write()
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *hookStallStore) Close(id string) error {
	s.write()
	return s.Store.Close(id)
}

func (s *hookStallStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.write()
	return s.Store.CloseAll(ids, metadata)
}

// cutWhenMarked is a hook's time limit that runs out when the child has written
// its mark, so that the stop meets the hook at the same place every time.
type cutWhenMarked struct {
	context.Context
	done chan struct{}
}

func (c cutWhenMarked) Done() <-chan struct{} { return c.done }

func (c cutWhenMarked) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// atHookMark runs when the child has written its mark, before it is stopped.
var atHookMark = func() {}

// cutAtMark is a hookRunContext whose time runs out when the file mark is there.
func cutAtMark(mark string) func(context.Context, time.Duration) (context.Context, context.CancelFunc) {
	return func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(parent, time.Minute)
		cut := cutWhenMarked{Context: ctx, done: make(chan struct{})}
		go func() {
			defer close(cut.done)
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if _, err := os.Stat(mark); err == nil {
						atHookMark()
						return
					}
				}
			}
		}()
		return cut, cancel
	}
}

// runHookChild runs hook as gc hook run does. With a stall the time runs out
// when the child gets there; without one the hook has the time given.
func runHookChild(t *testing.T, hook, stall string, timeout time.Duration) (code int, stdout, stderr string) {
	t.Helper()
	executable, limit := hookRunExecutable, hookRunContext
	defer func() { hookRunExecutable, hookRunContext = executable, limit }()
	hookRunExecutable = os.Executable
	mark := filepath.Join(t.TempDir(), "mark")
	if stall != "" && stall != slowSessionRead {
		hookRunContext = cutAtMark(mark)
	}
	t.Setenv(hookChildEnv, hook)
	t.Setenv(hookChildStallEnv, stall)
	t.Setenv(hookChildMarkEnv, mark)
	t.Setenv("GC_TESTENV_PASSTHROUGH", "GC_CITY,GC_BEADS,GC_HOME,GC_SESSION_ID,GC_ALIAS,GC_AGENT,GC_SESSION_NAME")
	var out, errOut bytes.Buffer
	code = cmdHookRun(append(strings.Fields(hook), "--inject"), hookRunOptions{Timeout: timeout, TimeoutExitCode: 0}, nil, &out, &errOut)
	if _, err := os.Stat(mark); stall != "" && err != nil {
		t.Fatalf("the hook never got to its %s: exit %d, stdout=%q stderr=%q", stall, code, out.String(), errOut.String())
	}
	return code, out.String(), errOut.String()
}

// hookCutoffCity is a city with one session, the hook's own, and one nudge
// queued for it, with its shadow bead.
func hookCutoffCity(t *testing.T, source string, reference *nudgequeue.Reference) (beads.Store, nudgeTarget) {
	t.Helper()
	store, target := textDrainSession(t)
	t.Setenv("GC_SESSION_ID", target.sessionID)
	item := newQueuedNudgeWithOptions(target.agentKey(), "review the logs", source, time.Now().Add(-time.Minute), queuedNudgeOptionsFromTarget(target))
	item.Reference = reference
	if err := enqueueQueuedNudge(target.cityPath, item); err != nil {
		t.Fatal(err)
	}
	return store, target
}

func queueCounts(t *testing.T, cityPath string) (pending, claimed, delivered int) {
	t.Helper()
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	return len(state.Pending), len(state.InFlight), len(state.Deliveries)
}

// Wherever a hook is stopped, its nudge is in the text of that prompt or of the
// next one, and in only one of them.
func TestACutOffDrainShowsItsNudgeOnce(t *testing.T) {
	for _, tc := range []struct {
		name, stall string
		shownNow    bool
	}{
		{"before the claim", stallSessionRead, false},
		{"claimed and not printed", stallMailRead, false},
		{"printed, its record not closed", stallWrite, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reference *nudgequeue.Reference
			source := "session"
			if tc.stall == stallMailRead {
				source, reference = "mail", &nudgequeue.Reference{Kind: "mail", ID: "gc-1"}
			}
			store, target := hookCutoffCity(t, source, reference)
			if reference != nil {
				message, err := store.Create(beads.Bead{Title: "the logs", Type: "message", Assignee: target.sessionID, Ephemeral: true})
				if err != nil {
					t.Fatal(err)
				}
				if err := nudgequeue.WithState(target.cityPath, func(state *nudgequeue.State) error {
					state.Pending[0].Reference.ID = message.ID
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			code, stdout, stderr := runHookChild(t, "nudge drain", tc.stall, 0)
			if code != 0 || !strings.Contains(stderr, "timed out") {
				t.Fatalf("exit %d, stderr=%q, want a cut-off hook to exit 0", code, stderr)
			}
			if shown := strings.Contains(stdout, "review the logs"); shown != tc.shownNow {
				t.Errorf("in the text of the hook that was cut off: %v, want %v (%q)", shown, tc.shownNow, stdout)
			}
			if _, claimed, _ := queueCounts(t, target.cityPath); claimed != 0 {
				t.Errorf("%d nudges are left claimed by a hook that is gone (stderr %q)", claimed, stderr)
			}
			_, next, stderr := runHookChild(t, "nudge drain", "", time.Minute)
			if shown := strings.Contains(next, "review the logs"); shown == tc.shownNow {
				t.Errorf("in the text of the next prompt: %v, want %v (stdout %q, stderr %q)", shown, !tc.shownNow, next, stderr)
			}
			if pending, claimed, _ := queueCounts(t, target.cityPath); pending != 0 || claimed != 0 {
				t.Errorf("after both prompts %d nudges wait and %d are claimed, want none", pending, claimed)
			}
		})
	}
}

// A wait learns from its nudge's record that the nudge was delivered. With the
// nudge off the queue and the record open it would stay open, and queue the nudge
// again once the sweep has closed the record. So such a nudge leaves the queue
// only when its record is closed.
func TestACutOffDrainKeepsAWaitsNudgeQueuedUntilItsRecordIsClosed(t *testing.T) {
	_, target := hookCutoffCity(t, "wait", nil)
	_, stdout, _ := runHookChild(t, "nudge drain", stallWrite, 0)
	if !strings.Contains(stdout, "review the logs") {
		t.Errorf("the nudge is not in the text: %q", stdout)
	}
	if pending, claimed, delivered := queueCounts(t, target.cityPath); pending != 0 || claimed != 1 || delivered != 0 {
		t.Errorf("%d nudges wait, %d are claimed, %d were delivered; want the one still claimed", pending, claimed, delivered)
	}
}

// Someone else can hold the queue for longer than a stopped hook may live. The
// hook is killed then, and its nudge comes back when the claim runs out.
func TestADrainStoppedWhileTheQueueIsHeldLosesNoNudge(t *testing.T) {
	store, target := hookCutoffCity(t, "mail", &nudgequeue.Reference{Kind: "mail", ID: "gc-1"})
	message, err := store.Create(beads.Bead{Title: "the logs", Type: "message", Assignee: target.sessionID, Ephemeral: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := nudgequeue.WithState(target.cityPath, func(state *nudgequeue.State) error {
		state.Pending[0].Reference.ID = message.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(nudgequeue.LockPath(target.cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck
	// The mail is read after the claim. The queue is taken between that and the
	// stop.
	previous := atHookMark
	t.Cleanup(func() { atHookMark = previous })
	atHookMark = func() {
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Error(err)
		}
	}
	_, stdout, _ := runHookChild(t, "nudge drain", stallMailRead, 0)
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout, "review the logs") {
		t.Errorf("a nudge that was not checked is in the text: %q", stdout)
	}
	if pending, claimed, _ := queueCounts(t, target.cityPath); pending+claimed != 1 {
		t.Errorf("%d nudges wait and %d are claimed, want the one still there", pending, claimed)
	}
}

// A handoff mail goes once it has been shown. A hook stopped while it puts the
// mail away has shown it, whether or not the first write went through.
func TestACutOffMailCheckLosesNoHandoff(t *testing.T) {
	for _, stall := range []string{stallSessionRead, stallWrite, stallSecondWrite} {
		t.Run(stall, func(t *testing.T) {
			store, target := textDrainSession(t)
			t.Setenv("GC_SESSION_ID", target.sessionID)
			handoff, err := store.Create(beads.Bead{
				Title: "carry on with the release", Type: "message", Assignee: target.sessionID, Ephemeral: true,
				Labels: []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel},
			})
			if err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := runHookChild(t, "mail check", stall, 0)
			if code != 0 {
				t.Errorf("exit %d, want 0 (stderr %q)", code, stderr)
			}
			reopened, err := openCityStoreAt(target.cityPath)
			if err != nil {
				t.Fatal(err)
			}
			b, err := reopened.Get(handoff.ID)
			if err != nil {
				t.Fatal(err)
			}
			shown := strings.Contains(stdout, "carry on with the release")
			read := b.Status == "closed" || b.Metadata[mail.ReadMetadataKey] == "true"
			if read && !shown {
				t.Errorf("the handoff is marked read and was never shown: %+v", b)
			}
			if want := stall != stallSessionRead; shown != want {
				t.Errorf("the handoff is in the text: %v, want %v (stdout %q, stderr %q)", shown, want, stdout, stderr)
			}
			if stall == stallSecondWrite && !read {
				t.Error("the first write did not go through, so this case shows nothing")
			}
		})
	}
}

// A hook that is only slow exits 0 with its text, however little of its time is
// left. A provider reads another status as a failed hook.
func TestAHookThatEndsJustInTimeExitsZero(t *testing.T) {
	const timeout = 4 * time.Second
	for _, hook := range []string{"nudge drain", "mail check"} {
		t.Run(hook, func(t *testing.T) {
			hookCutoffCity(t, "session", nil)
			t.Setenv(hookChildUntilEnv, strconv.FormatInt(time.Now().Add(timeout-timeout/10).UnixMilli(), 10))
			code, stdout, stderr := runHookChild(t, hook, slowSessionRead, timeout)
			if code != 0 {
				t.Fatalf("exit %d, want 0 (stdout %q, stderr %q)", code, stdout, stderr)
			}
			if hook == "nudge drain" && !strings.Contains(stderr, "timed out") && !strings.Contains(stdout, "review the logs") {
				t.Errorf("the hook ended in time without its nudge: stdout %q, stderr %q", stdout, stderr)
			}
		})
	}
}

// gc hook run asks before it kills, waits only so long, and leaves nothing of
// the command behind. What it shows depends on the end text alone.
func TestHookRunAsksItsCommandToStopBeforeItKillsIt(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	for _, tc := range []struct {
		name, script, want, asked string
	}{
		{"it is asked", `trap 'echo asked > "$NOTE"; exit 1' TERM; printf 'the nu'`, "", "asked"},
		{"it leaves with status 0 and half its text", `trap 'echo asked > "$NOTE"; exit 0' TERM; printf 'the nu'`, "", "asked"},
		{"it ends its text when asked", `trap 'printf dge; printf %s "$GC_HOOK_OUTPUT_END"; exit 0' TERM; printf 'the nu'`, "the nudge", ""},
		{"it does not listen", `trap '' TERM; printf 'the nudge'; printf %s "$GC_HOOK_OUTPUT_END"`, "the nudge", ""},
		{"it leaves a child that does not listen", `trap '' TERM; (while :; do sleep 0.05; done) >/dev/null 2>&1 & echo $! > "$CHILD"; trap 'exit 1' TERM`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHookRunExecutableForTest(t)
			note, child := filepath.Join(t.TempDir(), "note"), filepath.Join(t.TempDir(), "child")
			t.Setenv("NOTE", note)
			t.Setenv("CHILD", child)
			mark := filepath.Join(t.TempDir(), "mark")
			t.Setenv("MARK", mark)
			limit := hookRunContext
			defer func() { hookRunContext = limit }()
			hookRunContext = cutAtMark(mark)
			start := time.Now()
			var stdout, stderr bytes.Buffer
			script := tc.script + `; echo > "$MARK"; while :; do sleep 0.05; done`
			code := cmdHookRun([]string{"-c", script}, hookRunOptions{TimeoutExitCode: 5}, nil, &stdout, &stderr)
			want := tc.want
			if want == "" {
				want = hookTimeoutLine("-c "+strings.Join(strings.Fields(script), " "), "15s")
			}
			if code != 5 || stdout.String() != want {
				t.Errorf("exit %d, stdout %q; want 5, %q (stderr %q)", code, stdout.String(), want, stderr.String())
			}
			if took := time.Since(start); took > hookStopGrace+30*time.Second {
				t.Errorf("gc hook run came back after %s", took)
			}
			if got, _ := os.ReadFile(note); strings.TrimSpace(string(got)) != tc.asked {
				t.Errorf("the command's note is %q, want %q", got, tc.asked)
			}
			if raw, err := os.ReadFile(child); err == nil {
				pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
				if err != nil {
					t.Fatal(err)
				}
				waitUntilGone(t, pid)
			}
		})
	}
}

// A hook that runs out of time exits 0 like one that had nothing to say, so the
// reader is told the difference on stdout, where the model looks: in the form the
// wrapped command would have used, and not at all where no form reaches the model.
func TestHookRunSaysOnStdoutThatAHookRanOutOfTime(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	const (
		stay   = `; echo > "$MARK"; while :; do sleep 0.05; done`
		prompt = `{"hook_event_name":"UserPromptSubmit","prompt":"go on"}`
	)
	plain := func(line string) string { return line + "\n" }
	silent := func(string) string { return "" }
	for _, tc := range []struct {
		name, script, payload string
		format                []string
		want                  func(line string) string
	}{
		{"nothing printed", `:` + stay, prompt, nil, plain},
		{"half a message printed", `printf 'the nu'` + stay, prompt, nil, plain},
		{"no payload", `:` + stay, "", nil, plain},
		{"complete output", `printf 'the nudge'; printf %s "$GC_HOOK_OUTPUT_END"` + stay, prompt, nil, func(string) string { return "the nudge" }},
		{"clean exit", `printf 'the nudge'`, prompt, nil, func(string) string { return "the nudge" }},
		{"clean exit without output", `:`, prompt, nil, silent},
		{"codex", `printf 'the nu'` + stay, prompt, []string{"--hook-format", "codex"}, func(line string) string {
			return `{"hookSpecificOutput":{"additionalContext":"` + line + `","hookEventName":"UserPromptSubmit"}}` + "\n"
		}},
		{"codex names the event that called", `:` + stay, `{"hook_event_name":"SessionStart"}`, []string{"--hook-format=codex"}, func(line string) string {
			return `{"hookSpecificOutput":{"additionalContext":"` + line + `","hookEventName":"SessionStart"}}` + "\n"
		}},
		{"codex without a payload", `:` + stay, "", []string{"--hook-format", "codex"}, func(line string) string {
			return `{"hookSpecificOutput":{"additionalContext":"` + line + `","hookEventName":"UserPromptSubmit"}}` + "\n"
		}},
		{"codex would not stop", `:` + stay, `{"hook_event_name":"Stop"}`, []string{"--hook-format", "codex"}, silent},
		{"gemini", `:` + stay, `{"hook_event_name":"BeforeAgent"}`, []string{"--hook-format", "gemini"}, func(line string) string {
			return `{"hookSpecificOutput":{"additionalContext":"` + line + `"}}` + "\n"
		}},
		{"antigravity", `:` + stay, "{}", []string{"--hook-format", "antigravity"}, func(line string) string {
			return `{"injectSteps":[{"ephemeralMessage":"` + line + `"}]}` + "\n"
		}},
		{"cursor takes no context", `:` + stay, `{"hook_event_name":"beforeSubmitPrompt"}`, nil, silent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "gc")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			executable, limit := hookRunExecutable, hookRunContext
			defer func() { hookRunExecutable, hookRunContext = executable, limit }()
			hookRunExecutable = func() (string, error) { return script, nil }
			mark := filepath.Join(t.TempDir(), "mark")
			t.Setenv("MARK", mark)
			hookRunContext = cutAtMark(mark)
			args := append([]string{"mail", "check", "--inject"}, tc.format...)
			var stdout, stderr bytes.Buffer
			code := cmdHookRun(args, hookRunOptions{Timeout: 15 * time.Second}, strings.NewReader(tc.payload), &stdout, &stderr)
			line := strings.TrimSuffix(hookTimeoutLine(strings.Join(args, " "), "15s"), "\n")
			if want := tc.want(line); code != 0 || stdout.String() != want {
				t.Errorf("exit %d, stdout %q; want 0, %q (stderr %q)", code, stdout.String(), want, stderr.String())
			}
			if cut := strings.HasSuffix(tc.script, stay); strings.Contains(stderr.String(), "gc hook run: command timed out after 15s\n") != cut {
				t.Errorf("stderr %q; the time-out is named: want %v", stderr.String(), cut)
			}
		})
	}
}

func waitUntilGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d of the stopped command still runs", pid)
		}
		<-time.After(10 * time.Millisecond)
	}
}

// A stop that comes while the hook claims waits for the claim, or the nudge would
// be left claimed by nobody. What the hook no longer holds is left alone.
func TestAStoppedHookGivesBackWhatItHolds(t *testing.T) {
	hook := func(t *testing.T) (nudgeTarget, *hookStop) {
		_, target := hookCutoffCity(t, "session", nil)
		t.Cleanup(beginPromptHook())
		return target, activePromptHook.Load().stop
	}
	ask := func(stop *hookStop) chan struct{} {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			stop.stop()
		}()
		return stopped
	}
	t.Run("while it claims", func(t *testing.T) {
		target, stop := hook(t)
		claimed := make(chan struct{})
		var stopped chan struct{}
		if err := nudgequeue.WithState(target.cityPath, func(*nudgequeue.State) error {
			go func() {
				defer close(claimed)
				if items, err := claimHookNudgesForTarget(target.cityPath, target, time.Now()); err != nil || len(items) != 1 {
					t.Errorf("claimed %d nudges, %v; want one", len(items), err)
				}
			}()
			// The claim is under way once it holds its step. It waits for the queue,
			// which this function has.
			for stop.step.TryLock() {
				stop.step.Unlock()
				<-time.After(time.Millisecond)
			}
			stopped = ask(stop)
			select {
			case <-stopped:
				t.Error("the hook ended in the middle of its claim")
			case <-time.After(50 * time.Millisecond):
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		<-claimed
		<-stopped
		if stop.step.TryLock() {
			t.Error("a stopped hook can claim and show again before its process ends")
		}
		if pending, inFlight, _ := queueCounts(t, target.cityPath); pending != 1 || inFlight != 0 {
			t.Errorf("%d nudges wait, %d are claimed; want the nudge given back", pending, inFlight)
		}
	})
	t.Run("after another has claimed it", func(t *testing.T) {
		target, stop := hook(t)
		items, err := claimHookNudgesForTarget(target.cityPath, target, time.Now())
		if err != nil || len(items) != 1 {
			t.Fatalf("claimed %d nudges, %v; want one", len(items), err)
		}
		if err := releaseQueuedNudgeClaims(target.cityPath, queuedNudgeIDs(items)); err != nil {
			t.Fatal(err)
		}
		if items, err := claimDueQueuedNudgesForTarget(target.cityPath, target, time.Now().Add(time.Second)); err != nil || len(items) != 1 {
			t.Fatalf("the other claimed %d nudges, %v; want one", len(items), err)
		}
		<-ask(stop)
		if pending, inFlight, _ := queueCounts(t, target.cityPath); pending != 0 || inFlight != 1 {
			t.Errorf("%d nudges wait, %d are claimed; want the other's claim left alone", pending, inFlight)
		}
	})
}

// The hook shows mail kept as a durable row as well as the usual ephemeral one.
func TestMailCheckHookShowsADurableMessage(t *testing.T) {
	store, target := textDrainSession(t)
	t.Setenv("GC_SESSION_ID", target.sessionID)
	for title, ephemeral := range map[string]bool{"kept as a wisp": true, "kept as an issue": false} {
		if _, err := store.Create(beads.Bead{Title: title, Type: "message", Assignee: target.sessionID, Ephemeral: ephemeral}); err != nil {
			t.Fatal(err)
		}
	}
	_, stdout, stderr := runHookChild(t, "mail check", "", time.Minute)
	if !strings.Contains(stdout, "kept as a wisp") || !strings.Contains(stdout, "kept as an issue") {
		t.Errorf("stdout=%q, want both messages (stderr %q)", stdout, stderr)
	}
}

// unreadableMailStore cannot read one message.
type unreadableMailStore struct {
	beads.Store
	id string
}

func (s unreadableMailStore) Get(id string) (beads.Bead, error) {
	if id == s.id {
		return beads.Bead{}, errors.New("the store does not answer")
	}
	return s.Store.Get(id)
}

func (s unreadableMailStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if slices.Contains(query.IDs, s.id) {
		return nil, errors.New("the store does not answer")
	}
	return s.Store.List(query)
}

// A hook that cannot check its nudges gives them back, and leaves the records of
// other sessions' dead nudges to others: a prompt waits.
func TestAHookGivesNudgesBackWithoutRepairingOthers(t *testing.T) {
	const message = "gc-unreadable"
	store, target := hookCutoffCity(t, "mail", &nudgequeue.Reference{Kind: "mail", ID: message})
	dead := newQueuedNudgeWithOptions("other", "too late", "session", time.Now().Add(-time.Hour), queuedNudgeOptions{ID: "nudge-dead"})
	id, _, err := ensureQueuedNudgeBead(beads.NudgesStore{Store: store}, dead)
	if err != nil {
		t.Fatal(err)
	}
	dead.BeadID, dead.LastError, dead.DeadAt = id, "expired", time.Now().Add(-time.Minute)
	if err := nudgequeue.WithState(target.cityPath, func(state *nudgequeue.State) error {
		state.Dead = append(state.Dead, dead)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	open := openScopeStore
	t.Cleanup(func() { openScopeStore = open })
	openScopeStore = func(ctx context.Context, opts beads.StoreOpenOptions) (beads.StoreOpenResult, error) {
		result, err := open(ctx, opts)
		result.Store = unreadableMailStore{Store: result.Store, id: message}
		return result, err
	}
	var stdout, stderr bytes.Buffer
	if code := cmdNudgeDrainWithFormat(nil, true, "", &stdout, &stderr); code != 0 {
		t.Errorf("exit %d, want 0 (stderr %q)", code, stderr.String())
	}
	if pending, claimed, _ := queueCounts(t, target.cityPath); pending != 1 || claimed != 0 {
		t.Errorf("%d nudges wait, %d are claimed; want the nudge given back (stderr %q)", pending, claimed, stderr.String())
	}
	if state, err := nudgequeue.LoadState(target.cityPath); err != nil || !nudgeShadowsOwed(&state) {
		t.Errorf("the hook closed the record of another session's dead nudge (%v)", err)
	}
}

// macOS answers EPERM, not ESRCH, for the group of a command that has ended and
// was not waited for. A stop that comes then must not turn a clean end into a
// failure.
func TestHookRunStopAfterTheCommandHasEnded(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("elsewhere such a group can still be signaled")
	}
	looked := false
	// The command is started and waited for here, not by runShellCommand, because only
	// so there is a time between its end and the wait.
	_, _ = runShellCommand("true", "", time.Minute, nil, func(cmd *exec.Cmd) {
		ended := prepareHookRunCommand(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for !errors.Is(syscall.Kill(-cmd.Process.Pid, 0), syscall.EPERM) {
			if time.Now().After(deadline) {
				t.Fatal("the command did not end")
			}
			<-time.After(time.Millisecond)
		}
		if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("stop: %v, want os.ErrProcessDone", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("the command's own end: %v, want none", err)
		}
		ended()
		looked = true
	})
	if !looked {
		t.Error("the command was never looked at")
	}
}
