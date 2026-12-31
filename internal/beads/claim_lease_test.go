package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
	beadsops "github.com/steveyegge/beads/issueops"
)

// leaseUpdate is the one statement a renewal through bd may run: it moves the lease
// of a ticket that the holder still has in progress, and nothing else.
var leaseUpdate = regexp.MustCompile(`^UPDATE leases SET lease_expires_at = '([0-9: -]{19})', heartbeat_at = '([0-9: -]{19})'` +
	` WHERE issue_id = '(.*?)'(?: AND granted_at <= '([0-9: -]{19})')? AND EXISTS \(SELECT 1 FROM issues WHERE id = '(.*)' AND status = 'in_progress' AND assignee = '(.*)'\)$`)

// bd heartbeat makes the ticket it renews the one that a later bd update without an
// id changes, for whoever types it in that ledger. No verb that does may run here, and
// bd sql commits a version of a proxied ledger unless the auto-commit is off.
func TestBdStoreRenewClaimLeaseWritesTheLeaseAlone(t *testing.T) {
	var calls [][]string
	s := NewBdStore("/city", func(dir, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{dir, name}, args...))
		return []byte(`{"rows_affected":1}`), nil
	})

	before := time.Now().UTC().Add(-time.Second)
	var m []string
	for _, tc := range []struct {
		claimedAt time.Time
		granted   string // the latest time of the grant
	}{
		{time.Time{}, ""},
		{time.Date(2026, 1, 2, 3, 4, 59, 0, time.FixedZone("there", 3600)), "2026-01-02 02:05:00"},
	} {
		calls = nil
		if err := s.RenewClaimLease(context.Background(), "bd-42", `o'worker\1`, tc.claimedAt); err != nil {
			t.Fatalf("RenewClaimLease: %v", err)
		}
		want := []string{"/city", "bd", "--dolt-auto-commit", "off", "sql", "--json"}
		if len(calls) != 1 || len(calls[0]) != 7 || !reflect.DeepEqual(calls[0][:6], want) {
			t.Fatalf("calls = %q, want one of %q with one statement", calls, want)
		}
		if m = leaseUpdate.FindStringSubmatch(calls[0][6]); m == nil {
			t.Fatalf("statement = %s, want %s", calls[0][6], leaseUpdate)
		}
		if want := []string{"bd-42", tc.granted, "bd-42", `o''worker\\1`}; !reflect.DeepEqual(m[3:], want) {
			t.Fatalf("ticket, latest grant, ticket, holder = %q, want %q", m[3:], want)
		}
	}
	expires, err := time.Parse(time.DateTime, m[1])
	if err != nil {
		t.Fatal(err)
	}
	beat, err := time.Parse(time.DateTime, m[2])
	if err != nil {
		t.Fatal(err)
	}
	if beat.Before(before) || beat.After(time.Now().UTC().Add(time.Second)) || expires.Sub(beat) != 5*time.Minute {
		t.Fatalf("heartbeat at %v, lease until %v; want now, and bd's five minutes from it", beat, expires)
	}
}

// Through a proxy, a bd before 1.3.1 ends every write with a version commit that takes in
// what others have not committed yet, whatever the auto-commit is set to. No renewal is
// worth that, not even one that would match no lease.
func TestBdStoreRenewClaimLeaseIsWithheldFromABdThatCommitsMore(t *testing.T) {
	const renewal = "--dolt-auto-commit"
	for name, tc := range map[string]struct {
		mode, version string
		want          []string // what bd is asked for, by its first word
		unsupported   bool
		redirected    bool // the folder sends bd on to another
	}{
		"an old bd and a proxy":               {"proxied-server", "bd version 1.3.0 (185dc447a)", []string{"version"}, true, false},
		"a candidate of the next":             {"Proxied-Server ", "bd version 1.3.1-rc.1 (abc)", []string{"version"}, true, false},
		"an old bd and a ledger elsewhere":    {"server", "bd version 1.3.0 (185dc447a)", []string{"version"}, true, true},
		"a later bd and a ledger elsewhere":   {"server", "bd version 1.4.0 (f6ea30e90)", []string{"version", renewal}, false, true},
		"the first bd that leaves it out":     {"proxied-server", "bd version 1.3.1 (43ba1e2eb)", []string{"version", renewal}, false, false},
		"a later bd":                          {"proxied-server", "bd version 1.4.0 (f6ea30e90)", []string{"version", renewal}, false, false},
		"a bd that does not say which it is":  {"proxied-server", "bd", []string{"version"}, false, false},
		"an old bd that reaches the server":   {"server", "bd version 1.3.0 (185dc447a)", []string{renewal}, false, false},
		"an old bd and a ledger without mode": {"", "bd version 1.3.0 (185dc447a)", []string{renewal}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
				t.Fatal(err)
			}
			metadata := fmt.Sprintf(`{"backend":"dolt","dolt_mode":%q,"dolt_database":"tst"}`, tc.mode)
			if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(metadata), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.redirected {
				if err := os.WriteFile(filepath.Join(dir, ".beads", "redirect"), []byte("/elsewhere/.beads\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var asked []string
			s := NewBdStore(dir, func(_, _ string, args ...string) ([]byte, error) {
				asked = append(asked, args[0])
				if args[0] == "version" {
					return []byte(tc.version), nil
				}
				return []byte(`{"rows_affected":1}`), nil
			})
			err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1", time.Time{})
			if !slices.Equal(asked, tc.want) {
				t.Errorf("bd was asked for %q, want %q", asked, tc.want)
			}
			if renewed := slices.Contains(tc.want, renewal); (err == nil) != renewed {
				t.Errorf("RenewClaimLease: %v, want a renewal: %v", err, renewed)
			}
			if got := errors.Is(err, ErrClaimLeaseUnsupported); got != tc.unsupported {
				t.Errorf("errors.Is(%v, ErrClaimLeaseUnsupported) = %v, want %v", err, got, tc.unsupported)
			}
		})
	}
}

// A round renews many leases after one listing, and bd can be replaced between two rounds.
func TestBdStoreRenewClaimLeaseAsksForTheVersionOnceAListing(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"proxied-server"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	version, asked := "1.3.1", 0
	s := NewBdStore(dir, func(_, _ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "version":
			asked++
			return []byte("bd version " + version), nil
		case "list":
			return []byte(`[]`), nil
		}
		return []byte(`{"rows_affected":1}`), nil
	})
	renewTwice := func() (err error) {
		if _, err := s.ClaimLeases(context.Background()); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			err = s.RenewClaimLease(context.Background(), "bd-42", "worker-1", time.Time{})
		}
		return err
	}
	if err := renewTwice(); err != nil || asked != 1 {
		t.Fatalf("RenewClaimLease: %v, bd's version asked for %d times; want renewals after one", err, asked)
	}
	version = "1.3.0"
	if err := renewTwice(); !errors.Is(err, ErrClaimLeaseUnsupported) {
		t.Fatalf("RenewClaimLease with an older bd since the last listing: %v, want ErrClaimLeaseUnsupported", err)
	}
}

// bd sql refuses an embedded database, and dolt sql on its folder is the way there.
func TestBdStoreRenewClaimLeaseReachesAnEmbeddedDatabase(t *testing.T) {
	refused := errors.New("exit status 1: Error: 'bd sql' is not yet supported in embedded mode")
	dir, rows := t.TempDir(), "1"
	var calls []string
	s := NewBdStore(dir, func(at, name string, args ...string) ([]byte, error) {
		calls = append(calls, name)
		if name == "bd" {
			return nil, refused
		}
		if want := filepath.Join(dir, ".beads", "embeddeddolt", "tst"); at != want {
			t.Errorf("dolt ran in %s, want %s", at, want)
		}
		if len(args) != 5 || !reflect.DeepEqual(args[:4], []string{"sql", "-r", "json", "-q"}) || !strings.HasPrefix(args[4], "UPDATE leases SET ") {
			t.Errorf("dolt %q, want the renewal", args)
		}
		return []byte(`{"rows":[{"rows_affected":` + rows + `}]}`), nil
	})
	renew := func() error {
		calls = nil
		return s.RenewClaimLease(context.Background(), "bd-42", "worker-1", time.Time{})
	}
	if err := renew(); !errors.Is(err, ErrClaimLeaseUnsupported) || !reflect.DeepEqual(calls, []string{"bd"}) {
		t.Fatalf("without a folder: %v after %q, want ErrClaimLeaseUnsupported after bd alone", err, calls)
	}

	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded","dolt_database":"tst"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := renew(); err != nil || !reflect.DeepEqual(calls, []string{"bd", "dolt"}) {
		t.Fatalf("RenewClaimLease: %v after %q, want a renewal by dolt", err, calls)
	}
	rows = "0"
	if err := renew(); !errors.Is(err, ErrClaimLeaseNotHeld) {
		t.Fatalf("RenewClaimLease: %v, want ErrClaimLeaseNotHeld", err)
	}
}

func TestBdStoreRenewClaimLeaseClassifiesRefusals(t *testing.T) {
	exit1 := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		out     string
		err     error
		notHeld bool
	}{
		"no such claim now": {`{"rows_affected":0}`, nil, true},
		"server is away":    {`{"error":"exec error: dial tcp 127.0.0.1:1: connect: connection refused"}`, exit1, false},
		"no words at all":   {``, exit1, false},
		"no count":          {`{"status":"ok"}`, nil, false},
		"no answer":         {``, nil, false},
		"bd is missing":     {``, errors.New(`exec: "bd": executable file not found in $PATH`), false},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return []byte(tc.out), tc.err })
			err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1", time.Time{})
			if err == nil {
				t.Fatal("a refused renewal was reported as one")
			}
			if got := errors.Is(err, ErrClaimLeaseNotHeld); got != tc.notHeld {
				t.Fatalf("errors.Is(%v, ErrClaimLeaseNotHeld) = %v, want %v", err, got, tc.notHeld)
			}
		})
	}
}

// A ticket of a class that another store serves is none of this ledger's either.
func TestBdStoreRenewClaimLeaseRunsNothingForAnUnusableName(t *testing.T) {
	for _, tc := range [][2]string{{"", "worker-1"}, {"bd-42", " "}, {"gcg-1", "worker-1"}} {
		s := NewBdStore("/city", func(string, string, ...string) ([]byte, error) {
			t.Errorf("bd ran for id %q holder %q", tc[0], tc[1])
			return nil, nil
		}, WithBdStoreRelocatedClasses(RelocatedClass{Class: "graph", IDPrefix: "gcg"}))
		if err := s.RenewClaimLease(context.Background(), tc[0], tc[1], time.Time{}); err == nil {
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
	if err := s.RenewClaimLease(context.Background(), "bd-42", "worker-1", time.Time{}); err == nil || calls != 1 {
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
	if err := s.RenewClaimLease(ctx, "bd-42", "worker-1", time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("RenewClaimLease: %v, want context.Canceled", err)
	}
	if _, err := s.ClaimLeases(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClaimLeases: %v, want context.Canceled", err)
	}
}

// bd list leaves rows out on its own account: gates, templates, infrastructure types
// and pinned tickets unless each is asked for, and whatever lacks the label that the
// configuration gives the directory. A lease on any of them runs out all the same.
func TestBdStoreClaimLeasesAsksForEveryRow(t *testing.T) {
	var args []string
	s := NewBdStore("/city", func(_, _ string, a ...string) ([]byte, error) {
		args = a
		return []byte(`[]`), nil
	})
	if got, err := s.ClaimLeases(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("ClaimLeases = %v, %v; want none", got, err)
	}
	if len(args) == 0 || args[0] != "list" {
		t.Fatalf("bd %q, want a list", args)
	}
	for _, want := range []string{"--json", "--all", "--include-infra", "--include-gates", "--include-templates", "--limit", "0", "--status=in_progress"} {
		if !slices.Contains(args, want) {
			t.Errorf("bd %q lacks %s", args, want)
		}
	}
	// It would take the labels off the rows as well, and they say whose a ticket is.
	if slices.Contains(args, "--skip-labels") {
		t.Errorf("bd %q strips the labels", args)
	}
	const key = "BD_DIRECTORY_LABELS"
	env := execEnvFor("bd", []string{key + `={"city":"component-a"}`}, map[string]string{key: `{"rig":"component-b"}`}, args...)
	if got := envValues(env, key); !reflect.DeepEqual(got, []string{"{}"}) {
		t.Errorf("%s = %q, want the directory's labels lifted", key, got)
	}
}

func TestClaimLeasesReportsAFailedListing(t *testing.T) {
	failed := errors.New("exit status 1")
	bd := func(out string, err error) *BdStore {
		return NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return []byte(out), err })
	}
	for name, store := range map[string]ClaimLeaseRenewer{
		"bd answers no json": bd("not json", nil),
		"bd fails":           bd("", failed),
		"the library fails":  newNativeDoltStoreWithStorage(&leaseStorage{err: failed}, "controller"),
	} {
		if got, err := store.ClaimLeases(context.Background()); err == nil || len(got) != 0 || IsPartialResult(err) {
			t.Errorf("%s: ClaimLeases = %v, %v; want a failure", name, got, err)
		}
	}
}

// Both roads to a ledger read the same leases from the same rows, with all that says
// whose claim it is: which claims are kept alive must not hang on the road.
func TestClaimLeasesReadTheSameThroughEitherRoad(t *testing.T) {
	expires := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	issue := func(id, kind, metadata string) *beadslib.Issue {
		return &beadslib.Issue{
			ID: id, Title: id, Status: beadslib.StatusInProgress, IssueType: beadslib.IssueType(kind),
			Assignee: "worker-1", Metadata: json.RawMessage(metadata), LeaseExpiresAt: &expires,
		}
	}
	full, unleased := issue("gc-1", "task", `{"gc.session_id":"gc-s1","gc.claimed_at":"2026-01-02T02:00:00Z","n":3}`), issue("gc-4", "task", `{}`)
	full.Labels = []string{"owner:here"}
	unleased.LeaseExpiresAt = nil
	want := []ClaimLease{
		{BeadID: "gc-1", Holder: "worker-1", SessionID: "gc-s1", ClaimedAt: expires.Add(-time.Hour - 4*time.Minute - 5*time.Second), Labels: []string{"owner:here"}, ExpiresAt: expires},
		{BeadID: "gc-2", Holder: "worker-1", ExpiresAt: expires},
		{BeadID: "gc-3", Holder: "worker-1", ExpiresAt: expires},
	}
	storage := &leaseStorage{issues: []*beadslib.Issue{full, issue("gc-2", "task", `{"gc.claimed_at":"at noon"}`), issue("gc-3", "gate", ""), unleased}}
	roads := map[string]ClaimLeaseRenewer{
		"the bd program": NewBdStore("/city", func(string, string, ...string) ([]byte, error) { return json.Marshal(storage.issues) }),
		"the library":    newNativeDoltStoreWithStorage(storage, "controller"),
	}
	for name, road := range roads {
		if got, err := road.ClaimLeases(context.Background()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: leases = %+v, %v; want %+v", name, got, err, want)
		}
	}
	inProgress := beadslib.StatusInProgress
	if !reflect.DeepEqual(storage.filters, []beadslib.IssueFilter{{Status: &inProgress}}) {
		t.Errorf("filters = %+v, want one listing by the status alone", storage.filters)
	}

	// One row that nobody can read does not cost the others their leases.
	storage.issues = []*beadslib.Issue{issue("gc-5", "task", `[]`), issue("gc-2", "task", `{}`)}
	for name, road := range roads {
		got, err := road.ClaimLeases(context.Background())
		if !IsPartialResult(err) || !strings.Contains(err.Error(), "gc-5") || !reflect.DeepEqual(got, want[1:2]) {
			t.Errorf("%s: leases = %+v, %v; want gc-2 and a partial result that names gc-5", name, got, err)
		}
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
	if err := newNativeDoltStoreWithStorage(storage, "controller").RenewClaimLease(context.Background(), "gc-1", "worker-1", time.Time{}); err != nil {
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
			err := newNativeDoltStoreWithStorage(tc.storage, "controller").RenewClaimLease(context.Background(), "gc-1", "worker-1", time.Time{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if errors.Is(tc.want, broken) && errors.Is(err, ErrClaimLeaseNotHeld) {
				t.Fatalf("a failed write reads as a lost claim: %v", err)
			}
		})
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

func (s *leasedMemStore) RenewClaimLease(_ context.Context, id, holder string, _ time.Time) error {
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
	if err := renewer.RenewClaimLease(context.Background(), work.ID, "worker-1", time.Time{}); err != nil {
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
