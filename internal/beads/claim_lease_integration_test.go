//go:build integration

package beads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// TestNativeDoltStoreClaimLeasesAgainstRealDolt keeps the capability honest
// against bd's own lease table: a claim set by a plain update has no lease and is
// not listed, a renewal of a leased claim moves the lease and changes no bead, and
// a holder whose claim is gone is refused in the form callers tell apart from a
// failed write.
func TestNativeDoltStoreClaimLeasesAgainstRealDolt(t *testing.T) {
	ctx := context.Background()
	// gc opens the library on a server alone, and only there does it show its SQL handle.
	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"backend":"dolt","database":"beads","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":%d}`, startTestDoltServer(t))
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	storage, err := beadslib.OpenBestAvailable(ctx, beadsDir)
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Errorf("closing the ledger: %v", err)
		}
	})
	if err := storage.SetConfig(ctx, "issue_prefix", "gc"); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	store := newNativeDoltStoreWithStorageAndPrefix(storage, "controller", "gc")
	create := func(title string) string {
		t.Helper()
		bead, err := store.Create(Bead{Title: title, Type: "task", Labels: []string{"owner:here"}})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		return bead.ID
	}
	inProgress, holder := "in_progress", "worker-1"
	byHand, claimed := create("assigned by hand"), create("claimed")
	for _, id := range []string{byHand, claimed} {
		if err := store.Update(id, UpdateOpts{Status: &inProgress, Assignee: &holder}); err != nil {
			t.Fatalf("Update: %v", err)
		}
	}
	// The first heartbeat of a claim without a lease grants one, as bd's claim does.
	if err := store.RenewClaimLease(ctx, claimed, holder, time.Time{}); err != nil {
		t.Fatalf("arming the lease: %v", err)
	}

	leases, err := store.ClaimLeases(ctx)
	if err != nil {
		t.Fatalf("ClaimLeases: %v", err)
	}
	if len(leases) != 1 || leases[0].BeadID != claimed || leases[0].Holder != holder ||
		len(leases[0].Labels) != 1 || !leases[0].ExpiresAt.After(time.Now()) {
		t.Fatalf("leases = %+v, want one ahead of now, of %s with its holder and its label", leases, claimed)
	}
	granted := leases[0].ExpiresAt
	before, err := storage.GetIssue(ctx, claimed)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}

	// The lease column holds whole seconds, so renewals within one second show none.
	for deadline := time.Now().Add(30 * time.Second); !leases[0].ExpiresAt.After(granted); {
		if time.Now().After(deadline) {
			t.Fatalf("renewals for 30 s left the lease at %v", granted)
		}
		if err := store.RenewClaimLease(ctx, claimed, holder, time.Time{}); err != nil {
			t.Fatalf("RenewClaimLease: %v", err)
		}
		if leases, err = store.ClaimLeases(ctx); err != nil || len(leases) != 1 {
			t.Fatalf("after a renewal leases = %+v (%v), want one", leases, err)
		}
	}
	after, err := storage.GetIssue(ctx, claimed)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if after.RowVersion != before.RowVersion || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a renewal changed the bead: version %d to %d, updated %v to %v",
			before.RowVersion, after.RowVersion, before.UpdatedAt, after.UpdatedAt)
	}

	// The lease was granted by the first heartbeat, and the later ones left that time.
	claimedAt := time.Now()
	if err := store.RenewClaimLease(ctx, claimed, holder, claimedAt); err != nil {
		t.Fatalf("a claim that was there: %v", err)
	}
	if err := store.RenewClaimLease(ctx, claimed, holder, claimedAt.Add(-time.Hour)); !errors.Is(err, ErrClaimLeaseNotHeld) {
		t.Fatalf("a claim made later: err = %v, want ErrClaimLeaseNotHeld", err)
	}

	refused := func(why, id, as string) {
		t.Helper()
		if err := store.RenewClaimLease(ctx, id, as, time.Time{}); !errors.Is(err, ErrClaimLeaseNotHeld) {
			t.Fatalf("%s: err = %v, want ErrClaimLeaseNotHeld", why, err)
		}
	}
	refused("somebody else's name", claimed, "worker-2")
	refused("no such bead", "none-404", holder)
	if err := store.Close(claimed); err != nil {
		t.Fatalf("Close: %v", err)
	}
	refused("a closed bead", claimed, holder)
}
