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
	runner := beads.ExecCommandRunnerWithEnv(map[string]string{
		"BEADS_DIR":              filepath.Join(dir, ".beads"),
		"BEADS_DOLT_AUTO_START":  "0",
		"BEADS_DOLT_SERVER_HOST": "",
		"BEADS_DOLT_SERVER_PORT": "",
		"BD_DIRECTORY_LABELS":    string(labels),
	})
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
		if err := store.RenewClaimLease(ctx, other, holder); err != nil && !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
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

	for why, tc := range map[string][2]string{
		"somebody else's name": {other, "worker-2"},
		"no such ticket":       {"tst-none", holder},
	} {
		if err := store.RenewClaimLease(ctx, tc[0], tc[1]); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
			t.Errorf("%s: %v, want ErrClaimLeaseNotHeld", why, err)
		}
	}
	bd("close", other, "--force")
	if err := store.RenewClaimLease(ctx, other, holder); !errors.Is(err, beads.ErrClaimLeaseNotHeld) {
		t.Errorf("a closed ticket: %v, want ErrClaimLeaseNotHeld", err)
	}
}
