package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// These cases run the generated single-store queries against a `bd` that fails
// for chosen calls. A tier that bd did not answer must not arrive at the caller
// as "no work": the query ends with WorkQueryUnreadExitCode and names the tier.

// bdFails ends a stand-in bd as the real one (1.3 and 1.4) ends a failed --json
// read: "ready" and "query" report an object on stdout, "list" a line on stderr.
// With $FAIL_ON_STDERR it fails as over a store that bd cannot open, where every
// command writes to stderr.
const bdFails = `case "${FAIL_ON_STDERR:-}$1" in
  ready|query) printf '{"error": "store unreadable", "schema_version": 1}' ;;
  *) echo "Error: store unreadable" >&2 ;;
esac
exit 1
`

// fakeBDFailsFor fails the calls whose arguments contain $FAIL_FOR, answers those
// that contain $SERVE_FOR with one ticket, and every other call with no rows.
const fakeBDFailsFor = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_BD_LOG"
fails() {
` + bdFails + `}
case "$*" in
  *"$FAIL_FOR"*) fails "$1" ;;
  *"$SERVE_FOR"*) printf '[{"id":"ga-1","status":"open","issue_type":"task","metadata":{"gc.routed_to":"worker"}}]' ;;
  *) printf '[]' ;;
esac
`

// runUnreadTierQuery runs command with bd failing for one call pattern and
// answering another with a ticket, and also returns the bd programs it started.
func runUnreadTierQuery(t *testing.T, command, failFor, serveFor string, env map[string]string) (generatedQueryResult, []string) {
	t.Helper()
	const never = "no call has this text"
	if failFor == "" {
		failFor = never
	}
	if serveFor == "" {
		serveFor = never
	}
	log := filepath.Join(t.TempDir(), "bd-calls")
	all := map[string]string{"FAKE_BD_LOG": log, "FAIL_FOR": failFor, "SERVE_FOR": serveFor}
	for k, v := range env {
		all[k] = v
	}
	res := runGeneratedQueryWithBD(t, command, all, fakeGCReadyFails, fakeBDFailsFor)
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("reading the bd calls: %v (stderr=%q)", err, res.stderr)
	}
	return res, strings.Split(strings.TrimSpace(string(calls)), "\n")
}

func TestSingleStoreQueryNamesTheTierBDDidNotAnswer(t *testing.T) {
	bd104 := QueryTopology{}
	bd105 := singleStoreTopology()
	const (
		inProgress          = "list --status in_progress --assignee=sess-1"
		inProgressEphemeral = "status=in_progress"
		assigned            = "--assignee=sess-1 --json --limit=1"
		openEphemeral       = "status=open"
		routed              = "gc.routed_to=worker"
		workflowRoot        = "gc.run_target=worker"
	)
	all := []string{"in-progress", "in-progress-ephemeral", "assigned", "assigned-ephemeral", "routed", "routed-workflow-root", "routed-ephemeral"}
	work := (*Agent).EffectiveWorkQueryFor
	for _, tt := range []struct {
		name    string
		query   func(*Agent, QueryTopology) string
		topo    QueryTopology
		failFor string
		tiers   []string
	}{
		{"in progress", work, bd104, inProgress, all[:1]},
		{"in progress, ephemeral", work, bd104, inProgressEphemeral, all[1:2]},
		{"assigned", work, bd104, "ready --assignee=sess-1", all[2:3]},
		{"open ephemeral, read for two tiers", work, bd104, openEphemeral, []string{"assigned-ephemeral", "routed-ephemeral"}},
		{"routed", work, bd104, routed, all[4:5]},
		{"routed workflow root", work, bd104, workflowRoot, all[5:6]},
		{"two tiers of one identity", work, bd104, assigned, []string{"in-progress", "assigned"}},
		{"every call", work, bd104, " ", all},
		{"every call, bd 1.0.5", work, bd105, " ", []string{"in-progress", "in-progress-ephemeral", "assigned", "routed", "routed-workflow-root"}},
		{"in-progress query", (*Agent).EffectiveAssignedInProgressQueryFor, bd104, " ", all[:2]},
		{"assigned-ready query", (*Agent).EffectiveAssignedReadyQueryFor, bd104, " ", all[2:4]},
		{"routed-pool query", (*Agent).EffectiveRoutedPoolQueryFor, bd104, " ", all[4:]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			command := tt.query(&Agent{Name: "worker"}, tt.topo)
			env := map[string]string{
				"GC_SESSION_ID": "sess-1", "GC_SESSION_NAME": "city--worker-1", "GC_SESSION_ORIGIN": "ephemeral",
				// A value from the caller's environment must not count as a failure
				// or hide one.
				"gc_unread_tiers": "in-progress",
			}
			healthy, wantCalls := runUnreadTierQuery(t, command, "", "", env)
			if healthy.exit != 0 || strings.TrimSpace(healthy.stdout) != "[]" || healthy.stderr != "" {
				t.Fatalf("with every bd program answering: exit %d, stdout %q, stderr %q; want [] and exit 0", healthy.exit, healthy.stdout, healthy.stderr)
			}

			for _, onStderr := range []string{"", "always "} {
				env["FAIL_ON_STDERR"] = onStderr
				res, calls := runUnreadTierQuery(t, command, tt.failFor, "", env)

				if res.exit != WorkQueryUnreadExitCode || res.stdout != "" {
					t.Errorf("exit %d, stdout %q; want exit %d and nothing on stdout", res.exit, res.stdout, WorkQueryUnreadExitCode)
				}
				if want := WorkQueryUnreadPrefix + strings.Join(tt.tiers, ", ") + "\n"; res.stderr != want {
					t.Errorf("stderr = %q, want %q", res.stderr, want)
				}
				if !slices.Equal(calls, wantCalls) {
					t.Errorf("bd programs with a failure:\n%s\nwith none:\n%s", strings.Join(calls, "\n"), strings.Join(wantCalls, "\n"))
				}
			}
		})
	}
}

// A ticket that was found is served, whatever failed before it: the query cannot
// tell a passing fault from a tier that fails every time, and a worker of such a
// store must still get its work.
func TestSingleStoreQueryServesATicketBehindAnUnreadTier(t *testing.T) {
	a := &Agent{Name: "worker"}
	for _, failFor := range []string{"list --status in_progress", "--assignee=sess-1", "query"} {
		res, _ := runUnreadTierQuery(t, a.EffectiveWorkQueryFor(QueryTopology{}), failFor, "ready --metadata-field gc.routed_to=worker",
			map[string]string{"GC_SESSION_ID": "sess-1", "GC_SESSION_ORIGIN": "ephemeral"})
		if res.exit != 0 || !strings.Contains(res.stdout, "ga-1") || res.stderr != "" {
			t.Errorf("%q fails: exit %d, stdout %q, stderr %q; want ga-1 served as before", failFor, res.exit, res.stdout, res.stderr)
		}
	}
}

// A named session leaves the query at the origin gate, before the routed tiers.
func TestSingleStoreQueryNamesTheUnreadTierAtTheOriginGate(t *testing.T) {
	a := &Agent{Name: "worker"}
	command := a.EffectiveWorkQueryFor(QueryTopology{})
	env := map[string]string{"GC_SESSION_ID": "sess-1", "GC_ALIAS": "somebody-else", "GC_SESSION_ORIGIN": "named"}

	healthy, _ := runUnreadTierQuery(t, command, "", "", env)
	if healthy.exit != 0 || healthy.stdout != "" || healthy.stderr != "" {
		t.Errorf("with every bd program answering: exit %d, stdout %q, stderr %q; want nothing and exit 0", healthy.exit, healthy.stdout, healthy.stderr)
	}
	res, _ := runUnreadTierQuery(t, command, "list --status in_progress", "", env)
	if res.exit != WorkQueryUnreadExitCode || res.stdout != "" || res.stderr != WorkQueryUnreadPrefix+"in-progress\n" {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit %d naming in-progress", res.exit, res.stdout, res.stderr, WorkQueryUnreadExitCode)
	}
}

// A workflow root that the session holds is served even when the reads around it
// failed, as it is when they find nothing.
func TestSingleStoreQueryServesTheWorkflowRootWhenItsStepsWereNotRead(t *testing.T) {
	const bd = `#!/bin/sh
case "$*" in
  *"list --status in_progress"*"--limit=1") printf '[{"id":"ga-root","status":"in_progress","metadata":{"gc.kind":"workflow","gc.formula_contract":"graph.v2"}}]' ;;
  "show "*) printf '[{"id":"ga-root","dependencies":[]}]' ;;
  *)
` + bdFails + `;;
esac
`
	a := &Agent{Name: "worker"}
	for _, origin := range []string{"ephemeral", "named"} {
		res := runGeneratedQueryWithBD(t, a.EffectiveWorkQueryFor(QueryTopology{}),
			map[string]string{"GC_SESSION_ID": "sess-1", "GC_SESSION_ORIGIN": origin}, fakeGCReadyFails, bd)
		if res.exit != 0 || !strings.Contains(res.stdout, "ga-root") {
			t.Errorf("origin %s: exit %d, stdout %q, stderr %q; want the root served", origin, res.exit, res.stdout, res.stderr)
		}
	}
}
