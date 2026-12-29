package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/session"
)

// slowBDProgram is what one bd program costs in the measurements below: what a
// call took on the box where claims were slow (0.9 s, nearly all of it waiting).
const slowBDProgram = time.Second

// slowBDCity is a city of its own store and seven rigs behind a stand-in bd. A
// real shell runs the generated query, and every bd program it starts costs
// slowBDProgram on the test's virtual clock. The session record lives in a file
// store, so gc's own reads of it start no bd, as on a city whose Dolt server
// answers.
type slowBDCity struct {
	dir       string
	rigs      []string
	logs      string
	runs      atomic.Int64
	sessionID string
	// failing holds, by store dir, how many of the next searches fail.
	failing map[string]*atomic.Int64
}

// slowBDScript answers for the store at GC_STORE_ROOT out of the files in its
// stand-in folder, which hold one ticket each:
//
//   - in-progress.json: the resume tier
//   - ready.json: the tier of open tickets already assigned to the worker
//   - routed.json: the routed tier
//   - wisps-open.json, wisps-in-progress.json: the short-lived records of that
//     status, whoever they are assigned to
//   - in-progress-again.json, ready-again.json, routed-again.json: the same tiers
//     from the second read on
//   - in-progress-fails-once, in-progress-fails and so on: bd exits 1 for the next
//     read of that tier, or for every one, and reports it as the real one does:
//     "bd list" on stderr, "bd ready --json" as an object on stdout
//   - taken, closed: the tickets another worker takes or closes right before the
//     claim's write
//   - show-ID.json: what became of a ticket after its store answered
//   - show-fails: the store does not answer for one ticket
//
// A show prints the ticket as its tier has it, and after a claim as the claim
// left it.
const slowBDScript = `#!/bin/sh
printf '%s %s\n' "$GC_STORE_ROOT" "$*" >> "$GC_TEST_BD_LOG"
here="$GC_STORE_ROOT/stand-in"
after() { printf '"status":"%s","assignee":"%s"' "$2" "$3" > "$here/after-$1"; }
tier() {
  if [ -e "$here/$1-fails" ] || rm "$here/$1-fails-once" 2>/dev/null; then
    if [ "$1" = in-progress ]; then echo "Error: the store is broken" >&2; else printf '{"error": "the store is broken", "schema_version": 1}'; fi
    exit 1
  fi
  if [ -e "$here/$1-was-read" ] && [ -e "$here/$1-again.json" ]; then cat "$here/$1-again.json"; exit 0; fi
  touch "$here/$1-was-read"
  cat "$here/$1.json" 2>/dev/null || printf '[]'
}
case "$*" in
  "update "*" --claim --json")
    if grep -qsx "$2" "$here/taken"; then
      after "$2" in_progress worker-2; echo "issue already claimed by worker-2" >&2; exit 1
    fi
    if grep -qsx "$2" "$here/closed"; then
      after "$2" closed ""; echo "issue not claimable: status closed" >&2; exit 1
    fi
    after "$2" in_progress "$BEADS_ACTOR"
    printf '[{"id":"%s","status":"in_progress","assignee":"%s","metadata":{"gc.routed_to":"worker"}}]' "$2" "$BEADS_ACTOR" ;;
  "show --json "*)
    if [ -e "$here/show-fails" ]; then echo "the store is broken" >&2; exit 1; fi
    row=$(cat "$here/show-$3.json" 2>/dev/null || grep -hs "\"$3\"" "$here"/routed*.json "$here"/ready*.json "$here"/in-progress*.json | head -n 1)
    if [ -e "$here/after-$3" ]; then row=$(printf '%s' "$row" | sed "s/\"status\":\"open\"/$(cat "$here/after-$3")/"); fi
    printf '%s' "$row" ;;
  *"--status in_progress --assignee=$GC_SESSION_ID "*) tier in-progress ;;
  "ready "*"--assignee=$GC_SESSION_ID "*) tier ready ;;
  "query "*"status=open "*) tier wisps-open ;;
  "query "*"status=in_progress "*) tier wisps-in-progress ;;
  *"--metadata-field gc.routed_to=worker"* | *"--metadata-field gc.routed_to=rig1/worker"*) tier routed ;;
  *) printf '[]' ;;
esac
`

func newSlowBDCity(t *testing.T) *slowBDCity {
	t.Helper()
	clearGCEnv(t)
	clearInheritedCityRoutingEnv(t)
	disableManagedDoltRecoveryForTest(t)
	c := &slowBDCity{dir: t.TempDir(), logs: t.TempDir(), failing: map[string]*atomic.Int64{}}
	toml := `[workspace]
name = "test-city"

[beads]
provider = "file"

[[agent]]
name = "worker"
scope = "city"
max_active_sessions = 3
`
	site := ""
	for i := 1; i <= 7; i++ {
		rig := filepath.Join(c.dir, fmt.Sprintf("rig%d", i))
		c.rigs = append(c.rigs, rig)
		toml += fmt.Sprintf("\n[[rigs]]\nname = %q\n", filepath.Base(rig))
		site += fmt.Sprintf("[[rig]]\nname = %q\npath = %q\n", filepath.Base(rig), rig)
	}
	for _, dir := range append([]string{c.dir}, c.rigs...) {
		if err := os.MkdirAll(filepath.Join(dir, "stand-in"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(c.dir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for path, body := range map[string]string{
		filepath.Join(c.dir, "city.toml"):        toml,
		filepath.Join(c.dir, ".gc", "site.toml"): site,
		filepath.Join(bin, "bd"):                 slowBDScript,
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_BIN", "")
	// A bd that neither door below charges for is caught in this log.
	t.Setenv("GC_TEST_BD_LOG", filepath.Join(c.logs, "uncharged"))
	t.Setenv("GC_CITY", c.dir)

	store, err := openCityStoreAt(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.Create(beads.Bead{
		Title:    "worker-1",
		Type:     session.BeadType,
		Labels:   []string{session.LabelSession},
		Metadata: map[string]string{"state": string(session.StateActive), "template": "worker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.sessionID = row.ID
	t.Setenv("GC_TEMPLATE", "worker")
	t.Setenv("GC_SESSION_ID", c.sessionID)
	t.Setenv("GC_SESSION_NAME", "test-city--worker-1")
	t.Setenv("GC_SESSION_ORIGIN", "ephemeral")

	query, write := hookStoreQuery, hookClaimCommandRunnerWithEnvContext
	t.Cleanup(func() { hookStoreQuery, hookClaimCommandRunnerWithEnvContext = query, write })
	hookStoreQuery = func(city, command, dir string, env []string) (string, error) {
		log := c.nextLog()
		env = append(removeEnvKey(append([]string(nil), env...), "GC_TEST_BD_LOG"), "GC_TEST_BD_LOG="+log)
		out, err := query(city, command, dir, env)
		<-time.After(time.Duration(len(readBDLog(t, log))) * slowBDProgram)
		if left := c.failing[dir]; left != nil && left.Add(-1) >= 0 {
			return "", errTestStoreTimeout
		}
		return out, err
	}
	hookClaimCommandRunnerWithEnvContext = func(ctx context.Context, env map[string]string) beads.CommandRunner {
		return func(dir, name string, args ...string) ([]byte, error) {
			log := c.nextLog()
			charged := map[string]string{}
			for k, v := range env {
				charged[k] = v
			}
			charged["GC_TEST_BD_LOG"] = log
			out, err := write(ctx, charged)(dir, name, args...)
			<-time.After(time.Duration(len(readBDLog(t, log))) * slowBDProgram)
			return out, err
		}
	}
	return c
}

func (c *slowBDCity) nextLog() string {
	return filepath.Join(c.logs, fmt.Sprintf("run-%03d", c.runs.Add(1)))
}

// readBDLog returns one line per bd program: its store root and its arguments.
func readBDLog(t *testing.T, path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("reading the bd log: %v", err)
		}
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (c *slowBDCity) put(t *testing.T, store, file, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(store, "stand-in", file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// failNext makes the next searches of store fail.
func (c *slowBDCity) failNext(store string, searches int64) {
	c.failing[store] = &atomic.Int64{}
	c.failing[store].Store(searches)
}

// slowBDRun is one gc hook call on the slow city.
type slowBDRun struct {
	took     time.Duration
	programs []string
	code     int
	stdout   string
	stderr   string
}

func (c *slowBDCity) hook(t *testing.T, opts hookCommandOptions) slowBDRun {
	t.Helper()
	var run slowBDRun
	synctest.Test(t, func(*testing.T) {
		var stdout, stderr bytes.Buffer
		start := time.Now()
		run.code = cmdHookWithOptions(nil, opts, &stdout, &stderr)
		run.took = time.Since(start)
		run.stdout, run.stderr = stdout.String(), stderr.String()
	})
	if extra := readBDLog(t, filepath.Join(c.logs, "uncharged")); len(extra) != 0 {
		t.Fatalf("bd programs ran without being charged, so the time is too short:\n%s", strings.Join(extra, "\n"))
	}
	for i := int64(1); i <= c.runs.Load(); i++ {
		run.programs = append(run.programs, readBDLog(t, filepath.Join(c.logs, fmt.Sprintf("run-%03d", i)))...)
	}
	t.Logf("gc hook: %d bd programs, %s", len(run.programs), run.took)
	return run
}

func (r slowBDRun) claimed(t *testing.T) hookClaimJSONResult {
	t.Helper()
	var result hookClaimJSONResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &result); err != nil {
		t.Fatalf("claim result %q (exit %d): %v; stderr=%s", r.stdout, r.code, err, r.stderr)
	}
	return result
}

// count is how many bd programs ran against store with want in their arguments.
func (r slowBDRun) count(store, want string) int {
	n := 0
	for _, line := range r.programs {
		if strings.HasPrefix(line, store+" ") && strings.Contains(line, want) {
			n++
		}
	}
	return n
}

func routedTicket(id string, priority int) string {
	return fmt.Sprintf(`[{"id":%q,"status":"open","priority":%d,"metadata":{"gc.routed_to":"worker"}}]`, id, priority)
}

// routedRead is in the arguments of one program of each whole search of a store.
const routedRead = "gc.routed_to=worker"

// The measurement this search was made for. Asking the eight stores one after
// the other, and the chosen one twice, this claim took 81 bd programs and 81
// seconds.
func TestHookClaimAcrossEightStoresTakesSeconds(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[6], "routed.json", routedTicket("rg-1", 1))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "rg-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want rg-1 claimed; stderr=%s", got, run.stderr)
	}
	if run.took >= 25*time.Second {
		t.Errorf("the claim took %s, want under 25s", run.took)
	}
	// Nine in each of the seven stores without work, seven in the last rig, and
	// five for the claim itself.
	if len(run.programs) > 75 {
		t.Errorf("the claim started %d bd programs, want at most 75", len(run.programs))
	}
}

func TestHookSearchWithoutWorkAsksEachStoreOnce(t *testing.T) {
	c := newSlowBDCity(t)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
		t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
	}
	if run.took >= 25*time.Second {
		t.Errorf("the search took %s, want under 25s", run.took)
	}
	for _, store := range append([]string{c.dir}, c.rigs...) {
		if n := run.count(store, routedRead); n != 1 {
			t.Errorf("%s was searched %d times, want once", store, n)
		}
	}
}

func TestHookDiscoveryAsksTheStoresSideBySide(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[6], "routed.json", routedTicket("rg-1", 1))

	run := c.hook(t, hookCommandOptions{})

	if run.code != 0 || !strings.Contains(run.stdout, "rg-1") {
		t.Fatalf("gc hook = %d %q, want rg-1; stderr=%s", run.code, run.stdout, run.stderr)
	}
	if run.took >= 25*time.Second {
		t.Errorf("the search took %s, want under 25s", run.took)
	}
}

// A worker that comes back to its own ticket must not make the rig stores work,
// not even for a program that is stopped early.
func TestHookClaimResumeStartsNothingInTheRigStores(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "in-progress.json", fmt.Sprintf(`[{"id":"tc-1","status":"in_progress","assignee":%q,"metadata":{"gc.routed_to":"worker"}}]`, c.sessionID))
	c.put(t, c.rigs[0], "routed.json", routedTicket("ra-1", 0))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != "existing_assignment" {
		t.Fatalf("claim = %+v, want tc-1 resumed; stderr=%s", got, run.stderr)
	}
	for _, rig := range c.rigs {
		if n := run.count(rig, ""); n != 0 {
			t.Errorf("a resume started %d bd programs in %s, want none", n, rig)
		}
	}
}

// The best ticket went to another worker after its store answered. The claim's
// write refuses it, and only that one store is asked again. Then the choice is
// made anew, with the answers the other stores have already given.
func TestHookClaimLostAtTheWriteAsksThatOneStoreAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		// again is what the store of the lost ticket answers the second time.
		again, taken, want string
	}{
		{name: "nothing is left there", again: "[]", taken: "rb-1\n", want: "rf-1"},
		{name: "its next ticket is the most urgent", again: routedTicket("rb-2", 1), taken: "rb-1\n", want: "rb-2"},
		{name: "its next ticket is less urgent than another store's", again: routedTicket("rb-2", 3), taken: "rb-1\n", want: "rf-1"},
		{name: "its next ticket is lost too", again: routedTicket("rb-2", 1), taken: "rb-1\nrb-2\n", want: "rf-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			c.put(t, c.rigs[1], "routed.json", routedTicket("rb-1", 0))
			c.put(t, c.rigs[1], "routed-again.json", tc.again)
			c.put(t, c.rigs[1], "taken", tc.taken)
			c.put(t, c.rigs[5], "routed.json", routedTicket("rf-1", 2))

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.BeadID != tc.want || got.Reason != "claimed" {
				t.Fatalf("claim = %+v, want %s claimed; stderr=%s", got, tc.want, run.stderr)
			}
			if n := run.count(c.rigs[1], "update rb-1 --claim"); n != 1 {
				t.Fatalf("the taken ticket was tried %d times, want once: this test must lose it at the write", n)
			}
			for _, store := range append([]string{c.dir}, c.rigs...) {
				want := 1
				if store == c.rigs[1] {
					want = 2
				}
				if n := run.count(store, routedRead); n != want {
					t.Errorf("%s was searched %d times, want %d", store, n, want)
				}
			}
		})
	}
}

// Two workers of one pool start together and both see the same first ticket,
// because a query can answer with a single one. The loser takes the second.
func TestHookClaimLoserTakesTheNextTicketOfItsOwnStore(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "routed.json", routedTicket("tc-1", 1))
	c.put(t, c.dir, "routed-again.json", routedTicket("tc-2", 1))
	c.put(t, c.dir, "taken", "tc-1\n")

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true, DrainAck: true})

	if got := run.claimed(t); got.BeadID != "tc-2" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want tc-2 claimed; stderr=%s", got, run.stderr)
	}
	for _, rig := range c.rigs {
		if n := run.count(rig, routedRead); n != 1 {
			t.Errorf("%s was searched %d times, want once: only the loser's store is asked again", rig, n)
		}
	}
}

// A ticket can change between its store's answer and the claim, which may be a
// whole search later. The claim looks at it once more and writes nothing on a
// ticket that is no longer this worker's to take.
func TestHookClaimLooksAtTheTicketRightBeforeTheWrite(t *testing.T) {
	const routedHere = `"metadata":{"gc.routed_to":"worker"}`
	for _, tc := range []struct{ name, now string }{
		{"on hold", `"status":"open","labels":["hold:external"],` + routedHere},
		{"routed to another agent", `"status":"open","metadata":{"gc.routed_to":"reviewer"}`},
		{"no longer routed", `"status":"open"`},
		{"blocked", `"status":"open","dependencies":[{"id":"tc-0","status":"in_progress","dependency_type":"blocks"}],` + routedHere},
		{"blocked by a conditional edge", `"status":"open","dependencies":[{"id":"tc-0","status":"open","dependency_type":"conditional-blocks"}],` + routedHere},
		{"deferred", `"status":"open","defer_until":"2999-01-01T00:00:00Z",` + routedHere},
		{"closed", `"status":"closed",` + routedHere},
		{"taken", `"status":"in_progress","assignee":"worker-2",` + routedHere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			c.put(t, c.dir, "routed.json", routedTicket("tc-1", 1))
			c.put(t, c.dir, "routed-again.json", "[]")
			c.put(t, c.dir, "show-tc-1.json", `[{"id":"tc-1",`+tc.now+`}]`)

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
				t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
			}
			if n := run.count(c.dir, "update tc-1"); n != 0 {
				t.Errorf("the ticket was written %d times, want never:\n%s", n, strings.Join(run.programs, "\n"))
			}
			if n := run.count(c.dir, "show --json tc-1"); n != 1 {
				t.Errorf("the ticket was looked at %d times, want once", n)
			}
		})
	}
}

// A blocker that does not hold the ticket back must not stop its claim: the look
// is never stricter than the query that served the ticket.
func TestHookClaimLookLetsAServedTicketPass(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "routed.json", routedTicket("tc-1", 1))
	c.put(t, c.dir, "show-tc-1.json", `[{"id":"tc-1","status":"open","labels":["needs-mayor"],"dependencies":[`+
		`{"id":"tc-2","status":"closed","dependency_type":"blocks"},{"id":"tc-3","status":"pinned","dependency_type":"blocks"},`+
		`{"id":"tc-4","status":"open","dependency_type":"waits-for"},{"id":"tc-5","status":"open","dependency_type":"parent-child"},`+
		`{"id":"tc-6","status":"closed","dependency_type":"conditional-blocks"}],`+
		`"metadata":{"gc.routed_to":"worker"}}]`)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want tc-1 claimed; stderr=%s", got, run.stderr)
	}
}

// The look judges a ticket's fields. What its text says is no answer about it.
func TestHookClaimLookDoesNotReadTheTicketsText(t *testing.T) {
	for _, tc := range []struct{ name, tier, now, reason string }{
		{"fresh", "routed.json", `"status":"open","metadata":{"gc.routed_to":"worker"}`, "claimed"},
		{"resumed", "in-progress.json", `"status":"in_progress","assignee":"ME"`, "existing_assignment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			now := strings.ReplaceAll(tc.now, "ME", c.sessionID)
			c.put(t, c.dir, tc.tier, `[{"id":"tc-1",`+now+`}]`)
			c.put(t, c.dir, "show-tc-1.json", `[{"id":"tc-1","title":"Investigate No ready work found",`+now+`}]`)

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != tc.reason {
				t.Fatalf("claim = %+v, want tc-1 %s; stderr=%s", got, tc.reason, run.stderr)
			}
		})
	}
}

// A work_query of the city's own may leave the assignee out of its rows. The
// look then finds the worker's own ticket in progress. It is taken up again, and
// no second ticket is claimed beside it.
func TestHookClaimTakesUpItsOwnTicketThatTheQueryServedAsFree(t *testing.T) {
	c := newSlowBDCity(t)
	c.setAgent(t, `scope = "city"`, `scope = "city"
work_query = "bd ready --metadata-field gc.routed_to=worker --json"`)
	c.put(t, c.dir, "routed.json", `[{"id":"tc-1","status":"in_progress","metadata":{"gc.routed_to":"worker"}},{"id":"tc-2","status":"open","metadata":{"gc.routed_to":"worker"}}]`)
	c.put(t, c.dir, "show-tc-1.json", fmt.Sprintf(`[{"id":"tc-1","assignee":%q,"status":"in_progress","metadata":{"gc.routed_to":"worker"}}]`, c.sessionID))
	c.put(t, c.dir, "show-tc-2.json", `[{"id":"tc-2","status":"open","metadata":{"gc.routed_to":"worker"}}]`)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "tc-1" || got.Action != "work" {
		t.Fatalf("claim = %+v, want the worker's own ticket tc-1; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.dir, "update tc-2"); n != 0 {
		t.Errorf("a second ticket was written %d times, want never", n)
	}
}

// When the store does not say what became of the ticket, nothing is written and
// the worker is not told that there is no work.
func TestHookClaimWithoutALookWritesNothingAndDoesNotDrain(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "routed.json", routedTicket("tc-1", 1))
	c.put(t, c.dir, "show-fails", "")

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true, DrainAck: true})

	if run.code != 1 || run.stdout != "" {
		t.Fatalf("gc hook = %d %q, want exit 1 and no result; stderr=%s", run.code, run.stdout, run.stderr)
	}
	if n := run.count(c.dir, "update tc-1"); n != 0 {
		t.Errorf("the ticket was written %d times, want never", n)
	}
}

// A worker's own ticket in a rig store changed while the other stores answered.
// It is not served again, and that store's next ticket is.
func TestHookClaimDoesNotResumeATicketThatChangedMeanwhile(t *testing.T) {
	for _, tc := range []struct{ name, now string }{
		{"on hold", `"status":"in_progress","assignee":"ME","labels":["hold:mayor"]`},
		{"blocked by a ticket", `"status":"in_progress","assignee":"ME","dependencies":[{"id":"rc-0","status":"open","dependency_type":"blocks"}]`},
		{"status blocked", `"status":"blocked","assignee":"ME"`},
		{"status deferred", `"status":"deferred","assignee":"ME"`},
		{"given back", `"status":"open","assignee":"ME"`},
		{"closed", `"status":"closed","assignee":"ME"`},
		{"another worker's", `"status":"in_progress","assignee":"worker-2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			c.put(t, c.rigs[2], "in-progress.json", fmt.Sprintf(`[{"id":"rc-1","status":"in_progress","assignee":%q}]`, c.sessionID))
			c.put(t, c.rigs[2], "in-progress-again.json", "[]")
			c.put(t, c.rigs[2], "show-rc-1.json", `[{"id":"rc-1",`+strings.ReplaceAll(tc.now, "ME", c.sessionID)+`}]`)
			c.put(t, c.rigs[2], "routed.json", routedTicket("rc-2", 1))

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.BeadID != "rc-2" || got.Reason != "claimed" {
				t.Fatalf("claim = %+v, want rc-2 claimed; stderr=%s", got, run.stderr)
			}
		})
	}
}

// An open ticket that is already assigned to the worker goes the same way as a
// fresh one: a look before the write, and its store once more when it is lost.
func TestHookClaimOfAnAssignedOpenTicket(t *testing.T) {
	for _, tc := range []struct {
		name string
		// show is what became of the ticket, empty when nothing did.
		show, taken string
		want        hookClaimJSONResult
		writes      int
	}{
		{name: "unchanged", want: hookClaimJSONResult{BeadID: "tc-1", Reason: "ready_assignment"}, writes: 1},
		{name: "already in progress", show: `[{"id":"tc-1","assignee":"ME","status":"in_progress"}]`, want: hookClaimJSONResult{BeadID: "tc-1", Reason: "ready_assignment"}, writes: 1},
		{name: "on hold", show: `[{"id":"tc-1","assignee":"ME","status":"open","labels":["hold:mayor"]}]`, want: hookClaimJSONResult{BeadID: "tc-2", Reason: "claimed"}},
		{name: "another worker's", show: `[{"id":"tc-1","assignee":"worker-2","status":"open"}]`, want: hookClaimJSONResult{BeadID: "tc-2", Reason: "claimed"}},
		{name: "lost at the write", taken: "tc-1\n", want: hookClaimJSONResult{BeadID: "tc-2", Reason: "claimed"}, writes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			c.put(t, c.dir, "ready.json", fmt.Sprintf(`[{"id":"tc-1","assignee":%q,"status":"open"}]`, c.sessionID))
			c.put(t, c.dir, "ready-again.json", "[]")
			c.put(t, c.dir, "routed.json", routedTicket("tc-2", 1))
			c.put(t, c.dir, "taken", tc.taken)
			if tc.show != "" {
				c.put(t, c.dir, "show-tc-1.json", strings.ReplaceAll(tc.show, "ME", c.sessionID))
			}

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.BeadID != tc.want.BeadID || got.Reason != tc.want.Reason {
				t.Fatalf("claim = %+v, want %s %s; stderr=%s", got, tc.want.BeadID, tc.want.Reason, run.stderr)
			}
			if n := run.count(c.dir, "update tc-1 --claim"); n != tc.writes {
				t.Errorf("tc-1 was written %d times, want %d", n, tc.writes)
			}
		})
	}
}

// A mail stays at its address when the worker it was written to is gone, and the
// next worker of the same place has that address too. It is no work, so it must
// not end the search before the lane's own ticket is found.
func TestHookClaimTakesTheTicketBehindOldMail(t *testing.T) {
	for _, tc := range []struct{ name, file, status string }{
		{name: "unread", file: "wisps-open.json", status: "open"},
		{name: "in progress", file: "wisps-in-progress.json", status: "in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newSlowBDCity(t)
			c.put(t, c.dir, tc.file, fmt.Sprintf(`[{"id":"tc-mail","issue_type":"message","ephemeral":true,"assignee":%q,"status":%q}]`, c.sessionID, tc.status))
			c.put(t, c.dir, "routed.json", routedTicket("tc-1", 1))

			run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

			if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != "claimed" {
				t.Fatalf("claim = %+v, want tc-1 claimed; stderr=%s", got, run.stderr)
			}
			if n := run.count(c.dir, "update tc-mail"); n != 0 {
				t.Errorf("the mail was written %d times, want none", n)
			}
		})
	}
}

// A ticket closed after its store answered is gone, not a failure: the call ends
// as any search without work does.
func TestHookClaimOfATicketClosedMeanwhileDrains(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[1], "routed.json", routedTicket("rb-1", 0))
	c.put(t, c.rigs[1], "routed-again.json", "[]")
	c.put(t, c.rigs[1], "closed", "rb-1\n")

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if n := run.count(c.rigs[1], "update rb-1 --claim"); n != 1 {
		t.Fatalf("the closed ticket was tried %d times, want once: this test must lose it at the write", n)
	}
	if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
		t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
	}
}

// asRigWorker makes the city's worker one of rig1. Its list names the rig store
// twice: as the store of its rig and as its own work dir.
func (c *slowBDCity) asRigWorker(t *testing.T) {
	t.Helper()
	c.setAgent(t, `scope = "city"`, `dir = "rig1"`)
	t.Setenv("GC_TEMPLATE", "rig1/worker")
	t.Setenv("GC_AGENT", "rig1/worker-1")
}

// dropRigs leaves the city's own store as its only one.
func (c *slowBDCity) dropRigs(t *testing.T) {
	t.Helper()
	toml, err := os.ReadFile(filepath.Join(c.dir, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	city, _, _ := strings.Cut(string(toml), "\n[[rigs]]")
	for path, body := range map[string]string{"city.toml": city, filepath.Join(".gc", "site.toml"): ""} {
		if err := os.WriteFile(filepath.Join(c.dir, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c.rigs = nil
}

// setAgent replaces a line of the worker's entry in city.toml.
func (c *slowBDCity) setAgent(t *testing.T, line, with string) {
	t.Helper()
	toml, err := os.ReadFile(filepath.Join(c.dir, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(toml), line, with, 1)
	if err := os.WriteFile(filepath.Join(c.dir, "city.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHookSearchOfARigWorkerAsksItsRigStoreOnce(t *testing.T) {
	c := newSlowBDCity(t)
	c.asRigWorker(t)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
		t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
	}
	for _, store := range []string{c.rigs[0], c.dir} {
		if n := run.count(store, "gc.routed_to=rig1/worker"); n != 1 {
			t.Errorf("%s was searched %d times, want once:\n%s", store, n, strings.Join(run.programs, "\n"))
		}
	}
}

func TestHookClaimOfARigWorkerTriesALostTicketOnce(t *testing.T) {
	c := newSlowBDCity(t)
	c.asRigWorker(t)
	c.put(t, c.rigs[0], "routed.json", rigTicket("ra-1", 1))
	c.put(t, c.rigs[0], "routed-again.json", "[]")
	c.put(t, c.rigs[0], "taken", "ra-1\n")

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
		t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[0], "update ra-1 --claim"); n != 1 {
		t.Errorf("the taken ticket was tried %d times, want once:\n%s", n, strings.Join(run.programs, "\n"))
	}
}

// rigTicket is a ticket routed to rig1's worker.
func rigTicket(id string, priority int) string {
	return strings.ReplaceAll(routedTicket(id, priority), "worker", "rig1/worker")
}

// The worker's own store fails once, as a time-out under load does. Its own
// ticket waits there, so no other store's ticket may be taken before the own
// store was asked again.
func TestHookAsksItsOwnFailedStoreAgainBeforeAnotherStoresTicket(t *testing.T) {
	for _, claim := range []bool{true, false} {
		t.Run(fmt.Sprintf("claim=%v", claim), func(t *testing.T) {
			c := newSlowBDCity(t)
			c.asRigWorker(t)
			c.put(t, c.rigs[0], "in-progress.json", fmt.Sprintf(`[{"id":"ra-1","status":"in_progress","assignee":%q,"metadata":{"gc.routed_to":"rig1/worker"}}]`, c.sessionID))
			c.put(t, c.dir, "routed.json", rigTicket("tc-1", 0))
			c.failNext(c.rigs[0], 1)

			run := c.hook(t, hookCommandOptions{Claim: claim, JSON: claim})

			if !strings.Contains(run.stdout, "ra-1") || strings.Contains(run.stdout, "tc-1") {
				t.Fatalf("gc hook = %d %q, want the own ticket ra-1; stderr=%s", run.code, run.stdout, run.stderr)
			}
			if n := run.count(c.dir, ""); n != 0 {
				t.Errorf("the city store was asked %d times, want never: the own store answered at the second try", n)
			}
		})
	}
}

// The generated query itself says that one of its bd programs failed, so the own
// store gets its second try for that too.
func TestHookAsksItsOwnStoreAgainWhenOneOfItsTiersFailed(t *testing.T) {
	for _, tc := range []struct {
		claim  bool
		failed []string
	}{
		{true, []string{"in-progress"}},
		{false, []string{"in-progress"}},
		{true, []string{"in-progress", "ready", "routed"}},
		{false, []string{"in-progress", "ready", "routed"}},
	} {
		t.Run(fmt.Sprintf("claim=%v, %s", tc.claim, strings.Join(tc.failed, " and ")), func(t *testing.T) {
			c := newSlowBDCity(t)
			c.asRigWorker(t)
			c.put(t, c.rigs[0], "in-progress.json", fmt.Sprintf(`[{"id":"ra-1","status":"in_progress","assignee":%q,"metadata":{"gc.routed_to":"rig1/worker"}}]`, c.sessionID))
			for _, tier := range tc.failed {
				c.put(t, c.rigs[0], tier+"-fails-once", "")
			}
			c.put(t, c.dir, "routed.json", rigTicket("tc-1", 0))

			run := c.hook(t, hookCommandOptions{Claim: tc.claim, JSON: tc.claim})

			if !strings.Contains(run.stdout, "ra-1") || strings.Contains(run.stdout, "tc-1") {
				t.Fatalf("gc hook = %d %q, want the own ticket ra-1; stderr=%s", run.code, run.stdout, run.stderr)
			}
			if n := run.count(c.dir, ""); n != 0 {
				t.Errorf("the city store was asked %d times, want never: the own store answered at the second try", n)
			}
		})
	}
}

// A store that keeps failing for a tier has answered with that. When a claim
// loses its ticket, only the store of that ticket is asked again.
func TestHookClaimLostBesideAnOwnStoreThatAlwaysFails(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "in-progress-fails", "")
	c.put(t, c.rigs[1], "routed.json", routedTicket("rb-1", 0))
	c.put(t, c.rigs[1], "routed-again.json", "[]")
	c.put(t, c.rigs[1], "taken", "rb-1\n")
	c.put(t, c.rigs[5], "routed.json", routedTicket("rf-1", 2))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "rf-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want rf-1 claimed; stderr=%s", got, run.stderr)
	}
	for _, store := range append([]string{c.dir}, c.rigs...) {
		want := 1
		if store == c.dir || store == c.rigs[1] {
			want = 2
		}
		if n := run.count(store, routedRead); n != want {
			t.Errorf("%s was searched %d times, want %d", store, n, want)
		}
	}
}

// A bd without one of the query's flags, or a store that bd cannot open, fails for
// the same tier every time. Its worker must still end: with a drain, after one
// more try of the own store and none of the others.
func TestHookOfAStoreWithATierThatAlwaysFailsStillEnds(t *testing.T) {
	for _, tc := range []struct {
		claim, rigWorker, noRigs bool
		fails, tiers             string
	}{
		{claim: true, rigWorker: true, fails: "in-progress", tiers: "in-progress"},
		{claim: true, fails: "in-progress", tiers: "in-progress"},
		{claim: true, rigWorker: true, fails: "ready", tiers: "assigned"},
		{rigWorker: true, fails: "in-progress", tiers: "in-progress"},
		{fails: "ready", tiers: "assigned"},
		{claim: true, noRigs: true, fails: "in-progress", tiers: "in-progress"},
		{noRigs: true, fails: "ready", tiers: "assigned"},
	} {
		t.Run(fmt.Sprintf("claim=%v, rig worker=%v, no rigs=%v, %s", tc.claim, tc.rigWorker, tc.noRigs, tc.fails), func(t *testing.T) {
			c := newSlowBDCity(t)
			own, routed := c.dir, routedRead
			if tc.noRigs {
				c.dropRigs(t)
			}
			if tc.rigWorker {
				c.asRigWorker(t)
				own, routed = c.rigs[0], "gc.routed_to=rig1/worker"
			}
			c.put(t, own, tc.fails+"-fails", "")

			run := c.hook(t, hookCommandOptions{Claim: tc.claim, JSON: tc.claim})

			if tc.claim {
				if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
					t.Errorf("claim = %+v, want a no_work drain", got)
				}
			} else if run.code != 1 || run.stdout != "" {
				t.Errorf("gc hook = %d %q, want discovery's no-work answer: exit 1 and nothing on stdout", run.code, run.stdout)
			}
			if !strings.Contains(run.stderr, "warning: found no work") || !strings.Contains(run.stderr, tc.tiers) {
				t.Errorf("stderr = %q, want a warning that names the tier %s", run.stderr, tc.tiers)
			}
			for _, store := range append([]string{c.dir}, c.rigs...) {
				want := 1
				switch {
				case store == own:
					want = 2
				case tc.rigWorker && store != c.dir:
					want = 0
				}
				if n := run.count(store, routed); n != want {
					t.Errorf("%s was searched %d times, want %d", store, n, want)
				}
			}
			if run.took >= 45*time.Second {
				t.Errorf("the search took %s, want under 45s", run.took)
			}
			evts, err := events.ReadFiltered(filepath.Join(c.dir, ".gc", "events.jsonl"), events.Filter{Type: events.SessionWorkQueryFailed})
			if err != nil || len(evts) != 1 || !strings.HasSuffix(evts[0].Message, ": "+tc.tiers) {
				t.Errorf("work-query failure events = %+v (%v), want one that names the tier %s", evts, err, tc.tiers)
			}
		})
	}
}

// What the own store did find is served: the query cannot tell a passing fault
// from a tier that always fails, and a worker of such a store needs its tickets.
// Its own ticket in progress comes with the next claim.
func TestHookServesTheOwnStoresFreshTicketBehindAFailedTier(t *testing.T) {
	c := newSlowBDCity(t)
	c.asRigWorker(t)
	c.put(t, c.rigs[0], "in-progress-fails", "")
	c.put(t, c.rigs[0], "routed.json", rigTicket("ra-2", 1))
	c.put(t, c.dir, "routed.json", rigTicket("tc-1", 2))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "ra-2" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want ra-2 claimed; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[0], "gc.routed_to=rig1/worker"); n != 1 {
		t.Errorf("the own store was searched %d times, want once", n)
	}
}

// A tier that always fails in another store is that store's matter: the worker
// goes on as if the store had no ticket, as it did before.
func TestHookPassesOverAnotherStoresFailedTier(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[0], "in-progress-fails", "")
	c.put(t, c.rigs[6], "routed.json", routedTicket("rg-1", 1))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "rg-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want rg-1 claimed; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[0], routedRead); n != 1 {
		t.Errorf("the failed rig store was searched %d times, want once", n)
	}
}

// The words of bd's no-work line in one ticket's title hid every ticket of the
// answer, and the worker drained.
func TestHookClaimsATicketThatNamesBDsNoWorkLine(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.dir, "routed.json", `[{"id":"tc-1","title":"bd prints No ready work found twice","status":"open","priority":1,"metadata":{"gc.routed_to":"worker"}},{"id":"tc-2","status":"open","priority":2,"metadata":{"gc.routed_to":"worker"}}]`)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want tc-1 claimed; stderr=%s", got, run.stderr)
	}
}

// One retry, then another store's ticket is taken as before.
func TestHookTakesAnotherStoresTicketWhenItsOwnStoreFailsTwice(t *testing.T) {
	c := newSlowBDCity(t)
	c.asRigWorker(t)
	c.put(t, c.dir, "routed.json", rigTicket("tc-1", 0))
	c.failNext(c.rigs[0], 2)

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "tc-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want tc-1 claimed; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[0], "gc.routed_to=rig1/worker"); n != 2 {
		t.Errorf("the own store was asked %d times, want twice", n)
	}
}

// scriptedStores answers by store dir and records who was asked. It is safe for
// a search that asks side by side.
type scriptedStores struct {
	mu      sync.Mutex
	answers map[string][]hookRunnerAnswer
	asked   map[string]int
}

func (s *scriptedStores) run(_, dir string, _ []string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked == nil {
		s.asked = map[string]int{}
	}
	n := s.asked[dir]
	s.asked[dir]++
	script := s.answers[dir]
	if len(script) == 0 {
		return "[]", nil
	}
	answer := script[min(n, len(script)-1)]
	return answer.out, answer.err
}

// withoutHookRetryPause takes the pause before a failed store is asked again out
// of a test that runs on the real clock.
func withoutHookRetryPause(t *testing.T) {
	t.Helper()
	pause := hookClaimQueryRetryInterval
	hookClaimQueryRetryInterval = 0
	t.Cleanup(func() { hookClaimQueryRetryInterval = pause })
}

func TestHookStoreSearchKeepsAnswersAndAsksAFailedStoreAgain(t *testing.T) {
	withoutHookRetryPause(t)
	stores := []hookStore{{dir: "own"}, {dir: "riga"}, {dir: "rigb"}}
	fails := hookRunnerAnswer{err: errTestStoreTimeout}
	empty := hookRunnerAnswer{out: "[]"}
	for _, tc := range []struct {
		name    string
		answers map[string][]hookRunnerAnswer
		// firstFails: the first walk ends with the own store's error.
		firstFails bool
		// walks holds, after each walk, how often every store has been asked.
		walks []map[string]int
	}{
		{
			name:  "every store answered",
			walks: []map[string]int{{"own": 1, "riga": 1, "rigb": 1}, {"own": 1, "riga": 1, "rigb": 1}},
		},
		{
			name:    "a rig store failed",
			answers: map[string][]hookRunnerAnswer{"rigb": {fails, empty}},
			walks:   []map[string]int{{"own": 1, "riga": 1, "rigb": 1}, {"own": 1, "riga": 1, "rigb": 2}, {"own": 1, "riga": 1, "rigb": 2}},
		},
		{
			name:    "the own store failed once and got its second try at once",
			answers: map[string][]hookRunnerAnswer{"own": {fails, empty}},
			walks:   []map[string]int{{"own": 2, "riga": 1, "rigb": 1}, {"own": 2, "riga": 1, "rigb": 1}},
		},
		{
			name:       "the own store failed twice, so the next walk is a new search",
			answers:    map[string][]hookRunnerAnswer{"own": {fails, fails, fails, empty}},
			firstFails: true,
			walks:      []map[string]int{{"own": 2, "riga": 1, "rigb": 1}, {"own": 3, "riga": 2, "rigb": 2}, {"own": 4, "riga": 3, "rigb": 3}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedStores{answers: tc.answers}
			search := newHookStoreSearch("q", stores, s.run)
			for i, want := range tc.walks {
				_, _, err := bestStoreWithWork("q", stores, stores[0], search.ask)
				if i == 0 && tc.firstFails != errors.Is(err, errTestStoreTimeout) {
					t.Fatalf("walk %d = %v, want the own store's error: %v", i+1, err, tc.firstFails)
				}
				if !reflect.DeepEqual(s.asked, want) {
					t.Fatalf("after walk %d the stores were asked %v, want %v", i+1, s.asked, want)
				}
			}
		})
	}
}

// With one store there is no other store's ticket to take, so its failure goes
// straight to the caller, whose own retry waits before it asks again.
func TestHookStoreSearchOfOneStoreHandsOutItsFailure(t *testing.T) {
	s := &scriptedStores{answers: map[string][]hookRunnerAnswer{"own": {{err: errTestStoreTimeout}}}}
	search := newHookStoreSearch("q", []hookStore{{dir: "own"}}, s.run)
	if _, err := search.ask("q", "own", nil); !errors.Is(err, errTestStoreTimeout) {
		t.Fatalf("ask = %v, want the store's error", err)
	}
	if s.asked["own"] != 1 {
		t.Fatalf("the store was asked %d times, want once", s.asked["own"])
	}
}

func TestDistinctHookStoresKeepsTheFirstOfEachStore(t *testing.T) {
	rig := hookStore{dir: "rig", env: []string{"BEADS_DIR=/rig"}}
	otherEnv := hookStore{dir: "rig", env: []string{"BEADS_DIR=/city"}}
	otherCommand := hookStore{dir: "rig", env: []string{"BEADS_DIR=/rig"}, command: "another query"}
	city := hookStore{dir: "city"}
	got := distinctHookStores([]hookStore{rig, rig, otherEnv, otherCommand, city, rig})
	if want := []hookStore{rig, otherEnv, otherCommand, city}; !reflect.DeepEqual(got, want) {
		t.Fatalf("distinctHookStores = %+v, want %+v", got, want)
	}
}

func TestHookStoreSearchKeepsItsLimit(t *testing.T) {
	const rigs = 2*hookStoresAtOnce + 1
	stores := []hookStore{{dir: "own"}}
	for i := range rigs {
		stores = append(stores, hookStore{dir: fmt.Sprintf("rig%d", i)})
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		now, most := 0, 0
		start := time.Now()
		search := newHookStoreSearch("q", stores, func(_, dir string, _ []string) (string, error) {
			mu.Lock()
			now++
			beside := now - 1
			most = max(most, now)
			mu.Unlock()
			if dir == "own" && beside != 0 {
				t.Errorf("the own store was asked beside %d others", beside)
			}
			<-time.After(time.Second)
			mu.Lock()
			now--
			mu.Unlock()
			return "[]", nil
		})
		if _, _, err := bestStoreWithWork("q", stores, stores[0], search.ask); err != nil {
			t.Fatal(err)
		}
		if most != hookStoresAtOnce {
			t.Errorf("%d stores were asked at once, want %d", most, hookStoresAtOnce)
		}
		// The own store, then three rounds.
		if took := time.Since(start); took != 4*time.Second {
			t.Errorf("the walk took %s, want 4s", took)
		}
	})
}

// The choice is the one-by-one walk's, whatever the stores answer: the rank, the
// rotation of a tie, first hit on unreadable output, and which error is passed
// on.
func TestHookStoreSearchChoosesAsTheOneByOneWalkDoes(t *testing.T) {
	withoutHookRetryPause(t)
	rng := rand.New(rand.NewSource(20261228))
	pick := func(i int) hookRunnerAnswer {
		id := fmt.Sprintf("s%d-1", i)
		switch rng.Intn(8) {
		case 0:
			return hookRunnerAnswer{err: fmt.Errorf("store %d failed", i)}
		case 1:
			return hookRunnerAnswer{out: "plain text row"}
		case 2:
			return hookRunnerAnswer{out: fmt.Sprintf(`[{"id":%q,"status":"in_progress","assignee":"me","priority":%d}]`, id, rng.Intn(3))}
		case 3:
			return hookRunnerAnswer{out: fmt.Sprintf(`[{"id":%q,"status":"open","assignee":"me","priority":%d}]`, id, rng.Intn(3))}
		case 4:
			return hookRunnerAnswer{out: routedTicket("copied-1", 1)}
		case 5, 6:
			return hookRunnerAnswer{out: routedTicket(id, rng.Intn(3))}
		default:
			return hookRunnerAnswer{out: "[]"}
		}
	}
	for round := range 2000 {
		withHookTieBreakClock(t, time.Unix(0, int64(round)))
		var stores []hookStore
		answers := map[string][]hookRunnerAnswer{}
		for i := range 1 + rng.Intn(6) {
			dir := fmt.Sprintf("store%d", i)
			stores = append(stores, hookStore{dir: dir, env: []string{"BEADS_DIR=" + dir}})
			answers[dir] = []hookRunnerAnswer{pick(i)}
		}
		one := &scriptedStores{answers: answers}
		beside := &scriptedStores{answers: answers}
		search := newHookStoreSearch("q", stores, beside.run)

		// Walk, then drop the winner and walk again, as a claim that loses does.
		for remaining := stores; len(remaining) > 0; {
			wantOut, wantStore, wantErr := bestStoreWithWork("q", remaining, stores[0], one.run)
			out, store, err := bestStoreWithWork("q", remaining, stores[0], search.ask)
			if out != wantOut || !reflect.DeepEqual(store, wantStore) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
				t.Fatalf("round %d over %v: side by side chose %q %q %v, one by one %q %q %v", round, answers, out, store.dir, err, wantOut, wantStore.dir, wantErr)
			}
			if isZeroHookStore(store) {
				break
			}
			remaining = removeHookStore(remaining, store)
		}
	}
}
