package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/events"
)

// setupSecondCity makes a city beside far with sessions of its own, and points
// the shell at it. Its session sess-near-worker answers to "worker", as far's
// sess-worker does.
func setupSecondCity(t *testing.T, far *commentNoticeTestEnv) *commentNoticeTestEnv {
	t.Helper()
	near := t.TempDir()
	toml, err := os.ReadFile(filepath.Join(far.cityDir, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(near, "city.toml"), toml, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(near, "agents"), os.DirFS(filepath.Join(far.cityDir, "agents"))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(near, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeBuiltinImportsFixture(t, near, "core", "bd")
	state := filepath.Join(near, ".beads", "bd-state.json")
	writeFakeBdState(t, state, testFakeBdState{Beads: map[string]testFakeBdRecord{
		"sess-near-worker": makeFakeSessionRecord("sess-near-worker", "worker", "worker", "active", ""),
		"sess-near-caller": makeFakeSessionRecord("sess-near-caller", "reviewer", "reviewer", "active", ""),
	}})
	setCwd(t, near)
	cityFlag = near
	t.Setenv("GC_CITY", near)
	t.Setenv("GC_CITY_PATH", near)
	return &commentNoticeTestEnv{cityDir: near, statePath: state, binDir: far.binDir}
}

// ownLedgerFile moves a city's records from the file every scope falls back to
// into the city's own .beads, where only that city and a -C on it look.
func (e *commentNoticeTestEnv) ownLedgerFile(t *testing.T) {
	t.Helper()
	own := filepath.Join(e.cityDir, ".beads", "bd-state.json")
	writeFakeBdState(t, own, e.loadState(t))
	e.statePath = own
}

func appendToFile(t *testing.T, path, text string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, text...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bindRig gives a city a rig named "shared" at dir, for tickets named t-*.
func (e *commentNoticeTestEnv) bindRig(t *testing.T, dir string) {
	t.Helper()
	appendToFile(t, filepath.Join(e.cityDir, "city.toml"), "\n[[rigs]]\nname = \"shared\"\nprefix = \"t\"\n")
	appendToFile(t, filepath.Join(e.cityDir, ".gc", "site.toml"), fmt.Sprintf("[[rig]]\nname = \"shared\"\npath = %q\n", dir))
}

// TestCommentHolderIsLookedForInTheTicketsCity adds a comment from one city to a
// ticket a session of another city holds. Both cities have a live session that
// answers to "worker", the ticket's assignee.
func TestCommentHolderIsLookedForInTheTicketsCity(t *testing.T) {
	type cities struct {
		near, far *commentNoticeTestEnv
		ledger    *commentNoticeTestEnv // whose file the ticket is in
		flags     []string              // what selects that ledger from near
	}
	// overThere is near's command reaching into far's own ledger with -C.
	overThere := func(t *testing.T, ticket testFakeBdRecord) cities {
		t.Helper()
		state := heldTicketState("t-far")
		state.Beads["t-far"] = ticket
		far := setupCommentNoticeCity(t, true, state)
		far.ownLedgerFile(t)
		near := setupSecondCity(t, far)
		return cities{near: near, far: far, ledger: far, flags: []string{"-C", far.cityDir}}
	}
	// sharedRig is one rig both cities work on, with a ledger of its own.
	sharedRig := func(t *testing.T, ticket testFakeBdRecord) cities {
		t.Helper()
		state := heldTicketState("t-far")
		delete(state.Beads, "t-far")
		far := setupCommentNoticeCity(t, true, state)
		far.ownLedgerFile(t)
		near := setupSecondCity(t, far)
		rig := &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "shared")}
		rig.statePath = filepath.Join(rig.cityDir, ".beads", "bd-state.json")
		writeFakeBdState(t, rig.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{"t-far": ticket}})
		far.bindRig(t, rig.cityDir)
		near.bindRig(t, rig.cityDir)
		return cities{near: near, far: far, ledger: rig, flags: []string{"--rig", "shared"}}
	}
	held := makeFakeWorkRecord("t-far", "in_progress", "worker", "sess-worker")
	byHand := makeFakeWorkRecord("t-far", "in_progress", "worker", "") // bd's own claim records no session
	labeled := makeFakeWorkRecord("t-far", "in_progress", "worker", "")
	labeled.Labels = []string{"owner:far"}
	nowhere := func(*testing.T, cities) {}

	for name, tc := range map[string]struct {
		cities func(*testing.T, testFakeBdRecord) cities
		ticket testFakeBdRecord
		before func(*testing.T, cities)
		caller string
	}{
		"with -C":                                {overThere, held, nowhere, "sess-near-caller"},
		"on a rig both cities share":             {sharedRig, held, nowhere, "sess-near-caller"},
		"by this city's session of that name":    {overThere, held, nowhere, "sess-near-worker"},
		"on a shared rig, by that session":       {sharedRig, held, nowhere, "sess-near-worker"},
		"with -C, and no session on the claim":   {overThere, byHand, nowhere, "sess-near-caller"},
		"with an owner label, city without name": {sharedRig, labeled, nowhere, "sess-near-caller"},
		"with another city's owner label": {sharedRig, labeled, func(t *testing.T, c cities) {
			appendToFile(t, filepath.Join(c.near.cityDir, "city.toml"), "\n[federation]\nidentity = \"near\"\n")
		}, "sess-near-caller"},
	} {
		t.Run(name, func(t *testing.T) {
			c := tc.cities(t, tc.ticket)
			tc.before(t, c)
			c.far.notifyCalls = nil
			code, stderr := c.near.bdAs(t, tc.caller, "somebody", append(append([]string{}, c.flags...), "comments", "add", "t-far", "for the holder only")...)
			if code != 0 {
				t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
			}
			if got := len(c.ledger.loadState(t).Comments["t-far"]); got != 1 {
				t.Fatalf("comments saved on the ticket = %d, want 1", got)
			}
			for city, env := range map[string]*commentNoticeTestEnv{"the commenter's": c.near, "the ticket's": c.far} {
				if msgs := env.messageBeads(t); len(msgs) != 0 {
					t.Errorf("notices in %s city = %+v, want none", city, msgs)
				}
				if evts := env.eventsOfType(t, events.BeadCommented); len(evts) != 0 {
					t.Errorf("bead.commented events in %s city = %+v, want none", city, evts)
				}
			}
			if len(c.far.notifyCalls) != 0 {
				t.Errorf("asked to wake %+v, want nobody", c.far.notifyCalls)
			}
			for key := range c.ledger.loadState(t).Beads["t-far"].Metadata {
				if strings.HasPrefix(key, "gc.comment") {
					t.Errorf("the ticket was marked with %s", key)
				}
			}
			if !strings.Contains(stderr, "t-far") || !strings.Contains(stderr, "another city") {
				t.Errorf("stderr = %q, want it to say that the ticket is another city's", stderr)
			}
		})
	}
}

// TestCommentReachesAHolderOfThisCity keeps the notice for tickets whose city is
// known although the command, the labels or the names leave room for doubt.
func TestCommentReachesAHolderOfThisCity(t *testing.T) {
	for name, tc := range map[string]struct {
		identity string
		labels   []string
		assignee string
		claimed  string
	}{
		"its own owner label":                         {"near", []string{"owner:near"}, "worker", ""},
		"handed to it by another city":                {"near", []string{"owner:far", "handoff:near"}, "worker", "sess-worker"},
		"an owner label, claimed by a session here":   {"", []string{"owner:far"}, "worker", "sess-worker"},
		"no label and no session on the claim":        {"near", nil, "worker", ""},
		"by session ID, after a claim long forgotten": {"near", nil, "sess-worker", "sess-forgotten"},
	} {
		t.Run(name, func(t *testing.T) {
			state := heldTicketState("t-here")
			ticket := makeFakeWorkRecord("t-here", "in_progress", tc.assignee, tc.claimed)
			ticket.Labels = tc.labels
			state.Beads["t-here"] = ticket
			env := setupCommentNoticeCity(t, true, state)
			if tc.identity != "" {
				appendToFile(t, filepath.Join(env.cityDir, "city.toml"), fmt.Sprintf("\n[federation]\nidentity = %q\n", tc.identity))
			}
			code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-here", "for you")
			if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
				t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-worker", code, stderr, msgs)
			}
		})
	}
}

// TestCommentThroughTheCitysOwnDirectory names the city's own ledger with -C, for
// a ticket claimed without gc's hook. Only bd can tell that it is the same one.
func TestCommentThroughTheCitysOwnDirectory(t *testing.T) {
	setup := func(t *testing.T, comments ...testFakeComment) *commentNoticeTestEnv {
		t.Helper()
		state := heldTicketState("t-here", comments...)
		state.Beads["t-here"] = makeFakeWorkRecord("t-here", "in_progress", "worker", "")
		env := setupCommentNoticeCity(t, true, state)
		env.ownLedgerFile(t)
		return env
	}
	requireNotice := func(t *testing.T, env *commentNoticeTestEnv) {
		t.Helper()
		if msgs := env.messageBeads(t); len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
			t.Errorf("notices = %+v, want one to sess-worker", msgs)
		}
	}
	t.Run("the holder is told", func(t *testing.T) {
		env := setup(t)
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "-C", env.cityDir, "comments", "add", "t-here", "for you"); code != 0 || stderr != "" {
			t.Errorf("comment exit = %d; stderr=%q", code, stderr)
		}
		requireNotice(t, env)
	})
	t.Run("a notice is kept while bd cannot say", func(t *testing.T) {
		env := setup(t)
		t.Setenv("BD_TEST_FAIL", "where")
		code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "-C", env.cityDir, "comments", "add", "t-here", "for you")
		if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "gc tries again") {
			t.Errorf("comment exit = %d, stderr = %q; want the fault, and that gc tries again", code, stderr)
		}
		t.Setenv("BD_TEST_FAIL", "")
		var stdout, tickErr strings.Builder
		if code := cmdDispatchTick(&stdout, &tickErr); code != 0 {
			t.Fatalf("dispatch tick = %d; stderr=%q", code, tickErr.String())
		}
		requireNotice(t, env)
	})
	t.Run("a close is refused while bd cannot say", func(t *testing.T) {
		env := setup(t, commentBy("t-here", "c-1", "reviewer", "not seen yet"))
		t.Setenv("BD_TEST_FAIL", "where")
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "-C", env.cityDir, "close", "t-here"); code == 0 || !strings.Contains(stderr, "could not check t-here") {
			t.Errorf("close = %d, want a refusal that names the fault; stderr=%q", code, stderr)
		}
	})
}

// TestCloseGuardLeavesAnotherCitysTicketAlone closes a ticket of another city
// under the name its holder has there.
func TestCloseGuardLeavesAnotherCitysTicketAlone(t *testing.T) {
	far := setupCommentNoticeCity(t, true, heldTicketState("t-far", commentBy("t-far", "c-1", "reviewer", "for the holder only")))
	far.ownLedgerFile(t)
	near := setupSecondCity(t, far)
	code, stderr := near.bdAs(t, "sess-near-worker", "worker", "-C", far.cityDir, "close", "t-far")
	if code != 0 {
		t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
	}
	if got := far.shownRecord(t, "t-far"); got != "" {
		t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
	}
}

// TestDispatchCheckLeavesAnotherCitysNoticeOwed runs one city's check over a
// shared rig whose ticket still owes the other city's session a notice.
func TestDispatchCheckLeavesAnotherCitysNoticeOwed(t *testing.T) {
	state := heldTicketState("t-far", commentBy("t-far", "c-1", "reviewer", "for the holder only"))
	key := pendingCommentNoticeKey("c-1")
	state.Beads["t-far"].Metadata[key] = `{"comment":"c-1"}`
	comments, ticket := state.Comments, state.Beads["t-far"]
	delete(state.Beads, "t-far")
	state.Comments = nil
	far := setupCommentNoticeCity(t, true, state)
	far.ownLedgerFile(t)
	near := setupSecondCity(t, far)
	rig := &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "shared")}
	rig.statePath = filepath.Join(rig.cityDir, ".beads", "bd-state.json")
	writeFakeBdState(t, rig.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{"t-far": ticket}, Comments: comments})
	far.bindRig(t, rig.cityDir)
	near.bindRig(t, rig.cityDir)

	check := func(env *commentNoticeTestEnv) string {
		t.Helper()
		t.Setenv("GC_CITY", env.cityDir)
		t.Setenv("GC_CITY_PATH", env.cityDir)
		cityFlag = env.cityDir
		var stdout, stderr strings.Builder
		if code := cmdDispatchTick(&stdout, &stderr); code != 0 {
			t.Fatalf("dispatch tick = %d; stderr=%q", code, stderr.String())
		}
		return stderr.String()
	}
	stderr := check(near)
	if msgs := near.messageBeads(t); len(msgs) != 0 {
		t.Errorf("the other city's check mailed %+v; stderr=%q", msgs, stderr)
	}
	if got := rig.loadState(t).Beads["t-far"].Metadata[key]; got == "" {
		t.Errorf("the other city's check cleared the owed notice; stderr=%q", stderr)
	}
	stderr = check(far)
	if msgs := far.messageBeads(t); len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
		t.Errorf("the ticket's own city sent %+v, want one notice to sess-worker; stderr=%q", msgs, stderr)
	}
	if got := rig.loadState(t).Beads["t-far"].Metadata[key]; got != "" {
		t.Errorf("the owed notice = %q after its own city's check, want it cleared", got)
	}
}
