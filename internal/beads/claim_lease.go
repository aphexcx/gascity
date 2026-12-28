package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	beadslib "github.com/steveyegge/beads"
	beadsops "github.com/steveyegge/beads/issueops"
)

// ErrClaimLeaseNotHeld reports that the holder a renewal named has no live
// claim on the bead any more: it was closed, released, reclaimed or taken by
// somebody else since the caller read it, or it is a wisp, which bd never
// leases. Nothing was renewed and nothing needs repair.
var ErrClaimLeaseNotHeld = errors.New("claim lease not held")

// ErrClaimLeaseUnsupported reports a store whose claims carry no lease.
var ErrClaimLeaseUnsupported = errors.New("claim leases unsupported by this store")

// ClaimLease is a claim that carries a lease.
type ClaimLease struct {
	BeadID    string
	Holder    string // the assignee, as the claim spells it
	Labels    []string
	ExpiresAt time.Time
}

// ClaimLeaseRenewer is the optional capability of a store whose claims carry a
// lease that runs out unless it is renewed. Resolve it with
// ClaimLeaseRenewerFor, which looks through the store wrappers.
type ClaimLeaseRenewer interface {
	// ClaimLeases reads the claims that carry a lease; one set by a plain update
	// carries none and is left out. It is a live read: a cached row does not show
	// a renewal, which changes no bead.
	ClaimLeases(ctx context.Context) ([]ClaimLease, error)

	// RenewClaimLease pushes the lease of the claim that holder has on id
	// forward by the backend's own TTL, and writes the lease alone. It acts AS
	// the holder, so the backend's own fence decides: a claim holder no longer
	// has is ErrClaimLeaseNotHeld, never somebody else's lease renewed.
	//
	// Renew only what ClaimLeases names. For a claim without a lease the backend
	// grants one, and records that as a change of the bead.
	RenewClaimLease(ctx context.Context, id, holder string) error
}

// ClaimLeaseRenewerHandleProvider is a store wrapper that answers for the store
// behind it: whether that one keeps leases, and through what.
type ClaimLeaseRenewerHandleProvider interface {
	ClaimLeaseRenewerHandle() (ClaimLeaseRenewer, bool)
}

// ClaimLeaseRenewerFor resolves the lease capability of store, following the
// declared resolution targets and the handles of its wrappers.
func ClaimLeaseRenewerFor(store Store) (ClaimLeaseRenewer, bool) {
	if store == nil {
		return nil, false
	}
	store = followConditionalWritesResolveTarget(store)
	if wrapper, ok := store.(ClaimLeaseRenewerHandleProvider); ok {
		return wrapper.ClaimLeaseRenewerHandle()
	}
	renewer, ok := store.(ClaimLeaseRenewer)
	return renewer, ok
}

var (
	_ ClaimLeaseRenewer               = (*BdStore)(nil)
	_ ClaimLeaseRenewer               = (*NativeDoltStore)(nil)
	_ ClaimLeaseRenewerHandleProvider = (*CachingStore)(nil)
)

// ClaimLeases implements ClaimLeaseRenewer through bd list.
func (s *BdStore) ClaimLeases(ctx context.Context) ([]ClaimLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// One try, here and in the renewal: the caller comes back in a minute, and a
	// second try of a bd that hangs would hold a city stop up as long again.
	out, err := s.runner(s.dir, "bd", "list", "--json", "--limit", "0", "--status=in_progress")
	if err != nil {
		return nil, fmt.Errorf("reading claim leases: bd list: %w", err)
	}
	var rows []struct {
		ID             string     `json:"id"`
		Assignee       string     `json:"assignee"`
		Labels         []string   `json:"labels"`
		LeaseExpiresAt *time.Time `json:"lease_expires_at"`
	}
	if err := json.Unmarshal(extractJSON(out), &rows); err != nil {
		return nil, fmt.Errorf("reading claim leases: parsing bd list: %w", err)
	}
	var leases []ClaimLease
	for _, row := range rows {
		if row.LeaseExpiresAt != nil {
			leases = append(leases, ClaimLease{BeadID: row.ID, Holder: row.Assignee, Labels: row.Labels, ExpiresAt: *row.LeaseExpiresAt})
		}
	}
	return leases, nil
}

// RenewClaimLease implements ClaimLeaseRenewer through bd heartbeat.
func (s *BdStore) RenewClaimLease(ctx context.Context, id, holder string) error {
	if err := validateClaimLeaseNames(id, holder); err != nil {
		return err
	}
	if strings.HasPrefix(id, "-") {
		return fmt.Errorf("renewing claim lease: bead id %q reads as a flag", id)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := s.runner(s.dir, "bd", s.bdTransientWriteArgs([]string{"heartbeat", id, "--actor=" + holder, "--json"})...)
	if err == nil {
		return nil
	}
	detail := bdStdoutErrorDetail(out)
	if isBdLeaseNotHeldMessage(detail+" "+err.Error()) || isBdBeadNotFound(fmt.Errorf("%s: %w", detail, err)) {
		return fmt.Errorf("renewing claim lease of %q for %q: %w (%s)", id, holder, ErrClaimLeaseNotHeld, detail)
	}
	return fmt.Errorf("renewing claim lease of %q for %q: %w: %s", id, holder, err, detail)
}

// isBdLeaseNotHeldMessage recognizes the refusals bd heartbeat answers a caller
// without a live claim on the bead.
func isBdLeaseNotHeldMessage(msg string) bool {
	if isBdClaimConflictMessage(msg) {
		return true
	}
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "lease not held") || strings.Contains(msg, "not claimable")
}

// ClaimLeases implements ClaimLeaseRenewer through the beads library.
func (s *NativeDoltStore) ClaimLeases(ctx context.Context) ([]ClaimLease, error) {
	var leases []ClaimLease
	err := s.withReadRetry(ctx, "claim-leases", func(ctx context.Context, storage beadslib.Storage) error {
		leases = nil
		status := beadslib.StatusInProgress
		issues, err := storage.SearchIssues(ctx, "", beadslib.IssueFilter{Status: &status})
		for _, issue := range issues {
			if issue.LeaseExpiresAt != nil {
				leases = append(leases, ClaimLease{BeadID: issue.ID, Holder: issue.Assignee, Labels: issue.Labels, ExpiresAt: *issue.LeaseExpiresAt})
			}
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("reading claim leases: %w", err)
	}
	return leases, nil
}

// RenewClaimLease implements ClaimLeaseRenewer through the beads library, whose
// heartbeat runs in one transaction and retries a lost Dolt merge itself.
func (s *NativeDoltStore) RenewClaimLease(ctx context.Context, id, holder string) error {
	if err := validateClaimLeaseNames(id, holder); err != nil {
		return err
	}
	storage, release, err := s.acquireStorage()
	if err != nil {
		return err
	}
	defer release()
	heartbeater, err := storage.Heartbeater()
	if err != nil {
		var unsupported *beadslib.ErrUnsupported
		if errors.As(err, &unsupported) {
			return fmt.Errorf("%w: %w", ErrClaimLeaseUnsupported, err)
		}
		return fmt.Errorf("renewing claim lease of %q: %w", id, err)
	}
	ctx, cancel := nativeDoltOperationContext(ctx)
	defer cancel()
	if _, err := heartbeater.Heartbeat(ctx, beadsops.HeartbeatRequest{Actor: holder, IssueID: id}); err != nil {
		var conflict *beadsops.LeaseConflictError
		if errors.As(err, &conflict) || errors.Is(nativeStoreError(id, err), ErrNotFound) {
			return fmt.Errorf("renewing claim lease of %q for %q: %w: %w", id, holder, ErrClaimLeaseNotHeld, err)
		}
		return fmt.Errorf("renewing claim lease of %q for %q: %w", id, holder, err)
	}
	return nil
}

// ClaimLeaseRenewerHandle implements ClaimLeaseRenewerHandleProvider: the backing
// store's leases, if it keeps any. The cache is passed by, because it does not see a
// renewal and a renewal changes no bead in it.
func (c *CachingStore) ClaimLeaseRenewerHandle() (ClaimLeaseRenewer, bool) {
	return ClaimLeaseRenewerFor(c.backing)
}

func validateClaimLeaseNames(id, holder string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("renewing claim lease: bead id is required")
	}
	if strings.TrimSpace(holder) == "" {
		return fmt.Errorf("renewing claim lease of %q: holder is required", id)
	}
	return nil
}
