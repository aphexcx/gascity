//go:build integration

package beads

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestNativeDoltStoreClaimLeasesAgainstRealDolt keeps the capability honest
// against bd's own lease table: a claim set by a plain update has no lease and is
// not listed, a renewal of a leased claim moves the lease and changes no bead, and
// a holder whose claim is gone is refused in the form callers tell apart from a
// failed write.
func TestNativeDoltStoreClaimLeasesAgainstRealDolt(t *testing.T) {
	ctx := context.Background()
	store := openRealNativeDoltStoreForCAS(t, "controller")
	storage, release, err := store.acquireStorage()
	if err != nil {
		t.Fatalf("acquire storage: %v", err)
	}
	defer release()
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
	if err := store.RenewClaimLease(ctx, claimed, holder); err != nil {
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
		if err := store.RenewClaimLease(ctx, claimed, holder); err != nil {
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

	refused := func(why, id, as string) {
		t.Helper()
		if err := store.RenewClaimLease(ctx, id, as); !errors.Is(err, ErrClaimLeaseNotHeld) {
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
