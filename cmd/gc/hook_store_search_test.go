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
}

// slowBDScript answers for the store at GC_STORE_ROOT out of the files in its
// stand-in folder: in-progress.json for the resume tier, routed.json for the
// routed tier, and taken and closed for the tickets another worker holds, or that
// nobody holds any more, by the time of the claim.
const slowBDScript = `#!/bin/sh
printf '%s %s\n' "$GC_STORE_ROOT" "$*" >> "$GC_TEST_BD_LOG"
case "$*" in
  "update "*" --claim --json")
    if grep -qx "$2" "$GC_STORE_ROOT/stand-in/taken" 2>/dev/null; then
      echo "issue already claimed by worker-2" >&2; exit 1
    fi
    if grep -qx "$2" "$GC_STORE_ROOT/stand-in/closed" 2>/dev/null; then
      echo "issue not claimable: status closed" >&2; exit 1
    fi
    printf '[{"id":"%s","status":"in_progress","assignee":"%s","metadata":{"gc.routed_to":"worker"}}]' "$2" "$BEADS_ACTOR" ;;
  "show --json "*)
    owner="$BEADS_ACTOR"; status=in_progress
    if grep -qx "$3" "$GC_STORE_ROOT/stand-in/taken" 2>/dev/null; then owner=worker-2; fi
    if grep -qx "$3" "$GC_STORE_ROOT/stand-in/closed" 2>/dev/null; then owner=; status=closed; fi
    printf '[{"id":"%s","status":"%s","assignee":"%s","metadata":{"gc.routed_to":"worker"}}]' "$3" "$status" "$owner" ;;
  *"--status in_progress --assignee=$GC_SESSION_ID "*)
    cat "$GC_STORE_ROOT/stand-in/in-progress.json" 2>/dev/null || printf '[]' ;;
  *"--metadata-field gc.routed_to=worker"* | *"--metadata-field gc.routed_to=rig1/worker"*)
    cat "$GC_STORE_ROOT/stand-in/routed.json" 2>/dev/null || printf '[]' ;;
  *) printf '[]' ;;
esac
`

func newSlowBDCity(t *testing.T) *slowBDCity {
	t.Helper()
	clearGCEnv(t)
	clearInheritedCityRoutingEnv(t)
	disableManagedDoltRecoveryForTest(t)
	c := &slowBDCity{dir: t.TempDir(), logs: t.TempDir()}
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
	// four for the claim itself.
	if len(run.programs) > 74 {
		t.Errorf("the claim started %d bd programs, want at most 74", len(run.programs))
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
// write refuses it, and the next store comes from the answers already there.
func TestHookClaimLostAtTheWriteTakesTheNextStoreWithoutAsking(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[1], "routed.json", routedTicket("rb-1", 0))
	c.put(t, c.rigs[1], "taken", "rb-1\n")
	c.put(t, c.rigs[5], "routed.json", routedTicket("rf-1", 2))

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.BeadID != "rf-1" || got.Reason != "claimed" {
		t.Fatalf("claim = %+v, want rf-1 claimed; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[1], "update rb-1 --claim"); n != 1 {
		t.Fatalf("the taken ticket was tried %d times, want once: this test must lose it at the write", n)
	}
	for _, store := range append([]string{c.dir}, c.rigs...) {
		if n := run.count(store, routedRead); n != 1 {
			t.Errorf("%s was searched %d times, want once", store, n)
		}
	}
}

// A ticket closed after its store answered is gone, not a failure: the call ends
// as any search without work does.
func TestHookClaimOfATicketClosedMeanwhileDrains(t *testing.T) {
	c := newSlowBDCity(t)
	c.put(t, c.rigs[1], "routed.json", routedTicket("rb-1", 0))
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
	toml, err := os.ReadFile(filepath.Join(c.dir, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(toml), "scope = \"city\"", "dir = \"rig1\"", 1)
	if err := os.WriteFile(filepath.Join(c.dir, "city.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_TEMPLATE", "rig1/worker")
	t.Setenv("GC_AGENT", "rig1/worker-1")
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
	c.put(t, c.rigs[0], "routed.json", strings.ReplaceAll(routedTicket("ra-1", 1), "worker", "rig1/worker"))
	c.put(t, c.rigs[0], "taken", "ra-1\n")

	run := c.hook(t, hookCommandOptions{Claim: true, JSON: true})

	if got := run.claimed(t); got.Action != "drain" || got.Reason != "no_work" {
		t.Fatalf("claim = %+v, want a no_work drain; stderr=%s", got, run.stderr)
	}
	if n := run.count(c.rigs[0], "update ra-1 --claim"); n != 1 {
		t.Errorf("the taken ticket was tried %d times, want once:\n%s", n, strings.Join(run.programs, "\n"))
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

func TestHookStoreSearchKeepsAnswersAndAsksAFailedStoreAgain(t *testing.T) {
	stores := []hookStore{{dir: "own"}, {dir: "riga"}, {dir: "rigb"}}
	failsOnce := func(then string) []hookRunnerAnswer {
		return []hookRunnerAnswer{{err: errTestStoreTimeout}, {out: then}}
	}
	for _, tc := range []struct {
		name    string
		answers map[string][]hookRunnerAnswer
		// walks holds, after each walk, how often every store has been asked.
		walks []map[string]int
	}{
		{
			name:  "every store answered",
			walks: []map[string]int{{"own": 1, "riga": 1, "rigb": 1}, {"own": 1, "riga": 1, "rigb": 1}},
		},
		{
			name:    "a rig store failed",
			answers: map[string][]hookRunnerAnswer{"rigb": failsOnce("[]")},
			walks:   []map[string]int{{"own": 1, "riga": 1, "rigb": 1}, {"own": 1, "riga": 1, "rigb": 2}, {"own": 1, "riga": 1, "rigb": 2}},
		},
		{
			name:    "the own store failed, so the retry is a new search",
			answers: map[string][]hookRunnerAnswer{"own": failsOnce("[]")},
			walks:   []map[string]int{{"own": 1, "riga": 1, "rigb": 1}, {"own": 2, "riga": 2, "rigb": 2}, {"own": 2, "riga": 2, "rigb": 2}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedStores{answers: tc.answers}
			search := newHookStoreSearch("q", stores, s.run)
			for i, want := range tc.walks {
				_, _, err := bestStoreWithWork("q", stores, stores[0], search.ask)
				if ownFailed := i == 0 && len(tc.answers["own"]) > 0; ownFailed != errors.Is(err, errTestStoreTimeout) {
					t.Fatalf("walk %d = %v, want the own store's error: %v", i+1, err, ownFailed)
				}
				if !reflect.DeepEqual(s.asked, want) {
					t.Fatalf("after walk %d the stores were asked %v, want %v", i+1, s.asked, want)
				}
			}
		})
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
