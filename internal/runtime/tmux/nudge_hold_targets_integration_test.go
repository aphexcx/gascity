//go:build integration

package tmux

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// restageBeforeRetire runs before the one conditional command that lets an
// unseen paste make way, as another paste restaging the mark at that instant.
type restageBeforeRetire struct {
	realExecutor
	before func()
}

func (e *restageBeforeRetire) executeCtx(ctx context.Context, args []string) (string, error) {
	if command := strings.Join(args, " "); e.before != nil && slices.Contains(args, "if-shell") &&
		strings.Contains(command, nudgeDraftShapeOption+"},") && strings.Contains(command, "session_attached") {
		before := e.before
		e.before = nil
		before()
	}
	return e.realExecutor.executeCtx(ctx, args)
}

func (e *restageBeforeRetire) execute(args []string) (string, error) {
	return e.executeCtx(context.Background(), args)
}

// checkUnseenPasteHoldTargets runs the empty-composer hold on a real server.
// The hold reads pane options, records its first sighting in one, and lets the
// paste make way after a single conditional check. The next paste is then staged
// behind it, and settles it or gives its marks back. Against a single-pane session
// addressed by name, as delivery addresses it, each of those commands must
// reach that session's pane and no other: never abc-foreign, which carries a
// mark of its own, whether abc is live or absent.
func checkUnseenPasteHoldTargets(t *testing.T, tm *Tmux, operation string) {
	t.Helper()
	option := func(session, name string) string {
		t.Helper()
		out, err := tm.run("show-options", "-p", "-qv", "-t", exactPaneTarget(session), name)
		if err != nil {
			t.Fatalf("reading %s on %s: %v", name, session, err)
		}
		return strings.TrimSpace(out)
	}
	// Stage and confirm a paste mark as delivery does, through the real commands.
	stage := func(session, text string, owner ...string) {
		t.Helper()
		pane, err := tm.nudgeDraftOwnershipHook(session, session, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := tm.stageNudgeDraftProvenance(pane, text, owner...); err != nil {
			t.Fatal(err)
		}
		if err := tm.confirmNudgeDraftProvenance(pane, text); err != nil {
			t.Fatal(err)
		}
		if got := option(session, nudgeDraftPayloadOption); got != runtime.NudgePayloadDigest(text) {
			t.Fatalf("%s payload mark = %q after staging", session, got)
		}
	}
	stage("abc-foreign", "another session's paste")
	foreign := map[string]string{}
	for _, name := range []string{nudgeDraftPayloadOption, nudgeDraftShapeOption, nudgeHeldOption} {
		foreign[name] = option("abc-foreign", name)
	}
	defer func() {
		for name, want := range foreign {
			if got := option("abc-foreign", name); got != want {
				t.Errorf("abc-foreign %s = %q, want it untouched: %q", name, got, want)
			}
		}
		if pane, err := tm.CapturePane("abc-foreign", 10); err != nil || strings.TrimSpace(pane) != "" {
			t.Errorf("abc-foreign pane received input %q (err %v)", pane, err)
		}
	}()
	start := time.Now().UTC().Truncate(time.Millisecond)
	limit := tm.cfg.NudgeUnseenPasteAge

	if operation == "hold missing" {
		for _, at := range []time.Time{start, start.Add(2 * limit)} {
			held, err := tm.holdForUnseenNudgePaste("abc", at)
			if !errors.Is(err, ErrNudgeDraftDeferred) || errors.Is(err, runtime.ErrNudgePasteUnseen) || held != nil {
				t.Fatalf("absent abc at +%s: held=%+v err=%v; want a refusal that reaches no session", at.Sub(start), held, err)
			}
			t.Logf("absent abc at +%s: %v", at.Sub(start), err)
		}
		return
	}

	if err := tm.NewSessionWithCommand("abc", t.TempDir(), "exec cat"); err != nil {
		t.Fatal(err)
	}
	const owner = "queue 'A', #{pane_id}; $x"
	stage("abc", "Run gc hook --claim now, then report the result", owner)
	shape := option("abc", nudgeDraftShapeOption)
	if !strings.HasSuffix(shape, ":") {
		t.Fatalf("staged shape %q records a rendering", shape)
	}
	for _, age := range []time.Duration{0, time.Minute, limit - time.Second} {
		held, err := tm.holdForUnseenNudgePaste("abc", start.Add(age))
		if !errors.Is(err, runtime.ErrNudgePasteUnseen) || !errors.Is(err, runtime.ErrNudgeDraftUnmatched) || held == nil ||
			held.State != "own_paste" || !held.Since.Equal(start) || held.AgeMS != age.Milliseconds() {
			t.Fatalf("hold at +%s: held=%+v err=%v", age, held, err)
		}
		t.Logf("hold at +%s: %s since %s; %s=%q", age, held.State, held.Since.Format(time.RFC3339Nano), nudgeHeldOption, option("abc", nudgeHeldOption))
	}
	mark := option("abc", nudgeDraftPayloadOption)
	if operation == "hold restaged" {
		restaged := strings.Replace(shape, ":"+strings.Split(shape, ":")[1]+":", ":1:", 1)
		tm.exec = &restageBeforeRetire{before: func() {
			if _, err := tm.run("set-option", "-p", "-t", exactPaneTarget("abc"), nudgeDraftShapeOption, restaged); err != nil {
				t.Fatal(err)
			}
		}}
		held, err := tm.holdForUnseenNudgePaste("abc", start.Add(limit))
		if !errors.Is(err, runtime.ErrNudgePasteUnseen) || held == nil {
			t.Fatalf("restaged mark retired: held=%+v err=%v", held, err)
		}
		if got := option("abc", nudgeDraftPayloadOption); got != mark {
			t.Fatalf("payload mark %q retired although its shape changed to %q", got, restaged)
		}
		t.Logf("restaged under the retirement: payload kept %q beside shape %q", mark, option("abc", nudgeDraftShapeOption))
		return
	}
	// cat draws nothing when its window changes size: it stands still.
	sizing := func() string {
		t.Helper()
		out, err := tm.run("display-message", "-p", "-t", exactPaneTarget("abc"), "#{window_width}x#{window_height} #{window-size}")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	// tmux tells the time of a window's last output to the second. In use minutes
	// lie between it and the look; here one second must.
	quietAfter := func(shown string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; <-time.After(50 * time.Millisecond) {
			out, err := tm.CapturePane("abc", 5)
			drew, drewErr := tm.run("display-message", "-p", "-t", exactPaneTarget("abc"), "#{window_activity}")
			last, parseErr := strconv.ParseInt(strings.TrimSpace(drew), 10, 64)
			if err := errors.Join(err, drewErr, parseErr); err == nil && strings.Contains(out, shown) && last < time.Now().Unix() {
				return
			} else if time.Now().After(end) {
				t.Fatalf("the client did not come to rest: %q, last output %q, %v", out, drew, err)
			}
		}
	}
	quietAfter("")
	size := sizing()
	held, err := tm.holdForUnseenNudgePaste("abc", start.Add(limit))
	if !errors.Is(err, runtime.ErrNudgePasteUnseen) || held == nil {
		t.Fatalf("hold at the limit on a client that stands still: held=%+v err=%v", held, err)
	}
	if _, err := tm.run("respawn-pane", "-k", "-t", exactPaneTarget("abc"), "trap 'echo drawn' WINCH; echo ready; while :; do sleep 0.1; done"); err != nil {
		t.Fatal(err)
	}
	quietAfter("ready")
	held, err = tm.holdForUnseenNudgePaste("abc", start.Add(limit))
	if err != nil || held == nil {
		t.Fatalf("hold at the limit: held=%+v err=%v; want the paste to make way", held, err)
	}
	if got := sizing(); got != size {
		t.Fatalf("window after the looks = %q, want its size and setting back: %q", got, size)
	}
	marks := map[string]string{nudgeEarlierPastesOption: ""}
	for _, name := range []string{nudgeDraftPayloadOption, nudgeDraftShapeOption, nudgeDraftIdentityOption, nudgeHeldOption} {
		marks[name] = option("abc", name)
	}
	if marks[nudgeDraftPayloadOption] != mark || marks[nudgeDraftShapeOption] != shape || marks[nudgeHeldOption] == "" {
		t.Fatalf("marks of the paste that makes way = %q, want them in place", marks)
	}
	const next = "one\ntwo\nthree"
	pane, err := tm.nudgeDraftOwnershipHook("abc", "abc", true)
	if err != nil {
		t.Fatal(err)
	}
	unshown, err := tm.keepUnshownPaste(pane, "")
	if err != nil {
		t.Fatal(err)
	}
	stage("abc", next)
	earlier, err := parseEarlierPastes(option("abc", nudgeEarlierPastesOption))
	if err != nil || !slices.Equal(earlier, []earlierPaste{{shape: shape, id: owner}}) || option("abc", nudgeHeldOption) != "" {
		t.Fatalf("earlier pastes = %+v, %v; want the one that made way", earlier, err)
	}
	if restored, err := tm.restoreUnshownPaste(pane, next, unshown); err != nil || !restored {
		t.Fatalf("restored=%t err=%v", restored, err)
	}
	for name, want := range marks {
		if got := option("abc", name); got != want {
			t.Errorf("restored %s = %q, want %q", name, got, want)
		}
	}
	if _, err := tm.keepUnshownPaste(pane, ""); err != nil {
		t.Fatal(err)
	}
	stage("abc", next)
	if err := tm.settleEarlierPastes("abc"); err != nil {
		t.Fatal(err)
	}
	if got := option("abc", recoveredNudgeOption(owner)); got != mark || option("abc", nudgeEarlierPastesOption) != "" {
		t.Fatalf("receipt = %q beside %q, want %q and an empty list", got, option("abc", nudgeEarlierPastesOption), mark)
	}
}
