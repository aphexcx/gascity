package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
	beadsops "github.com/steveyegge/beads/issueops"
)

func TestBdStoreRenewClaimLeaseActsAsTheHolder(t *testing.T) {
	var calls []string
	s := NewBdStore("/city", func(_, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte(`{"id":"bd-42","status":"heartbeat","owner":"worker-1"}`), nil
	})

	if err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1"); err != nil {
		t.Fatalf("RenewClaimLease: %v", err)
	}
	// Only the holder may renew, and the runner's own environment names the
	// controller, so the actor has to be on the command line.
	if want := []string{"bd heartbeat bd-42 --actor=worker-1 --json"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("bd calls = %q, want %q", calls, want)
	}
}

func TestBdStoreRenewClaimLeaseClassifiesRefusals(t *testing.T) {
	exit1 := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		out     string
		err     error
		notHeld bool
	}{
		"another holder":  {`{"error":"heartbeat bd-42: issue already claimed by worker-2"}`, exit1, true},
		"closed":          {`{"error":"heartbeat bd-42: lease not held: issue not claimable: bd-42 status closed"}`, exit1, true},
		"gone":            {`{"error":"issue bd-42 not found"}`, exit1, true},
		"server is away":  {`{"error":"dial tcp 127.0.0.1:1: connect: connection refused"}`, exit1, false},
		"no words at all": {``, exit1, false},
		"bd is missing":   {``, errors.New(`exec: "bd": executable file not found in $PATH`), false},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return []byte(tc.out), tc.err })
			err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1")
			if err == nil {
				t.Fatal("a refused heartbeat was reported as a renewal")
			}
			if got := errors.Is(err, ErrClaimLeaseNotHeld); got != tc.notHeld {
				t.Fatalf("errors.Is(%v, ErrClaimLeaseNotHeld) = %v, want %v", err, got, tc.notHeld)
			}
		})
	}
}

// A blank actor falls back to bd's own default actor, and a flag-shaped id is
// read as a flag, so neither may reach the command line.
func TestBdStoreRenewClaimLeaseRunsNothingForAnUnusableName(t *testing.T) {
	for _, tc := range [][2]string{{"", "worker-1"}, {"--all", "worker-1"}, {"bd-42", " "}} {
		s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) {
			t.Errorf("bd ran for id %q holder %q", tc[0], tc[1])
			return nil, nil
		})
		if err := s.RenewClaimLease(context.Background(), tc[0], tc[1]); err == nil {
			t.Errorf("RenewClaimLease(%q, %q) reported a renewal", tc[0], tc[1])
		}
	}
}

// The caller comes back in a minute, and a bd that hangs is only ended by its own
// time limit, which a second try would double.
func TestBdStoreClaimLeasesTryOnce(t *testing.T) {
	calls := 0
	s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) {
		calls++
		return nil, errors.New("bd timed out after 2m0s")
	})
	if _, err := s.ClaimLeases(context.Background()); err == nil || calls != 1 {
		t.Errorf("ClaimLeases: %v after %d tries, want a failure after one", err, calls)
	}
	calls = 0
	if err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1"); err == nil || calls != 1 {
		t.Errorf("RenewClaimLease: %v after %d tries, want a failure after one", err, calls)
	}
}

func TestBdStoreRenewClaimLeaseStopsWhenTheCallerIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) {
		t.Error("bd ran after the caller had given up")
		return nil, nil
	})
	if err := s.RenewClaimLease(ctx, "bd-42", "worker-1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("RenewClaimLease: %v, want context.Canceled", err)
	}
	if _, err := s.ClaimLeases(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClaimLeases: %v, want context.Canceled", err)
	}
}

func TestBdStoreClaimLeasesNamesOnlyClaimsWithALease(t *testing.T) {
	var calls []string
	out := `[{"id":"bd-1","status":"in_progress","assignee":"worker-1","labels":["owner:here"],"lease_expires_at":"2026-01-02T03:04:05Z"},{"id":"bd-2","status":"in_progress","assignee":"worker-1"}]`
	s := NewBdStore("/city", func(_, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte(out), nil
	})
	got, err := s.ClaimLeases(context.Background())
	if err != nil {
		t.Fatalf("ClaimLeases: %v", err)
	}
	if want := []ClaimLease{{BeadID: "bd-1", Holder: "worker-1", Labels: []string{"owner:here"}, ExpiresAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("leases = %v, want %v", got, want)
	}
	if want := []string{"bd list --json --limit 0 --status=in_progress"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("bd calls = %q, want %q", calls, want)
	}

	out = "not json"
	if got, err := s.ClaimLeases(context.Background()); err == nil {
		t.Fatalf("an unreadable answer was taken for %v", got)
	}
	s = NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return nil, errors.New("exit status 1") })
	if got, err := s.ClaimLeases(context.Background()); err == nil {
		t.Fatalf("a failed listing was taken for %v", got)
	}
}

// leaseStorage is a beads library storage that serves the heartbeat role alone.
type leaseStorage struct {
	beadslib.Storage
	accessorErr error
	err         error
	requests    []beadsops.HeartbeatRequest
	issues      []*beadslib.Issue
	filters     []beadslib.IssueFilter
}

func (s *leaseStorage) SearchIssues(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	s.filters = append(s.filters, filter)
	return s.issues, s.err
}

func (s *leaseStorage) Heartbeater() (beadsops.Heartbeater, error) {
	if s.accessorErr != nil {
		return nil, s.accessorErr
	}
	return s, nil
}

func (s *leaseStorage) Heartbeat(_ context.Context, request beadsops.HeartbeatRequest) (beadsops.HeartbeatResult, error) {
	s.requests = append(s.requests, request)
	return beadsops.HeartbeatResult{}, s.err
}

func TestNativeDoltStoreRenewClaimLeaseActsAsTheHolder(t *testing.T) {
	storage := &leaseStorage{}
	if err := newNativeDoltStoreWithStorage(storage, "controller").RenewClaimLease(context.Background(), "gc-1", "worker-1"); err != nil {
		t.Fatalf("RenewClaimLease: %v", err)
	}
	if want := []beadsops.HeartbeatRequest{{Actor: "worker-1", IssueID: "gc-1"}}; !reflect.DeepEqual(storage.requests, want) {
		t.Fatalf("heartbeats = %+v, want %+v", storage.requests, want)
	}
}

func TestNativeDoltStoreRenewClaimLeaseClassifiesRefusals(t *testing.T) {
	broken := errors.New("driver: bad connection")
	for name, tc := range map[string]struct {
		storage *leaseStorage
		want    error
	}{
		"another holder": {&leaseStorage{err: &beadsops.LeaseConflictError{IssueID: "gc-1", Holder: "worker-2", Err: beadsops.ErrAlreadyClaimed}}, ErrClaimLeaseNotHeld},
		"closed":         {&leaseStorage{err: &beadsops.LeaseConflictError{IssueID: "gc-1", Err: beadsops.ErrLeaseNotHeld}}, ErrClaimLeaseNotHeld},
		"gone":           {&leaseStorage{err: fmt.Errorf("%w: issue gc-1", beadslib.ErrNotFound)}, ErrClaimLeaseNotHeld},
		"no such role":   {&leaseStorage{accessorErr: &beadslib.ErrUnsupported{Op: "Heartbeater", Backend: "test"}}, ErrClaimLeaseUnsupported},
		"server is away": {&leaseStorage{err: broken}, broken},
	} {
		t.Run(name, func(t *testing.T) {
			err := newNativeDoltStoreWithStorage(tc.storage, "controller").RenewClaimLease(context.Background(), "gc-1", "worker-1")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if errors.Is(tc.want, broken) && errors.Is(err, ErrClaimLeaseNotHeld) {
				t.Fatalf("a failed write reads as a lost claim: %v", err)
			}
		})
	}
}

func TestNativeDoltStoreClaimLeasesNamesOnlyClaimsWithALease(t *testing.T) {
	expires := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	storage := &leaseStorage{issues: []*beadslib.Issue{{ID: "gc-1", Assignee: "worker-1", Labels: []string{"owner:here"}, LeaseExpiresAt: &expires}, {ID: "gc-2", Assignee: "worker-1"}}}
	got, err := newNativeDoltStoreWithStorage(storage, "controller").ClaimLeases(context.Background())
	if err != nil {
		t.Fatalf("ClaimLeases: %v", err)
	}
	if want := []ClaimLease{{BeadID: "gc-1", Holder: "worker-1", Labels: []string{"owner:here"}, ExpiresAt: expires}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("leases = %v, want %v", got, want)
	}
	if len(storage.filters) != 1 || storage.filters[0].Status == nil || *storage.filters[0].Status != beadslib.StatusInProgress {
		t.Fatalf("filters = %+v, want one listing of the claims in progress", storage.filters)
	}

	storage.err = errors.New("syntax error")
	if got, err := newNativeDoltStoreWithStorage(storage, "controller").ClaimLeases(context.Background()); err == nil {
		t.Fatalf("a failed listing was taken for %v", got)
	}
}

// leasedMemStore is a MemStore whose claims carry a lease.
type leasedMemStore struct {
	*MemStore
	leases  []ClaimLease
	err     error
	renewed []string
	reads   int
}

func (s *leasedMemStore) ClaimLeases(context.Context) ([]ClaimLease, error) {
	return s.leases, s.err
}

func (s *leasedMemStore) RenewClaimLease(_ context.Context, id, holder string) error {
	s.renewed = append(s.renewed, id+" by "+holder)
	return s.err
}

func (s *leasedMemStore) Get(id string) (Bead, error) {
	s.reads++
	return s.MemStore.Get(id)
}

func (s *leasedMemStore) List(q ListQuery) ([]Bead, error) {
	s.reads++
	return s.MemStore.List(q)
}

// A renewal changes no bead: through the cache it must read none back and
// announce nothing, or every lease of the city would be an event every few minutes.
func TestCachingStoreRenewClaimLeaseLeavesTheCacheAlone(t *testing.T) {
	backing := &leasedMemStore{MemStore: NewMemStore(), leases: []ClaimLease{{BeadID: "gc-1", Holder: "worker-1"}}}
	var events []string
	cache := NewCachingStoreForTest(backing, func(event, id string, _ json.RawMessage) { events = append(events, event+" "+id) })
	work, err := cache.Create(Bead{Title: "claimed", Type: "task"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	events, backing.reads = nil, 0

	renewer, ok := ClaimLeaseRenewerFor(cache)
	if !ok {
		t.Fatal("the cache hides the leases of the store behind it")
	}
	leases, err := renewer.ClaimLeases(context.Background())
	if err != nil || !reflect.DeepEqual(leases, backing.leases) {
		t.Fatalf("ClaimLeases = %v, %v; want the backing store's %v", leases, err, backing.leases)
	}
	if err := renewer.RenewClaimLease(context.Background(), work.ID, "worker-1"); err != nil {
		t.Fatalf("RenewClaimLease: %v", err)
	}
	if want := []string{work.ID + " by worker-1"}; !reflect.DeepEqual(backing.renewed, want) {
		t.Fatalf("backing renewals = %q, want %q", backing.renewed, want)
	}
	if len(events) != 0 || backing.reads != 0 {
		t.Fatalf("a renewal announced %q and cost %d bead reads", events, backing.reads)
	}
}

func TestClaimLeaseRenewerForLooksThroughTheWrappers(t *testing.T) {
	leased := &leasedMemStore{MemStore: NewMemStore()}
	for name, tc := range map[string]struct {
		store Store
		want  bool
	}{
		"nil":                       {nil, false},
		"a store without leases":    {NewMemStore(), false},
		"a cache over one":          {NewCachingStoreForTest(NewMemStore(), nil), false},
		"a class store over none":   {WorkStore{}, false},
		"a store with leases":       {leased, true},
		"a cache over it":           {NewCachingStoreForTest(leased, nil), true},
		"a class store over that":   {WorkStore{Store: NewCachingStoreForTest(leased, nil)}, true},
		"a cache over a class view": {NewCachingStoreForTest(GraphStore{Store: leased}, nil), true},
		"bd":                        {NewBdStore("/city", nil), true},
	} {
		if renewer, ok := ClaimLeaseRenewerFor(tc.store); ok != tc.want || (renewer != nil) != tc.want {
			t.Errorf("%s: ClaimLeaseRenewerFor = %T, %v; want %v", name, renewer, ok, tc.want)
		}
	}
}
