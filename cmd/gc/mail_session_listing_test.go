package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// One gc mail check composes the city's config once and lists the live sessions
// once for every status its rules ask about, however many names it tries.
// Reading them again for each name goes through every closed session record.
//
// Not parallel: cityConfigReads is process-wide.
func TestMailCheckLooksItsReaderUpOnce(t *testing.T) {
	const namedWorker = "\n[[named_session]]\ntemplate = \"worker\"\n"
	for _, tc := range []struct {
		name, who, config string
		live, closed      int // look-ups among the live and the closed sessions
		exit              int
	}{
		// A mailbox belongs to a session that is not closed. That is one question.
		{"a named session", "worker", namedWorker, 1, 0, 0},
		{"a session id", "gcs-1", "", 1, 0, 0},
		// A session is found by a name only if its status is open to the letter.
		{"an alias", "worker", "", 2, 0, 0},
		{"a session name", "worker-gcs-1", "", 2, 0, 0},
		// The search for the last part of a name takes what the store counts as open.
		{"an unknown name", "nobody", "", 2, 0, 1},
		// All three, and who had the two names last.
		{"a named session that does not run", "mayor", "\n[[agent]]\nname = \"mayor\"\nprovider = \"claude\"\n\n[[named_session]]\ntemplate = \"mayor\"\n", 3, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, calls := promptHookCity(t)
			appendToFile(t, filepath.Join(cityPath, "city.toml"), tc.config)
			if tc.config == namedWorker {
				nameTheSessionOfTheFakeBD(t)
			}
			before := cityConfigReads.Load()
			var stdout, stderr bytes.Buffer
			if code := run([]string{"mail", "check", tc.who}, &stdout, &stderr); code != tc.exit {
				t.Errorf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tc.exit, stdout.String(), stderr.String())
			}
			if reads := cityConfigReads.Load() - before; reads != 1 {
				t.Errorf("composed the city's config %d times, want once", reads)
			}
			// bd list reads the lasting records, where the closed sessions pile
			// up. The one with --all and no filter is the search for whoever ever
			// had the name, which reads them all by its nature. Every look-up has
			// two halves: typed records, and labeled ones that lost their type.
			for _, half := range []string{"--type=session", "--label=gc:session"} {
				live, closed := 0, 0
				for _, call := range calls() {
					switch {
					case !strings.HasPrefix(call, "list ") || !strings.Contains(call, half):
					case !strings.Contains(call, "--metadata-field") && strings.Contains(call, "--all"):
					case strings.Contains(call, "--status=closed"):
						closed++
					default:
						live++
					}
				}
				if live != tc.live || closed != tc.closed {
					t.Errorf("looked sessions up by %s %d times among the live and %d times among the closed, want %d and %d:\n%s",
						half, live, closed, tc.live, tc.closed, strings.Join(calls(), "\n"))
				}
			}
			// No record is read by its id a second time.
			asked := map[string]int{}
			for _, call := range calls() {
				byID := strings.HasPrefix(call, "show ") || strings.Contains(call, " id=") || strings.Contains(call, "--id ")
				if asked[call]++; byID && asked[call] == 2 {
					t.Errorf("asked bd %q again:\n%s", call, strings.Join(calls(), "\n"))
				}
			}
		})
	}
}

// nameTheSessionOfTheFakeBD makes the session of promptHookFakeBD the one of the
// configured named session worker.
func nameTheSessionOfTheFakeBD(t *testing.T) {
	t.Helper()
	changeTheFakeBD(t, `"alias":"worker"`, `"alias":"worker","configured_named_session":"true","configured_named_identity":"worker"`)
}

// changeTheFakeBD writes to the bd of this test's fixture and to no other. When
// the temporary folder has a colon in its name, PATH falls apart there, and the
// bd found on it is a real one of whoever runs the test.
func changeTheFakeBD(t *testing.T, old, changed string) {
	t.Helper()
	bd, err := exec.LookPath("bd")
	if err != nil {
		t.Fatal(err)
	}
	if own := filepath.Dir(t.TempDir()); !strings.HasPrefix(bd, own+string(filepath.Separator)) {
		t.Fatalf("the bd on PATH is %s, not one in the test's own folder %s", bd, own)
	}
	script := strings.Replace(promptHookFakeBD, old, changed, 1)
	if script == promptHookFakeBD {
		t.Fatalf("the fake bd has no %s", old)
	}
	if err := os.WriteFile(bd, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A listing reads the records of sessions nobody asked for. One that gc cannot
// decode must not keep the others from their mail.
func TestMailCheckReadsPastAnotherSessionsDamagedRecord(t *testing.T) {
	_, _ = promptHookCity(t)
	changeTheFakeBD(t, `case "$*" in
  version*)`, `case "$*" in
  list*--metadata-field*) ;;
  list*--type=session* | list*--label=gc:session*) echo '[{"id":"gcs-2","status":"open","issue_type":"session","labels":["gc:session"],"created_at":"not-a-time"}]'; exit ;;
esac
case "$*" in
  version*)`)
	var stdout, stderr bytes.Buffer
	code := run([]string{"mail", "check", "worker"}, &stdout, &stderr)
	if want := "1 unread message(s) for worker\n"; code != 0 || stdout.String() != want {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 0 and %q", code, stdout.String(), stderr.String(), want)
	}
}

// The rules that say whose mail an address reads, for every kind of address, in
// gc mail check with each of its flags and in gc mail inbox and count, which open
// the mailbox the same way.
func TestMailAddressesReadTheMailTheyAlwaysRead(t *testing.T) {
	clearGCEnv(t)
	disableManagedDoltRecoveryForTest(t)
	cityPath := t.TempDir()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_CITY_PATH", cityPath)
	t.Chdir(cityPath)
	appendAgent := func(name, dir, named string) string {
		return fmt.Sprintf("\n[[agent]]\nname = %q\ndir = %q\nprovider = \"claude\"\n%s", name, dir, named)
	}
	toml := "[workspace]\nname = \"demo\"\n\n[providers.claude]\ncommand = \"claude\"\n\n[[rigs]]\nname = \"r\"\npath = \"r\"\n" +
		appendAgent("mayor", "", "\n[[named_session]]\ntemplate = \"mayor\"\n") +
		appendAgent("idle", "", "\n[[named_session]]\ntemplate = \"idle\"\n") +
		appendAgent("builder", "r", "\n[[named_session]]\ntemplate = \"builder\"\ndir = \"r\"\n")
	for path, text := range map[string]string{"city.toml": toml, "r/README": ""} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(cityPath, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cityPath, path), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatal(err)
	}

	records, _, _ := unwrapBeadPolicyStore(store)
	ids := map[string]string{}
	addSession := func(key string, closed bool, metadata ...string) {
		t.Helper()
		// Half of them are passing records, which a store keeps apart. The city
		// makes none for a session, but its reads take in both kinds.
		b := beads.Bead{Ephemeral: len(ids)%2 == 0, Title: key, Type: session.BeadType, Labels: []string{session.LabelSession}, Metadata: map[string]string{}}
		for i := 0; i < len(metadata); i += 2 {
			b.Metadata[metadata[i]] = metadata[i+1]
		}
		made, err := records.Create(b)
		if err != nil {
			t.Fatal(err)
		}
		if closed {
			if err := store.Close(made.ID); err != nil {
				t.Fatal(err)
			}
		}
		ids[key] = made.ID
	}
	named := func(identity string) []string {
		return []string{"configured_named_session", "true", "configured_named_identity", identity}
	}
	addSession("mayor", false, append(named("mayor"), "alias", "mayor", "session_name", "mayor", "alias_history", "overseer")...)
	addSession("old mayor", true, "alias", "mayor", "session_name", "mayor")
	addSession("old idle", true, "alias", "idle", "session_name", "idle")
	addSession("builder", false, append(named("r/builder"), "alias", "r/builder", "session_name", "r--builder")...)
	addSession("gone", false, append(named("gone"), "alias", "gone", "session_name", "gone-1")...)
	addSession("sky", false, "alias", "sky", "session_name", "sky-1", "alias_history", "cloud,wind")
	addSession("cloud", false, "alias", "cloud", "session_name", "cloud-1")
	addSession("old wind", true, "alias", "wind", "session_name", "wind-1")
	addSession("no alias", false, "session_name", "plain-1")
	addSession("retired", true, "alias", "retired", "session_name", "retired-1")
	addSession("left", false, "alias", "twin", "session_name", "left-1")
	addSession("right", false, "alias", "twin", "session_name", "right-1")
	addSession("qualified", false, "alias", "r/runner", "session_name", "runner-1")

	sendTo := func(address, subject string) {
		t.Helper()
		if _, err := store.Create(beads.Bead{Title: subject, Description: "body", Type: "message", Status: "open", From: "human", Assignee: address, Ephemeral: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, address := range []string{
		"mayor", "overseer", "idle", "r/builder", "r--builder", "gone", "sky", "sky-1", "cloud", "cloud-1", "wind", "wind-1",
		"plain-1", "retired", "retired-1", "twin", "r/runner", "human", "nobody",
	} {
		sendTo(address, "to "+address)
	}
	for key, id := range ids {
		sendTo(id, "to the id of "+key)
	}

	for _, tc := range []struct {
		name, who string
		display   string   // the name the output uses
		mail      []string // the subjects without "to "
		refusal   string   // the error instead of any mail; %s stands for an id
	}{
		{name: "a named session", who: "mayor", display: "mayor", mail: []string{"mayor", "overseer", "the id of mayor"}},
		{name: "its id", who: ids["mayor"], display: "mayor", mail: []string{"mayor", "overseer", "the id of mayor"}},
		{name: "its id once it is closed: the mail of who has the name now too", who: ids["old mayor"], display: "mayor", mail: []string{"mayor", "overseer", "the id of mayor", "the id of old mayor"}},
		{name: "a named session that does not run", who: "idle", display: "idle", mail: []string{"idle", "the id of old idle"}},
		{name: "a named session of a rig", who: "r/builder", display: "r/builder", mail: []string{"r/builder", "r--builder", "the id of builder"}},
		{name: "its bare name", who: "builder", display: "r/builder", mail: []string{"r/builder", "r--builder", "the id of builder"}},
		{name: "a named session the city no longer configures", who: "gone", display: "gone", mail: []string{"gone", "the id of gone"}},
		{name: "an alias, with who has or had its former names", who: "sky", display: "sky", mail: []string{"sky", "sky-1", "the id of sky", "cloud", "cloud-1", "the id of cloud", "wind", "wind-1", "the id of old wind"}},
		{name: "a session name", who: "cloud-1", display: "cloud", mail: []string{"cloud", "cloud-1", "the id of cloud"}},
		{name: "a session with no alias", who: "plain-1", display: ids["no alias"], mail: []string{"plain-1", "the id of no alias"}},
		{name: "the last part of an alias", who: "runner", display: "r/runner", mail: []string{"r/runner", "the id of qualified"}},
		{name: "a person", who: "human", display: "human", mail: []string{"human"}},
		{name: "a former name", who: "overseer", refusal: `session not found: "overseer"`},
		{name: "a name that only a closed session has", who: "retired", refusal: `session not found: "retired"`},
		{name: "an unknown name", who: "nobody", refusal: `session not found: "nobody"`},
		{name: "a name two sessions have", who: "twin", refusal: `ambiguous session identifier: "twin" matches 2 sessions: ` + ids["left"] + " (twin), " + ids["right"] + " (twin)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gc := func(args ...string) (int, string, string) {
				var stdout, stderr bytes.Buffer
				code := run(args, &stdout, &stderr)
				t.Logf("gc %s: exit %d\n%s%s", strings.Join(args, " "), code, stdout.String(), stderr.String())
				return code, stdout.String(), stderr.String()
			}
			for _, args := range [][]string{
				{"mail", "check", tc.who},
				{"mail", "check", tc.who, "--inject"},
				{"mail", "check", tc.who, "--inject", "--hook-format", "codex"},
				{"mail", "inbox", tc.who, "--json"},
				{"mail", "count", tc.who},
			} {
				code, stdout, stderr := gc(args...)
				inject := slices.Contains(args, "--inject")
				if tc.refusal != "" {
					if want := "gc mail " + args[1] + ": " + tc.refusal + "\n"; !strings.HasSuffix(stderr, want) {
						t.Errorf("%v: stderr %q, want the end %q", args, stderr, want)
					}
					if (code == 0) != inject || (inject && stdout != "") {
						t.Errorf("%v: exit %d, stdout %q; want a refusal, or silence with --inject", args, code, stdout)
					}
					continue
				}
				if code != 0 {
					t.Errorf("%v: exit %d, want 0", args, code)
				}
				switch {
				case inject:
					if want := fmt.Sprintf("You have %d unread message(s).", len(tc.mail)); !strings.Contains(stdout, want) {
						t.Errorf("%v: stdout %q, want %q in it", args, stdout, want)
					}
				case args[1] == "check":
					if want := fmt.Sprintf("%d unread message(s) for %s\n", len(tc.mail), tc.display); stdout != want {
						t.Errorf("%v: stdout %q, want %q", args, stdout, want)
					}
				case args[1] == "count":
					if want := fmt.Sprintf("%d total, %d unread for %s\n", len(tc.mail), len(tc.mail), tc.display); stdout != want {
						t.Errorf("%v: stdout %q, want %q", args, stdout, want)
					}
				default:
					var inbox mailInboxJSONResult
					if err := json.Unmarshal([]byte(stdout), &inbox); err != nil {
						t.Fatal(err)
					}
					var got, want []string
					for _, m := range inbox.Messages {
						got = append(got, m.Subject)
					}
					for _, address := range tc.mail {
						want = append(want, "to "+address)
					}
					slices.Sort(got)
					slices.Sort(want)
					if !slices.Equal(got, want) || inbox.Recipient != tc.display {
						t.Errorf("%v: %q reads %q, want %q for %q", args, inbox.Recipient, got, want, tc.display)
					}
				}
			}
		})
	}
}

// listLogStore answers every list from rows, by its own reading of the question
// (it takes the tiers together, as the city's store does), and keeps the queries.
// A list without a name also gets err.
type listLogStore struct {
	beads.Store
	rows    []beads.Bead
	err     error
	queries []beads.ListQuery
}

func (s *listLogStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.queries = append(s.queries, q)
	q.TierMode = beads.TierBoth
	if len(q.Metadata) == 0 && s.err != nil {
		return nil, s.err
	}
	return beads.ApplyListQuery(s.rows, q), nil
}

// askedStore keeps what it was asked. While err is set, that is its only answer.
type askedStore struct {
	beads.Store
	asked []string
	err   error
}

func (s *askedStore) Get(id string) (beads.Bead, error) {
	s.asked = append(s.asked, "get "+id)
	if s.err != nil {
		return beads.Bead{}, s.err
	}
	return s.Store.Get(id)
}

func (s *askedStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.asked = append(s.asked, fmt.Sprintf("list %s %v %v live=%v", q.Status, q.IDs, q.Metadata, q.Live))
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.List(q)
}

// What a command has learned about a session it does not ask again, and it gets
// the answer the store gave. A failure is no answer, and a write ends them all.
func TestSessionListingStoreAsksEachQuestionOnce(t *testing.T) {
	closedByName := beads.ListQuery{Type: session.BeadType, Status: "closed", Metadata: map[string]string{"alias": "seat"}, TierMode: beads.TierBoth}
	ever := beads.ListQuery{Type: session.BeadType, IncludeClosed: true, TierMode: beads.TierBoth}
	byID := beads.ListQuery{IDs: []string{"s-old", "s-now"}, IncludeClosed: true, TierMode: beads.TierBoth, Live: true}
	for _, tc := range []struct {
		name string
		ask  func(beads.Store) (any, error)
		want string // the ids in the answer
	}{
		{"a session by id", func(s beads.Store) (any, error) { return s.Get("s-now") }, "s-now"},
		{"an id nobody has", func(s beads.Store) (any, error) { return s.Get("seat") }, ""},
		{"closed sessions by name", func(s beads.Store) (any, error) { return s.List(closedByName) }, "s-old"},
		{"all sessions", func(s beads.Store) (any, error) { return s.List(ever) }, "s-now s-old"},
		{"who was found, live", func(s beads.Store) (any, error) { return beads.HandlesFor(s).Live.List(byID) }, "s-now s-old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []beads.Bead{
				{ID: "s-now", Type: session.BeadType, Status: "open", Metadata: map[string]string{"alias": "seat"}},
				{ID: "s-old", Type: session.BeadType, Status: "closed", Metadata: map[string]string{"alias": "seat"}},
			}
			backing := &askedStore{Store: beads.NewMemStoreFrom(len(rows), rows, nil), err: errors.New("the store is away")}
			listing := &sessionListingStore{Store: backing}
			ask := func(times int) {
				t.Helper()
				before := len(backing.asked)
				answer, err := tc.ask(listing)
				var ids []string
				switch answer := answer.(type) {
				case beads.Bead:
					ids = append(ids, answer.ID)
				case []beads.Bead:
					for i, b := range answer {
						ids = append(ids, b.ID)
						answer[i] = beads.Bead{} // The answer is the caller's own.
					}
				}
				slices.Sort(ids)
				if got := strings.TrimSpace(strings.Join(ids, " ")); backing.err == nil && got != tc.want {
					t.Errorf("answer %q, want %q", got, tc.want)
				}
				if tc.want != "" && !errors.Is(err, backing.err) || tc.want == "" && err == nil {
					t.Errorf("error %v, want %v", err, backing.err)
				}
				if got := len(backing.asked) - before; got != times {
					t.Errorf("asked the store %d times, want %d: %v", got, times, backing.asked)
				}
			}
			ask(1)
			ask(1) // A failure was no answer.
			backing.err = nil
			ask(1)
			ask(0)
			ask(0)
			title := "changed"
			if err := listing.Update("s-now", beads.UpdateOpts{Title: &title}); err != nil {
				t.Fatal(err)
			}
			ask(1)
			ask(0)
		})
	}
}

func TestSessionListingAsksTheStoreAgainWhenItMust(t *testing.T) {
	byType := func(name string) beads.ListQuery {
		return beads.ListQuery{Type: session.BeadType, Metadata: map[string]string{"alias": name}}
	}
	byLabel := func(name string) beads.ListQuery {
		return beads.ListQuery{Label: session.LabelSession, Metadata: map[string]string{"alias": name}}
	}
	change := func(q beads.ListQuery, edit func(*beads.ListQuery)) beads.ListQuery {
		edit(&q)
		return q
	}
	row := func(id, name string, ephemeral bool) beads.Bead {
		return beads.Bead{ID: id, Type: session.BeadType, Labels: []string{session.LabelSession}, Status: "open", Ephemeral: ephemeral, Metadata: map[string]string{"alias": name}}
	}
	for _, tc := range []struct {
		name      string
		questions []beads.ListQuery
		err       error  // of a list without a name
		named     []bool // for every list the store sees: does it have the name
		fails     bool
	}{
		{"two names", []beads.ListQuery{byType("a"), byType("b"), byType("a")}, nil, []bool{false}, false},
		{"two names by label", []beads.ListQuery{byLabel("a"), byLabel("b"), byLabel("a")}, nil, []bool{false}, false},
		{"another status", []beads.ListQuery{byType("a"), change(byType("a"), func(q *beads.ListQuery) { q.Status, q.ExactStatus = "open", true })}, nil, []bool{false, false}, false},
		{"closed sessions", []beads.ListQuery{change(byType("a"), func(q *beads.ListQuery) { q.Status = "closed" }), change(byType("a"), func(q *beads.ListQuery) { q.IncludeClosed = true })}, nil, []bool{true, true}, false},
		{"a live read", []beads.ListQuery{byType("a"), change(byType("a"), func(q *beads.ListQuery) { q.Live = true })}, nil, []bool{false, true}, false},
		{"a limit", []beads.ListQuery{change(byType("b"), func(q *beads.ListQuery) { q.Limit = 1 })}, nil, []bool{true}, false},
		{"other records", []beads.ListQuery{change(byType("a"), func(q *beads.ListQuery) { q.Type = "task" })}, nil, []bool{true}, false},
		{"a listing that fails", []beads.ListQuery{byType("a"), byType("b")}, errors.New("a damaged record"), []bool{false, true, false, true}, false},
		{"a listing out of time", []beads.ListQuery{byType("a")}, context.DeadlineExceeded, []bool{false}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backing := &listLogStore{rows: []beads.Bead{row("s-1", "a", false), row("s-2", "b", true)}, err: tc.err}
			listing := &sessionListingStore{Store: backing}
			for _, q := range tc.questions {
				got, err := listing.List(q)
				if tc.fails {
					if !errors.Is(err, tc.err) {
						t.Errorf("List(%+v) error = %v, want %v", q, err, tc.err)
					}
					continue
				}
				direct, _ := (&listLogStore{rows: backing.rows}).List(q)
				if err != nil || !reflect.DeepEqual(got, direct) {
					t.Errorf("List(%+v) = %+v, %v; the store itself answers %+v", q, got, err, direct)
				}
			}
			var named []bool
			for _, q := range backing.queries {
				named = append(named, len(q.Metadata) > 0)
			}
			if !slices.Equal(named, tc.named) {
				t.Errorf("the store saw lists with a name %v, want %v", named, tc.named)
			}
		})
	}
}
