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

type failingMetadataStore struct {
	beads.Store
}

func (failingMetadataStore) SetMetadataBatch(string, map[string]string) error {
	return errors.New("dolt write refused")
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
func TestBdReopenClearsShippedOutcome(t *testing.T) {
	disableManagedDoltRecoveryForTest(t)
	for _, verb := range [][]string{{"reopen", "wk-again"}, {"update", "wk-again", "--status", "open"}} {
		t.Run(verb[0], func(t *testing.T) {
			cityDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			setCwd(t, cityDir)
			if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte("[workspace]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeBuiltinImportsFixture(t, cityDir, "core", "bd")

			binDir := t.TempDir()
			state := filepath.Join(binDir, "status")
			writes := filepath.Join(binDir, "writes")
			if err := os.WriteFile(state, []byte("closed"), 0o644); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
state="` + state + `"
writes="` + writes + `"
if [ "$1" = "show" ]; then
  status=$(cat "$state")
  echo '[{"id":"wk-again","title":"fix round","status":"'"$status"'","issue_type":"task","metadata":{"gc.work_outcome":"shipped","gc.work_commit":"` + reopenTestCommit + `","gc.routed_to":"rig/worker"}}]'
  exit 0
fi
if [ "$1" = "reopen" ]; then
  printf open > "$state"
  echo "bd:$*"
  exit 0
fi
if [ "$1" = "update" ]; then
  case "$*" in
    *--set-metadata*) echo "$*" >> "$writes" ;;
    *open*) printf open > "$state" ;;
  esac
  echo "bd:$*"
  exit 0
fi
echo "bd:$*"
`
			if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GC_CITY", cityDir)
			t.Setenv("GC_CITY_PATH", cityDir)
			t.Setenv("GC_WORK_RECORD_ENFORCE", "")
			origCityFlag, origRigFlag := cityFlag, rigFlag
			cityFlag, rigFlag = cityDir, ""
			t.Cleanup(func() { cityFlag, rigFlag = origCityFlag, origRigFlag })

			var stdout, stderr bytes.Buffer
			if code := doBd(verb, &stdout, &stderr); code != 0 {
				t.Fatalf("doBd(%v) = %d; stdout=%q stderr=%q", verb, code, stdout.String(), stderr.String())
			}
			got, err := os.ReadFile(writes)
			if err != nil {
				t.Fatalf("no metadata write after %v: %v; stdout=%q stderr=%q", verb, err, stdout.String(), stderr.String())
			}
			for _, want := range []string{"wk-again", "--set-metadata gc.work_commit=", "--set-metadata gc.work_outcome="} {
				if !strings.Contains(string(got), want) {
					t.Errorf("metadata write = %q, want to contain %q", got, want)
				}
			}
		})
	}
}

type unreadableAfterWriteStore struct {
	beads.Store
}

func (unreadableAfterWriteStore) Get(string) (beads.Bead, error) {
	return beads.Bead{}, errors.New("store went away")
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
