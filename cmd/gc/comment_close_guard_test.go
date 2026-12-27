package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/builtinpacks"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

func (e *commentNoticeTestEnv) shownRecord(t *testing.T, ticketID string) string {
	t.Helper()
	return e.loadState(t).Beads[ticketID].Metadata["gc.comments_shown"]
}

// TestCommentCloseGuardLeavesBdsOwnRefusals closes in ways bd refuses itself.
// The guard must neither answer for bd nor count the comments as shown.
func TestCommentCloseGuardLeavesBdsOwnRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"a stale --if-status":   {[]string{"update", "t-own", "--status=closed", "--if-status=open", "--json"}, 13, "guard_mismatch"},
		"a stale --if-assignee": {[]string{"update", "t-own", "--status=closed", "--if-assignee", "somebody"}, 13, "guard_mismatch"},
		"a read-only close":     {[]string{"--readonly", "close", "t-own"}, 1, "not allowed in read-only mode"},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupCommentNoticeCity(t, true, heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet")))
			code, stderr := env.bdAs(t, "sess-worker", "worker", tc.args...)
			if code != tc.code || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit = %d, stderr = %q; want bd's own %d and %q", code, stderr, tc.code, tc.want)
			}
			if got := env.shownRecord(t, "t-own"); got != "" {
				t.Errorf("gc.comments_shown = %q after a close bd refused", got)
			}
			if code, _ := env.bdAs(t, "sess-worker", "worker", "close", "t-own"); code == 0 {
				t.Error("the comment was used up by a refusal that never showed it")
			}
		})
	}
	t.Run("a condition that holds is guarded", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet")))
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "update", "t-own", "--status=closed", "--if-status=in_progress"); code != 1 || !strings.Contains(stderr, "not seen yet") {
			t.Errorf("exit = %d, stderr = %q; want the comment", code, stderr)
		}
	})
	t.Run("asking for help", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet")))
		_, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-own", "--help")
		if strings.Contains(stderr, "not closed") || env.shownRecord(t, "t-own") != "" {
			t.Errorf("--help was guarded: stderr=%q", stderr)
		}
	})
}

// TestCloseThatBdRefusesKeepsTheComment closes tickets with an unseen comment in
// ways bd refuses for what it knows of the ticket or of the arguments.
func TestCloseThatBdRefusesKeepsTheComment(t *testing.T) {
	blocked := changeRecord("t-own", func(r *testFakeBdRecord) { r.BlockedBy = []string{"t-other"} })
	none := func(map[string]testFakeBdRecord) {}
	for name, tc := range map[string]struct {
		change func(map[string]testFakeBdRecord)
		args   string
		want   string
	}{
		"an open blocker":                    {blocked, "close t-own --reason done", "is blocked by [t-other]"},
		"an open blocker, by its other name": {blocked, "done t-own", "is blocked by [t-other]"},
		"an open blocker, by a status":       {blocked, "update t-own --status=closed", "is blocked by [t-other]"},
		"an open child":                      {changeRecord("t-other", func(r *testFakeBdRecord) { r.Parent = "t-own" }), "close t-own", "1 open child issue(s)"},
		"a pin":                              {changeRecord("t-own", func(r *testFakeBdRecord) { r.Pinned = true }), "close t-own", "issue is pinned"},
		"another name than the holder's":     {none, "--actor someone close t-own", "reclaim or use --force"},
		"two tickets and --continue":         {none, "close t-own t-other --continue", "--continue only works"},
		"two tickets and --suggest-next":     {none, "close t-own t-other --suggest-next", "--suggest-next only works"},
		"three reasons for two tickets":      {none, "close t-own t-other -r one -r two -r three", "got 3 close reasons for 2"},
		"a revision for two tickets":         {none, "done t-own t-other -r done --if-revision 1", "guards one issue only"},
		"a revision and --claim-next":        {none, "done t-own --if-revision 1 --claim-next", "does not support --continue"},
		"a reason and a file with one":       {none, "close t-own --reason done --reason-file why.txt", "cannot specify both"},
	} {
		for _, selected := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, --db %v", name, selected), func(t *testing.T) {
				state := heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet"))
				state.Beads["t-own"] = makeFakeWorkRecord("t-own", "in_progress", "worker", "")
				state.Beads["t-other"] = makeFakeWorkRecord("t-other", "open", "", "")
				tc.change(state.Beads)
				env := setupCommentNoticeCity(t, true, state)
				env.ownLedgerFile(t)
				t.Setenv("BD_TEST_ASSIGNEE_RULE", "1")
				var flags []string
				if selected {
					flags = []string{"--db", filepath.Join(env.cityDir, ".beads")}
				}
				code, stderr := env.bdAs(t, "sess-worker", "worker", append(flags, strings.Fields(tc.args)...)...)
				if code != 1 || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "not closed") {
					t.Errorf("exit = %d, stderr = %q; want bd's own refusal, with %q", code, stderr, tc.want)
				}
				if got := env.shownRecord(t, "t-own"); got != "" {
					t.Errorf("gc.comments_shown = %q after a close bd refused", got)
				}
			})
		}
	}
}

// TestCloseThatBdWouldPassIsStillGuarded has something open near the ticket that
// does not stop bd from closing it.
func TestCloseThatBdWouldPassIsStillGuarded(t *testing.T) {
	blocked := changeRecord("t-own", func(r *testFakeBdRecord) { r.BlockedBy = []string{"t-other"} })
	none := func(map[string]testFakeBdRecord) {}
	for name, tc := range map[string]struct {
		change func(map[string]testFakeBdRecord)
		args   string
	}{
		"a closed blocker": {func(beads map[string]testFakeBdRecord) {
			blocked(beads)
			changeRecord("t-other", func(r *testFakeBdRecord) { r.Status = "closed" })(beads)
		}, "close t-own"},
		"a parent with a blocker": {func(beads map[string]testFakeBdRecord) {
			changeRecord("t-own", func(r *testFakeBdRecord) { r.Parent = "t-parent" })(beads)
			parent := makeFakeWorkRecord("t-parent", "open", "", "")
			parent.BlockedBy = []string{"t-other"}
			beads["t-parent"] = parent
		}, "close t-own"},
		"a blocker closed in the same command":  {blocked, "close t-other t-own"},
		"a child closed in the same command":    {changeRecord("t-other", func(r *testFakeBdRecord) { r.Parent = "t-own" }), "close t-other t-own"},
		"a blocker, for a verb that ignores it": {blocked, "duplicate t-own --of t-other"},
		"another spelling of the holder's name": {changeRecord("t-own", func(r *testFakeBdRecord) { r.Assignee = "sess-worker" }), "--actor sess.worker close t-own"},
		"one reason for each of two":            {none, "close t-own t-other -r one -r two"},
		"--continue for one":                    {none, "close t-own --continue"},
	} {
		t.Run(name, func(t *testing.T) {
			state := heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet"))
			state.Beads["t-other"] = makeFakeWorkRecord("t-other", "open", "", "")
			tc.change(state.Beads)
			env := setupCommentNoticeCity(t, true, state)
			if code, stderr := env.bdAs(t, "sess-worker", "worker", strings.Fields(tc.args)...); code == 0 || !strings.Contains(stderr, "not seen yet") {
				t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", strings.Fields(tc.args)...); code != 0 {
				t.Errorf("second close = %d; stderr=%q", code, stderr)
			}
		})
	}
	t.Run("bd cannot say what is blocked", func(t *testing.T) {
		state := heldTicketState("t-own", commentBy("t-own", "c-1", "reviewer", "not seen yet"))
		state.Beads["t-other"] = makeFakeWorkRecord("t-other", "open", "", "")
		blocked(state.Beads)
		env := setupCommentNoticeCity(t, true, state)
		t.Setenv("BD_TEST_FAIL", "blocked")
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-own"); code == 0 || !strings.Contains(stderr, "could not check t-own") || env.shownRecord(t, "t-own") != "" {
			t.Errorf("close = %d, want a refusal that names the fault, and no record; stderr=%q", code, stderr)
		}
	})
}

// TestCloseUnderAMigrationFreezeIsBdsToRefuse names the city's own ledger in each
// way a close can.
func TestCloseUnderAMigrationFreezeIsBdsToRefuse(t *testing.T) {
	for name, tc := range map[string]struct {
		store string
		flags func(city string) []string
	}{
		"--database":        {"proxied", func(string) []string { return []string{"--database", "beads"} }},
		"--db with a name":  {"proxied", func(string) []string { return []string{"--db", "beads"} }},
		"--db with a path":  {"proxied", func(city string) []string { return []string{"--db", city + "/.beads"} }},
		"an embedded store": {"embedded", func(city string) []string { return []string{"--db", city + "/.beads"} }},
		"no flag":           {"proxied", func(string) []string { return nil }},
	} {
		for _, comments := range [][]testFakeComment{nil, {commentBy("t-here", "c-1", "reviewer", "not seen yet")}} {
			t.Run(fmt.Sprintf("%s, %d unseen", name, len(comments)), func(t *testing.T) {
				env := setupHandClaimedHere(t, comments...)
				t.Setenv("BD_TEST_STORE", tc.store)
				t.Setenv("BD_TEST_FROZEN", "1")
				code, stderr := env.bdAs(t, "sess-worker", "worker", append(tc.flags(env.cityDir), "close", "t-here")...)
				if code != 14 || !strings.Contains(stderr, "bd close is blocked by the freeze marker") || strings.Contains(stderr, "could not check") {
					t.Errorf("exit = %d, stderr = %q; want bd's own refusal and its 14", code, stderr)
				}
				if got := env.shownRecord(t, "t-here"); got != "" {
					t.Errorf("gc.comments_shown = %q after a close bd refused", got)
				}
			})
		}
	}
}

// TestCommentNoticeAndGuardUseTheCommandsOwnLedger keeps a ticket where only the
// command's own environment and database flags reach it.
func TestCommentNoticeAndGuardUseTheCommandsOwnLedger(t *testing.T) {
	check := func(t *testing.T, env *commentNoticeTestEnv, ledgerPath string, flags ...string) {
		t.Helper()
		with := func(args ...string) []string { return append(append([]string{}, flags...), args...) }
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", with("comments", "add", "t-there", "kept elsewhere")...); code != 0 || stderr != "" {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		if msgs := env.messageBeads(t); len(msgs) != 1 {
			t.Errorf("notices = %v, want 1", noticeTitles(msgs))
		}
		code, stderr := env.bdAs(t, "sess-worker", "worker", with("close", "t-there")...)
		if code == 0 || !strings.Contains(stderr, "kept elsewhere") {
			t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
		}
		if code, stderr := env.bdAs(t, "sess-worker", "worker", with("close", "t-there")...); code != 0 {
			t.Errorf("second close = %d; stderr=%q", code, stderr)
		}
		raw, err := os.ReadFile(ledgerPath)
		if err != nil {
			t.Fatal(err)
		}
		var st testFakeBdState
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		if got := st.Beads["t-there"]; got.Status != "closed" || got.Metadata["gc.comments_shown"] == "" {
			t.Errorf("the ticket in its own ledger = %+v, want closed, with the record of what was shown", got)
		}
	}
	sessionsOnly := func() testFakeBdState {
		st := heldTicketState("t-there")
		delete(st.Beads, "t-there")
		return st
	}
	ticketOnly := func() testFakeBdState {
		return testFakeBdState{Beads: map[string]testFakeBdRecord{"t-there": makeFakeWorkRecord("t-there", "in_progress", "worker", "sess-worker")}}
	}

	t.Run("a rig on a server of its own", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, sessionsOnly())
		rig := filepath.Join(t.TempDir(), "there")
		ledger := filepath.Join(rig, ".beads", "bd-state.json")
		writeFakeBdState(t, ledger, ticketOnly())
		if err := os.WriteFile(filepath.Join(rig, ".beads", "own-server-port"), []byte("43999"), 0o600); err != nil {
			t.Fatal(err)
		}
		tomlPath := filepath.Join(env.cityDir, "city.toml")
		toml, err := os.ReadFile(tomlPath)
		if err != nil {
			t.Fatal(err)
		}
		toml = append(toml, "\n[[rigs]]\nname = \"there\"\nprefix = \"t\"\ndolt_host = \"127.0.0.1\"\ndolt_port = \"43999\"\n"...)
		if err := os.WriteFile(tomlPath, toml, 0o644); err != nil {
			t.Fatal(err)
		}
		site := fmt.Sprintf("[[rig]]\nname = \"there\"\npath = %q\n", rig)
		if err := os.WriteFile(filepath.Join(env.cityDir, ".gc", "site.toml"), []byte(site), 0o644); err != nil {
			t.Fatal(err)
		}
		check(t, env, ledger, "--rig", "there")
	})
	t.Run("a database named with --db", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, sessionsOnly())
		ledger := filepath.Join(t.TempDir(), "other.json")
		writeFakeBdState(t, ledger, ticketOnly())
		check(t, env, ledger, "--db", ledger)
	})
	t.Run("a directory named with -C", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, sessionsOnly())
		dir := t.TempDir()
		ledger := filepath.Join(dir, ".beads", "bd-state.json")
		writeFakeBdState(t, ledger, ticketOnly())
		check(t, env, ledger, "-C", dir)
	})
}

// TestCommentsShownBelongToOneHolder hands a ticket on, and gives a comment the
// name of the session that has to see it.
func TestCommentsShownBelongToOneHolder(t *testing.T) {
	t.Run("the next holder sees what the last one wrote", func(t *testing.T) {
		state := heldTicketState("t-handed")
		state.Beads["sess-next"] = makeFakeSessionRecord("sess-next", "next", "worker", "active", "")
		env := setupCommentNoticeCity(t, true, state)
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "comments", "add", "t-handed", "left half done, read this"); code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		if code, stderr := env.bdAs(t, "sess-next", "next", "update", "t-handed", "--claim"); code != 0 {
			t.Fatalf("claim exit = %d; stderr=%q", code, stderr)
		}
		code, stderr := env.bdAs(t, "sess-next", "next", "close", "t-handed")
		if code == 0 || !strings.Contains(stderr, "left half done, read this") {
			t.Errorf("the next holder's first close = %d, want the last holder's comment; stderr=%q", code, stderr)
		}
		if code, stderr := env.bdAs(t, "sess-next", "next", "close", "t-handed"); code != 0 {
			t.Errorf("second close = %d; stderr=%q", code, stderr)
		}
	})
	t.Run("a comment under the holder's own name", func(t *testing.T) {
		for _, author := range []string{"worker", "sess-worker"} {
			env := setupCommentNoticeCity(t, true, heldTicketState("t-names", commentBy("t-names", "c-1", author, "written before the claim")))
			if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-names"); code == 0 || !strings.Contains(stderr, "written before the claim") {
				t.Errorf("first close past a comment by %q = %d, want it printed; stderr=%q", author, code, stderr)
			}
		}
	})
}

func TestCommentCloseGuardReadsACloseTheWayBdDoes(t *testing.T) {
	refused := map[string][]string{
		"the alias done":                 {"done", "t-spelled"},
		"done with a message":            {"done", "t-spelled", "all of it works"},
		"done with a word that is no ID": {"done", "t-spelled", "ok"},
		"done with -m":                   {"done", "t-spelled", "-m", "fixed"},
		"done with an empty message":     {"done", "t-ok1", "t-spelled", ""},
		"done with --comment":            {"done", "--comment", "--force", "t-spelled"},
		"done with --resolution":         {"done", "t-spelled", "--resolution=fixed"},
		"done with a short ID":           {"done", "spelled"},
		"duplicate":                      {"duplicate", "t-spelled", "--of", "t-other"},
		"supersede":                      {"supersede", "t-spelled", "--with", "t-other"},
		"force taken back":               {"close", "t-spelled", "--force", "--force=false"},
		"force taken back in short form": {"close", "t-spelled", "-f", "-f=false"},
	}
	for name, args := range refused {
		t.Run(name, func(t *testing.T) {
			state := heldTicketState("t-spelled", commentBy("t-spelled", "c-1", "reviewer", "not seen yet"))
			state.Beads["t-ok1"] = makeFakeWorkRecord("t-ok1", "open", "", "")
			state.Beads["t-ok2"] = makeFakeWorkRecord("t-ok2", "open", "", "")
			env := setupCommentNoticeCity(t, true, state)
			if code, stderr := env.bdAs(t, "sess-worker", "worker", args...); code == 0 || !strings.Contains(stderr, "not seen yet") {
				t.Errorf("%v = %d, want a refusal that prints the comment; stderr=%q", args, code, stderr)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", args...); code != 0 {
				t.Errorf("second %v = %d; stderr=%q", args, code, stderr)
			}
		})
	}
	for name, args := range map[string][]string{
		"force on close":         {"close", "t-spelled", "--force"},
		"force in a short group": {"close", "t-spelled", "-fr", "done with it"},
		"force on update":        {"update", "t-spelled", "--status=closed", "--force"},
	} {
		t.Run("the holder's own "+name, func(t *testing.T) {
			env := setupCommentNoticeCity(t, true, heldTicketState("t-spelled", commentBy("t-spelled", "c-1", "reviewer", "not seen yet")))
			if code, stderr := env.bdAs(t, "sess-worker", "worker", args...); code != 0 {
				t.Errorf("%v = %d, want it to pass; stderr=%q", args, code, stderr)
			}
		})
	}
	t.Run("a close that names no ticket", func(t *testing.T) {
		state := heldTicketState("t-spelled", commentBy("t-spelled", "c-1", "reviewer", "not seen yet"))
		state.LastTouched = "t-spelled"
		env := setupCommentNoticeCity(t, true, state)
		t.Setenv("BD_LAST_TOUCHED_FALLBACK", "1")
		code, stderr := env.bdAs(t, "sess-worker", "worker", "close")
		if code == 0 || env.loadState(t).Beads["t-spelled"].Status != "in_progress" {
			t.Errorf("close with no ID = %d and closed whatever was touched last; stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "no issue ID provided") {
			t.Errorf("stderr = %q, want bd's own request for an ID", stderr)
		}
	})
}

// TestCommentCloseGuardCoversAClassOwnedTicket closes a ticket a migration moved
// into the class binding. bd still adds comments to the copy it left behind.
func TestCommentCloseGuardCoversAClassOwnedTicket(t *testing.T) {
	setup := func(t *testing.T, copies map[string]testFakeBdRecord, comments map[string][]testFakeComment) (string, beads.Store) {
		t.Helper()
		cityPath, _ := foreignProviderCity(t)
		f, err := os.OpenFile(filepath.Join(cityPath, "city.toml"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("\n[dispatch]\nconfirm = \"on\"\n"); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		_, classStore := classResidentWorkShapedBead(t, cityPath, "gc-relic7", "a ticket the migration moved")
		status, assignee := "in_progress", "sess-class-worker"
		if err := classStore.Update("gc-relic7", beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
			t.Fatal(err)
		}
		binDir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(testFakeBdPythonScript), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFakeBdState(t, state, testFakeBdState{Beads: copies, Comments: comments})
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("BD_TEST_STATE", state)
		t.Setenv("GC_SESSION_ID", "sess-class-worker")
		return cityPath, classStore
	}
	run := func(cityPath string, args ...string) (int, string) {
		cfg, err := loadCityConfig(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code, handled := maybeRouteBdByIDWithConfig(cityPath, cfg, "", args, &stdout, &stderr)
		if !handled {
			return -1, stderr.String()
		}
		return code, stderr.String()
	}
	left := map[string]testFakeBdRecord{"gc-relic7": makeFakeWorkRecord("gc-relic7", "open", "", "")}
	for name, args := range map[string][]string{
		"close":                  {"close", "gc-relic7"},
		"update --status closed": {"update", "gc-relic7", "--status", "closed"},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, classStore := setup(t, left, map[string][]testFakeComment{"gc-relic7": {commentBy("gc-relic7", "c-1", "reviewer", "on the copy left behind")}})
			if code, stderr := run(cityPath, args...); code != 1 || !strings.Contains(stderr, "on the copy left behind") {
				t.Fatalf("first %s = %d, want a refusal that prints the comment; stderr=%q", name, code, stderr)
			}
			row, err := classStore.Get("gc-relic7")
			if err != nil || row.Status != "in_progress" || row.Metadata[beadmeta.CommentsShownMetadataKey] == "" {
				t.Fatalf("the class row = %+v (%v), want it open, with the record of what was shown", row, err)
			}
			if code, stderr := run(cityPath, args...); code != 0 {
				t.Fatalf("second %s = %d; stderr=%q", name, code, stderr)
			}
		})
	}
	t.Run("no copy left behind", func(t *testing.T) {
		cityPath, _ := setup(t, map[string]testFakeBdRecord{}, nil)
		if code, stderr := run(cityPath, "close", "gc-relic7"); code != 0 {
			t.Fatalf("close = %d; stderr=%q", code, stderr)
		}
	})
	t.Run("no copy, and two IDs that begin like it", func(t *testing.T) {
		cityPath, _ := setup(t, map[string]testFakeBdRecord{
			"gc-relic71": makeFakeWorkRecord("gc-relic71", "open", "", ""),
			"gc-relic72": makeFakeWorkRecord("gc-relic72", "open", "", ""),
		}, nil)
		if code, stderr := run(cityPath, "close", "gc-relic7"); code != 0 {
			t.Fatalf("close = %d; stderr=%q", code, stderr)
		}
	})
	t.Run("the work ledger is down", func(t *testing.T) {
		comments := map[string][]testFakeComment{"gc-relic7": {commentBy("gc-relic7", "c-1", "reviewer", "on the copy left behind")}}
		cityPath, _ := setup(t, left, comments)
		t.Setenv("BD_TEST_FAIL", "everything")
		if code, stderr := run(cityPath, "close", "gc-relic7"); code != 1 || !strings.Contains(stderr, "when the work ledger answers") {
			t.Errorf("the holder's close = %d, want a refusal that says what to wait for; stderr=%q", code, stderr)
		}
		t.Setenv("GC_SESSION_ID", "sess-somebody-else")
		if code, stderr := run(cityPath, "close", "gc-relic7"); code != 0 {
			t.Errorf("another session's close = %d, want it to pass without the ledger; stderr=%q", code, stderr)
		}
	})
	t.Run("an owed notice waits where the dispatch check looks", func(t *testing.T) {
		cityPath, classStore := setup(t, left, nil)
		cfg, err := loadCityConfig(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := workLedgerOfClassTicket(cityPath, cfg, "gc-relic7")
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := ledger.ticket("gc-relic7")
		if err != nil || !ticket.inProgress() {
			t.Fatalf("ticket = %+v (%v), want the class row", ticket.Bead, err)
		}
		_ = ticket.keepOwed("c-1", "sess-reviewer", errors.New("no mail"))
		copied, err := ledger.store.Get("gc-relic7")
		if err != nil || copied.Metadata[pendingCommentNoticeKey("c-1")] == "" {
			t.Errorf("the copy bd comments on = %+v (%v), want the owed notice", copied, err)
		}
		row, err := classStore.Get("gc-relic7")
		if err != nil || row.Metadata[pendingCommentNoticeKey("c-1")] != "" {
			t.Errorf("the class row = %+v (%v), want no owed notice", row, err)
		}

		if err := classStore.Close("gc-relic7"); err != nil {
			t.Fatal(err)
		}
		opts := dispatchScanOptions{CityPath: cityPath, Cfg: cfg}
		if err := sendPendingNoticesOf(opts, pendingCommentTicket{target: bdCityScopeTarget(cityPath, cfg), bead: copied}, t.Output()); err != nil {
			t.Fatal(err)
		}
		if copied, err = ledger.store.Get("gc-relic7"); err != nil || copied.Metadata[pendingCommentNoticeKey("c-1")] != "" {
			t.Errorf("the copy after the ticket closed = %+v (%v), want nothing owed", copied, err)
		}
	})
}

// classOwnedCloseCity is a city whose class binding holds gc-relic7, in progress
// with sess-class-worker, and whose work ledger has the copy a migration left
// behind, with one comment. Its config imports a pack through the machine's pack
// cache.
func classOwnedCloseCity(t *testing.T, confirm string) (cityPath string, cfg *config.City, classStore beads.Store) {
	t.Helper()
	cityPath, _ = foreignProviderCity(t)
	source, ok := builtinpacks.Source("core")
	if !ok {
		t.Fatal("no bundled source for the core pack")
	}
	config.ResetRemoteCacheValidationCache()
	t.Cleanup(config.ResetRemoteCacheValidationCache)
	t.Setenv("GC_HOME", filepath.Join(t.TempDir(), "gchome"))
	appendToFile(t, filepath.Join(cityPath, "city.toml"), fmt.Sprintf("\n[imports.core]\nsource = %q\n\n[dispatch]\nconfirm = %q\n", source, confirm))
	_, classStore = classResidentWorkShapedBead(t, cityPath, "gc-relic7", "a ticket the migration moved")
	status, assignee := "in_progress", "sess-class-worker"
	if err := classStore.Update("gc-relic7", beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
		t.Fatal(err)
	}
	binDir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(testFakeBdPythonScript), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeBdState(t, state, testFakeBdState{
		Beads:    map[string]testFakeBdRecord{"gc-relic7": makeFakeWorkRecord("gc-relic7", "open", "", "")},
		Comments: map[string][]testFakeComment{"gc-relic7": {commentBy("gc-relic7", "c-1", "reviewer", "on the copy left behind")}},
	})
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_TEST_STATE", state)
	t.Setenv("GC_SESSION_ID", "sess-class-worker")
	cfg, err := loadCityConfig(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	return cityPath, cfg, classStore
}

// TestClassDoorGuardUsesTheConfigItWasGiven closes a class-owned ticket while
// another gc holds the pack cache, as an import does for its whole download.
func TestClassDoorGuardUsesTheConfigItWasGiven(t *testing.T) {
	cityPath, cfg, classStore := classOwnedCloseCity(t, "on")
	cacheRoot := filepath.Join(os.Getenv("GC_HOME"), "cache", "repos")
	if err := os.RemoveAll(cacheRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	config.ResetRemoteCacheValidationCache()
	release := holdExclusiveRepoCacheLock(t, cacheRoot)
	if _, err := loadCityConfigAdvisory(cityPath); !errors.Is(err, config.ErrRepoCacheBusy) {
		t.Fatalf("a second load of the config = %v, want the pack cache busy: the test would prove nothing", err)
	}

	type answer struct {
		code    int
		handled bool
		stderr  string
	}
	done := make(chan answer, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code, handled := maybeRouteBdByIDWithConfig(cityPath, cfg, "", []string{"close", "gc-relic7"}, &stdout, &stderr)
		done <- answer{code, handled, stderr.String()}
	}()
	var got answer
	select {
	case got = <-done:
	case <-time.After(20 * time.Second):
		release()
		<-done
		t.Fatal("the close waited for the pack cache")
	}
	if !got.handled || got.code != 1 || !strings.Contains(got.stderr, "on the copy left behind") {
		t.Errorf("close = %d (handled %v), want a refusal that prints the comment; stderr=%q", got.code, got.handled, got.stderr)
	}
	if row, err := classStore.Get("gc-relic7"); err != nil || row.Status != "in_progress" {
		t.Errorf("the class row = %+v (%v), want it open", row, err)
	}
}

// TestCommentCloseGuardRefusesWhatItCannotCheck fails the guard's own read and
// its own write.
func TestCommentCloseGuardRefusesWhatItCannotCheck(t *testing.T) {
	t.Run("the comments cannot be read", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-check", commentBy("t-check", "c-1", "reviewer", "not seen yet")))
		t.Setenv("BD_TEST_FAIL", "read-comments")
		code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-check")
		if code == 0 || !strings.Contains(stderr, "could not check t-check") || !strings.Contains(stderr, "--force") {
			t.Errorf("close = %d, want a refusal that names the fault and the way past it; stderr=%q", code, stderr)
		}
		t.Setenv("BD_TEST_FAIL", "")
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-check"); code == 0 || !strings.Contains(stderr, "not seen yet") {
			t.Errorf("close once bd answers again = %d, want the comment; stderr=%q", code, stderr)
		}
	})
	t.Run("a lane is never locked", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-check", commentBy("t-check", "c-1", "reviewer", "not seen yet")))
		t.Setenv("BD_TEST_FAIL", "read-comments")
		if code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-check", "--force"); code != 0 {
			t.Errorf("forced close = %d; stderr=%q", code, stderr)
		}
	})
	t.Run("what was shown cannot be recorded", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-check", commentBy("t-check", "c-1", "reviewer", "not seen yet")))
		t.Setenv("BD_TEST_FAIL", "record-shown")
		code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-check")
		if code == 0 || env.loadState(t).Beads["t-check"].Status != "in_progress" {
			t.Errorf("the ticket was closed after %q was printed", stderr)
		}
		if !strings.Contains(stderr, "not seen yet") || !strings.Contains(stderr, "could not record") {
			t.Errorf("stderr = %q, want the comment and the fault", stderr)
		}
	})
	t.Run("another session's close needs no check", func(t *testing.T) {
		env := setupCommentNoticeCity(t, true, heldTicketState("t-check", commentBy("t-check", "c-1", "reviewer", "not seen yet")))
		t.Setenv("BD_TEST_FAIL", "read-comments")
		if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "close", "t-check"); code != 0 {
			t.Errorf("close by a session that does not hold it = %d; stderr=%q", code, stderr)
		}
	})
}

func TestCommentRefusalPrintsNoTerminalControls(t *testing.T) {
	text := "first \x1b[31mred\x1b[0m line\nsecond\tline \x9b2J\r\nthird \u202eline"
	env := setupCommentNoticeCity(t, true, heldTicketState("t-esc", commentBy("t-esc", "c-1", "rev\x1b]0;title\x07iewer", text)))
	code, stderr := env.bdAs(t, "sess-worker", "worker", "close", "t-esc")
	if code == 0 {
		t.Fatal("the first close passed")
	}
	if i := strings.IndexFunc(stderr, func(r rune) bool {
		return r != '\n' && r != '\t' && (r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x202e)
	}); i >= 0 {
		t.Errorf("a control character reached the terminal at byte %d: %q", i, stderr)
	}
	for _, want := range []string{`first \x1b[31mred\x1b[0m line` + "\n", "second\tline", "third", `rev\x1b]0;title\aiewer`} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lost %q: %q", want, stderr)
		}
	}
}

func TestLiveTicketHolders(t *testing.T) {
	store := beads.NewMemStore()
	add := func(alias, state string) string {
		t.Helper()
		b, err := store.Create(beads.Bead{
			Title: alias, Type: session.BeadType, Labels: []string{session.LabelSession},
			Metadata: map[string]string{"alias": alias, "state": state, "session_name": "run-" + alias + "-" + state},
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.ID
	}
	first, second, gone := add("twin", "active"), add("twin", "awake"), add("gone", "closed")
	renamed, successor := add("renamed", "active"), add("lead", "active")
	if err := store.SetMetadata(renamed, "alias_history", "lead,solo"); err != nil {
		t.Fatal(err)
	}
	front := sessionFrontDoor(store)
	for name, tc := range map[string]struct {
		assignee, claimed string
		want              []string
	}{
		"nobody":                             {"", first, nil},
		"by ID":                              {second, first, []string{second}},
		"by runtime name":                    {"run-twin-active", "", []string{first}},
		"by a name of two, claim recorded":   {"twin", second, []string{second}},
		"by a name of two, no claim":         {"twin", "", []string{first, second}},
		"an ended session":                   {"gone", gone, nil},
		"by a name another session has now":  {"lead", "", []string{successor}},
		"by a name nobody has any more":      {"solo", "", []string{renamed}},
		"a person, whatever was claimed ago": {"somebody", first, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ticket := beads.Bead{ID: "t", Assignee: tc.assignee, Metadata: map[string]string{beadmeta.SessionIDMetadataKey: tc.claimed}}
			holders, err := liveTicketHolders(front, ticket)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, h := range holders {
				got[h.ID] = true
			}
			if len(got) != len(tc.want) {
				t.Fatalf("holders = %v, want %v", got, tc.want)
			}
			for _, id := range tc.want {
				if !got[id] {
					t.Errorf("holders = %v, want %v", got, tc.want)
				}
			}
		})
	}
}
