package main

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
)

// moleculeState is a molecule the live session sess-worker works on. It holds
// the root and the open step t-last; the step t-done is closed. The root has a
// comment sess-worker has not been shown.
func moleculeState(change func(beads map[string]testFakeBdRecord)) testFakeBdState {
	state := heldTicketState("t-last")
	last := state.Beads["t-last"]
	last.Parent = "t-root"
	state.Beads["t-last"] = last
	root := makeFakeWorkRecord("t-root", "in_progress", "worker", "sess-worker")
	root.IssueType = "molecule"
	state.Beads["t-root"] = root
	done := makeFakeWorkRecord("t-done", "closed", "worker", "sess-worker")
	done.Parent = "t-root"
	state.Beads["t-done"] = done
	state.Comments["t-root"] = []testFakeComment{commentBy("t-root", "c-1", "reviewer", "the goal has changed")}
	if change != nil {
		change(state.Beads)
	}
	return state
}

func changeRecord(id string, change func(*testFakeBdRecord)) func(map[string]testFakeBdRecord) {
	return func(beads map[string]testFakeBdRecord) {
		rec := beads[id]
		change(&rec)
		beads[id] = rec
	}
}

// TestCloseGuardAsksAboutTheRootACloseCompletes closes the last open step of a
// molecule whose root the same session holds. bd then closes the root too.
func TestCloseGuardAsksAboutTheRootACloseCompletes(t *testing.T) {
	alsoOpen := func(beads map[string]testFakeBdRecord) {
		second := makeFakeWorkRecord("t-second", "in_progress", "worker", "sess-worker")
		second.Parent = "t-root"
		beads["t-second"] = second
	}
	onlyByMetadata := func(beads map[string]testFakeBdRecord) {
		for _, id := range []string{"t-last", "t-done"} {
			changeRecord(id, func(r *testFakeBdRecord) {
				r.Parent = ""
				r.Metadata[beadmeta.RootBeadIDMetadataKey] = "t-root"
			})(beads)
		}
	}
	for name, tc := range map[string]struct {
		change func(map[string]testFakeBdRecord)
		args   []string
	}{
		"the last step":                    {nil, []string{"close", "t-last"}},
		"the last step, by its other name": {nil, []string{"done", "t-last", "all of it"}},
		"the last two steps in one close":  {alsoOpen, []string{"close", "t-last", "t-second"}},
		"an ephemeral epic":                {changeRecord("t-root", func(r *testFakeBdRecord) { r.IssueType, r.Ephemeral = "epic", true }), []string{"close", "t-last"}},
		"an epic made from a template":     {changeRecord("t-root", func(r *testFakeBdRecord) { r.IssueType, r.Labels = "epic", []string{"template"} }), []string{"close", "t-last"}},
		"a step nobody holds":              {changeRecord("t-last", func(r *testFakeBdRecord) { r.Status, r.Assignee = "open", "" }), []string{"close", "t-last"}},
		"a step below another step": {func(beads map[string]testFakeBdRecord) {
			changeRecord("t-last", func(r *testFakeBdRecord) { r.Parent = "t-done" })(beads)
		}, []string{"close", "t-last"}},
		"a root with a blocker, which gc then closes by force": {func(beads map[string]testFakeBdRecord) {
			changeRecord("t-root", func(r *testFakeBdRecord) { r.BlockedBy = []string{"t-other"} })(beads)
			changeRecord("t-last", func(r *testFakeBdRecord) { r.Metadata[beadmeta.RootBeadIDMetadataKey] = "t-root" })(beads)
			beads["t-other"] = makeFakeWorkRecord("t-other", "open", "", "")
		}, []string{"close", "t-last"}},
		"steps gc knows by the root they name": {onlyByMetadata, []string{"update", "t-last", "--status=closed"}},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupCommentNoticeCity(t, true, moleculeState(tc.change))
			code, stderr := env.bdAs(t, "sess-worker", "worker", tc.args...)
			if code == 0 || !strings.Contains(stderr, "the goal has changed") || !strings.Contains(stderr, "t-root") {
				t.Errorf("first close = %d, want a refusal that prints the root's comment; stderr=%q", code, stderr)
			}
			state := env.loadState(t)
			if last, root := state.Beads["t-last"].Status, state.Beads["t-root"].Status; last == "closed" || root == "closed" {
				t.Errorf("after the first close the step is %s and its root %s, want neither closed", last, root)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", tc.args...); code != 0 {
				t.Errorf("second close = %d; stderr=%q", code, stderr)
			}
			if got := env.loadState(t).Beads["t-last"].Status; got != "closed" {
				t.Errorf("the step is %s after the second close, want closed", got)
			}
		})
	}
	t.Run("the steps cannot be read", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, moleculeState(nil))
		t.Setenv("BD_TEST_FAIL", "list-steps")
		code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-last")
		if code == 0 || !strings.Contains(stderr, "could not check t-root") || !strings.Contains(stderr, "--force") {
			t.Errorf("close = %d, want a refusal that names the fault and the way past it; stderr=%q", code, stderr)
		}
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-last", "--force"); code != 0 {
			t.Errorf("forced close = %d; stderr=%q", code, stderr)
		}
	})
}

// TestCloseGuardLeavesARootThatStaysOpenAlone closes steps whose close does not
// close the root, or not one the session holds.
func TestCloseGuardLeavesARootThatStaysOpenAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(map[string]testFakeBdRecord)
		args   []string
		root   string
	}{
		"a step that is not the last": {func(beads map[string]testFakeBdRecord) {
			changeRecord("t-done", func(r *testFakeBdRecord) { r.Status = "open" })(beads)
		}, []string{"close", "t-last"}, "in_progress"},
		"an open step below a closed one": {func(beads map[string]testFakeBdRecord) {
			below := makeFakeWorkRecord("t-below", "open", "", "")
			below.Parent = "t-done"
			beads["t-below"] = below
		}, []string{"close", "t-last"}, "in_progress"},
		"an ordinary epic":                        {changeRecord("t-root", func(r *testFakeBdRecord) { r.IssueType = "epic" }), []string{"close", "t-last"}, "in_progress"},
		"an ephemeral epic, closed by a status":   {changeRecord("t-root", func(r *testFakeBdRecord) { r.IssueType, r.Ephemeral = "epic", true }), []string{"update", "t-last", "--status=closed"}, "in_progress"},
		"an ephemeral task":                       {changeRecord("t-root", func(r *testFakeBdRecord) { r.IssueType, r.Ephemeral = "task", true }), []string{"close", "t-last"}, "in_progress"},
		"a root another session holds":            {changeRecord("t-root", func(r *testFakeBdRecord) { r.Assignee = "reviewer" }), []string{"close", "t-last"}, "closed"},
		"a root that is already closed":           {changeRecord("t-root", func(r *testFakeBdRecord) { r.Status = "closed" }), []string{"close", "t-last"}, "closed"},
		"a forced close":                          {nil, []string{"close", "t-last", "--force"}, "closed"},
		"a parent this ledger does not have":      {changeRecord("t-last", func(r *testFakeBdRecord) { r.Parent = "t-nowhere" }), []string{"close", "t-last"}, "in_progress"},
		"a parent that is its own child's parent": {changeRecord("t-root", func(r *testFakeBdRecord) { r.Parent = "t-last" }), []string{"close", "t-last"}, "in_progress"},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupCommentNoticeCity(t, true, moleculeState(tc.change))
			if code, stderr := env.bdAs(t, "sess-worker", "worker", tc.args...); code != 0 || strings.Contains(stderr, "not closed") {
				t.Errorf("close = %d, want it to pass; stderr=%q", code, stderr)
			}
			state := env.loadState(t)
			if last, root := state.Beads["t-last"].Status, state.Beads["t-root"].Status; last != "closed" || root != tc.root {
				t.Errorf("the step is %s and its root %s, want closed and %s", last, root, tc.root)
			}
			if got := env.shownRecord(t, "t-root"); got != "" {
				t.Errorf("gc.comments_shown on the root = %q, want nothing recorded", got)
			}
		})
	}
	t.Run("a last step that bd refuses to close", func(t *testing.T) {
		state := moleculeState(changeRecord("t-last", func(r *testFakeBdRecord) { r.BlockedBy = []string{"t-other"} }))
		state.Beads["t-other"] = makeFakeWorkRecord("t-other", "open", "", "")
		env := setupCommentNoticeCity(t, true, state)
		code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-last")
		if code != 1 || !strings.Contains(stderr, "is blocked by [t-other]") || strings.Contains(stderr, "not closed") {
			t.Errorf("close = %d, want bd's own refusal; stderr=%q", code, stderr)
		}
		if root, got := env.loadState(t).Beads["t-root"].Status, env.shownRecord(t, "t-root"); root != "in_progress" || got != "" {
			t.Errorf("the root is %s and gc.comments_shown on it %q, want it open and nothing recorded", root, got)
		}
	})
	t.Run("a root with nothing unseen, whose steps are then not read", func(t *testing.T) {
		state := moleculeState(nil)
		delete(state.Comments, "t-root")
		env := setupCommentNoticeCity(t, true, state)
		t.Setenv("BD_TEST_FAIL", "list-steps")
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-last"); code != 0 {
			t.Errorf("close = %d, want it to pass without a look at the steps; stderr=%q", code, stderr)
		}
	})
}
