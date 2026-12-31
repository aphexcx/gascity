//go:build integration

package beads

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// SetForeignLedgerEnvForIntegration gives the test the environment of a shell that is
// set up for another ledger: the variables that decide, before a workspace's own files,
// where bd and its library find a ledger and how they sign in to it. What they name are
// empty stand-ins. The function that it returns says which of those were used.
func SetForeignLedgerEnvForIntegration(t *testing.T) (used func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "led") // t.TempDir is too long for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var mu sync.Mutex
	var calls []string
	listen := func(network, address string) net.Addr {
		listener, err := net.Listen(network, address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				_ = conn.Close()
				mu.Lock()
				calls = append(calls, "its server by "+network)
				mu.Unlock()
			}
		}()
		return listener.Addr()
	}
	folder, root, signedIn := filepath.Join(dir, "ledger"), filepath.Join(dir, "root"), filepath.Join(dir, "signed-in")
	signIn := filepath.Join(dir, "sign-in")
	if err := os.WriteFile(signIn, []byte("#!/bin/sh\ntouch '"+signedIn+"'\necho nobody\n"), 0o755); err != nil { //nolint:gosec // a stand-in program
		t.Fatal(err)
	}
	port := strconv.Itoa(listen("tcp", "127.0.0.1:0").(*net.TCPAddr).Port)
	for key, value := range map[string]string{
		"BEADS_DIR":                      folder,
		"BEADS_DOLT_SERVER_SOCKET":       listen("unix", filepath.Join(dir, "sock")).String(),
		"BEADS_DOLT_SERVER_HOST":         "127.0.0.1",
		"BEADS_DOLT_SERVER_PORT":         port,
		"BEADS_DOLT_PORT":                port,
		"BEADS_DOLT_CREDENTIAL_COMMAND":  signIn,
		"BEADS_PROXIED_SERVER_ROOT_PATH": root,
	} {
		t.Setenv(key, value)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		all := slices.Clone(calls)
		for path, what := range map[string]string{folder: "its folder", root: "its proxy's folder", signedIn: "its command to sign in"} {
			if _, err := os.Stat(path); err == nil {
				all = append(all, what)
			}
		}
		slices.Sort(all)
		return slices.Compact(all)
	}
}

// StartDoltServerForIntegration starts a Dolt server of the test's own and returns its port.
func StartDoltServerForIntegration(t *testing.T) int {
	t.Helper()
	return startTestDoltServer(t)
}

// A focused run of these tests has the environment of the shell that it is typed in,
// which can be set up for a ledger that matters.
func TestClaimLeaseLedgerIsTheTestsOwn(t *testing.T) {
	used := SetForeignLedgerEnvForIntegration(t)
	t.Run("open", func(t *testing.T) {
		store, _ := claimLeaseLedger(t)
		if _, err := store.Create(Bead{Title: "in its own ledger", Type: "task"}); err != nil {
			t.Errorf("Create: %v", err)
		}
	})
	if got := used(); len(got) != 0 {
		t.Fatalf("of another ledger the test used %q", got)
	}
}

// claimLeaseLedger opens a ledger of the test's own, on a Dolt server of its own.
func claimLeaseLedger(t *testing.T) (*NativeDoltStore, beadslib.Storage) {
	t.Helper()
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
	t.Setenv("HOME", t.TempDir()) // the library looks for defaults and passwords there too
	storage, _, err := openNativeStorageWithoutAmbientEnvWithCredentialCommand(ctx, filepath.Dir(beadsDir), "", false)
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
	return newNativeDoltStoreWithStorageAndPrefix(storage, "controller", "gc"), storage
}

// TestNativeDoltStoreClaimLeasesAgainstRealDolt keeps the capability honest
// against bd's own lease table: a claim set by a plain update has no lease and is
// not listed, a renewal of a leased claim moves the lease and changes no bead, and
// a holder whose claim is gone is refused in the form callers tell apart from a
// failed write.
func TestNativeDoltStoreClaimLeasesAgainstRealDolt(t *testing.T) {
	ctx := context.Background()
	store, storage := claimLeaseLedger(t)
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
