//go:build integration

package beads_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestBdStoreClaimLeasesAgainstRealBd holds the leases of a ledger that is reached
// through the bd program to what the program itself does: every lease is listed,
// whatever kind of row it is on and whatever label the directory is given; the beads
// library lists the same where it opens the ledger; and a renewal moves a lease as far as bd heartbeat does,
// but leaves the ticket alone that a bd update without an id would change.
func TestBdStoreClaimLeasesAgainstRealBd(t *testing.T) {
	ctx := context.Background()
	_, dir := newConditionalIntegrationBdStore(t)
	labels, err := json.Marshal(map[string]string{filepath.Base(dir): "component-a"})
	if err != nil {
		t.Fatal(err)
	}
	runner := newConditionalIntegrationRunnerWith(t, dir, map[string]string{"BD_DIRECTORY_LABELS": string(labels)})
	store := beads.NewBdStore(dir, runner)
	bd := func(args ...string) []byte {
		t.Helper()
		out, err := runner(dir, "bd", args...)
		if err != nil {
			t.Fatalf("bd %q: %v\n%s", args, err, out)
		}
		return out
	}

	const holder = "rig/o'worker"
	var claimed []string
	for _, kind := range []string{"task", "gate", "event", "molecule"} {
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(bd("create", "a "+kind, "-t", kind, "--json"), &row); err != nil || row.ID == "" {
			t.Fatalf("creating a %s: id %q, %v", kind, row.ID, err)
		}
		bd("update", row.ID, "--claim", "--actor", holder)
		claimed = append(claimed, row.ID)
	}
	slices.Sort(claimed)
	task := claimed[0]
	bd("update", task, "--set-metadata", "gc.session_id=tst-s1", "--add-label", "owner:here")

	leases := func(renewer beads.ClaimLeaseRenewer) map[string]beads.ClaimLease {
		t.Helper()
		rows, err := renewer.ClaimLeases(ctx)
		if err != nil {
			t.Fatalf("ClaimLeases: %v", err)
		}
		byID := make(map[string]beads.ClaimLease, len(rows))
		for _, row := range rows {
			row.ExpiresAt = row.ExpiresAt.UTC()
			byID[row.BeadID] = row
		}
		return byID
	}
	if shown := string(bd("list", "--json", "--limit", "0", "--status=in_progress")); strings.Contains(shown, task) {
		t.Fatalf("the directory's label narrows nothing, so the listing below proves nothing: %s", shown)
	}
	before := leases(store)
	var listed []string
	for id := range before {
		listed = append(listed, id)
	}
	if slices.Sort(listed); !slices.Equal(listed, claimed) {
		t.Fatalf("leases on %q, want one on each of %q", listed, claimed)
	}
	if got := before[task]; got.Holder != holder || got.SessionID != "tst-s1" || !slices.Equal(got.Labels, []string{"owner:here"}) {
		t.Fatalf("lease = %+v, want its holder, its session and its label", got)
	}

	// The library opens only a ledger of its own schema, and an older bd makes another.
	// gc goes through the program alone then, and so does the rest of this test.
	switch native, err := beads.OpenNativeDoltStoreAtWithoutAmbientEnv(ctx, dir); {
	case err != nil && strings.Contains(err.Error(), "database schema is at"):
		t.Logf("not compared with the library, which does not open a ledger of this bd: %v", err)
	case err != nil:
		t.Fatalf("opening the ledger through the library: %v", err)
	default:
		through := leases(native)
		if err := native.CloseStore(); err != nil {
			t.Fatalf("CloseStore: %v", err)
		}
		if !reflect.DeepEqual(through, before) {
			t.Fatalf("the library lists %+v, the program %+v", through, before)
		}
	}

	lastTouched := func() string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, ".beads", "last-touched"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	version := func(id string) string {
		t.Helper()
		got, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return got.UpdatedAt.String()
	}
	person, other := claimed[1], claimed[2]
	was := version(other)
	bd("update", person, "--title", "somebody works on this")
	if got := lastTouched(); got != person {
		t.Fatalf("last touched = %s, want %s", got, person)
	}
	start := time.Now().UTC().Truncate(time.Second)
	for deadline := time.Now().Add(30 * time.Second); ; {
		// Within the second of the last renewal there is nothing to move.
		if err := store.RenewClaimLease(ctx, other, holder, time.Time{}); err != nil && !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
			t.Fatalf("RenewClaimLease: %v", err)
		}
		if leases(store)[other].ExpiresAt.After(before[other].ExpiresAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("renewals for 30 s left the lease at %v", before[other].ExpiresAt)
		}
	}
	if got := lastTouched(); got != person {
		t.Fatalf("a renewal made %s the last touched ticket, want %s", got, person)
	}
	if got := version(other); got != was {
		t.Fatalf("a renewal changed the ticket: updated %s, want %s", got, was)
	}
	renewed := leases(store)[other].ExpiresAt
	bd("heartbeat", other, "--actor", holder)
	beat := leases(store)[other].ExpiresAt
	if ran := time.Now().UTC().Sub(start) + time.Second; beat.Before(renewed) || beat.Sub(renewed) > ran {
		t.Fatalf("bd heartbeat moves the lease to %v and a renewal to %v, %v apart in a run of %v", beat, renewed, beat.Sub(renewed), ran)
	}

	checkLaterClaim(t, bd, store, other, holder)

	for why, tc := range map[string][2]string{
		"somebody else's name": {other, "worker-2"},
		"no such ticket":       {"tst-none", holder},
	} {
		if err := store.RenewClaimLease(ctx, tc[0], tc[1], time.Time{}); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
			t.Errorf("%s: %v, want ErrClaimLeaseNotHeld", why, err)
		}
	}
	bd("close", other, "--force")
	if err := store.RenewClaimLease(ctx, other, holder, time.Time{}); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
		t.Errorf("a closed ticket: %v, want ErrClaimLeaseNotHeld", err)
	}
}

// bdIn returns gc's runner of bd for a folder, and the same with a failure of bd made
// fatal.
func bdIn(t *testing.T, dir string) (beads.CommandRunner, func(...string) []byte) {
	t.Helper()
	runner := newConditionalIntegrationRunner(t, dir)
	return runner, func(args ...string) []byte {
		t.Helper()
		out, err := runner(dir, "bd", args...)
		if err != nil {
			t.Fatalf("bd %q: %v\n%s", args, err, out)
		}
		return out
	}
}

// newProxiedLedger makes a ledger of the test's own that bd reaches through its proxy,
// on a server of the proxy's unless flags name another.
func newProxiedLedger(t *testing.T, flags ...string) (dir string, runner beads.CommandRunner, bd func(...string) []byte) {
	t.Helper()
	dir = t.TempDir()
	runner, bd = bdIn(t, dir)
	bd(append([]string{"init", "-p", "tst", "--proxied-server", "--proxied-server-idle-timeout", "30s", "--skip-hooks", "--skip-agents"}, flags...)...)
	t.Cleanup(func() { bd("dolt", "stop") })
	return dir, runner, bd
}

// newDirectWorkspace makes a second workspace on the ledger of dir, whose bd reaches the
// server at port without a proxy.
func newDirectWorkspace(t *testing.T, dir string, port int) (bd func(...string) []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".beads", "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	metadata := map[string]any{}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["dolt_mode"], metadata["dolt_server_host"], metadata["dolt_server_port"] = "server", "127.0.0.1", port
	if data, err = json.Marshal(metadata); err != nil {
		t.Fatal(err)
	}
	direct := t.TempDir()
	if err := os.Mkdir(filepath.Join(direct, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(direct, ".beads", "metadata.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, bd = bdIn(t, direct)
	return bd
}

// The ledgers of these tests stay their own in a shell that is set up for another one.
func TestProxiedLedgerIsTheTestsOwn(t *testing.T) {
	used := beads.SetForeignLedgerEnvForIntegration(t)
	t.Run("open", func(t *testing.T) {
		_, _, bd := newProxiedLedger(t)
		bd("create", "in its own ledger", "-t", "task")
	})
	if got := used(); len(got) != 0 {
		t.Fatalf("of another ledger the test used %q", got)
	}
}

// TestBdStoreRenewClaimLeaseLeavesPendingEditsAlone holds a renewal on a proxied ledger,
// gc's own default kind, to the lease row. Somebody who edits in batch mode leaves the
// edits uncommitted until they commit them: a renewal in between makes no version of the
// ledger, or it would take those edits into it. A bd that cannot do without one does not
// renew at all.
func TestBdStoreRenewClaimLeaseLeavesPendingEditsAlone(t *testing.T) {
	ctx := context.Background()
	port := beads.StartDoltServerForIntegration(t)
	dir, runner, bd := newProxiedLedger(t, "--proxied-server-external-host", "127.0.0.1", "--proxied-server-external-port", strconv.Itoa(port))
	// Every bd keeps an edit back that is made without the proxy; an old one, none made through it.
	direct := newDirectWorkspace(t, dir, port)
	create := func(title string) string {
		t.Helper()
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(bd("create", title, "-t", "task", "--json"), &row); err != nil || row.ID == "" {
			t.Fatalf("creating %q: id %q, %v", title, row.ID, err)
		}
		return row.ID
	}
	ledger := func() (version, pending string) {
		t.Helper()
		return string(bd("sql", "--json", "SELECT commit_hash FROM dolt_log LIMIT 1")), string(bd("sql", "--json", "SELECT table_name, staged FROM dolt_status"))
	}
	const holder = "worker-1"
	held, edited := create("held"), create("edited")
	bd("update", held, "--claim", "--actor", holder)
	direct("--dolt-auto-commit", "batch", "update", edited, "--priority", "1")
	version, pending := ledger()
	if !strings.Contains(pending, "issues") {
		t.Fatalf("pending = %s, want the edit, or the rest proves nothing", pending)
	}

	store := beads.NewBdStore(dir, runner)
	expires := func() time.Time {
		t.Helper()
		leases, err := store.ClaimLeases(ctx)
		if err != nil || len(leases) != 1 || leases[0].BeadID != held {
			t.Fatalf("ClaimLeases = %+v, %v; want the lease of %s", leases, err, held)
		}
		return leases[0].ExpiresAt
	}
	granted := expires()
	var err error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		// Within the second of the claim there is nothing to move.
		if err = store.RenewClaimLease(ctx, held, holder, time.Time{}); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
			break
		}
	}
	if v, p := ledger(); v != version || p != pending {
		t.Fatalf("a renewal changed the ledger's version or what is pending:\nbefore %s%s\nafter %s%s", version, pending, v, p)
	}
	bdVersion, versionErr := store.BDVersion()
	if versionErr != nil {
		t.Fatal(versionErr)
	}
	if strings.HasPrefix(bdVersion, "1.3.0") {
		if !errors.Is(err, beads.ErrClaimLeaseUnsupported) || !expires().Equal(granted) {
			t.Fatalf("RenewClaimLease through bd %s: %v, lease until %v; want ErrClaimLeaseUnsupported and %v", bdVersion, err, expires(), granted)
		}
		return
	}
	if err != nil {
		t.Fatalf("RenewClaimLease: %v", err)
	}
	if renewed := expires(); !renewed.After(granted) {
		t.Fatalf("a renewal left the lease at %v, it was %v", renewed, granted)
	}
	checkLaterClaim(t, bd, store, held, holder)
}

// checkLaterClaim releases a ticket and has it claimed again under the same name, past
// gc's hook. The time of the first claim is then still on it, and must renew nothing.
func checkLaterClaim(t *testing.T, bd func(...string) []byte, store *beads.BdStore, id, holder string) {
	t.Helper()
	for _, release := range [][]string{
		{"unclaim", id, "--actor", holder},
		{"update", id, "--status", "open", "--assignee", "", "--actor", holder},
	} {
		bd(release...)
		earlier := time.Now().Add(-2 * time.Second)
		bd("update", id, "--claim", "--actor", holder)
		for deadline := time.Now().Add(30 * time.Second); ; {
			if err := store.RenewClaimLease(context.Background(), id, holder, earlier); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
				t.Fatalf("after bd %s a later claim was renewed for the earlier one: %v", release[0], err)
			}
			// Within the second of the claim there is nothing to move.
			err := store.RenewClaimLease(context.Background(), id, holder, time.Now())
			if err == nil {
				break
			}
			if !errors.Is(err, beads.ErrClaimLeaseNotHeld) || time.Now().After(deadline) {
				t.Fatalf("after bd %s its own claim: %v", release[0], err)
			}
		}
	}
}
