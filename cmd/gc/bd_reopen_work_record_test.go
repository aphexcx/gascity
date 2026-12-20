package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

const reopenTestCommit = "6cfd30be8e4c15aec29b917056f9e42cfd645c8b"

func reopenTestShipped() map[string]string {
	return map[string]string{
		beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
		beadmeta.WorkCommitMetadataKey:  reopenTestCommit,
		beadmeta.RoutedToMetadataKey:    "rig/worker",
	}
}

func TestClearReopenedWorkRecords(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		code       int
		prior      beads.Bead
		nowStatus  string
		wantCode   int
		wantClear  bool
		wantStderr string
	}{
		{
			name:      "reopen of a closed shipped ticket clears its work record",
			args:      []string{"reopen", "wk-again"},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "open",
			wantClear: true,
		},
		{
			name:      "update --status open of a closed ticket is a reopen",
			args:      []string{"update", "wk-again", "--status", "open"},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "open",
			wantClear: true,
		},
		{
			name:      "update --status=open with a global flag first",
			args:      []string{"--json", "update", "wk-again", "--status=open", "--assignee="},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "open",
			wantClear: true,
		},
		{
			// The release #42 protects: shipped work handed back to the pool
			// without a close must stay out of a fresh claim.
			name:      "release of an in_progress shipped ticket keeps its outcome",
			args:      []string{"update", "wk-again", "--status", "open", "--assignee", ""},
			prior:     beads.Bead{ID: "wk-again", Status: "in_progress", Assignee: "worker-1", Metadata: reopenTestShipped()},
			nowStatus: "open",
		},
		{
			// bd can reopen some ids of a batch and still exit non-zero; each
			// bead that did reopen loses its old outcome, and bd's code stands.
			name:      "a partly failed batch still clears the bead that reopened",
			args:      []string{"reopen", "wk-again"},
			code:      1,
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "open",
			wantCode:  1,
			wantClear: true,
		},
		{
			name:      "a failed reopen writes nothing",
			args:      []string{"reopen", "wk-again"},
			code:      1,
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "closed",
			wantCode:  1,
		},
		{
			name:      "a reopen that did not land keeps the closed record",
			args:      []string{"reopen", "wk-again"},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "closed",
		},
		{
			name:      "update to closed is not a reopen",
			args:      []string{"update", "wk-again", "--status", "closed"},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "closed",
		},
		{
			name:      "an update without a status is not a reopen",
			args:      []string{"update", "wk-again", "--set-metadata", "x=y"},
			prior:     beads.Bead{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()},
			nowStatus: "closed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.prior
			now.Status = tc.nowStatus
			now.Metadata = reopenTestShipped()
			store := beads.NewMemStoreFrom(10, []beads.Bead{now}, nil)
			var stderr bytes.Buffer

			code := clearReopenedWorkRecords(tc.code, tc.args, store, map[string]beads.Bead{tc.prior.ID: tc.prior}, &stderr)

			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d; stderr=%q", code, tc.wantCode, stderr.String())
			}
			got, err := store.Get(tc.prior.ID)
			if err != nil {
				t.Fatal(err)
			}
			outcome := got.Metadata[beadmeta.WorkOutcomeMetadataKey]
			commit := got.Metadata[beadmeta.WorkCommitMetadataKey]
			if tc.wantClear {
				if outcome != "" || commit != "" {
					t.Fatalf("work record = (%q, %q), want cleared", outcome, commit)
				}
				if got.Status == "open" && !beads.IsReadyCandidate(got, time.Now()) {
					t.Fatalf("reopened ticket is still not a ready candidate: %+v", got)
				}
			} else if outcome != beadmeta.WorkOutcomeShipped || commit != reopenTestCommit {
				t.Fatalf("work record = (%q, %q), want kept", outcome, commit)
			}
			if got.Metadata[beadmeta.RoutedToMetadataKey] != "rig/worker" {
				t.Fatalf("gc.routed_to = %q, want kept", got.Metadata[beadmeta.RoutedToMetadataKey])
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}

func TestClearReopenedWorkRecordsMultipleIDs(t *testing.T) {
	store := beads.NewMemStoreFrom(10, []beads.Bead{
		{ID: "wk-1", Status: "open", Metadata: reopenTestShipped()},
		{ID: "wk-2", Status: "open", Metadata: map[string]string{beadmeta.WorkOutcomeMetadataKey: "no-op"}},
		{ID: "wk-3", Status: "open"},
	}, nil)
	prior := map[string]beads.Bead{
		"wk-1": {ID: "wk-1", Status: "closed", Metadata: reopenTestShipped()},
		"wk-2": {ID: "wk-2", Status: "closed", Metadata: map[string]string{beadmeta.WorkOutcomeMetadataKey: "no-op"}},
		"wk-3": {ID: "wk-3", Status: "closed"},
	}
	var stderr bytes.Buffer
	if code := clearReopenedWorkRecords(0, []string{"reopen", "wk-1", "wk-2", "wk-3"}, store, prior, &stderr); code != 0 {
		t.Fatalf("code = %d; stderr=%q", code, stderr.String())
	}
	for _, id := range []string{"wk-1", "wk-2"} {
		b, _ := store.Get(id)
		if b.Metadata[beadmeta.WorkOutcomeMetadataKey] != "" || b.Metadata[beadmeta.WorkCommitMetadataKey] != "" {
			t.Errorf("%s work record = %v, want cleared", id, b.Metadata)
		}
	}
	b3, _ := store.Get("wk-3")
	if _, wrote := b3.Metadata[beadmeta.WorkOutcomeMetadataKey]; wrote {
		t.Errorf("wk-3 carried no work record and must not be written: %v", b3.Metadata)
	}
}

func TestClearReopenedWorkRecordsWithoutGuardReadIsANoOp(t *testing.T) {
	store := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-1", Status: "open", Metadata: reopenTestShipped()}}, nil)
	var stderr bytes.Buffer
	if code := clearReopenedWorkRecords(0, []string{"reopen", "wk-1"}, nil, nil, &stderr); code != 0 {
		t.Fatalf("nil store: code = %d", code)
	}
	if code := clearReopenedWorkRecords(0, []string{"reopen", "wk-1"}, store, map[string]beads.Bead{}, &stderr); code != 0 {
		t.Fatalf("no prior read: code = %d", code)
	}
	b, _ := store.Get("wk-1")
	if b.Metadata[beadmeta.WorkOutcomeMetadataKey] != beadmeta.WorkOutcomeShipped {
		t.Fatalf("without a prior read the transition is unknown; the record must be kept: %v", b.Metadata)
	}
}

// failingMetadataStore refuses every metadata write, the compare-and-set one
// included.
type failingMetadataStore struct {
	*beads.MemStore
}

func (failingMetadataStore) SetMetadataBatch(string, map[string]string) error {
	return errors.New("dolt write refused")
}

func (failingMetadataStore) CompareAndSetMetadataKey(string, string, string, string) (bool, error) {
	return false, errors.New("dolt write refused")
}

func TestClearReopenedWorkRecordsReportsAFailedClear(t *testing.T) {
	store := failingMetadataStore{beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: reopenTestShipped()}}, nil)}
	var stderr bytes.Buffer
	code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, store,
		map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	for _, want := range []string{"wk-again", "dolt write refused", "gc bd update wk-again --unset-metadata gc.work_outcome --unset-metadata gc.work_commit"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want to contain %q", stderr.String(), want)
		}
	}
}

// TestBdReopenClearsShippedOutcome drives `gc bd reopen` end to end through the
// passthrough against a stateful stub bd: the guard reads the closed ticket,
// bd reopens it, and the passthrough clears the round-one work record.
// reopenStubBd is a stateful stand-in for bd over one ticket, wk-again: it
// answers bd show and the exact-id bd list, reopens, applies an update's
// --status and work-record --set-metadata writes, honors --if-revision (and
// says so in --help, as a bd with revision fences does), and logs every update
// carrying --set-metadata to the writes file.
type reopenStubBd struct {
	dir    string
	writes string
}

func newReopenStubBd(t *testing.T, outcome, commit string) reopenStubBd {
	t.Helper()
	binDir := t.TempDir()
	stub := reopenStubBd{dir: binDir, writes: filepath.Join(binDir, "writes")}
	for name, value := range map[string]string{"status": "closed", "outcome": outcome, "commit": commit, "rev": "1"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
d="` + binDir + `"
for a in "$@"; do
  if [ "$a" = "--help" ]; then
    echo "      --if-revision int   Apply only if the revision matches"
    exit 0
  fi
done
emit() {
  printf '[{"id":"wk-again","title":"fix round","status":"%s","issue_type":"task","revision":%s,"metadata":{"gc.work_outcome":"%s","gc.work_commit":"%s","gc.routed_to":"rig/worker"}}]\n' \
    "$(cat "$d/status")" "$(cat "$d/rev")" "$(cat "$d/outcome")" "$(cat "$d/commit")"
}
bump() { echo $(( $(cat "$d/rev") + 1 )) > "$d/rev"; }
case "$1" in
  show|list)
    emit
    exit 0
    ;;
  reopen)
    printf open > "$d/status"
    bump
    echo "bd:$*"
    exit 0
    ;;
  update)
    case "$*" in
      *--set-metadata*) echo "$*" >> "$d/writes" ;;
    esac
    want=""
    prev=""
    for a in "$@"; do
      [ "$prev" = "--if-revision" ] && want="$a"
      prev="$a"
    done
    if [ -n "$want" ] && [ "$want" != "$(cat "$d/rev")" ]; then
      echo '{"code":"precondition_failed","expected_revision":'"$want"',"current_revision":'"$(cat "$d/rev")"'}'
      exit 9
    fi
    prev=""
    for a in "$@"; do
      case "$prev" in
        --status) printf %s "$a" > "$d/status" ;;
        --set-metadata)
          case "$a" in
            gc.work_outcome=*) printf %s "${a#gc.work_outcome=}" > "$d/outcome" ;;
            gc.work_commit=*) printf %s "${a#gc.work_commit=}" > "$d/commit" ;;
          esac
          ;;
      esac
      prev="$a"
    done
    bump
    echo "bd:$*"
    exit 0
    ;;
esac
echo "bd:$*"
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stub
}

func (s reopenStubBd) value(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// runReopenStubBd runs one gc bd command in a fresh city whose bd is stub.
func runReopenStubBd(t *testing.T, stub reopenStubBd, args []string) (int, string, string) {
	t.Helper()
	disableManagedDoltRecoveryForTest(t)
	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	setCwd(t, cityDir)
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeBuiltinImportsFixture(t, cityDir, "core", "bd")
	t.Setenv("PATH", stub.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	t.Setenv("GC_WORK_RECORD_ENFORCE", "")
	origCityFlag, origRigFlag := cityFlag, rigFlag
	cityFlag, rigFlag = cityDir, ""
	t.Cleanup(func() { cityFlag, rigFlag = origCityFlag, origRigFlag })

	var stdout, stderr bytes.Buffer
	code := doBd(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestBdReopenClearsShippedOutcome(t *testing.T) {
	for _, verb := range [][]string{{"reopen", "wk-again"}, {"update", "wk-again", "--status", "open"}} {
		t.Run(verb[0], func(t *testing.T) {
			stub := newReopenStubBd(t, beadmeta.WorkOutcomeShipped, reopenTestCommit)
			if code, stdout, stderr := runReopenStubBd(t, stub, verb); code != 0 {
				t.Fatalf("doBd(%v) = %d; stdout=%q stderr=%q", verb, code, stdout, stderr)
			}
			got, err := os.ReadFile(stub.writes)
			if err != nil {
				t.Fatalf("no metadata write after %v: %v", verb, err)
			}
			for _, want := range []string{"wk-again", "--set-metadata gc.work_commit=", "--set-metadata gc.work_outcome="} {
				if !strings.Contains(string(got), want) {
					t.Errorf("metadata write = %q, want to contain %q", got, want)
				}
			}
			if outcome, commit := stub.value(t, "outcome"), stub.value(t, "commit"); outcome != "" || commit != "" {
				t.Fatalf("work record after %v = (%q, %q), want cleared", verb, outcome, commit)
			}
		})
	}
}

// The gate's sequence: reopening a closed shipped ticket while setting its
// outcome in the same command keeps the value the command set, and says so.
func TestBdUpdateReopenKeepsTheOutcomeTheCommandSets(t *testing.T) {
	stub := newReopenStubBd(t, beadmeta.WorkOutcomeShipped, reopenTestCommit)
	args := []string{"update", "wk-again", "--status", "open", "--set-metadata", "gc.work_outcome=ran"}

	code, stdout, stderr := runReopenStubBd(t, stub, args)

	if code != 0 {
		t.Fatalf("doBd(%v) = %d; stdout=%q stderr=%q", args, code, stdout, stderr)
	}
	if got := stub.value(t, "status"); got != "open" {
		t.Fatalf("status = %q, want open", got)
	}
	if outcome, commit := stub.value(t, "outcome"), stub.value(t, "commit"); outcome != "ran" || commit != reopenTestCommit {
		t.Fatalf("work record = (%q, %q), want (ran, %s) kept", outcome, commit, reopenTestCommit)
	}
	assertKeptLine(t, stderr, beadmeta.WorkOutcomeMetadataKey)
}

// assertKeptLine checks the one stderr line that says the reopen of wk-again
// kept a key.
func assertKeptLine(t *testing.T, stderr, key string) {
	t.Helper()
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "wk-again") && strings.Contains(line, key) && strings.Contains(line, "kept") {
			return
		}
	}
	t.Fatalf("stderr = %q, want one line saying wk-again kept its %s", stderr, key)
}

type unreadableAfterWriteStore struct {
	beads.Store
}

func (unreadableAfterWriteStore) Get(string) (beads.Bead, error) {
	return beads.Bead{}, errors.New("store went away")
}

func (unreadableAfterWriteStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, errors.New("store went away")
}

// When bd itself failed and the bead cannot be re-read, its state is unknown:
// nothing is written and nothing beyond bd's own error is reported.
func TestClearReopenedWorkRecordsKeepsRecordWhenBdFailedAndStateUnknown(t *testing.T) {
	mem := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, nil)
	var stderr bytes.Buffer
	code := clearReopenedWorkRecords(1, []string{"reopen", "wk-again"}, unreadableAfterWriteStore{mem},
		map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)
	if code != 1 || stderr.Len() != 0 {
		t.Fatalf("code=%d stderr=%q; want bd's 1 and nothing added", code, stderr.String())
	}
	b, _ := mem.Get("wk-again")
	if b.Metadata[beadmeta.WorkOutcomeMetadataKey] != beadmeta.WorkOutcomeShipped {
		t.Fatalf("record = %v, want kept", b.Metadata)
	}
}

// A reopening command that writes either work-record key itself, in any
// spelling the write guard parses, keeps the whole record: nothing is cleared,
// and each kept key gets its line.
func TestClearReopenedWorkRecordsKeepsARecordTheCommandSets(t *testing.T) {
	const newCommit = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name        string
		args        []string
		wantOutcome string
		wantCommit  string
	}{
		{
			name:        "--set-metadata",
			args:        []string{"update", "wk-again", "--status", "open", "--set-metadata", beadmeta.WorkOutcomeMetadataKey + "=ran"},
			wantOutcome: "ran",
			wantCommit:  reopenTestCommit,
		},
		{
			name:        "--set-metadata=",
			args:        []string{"update", "wk-again", "--status", "open", "--set-metadata=" + beadmeta.WorkCommitMetadataKey + "=" + newCommit},
			wantOutcome: beadmeta.WorkOutcomeShipped,
			wantCommit:  newCommit,
		},
		{
			name:        "--metadata",
			args:        []string{"update", "wk-again", "--status", "open", "--metadata", `{"` + beadmeta.WorkOutcomeMetadataKey + `":"ran"}`},
			wantOutcome: "ran",
			wantCommit:  reopenTestCommit,
		},
		{
			name:        "--metadata=",
			args:        []string{"update", "wk-again", "--status=open", `--metadata={"` + beadmeta.WorkOutcomeMetadataKey + `":"ran"}`},
			wantOutcome: "ran",
			wantCommit:  reopenTestCommit,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The store as bd left it: open, with the command's own write.
			now := reopenTestShipped()
			now[beadmeta.WorkOutcomeMetadataKey] = tc.wantOutcome
			now[beadmeta.WorkCommitMetadataKey] = tc.wantCommit
			store := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: now}}, nil)
			var stderr bytes.Buffer

			code := clearReopenedWorkRecords(0, tc.args, store,
				map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)

			if code != 0 {
				t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
			}
			got, err := store.Get("wk-again")
			if err != nil {
				t.Fatal(err)
			}
			if outcome, commit := got.Metadata[beadmeta.WorkOutcomeMetadataKey], got.Metadata[beadmeta.WorkCommitMetadataKey]; outcome != tc.wantOutcome || commit != tc.wantCommit {
				t.Fatalf("work record = (%q, %q), want (%q, %q) kept", outcome, commit, tc.wantOutcome, tc.wantCommit)
			}
			assertKeptLine(t, stderr.String(), beadmeta.WorkOutcomeMetadataKey)
			assertKeptLine(t, stderr.String(), beadmeta.WorkCommitMetadataKey)
		})
	}
}

// plantAfterReadStore lands a concurrent writer's value on wk-again right after
// the first read of it, so the write that follows that read meets a value the
// read did not see.
type plantAfterReadStore struct {
	*beads.MemStore
	key, value string
	planted    bool
}

func (s *plantAfterReadStore) plant() {
	if s.planted {
		return
	}
	s.planted = true
	// A failed plant leaves the earlier value, which the test then sees
	// cleared and reports.
	_ = s.SetMetadata("wk-again", s.key, s.value)
}

func (s *plantAfterReadStore) Get(id string) (beads.Bead, error) {
	b, err := s.MemStore.Get(id)
	s.plant()
	return b, err
}

func (s *plantAfterReadStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.MemStore.List(query)
	s.plant()
	return rows, err
}

// A value that is not the earlier round's own record is never cleared, whether
// it landed before the reopen's re-read or between that read and the clear:
// it stays, and one line says so. A key still holding the earlier round's
// value is cleared.
func TestClearReopenedWorkRecordsKeepsAValueWrittenSinceTheGuardRead(t *testing.T) {
	prior := map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}

	t.Run("before the re-read", func(t *testing.T) {
		now := reopenTestShipped()
		now[beadmeta.WorkOutcomeMetadataKey] = beadmeta.WorkOutcomeNoOp
		store := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: now}}, nil)
		var stderr bytes.Buffer

		code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, store, prior, &stderr)

		if code != 0 {
			t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
		}
		got, _ := store.Get("wk-again")
		if outcome := got.Metadata[beadmeta.WorkOutcomeMetadataKey]; outcome != beadmeta.WorkOutcomeNoOp {
			t.Fatalf("gc.work_outcome = %q, want %q kept", outcome, beadmeta.WorkOutcomeNoOp)
		}
		if commit := got.Metadata[beadmeta.WorkCommitMetadataKey]; commit != "" {
			t.Fatalf("gc.work_commit = %q, want cleared: it still held the earlier round's value", commit)
		}
		assertKeptLine(t, stderr.String(), beadmeta.WorkOutcomeMetadataKey)
	})

	t.Run("between the re-read and the clear", func(t *testing.T) {
		store := &plantAfterReadStore{
			MemStore: beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: reopenTestShipped()}}, nil),
			key:      beadmeta.WorkOutcomeMetadataKey,
			value:    beadmeta.WorkOutcomeNoOp,
		}
		var stderr bytes.Buffer

		code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, store, prior, &stderr)

		if code != 0 {
			t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
		}
		got, _ := store.MemStore.Get("wk-again")
		if outcome := got.Metadata[beadmeta.WorkOutcomeMetadataKey]; outcome != beadmeta.WorkOutcomeNoOp {
			t.Fatalf("gc.work_outcome = %q, want the concurrent writer's %q kept", outcome, beadmeta.WorkOutcomeNoOp)
		}
		assertKeptLine(t, stderr.String(), beadmeta.WorkOutcomeMetadataKey)
	})
}

// casLessStore offers no compare-and-set, as a bd without revision fences.
type casLessStore struct {
	beads.Store
}

// A store that cannot clear a key only while it is unchanged clears nothing:
// both keys stay, each with a line naming the hand command, and bd's exit code
// stands.
func TestClearReopenedWorkRecordsKeepsTheRecordWithoutCompareAndSet(t *testing.T) {
	mem := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: reopenTestShipped()}}, nil)
	var stderr bytes.Buffer

	code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, casLessStore{mem},
		map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)

	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
	}
	got, _ := mem.Get("wk-again")
	if outcome, commit := got.Metadata[beadmeta.WorkOutcomeMetadataKey], got.Metadata[beadmeta.WorkCommitMetadataKey]; outcome != beadmeta.WorkOutcomeShipped || commit != reopenTestCommit {
		t.Fatalf("work record = (%q, %q), want kept", outcome, commit)
	}
	for _, key := range []string{beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkCommitMetadataKey} {
		assertKeptLine(t, stderr.String(), key)
		if want := "gc bd update wk-again --unset-metadata " + key; !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr = %q, want the hand command %q", stderr.String(), want)
		}
	}
}

// A command that writes the work record itself has nothing for the reopen to
// clear, so a re-read that fails afterwards is no failure: the record stays,
// the lines say so, and no hand command offers to erase the value the command
// just set.
func TestClearReopenedWorkRecordsCommandWriteSurvivesAFailedReRead(t *testing.T) {
	now := reopenTestShipped()
	now[beadmeta.WorkOutcomeMetadataKey] = "ran"
	mem := beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: now}}, nil)
	var stderr bytes.Buffer

	code := clearReopenedWorkRecords(0, []string{"update", "wk-again", "--status", "open", "--set-metadata", beadmeta.WorkOutcomeMetadataKey + "=ran"},
		unreadableAfterWriteStore{mem}, map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)

	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "--unset-metadata") {
		t.Fatalf("stderr = %q, want no hand command: it would erase the value this command set", stderr.String())
	}
	assertKeptLine(t, stderr.String(), beadmeta.WorkOutcomeMetadataKey)
	got, _ := mem.Get("wk-again")
	if outcome := got.Metadata[beadmeta.WorkOutcomeMetadataKey]; outcome != "ran" {
		t.Fatalf("gc.work_outcome = %q, want ran kept", outcome)
	}
}

// keyFailingCASStore refuses the compare-and-set of one key only.
type keyFailingCASStore struct {
	*beads.MemStore
	failKey string
}

func (s keyFailingCASStore) CompareAndSetMetadataKey(id, key, expected, next string) (bool, error) {
	if key == s.failKey {
		return false, errors.New("dolt write refused")
	}
	return s.MemStore.CompareAndSetMetadataKey(id, key, expected, next)
}

// A failed clear of one key never stops the other key's check, and the hand
// command it prints names only the keys whose clear failed: a key kept because
// it holds a newer value gets its kept line and stays out of the command.
func TestClearReopenedWorkRecordsFailedClearNamesOnlyItsOwnKeys(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failKey  string
		newerKey string
	}{
		{name: "the commit's clear fails, the outcome is newer", failKey: beadmeta.WorkCommitMetadataKey, newerKey: beadmeta.WorkOutcomeMetadataKey},
		{name: "the outcome's clear fails, the commit is newer", failKey: beadmeta.WorkOutcomeMetadataKey, newerKey: beadmeta.WorkCommitMetadataKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := reopenTestShipped()
			now[tc.newerKey] = "newer"
			store := keyFailingCASStore{
				MemStore: beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: now}}, nil),
				failKey:  tc.failKey,
			}
			var stderr bytes.Buffer

			code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, store,
				map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)

			if code != 1 {
				t.Fatalf("code = %d, want 1 for the failed clear; stderr=%q", code, stderr.String())
			}
			assertKeptLine(t, stderr.String(), tc.newerKey)
			if want := "finish it with: gc bd update wk-again --unset-metadata " + tc.failKey + "\n"; !strings.Contains(stderr.String(), want) {
				t.Fatalf("stderr = %q, want the hand command for %s alone (%q)", stderr.String(), tc.failKey, want)
			}
			got, _ := store.Get("wk-again")
			if v := got.Metadata[tc.newerKey]; v != "newer" {
				t.Fatalf("%s = %q, want the newer value kept", tc.newerKey, v)
			}
		})
	}
}

// getRecordingStore notes every Get: on a bd store Get is bd show, which moves
// .beads/last-touched.
type getRecordingStore struct {
	*beads.MemStore
	gets []string
}

func (s *getRecordingStore) Get(id string) (beads.Bead, error) {
	s.gets = append(s.gets, id)
	return s.MemStore.Get(id)
}

// The reopen's live re-read is the exact-id list read, never Get.
func TestClearReopenedWorkRecordsReReadsWithoutGet(t *testing.T) {
	store := &getRecordingStore{MemStore: beads.NewMemStoreFrom(10, []beads.Bead{{ID: "wk-again", Status: "open", Metadata: reopenTestShipped()}}, nil)}
	var stderr bytes.Buffer

	code := clearReopenedWorkRecords(0, []string{"reopen", "wk-again"}, store,
		map[string]beads.Bead{"wk-again": {ID: "wk-again", Status: "closed", Metadata: reopenTestShipped()}}, &stderr)

	if code != 0 {
		t.Fatalf("code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if len(store.gets) != 0 {
		t.Fatalf("the reopen read %v through Get, which on a bd store is bd show and moves .beads/last-touched", store.gets)
	}
	got, _ := store.MemStore.Get("wk-again")
	if got.Metadata[beadmeta.WorkOutcomeMetadataKey] != "" || got.Metadata[beadmeta.WorkCommitMetadataKey] != "" {
		t.Fatalf("work record = %v, want cleared", got.Metadata)
	}
}
