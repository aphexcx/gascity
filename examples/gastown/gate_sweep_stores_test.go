package gastown_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/pidutil"
	"github.com/gastownhall/gascity/internal/processgroup"
)

// gateSweepStoresBd is a bd double that keeps each store's open gates in
// $GATE_STORES/<scope>, one "<id> <await_type> <expiry epoch>" row per gate in
// the order bd lists them. Like bd, `gate check` cuts the listing of every
// open gate at --limit (100 by default, 0 for no cut) before it selects the
// wanted type, asks gh about each GitHub gate it is left with, ends the expired
// timer gates, and prints bd's summary. `gate list --json` prints every open
// gate, cut at --limit (50 by default), and asks gh nothing. A call whose "<scope> <args>" starts with the shell pattern
// $GATE_SWEEP_HANG never answers: a child, whose pid goes to $GATE_HUNG_PIDS,
// holds its output open. With $GATE_SWEEP_STOP set, its process group is also
// stopped, as a background call that reads the terminal is.
const gateSweepStoresBd = `#!/bin/sh
call="$GC_FAKE_SCOPE $*"
printf '%s\n' "$call" >> "$BD_LOG"
case "$call" in
  ${GATE_SWEEP_HANG:-no call}*)
    sleep 300 &
    echo $! >> "$GATE_HUNG_PIDS"
    [ -z "${GATE_SWEEP_STOP:-}" ] || kill -STOP 0
    wait
    exit 1
    ;;
esac
case "$1 $2" in
  "gate check") limit=100 ;;
  "gate list") limit=50 ;;
  *) exit 0 ;;
esac
verb="$2"
kind=""
while [ $# -gt 0 ]; do
  case "$1" in
    --type=*) kind="${1#--type=}" ;;
    --limit) limit="$2"; shift ;;
  esac
  shift
done
store="$GATE_STORES/$GC_FAKE_SCOPE"
[ -f "$store" ] || : > "$store"
if [ "$verb" = "list" ]; then
  awk -v limit="$limit" '
    limit == 0 || NR <= limit { printf "%s{\"id\":\"%s\",\"await_type\":\"%s\"}", (NR > 1 ? "," : "["), $1, $2 }
    END { print (NR ? "]" : "[]") }
  ' "$store"
  exit 0
fi
: > "$store.next"
awk -v kind="$kind" -v limit="$limit" -v now="$(date +%s)" -v keep="$store.next" '
  (limit > 0 && NR > limit) || index($2, kind) != 1 { print >> keep; next }
  { seen++ }
  $2 ~ /^gh:/ { system("gh view " $1) }
  $2 == "timer" && $3 < now { ended++; print "✓ " $1 ": resolved - timer expired"; next }
  { print "○ " $1 ": pending"; print >> keep }
  END {
    if (seen) printf "\nChecked %d gates: %d resolved, 0 escalated, 0 errors\n", seen, ended
    else print "No open gates of type \047" kind "\047 found."
  }
' "$store"
mv -f "$store.next" "$store"
`

// sweepGate is one open gate of the bd double. A timer gate expires in
// expiresIn, which is negative for one that has expired.
type sweepGate struct {
	id        string
	awaitType string
	expiresIn time.Duration
}

// gateSweepCity is a scratch city whose rigs keep their gates in the bd double.
type gateSweepCity struct {
	binDir   string
	stores   string
	bdLog    string
	ghLog    string
	hungPids string
	env      map[string]string
}

// newGateSweepCity returns a city with the given rigs, each with its own
// store, whose stores get limitSecs to answer. Its gh only logs its calls.
func newGateSweepCity(t *testing.T, limitSecs int, rigs ...string) gateSweepCity {
	t.Helper()
	binDir, bdLog, env := gateSweepEnv(t)
	writeExecutable(t, filepath.Join(binDir, "bd"), gateSweepStoresBd)
	writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$GH_LOG\"\n")
	logs := t.TempDir()
	city := gateSweepCity{
		binDir:   binDir,
		stores:   t.TempDir(),
		bdLog:    bdLog,
		ghLog:    filepath.Join(logs, "gh.log"),
		hungPids: filepath.Join(logs, "hung-pids"),
		env:      env,
	}
	dbs := []string{"city=citydb"}
	var listed []string
	for _, rig := range rigs {
		dbs = append(dbs, "rig:"+rig+"="+rig+"db")
		listed = append(listed, fmt.Sprintf(`{"name":%q}`, rig))
	}
	env["GATE_STORES"] = city.stores
	env["GATE_HUNG_PIDS"] = city.hungPids
	env["GH_LOG"] = city.ghLog
	env["FAKE_SCOPE_DBS"] = strings.Join(dbs, " ")
	env["FAKE_RIG_LIST_JSON"] = `{"rigs":[` + strings.Join(listed, ",") + `]}`
	env["GC_GATE_SWEEP_STORE_TIMEOUT_SECS"] = fmt.Sprint(limitSecs)
	return city
}

// put writes the open gates of scope ("city" or "rig:<name>") in listing order.
func (c gateSweepCity) put(t *testing.T, scope string, gates ...sweepGate) {
	t.Helper()
	var rows strings.Builder
	for _, gate := range gates {
		fmt.Fprintf(&rows, "%s %s %d\n", gate.id, gate.awaitType, time.Now().Add(gate.expiresIn).Unix())
	}
	if err := os.WriteFile(filepath.Join(c.stores, scope), []byte(rows.String()), 0o600); err != nil {
		t.Fatalf("WriteFile(%s gates): %v", scope, err)
	}
}

// open returns the ids of scope's open gates.
func (c gateSweepCity) open(t *testing.T, scope string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.stores, scope))
	if err != nil {
		t.Fatalf("ReadFile(%s gates): %v", scope, err)
	}
	var ids []string
	for _, row := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if id, _, ok := strings.Cut(row, " "); ok {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, " ")
}

// useOwnTempDir makes every mktemp of the sweep write to the directory it
// returns. The one on macOS ignores TMPDIR unless it is given a template.
func (c gateSweepCity) useOwnTempDir(t *testing.T) string {
	t.Helper()
	mktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Fatalf("LookPath(mktemp): %v", err)
	}
	writeExecutable(t, filepath.Join(c.binDir, "mktemp"), "#!/bin/sh\nexec '"+mktemp+"' \"$@\" \"$TMPDIR/tmp.XXXXXX\"\n")
	dir := t.TempDir()
	c.env["TMPDIR"] = dir
	return dir
}

// command is a run of gate-sweep.sh in a process group of its own, as the
// controller starts an order.
func (c gateSweepCity) command() *exec.Cmd {
	cmd := scriptCmd("", coreScriptPath("gate-sweep.sh"), c.env)
	processgroup.StartCommandInNewGroup(cmd)
	return cmd
}

// sweep runs gate-sweep.sh once.
func (c gateSweepCity) sweep() (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	cmd := c.command()
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// requireNoHungCall fails when a call that never answered still has a process
// ten seconds after the sweep, or when no call hung at all.
func (c gateSweepCity) requireNoHungCall(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(c.hungPids)
	if err != nil {
		t.Fatalf("no call hung: %v", err)
	}
	deadline := time.After(10 * time.Second)
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatalf("pid of a hung call: %v", err)
		}
		for pidutil.Alive(pid) {
			select {
			case <-poll.C:
			case <-deadline:
				t.Fatalf("process %d of a call that never answered outlived the sweep", pid)
			}
		}
	}
}

// requireGateSweepSeen fails unless stdout ends with the line that says how
// many gates the sweep saw in each store.
func requireGateSweepSeen(t *testing.T, stdout, want string) {
	t.Helper()
	if got := gateSweepLastLine(stdout); got != "gate-sweep: open gates seen: "+want {
		t.Errorf("last stdout line = %q\nwant %q\nstdout:\n%s", got, "gate-sweep: open gates seen: "+want, stdout)
	}
}

// TestGateSweepEndsAnExpiredTimerGateInARigInOnePass verifies the order's job
// in a rig store: one pass ends the timer gate that has expired, leaves the
// one that has not, and says how many gates it saw in each store.
func TestGateSweepEndsAnExpiredTimerGateInARigInOnePass(t *testing.T) {
	city := newGateSweepCity(t, 30, "api", "web")
	city.put(t, "city", sweepGate{"c-expired", "timer", -time.Minute})
	city.put(t, "rig:api",
		sweepGate{"a-expired", "timer", -time.Minute},
		sweepGate{"a-later", "timer", time.Hour},
		sweepGate{"a-pr", "gh:pr", 0},
		sweepGate{"a-person", "human", 0})

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got := city.open(t, "city"); got != "" {
		t.Errorf("open city gates after one pass = %q, want none", got)
	}
	if got, want := city.open(t, "rig:api"), "a-later a-pr a-person"; got != want {
		t.Errorf("open rig:api gates after one pass = %q, want %q", got, want)
	}
	requireGateSweepSeen(t, stdout, "city: 1 timer, 0 gh; rig:api: 2 timer, 1 gh left to wait-sweep; rig:web: 0 timer, 0 gh")
}

// requireSameNamedStoreSwept sweeps a city once whose store first ("city" or
// "rig:api") and whose rig web each keep a database named "beads", on the
// servers firstServer and webServer. It fails unless the expired timer gate in
// web ended and the report gives web's own count.
func requireSameNamedStoreSwept(t *testing.T, first, firstServer, webServer string) {
	t.Helper()
	city := newGateSweepCity(t, 30, "api", "web")
	city.env["FAKE_SCOPE_DBS"] = "city=citydb rig:api=apidb rig:web=beads " + first + "=beads"
	city.env["FAKE_SCOPE_ENDPOINTS"] = first + "=" + firstServer + " rig:web=" + webServer
	city.put(t, "rig:web", sweepGate{"web-expired", "timer", -time.Hour})

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	requireGateSweepChecked(t, readGateSweepLog(t, city.bdLog), "city", "rig:api", "rig:web")
	if open := city.open(t, "rig:web"); open != "" {
		t.Errorf("open gates in rig web = %q, want none: its timer had expired", open)
	}
	requireGateSweepSeen(t, stdout, "city: 0 timer, 0 gh; rig:api: 0 timer, 0 gh; rig:web: 1 timer, 0 gh")
}

// TestGateSweepSweepsSameNamedDatabasesOnTwoEndpoints verifies that two stores
// on different servers are both swept when their databases carry one name: a
// store taken for another one is swept on no pass, so its timers never end.
// Every part of a server's name for itself counts. Servers one user runs on one
// machine share the id, and only the port tells them apart; servers in
// containers can share the host name and the port, and only the id does.
func TestGateSweepSweepsSameNamedDatabasesOnTwoEndpoints(t *testing.T) {
	for _, first := range []string{"city", "rig:api"} {
		for _, tc := range []struct{ name, webServer string }{
			{"another host", "other.example.test,3307,id-1"},
			{"another port", "db.example.test,3308,id-1"},
			{"another id", "db.example.test,3307,id-2"},
		} {
			t.Run(first+" and rig:web on "+tc.name, func(t *testing.T) {
				requireSameNamedStoreSwept(t, first, "db.example.test,3307,id-1", tc.webServer)
			})
		}
	}
}

// TestGateSweepSweepsAStoreWhoseEndpointIsNotTold verifies that a store is
// swept although a store before it has a database of the same name, when the
// server of either does not say which one it is: nothing then shows that the
// two are one store.
func TestGateSweepSweepsAStoreWhoseEndpointIsNotTold(t *testing.T) {
	const told = "db.example.test,3307,id-1"
	for _, tc := range []struct{ name, firstServer, webServer string }{
		{"second server fails the question", told, "unknown"},
		{"first server fails the question", "unknown", told},
		{"both servers fail the question", "unknown", "unknown"},
		{"both servers have no id", "db.example.test,3307,", "db.example.test,3307,"},
		{"both servers have a null id", "db.example.test,3307,<nil>", "db.example.test,3307,<nil>"},
		{"both servers have no host", ",3307,id-1", ",3307,id-1"},
		{"both servers have no port", "db.example.test,,id-1", "db.example.test,,id-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireSameNamedStoreSwept(t, "rig:api", tc.firstServer, tc.webServer)
		})
	}
}

// TestGateSweepAsksGitHubNothingAboutARigsGates verifies that a pass spends no
// GitHub call on a rig: its expired timer ends, its GitHub gates of either
// kind are only counted, and gh is called for the city's own gate alone.
func TestGateSweepAsksGitHubNothingAboutARigsGates(t *testing.T) {
	city := newGateSweepCity(t, 30, "api")
	city.put(t, "city", sweepGate{"c-pr", "gh:pr", 0})
	city.put(t, "rig:api",
		sweepGate{"a-pr", "gh:pr", 0},
		sweepGate{"a-run", "gh:run", 0},
		sweepGate{"a-expired", "timer", -time.Minute})

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got, want := city.open(t, "rig:api"), "a-pr a-run"; got != want {
		t.Errorf("open rig:api gates after one pass = %q, want %q", got, want)
	}
	calls, err := os.ReadFile(city.ghLog)
	if err != nil {
		t.Fatalf("gh was not asked about the city's gate: %v", err)
	}
	if got, want := string(calls), "view c-pr\n"; got != want {
		t.Errorf("gh calls = %q, want %q", got, want)
	}
	requireGateSweepSeen(t, stdout, "city: 0 timer, 1 gh; rig:api: 1 timer, 2 gh left to wait-sweep")
}

// TestGateSweepReadsPastBdsDefaultGateLimit verifies that a timer gate behind
// more than 100 other open gates ends, and that a GitHub gate there is counted.
// `bd gate check` lists 100 open gates of every type unless told otherwise and
// only then selects the type, so a store with many human gates hides its
// timers from a check without --limit 0; `bd gate list` lists 50.
func TestGateSweepReadsPastBdsDefaultGateLimit(t *testing.T) {
	city := newGateSweepCity(t, 30, "api")
	gates := make([]sweepGate, 0, 121)
	for i := range 120 {
		gates = append(gates, sweepGate{fmt.Sprintf("a-person-%d", i), "human", 0})
	}
	city.put(t, "rig:api", append(gates, sweepGate{"a-expired", "timer", -time.Minute}, sweepGate{"a-pr", "gh:pr", 0})...)

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if strings.Contains(city.open(t, "rig:api"), "a-expired") {
		t.Errorf("the expired timer gate behind 120 human gates is still open\nstdout:\n%s", stdout)
	}
	requireGateSweepSeen(t, stdout, "city: 0 timer, 0 gh; rig:api: 1 timer, 1 gh left to wait-sweep")
}

// TestGateSweepSkipsAndNamesAStoreThatDoesNotAnswer verifies that a store
// whose bd never answers costs the sweep one time limit: its processes are
// ended, it is named with the limit it missed, gets no further call and fails
// the run, and every other store's expired timer still ends.
func TestGateSweepSkipsAndNamesAStoreThatDoesNotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope string
		env   map[string]string
		seen  string
	}{
		{
			name:  "the city hangs before bd runs",
			scope: "city",
			env:   map[string]string{"FAKE_HUNG_SCOPES": "city"},
			seen:  "city: no answer within 15s; rig:api: 1 timer, 0 gh; rig:web: 1 timer, 0 gh",
		},
		{
			name:  "the city hangs on its timer check",
			scope: "city",
			env:   map[string]string{"GATE_SWEEP_HANG": "city gate check --type=timer"},
			seen:  "city: no answer within 15s; rig:api: 1 timer, 0 gh; rig:web: 1 timer, 0 gh",
		},
		{
			name:  "a rig hangs on its timer check",
			scope: "rig:api",
			env:   map[string]string{"GATE_SWEEP_HANG": "rig:api gate check --type=timer"},
			seen:  "city: 1 timer, 0 gh; rig:api: no answer within 15s; rig:web: 1 timer, 0 gh",
		},
		{
			name:  "a rig's timer check is stopped",
			scope: "rig:api",
			env:   map[string]string{"GATE_SWEEP_HANG": "rig:api gate check --type=timer", "GATE_SWEEP_STOP": "1"},
			seen:  "city: 1 timer, 0 gh; rig:api: no answer within 15s; rig:web: 1 timer, 0 gh",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			city := newGateSweepCity(t, 15, "api", "web")
			gcLog := filepath.Join(t.TempDir(), "gc.log")
			city.env["GC_CALL_LOG"] = gcLog
			tmpDir := city.useOwnTempDir(t)
			for k, v := range tc.env {
				city.env[k] = v
			}
			scopes := []string{"city", "rig:api", "rig:web"}
			for _, scope := range scopes {
				city.put(t, scope, sweepGate{"expired", "timer", -time.Minute})
			}

			start := time.Now()
			stdout, stderr, err := city.sweep()
			if err == nil {
				t.Errorf("gate-sweep exited 0 though %s never answered\nstdout:\n%s\nstderr:\n%s", tc.scope, stdout, stderr)
			}
			if took := time.Since(start); took > 2*time.Minute {
				t.Errorf("the sweep took %s with a 15s limit per store", took)
			}
			if tc.env["GATE_SWEEP_HANG"] != "" {
				city.requireNoHungCall(t)
			}
			for _, scope := range scopes {
				want := ""
				if scope == tc.scope {
					want = "expired"
				}
				if got := city.open(t, scope); got != want {
					t.Errorf("open %s gates after the pass = %q, want %q", scope, got, want)
				}
			}
			if left, err := os.ReadDir(tmpDir); err != nil || len(left) != 0 {
				t.Errorf("the sweep left %v in its temp directory (%v)", left, err)
			}
			requireGateSweepSeen(t, stdout, tc.seen)
			if want := "gate-sweep: " + tc.scope + " gave no answer within 15s; its gates were not checked this run"; !strings.Contains(stderr, want+"\n") {
				t.Errorf("stderr lacks %q:\n%s", want, stderr)
			}
			if got, want := gateSweepLastLine(stderr), "gate-sweep: timer gate check failed in: "+tc.scope; got != want {
				t.Errorf("last stderr line = %q, want %q", got, want)
			}
			for _, call := range gcGateCalls(t, gcLog, tc.scope) {
				if !strings.Contains(call, "--type=timer") {
					t.Errorf("%s was asked again after it did not answer: %s", tc.scope, call)
				}
			}
		})
	}
}

// requirePartialOutcome fails unless the order declared a partial outcome
// that names exactly the given "<scope>: <reason>" entries.
func requirePartialOutcome(t *testing.T, path string, want ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no outcome was declared: %v", err)
	}
	var declared struct {
		Outcome string
		Scopes  []struct{ Scope, Reason string }
	}
	if err := json.Unmarshal(data, &declared); err != nil {
		t.Fatalf("Unmarshal(outcome): %v\n%s", err, data)
	}
	var got []string
	for _, scope := range declared.Scopes {
		got = append(got, scope.Scope+": "+scope.Reason)
	}
	if declared.Outcome != "partial" || strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Errorf("declared outcome = %s, want partial with %q", data, want)
	}
}

// TestGateSweepChecksEveryTimerBeforeAnyGitHubGate verifies that GitHub cannot
// hold up a timer: the city's gh gates are checked once every store's timers
// are, a gh check that does not answer is ended and declared as a partial
// outcome, and a rig's gh gates are still counted.
func TestGateSweepChecksEveryTimerBeforeAnyGitHubGate(t *testing.T) {
	t.Parallel()
	city := newGateSweepCity(t, 15, "api")
	outcome := filepath.Join(t.TempDir(), "outcome.json")
	city.env["GC_ORDER_OUTCOME_FILE"] = outcome
	city.env["GATE_SWEEP_HANG"] = "city gate check --type=gh"
	city.put(t, "rig:api", sweepGate{"a-expired", "timer", -time.Minute}, sweepGate{"a-pr", "gh:pr", 0})

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	city.requireNoHungCall(t)
	if got, want := city.open(t, "rig:api"), "a-pr"; got != want {
		t.Errorf("open rig:api gates after one pass = %q, want %q", got, want)
	}
	log := readGateSweepLog(t, city.bdLog)
	if strings.LastIndex(log, "--type=timer") > strings.Index(log, "--type=gh") {
		t.Errorf("a gh check ran before the last timer check:\n%s", log)
	}
	requireGateSweepSeen(t, stdout, "city: 0 timer, gh not checked (no answer within 30s); rig:api: 1 timer, 1 gh left to wait-sweep")
	requirePartialOutcome(t, outcome, "city gh gates: no answer within 30s")
}

// TestGateSweepEndsInItsTimeWhenGitHubDoesNotAnswer verifies that the run ends
// by itself, with its report, when the city's gh check uses up its time: the
// controller would otherwise kill it at the order timeout. The rig's gh gates
// are then not counted. That leaves no gate unchecked, so only the city's check
// is declared as not done.
func TestGateSweepEndsInItsTimeWhenGitHubDoesNotAnswer(t *testing.T) {
	t.Parallel()
	city := newGateSweepCity(t, 30, "api")
	outcome := filepath.Join(t.TempDir(), "outcome.json")
	city.env["GC_ORDER_OUTCOME_FILE"] = outcome
	city.env["GC_GATE_SWEEP_RUN_BUDGET_SECS"] = "30"
	city.env["GATE_SWEEP_HANG"] = "city gate check --type=gh"

	stdout, stderr, err := city.sweep()
	if err != nil {
		t.Fatalf("gate-sweep: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	city.requireNoHungCall(t)
	last := gateSweepLastLine(stdout)
	if want := "; rig:api: 0 timer, gh not counted (out of time)"; !strings.HasSuffix(last, want) {
		t.Errorf("last stdout line does not end with %q:\n%s", want, stdout)
	}
	_, why, _ := strings.Cut(last, "city: 0 timer, gh not checked (")
	why, _, _ = strings.Cut(why, ")")
	requirePartialOutcome(t, outcome, "city gh gates: "+why)
}

// TestGateSweepBoundsTheRigList verifies that a rig list that never answers,
// or that the run has no time left to ask for, ends as one that fails: the
// run says why the rig stores were not checked, and fails.
func TestGateSweepBoundsTheRigList(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		why  string
	}{
		{
			name: "it never answers",
			env:  map[string]string{"FAKE_RIG_LIST_HANGS": "1"},
			why:  "gave no answer within 15s",
		},
		{
			name: "the city used up the run's time",
			env:  map[string]string{"FAKE_HUNG_SCOPES": "city", "GC_GATE_SWEEP_RUN_BUDGET_SECS": "2"},
			why:  "was not asked in the run's 2s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			city := newGateSweepCity(t, 15, "api")
			for k, v := range tc.env {
				city.env[k] = v
			}
			city.put(t, "city", sweepGate{"c-expired", "timer", -time.Minute})

			stdout, stderr, err := city.sweep()
			if err == nil {
				t.Errorf("gate-sweep exited 0 though it could not list the rigs\nstdout:\n%s", stdout)
			}
			if want := "gate-sweep: gc rig list " + tc.why + "; rig stores were not checked this run"; !strings.Contains(stderr, want+"\n") {
				t.Errorf("stderr lacks %q:\n%s", want, stderr)
			}
			if !strings.HasSuffix(gateSweepLastLine(stdout), "; rig stores: not checked") {
				t.Errorf("the last stdout line does not say that the rig stores were not checked:\n%s", stdout)
			}
		})
	}
}

// TestGateSweepEndsItsCallWhenStopped verifies that a sweep the controller
// stops takes the call it is waiting for with it: the call runs in a process
// group of its own, which a signal to the order's group does not reach.
func TestGateSweepEndsItsCallWhenStopped(t *testing.T) {
	t.Parallel()
	city := newGateSweepCity(t, 100)
	city.env["GATE_SWEEP_HANG"] = "city gate check --type=timer"
	cmd := city.command()
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()

	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	deadline := time.After(time.Minute)
	for {
		if pid, err := os.ReadFile(city.hungPids); err == nil && bytes.HasSuffix(pid, []byte("\n")) {
			break
		}
		select {
		case <-poll.C:
		case err := <-ended:
			t.Fatalf("the sweep ended before its timer check hung: %v", err)
		case <-deadline:
			t.Fatal("the sweep did not reach its timer check within a minute")
		}
	}
	if err := processgroup.TerminateCommand(cmd, cmd.Process.Pid, 10*time.Second, processgroup.Options{}); err != nil {
		t.Fatalf("TerminateCommand: %v", err)
	}
	select {
	case err := <-ended:
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Errorf("a stopped sweep ended with %v, want a failure", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the sweep did not end within 30s of being stopped")
	}
	city.requireNoHungCall(t)
}
