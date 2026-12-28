package main

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
		useFakeBd(t)
		empty := filepath.Join(t.TempDir(), "state.json")
		writeFakeBdState(t, empty, testFakeBdState{Beads: map[string]testFakeBdRecord{}})
		t.Setenv("BD_TEST_STATE", empty)
		stubCommentNoticeWake(t, func(_, recipient, _ string) { *f.notified = append(*f.notified, recipient) })
		return f
	}
	// comment adds a comment through the rig's ledger, as gc bd --rig own does once
	// the class door has left the command to bd.
	comment := func(t *testing.T, caller string, add *commentAdd) string {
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
					stderr := comment(t, caller, add)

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
	// The same comment by a command of the city that names the rig's ledger itself.
	ledgerNamed := func(t *testing.T, f fixture, flags ...string) *commentLedger {
		t.Helper()
		cfg, err := loadCityConfig(f.cityPath)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := openBdScope(f.cityPath, cfg, bdCityScopeTarget(f.cityPath, cfg))
		if err != nil {
			t.Fatal(err)
		}
		return newCommentLedger(f.cityPath, cfg, scope.target, scope.bdPath, append(flags, "comments", "add", id, "review notes"), scope.env)
	}
	for by, name := range map[string]func(t *testing.T, f fixture, ledger *commentNoticeTestEnv) *commentLedger{
		"-C": func(t *testing.T, f fixture, ledger *commentNoticeTestEnv) *commentLedger {
			return ledgerNamed(t, f, "-C", ledger.cityDir)
		},
		"--directory": func(t *testing.T, f fixture, ledger *commentNoticeTestEnv) *commentLedger {
			return ledgerNamed(t, f, "--directory", ledger.cityDir)
		},
		"--db": func(t *testing.T, f fixture, ledger *commentNoticeTestEnv) *commentLedger {
			return ledgerNamed(t, f, "--db", filepath.Join(ledger.cityDir, ".beads"))
		},
		"the database its environment names": func(t *testing.T, f fixture, ledger *commentNoticeTestEnv) *commentLedger {
			// One server has the databases of the city and of the ledger, each under its name.
			t.Setenv("BD_TEST_STORE", "shared")
			database := filepath.Base(ledger.cityDir)
			ledger.put(t, "dolt-database", database)
			ledger.put(t, "metadata.json", fmt.Sprintf(`{"backend":"dolt","dolt_mode":"server","dolt_database":%q}`, database))
			writeFakeBdState(t, filepath.Join(f.cityPath, ".beads", "bd-state.json"), testFakeBdState{Beads: map[string]testFakeBdRecord{}})
			if err := os.Symlink(ledger.statePath, filepath.Join(f.cityPath, ".beads", "bd-state-"+database+".json")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BEADS_DOLT_SERVER_DATABASE", database)
			return ledgerNamed(t, f)
		},
	} {
		for held, claimedHere := range map[string]bool{"by session ID": false, "by name, claimed by a session here": true} {
			for run, byHolder := range map[string]bool{"a reviewer comments": false, "its holder comments": true} {
				for whose, own := range map[string]bool{"this city's rig": true, "another city": false} {
					t.Run(by+" names the ledger of "+whose+", held "+held+", "+run, func(t *testing.T) {
						f := setup(t, "worker", true)
						holder, reviewer := session(t, f, "worker"), session(t, f, "reviewer")
						var err error
						if claimedHere {
							err = f.classStore.SetMetadata(id, beadmeta.SessionIDMetadataKey, holder)
						} else {
							err = f.classStore.Update(id, beads.UpdateOpts{Assignee: &holder})
						}
						if err != nil {
							t.Fatal(err)
						}
						named, caller := f.far, reviewer
						if own {
							named = f.rig
						}
						if byHolder {
							caller = holder
						}
						add := name(t, f, named).watchCommentAdd([]string{"comments", "add", id, "review notes"})
						stderr := comment(t, caller, add)
						row, err := f.classStore.Get(id)
						if err != nil {
							t.Fatal(err)
						}
						marked := row.Metadata[beadmeta.CommentsShownMetadataKey] != ""
						if own && (stderr != "" || marked != byHolder || (len(*f.notified) == 1) == byHolder) {
							t.Errorf("stderr = %q, marked = %v, asked to wake %v; want the holder told, or marked as the writer", stderr, marked, *f.notified)
						}
						if !own && (marked || len(*f.notified) != 0 || !strings.Contains(stderr, "another city")) {
							t.Errorf("stderr = %q, marked = %v, asked to wake %v; want nobody told of another city's ticket", stderr, marked, *f.notified)
						}
					})
				}
			}
		}
	}
	for whose, own := range map[string]bool{"another city's": false, "this city's": true} {
		t.Run("the claim's answer counts the comments, on "+whose+" ticket", func(t *testing.T) {
			f := setup(t, "worker", own)
			ledger := f.far
			if own {
				ledger = f.rig
			}
			state := ledger.loadState(t)
			state.Comments[id] = []testFakeComment{commentBy(id, "c-1", "somebody", "a note")}
			writeFakeBdState(t, ledger.statePath, state)
			cfg, err := loadCityConfig(f.cityPath)
			if err != nil {
				t.Fatal(err)
			}
			row, err := f.classStore.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			env := withEnvValue(os.Environ(), "BEADS_DIR", filepath.Join(f.rig.cityDir, ".beads"))
			got := resolveHookClaimCommentCount(row, hookClaimOptions{JSON: true, WorkspaceConfig: cfg, Env: env}, f.rig.cityDir)
			if own && (got == nil || *got != 1) {
				t.Errorf("comment_count = %v, want 1", got)
			}
			if !own && got != nil {
				t.Errorf("comment_count = %d, want none for another city's ticket", *got)
			}
		})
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

// put writes a file of a workspace's .beads directory.
func (e *commentNoticeTestEnv) put(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.cityDir, ".beads", name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// onManagedServer gives a city the server that gc runs for it. gc then names the port to
// bd and no host. It returns the port.
func (e *commentNoticeTestEnv) onManagedServer(t *testing.T) string {
	t.Helper()
	port := strconv.Itoa(writeReachableManagedDoltState(t, e.cityDir))
	appendToFile(t, filepath.Join(e.cityDir, ".beads", "config.yaml"), "gc.endpoint_origin: managed_city\ngc.endpoint_status: verified\n")
	return port
}

const (
	otherHost     = "dolt.host: 127.0.0.2\n"
	centralOther  = `{"dolt_server_host":"127.0.0.2"}`
	ownRigMeta    = `{"backend":"dolt","dolt_mode":"server","dolt_database":"own"}`
	ownRigMetaOwn = `{"backend":"dolt","dolt_mode":"server","dolt_database":"own","dolt_server_host":"127.0.0.1"}`
)

func writeCentralConfig(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(os.Getenv("BEADS_CENTRAL_CONFIG"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// listeningSocket returns a socket that somebody listens on.
func listeningSocket(t *testing.T) string {
	t.Helper()
	return listenForControllerCommand(t, shortSocketTempDir(t, "gc-sock")).Addr().String()
}

func relativeTo(t *testing.T, base, dir string) string {
	t.Helper()
	path, err := filepath.Rel(base, dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCommentWhereAnotherSettingNamesTheServer has a city on the server that gc runs, a
// route from its ledger to its rig, and a second server on that port with a database of
// the rig's name. bd goes there by a setting that its own diagnostics do not follow for a
// store at the end of a route.
func TestCommentWhereAnotherSettingNamesTheServer(t *testing.T) {
	onSocket := func(t *testing.T, near, rig *commentNoticeTestEnv) {
		t.Helper()
		t.Setenv("BD_TEST_DEAD_SOCKET", "1") // bd then goes to the host and port
		near.onServer(t, "city_canonical", "dolt.socket: /tmp/gc-test-none.sock")
		rig.onServer(t, "explicit", "dolt.socket: /tmp/gc-test-none.sock")
	}
	socketOfTheRigAlone := func(t *testing.T, near, rig *commentNoticeTestEnv) {
		t.Helper()
		near.onManagedServer(t)
		rig.put(t, ".env", "BEADS_DOLT_SERVER_SOCKET="+listeningSocket(t)+"\n")
	}
	for name, tc := range map[string]struct {
		version string
		answers string // which server the route leads to
		set     func(t *testing.T, near, rig *commentNoticeTestEnv)
	}{
		"the central file": {"1.4", "127.0.0.2", func(t *testing.T, near, _ *commentNoticeTestEnv) {
			near.onManagedServer(t)
			writeCentralConfig(t, centralOther)
		}},
		"the central file, bd 1.3": {"1.3", "127.0.0.2", func(t *testing.T, near, _ *commentNoticeTestEnv) {
			near.onManagedServer(t)
			writeCentralConfig(t, centralOther)
		}},
		"the city's config.local.yaml": {"1.4", "127.0.0.2", func(t *testing.T, near, _ *commentNoticeTestEnv) {
			near.onManagedServer(t)
			near.put(t, "config.local.yaml", otherHost)
		}},
		"the rig's config.local.yaml, which the route does not follow": {"1.4", "127.0.0.1", func(t *testing.T, near, rig *commentNoticeTestEnv) {
			near.onManagedServer(t)
			rig.put(t, "config.yaml", "issue-prefix: t\n")
			rig.put(t, "config.local.yaml", otherHost)
		}},
		"the city's .env, bd 1.3": {"1.3", "127.0.0.2", func(t *testing.T, near, _ *commentNoticeTestEnv) {
			near.onManagedServer(t)
			near.put(t, ".env", "BEADS_DOLT_PASSWORD=none\nBEADS_DOLT_SERVER_HOST=127.0.0.2\n")
		}},
		"a socket in the city's .env": {"1.4", "gc-test-none.sock", func(t *testing.T, near, _ *commentNoticeTestEnv) {
			near.onManagedServer(t)
			near.put(t, ".env", "BEADS_DOLT_SERVER_SOCKET=/tmp/gc-test-none.sock\n")
		}},
		"a socket in the rig's .env, which the route does not follow":         {"1.4", "127.0.0.1", socketOfTheRigAlone},
		"a socket in the rig's .env, which the route does not follow, bd 1.3": {"1.3", "127.0.0.1", socketOfTheRigAlone},
		"a socket nobody listens on, and the central file": {"1.4", "127.0.0.2", func(t *testing.T, near, rig *commentNoticeTestEnv) {
			onSocket(t, near, rig)
			writeCentralConfig(t, centralOther)
		}},
		"a socket nobody listens on, and the server that workspaces share": {"1.4", "shared-server", func(t *testing.T, near, rig *commentNoticeTestEnv) {
			onSocket(t, near, rig)
			near.put(t, "config.local.yaml", "dolt.shared-server: true\n")
		}},
	} {
		for copies, alsoHere := range map[string]bool{"the ticket is only there": false, "and a copy of the ticket here": true} {
			for run, caller := range map[string]string{"by the reviewer": "sess-near-caller", "by the session of the name": "sess-near-worker"} {
				t.Run(name+", "+copies+", "+run, func(t *testing.T) {
					near, _, rig := setupCopiedLedger(t)
					t.Setenv("BD_TEST_STORE", "shared")
					t.Setenv("BD_TEST_VERSION", tc.version)
					rig.put(t, "metadata.json", ownRigMeta)
					rig.put(t, "dolt-database", "own")
					if err := os.Remove(filepath.Join(near.cityDir, ".beads", "routes.jsonl")); err != nil {
						t.Fatal(err)
					}
					near.routeTo(t, rig.cityDir)
					answered := &commentNoticeTestEnv{cityDir: rig.cityDir, statePath: filepath.Join(rig.cityDir, ".beads", "bd-state-at-"+tc.answers+".json")}
					state := rig.loadState(t)
					writeFakeBdState(t, answered.statePath, state)
					if !alsoHere {
						delete(state.Beads, "t-far")
						writeFakeBdState(t, rig.statePath, state)
					}
					tc.set(t, near, rig)
					code, stderr := near.bdAs(t, caller, "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only")
					if code != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "gc tries again") {
						t.Errorf("comment exit = %d, stderr = %q; want that it is not known which server answered, and that gc tries again", code, stderr)
					}
					if got := len(answered.loadState(t).Comments["t-far"]); got != 1 {
						t.Fatalf("comments saved on that server = %d, want 1", got)
					}
					if msgs := near.messageBeads(t); len(msgs) != 0 {
						t.Errorf("notices = %+v, want none while it is not known whose ticket it is", msgs)
					}
					ledgers := map[string]*commentNoticeTestEnv{"that server": answered}
					if alsoHere {
						ledgers["the rig's own"] = rig
					}
					for where, ledger := range ledgers {
						if got := ledger.shownRecord(t, "t-far"); got != "" {
							t.Errorf("gc.comments_shown on %s = %q, want none while it is not known whose ticket it is", where, got)
						}
					}
				})
			}
		}
	}
}

// TestCommentWhereEverySettingNamesOneServer has the same city and rig, with settings
// that name the one server they are on once more, or another one that decides nothing.
func TestCommentWhereEverySettingNamesOneServer(t *testing.T) {
	type settings func(t *testing.T, env, rig *commentNoticeTestEnv, port string)
	setup := func(t *testing.T, version string, set settings) *commentNoticeTestEnv {
		t.Helper()
		env := setupOwnRigByRoute(t)
		t.Setenv("BD_TEST_STORE", "shared")
		t.Setenv("BD_TEST_VERSION", version)
		rig := &commentNoticeTestEnv{cityDir: ownRigDir(t, env)}
		rig.put(t, "metadata.json", ownRigMeta)
		rig.put(t, "dolt-database", "own")
		set(t, env, rig, env.onManagedServer(t))
		return env
	}
	explicit := func(host string) settings {
		return func(t *testing.T, _, rig *commentNoticeTestEnv, port string) {
			rig.onServer(t, "explicit", "dolt.host: "+host+"\ndolt.port: "+port)
		}
	}
	for name, set := range map[string]settings{
		"nothing but the port":                func(*testing.T, *commentNoticeTestEnv, *commentNoticeTestEnv, string) {},
		"the rig's config.yaml":               explicit("127.0.0.1"),
		"the rig's config.yaml, as localhost": explicit("localhost"),
		"the city's config.local.yaml": func(t *testing.T, env, _ *commentNoticeTestEnv, _ string) {
			env.put(t, "config.local.yaml", "dolt.host: 127.0.0.1\n")
		},
		"the central file": func(t *testing.T, _, _ *commentNoticeTestEnv, _ string) {
			writeCentralConfig(t, `{"dolt_server_host":"127.0.0.1"}`)
		},
		"the rig's metadata.json over the rest": func(t *testing.T, env, rig *commentNoticeTestEnv, _ string) {
			rig.put(t, "metadata.json", ownRigMetaOwn)
			writeCentralConfig(t, centralOther)
			env.put(t, "config.local.yaml", otherHost)
		},
		"a password in the city's .env": func(t *testing.T, env, _ *commentNoticeTestEnv, _ string) {
			env.put(t, ".env", "BEADS_DOLT_PASSWORD=none\n")
		},
		"one socket in the .env of both": func(t *testing.T, env, rig *commentNoticeTestEnv, _ string) {
			socket := listeningSocket(t)
			env.put(t, ".env", "BEADS_DOLT_SERVER_SOCKET="+socket+"\n")
			rig.put(t, ".env", "BEADS_DOLT_SERVER_SOCKET="+socket+"\n")
		},
		"the rig's config.yaml, and no mode in its metadata.json": func(t *testing.T, env, rig *commentNoticeTestEnv, port string) {
			rig.put(t, "metadata.json", `{"backend":"dolt","dolt_database":"own"}`)
			explicit("127.0.0.1")(t, env, rig, port+"\ndolt.shared-server: false")
		},
	} {
		for _, version := range []string{"1.4", "1.3"} {
			t.Run(name+", bd "+version, func(t *testing.T) {
				env := setup(t, version, set)
				requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
			})
		}
	}
	t.Run("another host in the city's .env, which bd 1.4 leaves alone", func(t *testing.T) {
		env := setup(t, "1.4", func(t *testing.T, env, _ *commentNoticeTestEnv, _ string) {
			env.put(t, ".env", "BEADS_DOLT_SERVER_HOST=127.0.0.2\n")
		})
		requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
	})
	t.Run("a socket that a server listens on, whatever the central file names", func(t *testing.T) {
		socket := listeningSocket(t)
		env := setupOwnRigByRoute(t)
		t.Setenv("BD_TEST_STORE", "shared")
		env.onServer(t, "city_canonical", "dolt.socket: "+socket)
		rig := &commentNoticeTestEnv{cityDir: ownRigDir(t, env)}
		rig.onServer(t, "explicit", "dolt.socket: "+socket)
		rig.put(t, "metadata.json", ownRigMeta)
		rig.put(t, "dolt-database", "own")
		writeCentralConfig(t, centralOther)
		requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
	})
	for road, send := range ticketMailRoads {
		t.Run("the rig's config.yaml, mail/"+road, func(t *testing.T) {
			env := setup(t, "1.4", explicit("127.0.0.1"))
			env.readyForTicketMail(t, "t-rig")
			said := send(t, env, "t-rig")
			if got := env.mailFor(t, "sess-worker"); len(got) != 1 {
				t.Errorf("mail for the holder = %+v, want one; the sender reads %q", got, said)
			}
		})
	}
}

// arrow is a legal name of a directory. It has the words in it that bd puts between the
// two ends of a redirect.
const arrow = "link -> work"

// TestTicketRoutesThatPrintOddly gives a city's ledger routes through directories whose
// names bd's own words can be mistaken for, or that cut its line in two.
func TestTicketRoutesThatPrintOddly(t *testing.T) {
	const unknown, home, elsewhere = "unknown", "this city's", "another city's"
	const broken, linked = "two\nlines", "own\nrig"
	redirect := func(from, to string) string { return "[routing] Followed redirect from " + from + " -> " + to + "\n" }
	resolved := func(to, end string) string {
		return "[routing] Resolved t-far via prefix route to " + to + " (database: " + end + "\n"
	}
	for name, tc := range map[string]struct {
		route   string                             // where the route leads, "" for straight to the rig
		says    func(near, far, own string) string // what bd says before the line on its route
		instead bool                               // and in place of it
		version string
		want    string
	}{
		"an arrow, redirected to the rig":         {route: arrow, want: home},
		"an arrow, redirected to the rig, bd 1.3": {route: arrow, version: "1.3", want: home},
		"an arrow, redirected to the other city":  {route: "far -> away", want: elsewhere},
		"an arrow in the way to the rig":          {route: "to -> own", want: home},
		"a line break, redirected to the rig":     {route: broken, want: unknown},
		"a line break in the way to the rig":      {route: linked, want: home},
		"a line break in the way, bd 1.3":         {route: linked, version: "1.3", want: unknown},
		"two ends of one redirect": {route: arrow, want: unknown, says: func(near, far, _ string) string {
			return redirect(near+"/"+arrow+"/.beads", far+"/.beads")
		}},
		"one end said twice": {route: arrow, want: home, says: func(near, _, own string) string {
			return redirect(near+"/"+arrow+"/.beads", own+"/.beads")
		}},
		"a route line that is cut off": {instead: true, want: unknown, says: func(near, _, own string) string {
			return resolved(relativeTo(t, near, own), "beads")
		}},
		"a route line without a database": {instead: true, want: unknown, says: func(near, _, own string) string {
			return resolved(relativeTo(t, near, own), ")")
		}},
		"a route line that routes.jsonl has not": {instead: true, want: unknown, says: func(string, string, string) string {
			return resolved("elsewhere", "beads)")
		}},
		"a redirect that bd says nothing of": {route: arrow, instead: true, want: unknown, says: func(string, string, string) string {
			return resolved(arrow, "beads)")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			near, far, rig := setupCopiedLedger(t)
			for from, to := range map[string]*commentNoticeTestEnv{arrow: rig, broken: rig, "far -> away": far} {
				appendRedirect(t, filepath.Join(near.cityDir, from), filepath.Join(to.cityDir, ".beads"))
			}
			for _, link := range []string{"to -> own", linked} {
				if err := os.Symlink(rig.cityDir, filepath.Join(near.cityDir, link)); err != nil {
					t.Fatal(err)
				}
			}
			route := tc.route
			if route == "" {
				route = relativeTo(t, near.cityDir, rig.cityDir)
			}
			near.put(t, "routes.jsonl", routeLine("t-", route))
			if tc.says != nil {
				t.Setenv("BD_TEST_ROUTING_SAYS", tc.says(near.cityDir, far.cityDir, rig.cityDir))
			}
			if tc.instead {
				t.Setenv("BD_TEST_FAIL", "route,redirect")
			}
			t.Setenv("BD_TEST_VERSION", cmp.Or(tc.version, "1.4"))
			scope, cfg := cityBdScope(t, near)
			routes := ticketRoutes{cfg: cfg, asked: scope}
			isHome, err := routes.leadHome("t-far")
			got := map[bool]string{true: home, false: elsewhere}[isHome]
			if err != nil {
				got = unknown
			}
			if got != tc.want {
				t.Errorf("t-far was found in %s store (%v), want %s", got, err, tc.want)
			}
		})
	}
	t.Run("a redirect to a rig whose .beads is a link", func(t *testing.T) {
		env := setupOwnRigByRoute(t)
		beadsDir := filepath.Join(ownRigDir(t, env), ".beads")
		data := filepath.Join(t.TempDir(), "rig-data")
		if err := os.Rename(beadsDir, data); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(data, beadsDir); err != nil {
			t.Fatal(err)
		}
		appendRedirect(t, filepath.Join(env.cityDir, "to-rig"), beadsDir)
		env.put(t, "routes.jsonl", routeLine("t-", "to-rig"))
		requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
	})
	for _, version := range []string{"1.4", "1.3"} {
		t.Run("the holder is told and shown, bd "+version, func(t *testing.T) {
			env := setupOwnRigByRoute(t)
			t.Setenv("BD_TEST_VERSION", version)
			appendRedirect(t, filepath.Join(env.cityDir, arrow), filepath.Join(ownRigDir(t, env), ".beads"))
			env.put(t, "routes.jsonl", routeLine("t-", arrow))
			requireTicketsHolderIsTold(t, env, "t-rig", "--city", env.cityDir)
		})
	}
}

// TestCommentThroughAFlagForAnOwnRigsLedger names a rig of the city with bd's own flags
// while the command is the city's: the ledger is not the one gc resolved, and it is this
// city's all the same.
func TestCommentThroughAFlagForAnOwnRigsLedger(t *testing.T) {
	onServers := func(t *testing.T, store string) (env, rig *commentNoticeTestEnv) {
		t.Helper()
		env = setupOwnRigByRoute(t)
		t.Setenv("BD_TEST_STORE", store)
		rig = &commentNoticeTestEnv{cityDir: ownRigDir(t, env)}
		rig.put(t, "dolt-database", "own")
		rig.put(t, "metadata.json", ownRigMeta)
		return env, rig
	}
	for name, tc := range map[string]struct {
		store string
		flags func(rig, relative string) []string
	}{
		"-C":                       {"embedded", func(rig, _ string) []string { return []string{"-C", rig} }},
		"-C, a relative path":      {"embedded", func(_, relative string) []string { return []string{"-C", relative} }},
		"--directory, on a server": {"shared", func(rig, _ string) []string { return []string{"--directory=" + rig} }},
		"--db":                     {"embedded", func(rig, _ string) []string { return []string{"--db", rig + "/.beads"} }},
		"--db, a relative path":    {"embedded", func(_, relative string) []string { return []string{"--db", relative + "/.beads"} }},
		"--db, on a server":        {"shared", func(rig, _ string) []string { return []string{"--db", rig + "/.beads"} }},
		"-C, on proxied stores":    {"proxied", func(rig, _ string) []string { return []string{"-C", rig} }},
	} {
		t.Run(name, func(t *testing.T) {
			env, rig := onServers(t, tc.store)
			flags := tc.flags(rig.cityDir, relativeTo(t, env.cityDir, rig.cityDir))
			requireTicketsHolderIsTold(t, env, "t-rig", append([]string{"--city", env.cityDir}, flags...)...)
		})
	}
	t.Run("of another city, from a rig, each on a proxied store of its own", func(t *testing.T) {
		near, far := setupHandClaimedElsewhere(t)
		t.Setenv("BD_TEST_STORE", "proxied")
		rig := &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "own")}
		rig.statePath = filepath.Join(rig.cityDir, ".beads", "bd-state.json")
		writeFakeBdState(t, rig.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{}})
		near.bindRig(t, rig.cityDir)
		rig.put(t, "dolt-database", "own")
		rig.put(t, "metadata.json", `{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"own"}`)
		for _, city := range []*commentNoticeTestEnv{near, far} { // the ledgers of all cities have one name
			city.put(t, "metadata.json", `{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"beads"}`)
		}
		code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--rig", "shared", "-C", far.cityDir, "comments", "add", "t-far", "for the holder only")
		if code != 0 {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		requireCommentToldNobody(t, near, far, far, stderr)
	})
	t.Run("on the city's server, where the rig has one of its own", func(t *testing.T) {
		env, rig := onServers(t, "shared")
		env.onServer(t, "city_canonical", "dolt.host: 127.0.0.1\ndolt.port: 4001")
		rig.onServer(t, "explicit", "dolt.host: 127.0.0.2\ndolt.port: 4001")
		_, stderr := env.bdAs(t, "sess-reviewer", "reviewer", "--city", env.cityDir, "-C", rig.cityDir, "comments", "add", "t-rig", "for you")
		if msgs := env.messageBeads(t); len(msgs) != 0 || strings.Contains(stderr, "another city") || !strings.Contains(stderr, "gc tries again") {
			t.Errorf("notices = %+v, stderr = %q; want none, and that gc tries again", msgs, stderr)
		}
	})
}

// TestTicketQuestionsLeaveTheLastTouchedTicket asks whose a ticket is that a route leads
// to. bd notes the ticket of some reads as the one that its next update or close without
// an ID is for.
func TestTicketQuestionsLeaveTheLastTouchedTicket(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	setup := func(t *testing.T, version string) (near *commentNoticeTestEnv, requireKept func()) {
		t.Helper()
		near, far := setupHandClaimedElsewhere(t)
		near.routeTo(t, far.cityDir)
		t.Setenv("BD_TEST_VERSION", version)
		near.put(t, "metadata.json", `{"backend":"dolt","dolt_mode":"embedded"}`)
		near.put(t, "last-touched", "t-mine\n")
		marker := filepath.Join(near.cityDir, ".beads", "last-touched")
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}
		return near, func() {
			t.Helper()
			raw, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(marker)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != "t-mine\n" || !info.ModTime().Equal(old) {
				t.Errorf("last-touched = %q of %s, want t-mine of %s", raw, info.ModTime(), old)
			}
		}
	}
	for _, road := range []string{"sent to the ticket", "sent to a reader that has ended"} {
		t.Run("mail that is refused/"+road, func(t *testing.T) {
			near, requireKept := setup(t, "1.4")
			near.readyForTicketMail(t, "t-far")
			if said := ticketMailRoads[road](t, near, "t-far"); !strings.Contains(said, "t-far may be held in another city") {
				t.Fatalf("the sender reads %q, want that the ticket may be held in another city", said)
			}
			requireKept()
		})
	}
	t.Run("a comment", func(t *testing.T) {
		near, requireKept := setup(t, "1.4")
		if code, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-far", "for the holder only"); code != 0 || !strings.Contains(stderr, "another city") {
			t.Fatalf("comment exit = %d; stderr=%q", code, stderr)
		}
		requireKept()
	})
	for _, version := range []string{"1.4", "1.3"} {
		t.Run("the question alone, bd "+version, func(t *testing.T) {
			near, requireKept := setup(t, version)
			scope, cfg := cityBdScope(t, near)
			routes := ticketRoutes{cfg: cfg, asked: scope}
			if home, err := routes.leadHome("t-far"); home || err != nil {
				t.Fatalf("leadHome = %v, %v; want another city's", home, err)
			}
			requireKept()
		})
	}
}

// TestCommentLeavesAnUnusedWorkspaceAlone has two routes for a ticket. The one bd takes
// leads to a server, and at the end of the other is a workspace of an older bd, whose
// config.json bd rewrites when it is asked about it.
func TestCommentLeavesAnUnusedWorkspaceAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		settings string
		known    bool // as a rig of this city
	}{
		"a rig": {`{"backend":"dolt","dolt_mode":"embedded","dolt_database":"own"}`, true},
		"a rig, its database called as the other is":   {`{"backend":"dolt","dolt_mode":"embedded","dolt_database":"beads"}`, true},
		"a rig that names neither mode nor database":   {`{"backend":"dolt"}`, true},
		"a workspace the city's configuration has not": {`{"backend":"dolt","dolt_mode":"embedded"}`, false},
	} {
		for _, version := range []string{"1.4", "1.3"} {
			t.Run(name+", bd "+version, func(t *testing.T) {
				near, far := setupHandClaimedElsewhere(t)
				state := far.loadState(t)
				state.Beads["t-x-1"] = makeFakeWorkRecord("t-x-1", "in_progress", "worker", "")
				writeFakeBdState(t, far.statePath, state)
				unused := &commentNoticeTestEnv{cityDir: filepath.Join(t.TempDir(), "own")}
				unused.statePath = filepath.Join(unused.cityDir, ".beads", "bd-state.json")
				writeFakeBdState(t, unused.statePath, testFakeBdState{Beads: map[string]testFakeBdRecord{}})
				unused.put(t, "config.json", tc.settings)
				if tc.known {
					near.bindRig(t, unused.cityDir)
				}
				prefixes := []string{"t-", "t-x-"}
				if version == "1.3" { // it goes by the shorter one
					slices.Reverse(prefixes)
				}
				near.put(t, "routes.jsonl", routeLine(prefixes[0], relativeTo(t, near.cityDir, unused.cityDir))+routeLine(prefixes[1], relativeTo(t, near.cityDir, far.cityDir)))
				t.Setenv("BD_TEST_VERSION", version)
				t.Setenv("BD_TEST_STORE", "shared")
				far.put(t, "dolt-server.port", "4002")
				before := filesBelow(t, unused.cityDir)
				_, stderr := near.bdAs(t, "sess-near-caller", "somebody", "--city", near.cityDir, "comments", "add", "t-x-1", "for the holder only")
				if msgs := near.messageBeads(t); len(msgs) != 0 || !strings.Contains(stderr, "another city") {
					t.Errorf("notices = %+v, stderr = %q; want none, and that the ticket is another city's", msgs, stderr)
				}
				if after := filesBelow(t, unused.cityDir); !maps.Equal(before, after) {
					t.Errorf("the unused workspace was changed: %v, before %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
				}
			})
		}
	}
}
