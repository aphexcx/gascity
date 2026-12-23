package beads_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/fsys"
)

func TestOpenStoreAtForCity_BDSeriesFailSkipsBDContextAndSQLProbes(t *testing.T) {
	scope := t.TempDir()
	beadsDir := filepath.Join(scope, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"server","dolt_database":"city","project_id":"p1"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var bdContextCalls, projectIDCalls, cursorCalls, bdVersionCalls int
	mem := beads.NewMemStore()
	res, err := beads.OpenStoreAtForCity(context.Background(), beads.StoreOpenOptions{
		ScopeRoot: scope,
		CityPath:  scope,
		Provider:  "bd",
		PreflightChecker: contract.PreflightChecker{
			FS:                        fsys.OSFS{},
			Provider:                  "bd",
			PinnedBeadsLibraryVersion: "v1.4.0",
			BDVersion: func() (string, error) {
				bdVersionCalls++
				return "bd version 1.3.1 (test)", nil
			},
			BDContext: func(string) (contract.PreflightBDContext, error) {
				bdContextCalls++
				return contract.PreflightBDContext{}, errors.New("should not be called")
			},
			DatabaseProjectID: func(string) (string, bool, error) {
				projectIDCalls++
				return "", false, errors.New("should not be called")
			},
			DatabaseSchemaCursors: func(string) (int, int, bool, error) {
				cursorCalls++
				return 0, 0, false, errors.New("should not be called")
			},
		},
		OpenBdStore: func() (beads.Store, error) { return mem, nil },
		OpenNativeStore: func() (beads.Store, error) {
			t.Fatal("OpenNativeStore must not be called when bd_series fails")
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("OpenStoreAtForCity: %v", err)
	}
	if res.Store != mem {
		t.Fatalf("Store = %T, want fallback store", res.Store)
	}
	if res.Diagnostic.PreflightGate != string(contract.PreflightCheckBDSeries) || !res.Diagnostic.ExpectedFallback {
		t.Fatalf("Diagnostic = %+v, want ExpectedFallback bd_series", res.Diagnostic)
	}
	if bdVersionCalls != 1 {
		t.Errorf("bdVersionCalls = %d, want 1", bdVersionCalls)
	}
	if bdContextCalls != 0 || projectIDCalls != 0 || cursorCalls != 0 {
		t.Errorf("unexpected probes on bd_series fail: bdContext=%d projectID=%d cursors=%d", bdContextCalls, projectIDCalls, cursorCalls)
	}
}

func TestBdStore_GetReadOnly_UsesReadOnlyFlagAndFallsBack(t *testing.T) {
	t.Run("normal dolt scope uses --readonly", func(t *testing.T) {
		var calls []string
		s := beads.NewBdStore(t.TempDir(), func(_ string, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return []byte(`[{"id":"ci-wisp-1","title":"seat","status":"open","issue_type":"session"}]`), nil
		})
		b, err := beads.GetReadOnly(s, "ci-wisp-1")
		if err != nil {
			t.Fatalf("GetReadOnly: %v", err)
		}
		if b.ID != "ci-wisp-1" {
			t.Fatalf("ID = %q, want ci-wisp-1", b.ID)
		}
		if len(calls) != 1 || calls[0] != "bd --readonly show --json ci-wisp-1" {
			t.Fatalf("calls = %v, want single --readonly show", calls)
		}
	})

	t.Run("proxied-server omits --readonly", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"proxied-server"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls []string
		s := beads.NewBdStore(dir, func(_ string, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return []byte(`[{"id":"ci-wisp-2","title":"seat","status":"open","issue_type":"session"}]`), nil
		})
		if _, err := beads.GetReadOnly(s, "ci-wisp-2"); err != nil {
			t.Fatalf("GetReadOnly: %v", err)
		}
		if len(calls) != 1 || calls[0] != "bd show --json ci-wisp-2" {
			t.Fatalf("calls = %v, want non-readonly show on proxied-server", calls)
		}
	})

	t.Run("unknown --readonly flag latches off and retries once", func(t *testing.T) {
		var calls []string
		s := beads.NewBdStore(t.TempDir(), func(_ string, name string, args ...string) ([]byte, error) {
			full := name + " " + strings.Join(args, " ")
			calls = append(calls, full)
			if len(args) > 0 && args[0] == "--readonly" {
				return nil, errors.New("exit status 1: Error: unknown flag: --readonly")
			}
			return []byte(`[{"id":"ci-wisp-3","title":"seat","status":"open","issue_type":"session"}]`), nil
		})
		if _, err := beads.GetReadOnly(s, "ci-wisp-3"); err != nil {
			t.Fatalf("first GetReadOnly: %v", err)
		}
		if _, err := beads.GetReadOnly(s, "ci-wisp-3"); err != nil {
			t.Fatalf("second GetReadOnly: %v", err)
		}
		want := []string{
			"bd --readonly show --json ci-wisp-3",
			"bd show --json ci-wisp-3",
			"bd show --json ci-wisp-3",
		}
		if strings.Join(calls, "\n") != strings.Join(want, "\n") {
			t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
		}
	})
}

func TestBdStore_ListEphemeral_DropsIssuesTwinAndPushesRichPredicates(t *testing.T) {
	var calls []string
	s := beads.NewBdStore(t.TempDir(), func(_ string, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return []byte(`[
			{"id":"ci-wisp-m1","title":"hello","status":"open","issue_type":"message","assignee":"gascity/worker","ephemeral":true},
			{"id":"ci-wisp-m2","title":"direct","status":"open","issue_type":"message","assignee":"ci-wisp-seat1","ephemeral":true}
		]`), nil
	})

	got, err := s.ListEphemeral(beads.ListQuery{
		Type:          "message",
		Status:        "open",
		Assignees:     []string{"gascity/worker", "ci-wisp-seat1"},
		ExcludeLabels: []string{"read"},
		TierMode:      beads.TierWisps,
		Live:          true,
	})
	if err != nil {
		t.Fatalf("ListEphemeral: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	wantCall := `bd --readonly query --json ephemeral=true AND status=open AND type=message AND NOT label=read AND (assignee="gascity/worker" OR assignee=ci-wisp-seat1) --limit 0`
	if len(calls) != 1 || calls[0] != wantCall {
		t.Fatalf("calls = %v\nwant: [%s]", calls, wantCall)
	}
}
