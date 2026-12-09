//go:build integration

package tmux

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// restageBeforeRetire runs before the one conditional command that retires an
// unseen paste's mark, as another paste restaging the mark at that instant.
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
// The hold reads pane options, records its first sighting in one, and retires
// the mark with a single conditional command. Against a single-pane session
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
	stage := func(session, text string) {
		t.Helper()
		pane, err := tm.nudgeDraftOwnershipHook(session, session, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := tm.stageNudgeDraftProvenance(pane, text); err != nil {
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
	stage("abc", "Run gc hook --claim now, then report the result")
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
	held, err := tm.holdForUnseenNudgePaste("abc", start.Add(limit))
	if err != nil || held != nil {
		t.Fatalf("hold at the limit: held=%+v err=%v; want the mark retired", held, err)
	}
	if got := option("abc", nudgeDraftPayloadOption); got != "" {
		t.Fatalf("payload mark after retirement = %q", got)
	}
	if got := option("abc", nudgeDraftShapeOption); got != shape {
		t.Fatalf("shape after retirement = %q, want %q", got, shape)
	}
	t.Logf("retired at +%s: payload %q -> %q", limit, mark, option("abc", nudgeDraftPayloadOption))
}
