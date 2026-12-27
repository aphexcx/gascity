package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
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

// setupSharedRig makes two cities that work on one rig with a ledger of its own,
// and in that ledger ticket. The shell is near's.
func setupSharedRig(t *testing.T, ticket testFakeBdRecord) (near, far, rig *commentNoticeTestEnv) {
	t.Helper()
	state := heldTicketState(ticket.ID)
	delete(state.Beads, ticket.ID)
	far = setupCommentNoticeCity(t, true, state)
	far.ownLedgerFile(t)
	near = setupSecondCity(t, far)
	rig = &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "shared")}
	rig.statePath = filepath.Join(rig.cityDir, ".beads", "bd-state.json")
	writeFakeBdState(t, rig.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{ticket.ID: ticket}})
	far.bindRig(t, rig.cityDir)
	near.bindRig(t, rig.cityDir)
	return near, far, rig
}

// setIdentity gives a city a name of its own for owner labels.
func (e *commentNoticeTestEnv) setIdentity(t *testing.T, identity string) {
	t.Helper()
	appendToFile(t, filepath.Join(e.cityDir, "city.toml"), fmt.Sprintf("\n[federation]\nidentity = %q\n", identity))
}

// routeTo sends what a city's own ledger lacks, tickets named t-* and sessions
// named sess-*, to the ledger below dir, the way bd's prefix routes do.
func (e *commentNoticeTestEnv) routeTo(t *testing.T, dir string) {
	t.Helper()
	path, err := filepath.Rel(e.cityDir, dir)
	if err != nil {
		t.Fatal(err)
	}
	appendToFile(t, filepath.Join(e.cityDir, ".beads", "routes.jsonl"), routeLine("t-", path)+routeLine("sess-", path))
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
		near, far, rig := setupSharedRig(t, ticket)
		return cities{near: near, far: far, ledger: rig, flags: []string{"--rig", "shared"}}
	}
	held := makeFakeWorkRecord("t-far", "in_progress", "worker", "sess-worker")
	byHand := makeFakeWorkRecord("t-far", "in_progress", "worker", "") // bd's own claim records no session
	labeled := makeFakeWorkRecord("t-far", "in_progress", "worker", "")
	labeled.Labels = []string{"owner:far"}
	nowhere := func(*testing.T, cities) {}
	// A session of near claimed the labeled ticket once and gave it back: the
	// claim still names it, and near still has its record.
	givenBack := makeFakeWorkRecord("t-far", "in_progress", "worker", "sess-near-former")
	givenBack.Labels = labeled.Labels
	stale := makeFakeWorkRecord("t-far", "in_progress", "worker", "sess-near-former")
	slung := claimedElsewhere("worker", "owner:near", "handoff:far") // near's own, handed to far
	named := func(t *testing.T, c cities) { c.near.setIdentity(t, "near") }
	formerHere := func(t *testing.T, c cities) {
		state := c.near.loadState(t)
		state.Beads["sess-near-former"] = makeFakeSessionRecord("sess-near-former", "former", "worker", "active", "")
		writeFakeBdState(t, c.near.statePath, state)
	}

	for name, tc := range map[string]struct {
		cities func(*testing.T, testFakeBdRecord) cities
		ticket testFakeBdRecord
		before func(*testing.T, cities)
		caller string
	}{
		"with -C":                                   {overThere, held, nowhere, "sess-near-caller"},
		"on a rig both cities share":                {sharedRig, held, nowhere, "sess-near-caller"},
		"by this city's session of that name":       {overThere, held, nowhere, "sess-near-worker"},
		"on a shared rig, by that session":          {sharedRig, held, nowhere, "sess-near-worker"},
		"with -C, and no session on the claim":      {overThere, byHand, nowhere, "sess-near-caller"},
		"with -C, once claimed here":                {overThere, stale, formerHere, "sess-near-caller"},
		"with an owner label, city without name":    {sharedRig, labeled, nowhere, "sess-near-caller"},
		"with an owner label, once claimed here":    {sharedRig, givenBack, formerHere, "sess-near-caller"},
		"once claimed here, by the namesake":        {sharedRig, givenBack, formerHere, "sess-near-worker"},
		"handed to the other city":                  {sharedRig, slung, named, "sess-near-caller"},
		"handed to the other city, by the namesake": {sharedRig, slung, named, "sess-near-worker"},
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
			requireCommentToldNobody(t, c.near, c.far, c.ledger, stderr)
		})
	}
}

// requireCommentToldNobody checks a comment from near on far's ticket t-far, in
// ledger: it is saved, no session of either city hears of it, nothing marks the
// ticket, and the commenter reads that the ticket may be another city's.
func requireCommentToldNobody(t *testing.T, near, far, ledger *commentNoticeTestEnv, stderr string) {
	t.Helper()
	if got := len(ledger.loadState(t).Comments["t-far"]); got != 1 {
		t.Fatalf("comments saved on the ticket = %d, want 1", got)
	}
	for city, env := range map[string]*commentNoticeTestEnv{"the commenter's": near, "the ticket's": far} {
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Errorf("notices in %s city = %+v, want none", city, msgs)
		}
		if evts := env.eventsOfType(t, events.BeadCommented); len(evts) != 0 {
			t.Errorf("bead.commented events in %s city = %+v, want none", city, evts)
		}
	}
	if len(far.notifyCalls) != 0 {
		t.Errorf("asked to wake %+v, want nobody", far.notifyCalls)
	}
	for key := range ledger.loadState(t).Beads["t-far"].Metadata {
		if strings.HasPrefix(key, "gc.comment") {
			t.Errorf("the ticket was marked with %s", key)
		}
	}
	if !strings.Contains(stderr, "t-far") || !strings.Contains(stderr, "another city") {
		t.Errorf("stderr = %q, want it to say that the ticket is another city's", stderr)
	}
}

// setupHandClaimedElsewhere makes two cities with a live session "worker" each,
// and far's ticket t-far, claimed by hand under that name: neither its claim nor
// a label says whose it is. The shell is near's.
func setupHandClaimedElsewhere(t *testing.T, comments ...testFakeComment) (near, far *commentNoticeTestEnv) {
	t.Helper()
	state := heldTicketState("t-far", comments...)
	state.Beads["t-far"] = makeFakeWorkRecord("t-far", "in_progress", "worker", "")
	far = setupCommentNoticeCity(t, true, state)
	far.ownLedgerFile(t)
	return setupSecondCity(t, far), far
}

// setupCopiedLedger makes the two cities of setupHandClaimedElsewhere, a prefix
// route from near's ledger to far's, and in a rig of near a copy of far's ticket:
// the same ID, title and creation time. Each change is made to the copy alone.
func setupCopiedLedger(t *testing.T, changes ...func(*testFakeBdRecord)) (near, far, rig *commentNoticeTestEnv) {
	t.Helper()
	near, far = setupHandClaimedElsewhere(t)
	near.routeTo(t, far.cityDir)
	copied := far.loadState(t).Beads["t-far"]
	for _, change := range changes {
		change(&copied)
	}
	rig = &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "own")}
	rig.statePath = filepath.Join(rig.cityDir, ".beads", "bd-state.json")
	writeFakeBdState(t, rig.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{"t-far": copied}})
	near.bindRig(t, rig.cityDir)
	return near, far, rig
}

// TestCommentCityIsReadPastTheCommentsOwnFlags names the other city's ledger
// behind a flag that only a comment has.
func TestCommentCityIsReadPastTheCommentsOwnFlags(t *testing.T) {
	file := filepath.Join(t.TempDir(), "comment.md")
	if err := os.WriteFile(file, []byte("for the holder only"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]struct{ own, text []string }{
		"--author": {[]string{"--author", "reviewer"}, []string{"for the holder only"}},
		"-a":       {[]string{"-a", "reviewer"}, []string{"for the holder only"}},
		"-f":       {[]string{"-f", file}, nil},
		"--file":   {[]string{"--file", file}, nil},
	} {
		for caller, session := range map[string]string{
			"another session of this city":    "sess-near-caller",
			"this city's session of the name": "sess-near-worker",
		} {
			t.Run(name+", by "+caller, func(t *testing.T) {
				near, far := setupHandClaimedElsewhere(t)
				argv := slices.Concat([]string{"comments", "add", "t-far"}, args.own, []string{"-C", far.cityDir}, args.text)
				code, stderr := near.bdAs(t, session, "somebody", argv...)
				if code != 0 {
					t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
				}
				requireCommentToldNobody(t, near, far, far, stderr)
			})
		}
	}
}

// TestCloseCityIsReadPastTheClosesOwnFlags does the same with the closes gc hands
// on with flags bd accepts and its help does not print.
func TestCloseCityIsReadPastTheClosesOwnFlags(t *testing.T) {
	for _, closing := range []string{"done t-far --comment did", "done t-far --message did", "done t-far -m did", "done t-far --resolution did", "duplicate t-far --of t-other", "supersede t-far --with t-other"} {
		t.Run(closing, func(t *testing.T) {
			near, far := setupHandClaimedElsewhere(t, commentBy("t-far", "c-1", "reviewer", "for the holder only"))
			code, stderr := near.bdAs(t, "sess-near-worker", "worker", append(strings.Fields(closing), "-C", far.cityDir)...)
			if code != 0 {
				t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
			}
			if got := far.shownRecord(t, "t-far"); got != "" {
				t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
			}
		})
	}
}

// TestCommentThroughAFlagForTheCitysOwnLedger reaches a ticket claimed without
// gc's hook through each flag that can name the ledger it is in anyway.
func TestCommentThroughAFlagForTheCitysOwnLedger(t *testing.T) {
	beadsDir := func(env *commentNoticeTestEnv) string { return filepath.Join(env.cityDir, ".beads") }
	elsewhere := t.TempDir()
	if err := os.Mkdir(filepath.Join(elsewhere, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		store    string
		envelope string
		flags    func(*commentNoticeTestEnv) []string
	}{
		"--db with its path":                  {"embedded", "", func(e *commentNoticeTestEnv) []string { return []string{"--db", beadsDir(e)} }},
		"--db= with its path":                 {"embedded", "", func(e *commentNoticeTestEnv) []string { return []string{"--db=" + beadsDir(e)} }},
		"--db with its path, proxied":         {"proxied", "", func(e *commentNoticeTestEnv) []string { return []string{"--db", beadsDir(e)} }},
		"--db with its name":                  {"proxied", "", func(*commentNoticeTestEnv) []string { return []string{"--db", "beads"} }},
		"--database":                          {"proxied", "", func(*commentNoticeTestEnv) []string { return []string{"--database", "beads"} }},
		"--database in capitals":              {"proxied", "", func(*commentNoticeTestEnv) []string { return []string{"--database", "BEADS"} }},
		"-C and --database":                   {"proxied", "", func(e *commentNoticeTestEnv) []string { return []string{"-C", e.cityDir, "--database", "beads"} }},
		"--db after -C elsewhere":             {"embedded", "", func(e *commentNoticeTestEnv) []string { return []string{"-C", elsewhere, "--db", beadsDir(e)} }},
		"--db before -C elsewhere":            {"embedded", "", func(e *commentNoticeTestEnv) []string { return []string{"--db", beadsDir(e), "-C", elsewhere} }},
		"--db with a relative path":           {"embedded", "", func(*commentNoticeTestEnv) []string { return []string{"--db", ".beads"} }},
		"--db with a relative path, proxied":  {"proxied", "", func(*commentNoticeTestEnv) []string { return []string{"--db", ".beads"} }},
		"--db with a relative data directory": {"embedded", "", func(*commentNoticeTestEnv) []string { return []string{"--db=.beads/embeddeddolt"} }},
		"a relative --db, -C elsewhere":       {"embedded", "", func(*commentNoticeTestEnv) []string { return []string{"-C", elsewhere, "--db", ".beads"} }},
		"-C, answers in an envelope":          {"embedded", "1", func(e *commentNoticeTestEnv) []string { return []string{"-C", e.cityDir} }},
		"--database, answers in envelope":     {"proxied", "1", func(*commentNoticeTestEnv) []string { return []string{"--database", "beads"} }},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupHandClaimedHere(t)
			t.Setenv("BD_TEST_STORE", tc.store)
			t.Setenv("BD_JSON_ENVELOPE", tc.envelope)
			with := func(args ...string) []string { return append(tc.flags(env), args...) }
			if code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", with("comments", "add", "t-here", "for you")...); code != 0 || stderr != "" {
				t.Errorf("comment exit = %d; stderr=%q", code, stderr)
			}
			if msgs := env.messageBeads(t); len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
				t.Errorf("notices = %+v, want one to sess-worker", msgs)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", with("close", "t-here")...); code == 0 || !strings.Contains(stderr, "for you") {
				t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", with("close", "t-here")...); code != 0 {
				t.Errorf("second close = %d; stderr=%q", code, stderr)
			}
		})
	}
}

// setupHandClaimedHere makes one city with a ledger of its own, and in it t-here,
// claimed by hand by the session sess-worker.
func setupHandClaimedHere(t *testing.T, comments ...testFakeComment) *commentNoticeTestEnv {
	t.Helper()
	state := heldTicketState("t-here", comments...)
	state.Beads["t-here"] = makeFakeWorkRecord("t-here", "in_progress", "worker", "")
	env := setupCommentNoticeCity(t, true, state)
	env.ownLedgerFile(t)
	return env
}

// TestCommentThroughAFlagForAnotherLedger names, with bd's database flags, a
// ledger that is not this city's. For a database given only by its name bd's own
// diagnostics still answer with this city's.
func TestCommentThroughAFlagForAnotherLedger(t *testing.T) {
	for name, tc := range map[string]struct {
		store string
		named string // the database beside near's own, "" for far's ledger
		flags func(near, far string) []string
	}{
		"--db with a path":          {"embedded", "", func(_, far string) []string { return []string{"--db", far + "/.beads"} }},
		"--db with a path, proxied": {"proxied", "", func(_, far string) []string { return []string{"--db", far + "/.beads"} }},
		"--db after this city's -C": {"embedded", "", func(near, far string) []string { return []string{"-C", near, "--db", far + "/.beads"} }},
		"--db before it":            {"embedded", "", func(near, far string) []string { return []string{"--db", far + "/.beads", "-C", near} }},
		"--db with a name":          {"proxied", "elsewhere", func(_, _ string) []string { return []string{"--db", "elsewhere"} }},
		"--database":                {"proxied", "elsewhere", func(_, _ string) []string { return []string{"--database", "elsewhere"} }},
		"--global":                  {"shared", "beads_global", func(_, _ string) []string { return []string{"--global"} }},
	} {
		for _, caller := range []string{"sess-near-caller", "sess-near-worker"} {
			t.Run(name+", by "+caller, func(t *testing.T) {
				near, far := setupHandClaimedElsewhere(t)
				t.Setenv("BD_TEST_STORE", tc.store)
				ledger := far
				if tc.named != "" {
					ledger = &commentNoticeTestEnv{statePath: filepath.Join(near.cityDir, ".beads", "bd-state-"+tc.named+".json")}
					writeFakeBdState(t, ledger.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{"t-far": far.loadState(t).Beads["t-far"]}})
				}
				with := func(args ...string) []string { return append(tc.flags(near.cityDir, far.cityDir), args...) }
				code, stderr := near.bdAs(t, caller, "somebody", with("comments", "add", "t-far", "for the holder only")...)
				if code != 0 {
					t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
				}
				requireCommentToldNobody(t, near, far, ledger, stderr)
				if code, stderr := near.bdAs(t, caller, "worker", with("close", "t-far")...); code != 0 {
					t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
				}
				if got := ledger.shownRecord(t, "t-far"); got != "" {
					t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
				}
			})
		}
	}
}

// TestCommentOnATicketAPrefixRouteLeadsTo comments on a ticket that only the
// other city's ledger has. bd finds it from near's own by near's prefix route.
func TestCommentOnATicketAPrefixRouteLeadsTo(t *testing.T) {
	for name, flags := range map[string]func(near string) []string{
		"--db with this city's path": func(near string) []string { return []string{"--db", near + "/.beads"} },
		"-C on this city":            func(near string) []string { return []string{"-C", near} },
		"no flag":                    func(string) []string { return nil },
	} {
		for run, tc := range map[string]struct{ caller, claimed string }{
			"by the reviewer":                         {"sess-near-caller", ""},
			"by the session of the name":              {"sess-near-worker", ""},
			"claimed with a session":                  {"sess-near-caller", "sess-worker"},
			"claimed with a session, by the namesake": {"sess-near-worker", "sess-worker"},
		} {
			caller := tc.caller
			t.Run(name+", "+run, func(t *testing.T) {
				near, far := setupHandClaimedElsewhere(t)
				near.routeTo(t, far.cityDir)
				if tc.claimed != "" {
					state := far.loadState(t)
					state.Beads["t-far"].Metadata[beadmeta.SessionIDMetadataKey] = tc.claimed
					writeFakeBdState(t, far.statePath, state)
				}
				with := func(args ...string) []string { return append(flags(near.cityDir), args...) }
				code, stderr := near.bdAs(t, caller, "somebody", with("comments", "add", "t-far", "for the holder only")...)
				if code != 0 {
					t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
				}
				requireCommentToldNobody(t, near, far, far, stderr)
				if code, stderr := near.bdAs(t, caller, "worker", with("close", "t-far")...); code != 0 {
					t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
				}
				if got := far.shownRecord(t, "t-far"); got != "" {
					t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
				}
			})
		}
	}
	t.Run("a rig of this city has another ticket of that ID", func(t *testing.T) {
		near, far := setupHandClaimedElsewhere(t)
		near.routeTo(t, far.cityDir)
		rig := filepath.Join(t.TempDir(), "own")
		own := makeFakeWorkRecord("t-far", "in_progress", "worker", "")
		own.Title = "another piece of work"
		writeFakeBdState(t, filepath.Join(rig, ".beads", "bd-state.json"), testFakeBdState{Beads: map[string]testFakeBdRecord{"t-far": own}})
		near.bindRig(t, rig)
		_, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only")
		requireCommentToldNobody(t, near, far, far, stderr)
	})
	for name, flags := range map[string][]string{"--city and a relative --db": {"--db", ".beads"}, "--city": nil} {
		for run, caller := range map[string]string{"by the reviewer": "sess-near-caller", "by the session of the name": "sess-near-worker"} {
			t.Run("a rig of this city has a copy of it, "+name+", "+run, func(t *testing.T) {
				near, far, rig := setupCopiedLedger(t)
				with := func(args ...string) []string {
					return slices.Concat([]string{"--city", near.cityDir}, flags, args)
				}
				code, stderr := near.bdAs(t, caller, "somebody", with("comments", "add", "t-far", "for the holder only")...)
				if code != 0 {
					t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
				}
				requireCommentToldNobody(t, near, far, far, stderr)
				if code, stderr := near.bdAs(t, "sess-near-worker", "worker", with("close", "t-far")...); code != 0 {
					t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
				}
				if got := far.shownRecord(t, "t-far"); got != "" {
					t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
				}
				if got := rig.loadState(t).Beads["t-far"]; got.Status != "in_progress" || rig.shownRecord(t, "t-far") != "" {
					t.Errorf("the copy in this city's rig = %+v, want it untouched", got)
				}
			})
		}
	}
	t.Run("bd cannot say where it lies", func(t *testing.T) {
		near, far := setupHandClaimedElsewhere(t)
		near.routeTo(t, far.cityDir)
		t.Setenv("BD_TEST_FAIL", "list-ids")
		code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--db", near.cityDir+"/.beads", "comments", "add", "t-far", "for the holder only")
		if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "gc tries again") {
			t.Errorf("comment exit = %d, stderr = %q; want the fault, and that gc tries again", code, stderr)
		}
		if msgs := near.messageBeads(t); len(msgs) != 0 {
			t.Errorf("notices = %+v, want none while it is not known whose ticket it is", msgs)
		}
		if code, stderr := near.bdAs(t, "sess-near-worker", "worker", "--db", near.cityDir+"/.beads", "close", "t-far"); code == 0 || !strings.Contains(stderr, "could not check t-far") {
			t.Errorf("close = %d, want a refusal that names the fault; stderr=%q", code, stderr)
		}
	})
}

// TestCommentOnAnOwnRigsTicketAPrefixRouteLeadsTo reaches a ticket in a rig of the
// city from the city's own ledger, by a route to that rig.
func TestCommentOnAnOwnRigsTicketAPrefixRouteLeadsTo(t *testing.T) {
	for name, flags := range map[string]func(city string) []string{
		"--city":                func(city string) []string { return []string{"--city", city} },
		"--db, the city's path": func(city string) []string { return []string{"--city", city, "--db", city + "/.beads"} },
	} {
		t.Run(name, func(t *testing.T) {
			env := setupOwnRigByRoute(t)
			with := func(args ...string) []string { return append(flags(env.cityDir), args...) }
			code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", with("comments", "add", "t-rig", "for you")...)
			if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
				t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-worker", code, stderr, msgs)
			}
			if len(env.notifyCalls) != 1 || env.notifyCalls[0].recipient != "worker" {
				t.Errorf("asked to wake %+v, want the holder", env.notifyCalls)
			}
			if code, stderr := env.bdAs(t, "sess-worker", "worker", with("close", "t-rig")...); code == 0 || !strings.Contains(stderr, "for you") {
				t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
			}
		})
	}
}

// TestCommentWhileAnOwnStoreCannotSayWhatItIs follows the same route while bd does not
// say what the rig's database is: the ticket can be this city's or not.
func TestCommentWhileAnOwnStoreCannotSayWhatItIs(t *testing.T) {
	env := setupOwnRigByRoute(t)
	t.Setenv("BD_TEST_FAIL", "dolt-show in own")
	code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "--city", env.cityDir, "--db", env.cityDir+"/.beads", "comments", "add", "t-rig", "for you")
	if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "injected failure") || !strings.Contains(stderr, "gc tries again") {
		t.Errorf("comment exit = %d, stderr = %q; want the fault, and that gc tries again", code, stderr)
	}
	if msgs := env.messageBeads(t); len(msgs) != 0 || len(env.notifyCalls) != 0 {
		t.Errorf("notices = %+v, wakes = %+v; want none while it is not known whose ticket it is", msgs, env.notifyCalls)
	}
}

// TestCommentWhileItIsUnknownWhichStoreAnswered comments on a ticket a route leads
// to, with a copy of it in a rig of this city, while bd does not say what tells
// the two stores apart.
func TestCommentWhileItIsUnknownWhichStoreAnswered(t *testing.T) {
	for name, fault := range map[string]func(near, far *commentNoticeTestEnv) (failing, said string){
		"bd names no store": func(_, _ *commentNoticeTestEnv) (string, string) {
			return "where", "injected failure: where"
		},
		"bd names no route": func(_, _ *commentNoticeTestEnv) (string, string) {
			return "route", "bd named 0 prefix routes to it"
		},
		"bd does not say what the database there is": func(_, far *commentNoticeTestEnv) (string, string) {
			failing := "dolt-show in " + filepath.Base(far.cityDir)
			return failing, "injected failure: " + failing
		},
	} {
		for run, caller := range map[string]string{"by the reviewer": "sess-near-caller", "by the session of the name": "sess-near-worker"} {
			t.Run(name+", "+run, func(t *testing.T) {
				near, far, _ := setupCopiedLedger(t)
				failing, said := fault(near, far)
				t.Setenv("BD_TEST_FAIL", failing)
				code, stderr := near.bdAs(t, caller, "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only")
				if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, said) || !strings.Contains(stderr, "gc tries again") {
					t.Errorf("comment exit = %d, stderr = %q; want the fault, and that gc tries again", code, stderr)
				}
				if msgs := near.messageBeads(t); len(msgs) != 0 || len(far.notifyCalls) != 0 {
					t.Errorf("notices = %+v, wakes = %+v; want none while it is not known whose ticket it is", msgs, far.notifyCalls)
				}
				if got := far.shownRecord(t, "t-far"); got != "" {
					t.Errorf("gc.comments_shown = %q, want none while it is not known whose ticket it is", got)
				}
				if code, stderr := near.bdAs(t, "sess-near-worker", "worker", "--city", near.cityDir, "close", "t-far"); code == 0 || !strings.Contains(stderr, "could not check t-far") {
					t.Errorf("close = %d, want a refusal that names the fault; stderr=%q", code, stderr)
				}
			})
		}
	}
}

// TestCommentOnATicketARouteLeadsToOnAServer follows a route between stores whose
// databases are on servers. There a .beads directory does not say by itself which
// database it stands for.
func TestCommentOnATicketARouteLeadsToOnAServer(t *testing.T) {
	onPort := func(t *testing.T, env *commentNoticeTestEnv, port string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(env.cityDir, ".beads", "dolt-server.port"), []byte(port), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("another city's server", func(t *testing.T) {
		near, far, rig := setupCopiedLedger(t)
		t.Setenv("BD_TEST_STORE", "shared")
		onPort(t, near, "4001")
		onPort(t, rig, "4001")
		onPort(t, far, "4002")
		_, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only")
		requireCommentToldNobody(t, near, far, far, stderr)
	})
	t.Run("one database behind two directories", func(t *testing.T) {
		near, far, _ := setupCopiedLedger(t)
		t.Setenv("BD_TEST_STORE", "shared")
		_, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only")
		if strings.Contains(stderr, "another city") || !strings.Contains(stderr, `both use a database "beads" on port 3307`) || !strings.Contains(stderr, "gc tries again") {
			t.Errorf("stderr = %q; want what leaves it open, and that gc tries again", stderr)
		}
		if msgs := near.messageBeads(t); len(msgs) != 0 || len(far.notifyCalls) != 0 {
			t.Errorf("notices = %+v, wakes = %+v; want none while it is not known whose ticket it is", msgs, far.notifyCalls)
		}
	})
	t.Run("a rig of this city", func(t *testing.T) {
		env := setupOwnRigByRoute(t)
		t.Setenv("BD_TEST_STORE", "shared")
		code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "--city", env.cityDir, "comments", "add", "t-rig", "for you")
		if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
			t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-worker", code, stderr, msgs)
		}
	})
}

// TestTicketRoutesLeadHome gives a city's ledger routes for t-far, which another
// city's store and a rig of this city both have, and asks which of them answered.
func TestTicketRoutesLeadHome(t *testing.T) {
	const unknown = "unknown"
	for name, tc := range map[string]struct {
		id     string
		routes func(far, own string) string
		want   string // whose store answered
	}{
		"to the other city":              {"t-far", func(far, _ string) string { return routeLine("t-", far) }, "another city's"},
		"to the rig":                     {"t-far", func(_, own string) string { return routeLine("t-", own) }, "this city's"},
		"the first of two":               {"t-far", func(far, own string) string { return routeLine("t-", far) + routeLine("t-", own) }, "another city's"},
		"after lines bd cannot read":     {"t-far", func(_, own string) string { return "# a note\n{broken\n\n" + routeLine("t-", own) }, "this city's"},
		"a prefix without its dash":      {"t-far", func(_, own string) string { return routeLine("t", own) }, unknown},
		"to the other city, redirected":  {"t-far", func(string, string) string { return routeLine("t-", "to-far") }, "another city's"},
		"to the rig, redirected":         {"t-far", func(string, string) string { return routeLine("t-", "to-own") }, "this city's"},
		"to the ledger itself":           {"t-far", func(string, string) string { return routeLine("t-", ".") }, unknown},
		"none":                           {"t-far", func(string, string) string { return "" }, unknown},
		"to a store without the ticket":  {"t-other", func(far, _ string) string { return routeLine("t-", far) }, unknown},
		"to a link, redirected from it":  {"t-far", func(string, string) string { return routeLine("t-", "linked") }, "another city's"},
		"two prefixes, both lead to it":  {"t-x-1", func(far, own string) string { return routeLine("t-", far) + routeLine("t-x-", own) }, "this city's"},
		"two prefixes, one store has it": {"t-x-2", func(far, own string) string { return routeLine("t-", far) + routeLine("t-x-", own) }, "this city's"},
		"both lead to it, bd 1.3":        {"t-x-1", func(far, own string) string { return routeLine("t-", far) + routeLine("t-x-", own) }, "another city's"},
		"one store has it, bd 1.3":       {"t-x-2", func(far, own string) string { return routeLine("t-", far) + routeLine("t-x-", own) }, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.HasSuffix(name, "bd 1.3") {
				t.Setenv("BD_TEST_VERSION", "1.3")
			}
			near, far, rig := setupCopiedLedger(t)
			for _, env := range []*commentNoticeTestEnv{far, rig} {
				state := env.loadState(t)
				state.Beads["t-x-1"] = makeFakeWorkRecord("t-x-1", "in_progress", "worker", "")
				if env == rig {
					state.Beads["t-x-2"] = makeFakeWorkRecord("t-x-2", "in_progress", "worker", "")
				}
				writeFakeBdState(t, env.statePath, state)
			}
			relative := func(dir string) string {
				path, err := filepath.Rel(near.cityDir, dir)
				if err != nil {
					t.Fatal(err)
				}
				return path
			}
			appendRedirect(t, filepath.Join(near.cityDir, "to-far"), filepath.Join(far.cityDir, ".beads"))
			appendRedirect(t, filepath.Join(near.cityDir, "to-own"), filepath.Join(rig.cityDir, ".beads"))
			// A directory reached by a link, with a relative redirect in it. From the link
			// that leads to the other city, and from where the link ends to the rig.
			workspace := filepath.Join(t.TempDir(), "workspace")
			for link, to := range map[string]string{
				filepath.Join(near.cityDir, "linked"):           workspace,
				filepath.Join(near.cityDir, "there"):            far.cityDir,
				filepath.Join(filepath.Dir(workspace), "there"): rig.cityDir,
			} {
				if err := os.Symlink(to, link); err != nil {
					t.Fatal(err)
				}
			}
			appendRedirect(t, workspace, "../there/.beads")
			lines := tc.routes(relative(far.cityDir), relative(rig.cityDir))
			if err := os.WriteFile(filepath.Join(near.cityDir, ".beads", "routes.jsonl"), []byte(lines), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadCityConfig(near.cityDir)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := openBdScope(near.cityDir, cfg, bdCityScopeTarget(near.cityDir, cfg))
			if err != nil {
				t.Fatal(err)
			}
			routes := ticketRoutes{cfg: cfg, asked: scope}
			home, err := routes.leadHome(tc.id)
			got := map[bool]string{true: "this city's", false: "another city's"}[home]
			if err != nil {
				got = unknown
			}
			if got != tc.want {
				t.Errorf("%s was found in %s store (%v), want %s", tc.id, got, err, tc.want)
			}
		})
	}
}

// appendRedirect makes a workspace whose .beads directory only names another.
func appendRedirect(t *testing.T, workspace, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(workspace, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	appendToFile(t, filepath.Join(workspace, ".beads", "redirect"), to+"\n")
}

func routeLine(prefix, path string) string {
	return fmt.Sprintf("{\"prefix\":%q,\"path\":%q}\n", prefix, path)
}

// TestCommentThroughAnotherCitysRouteBackHome opens the other city's ledger, whose
// route leads to the commenter's own.
func TestCommentThroughAnotherCitysRouteBackHome(t *testing.T) {
	near, far := setupHandClaimedElsewhere(t)
	near.ownLedgerFile(t)
	state := near.loadState(t)
	state.Beads["t-near"] = makeFakeWorkRecord("t-near", "in_progress", "worker", "")
	writeFakeBdState(t, near.statePath, state)
	far.routeTo(t, near.cityDir)
	code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "-C", far.cityDir, "comments", "add", "t-near", "for you")
	if msgs := near.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-near-worker" {
		t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-near-worker", code, stderr, msgs)
	}
}

// setupOwnRigByRoute makes one city with a rig of its own, a prefix route to it in
// the city's ledger, and in the rig t-rig, claimed by hand by sess-worker.
func setupOwnRigByRoute(t *testing.T) *commentNoticeTestEnv {
	t.Helper()
	state := heldTicketState("t-rig")
	delete(state.Beads, "t-rig")
	env := setupCommentNoticeCity(t, true, state)
	env.ownLedgerFile(t)
	rig := filepath.Join(t.TempDir(), "own")
	ticket := makeFakeWorkRecord("t-rig", "in_progress", "worker", "")
	writeFakeBdState(t, filepath.Join(rig, ".beads", "bd-state.json"), testFakeBdState{Beads: map[string]testFakeBdRecord{"t-rig": ticket}})
	env.bindRig(t, rig)
	env.routeTo(t, rig)
	return env
}

// TestCommentOnALabeledTicketWhileTheSessionsCannotBeRead comments on a ticket
// that its owner label gives to another city.
func TestCommentOnALabeledTicketWhileTheSessionsCannotBeRead(t *testing.T) {
	for _, tc := range []struct{ identity, assignee string }{{"near", "worker"}, {"", "worker"}, {"", "implementation-worker"}} {
		identity := tc.identity
		t.Run(fmt.Sprintf("identity %q, held by %s", identity, tc.assignee), func(t *testing.T) {
			ticket := makeFakeWorkRecord("t-far", "in_progress", tc.assignee, "")
			ticket.Labels = []string{"owner:far"}
			near, far, rig := setupSharedRig(t, ticket)
			if identity != "" {
				near.setIdentity(t, identity)
			}
			t.Setenv("BD_TEST_FAIL", "session-list")
			code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--rig", "shared", "comments", "add", "t-far", "for the holder only")
			if code != 0 {
				t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
			}
			requireCommentToldNobody(t, near, far, rig, stderr)
			if code, stderr := near.bdAs(t, "sess-near-worker", tc.assignee, "--rig", "shared", "close", "t-far"); code != 0 {
				t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
			}
		})
	}
	t.Run("a session of a city without a name may hold it", func(t *testing.T) {
		ticket := makeFakeWorkRecord("t-far", "in_progress", "worker", "sess-near-worker")
		ticket.Labels = []string{"owner:far"}
		near, _, rig := setupSharedRig(t, ticket)
		t.Setenv("BD_TEST_FAIL", "session-list")
		if _, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--rig", "shared", "comments", "add", "t-far", "for the holder"); !strings.Contains(stderr, "gc tries again") {
			t.Errorf("stderr = %q, want the fault, and that gc tries again", stderr)
		}
		kept := false
		for key := range rig.loadState(t).Beads["t-far"].Metadata {
			kept = kept || strings.HasPrefix(key, "gc.comment_notice_pending.")
		}
		if !kept {
			t.Error("the notice was not kept on the ticket")
		}
	})
}

// TestBatchCloseComparesItsLedgerOnce counts what a close asks bd about the
// ledger its flag names.
func TestBatchCloseComparesItsLedgerOnce(t *testing.T) {
	asked := func(t *testing.T, tickets int) (comparisons, lookups int) {
		t.Helper()
		state := heldTicketState("t-00")
		argv := []string{"--database", "beads", "close"}
		for i := range tickets {
			id := fmt.Sprintf("t-%02d", i)
			state.Beads[id] = makeFakeWorkRecord(id, "in_progress", "worker", "")
			argv = append(argv, id)
		}
		env := setupCommentNoticeCity(t, true, state)
		env.ownLedgerFile(t)
		log := filepath.Join(t.TempDir(), "bd.log")
		t.Setenv("BD_TEST_STORE", "proxied")
		t.Setenv("BD_TEST_LOG", log)
		if code, stderr := env.bdAs(t, "sess-worker", "worker", argv...); code != 0 {
			t.Fatalf("close = %d; stderr=%q", code, stderr)
		}
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			switch {
			case strings.Contains(line, `"where"`), strings.Contains(line, `"dolt", "show"`), strings.Contains(line, `"sql"`):
				comparisons++
			case strings.Contains(line, `"list"`) && strings.Contains(line, `"--id"`):
				lookups++
			}
		}
		return comparisons, lookups
	}
	one, _ := asked(t, 1)
	ten, lookups := asked(t, 10)
	if one == 0 || ten != one {
		t.Errorf("a close of ten tickets asked bd %d times about its ledger, one of one ticket %d times; want the same", ten, one)
	}
	if lookups < 10 {
		t.Errorf("where a ticket lies was asked %d times, want it for each of the ten", lookups)
	}
}

// TestBatchCloseComparesARoutesStoreOnce does the same for tickets that a route
// leads to.
func TestBatchCloseComparesARoutesStoreOnce(t *testing.T) {
	asked := func(t *testing.T, tickets int) (comparisons int) {
		t.Helper()
		near, far := setupHandClaimedElsewhere(t)
		near.routeTo(t, far.cityDir)
		argv := []string{"--city", near.cityDir, "close"}
		state := far.loadState(t)
		for i := range tickets {
			id := fmt.Sprintf("t-%02d", i)
			state.Beads[id] = makeFakeWorkRecord(id, "in_progress", "worker", "")
			argv = append(argv, id)
		}
		writeFakeBdState(t, far.statePath, state)
		log := filepath.Join(t.TempDir(), "bd.log")
		t.Setenv("BD_TEST_LOG", log)
		if code, stderr := near.bdAs(t, "sess-near-worker", "worker", argv...); code != 0 {
			t.Fatalf("close = %d; stderr=%q", code, stderr)
		}
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(raw), `"where"`) + strings.Count(string(raw), `"dolt", "show"`)
	}
	if one, ten := asked(t, 1), asked(t, 10); one == 0 || ten != one {
		t.Errorf("a close of ten tickets asked bd %d times about their store, one of one ticket %d times; want the same", ten, one)
	}
}

// TestCommentWhileBdCannotNameItsDatabase takes away the one answer that follows
// a database's name.
func TestCommentWhileBdCannotNameItsDatabase(t *testing.T) {
	env := setupHandClaimedHere(t)
	t.Setenv("BD_TEST_STORE", "proxied")
	t.Setenv("BD_TEST_FAIL", "sql")
	code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "--database", "beads", "comments", "add", "t-here", "for you")
	if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "gc tries again") {
		t.Errorf("comment exit = %d, stderr = %q; want the fault, and that gc tries again", code, stderr)
	}
	if code, stderr := env.bdAs(t, "sess-worker", "worker", "--database", "beads", "close", "t-here"); code == 0 || !strings.Contains(stderr, "could not check t-here") {
		t.Errorf("close = %d, want a refusal that names the fault; stderr=%q", code, stderr)
	}
}

// TestCommentAsksNothingOfBdWithoutALedgerFlag breaks what the comparison asks
// bd: a command that names no ledger must not notice.
func TestCommentAsksNothingOfBdWithoutALedgerFlag(t *testing.T) {
	for name, flags := range map[string][]string{
		"no flag":              nil,
		"--sandbox":            {"--sandbox"},
		"--dolt-auto-commit":   {"--dolt-auto-commit", "on"},
		"--ignore-schema-skew": {"--ignore-schema-skew"},
		"--global=false":       {"--global=false"},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupHandClaimedHere(t)
			t.Setenv("BD_TEST_FAIL", "where,sql")
			code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", append(slices.Clone(flags), "comments", "add", "t-here", "for you")...)
			if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 {
				t.Errorf("exit = %d, stderr = %q, notices = %+v; want one, and no word", code, stderr, msgs)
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
		"handed to it, the old claim still on it":     {"near", []string{"owner:far", "handoff:near"}, "worker", "sess-forgotten"},
		"its own label, the old claim still on it":    {"near", []string{"owner:near"}, "worker", "sess-forgotten"},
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

// TestCommentReachesAHolderNamedByIDUnderAnotherCitysLabel has a city without an
// identity, whose session holds a labeled ticket by its ID alone.
func TestCommentReachesAHolderNamedByIDUnderAnotherCitysLabel(t *testing.T) {
	state := heldTicketState("t-here")
	ticket := makeFakeWorkRecord("t-here", "in_progress", "sess-worker", "")
	ticket.Labels = []string{"owner:far"}
	state.Beads["t-here"] = ticket
	env := setupCommentNoticeCity(t, true, state)
	appendToFile(t, filepath.Join(env.cityDir, ".gc", "site.toml"), "workspace_prefix = \"sess\"\n")
	code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "comments", "add", "t-here", "for you")
	if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
		t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-worker", code, stderr, msgs)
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

// TestCloseGuardHoldsATicketHandedToThisCity closes a ticket whose labels give it
// to this city, as its holder here, with another city's old claim still on it.
func TestCloseGuardHoldsATicketHandedToThisCity(t *testing.T) {
	near, _, rig := setupSharedRig(t, claimedElsewhere("worker", "owner:far", "handoff:near"))
	near.setIdentity(t, "near")
	state := rig.loadState(t)
	state.Comments["t-far"] = []testFakeComment{commentBy("t-far", "c-1", "reviewer", "for the holder")}
	writeFakeBdState(t, rig.statePath, state)
	if code, stderr := near.bdAs(t, "sess-near-worker", "worker", "--rig", "shared", "close", "t-far"); code == 0 || !strings.Contains(stderr, "for the holder") {
		t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
	}
	if code, stderr := near.bdAs(t, "sess-near-worker", "worker", "--rig", "shared", "close", "t-far"); code != 0 {
		t.Errorf("second close = %d; stderr=%q", code, stderr)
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
