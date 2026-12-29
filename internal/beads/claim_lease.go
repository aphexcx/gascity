package beads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/gastownhall/gascity/internal/beadmeta"
	beadslib "github.com/steveyegge/beads"
	beadsops "github.com/steveyegge/beads/issueops"
)

// ErrClaimLeaseNotHeld reports that the holder a renewal named has no live
// claim on the bead any more: it was closed, released, reclaimed or taken by
// somebody else since the caller read it, or it is a wisp, which bd never
// leases. Nothing was renewed and nothing needs repair.
var ErrClaimLeaseNotHeld = errors.New("claim lease not held")

// ErrClaimLeaseUnsupported reports a store whose claims carry no lease, or one in which
// a lease cannot be renewed without changing more than the lease.
var ErrClaimLeaseUnsupported = errors.New("claim leases unsupported by this store")

// ClaimLease is a claim that carries a lease.
type ClaimLease struct {
	BeadID    string
	Holder    string // the assignee, as the claim spells it
	Labels    []string
	ExpiresAt time.Time
	// SessionID and ClaimedAt are the session that gc hook --claim wrote on the bead and
	// the time that it wrote there first. A release leaves both on it and a claim made
	// past the hook writes neither, so they can be those of an earlier claim.
	SessionID string
	ClaimedAt time.Time
}

// ClaimLeaseRenewer is the optional capability of a store whose claims carry a
// lease that runs out unless it is renewed. Resolve it with
// ClaimLeaseRenewerFor, which looks through the store wrappers.
type ClaimLeaseRenewer interface {
	// ClaimLeases reads every claim that carries a lease, whatever kind of bead it is
	// on; one set by a plain update carries none and is left out. It is a live read:
	// a cached row does not show a renewal, which changes no bead. Leases come with a
	// PartialResultError when only some rows could not be read.
	ClaimLeases(ctx context.Context) ([]ClaimLease, error)

	// RenewClaimLease pushes the lease of the claim that holder has on id
	// forward by the backend's own TTL, and writes the lease alone. It acts AS
	// the holder, so the backend's own fence decides: a claim holder no longer
	// has is ErrClaimLeaseNotHeld, never somebody else's lease renewed.
	//
	// Two holders can have one name. claimedAt, unless it is zero, is a time at which the
	// claim that the caller means was there: one that was made later is
	// ErrClaimLeaseNotHeld as well.
	//
	// Renew only what ClaimLeases names. For a claim without a lease the backend
	// grants one, and records that as a change of the bead.
	RenewClaimLease(ctx context.Context, id, holder string, claimedAt time.Time) error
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

// bdClaimLeaseListArgs lists every claim in progress. bd list leaves pinned rows,
// gates, templates and infrastructure types out unless each is asked for, and it
// narrows a listing to the labels of its directory (execEnvFor lifts that here). A
// lease on a row left out would run out under a live holder, without a word.
var bdClaimLeaseListArgs = []string{
	"list", "--json", "--all", "--include-infra", "--include-gates", "--include-templates",
	"--limit", "0", "--status=in_progress",
}

// ClaimLeases implements ClaimLeaseRenewer through bd list.
func (s *BdStore) ClaimLeases(ctx context.Context) ([]ClaimLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.leaseUpdateJudged.Store(false)
	// One try, here and in the renewal: the caller comes back in a minute, and a
	// second try of a bd that hangs would hold a city stop up as long again.
	out, err := s.runner(s.dir, "bd", bdClaimLeaseListArgs...)
	if err != nil {
		return nil, fmt.Errorf("reading claim leases: bd list: %w", err)
	}
	rows, err := bdListIssueRows(extractJSON(out))
	if err != nil {
		return nil, fmt.Errorf("reading claim leases: parsing bd list: %w", err)
	}
	var leases []ClaimLease
	var unread error
	for _, raw := range rows {
		var row struct {
			ID             string          `json:"id"`
			Assignee       string          `json:"assignee"`
			Labels         []string        `json:"labels"`
			Metadata       json.RawMessage `json:"metadata"`
			LeaseExpiresAt *time.Time      `json:"lease_expires_at"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			unread = errors.Join(unread, fmt.Errorf("%s: %w", row.ID, err))
			continue
		}
		if row.LeaseExpiresAt == nil {
			continue
		}
		sessionID, claimedAt, err := claimStamp(row.Metadata)
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("%s: %w", row.ID, err))
			continue
		}
		leases = append(leases, ClaimLease{
			BeadID: row.ID, Holder: row.Assignee, SessionID: sessionID, ClaimedAt: claimedAt,
			Labels: row.Labels, ExpiresAt: *row.LeaseExpiresAt,
		})
	}
	return leases, partialClaimLeases(unread)
}

// claimStamp reads what gc hook --claim wrote on a bead. A time that cannot be read is
// zero, like one that is not there: neither shows which claim the session made.
func claimStamp(metadata json.RawMessage) (sessionID string, claimedAt time.Time, err error) {
	values, err := metadataMapFromNative(metadata)
	if err != nil {
		return "", time.Time{}, err
	}
	if at, err := time.Parse(time.RFC3339, strings.TrimSpace(values[beadmeta.ClaimedAtMetadataKey])); err == nil {
		claimedAt = at.UTC()
	}
	return strings.TrimSpace(values[beadmeta.SessionIDMetadataKey]), claimedAt, nil
}

// partialClaimLeases is the error of a listing in which some rows could not be read:
// the leases of the others come with it.
func partialClaimLeases(unread error) error {
	if unread == nil {
		return nil
	}
	return &PartialResultError{Op: "reading claim leases", Err: unread}
}

// bdLeaseTTL is how long bd grants and renews a lease for (its DefaultLeaseTTL, which
// neither the program nor the library lets a caller change or read).
const bdLeaseTTL = 5 * time.Minute

// latestGrant is the latest time that bd can have on the lease of a claim that was there
// at claimedAt. bd rounds the time of a grant to a whole second, up as well, and gc hook
// cuts the time that it writes down to one.
func latestGrant(claimedAt time.Time) time.Time {
	return claimedAt.UTC().Add(time.Second)
}

// RenewClaimLease implements ClaimLeaseRenewer with the statement bd heartbeat itself
// runs for a claim that has a lease. The verb is not used because it also makes the
// bead the one that a later bd update or bd close without an id changes, for whoever
// types it in this ledger, and no flag of bd turns that off.
//
// The bead's own row is the fence. Everything in bd that ends a claim or gives it to
// somebody else deletes the lease row too, so a row that is still there under a bead
// in progress for holder is the lease of that claim. An update that changes nothing
// matches no row in Dolt, so a second renewal within one second reads as not held.
// Only a new claim, or a heartbeat that finds no lease, writes granted_at.
func (s *BdStore) RenewClaimLease(ctx context.Context, id, holder string, claimedAt time.Time) error {
	if err := validateClaimLeaseNames(id, holder); err != nil {
		return err
	}
	if err := s.guardRelocatedClassIDs("renew-claim-lease "+id, id); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.leaseUpdateIsAllItCommits(); err != nil {
		return fmt.Errorf("renewing claim lease of %q: %w", id, err)
	}
	granted := ""
	if !claimedAt.IsZero() {
		granted = " AND granted_at <= " + bdSQLStringLiteral(latestGrant(claimedAt).Format(time.DateTime))
	}
	now := time.Now().UTC().Round(time.Second) // the columns hold whole seconds
	rows, err := s.updateClaimLease("UPDATE leases SET lease_expires_at = " + bdSQLStringLiteral(now.Add(bdLeaseTTL).Format(time.DateTime)) +
		", heartbeat_at = " + bdSQLStringLiteral(now.Format(time.DateTime)) +
		" WHERE issue_id = " + bdSQLStringLiteral(id) + granted +
		" AND EXISTS (SELECT 1 FROM issues WHERE id = " + bdSQLStringLiteral(id) +
		" AND status = 'in_progress' AND assignee = " + bdSQLStringLiteral(holder) + ")")
	if err == nil && rows == 0 {
		err = ErrClaimLeaseNotHeld
	}
	if err != nil {
		return fmt.Errorf("renewing claim lease of %q for %q: %w", id, holder, err)
	}
	return nil
}

// bdProxyLeavesVersionOut is the first bd whose bd sql ends a write through the proxy
// without a version commit when the auto-commit is off. An older one takes no notice.
const bdProxyLeavesVersionOut = "v1.3.1"

// leaseUpdateIsAllItCommits reports ErrClaimLeaseUnsupported when an update of the lease
// table would commit what others have left uncommitted in the ledger, even one that
// matches no lease. A good answer holds until the next listing of the leases: bd can be
// replaced under a controller that runs on.
func (s *BdStore) leaseUpdateIsAllItCommits() error {
	if s.leaseUpdateJudged.Load() {
		return nil
	}
	proxied, err := s.persistsProxiedServerMode()
	if err != nil {
		return err
	}
	// With a redirect bd goes by what stands in another folder, whatever stands here.
	_, elsewhere := os.Stat(filepath.Join(s.dir, ".beads", "redirect"))
	if !proxied && errors.Is(elsewhere, os.ErrNotExist) {
		s.leaseUpdateJudged.Store(true)
		return nil
	}
	version, err := s.BDVersion()
	if err != nil {
		return err
	}
	if semver.Compare("v"+strings.TrimPrefix(version, "v"), bdProxyLeavesVersionOut) < 0 {
		return fmt.Errorf("%w: through a proxy, bd sql of bd %s also commits what others have left uncommitted; that of bd %s does not",
			ErrClaimLeaseUnsupported, version, strings.TrimPrefix(bdProxyLeavesVersionOut, "v"))
	}
	s.leaseUpdateJudged.Store(true)
	return nil
}

// updateClaimLease runs one update of the lease table and returns how many rows it
// matched. bd sql refuses an embedded database, which dolt sql reaches in its folder.
//
// On a proxied ledger bd sql ends a write with a version commit of its own, which takes
// in whatever anybody has left uncommitted there. With the auto-commit off it ends with
// the plain SQL COMMIT that bd heartbeat ends with, and the lease table has no versions:
// see leaseUpdateIsAllItCommits for the bd that does not.
func (s *BdStore) updateClaimLease(update string) (int, error) {
	out, err := s.runner(s.dir, "bd", "--dolt-auto-commit", "off", "sql", "--json", update)
	if isBdSQLUnsupportedInEmbeddedMode(err) {
		doltDir, ok, dirErr := s.embeddedDoltDir()
		if dirErr != nil {
			return 0, dirErr
		}
		if !ok {
			return 0, fmt.Errorf("%w: %w", ErrClaimLeaseUnsupported, err)
		}
		out, err = s.runner(doltDir, "dolt", "sql", "-r", "json", "-q", update+"; SELECT ROW_COUNT() AS rows_affected")
		if err != nil {
			return 0, fmt.Errorf("dolt sql: %w", err)
		}
		return parseDoltRowsAffected(out)
	}
	if err != nil {
		return 0, fmt.Errorf("bd sql: %w: %s", err, bdStdoutErrorDetail(out))
	}
	var result struct {
		RowsAffected *int `json:"rows_affected"`
	}
	if err := json.Unmarshal(extractJSON(out), &result); err != nil {
		return 0, fmt.Errorf("parsing bd sql: %w", err)
	}
	if result.RowsAffected == nil {
		return 0, fmt.Errorf("bd sql does not say what it changed: %s", truncateRawOutput(out, 200))
	}
	return *result.RowsAffected, nil
}

// ClaimLeases implements ClaimLeaseRenewer through the beads library.
func (s *NativeDoltStore) ClaimLeases(ctx context.Context) ([]ClaimLease, error) {
	var leases []ClaimLease
	var unread error
	err := s.withReadRetry(ctx, "claim-leases", func(ctx context.Context, storage beadslib.Storage) error {
		leases, unread = nil, nil
		status := beadslib.StatusInProgress
		issues, err := storage.SearchIssues(ctx, "", beadslib.IssueFilter{Status: &status})
		for _, issue := range issues {
			if issue.LeaseExpiresAt == nil {
				continue
			}
			sessionID, claimedAt, err := claimStamp(issue.Metadata)
			if err != nil {
				unread = errors.Join(unread, fmt.Errorf("%s: %w", issue.ID, err))
				continue
			}
			leases = append(leases, ClaimLease{
				BeadID: issue.ID, Holder: issue.Assignee, SessionID: sessionID, ClaimedAt: claimedAt,
				Labels: issue.Labels, ExpiresAt: *issue.LeaseExpiresAt,
			})
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("reading claim leases: %w", err)
	}
	return leases, partialClaimLeases(unread)
}

// RenewClaimLease implements ClaimLeaseRenewer through the beads library, whose
// heartbeat runs in one transaction and retries a lost Dolt merge itself.
func (s *NativeDoltStore) RenewClaimLease(ctx context.Context, id, holder string, claimedAt time.Time) error {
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
	if !claimedAt.IsZero() {
		if err := nativeClaimGrantedBy(ctx, storage, id, latestGrant(claimedAt)); err != nil {
			return fmt.Errorf("renewing claim lease of %q for %q: %w", id, holder, err)
		}
	}
	if _, err := heartbeater.Heartbeat(ctx, beadsops.HeartbeatRequest{Actor: holder, IssueID: id}); err != nil {
		var conflict *beadsops.LeaseConflictError
		if errors.As(err, &conflict) || errors.Is(nativeStoreError(id, err), ErrNotFound) {
			return fmt.Errorf("renewing claim lease of %q for %q: %w: %w", id, holder, ErrClaimLeaseNotHeld, err)
		}
		return fmt.Errorf("renewing claim lease of %q for %q: %w", id, holder, err)
	}
	return nil
}

// nativeClaimGrantedBy reports ErrClaimLeaseNotHeld unless the bead has a lease that was
// granted by then. The library's heartbeat takes no such condition, and its rows do not
// show the time.
func nativeClaimGrantedBy(ctx context.Context, storage beadslib.Storage, id string, then time.Time) error {
	accessor, ok := storage.(interface{ DB() *sql.DB })
	if !ok || accessor.DB() == nil {
		return fmt.Errorf("%w: when a lease was granted cannot be read", ErrClaimLeaseUnsupported)
	}
	var leases int
	err := accessor.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM leases WHERE issue_id = ? AND granted_at <= ?", id, then).Scan(&leases)
	if err != nil {
		return fmt.Errorf("reading when it was granted: %w", err)
	}
	if leases == 0 {
		return ErrClaimLeaseNotHeld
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
