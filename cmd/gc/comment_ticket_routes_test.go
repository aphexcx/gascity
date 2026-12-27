package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// retitled makes a copy of a ticket differ from it, so nothing but the store that
// answered tells whose ticket was read.
func retitled(own *testFakeBdRecord) { own.Title = "another piece of work" }

// requireNothingShown checks that no session of near was recorded as having been
// shown the comments on far's ticket t-far, and that closing it is no business of
// near's session of the holder's name.
func requireNothingShown(t *testing.T, near, ledger *commentNoticeTestEnv, flags ...string) {
	t.Helper()
	if code, stderr := near.bdAs(t, "sess-near-worker", "worker", append(flags, "close", "t-far")...); code != 0 {
		t.Errorf("close exit = %d, want it to pass like any other session's; stderr=%q", code, stderr)
	}
	if got := ledger.shownRecord(t, "t-far"); got != "" {
		t.Errorf("gc.comments_shown = %q: the holder's record was written for a session of another city", got)
	}
}

// TestCommentWithAnInheritedDatabaseSelector runs commands whose environment names a
// store in BEADS_DB or BD_DB. bd's data commands go by BEADS_DIR and never look at
// the two; its where and dolt show rank them first.
func TestCommentWithAnInheritedDatabaseSelector(t *testing.T) {
	for _, variable := range []string{"BEADS_DB", "BD_DB"} {
		for run, caller := range map[string]string{"by the reviewer": "sess-near-caller", "by the session of the name": "sess-near-worker"} {
			for name, tc := range map[string]struct {
				names func(far, rig *commentNoticeTestEnv) string // the store the variable names
				flags func(far *commentNoticeTestEnv) []string
			}{
				"the copy in this city's rig, --db .beads": {
					func(_, rig *commentNoticeTestEnv) string { return rig.cityDir },
					func(*commentNoticeTestEnv) []string { return []string{"--db", ".beads"} },
				},
				"the copy in this city's rig": {
					func(_, rig *commentNoticeTestEnv) string { return rig.cityDir },
					func(*commentNoticeTestEnv) []string { return nil },
				},
				"the other city's ledger, --db .beads": {
					func(far, _ *commentNoticeTestEnv) string { return far.cityDir },
					func(*commentNoticeTestEnv) []string { return []string{"--db", ".beads"} },
				},
				"the other city's ledger, as --db does": {
					func(far, _ *commentNoticeTestEnv) string { return far.cityDir },
					func(far *commentNoticeTestEnv) []string {
						return []string{"--db", filepath.Join(far.cityDir, ".beads")}
					},
				},
			} {
				t.Run(variable+" names "+name+", "+run, func(t *testing.T) {
					near, far, rig := setupCopiedLedger(t, retitled)
					t.Setenv(variable, filepath.Join(tc.names(far, rig), ".beads"))
					flags := append([]string{"--city", near.cityDir}, tc.flags(far)...)
					code, stderr := near.bdAs(t, caller, "somebody", append(flags, "comments", "add", "t-far", "for the holder only")...)
					if code != 0 {
						t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
					}
					requireCommentToldNobody(t, near, far, far, stderr)
					requireNothingShown(t, near, far, flags...)
				})
			}
		}
		for road, send := range ticketMailRoads {
			t.Run(variable+" names the copy in this city's rig/"+road, func(t *testing.T) {
				near, _, rig := setupCopiedLedger(t, retitled)
				near.readyForTicketMail(t, "t-far")
				t.Setenv(variable, filepath.Join(rig.cityDir, ".beads"))
				said := send(t, near, "t-far")
				if got := near.mailFor(t, "sess-near-worker"); len(got) != 0 {
					t.Errorf("this city's session of that name got %+v", got)
				}
				if !strings.Contains(said, "t-far may be held in another city") {
					t.Errorf("the sender reads %q, want that the ticket may be held in another city", said)
				}
			})
		}
		t.Run(variable+" names no store of the ticket's, an own rig's ticket", func(t *testing.T) {
			env := setupOwnRigByRoute(t)
			elsewhere := filepath.Join(t.TempDir(), "elsewhere", ".beads")
			writeFakeBdState(t, filepath.Join(elsewhere, "bd-state.json"), testFakeBdState{Beads: map[string]testFakeBdRecord{}})
			t.Setenv(variable, elsewhere)
			requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
		})
	}
	t.Run("BEADS_DOLT_SERVER_DATABASE names another city's database", func(t *testing.T) {
		near, far := setupHandClaimedElsewhere(t)
		t.Setenv("BD_TEST_STORE", "shared")
		theirs := &commentNoticeTestEnv{cityDir: near.cityDir, statePath: filepath.Join(near.cityDir, ".beads", "bd-state-far.json")}
		writeFakeBdState(t, theirs.statePath, far.loadState(t))
		t.Setenv("BEADS_DOLT_SERVER_DATABASE", "far")
		scope, cfg := cityBdScope(t, near)
		ledger := newCommentLedger(near.cityDir, cfg, scope.target, scope.bdPath, nil, scope.env)
		ticket, err := ledger.ticket("t-far")
		if err != nil {
			t.Fatal(err)
		}
		if why, err := ledger.outside(ticket.Bead); why == "" || err != nil {
			t.Errorf("outside = %q, %v; want the ticket not to be this city's", why, err)
		}
	})
}

// requireTicketsHolderIsTold comments on an own ticket that sess-worker holds, and
// has sess-worker close it.
func requireTicketsHolderIsTold(t *testing.T, env *commentNoticeTestEnv, ticketID string, flags ...string) {
	t.Helper()
	code, stderr := env.bdAs(t, "sess-reviewer", "reviewer", append(flags, "comments", "add", ticketID, "for you")...)
	if msgs := env.messageBeads(t); code != 0 || stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-worker" {
		t.Errorf("exit = %d, stderr = %q, notices = %+v; want one to sess-worker", code, stderr, msgs)
	}
	if code, stderr := env.bdAs(t, "sess-worker", "worker", append(flags, "close", ticketID)...); code == 0 || !strings.Contains(stderr, "for you") {
		t.Errorf("first close = %d, want a refusal that prints the comment; stderr=%q", code, stderr)
	}
	if code, stderr := env.bdAs(t, "sess-worker", "worker", append(flags, "close", ticketID)...); code != 0 {
		t.Errorf("second close = %d; stderr=%q", code, stderr)
	}
}

func cityBdScope(t *testing.T, env *commentNoticeTestEnv) (bdScope, *config.City) {
	t.Helper()
	cfg, err := loadCityConfig(env.cityDir)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := openBdScope(env.cityDir, cfg, bdCityScopeTarget(env.cityDir, cfg))
	if err != nil {
		t.Fatal(err)
	}
	return scope, cfg
}

// onServer gives a store an endpoint of its own, in the words gc and bd both read.
func (e *commentNoticeTestEnv) onServer(t *testing.T, origin, endpoint string) {
	t.Helper()
	appendToFile(t, filepath.Join(e.cityDir, ".beads", "config.yaml"),
		fmt.Sprintf("gc.endpoint_origin: %s\ngc.endpoint_status: verified\n%s\n", origin, endpoint))
}

// TestCommentThatAnotherServerAnsweredFor has a city and its rig on two servers. bd
// follows the route to the rig's directory and stays on the server that its
// environment names, the city's. That server has a database of the rig's name too.
func TestCommentThatAnotherServerAnsweredFor(t *testing.T) {
	const (
		cityHost, rigHost = "dolt.host: 127.0.0.1\ndolt.port: 4001", "dolt.host: 127.0.0.2\ndolt.port: 4001"
		citySock, rigSock = "dolt.socket: /tmp/near.sock", "dolt.socket: /tmp/own.sock"
		boundSock         = `{"backend":"dolt","dolt_mode":"server","dolt_server_socket":"/tmp/own.sock"}`
	)
	setup := func(t *testing.T, city, rigs, answers string) (near, answered *commentNoticeTestEnv) {
		t.Helper()
		near, _, rig := setupCopiedLedger(t)
		t.Setenv("BD_TEST_STORE", "shared")
		if city != "" {
			near.onServer(t, "city_canonical", city)
		}
		if strings.HasPrefix(rigs, "{") {
			appendToFile(t, filepath.Join(rig.cityDir, ".beads", "metadata.json"), rigs)
		} else {
			rig.onServer(t, "explicit", rigs)
		}
		beadsDir := filepath.Join(rig.cityDir, ".beads")
		answered = &commentNoticeTestEnv{cityDir: rig.cityDir, statePath: filepath.Join(beadsDir, "bd-state-at-"+answers+".json")}
		writeFakeBdState(t, answered.statePath, rig.loadState(t))
		if err := os.WriteFile(filepath.Join(beadsDir, "dolt-database"), []byte("own"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(near.cityDir, ".beads", "routes.jsonl")); err != nil {
			t.Fatal(err)
		}
		near.routeTo(t, rig.cityDir)
		return near, answered
	}
	for name, tc := range map[string]struct{ city, rig, answers, version, said string }{
		"two hosts, one port":                   {cityHost, rigHost, "127.0.0.1", "1.4", "port 4001 of 127.0.0.1"},
		"two hosts, one port, bd 1.3":           {cityHost, rigHost, "127.0.0.1", "1.3", "port 4001 of 127.0.0.1"},
		"two sockets":                           {citySock, rigSock, "near.sock", "1.4", "/tmp/near.sock"},
		"two sockets, bd 1.3":                   {citySock, rigSock, "near.sock", "1.3", "/tmp/near.sock"},
		"a socket and a host":                   {citySock, rigHost, "near.sock", "1.4", "/tmp/near.sock"},
		"a socket and a host, bd 1.3":           {citySock, rigHost, "near.sock", "1.3", "/tmp/near.sock"},
		"a socket bd 1.3 takes for no route":    {"", boundSock, "127.0.0.1", "1.3", "/tmp/own.sock"},
		"two hosts, the city's is bd's default": {"", "dolt.host: 127.0.0.2\ndolt.port: 3307", "127.0.0.1", "1.4", "names a server"},
		"two ports":                             {cityHost, "dolt.host: 127.0.0.1\ndolt.port: 4002", "127.0.0.1", "1.4", "port 4001"},
	} {
		for run, caller := range map[string]string{"by the reviewer": "sess-near-caller", "by the session of the name": "sess-near-worker"} {
			t.Run(name+", "+run, func(t *testing.T) {
				near, answered := setup(t, tc.city, tc.rig, tc.answers)
				t.Setenv("BD_TEST_VERSION", tc.version)
				code, stderr := near.bdAs(t, caller, "somebody", "--city", near.cityDir, "--db", ".beads", "comments", "add", "t-far", "for the holder only")
				if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, tc.said) || !strings.Contains(stderr, "gc tries again") {
					t.Errorf("comment exit = %d, stderr = %q; want which server answered, and that gc tries again", code, stderr)
				}
				if got := len(answered.loadState(t).Comments["t-far"]); got != 1 {
					t.Fatalf("comments saved on the city's server = %d, want 1", got)
				}
				if msgs := near.messageBeads(t); len(msgs) != 0 {
					t.Errorf("notices = %+v, want none while it is not known whose ticket it is", msgs)
				}
				if got := answered.shownRecord(t, "t-far"); got != "" {
					t.Errorf("gc.comments_shown = %q, want none while it is not known whose ticket it is", got)
				}
			})
		}
	}
	t.Run("the server that the opened ledger names", func(t *testing.T) {
		near, far, rig := setupCopiedLedger(t)
		t.Setenv("BD_TEST_STORE", "shared")
		answered := &commentNoticeTestEnv{cityDir: rig.cityDir, statePath: filepath.Join(rig.cityDir, ".beads", "bd-state-at-127.0.0.3.json")}
		writeFakeBdState(t, answered.statePath, rig.loadState(t))
		state := far.loadState(t)
		delete(state.Beads, "t-far")
		writeFakeBdState(t, far.statePath, state)
		appendToFile(t, filepath.Join(far.cityDir, ".beads", "config.yaml"), "dolt.host: 127.0.0.3\n")
		far.routeTo(t, rig.cityDir)
		_, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "--db", filepath.Join(far.cityDir, ".beads"), "comments", "add", "t-far", "for the holder only")
		if len(answered.loadState(t).Comments["t-far"]) != 1 {
			t.Fatalf("the comment was not saved on that server; stderr=%q", stderr)
		}
		if msgs := near.messageBeads(t); len(msgs) != 0 || !strings.Contains(stderr, "names a server") {
			t.Errorf("notices = %+v, stderr = %q; want none while it is not known whose ticket it is", msgs, stderr)
		}
	})
	t.Run("the socket in the rig's own metadata.json", func(t *testing.T) {
		env := setupOwnRigByRoute(t)
		t.Setenv("BD_TEST_STORE", "shared")
		appendToFile(t, filepath.Join(ownRigDir(t, env), ".beads", "metadata.json"), boundSock)
		requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
	})
	for name, server := range map[string]string{"one host": cityHost, "one socket": citySock} {
		t.Run(name, func(t *testing.T) {
			env := setupOwnRigByRoute(t)
			t.Setenv("BD_TEST_STORE", "shared")
			env.onServer(t, "city_canonical", server)
			rigs := &commentNoticeTestEnv{cityDir: ownRigDir(t, env)}
			rigs.onServer(t, "explicit", server)
			requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
		})
	}
}

// ownRigDir returns where the rig of a city is.
func ownRigDir(t *testing.T, env *commentNoticeTestEnv) string {
	t.Helper()
	_, cfg := cityBdScope(t, env)
	for _, scope := range cityScopes(env.cityDir, cfg, "t") {
		if scope.ScopeKind == "rig" {
			return scope.ScopeRoot
		}
	}
	t.Fatal("the city has no rig")
	return ""
}

// TestCommentOnTheWorkCopyOfAClassTicket has a ticket that a migration moved into the
// class binding of this city, held by a live session here, and beside it the work
// ledger's ticket of that ID, which bd adds comments to. The binding says who holds
// the ticket and nothing of whose ledger the comment went to.
func TestCommentOnTheWorkCopyOfAClassTicket(t *testing.T) {
	const id = "gc-relic7"
	type fixture struct {
		cityPath   string
		classStore beads.Store
		rig, far   *commentNoticeTestEnv
		notified   *[]string
	}
	setup := func(t *testing.T, assignee string, copyInRig bool) fixture {
		t.Helper()
		cityPath, _ := foreignProviderCity(t)
		root := t.TempDir()
		f := fixture{cityPath: cityPath, notified: &[]string{}}
		in := func(name string, rows map[string]testFakeBdRecord) *commentNoticeTestEnv {
			env := &commentNoticeTestEnv{cityDir: filepath.Join(root, name)}
			env.statePath = filepath.Join(env.cityDir, ".beads", "bd-state.json")
			writeFakeBdState(t, env.statePath, testFakeBdState{Beads: rows})
			return env
		}
		theirs := map[string]testFakeBdRecord{id: makeFakeWorkRecord(id, "open", "", "")}
		f.rig, f.far = in("own", map[string]testFakeBdRecord{}), in("far", theirs)
		if copyInRig {
			writeFakeBdState(t, f.rig.statePath, testFakeBdState{Beads: theirs})
		}
		route := fmt.Sprintf("{\"prefix\":\"gc-\",\"path\":%q}\n", "../far")
		appendToFile(t, filepath.Join(f.rig.cityDir, ".beads", "routes.jsonl"), route)
		appendToFile(t, filepath.Join(cityPath, "city.toml"),
			"\n[dispatch]\nconfirm = \"on\"\n\n[federation]\nidentity = \"near\"\n\n[[rigs]]\nname = \"own\"\nprefix = \"own\"\n")
		appendToFile(t, filepath.Join(cityPath, ".gc", "site.toml"), fmt.Sprintf("[[rig]]\nname = \"own\"\npath = %q\n", f.rig.cityDir))
		_, f.classStore = classResidentWorkShapedBead(t, cityPath, id, "a ticket the migration moved")
		status := "in_progress"
		if err := f.classStore.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee, Labels: []string{"handoff:near"}}); err != nil {
			t.Fatal(err)
		}
		// Another city's session claimed it, before it was handed over.
		if err := f.classStore.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-there"); err != nil {
			t.Fatal(err)
		}
		binDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(testFakeBdPythonScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		empty := filepath.Join(t.TempDir(), "state.json")
		writeFakeBdState(t, empty, testFakeBdState{Beads: map[string]testFakeBdRecord{}})
		t.Setenv("BD_TEST_STATE", empty)
		stubCommentNoticeWake(t, func(_, recipient, _ string) { *f.notified = append(*f.notified, recipient) })
		return f
	}
	// comment adds a comment through the rig's ledger, as gc bd --rig own does once
	// the class door has left the command to bd.
	comment := func(t *testing.T, f fixture, caller string, add *commentAdd) string {
		t.Helper()
		t.Setenv("GC_SESSION_ID", caller)
		if _, err := add.ledger.run("comments", "add", id, "review notes"); err != nil {
			t.Fatal(err)
		}
		var stderr strings.Builder
		add.finish(0, &stderr)
		return stderr.String()
	}
	ledgerOfRig := func(t *testing.T, f fixture) *commentLedger {
		t.Helper()
		cfg, err := loadCityConfig(f.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, scope := range cityScopes(f.cityPath, cfg, "own") {
			if scope.ScopeKind == "rig" {
				ledger, err := openCommentLedger(f.cityPath, cfg, scope)
				if err != nil {
					t.Fatal(err)
				}
				return ledger
			}
		}
		t.Fatal("the city has no rig")
		return nil
	}
	// session makes a live session of this city and returns its ID.
	session := func(t *testing.T, f fixture, alias string) string {
		t.Helper()
		created, err := f.classStore.Create(beads.Bead{Title: alias, Type: "session", Labels: []string{"gc:session"}, Metadata: map[string]string{
			"alias": alias, "template": alias, "state": "active", "session_name": "s-" + alias, "continuation_epoch": "1", "provider": "claude",
		}})
		if err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	for name, byID := range map[string]bool{"held by name": false, "held by session ID": true} {
		for run, byHolder := range map[string]bool{"by a reviewer": false, "by its holder": true} {
			for where, own := range map[string]bool{"on another city's ticket": false, "on this city's copy": true} {
				t.Run(name+", "+run+", "+where, func(t *testing.T) {
					f := setup(t, "worker", own)
					holder, reviewer := session(t, f, "worker"), session(t, f, "reviewer")
					if byID {
						if err := f.classStore.Update(id, beads.UpdateOpts{Assignee: &holder}); err != nil {
							t.Fatal(err)
						}
					}
					caller := reviewer
					if byHolder {
						caller = holder
					}
					ledger := ledgerOfRig(t, f)
					add := ledger.watchCommentAdd([]string{"comments", "add", id, "review notes"})
					stderr := comment(t, f, caller, add)

					row, err := f.classStore.Get(id)
					if err != nil {
						t.Fatal(err)
					}
					marked := row.Metadata[beadmeta.CommentsShownMetadataKey] != ""
					if !own {
						if len(*f.notified) != 0 {
							t.Errorf("asked to wake %v for a comment on another city's ticket", *f.notified)
						}
						if marked {
							t.Errorf("gc.comments_shown = %q for a comment on another city's ticket", row.Metadata[beadmeta.CommentsShownMetadataKey])
						}
						if !strings.Contains(stderr, "another city") {
							t.Errorf("stderr = %q, want it to say that the ticket is another city's", stderr)
						}
						return
					}
					if stderr != "" || marked != byHolder || (len(*f.notified) == 1) == byHolder {
						t.Errorf("stderr = %q, marked = %v, asked to wake %v; want the holder told, or marked as the writer", stderr, marked, *f.notified)
					}
				})
			}
		}
	}
	t.Run("the holder closes it", func(t *testing.T) {
		f := setup(t, "worker", false)
		holder := session(t, f, "worker")
		state := f.far.loadState(t)
		state.Comments[id] = []testFakeComment{commentBy(id, "c-1", "somebody", "of another city")}
		writeFakeBdState(t, f.far.statePath, state)
		// The city's own work ledger has no such ticket either, and the same route.
		writeFakeBdState(t, filepath.Join(f.cityPath, ".beads", "bd-state.json"), testFakeBdState{Beads: map[string]testFakeBdRecord{}})
		toFar, err := filepath.Rel(f.cityPath, f.far.cityDir)
		if err != nil {
			t.Fatal(err)
		}
		appendToFile(t, filepath.Join(f.cityPath, ".beads", "routes.jsonl"), routeLine("gc-", toFar))
		t.Setenv("GC_SESSION_ID", holder)
		cfg, err := loadCityConfig(f.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr strings.Builder
		code, handled := maybeRouteBdByIDWithConfig(f.cityPath, cfg, "", []string{"close", id}, &stdout, &stderr)
		if !handled || code != 0 || strings.Contains(stderr.String(), "of another city") {
			t.Errorf("close = %d, handled = %v, stderr = %q; want it to pass without another city's comment", code, handled, stderr.String())
		}
	})
}

// TestCommentOnATicketADirectoryLabelHides has directory.labels in bd's
// configuration that ask for a label the ticket has not. bd then leaves the ticket
// out of a list by ID as well, and still finds it for every other command.
func TestCommentOnATicketADirectoryLabelHides(t *testing.T) {
	hide := func(t *testing.T, env *commentNoticeTestEnv) {
		t.Helper()
		t.Setenv("BD_DIRECTORY_LABELS", fmt.Sprintf("{%q:\"needed\"}", filepath.Base(env.cityDir)))
	}
	t.Run("in an own rig, by a route", func(t *testing.T) {
		env := setupOwnRigByRoute(t)
		hide(t, env)
		requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
	})
	for name, flags := range map[string]func(city string) []string{
		"--db": func(city string) []string { return []string{"--db", city + "/.beads"} },
		"-C":   func(city string) []string { return []string{"-C", city} },
	} {
		t.Run("in the ledger that "+name+" names", func(t *testing.T) {
			env := setupHandClaimedHere(t)
			env.ownLedgerFile(t)
			hide(t, env)
			requireTicketsHolderIsTold(t, env, "t-here", flags(env.cityDir)...)
		})
	}
	for road, send := range ticketMailRoads {
		if road == "passed on by the dispatch check" {
			continue // it lists the mail without a label, and so does not see it either
		}
		t.Run("mail/"+road, func(t *testing.T) {
			env := setupOwnRigByRoute(t)
			env.readyForTicketMail(t, "t-rig")
			hide(t, env)
			said := send(t, env, "t-rig")
			if got := env.mailFor(t, "sess-worker"); len(got) != 1 {
				t.Errorf("mail for the holder = %+v, want one; the sender reads %q", got, said)
			}
		})
	}
}

// setupTwoPrefixes gives an own rig and another city each a ticket t-x-1 that is
// held by "worker", and this city's ledger a route for a short prefix of it to the
// other city and one for a longer prefix to the rig.
func setupTwoPrefixes(t *testing.T) (env, far *commentNoticeTestEnv) {
	t.Helper()
	near, far, rig := setupCopiedLedger(t)
	for _, e := range []*commentNoticeTestEnv{far, rig} {
		state := e.loadState(t)
		state.Beads["t-x-1"] = makeFakeWorkRecord("t-x-1", "in_progress", "worker", "")
		writeFakeBdState(t, e.statePath, state)
	}
	toRig, err := filepath.Rel(near.cityDir, rig.cityDir)
	if err != nil {
		t.Fatal(err)
	}
	appendToFile(t, filepath.Join(near.cityDir, ".beads", "routes.jsonl"), routeLine("t-x-", toRig))
	return near, far
}

// TestCommentBehindTwoRoutes comments on a ticket that two prefixes of one
// routes.jsonl lead to. bd 1.4 follows the longer, bd 1.3 the shorter, and neither
// looks at the other store.
func TestCommentBehindTwoRoutes(t *testing.T) {
	comment := func(t *testing.T, near *commentNoticeTestEnv) (stderr string) {
		t.Helper()
		code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-x-1", "for you")
		if code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		return stderr
	}
	for name, spoil := range map[string]func(*testing.T, *commentNoticeTestEnv){
		"the other store answers": func(*testing.T, *commentNoticeTestEnv) {},
		"the other store does not answer": func(t *testing.T, far *commentNoticeTestEnv) {
			t.Setenv("BD_TEST_FAIL", "list-ids in "+filepath.Base(far.cityDir))
		},
	} {
		t.Run("bd 1.4, "+name, func(t *testing.T) {
			near, far := setupTwoPrefixes(t)
			spoil(t, far)
			log := filepath.Join(t.TempDir(), "bd.log")
			t.Setenv("BD_TEST_LOG", log)
			stderr := comment(t, near)
			if msgs := near.messageBeads(t); stderr != "" || len(msgs) != 1 || msgs[0].Metadata["mail.reader_session"] != "sess-near-worker" {
				t.Errorf("stderr = %q, notices = %+v; want one to sess-near-worker", stderr, msgs)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), filepath.Base(filepath.Dir(far.cityDir))+"/"+filepath.Base(far.cityDir)+"/") {
				t.Errorf("gc asked bd about the store that bd never opened:\n%s", raw)
			}
		})
	}
	t.Run("bd 1.3", func(t *testing.T) {
		near, _ := setupTwoPrefixes(t)
		t.Setenv("BD_TEST_VERSION", "1.3")
		if stderr := comment(t, near); !strings.Contains(stderr, "another city") {
			t.Errorf("stderr = %q, want it to say that the ticket is another city's", stderr)
		}
		if msgs := near.messageBeads(t); len(msgs) != 0 {
			t.Errorf("notices = %+v, want none", msgs)
		}
	})
	for road, send := range ticketMailRoads {
		t.Run("mail/"+road, func(t *testing.T) {
			near, _ := setupTwoPrefixes(t)
			near.readyForTicketMail(t, "t-x-1")
			said := send(t, near, "t-x-1")
			if got := near.mailFor(t, "sess-near-worker"); len(got) != 1 {
				t.Errorf("mail for the holder = %+v, want one; the sender reads %q", got, said)
			}
		})
	}
}
