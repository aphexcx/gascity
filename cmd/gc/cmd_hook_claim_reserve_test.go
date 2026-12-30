package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// slowDiscoveryOps is a claim whose work query spends discovery on a controlled
// clock before it returns the routed row, and whose invoking turn is alive.
func slowDiscoveryOps(t *testing.T, rec *turnBoundClaimRecorder, discovery time.Duration) (hookClaimOps, *time.Time) {
	t.Helper()
	ops := rec.ops(t, turnBoundRoutedWork)
	clock := time.Now()
	ops.Now = func() time.Time { return clock }
	ops.InvokerAlive = func() bool { return true }
	ops.Runner = func(string, string) (string, error) {
		clock = clock.Add(discovery)
		return turnBoundRoutedWork, nil
	}
	return ops, &clock
}

func reserveClaimOptions() hookClaimOptions {
	return hookClaimOptions{
		Assignee:           "worker-1",
		IdentityCandidates: []string{"worker-1"},
		RouteTargets:       []string{"worker"},
		DrainAck:           true,
		JSON:               true,
	}
}

// A work query slower than the whole claim window must not cost a live turn its
// claim: the claim keeps a reserve of its own, counted from the query's answer.
// The durations are the measured refusals of 2026-12-24 (3m32s to 7m1s).
func TestHookClaimSlowDiscoveryLeavesTheClaimItsReserve(t *testing.T) {
	for _, discovery := range []time.Duration{hookClaimWindowDefault - 50*time.Millisecond, 3*time.Minute + 32*time.Second, 7*time.Minute + time.Second} {
		t.Run(discovery.String(), func(t *testing.T) {
			rec := &turnBoundClaimRecorder{}
			ops, _ := slowDiscoveryOps(t, rec, discovery)

			var stdout, stderr bytes.Buffer
			code := doHookClaim("query", "/rig", reserveClaimOptions(), ops, &stdout, &stderr)

			if code != 0 || len(rec.claims) != 1 {
				t.Fatalf("code=%d claims=%v, want the routed ticket claimed; stderr=%s", code, rec.claims, stderr.String())
			}
			if result := decodeTurnBoundResult(t, stdout.String()); result.Action != "work" || result.BeadID != "work-1" {
				t.Fatalf("result = %+v, want action=work bead=work-1", result)
			}
			deadline, ok := rec.claimCtx[0].Deadline()
			if !ok {
				t.Fatal("claim ran with no deadline")
			}
			if remaining := time.Until(deadline); remaining < 2*hookClaimMutationTimeout {
				t.Fatalf("claim-write deadline = %s away, want room for the fence read, the write and the readback", remaining)
			}
			if len(rec.releases) != 0 || rec.drainAcked {
				t.Fatalf("releases=%v drainAcked=%v, want neither", rec.releases, rec.drainAcked)
			}
		})
	}
}

// The cross-city fence reads the ticket before the claim write. On a query that
// ended just inside the window it used to be handed what was left of it, "timed
// out after 0s (caller deadline)", so the ticket could never be verified.
func TestHookClaimFenceReadHasARealDeadlineAfterSlowDiscovery(t *testing.T) {
	rec := &turnBoundClaimRecorder{}
	ops, _ := slowDiscoveryOps(t, rec, hookClaimWindowDefault-50*time.Millisecond)
	var fenceBudget time.Duration
	ops.ReadWorkMeta = func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, error) {
		if deadline, ok := ctx.Deadline(); ok && fenceBudget == 0 {
			fenceBudget = time.Until(deadline)
		}
		return beads.Bead{ID: beadID, Status: "open"}, nil
	}
	opts := reserveClaimOptions()
	opts.FederationIdentity = "hometown"

	var stdout, stderr bytes.Buffer
	if code := doHookClaim("query", "/rig", opts, ops, &stdout, &stderr); code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%s", code, stderr.String())
	}
	if fenceBudget < hookClaimMutationTimeout {
		t.Fatalf("fence read budget = %s, want at least %s", fenceBudget, hookClaimMutationTimeout)
	}
}

// The reserve is bounded: a claim that has spent it is refused even with a live
// turn, and the refusal does not say the turn is gone.
func TestHookClaimSpentReserveRefusesAndSaysSo(t *testing.T) {
	rec := &turnBoundClaimRecorder{}
	ops, clock := slowDiscoveryOps(t, rec, 3*time.Minute)
	runner := ops.Runner
	ops.Runner = func(query, dir string) (string, error) {
		if _, err := runner(query, dir); err != nil {
			return "", err
		}
		return `[{"id":"work-1","status":"open","metadata":{"gc.routed_to":"worker"}},{"id":"work-2","status":"open","metadata":{"gc.routed_to":"worker"}}]`, nil
	}
	ops.Claim = func(_ context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
		rec.claims = append(rec.claims, beadID)
		*clock = clock.Add(5 * time.Minute)
		return beads.Bead{}, false, errors.New("store write timeout")
	}

	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", reserveClaimOptions(), ops, &stdout, &stderr)

	if code != 1 || strings.Join(rec.claims, ",") != "work-1" {
		t.Fatalf("code=%d claims=%v, want exit 1 after the first attempt spent the reserve", code, rec.claims)
	}
	if stdout.Len() != 0 || rec.drainAcked {
		t.Fatalf("stdout=%q drainAcked=%v, want no drain record", stdout.String(), rec.drainAcked)
	}
	if len(rec.windowExpired) != 1 || !rec.windowExpired[0].ParentAlive {
		t.Fatalf("claim_window_expired = %+v, want one with parent_alive=true", rec.windowExpired)
	}
	if strings.Contains(stderr.String(), "is gone") || !strings.Contains(stderr.String(), "run gc hook --claim again") {
		t.Fatalf("stderr = %q, want a refusal that tells a live turn to retry", stderr.String())
	}
}

// A claim write that errors without proving where the ticket is leaves it routed
// and open. Acknowledging a drain on that strands the ticket, so the hook exits
// 1 for the session to retry, in both the direct and the federated path.
func TestHookClaimStoreFailureIsRetriedNotDrained(t *testing.T) {
	for _, federated := range []bool{false, true} {
		t.Run(fmt.Sprintf("federated=%t", federated), func(t *testing.T) {
			rec := &turnBoundClaimRecorder{}
			ops := rec.ops(t, turnBoundRoutedWork)
			ops.Claim = func(_ context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
				return beads.Bead{}, false, fmt.Errorf("claiming %s: timed out after 10s", beadID)
			}
			var stdout, stderr bytes.Buffer
			var code int
			if federated {
				stores := []hookStore{{dir: "city", env: []string{"GC_STORE=city"}}, {dir: "rig", env: []string{"GC_STORE=rig"}}}
				run := func(_, dir string, _ []string) (string, error) {
					if dir == "rig" {
						return turnBoundRoutedWork, nil
					}
					return "[]", nil
				}
				code = claimHookWorkWithRunner("query", "city", stores[0].env, stores, reserveClaimOptions(), ops, run, func(string, error) {}, &stdout, &stderr)
			} else {
				code = doHookClaim("query", "/rig", reserveClaimOptions(), ops, &stdout, &stderr)
			}
			if code != 1 || rec.drainAcked || stdout.Len() != 0 {
				t.Fatalf("code=%d drainAcked=%v stdout=%q, want exit 1 with no drain", code, rec.drainAcked, stdout.String())
			}
			for _, want := range []string{"work-1", "timed out after 10s", "run gc hook --claim again"} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("stderr = %q, want %q", stderr.String(), want)
				}
			}
		})
	}
}

// Work claimed in a later store ends the invocation as work even though an
// earlier store failed the write.
func TestHookClaimStoreFailureDoesNotHideLaterWork(t *testing.T) {
	rec := &turnBoundClaimRecorder{}
	ops := rec.ops(t, "")
	claim := ops.Claim
	ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
		if beadID == "bad-1" {
			return beads.Bead{}, false, errors.New("store write timeout")
		}
		return claim(ctx, dir, env, beadID, assignee)
	}
	stores := []hookStore{{dir: "city", env: []string{"GC_STORE=city"}}, {dir: "rig", env: []string{"GC_STORE=rig"}}}
	run := func(_, dir string, _ []string) (string, error) {
		if dir == "city" {
			return `[{"id":"bad-1","status":"open","priority":0,"metadata":{"gc.routed_to":"worker"}}]`, nil
		}
		return `[{"id":"good-1","status":"open","priority":2,"metadata":{"gc.routed_to":"worker"}}]`, nil
	}
	var stdout, stderr bytes.Buffer
	code := claimHookWorkWithRunner("query", "city", stores[0].env, stores, reserveClaimOptions(), ops, run, func(string, error) {}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%s", code, stderr.String())
	}
	if result := decodeTurnBoundResult(t, stdout.String()); result.BeadID != "good-1" {
		t.Fatalf("result = %+v, want good-1 claimed", result)
	}
}

// The canonical readback after a landed claim runs on a deadline of its own. The
// claim write can spend all of the caller's, and the hook then reported exit 1
// for a ticket it had just claimed.
func TestHookClaimReadbackOutlivesASpentClaimDeadline(t *testing.T) {
	original := hookClaimCommandRunnerWithEnvContext
	t.Cleanup(func() { hookClaimCommandRunnerWithEnvContext = original })
	const row = `[{"id":"work-1","title":"t","status":"in_progress","assignee":"worker-1","issue_type":"task"}]`
	ctx, cancel := context.WithCancel(context.Background())
	hookClaimCommandRunnerWithEnvContext = func(runCtx context.Context, _ map[string]string) beads.CommandRunner {
		return func(_, _ string, args ...string) ([]byte, error) {
			if err := runCtx.Err(); err != nil {
				return nil, fmt.Errorf("timed out after 0s (caller deadline): %w", err)
			}
			if len(args) > 0 && args[0] == "update" {
				cancel() // the write landed on the last of the caller's budget
			}
			return []byte(row), nil
		}
	}

	bead, ok, err := hookClaimWithBdStore(ctx, t.TempDir(), nil, "work-1", "worker-1")
	if err != nil || !ok || bead.Assignee != "worker-1" {
		t.Fatalf("claim = %+v ok=%v err=%v, want the landed claim read back", bead, ok, err)
	}
}

// The claim's budget is shared by its candidates. One that is never reached is
// still routed here, so running out before it is a retry, not an idle drain.
// With stale-lease reclaim on, the candidate it stops at may be an assigned one.
func TestHookClaimBudgetSpentBeforeACandidateIsRetried(t *testing.T) {
	previous := hookClaimMutationTimeout
	hookClaimMutationTimeout = 20 * time.Millisecond
	t.Cleanup(func() { hookClaimMutationTimeout = previous })
	for name, second := range map[string]string{"unassigned": "", "stale assignee": "ended-worker"} {
		t.Run(name, func(t *testing.T) { testHookClaimBudgetSpentBefore(t, second) })
	}
}

func testHookClaimBudgetSpentBefore(t *testing.T, secondAssignee string) {
	t.Helper()
	rec := &turnBoundClaimRecorder{}
	ops := rec.ops(t, `[{"id":"work-1","status":"open","metadata":{"gc.routed_to":"worker"}},{"id":"work-2","status":"open","assignee":"`+secondAssignee+`","metadata":{"gc.routed_to":"worker"}},{"id":"work-3","status":"open","metadata":{"gc.routed_to":"worker"}}]`)
	ops.EmitClaimRejected = func(string, string, string) {}
	ops.Claim = func(ctx context.Context, _ string, _ []string, beadID, _ string) (beads.Bead, bool, error) {
		rec.claims = append(rec.claims, beadID)
		<-ctx.Done() // a slow answer: a sibling won the race
		return beads.Bead{ID: beadID, Status: "in_progress", Assignee: "sibling"}, false, nil
	}
	opts := reserveClaimOptions()
	opts.AutoReclaimStaleClaims = true
	var stdout, stderr bytes.Buffer
	code := doHookClaim("query", "/rig", opts, ops, &stdout, &stderr)
	if code != 1 || rec.drainAcked || stdout.Len() != 0 || strings.Join(rec.claims, ",") != "work-1" {
		t.Fatalf("code=%d drainAcked=%v claims=%v stdout=%q, want exit 1 with work-2 untried and no drain", code, rec.drainAcked, rec.claims, stdout.String())
	}
	if !strings.Contains(stderr.String(), "no time left to try work-2") {
		t.Fatalf("stderr = %q, want the untried ticket named", stderr.String())
	}
}

// A claim that lands after its window and its reserve still belongs to a turn that
// is there to receive it.
func TestHookClaimLandingLateIsDeliveredToALiveTurn(t *testing.T) {
	rec := &turnBoundClaimRecorder{}
	ops, clock := slowDiscoveryOps(t, rec, 3*time.Minute)
	claim := ops.Claim
	ops.Claim = func(ctx context.Context, dir string, env []string, beadID, assignee string) (beads.Bead, bool, error) {
		*clock = clock.Add(hookClaimReserve() + 5*time.Second)
		return claim(ctx, dir, env, beadID, assignee)
	}
	var stdout, stderr bytes.Buffer
	if code := doHookClaim("query", "/rig", reserveClaimOptions(), ops, &stdout, &stderr); code != 0 || len(rec.releases) != 0 {
		t.Fatalf("code=%d releases=%v, want the landed claim delivered; stderr=%s", code, rec.releases, stderr.String())
	}
	if result := decodeTurnBoundResult(t, stdout.String()); result.BeadID != "work-1" {
		t.Fatalf("result = %+v, want work-1", result)
	}
}

// An orphaned tool call is reparented to init, or to the user's systemd manager.
// Taking the second for a live turn would hand it the reserve.
func TestHookClaimInvokerAliveKnowsTheUserSubreaper(t *testing.T) {
	previous := hookClaimSubreaperPID
	t.Cleanup(func() { hookClaimSubreaperPID = previous })
	hookClaimSubreaperPID = func(int) int { return os.Getppid() }
	if hookClaimInvokerAlive() {
		t.Error("a parent that is the user's subreaper reads as a live invoker")
	}
	if os.Getppid() <= 1 {
		t.Skip("this test's own parent is process 1, which always reads as gone")
	}
	hookClaimSubreaperPID = func(int) int { return 0 }
	if !hookClaimInvokerAlive() {
		t.Error("the live parent of this test reads as gone")
	}
}
