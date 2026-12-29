package config

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// ephemeralQueryFixture mirrors, key-for-key, a real
// `bd query --json 'ephemeral=true AND status=<s>'` row as emitted by
// bd 1.1.0 (d076e6346). Captured 2026-07-31 against the gascity store.
//
// The load-bearing property is what is ABSENT: there is no `dependencies`
// array, no `blocked_by`, and no `is_blocked`. Readiness is summarized only
// as the `dependency_count` scalar, which says nothing about whether those
// dependencies are still open. Both ephemeral work-query probes filter on
// fields this payload does not carry, so their dependency gates evaluate to
// "not blocked" for every row.
//
// The fixture models one molecule step ("security") that is blocked by an
// open earlier step, assigned to the agent. A correct readiness gate must
// withhold it.
const ephemeralQueryFixture = `[
  {
    "id": "ti-1vamw",
    "title": "Security review against OWASP Top 10",
    "description": "step 3 of mol-code-review",
    "status": "%s",
    "priority": 2,
    "issue_type": "step",
    "assignee": "tincan-iris/reviewer",
    "created_at": "2026-07-31T04:54:07Z",
    "updated_at": "2026-07-31T04:54:07Z",
    "started_at": "2026-07-31T04:54:07Z",
    "metadata": {"gc.step_ref": "mol-code-review.security"},
    "ephemeral": true,
    "dependency_count": 1,
    "dependent_count": 1,
    "comment_count": 0
  }
]`

func runJQFilter(t *testing.T, filter, payload string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the ephemeral work-query probes filter with jq")
	}
	cmd := exec.Command("jq", append(append([]string{}, args...), filter)...)
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("jq %q failed: %v", filter, err)
	}
	return strings.TrimSpace(string(out))
}

// TestEphemeralReadyProbeWithholdsBlockedStep pins that the ephemeral
// ready tier does not serve a step whose blocking dependency is still open.
//
// legacyEphemeralReadyFilterJQ counts open blockers by walking
// `(.dependencies // [])[]`. `bd query --json` never emits `dependencies`
// (see ephemeralQueryFixture), so the walk yields nothing, the count is 0,
// and every blocked ephemeral step passes the gate. The molecule's ordering
// is then decided solely by `sort_by(.created_at)` — and every step of a
// cooked molecule shares one second-granularity created_at, so the tie is
// broken by arbitrary store order.
//
// Repro for ga-qjozkw: a reviewer landed on the 'security' step while
// 'intake' and 'style' were still open and unclaimed.
func TestEphemeralReadyProbeWithholdsBlockedStep(t *testing.T) {
	filter := legacyEphemeralReadyFilterJQ(`select((.assignee // "") == $id)`, 1, false)
	payload := strings.ReplaceAll(ephemeralQueryFixture, "%s", "open")

	got := runJQFilter(t, filter, payload, "--arg", "id", "tincan-iris/reviewer")

	if got != "[]" {
		t.Errorf("ephemeral ready probe served a step with an open blocking dependency.\n"+
			"want: []\ngot:  %s\n\n"+
			"legacyEphemeralReadyFilterJQ reads (.dependencies // [])[], but "+
			"`bd query --json` emits only a dependency_count scalar — the "+
			"blocker walk is a structural no-op and the gate always passes.", got)
	}
}

// TestEphemeralInProgressProbeGatesOnReadiness pins that the ephemeral
// crash-recovery tier applies a readiness gate at all.
//
// The persistent twin in standardAssignedInProgressWorkQueryScript wraps its
// `bd list --status in_progress` read in inProgressBlockedByEnrichmentScript,
// which re-reads the candidate with `bd show --json` (whose dependency rows
// ARE hydrated with dependency_type + status) and attaches blocked_by so the
// shared Go filter can skip it. ephemeralAssignedInProgressProbeScript takes
// the same class of read and applies no gate whatsoever, so a blocked,
// in_progress, assigned wisp step is re-served on every hook tick.
func TestEphemeralInProgressProbeGatesOnReadiness(t *testing.T) {
	script := ephemeralAssignedInProgressProbeScript("id", QueryTopology{})

	// The probe's own jq must not be the only filter: it selects on assignee
	// alone. Assert the emitted script performs readiness gating, by either
	// enriching blocked_by (the persistent tier's proven route) or filtering
	// dependencies inline.
	gated := strings.Contains(script, "blocked_by") ||
		strings.Contains(script, "dependency_type") ||
		strings.Contains(script, "dependencies")
	if !gated {
		t.Errorf("ephemeral in_progress probe applies no readiness gate:\n%s\n\n"+
			"A blocked+in_progress+assigned wisp step is served unchanged. The "+
			"hook-side defensive filter cannot compensate: `bd query --json` "+
			"emits neither blocked_by nor is_blocked, so both "+
			"isDepBlockedHookCandidate and isSelfBlockedHookCandidate correctly "+
			"read the row as unblocked.", script)
	}
}

// TestEphemeralInProgressProbeIgnoresBD105Semantics documents that the
// ephemeral in_progress probe discards includeEphemeralReady, so upgrading the
// city to bd>=1.0.5 ready semantics does not close the hole. The ephemeral
// READY probe disables itself under those semantics (bd ready
// --include-ephemeral covers it); the in_progress probe keeps running ungated.
func TestEphemeralInProgressProbeIgnoresBD105Semantics(t *testing.T) {
	legacy := ephemeralAssignedInProgressProbeScript("id", QueryTopology{})
	modern := ephemeralAssignedInProgressProbeScript("id", QueryTopology{Beads: BeadsConfig{BDCompatibility: BeadsBDCompatibility105}})

	if legacy != modern {
		t.Skip("in_progress probe now varies with bd ready semantics; revisit this pin")
	}
	if strings.TrimSpace(modern) == "" {
		return // probe disabled under modern semantics — hole closed
	}
	if !strings.Contains(modern, "blocked_by") && !strings.Contains(modern, "dependencies") {
		t.Errorf("under bd>=1.0.5 ready semantics the ephemeral in_progress probe "+
			"still runs with no readiness gate:\n%s", modern)
	}
}

// TestWorkQueryServesWorkBehindOldMail: a mail names its reader in the assignee
// field and stays when that worker is gone, so the next worker with the same
// address finds it among its own short-lived records. Each tier ends the query
// with the first row it has, and the claim refuses a mail, so a mail served here
// left the worker without the ticket that waited in a later tier.
func TestWorkQueryServesWorkBehindOldMail(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the work-query shell requires it")
	}
	const (
		address = "lane/worker"
		ticket  = `{"id":"ga-ticket","issue_type":"task","status":"open","metadata":{"gc.routed_to":"lane/worker"}}`
	)
	mail := func(status string, dependencies int) string {
		return fmt.Sprintf(`{"id":"ga-mail","issue_type":"message","status":%q,"assignee":%q,"ephemeral":true,"created_at":"2026-01-01T00:00:00Z","dependency_count":%d}`, status, address, dependencies)
	}
	wisp := func(status string) string {
		return fmt.Sprintf(`{"id":"ga-wisp","issue_type":"task","status":%q,"assignee":%q,"ephemeral":true,"created_at":"2026-01-02T00:00:00Z","dependency_count":0}`, status, address)
	}
	one := 1
	pool := Agent{Name: "worker", Dir: "lane", MaxActiveSessions: &one}
	control := Agent{Name: ControlDispatcherAgentName, Dir: "lane"}
	for _, tc := range []struct {
		name             string
		agent            Agent
		open, inProgress string
		want             string
	}{
		{name: "an unread mail", agent: pool, open: mail("open", 0), want: "ga-ticket"},
		{name: "an unread mail with a dependency", agent: pool, open: mail("open", 1), want: "ga-ticket"},
		{name: "a mail in progress", agent: pool, inProgress: mail("in_progress", 0), want: "ga-ticket"},
		{name: "the worker's own record behind an unread mail", agent: pool, open: mail("open", 0) + "," + wisp("open"), want: "ga-wisp"},
		{name: "the worker's own record behind a mail in progress", agent: pool, inProgress: mail("in_progress", 0) + "," + wisp("in_progress"), want: "ga-wisp"},
		{name: "control dispatcher, an unread mail", agent: control, open: mail("open", 0), want: "ga-ticket"},
		{name: "control dispatcher, a mail in progress", agent: control, inProgress: mail("in_progress", 0), want: "ga-ticket"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := `#!/bin/sh
case "$*" in
  "query "*"status=open "*) printf '%s' '[` + tc.open + `]' ;;
  "query "*"status=in_progress "*) printf '%s' '[` + tc.inProgress + `]' ;;
  "ready "*"gc.routed_to="*) printf '%s' '[` + ticket + `]' ;;
  *) printf '[]' ;;
esac
`
			out := runEffectiveWorkQuery(t, tc.agent, map[string]string{"GC_ALIAS": address}, bd)

			var rows []map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil {
				t.Fatalf("the query printed no JSON array: %v (%q)", err, out)
			}
			if len(rows) != 1 || rows[0]["id"] != tc.want {
				t.Fatalf("the query served %s, want %s", out, tc.want)
			}
		})
	}
}
