package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/go-sql-driver/mysql"
)

func TestRecoverManagedDoltExistingObserveTimeout(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "zero defaults to 5s", timeout: 0, want: 5 * time.Second},
		{name: "negative defaults to 5s", timeout: -1, want: 5 * time.Second},
		{name: "below 5s returns input", timeout: 2 * time.Second, want: 2 * time.Second},
		{name: "exactly 5s returns 5s", timeout: 5 * time.Second, want: 5 * time.Second},
		{name: "above 5s capped at 5s", timeout: 30 * time.Second, want: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recoverManagedDoltExistingObserveTimeout(tt.timeout); got != tt.want {
				t.Errorf("recoverManagedDoltExistingObserveTimeout(%v) = %v, want %v", tt.timeout, got, tt.want)
			}
		})
	}
}

// TestRecoverManagedDoltRefusesProviderOwnedScopesBeforeLifecycleOps keeps
// the legacy managed-Dolt recovery path out of scopes whose lifecycle is
// already assigned to bd. The injected operations make any probe, health,
// stop, cleanup, start, or runtime publication observable.
func TestRecoverManagedDoltRefusesProviderOwnedScopesBeforeLifecycleOps(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, city string)
		wantBlocked bool
	}{
		{
			name: "initializing provider ownership",
			setup: func(t *testing.T, city string) {
				t.Helper()
				if err := persistProviderScopeOwnership(city, city, providerScopeIntent{Transport: "direct", Target: "local"}); err != nil {
					t.Fatal(err)
				}
			},
			wantBlocked: true,
		},
		{
			name: "ready provider ownership",
			setup: func(t *testing.T, city string) {
				t.Helper()
				if err := persistProviderScopeOwnership(city, city, providerScopeIntent{Transport: "proxied", Target: "local"}); err != nil {
					t.Fatal(err)
				}
				if err := markProviderScopeOwnershipReady(city, city); err != nil {
					t.Fatal(err)
				}
			},
			wantBlocked: true,
		},
		{
			name: "corrupt provider ownership journal",
			setup: func(t *testing.T, city string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(city, ".gc"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(providerScopeOwnershipPath(city), []byte("not json"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantBlocked: true,
		},
		{
			name:        "legacy absent journal remains admitted",
			setup:       func(*testing.T, string) {},
			wantBlocked: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city := t.TempDir()
			tc.setup(t, city)
			var calls []string
			ops := managedDoltRecoveryOps{
				queryProbe: func(string, string, string) error { calls = append(calls, "query"); return errors.New("unavailable") },
				healthCheck: func(string, string, string) (managedDoltSQLHealthReport, error) {
					calls = append(calls, "health")
					return managedDoltSQLHealthReport{}, nil
				},
				stop: func(string, string) (managedDoltStopReport, error) {
					calls = append(calls, "stop")
					return managedDoltStopReport{}, nil
				},
				preflightCleanup: func(string) error { calls = append(calls, "preflight"); return errors.New("stop after admission") },
				start: func(string, string, string, string, string, time.Duration) (managedDoltStartReport, error) {
					calls = append(calls, "start")
					return managedDoltStartReport{}, nil
				},
				publish:       func(string) error { calls = append(calls, "publish"); return nil },
				failedCleanup: func(_ string, _ int, _ int, cause error) error { calls = append(calls, "failed-cleanup"); return cause },
			}
			_, err := recoverManagedDoltProcessWithOps(city, "127.0.0.1", "3307", "root", "warning", time.Second, ops)
			if tc.wantBlocked {
				if err == nil || !strings.Contains(err.Error(), "provider scope ownership") {
					t.Fatalf("recover error = %v, want provider ownership refusal", err)
				}
				if len(calls) != 0 {
					t.Fatalf("provider-owned recovery invoked lifecycle operations: %v", calls)
				}
				return
			}
			if err == nil || strings.Contains(err.Error(), "provider scope ownership") {
				t.Fatalf("legacy recovery error = %v, want later recovery failure rather than ownership admission", err)
			}
			if len(calls) == 0 {
				t.Fatal("legacy recovery performed no lifecycle operation")
			}
		})
	}
}

func TestManagedDoltLifecycleOwnedDefersToProviderScopeOwnership(t *testing.T) {
	city := t.TempDir()
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"owned\"\n\n[beads]\nprovider = \"bd\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := persistProviderScopeOwnership(city, city, providerScopeIntent{Transport: "direct", Target: "local"}); err != nil {
		t.Fatal(err)
	}
	owned, err := managedDoltLifecycleOwned(city)
	if err != nil || owned {
		t.Fatalf("managed lifecycle ownership with generic provider journal = (%t, %v), want (false, nil)", owned, err)
	}
	if err := os.WriteFile(providerScopeOwnershipPath(city), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := managedDoltLifecycleOwned(city); err == nil || !strings.Contains(err.Error(), "provider scope ownership") {
		t.Fatalf("corrupt provider ownership journal error = %v, want fail-closed ownership error", err)
	}
}

// TestManagedDoltLifecycleOwnedDefersToAnUnjournaledProxiedBinding covers the
// shape `gc beads city migrate-proxied` leaves behind: bd's proxied binding and
// no journal record, because the migration deliberately journals nothing. Asking
// the journal alone called that city gc-managed, so the controller forked a
// provider health op for the city and every rig on every reconcile tick while a
// freshly journaled proxied city — the default topology — got none.
func TestManagedDoltLifecycleOwnedDefersToAnUnjournaledProxiedBinding(t *testing.T) {
	city := t.TempDir()
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"migrated\"\n\n[beads]\nprovider = \"bd\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(city, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := contract.EnsureCanonicalMetadata(fsys.OSFS{}, filepath.Join(city, ".beads", "metadata.json"), contract.MetadataState{
		Database:     "dolt",
		Backend:      "dolt",
		DoltMode:     "proxied-server",
		DoltDatabase: "hq",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(providerScopeOwnershipPath(city)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture journaled ownership: %v", err)
	}
	if owned, err := cityScopeProviderOwned(city); err != nil || !owned {
		t.Fatalf("cityScopeProviderOwned = (%t, %v), want the binding classified as provider-owned", owned, err)
	}
	if owned, err := managedDoltLifecycleOwned(city); err != nil || owned {
		t.Fatalf("managedDoltLifecycleOwned = (%t, %v), want (false, nil)", owned, err)
	}

	// The tick consequence: no provider health fan-out for a city gc does not
	// own the Dolt runtime of.
	var health int
	ensureManagedDoltPublishedForRuntime(city, io.Discard, "test", func(string) error {
		health++
		return nil
	}, managedDoltLifecycleOwned, func(string) string { return "" })
	if health != 0 {
		t.Fatalf("controller ran %d provider health ops for a bd-owned proxied city, want 0", health)
	}
}

func TestRecoverManagedDoltShouldReuseExisting(t *testing.T) {
	tests := []struct {
		name          string
		existingPort  int
		requestedPort string
		want          bool
	}{
		{name: "zero port never reuses", existingPort: 0, requestedPort: "3306", want: false},
		{name: "negative port never reuses", existingPort: -1, requestedPort: "3306", want: false},
		{name: "empty requested always reuses", existingPort: 3306, requestedPort: "", want: true},
		{name: "whitespace requested always reuses", existingPort: 3306, requestedPort: "  ", want: true},
		{name: "different port reuses", existingPort: 3307, requestedPort: "3306", want: true},
		{name: "same port does not reuse", existingPort: 3306, requestedPort: "3306", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recoverManagedDoltShouldReuseExisting(tt.existingPort, tt.requestedPort); got != tt.want {
				t.Errorf("recoverManagedDoltShouldReuseExisting(%d, %q) = %v, want %v",
					tt.existingPort, tt.requestedPort, got, tt.want)
			}
		})
	}
}

func TestManagedDoltRecoverFields(t *testing.T) {
	report := managedDoltRecoverReport{
		DiagnosedReadOnly: true,
		HadPID:            true,
		Forced:            false,
		Ready:             true,
		PID:               9876,
		Port:              3311,
		Healthy:           true,
		Restarted:         true,
	}
	fields := managedDoltRecoverFields(report)
	want := []string{
		"diagnosed_read_only\ttrue",
		"had_pid\ttrue",
		"forced\tfalse",
		"ready\ttrue",
		"pid\t9876",
		"port\t3311",
		"healthy\ttrue",
		"restarted\ttrue",
	}
	if len(fields) != len(want) {
		t.Fatalf("got %d fields, want %d", len(fields), len(want))
	}
	for i, w := range want {
		if fields[i] != w {
			t.Errorf("fields[%d] = %q, want %q", i, fields[i], w)
		}
	}
}

func TestRecoverManagedDoltProcessWithOps(t *testing.T) {
	queryErr := errors.New("query unavailable")
	stopErr := errors.New("stop failed")
	preflightErr := errors.New("preflight failed")
	startErr := errors.New("start failed")
	healthErr := errors.New("health failed")
	publishErr := errors.New("publish failed")
	cleanupErr := errors.New("cleanup failed")

	type testCase struct {
		name         string
		stopReport   managedDoltStopReport
		stopErr      error
		preflightErr error
		startReport  managedDoltStartReport
		startErr     error
		healthReport managedDoltSQLHealthReport
		healthErr    error
		publishErr   error
		cleanupErr   error
		wantReport   managedDoltRecoverReport
		wantErrIs    error
		wantErrText  string
		wantOps      []string
	}

	const (
		cityToken = "$CITY"
		queryOp   = "query host=127.0.0.1 port=3306 user=root"
		stopOp    = "stop city=$CITY port=3306"
		preflight = "preflight city=$CITY"
		startOp   = "start city=$CITY host=127.0.0.1 port=3306 user=root log=warning timeout=2s"
		healthOp  = "health host=127.0.0.1 port=4407 user=root"
		publishOp = "publish city=$CITY"
	)
	baseStop := managedDoltStopReport{HadPID: true, PID: 111}
	baseStart := managedDoltStartReport{Ready: true, PID: 222, Port: 4407}
	baseReport := managedDoltRecoverReport{
		HadPID:    true,
		Ready:     true,
		PID:       222,
		Port:      4407,
		Healthy:   true,
		Restarted: true,
	}
	tests := []testCase{
		{
			name:         "unknown no-user final health succeeds",
			stopReport:   baseStop,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "unknown"},
			wantReport:   baseReport,
			wantOps:      []string{queryOp, stopOp, preflight, startOp, healthOp, publishOp},
		},
		{
			name:         "writable final health succeeds",
			stopReport:   baseStop,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"},
			wantReport:   baseReport,
			wantOps:      []string{queryOp, stopOp, preflight, startOp, healthOp, publishOp},
		},
		{
			name:         "stop error is ignored and report is retained",
			stopReport:   managedDoltStopReport{HadPID: true, PID: 111, Forced: true},
			stopErr:      stopErr,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"},
			wantReport: managedDoltRecoverReport{
				HadPID: true, Forced: true, Ready: true, PID: 222, Port: 4407, Healthy: true, Restarted: true,
			},
			wantOps: []string{queryOp, stopOp, preflight, startOp, healthOp, publishOp},
		},
		{
			name:         "preflight failure cleans stopped process at requested port",
			stopReport:   baseStop,
			preflightErr: preflightErr,
			cleanupErr:   cleanupErr,
			wantReport: managedDoltRecoverReport{
				HadPID: true, PID: 111, Port: 3306,
			},
			wantErrIs:   cleanupErr,
			wantErrText: cleanupErr.Error(),
			wantOps: []string{
				queryOp, stopOp, preflight,
				"cleanup city=$CITY pid=111 port=3306 cause=preflight failed",
			},
		},
		{
			name:        "start failure returns start report without coordinator cleanup",
			stopReport:  baseStop,
			startReport: managedDoltStartReport{PID: 222, Port: 4407, AddressInUse: true, Attempts: 2},
			startErr:    startErr,
			wantReport: managedDoltRecoverReport{
				HadPID: true, PID: 222, Port: 4407, Restarted: true,
			},
			wantErrIs:   startErr,
			wantErrText: startErr.Error(),
			wantOps:     []string{queryOp, stopOp, preflight, startOp},
		},
		{
			name:        "final health error cleans replacement at resolved port",
			stopReport:  baseStop,
			startReport: baseStart,
			healthErr:   healthErr,
			cleanupErr:  cleanupErr,
			wantReport: managedDoltRecoverReport{
				HadPID: true, Ready: true, PID: 222, Port: 4407, Restarted: true,
			},
			wantErrIs:   cleanupErr,
			wantErrText: cleanupErr.Error(),
			wantOps: []string{
				queryOp, stopOp, preflight, startOp, healthOp,
				"cleanup city=$CITY pid=222 port=4407 cause=health failed",
			},
		},
		{
			name:         "still read-only cleans replacement",
			stopReport:   baseStop,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "true"},
			wantReport: managedDoltRecoverReport{
				HadPID: true, Ready: true, PID: 222, Port: 4407, Restarted: true,
			},
			wantErrText: "dolt server on 127.0.0.1:4407 is still read-only after recovery",
			wantOps: []string{
				queryOp, stopOp, preflight, startOp, healthOp,
				"cleanup city=$CITY pid=222 port=4407 cause=dolt server on 127.0.0.1:4407 is still read-only after recovery",
			},
		},
		{
			name:         "query-not-ready cleans replacement",
			stopReport:   baseStop,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{ReadOnly: "false"},
			wantReport: managedDoltRecoverReport{
				HadPID: true, Ready: true, PID: 222, Port: 4407, Restarted: true,
			},
			wantErrText: "dolt server on 127.0.0.1:4407 is not query-ready after recovery",
			wantOps: []string{
				queryOp, stopOp, preflight, startOp, healthOp,
				"cleanup city=$CITY pid=222 port=4407 cause=dolt server on 127.0.0.1:4407 is not query-ready after recovery",
			},
		},
		{
			name:         "publication failure cleans replacement",
			stopReport:   baseStop,
			startReport:  baseStart,
			healthReport: managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"},
			publishErr:   publishErr,
			wantReport:   baseReport,
			wantErrIs:    publishErr,
			wantErrText:  "publish managed dolt runtime state: publish failed",
			wantOps: []string{
				queryOp, stopOp, preflight, startOp, healthOp, publishOp,
				"cleanup city=$CITY pid=222 port=4407 cause=publish managed dolt runtime state: publish failed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cityPath := t.TempDir()
			var gotOps []string
			ops := managedDoltRecoveryOps{
				queryProbe: func(host, port, user string) error {
					gotOps = append(gotOps, fmt.Sprintf("query host=%s port=%s user=%s", host, port, user))
					return queryErr
				},
				healthCheck: func(host, port, user string) (managedDoltSQLHealthReport, error) {
					gotOps = append(gotOps, fmt.Sprintf("health host=%s port=%s user=%s", host, port, user))
					return tt.healthReport, tt.healthErr
				},
				stop: func(cityPath, port string) (managedDoltStopReport, error) {
					gotOps = append(gotOps, fmt.Sprintf("stop city=%s port=%s", cityPath, port))
					return tt.stopReport, tt.stopErr
				},
				preflightCleanup: func(cityPath string) error {
					gotOps = append(gotOps, "preflight city="+cityPath)
					return tt.preflightErr
				},
				start: func(cityPath, host, port, user, logLevel string, timeout time.Duration) (managedDoltStartReport, error) {
					gotOps = append(gotOps, fmt.Sprintf("start city=%s host=%s port=%s user=%s log=%s timeout=%s", cityPath, host, port, user, logLevel, timeout))
					return tt.startReport, tt.startErr
				},
				publish: func(cityPath string) error {
					gotOps = append(gotOps, "publish city="+cityPath)
					return tt.publishErr
				},
				failedCleanup: func(cityPath string, pid, port int, cause error) error {
					gotOps = append(gotOps, fmt.Sprintf("cleanup city=%s pid=%d port=%d cause=%v", cityPath, pid, port, cause))
					if tt.cleanupErr != nil {
						return tt.cleanupErr
					}
					return cause
				},
			}

			gotReport, gotErr := recoverManagedDoltProcessWithOps(
				cityPath, "127.0.0.1", "3306", "root", "warning", 2*time.Second, ops,
			)
			if gotReport != tt.wantReport {
				t.Errorf("report = %+v, want %+v", gotReport, tt.wantReport)
			}
			if tt.stopErr != nil {
				layout, err := resolveManagedDoltRuntimeLayout(cityPath)
				if err != nil {
					t.Fatal(err)
				}
				if doltLog, err := os.ReadFile(layout.LogFile); err != nil || !strings.Contains(string(doltLog), tt.stopErr.Error()) {
					t.Errorf("dolt log = %q, %v; want the stop's error %q", doltLog, err, tt.stopErr)
				}
			}
			switch {
			case tt.wantErrIs != nil && !errors.Is(gotErr, tt.wantErrIs):
				t.Errorf("error = %v, want errors.Is(_, %v)", gotErr, tt.wantErrIs)
			case tt.wantErrIs == nil && tt.wantErrText == "" && gotErr != nil:
				t.Errorf("error = %v, want nil", gotErr)
			}
			if tt.wantErrText != "" && (gotErr == nil || gotErr.Error() != tt.wantErrText) {
				t.Errorf("error = %v, want text %q", gotErr, tt.wantErrText)
			}
			wantOps := make([]string, len(tt.wantOps))
			for i, op := range tt.wantOps {
				wantOps[i] = strings.ReplaceAll(op, cityToken, cityPath)
			}
			if strings.Join(gotOps, "\n") != strings.Join(wantOps, "\n") {
				t.Errorf("operations:\n%s\nwant:\n%s", strings.Join(gotOps, "\n"), strings.Join(wantOps, "\n"))
			}
		})
	}
}

func TestCleanupFailedManagedDoltRecovery_NilCause(t *testing.T) {
	if err := cleanupFailedManagedDoltRecovery("/nonexistent", 0, 0, nil); err != nil {
		t.Errorf("cleanupFailedManagedDoltRecovery(nil cause) = %v, want nil", err)
	}
}

func TestCleanupFailedManagedDoltRecovery_ClearsRuntimeAndPublishedState(t *testing.T) {
	cityPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(`[workspace]
name = "cleanup-test"

[beads]
provider = "bd"
backend = "dolt"
`), 0o644); err != nil {
		t.Fatalf("write city config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads"), 0o755); err != nil {
		t.Fatalf("create beads dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte("issue_prefix: gc\ngc.endpoint_origin: managed_city\ngc.endpoint_status: verified\ndolt.auto-start: false\n"), 0o644); err != nil {
		t.Fatalf("write beads config: %v", err)
	}
	owned, err := managedDoltLifecycleOwned(cityPath)
	if err != nil {
		t.Fatalf("managedDoltLifecycleOwned: %v", err)
	}
	if !owned {
		t.Fatal("managedDoltLifecycleOwned = false, want true for managed bd city")
	}

	layout, err := resolveManagedDoltRuntimeLayout(cityPath)
	if err != nil {
		t.Fatalf("resolveManagedDoltRuntimeLayout: %v", err)
	}
	const (
		pid  = 4242
		port = 33123
	)
	state := doltRuntimeState{
		Running:   true,
		PID:       pid,
		Port:      port,
		DataDir:   layout.DataDir,
		StartedAt: "2026-07-21T00:00:00Z",
	}
	if err := writeDoltRuntimeStateFile(layout.StateFile, state); err != nil {
		t.Fatalf("write provider runtime state: %v", err)
	}
	if err := os.WriteFile(layout.PIDFile, []byte("4242\n"), 0o644); err != nil {
		t.Fatalf("write pid file: %v", err)
	}
	if err := writeDoltRuntimeStateFile(managedDoltStatePath(cityPath), state); err != nil {
		t.Fatalf("write published runtime state: %v", err)
	}

	cause := errors.New("preflight cleanup failed")
	err = cleanupFailedManagedDoltRecovery(cityPath, 0, port, cause)
	if !errors.Is(err, cause) {
		t.Fatalf("cleanupFailedManagedDoltRecovery error = %v, want sentinel cause", err)
	}

	got, err := readDoltRuntimeStateFile(layout.StateFile)
	if err != nil {
		t.Fatalf("read provider runtime state: %v", err)
	}
	if got.Running || got.PID != 0 || got.Port != port {
		t.Fatalf("provider runtime state = {Running:%v PID:%d Port:%d}, want {Running:false PID:0 Port:%d}", got.Running, got.PID, got.Port, port)
	}
	if _, err := os.Stat(layout.PIDFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pid file stat error = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(managedDoltStatePath(cityPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published runtime state stat error = %v, want os.ErrNotExist", err)
	}
}

func TestRecoverManagedDoltObservedRebindPossible(t *testing.T) {
	t.Run("empty port always possible", func(t *testing.T) {
		if !recoverManagedDoltObservedRebindPossible(t.TempDir(), "") {
			t.Error("empty requestedPort should return true")
		}
	})

	t.Run("no state files returns false", func(t *testing.T) {
		if recoverManagedDoltObservedRebindPossible(t.TempDir(), "3306") {
			t.Error("missing state files should return false")
		}
	})

	t.Run("state with different port returns true", func(t *testing.T) {
		cityPath := t.TempDir()
		statePath := providerManagedDoltStatePath(cityPath)
		if err := writeDoltRuntimeStateFile(statePath, doltRuntimeState{
			Running: true,
			PID:     1234,
			Port:    3307,
		}); err != nil {
			t.Fatalf("writeDoltRuntimeStateFile: %v", err)
		}
		if !recoverManagedDoltObservedRebindPossible(cityPath, "3306") {
			t.Error("different port should return true")
		}
	})

	t.Run("state with same port returns false", func(t *testing.T) {
		cityPath := t.TempDir()
		statePath := providerManagedDoltStatePath(cityPath)
		if err := writeDoltRuntimeStateFile(statePath, doltRuntimeState{
			Running: true,
			PID:     1234,
			Port:    3306,
		}); err != nil {
			t.Fatalf("writeDoltRuntimeStateFile: %v", err)
		}
		if recoverManagedDoltObservedRebindPossible(cityPath, "3306") {
			t.Error("same port should return false")
		}
	})
}

func TestRecoverManagedDoltObservedPortUsesAlternatePublishedState(t *testing.T) {
	cityPath := t.TempDir()
	if err := writeDoltRuntimeStateFile(providerManagedDoltStatePath(cityPath), doltRuntimeState{
		Running: true,
		PID:     1234,
		Port:    36267,
	}); err != nil {
		t.Fatalf("write provider state: %v", err)
	}
	if err := writeDoltRuntimeStateFile(managedDoltStatePath(cityPath), doltRuntimeState{
		Running: true,
		PID:     5678,
		Port:    36266,
	}); err != nil {
		t.Fatalf("write published state: %v", err)
	}

	if got := recoverManagedDoltObservedPort(cityPath, "36267"); got != "36266" {
		t.Fatalf("recoverManagedDoltObservedPort() = %q, want alternate published port 36266", got)
	}
}

func setupRecoveryTestCity(t *testing.T) string {
	t.Helper()
	cityPath := t.TempDir()
	packStateDir := filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt")
	if err := os.MkdirAll(packStateDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads", "dolt"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	t.Setenv("GC_DOLT_PASSWORD", "test")
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_BEADS_SCOPE_ROOT", "")
	return cityPath
}

func writeRecoveryRuntimeState(t *testing.T, cityPath string, pid, port int) {
	t.Helper()
	if err := writeDoltRuntimeStateFile(providerManagedDoltStatePath(cityPath), doltRuntimeState{
		Running:   true,
		PID:       pid,
		Port:      port,
		DataDir:   filepath.Join(cityPath, ".beads", "dolt"),
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("writeDoltRuntimeStateFile: %v", err)
	}
}

func TestRecoverManagedDoltDecisionDeadline(t *testing.T) {
	city := setupRecoveryTestCity(t)
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		ops := managedDoltRecoveryOps{
			queryProbe: func(string, string, string) error {
				defer close(done)
				<-time.After(time.Minute)
				return context.DeadlineExceeded
			},
			stop: func(string, string) (managedDoltStopReport, error) {
				t.Fatal("stopped after decision deadline")
				return managedDoltStopReport{}, nil
			},
		}
		start := time.Now()
		_, err := recoverManagedDoltProcessWithOps(city, "127.0.0.1", "3306", "root", "", time.Second, ops)
		elapsed := time.Since(start)
		<-done // Let the late diagnostic return inside the virtual clock.
		if !errors.Is(err, context.DeadlineExceeded) || elapsed != time.Second {
			t.Fatalf("decision took %s, err=%v, want deadline at 1s", elapsed, err)
		}
	})
}

func TestRecoverManagedDoltTimeoutThenRefusal(t *testing.T) {
	city := setupRecoveryTestCity(t)
	listener := listenOnRandomPort(t)
	defer func() { _ = listener.Close() }()
	port := listener.Addr().(*net.TCPAddr).Port
	writeRecoveryRuntimeState(t, city, os.Getpid(), port)

	var calls []string
	ops := managedDoltRecoveryOps{
		queryProbe: func(string, string, string) error { return context.DeadlineExceeded },
		healthCheck: func(string, string, string) (managedDoltSQLHealthReport, error) {
			return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}, nil
		},
		stop: func(string, string) (managedDoltStopReport, error) {
			calls = append(calls, "stop")
			return managedDoltStopReport{}, nil
		},
		preflightCleanup: func(string) error { calls = append(calls, "cleanup"); return nil },
		start: func(string, string, string, string, string, time.Duration) (managedDoltStartReport, error) {
			calls = append(calls, "start")
			return managedDoltStartReport{Ready: true, Port: port}, nil
		},
		publish:     func(string) error { calls = append(calls, "publish"); return nil },
		serverOwned: func(int, managedDoltRuntimeLayout) (bool, error) { return true, nil },
	}
	recoverStore := func() (managedDoltRecoverReport, error) {
		return recoverManagedDoltProcessWithOps(city, "127.0.0.1", strconv.Itoa(port), "root", "", 30*time.Second, ops)
	}
	report, err := recoverStore()
	if len(calls) != 0 || report.Restarted || report.Healthy || report.Ready || !strings.Contains(strings.Join(managedDoltRecoverFields(report), "\n"), "busy\ttrue") {
		t.Errorf("live listener after query timeout: calls=%v report=%+v err=%v, want busy without stop or publication", calls, report, err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	report, err = recoverStore()
	if err != nil || !report.Restarted || !report.Healthy || strings.Join(calls, " ") != "stop cleanup start publish" {
		t.Errorf("listener now refusing: calls=%v report=%+v err=%v, want exactly one restart at refusal", calls, report, err)
	}
}

type busyRecoveryFixture struct {
	city, stamp string
	listener    net.Listener
	port        int
	now         time.Time
	owned       func(int, managedDoltRuntimeLayout) (bool, error)
	sql         *sqlAnswers // below the recovery's own probes, when a test asks for them

	probes       atomic.Int64  // in the last attempt
	stoppedAfter time.Duration // into the last attempt, zero without a stop
}

func newBusyRecoveryFixture(t *testing.T) *busyRecoveryFixture {
	t.Helper()
	city := setupRecoveryTestCity(t)
	listener := listenOnRandomPort(t)
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	writeRecoveryRuntimeState(t, city, os.Getpid(), port)
	f := &busyRecoveryFixture{
		city:     city,
		stamp:    filepath.Join(filepath.Dir(providerManagedDoltStatePath(city)), "busy-since"),
		listener: listener,
		port:     port,
		now:      time.Unix(1_700_000_000, 123).UTC(),
		owned:    func(int, managedDoltRuntimeLayout) (bool, error) { return true, nil },
	}
	oldNow := providerRecoverNow
	providerRecoverNow = func() time.Time { return f.now }
	t.Cleanup(func() { providerRecoverNow = oldNow })
	return f
}

// probeAnswer is what a probe hears: the read-only state, or an error.
type probeAnswer struct {
	readOnly string
	err      error
}

// recoveryScript is what one recover meets. Health and read-only answers are
// the old server's; a start that succeeds replaces them.
type recoveryScript struct {
	port       int         // requested port, the fixture's when zero
	otherPort  probeAnswer // what any port but the fixture's answers
	queryErrs  []error     // one per query probe, the last repeating
	readOnly   string
	healthErr  error // of the write check
	checksOK   bool  // the health check completes when asked once more
	stopErr    error
	startErr   error
	restartErr error // health check after a start that succeeded
	ownProbes  bool  // ask with recover's own probes, not with this script

	// How long each answer takes, for a test on a virtual clock.
	queryTakes, healthTakes time.Duration
}

// nextAnswer counts one more call and returns its answer, the last repeating.
func nextAnswer(calls *atomic.Int64, answers []error) error {
	return answers[min(int(calls.Add(1)), len(answers))-1]
}

// sqlAnswers stands below the recovery's own probes, at the SQL helpers that
// the real health check calls. Each helper gives one answer per call, the last
// repeating, and takes its time on the test's clock.
type sqlAnswers struct {
	queryErrs, writeErrs               []error
	queryTakes, writeTakes, countTakes time.Duration

	queries, writes, counts atomic.Int64
	restarted               atomic.Bool // the new server answers at once
}

// probeWith lets the recovery probe with its own operations, answered by a.
func (f *busyRecoveryFixture) probeWith(t *testing.T, a *sqlAnswers) {
	t.Helper()
	oldQuery, oldWrite, oldCount := managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn = oldQuery, oldWrite, oldCount
	})
	managedDoltQueryProbeDirectFn = func(string, string, string) error {
		if a.restarted.Load() {
			return nil
		}
		err := nextAnswer(&a.queries, a.queryErrs)
		<-time.After(a.queryTakes)
		return err
	}
	managedDoltReadOnlyStateDirectFn = func(string, string, string) (string, error) {
		if a.restarted.Load() {
			return "false", nil
		}
		err := nextAnswer(&a.writes, a.writeErrs)
		<-time.After(a.writeTakes)
		if err != nil {
			return "unknown", err
		}
		return "false", nil
	}
	managedDoltConnectionCountDirectFn = func(string, string, string) (string, error) {
		a.counts.Add(1)
		<-time.After(a.countTakes)
		return "7", nil
	}
	f.sql = a
}

// Each attempt has fresh operations and a fresh report. Only the city on disk
// carries the recovery decision forward to the next invocation. A probe that
// the recovery gave up on goes on beside it, so the script never changes.
func (f *busyRecoveryFixture) attempt(s recoveryScript) (string, managedDoltRecoverReport, error) {
	f.probes.Store(0)
	f.stoppedAfter = 0
	if s.port == 0 {
		s.port = f.port
	}
	var calls []string
	var restarted atomic.Bool
	began := time.Now()
	ops := managedDoltRecoveryOps{
		queryProbe: func(_, port, _ string) error {
			defer func() { <-time.After(s.queryTakes) }()
			if port != strconv.Itoa(f.port) && s.otherPort != (probeAnswer{}) {
				return s.otherPort.err
			}
			return nextAnswer(&f.probes, s.queryErrs)
		},
		healthCheck: func(_, port, _ string) (managedDoltSQLHealthReport, error) {
			if restarted.Load() {
				return managedDoltSQLHealthReport{QueryReady: s.restartErr == nil, ReadOnly: "false"}, s.restartErr
			}
			defer func() { <-time.After(s.healthTakes) }()
			if port != strconv.Itoa(f.port) && s.otherPort != (probeAnswer{}) {
				return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: s.otherPort.readOnly}, nil
			}
			if s.checksOK && f.probes.Load() == 2 {
				return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "false"}, nil
			}
			return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: s.readOnly}, s.healthErr
		},
		stop: func(string, string) (managedDoltStopReport, error) {
			calls = append(calls, "stop")
			f.stoppedAfter = time.Since(began)
			return managedDoltStopReport{}, s.stopErr
		},
		preflightCleanup: func(string) error { calls = append(calls, "cleanup"); return nil },
		start: func(_, _, port, _, _ string, _ time.Duration) (managedDoltStartReport, error) {
			calls = append(calls, "start")
			if s.startErr != nil {
				return managedDoltStartReport{}, s.startErr
			}
			restarted.Store(true)
			startedPort, err := strconv.Atoi(port)
			return managedDoltStartReport{Ready: true, Port: startedPort}, err
		},
		publish: func(string) error { calls = append(calls, "publish"); return nil },
		failedCleanup: func(_ string, _, _ int, cause error) error {
			calls = append(calls, "failedCleanup")
			return cause
		},
		serverOwned: func(pid int, layout managedDoltRuntimeLayout) (bool, error) { return f.owned(pid, layout) },
	}
	if s.ownProbes {
		own := defaultManagedDoltRecoveryOps()
		ops.queryProbe, ops.healthCheck = own.queryProbe, own.healthCheck
	}
	if f.sql != nil {
		own, start := defaultManagedDoltRecoveryOps(), ops.start
		ops.healthCheck = own.healthCheck
		ops.queryProbe = func(host, port, user string) error {
			f.probes.Add(1)
			return own.queryProbe(host, port, user)
		}
		ops.start = func(city, host, port, user, logLevel string, timeout time.Duration) (managedDoltStartReport, error) {
			f.sql.restarted.Store(true)
			return start(city, host, port, user, logLevel, timeout)
		}
	}
	report, err := recoverManagedDoltProcessWithOps(f.city, "127.0.0.1", strconv.Itoa(s.port), "root", "", 30*time.Second, ops)
	return strings.Join(calls, " "), report, err
}

func (f *busyRecoveryFixture) recover(t *testing.T, probeErr error, readOnly, wantCalls string) {
	t.Helper()
	f.recoverScript(t, recoveryScript{queryErrs: []error{probeErr}, readOnly: readOnly}, wantCalls)
}

// recoverScript wants a deferral when wantCalls is empty, else a healthy end.
func (f *busyRecoveryFixture) recoverScript(t *testing.T, s recoveryScript, wantCalls string) {
	t.Helper()
	got, report, err := f.attempt(s)
	if got != wantCalls {
		t.Fatalf("at %v calls=%q, want %q (busy=%t, err=%v)", f.now, got, wantCalls, report.Busy, err)
	}
	if wantCalls == "" {
		if !errors.Is(err, context.DeadlineExceeded) || !report.Busy || report.Restarted || report.Healthy || report.Ready {
			t.Fatalf("want busy deferral, got %+v, err=%v", report, err)
		}
	} else if err != nil || report.Busy || !report.Healthy || !report.Ready || report.Restarted != strings.HasPrefix(wantCalls, "stop") {
		t.Fatalf("want healthy after %q, got %+v, err=%v", wantCalls, report, err)
	}
}

func (f *busyRecoveryFixture) checkNoStreak(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(f.stamp); !os.IsNotExist(err) {
		t.Fatalf("old busy streak still on disk (stat error %v)", err)
	}
}

// lastProbeCutOff is when the one more probe after a failed write check ends.
// The recovery itself has 30 s.
const lastProbeCutOff = 30*time.Second - managedDoltDecisionReserve

// checkStoppedAtCutOff wants the last attempt to have probed twice, and to have
// stopped the server when it cut the second probe off.
func (f *busyRecoveryFixture) checkStoppedAtCutOff(t *testing.T) {
	t.Helper()
	if f.probes.Load() != 2 || f.stoppedAfter != lastProbeCutOff {
		t.Errorf("stopped after %d probes and %v, want one more probe, cut off at %v", f.probes.Load(), f.stoppedAfter, lastProbeCutOff)
	}
}

// startExpiredStreak leaves a streak on disk that is past the bound.
func (f *busyRecoveryFixture) startExpiredStreak(t *testing.T) {
	t.Helper()
	f.checkNewStreak(t)
	f.now = f.now.Add(managedDoltBusyLimit + time.Nanosecond)
}

func (f *busyRecoveryFixture) checkNewStreak(t *testing.T) {
	t.Helper()
	f.recover(t, context.DeadlineExceeded, "false", "")
	data, err := os.ReadFile(f.stamp)
	if err != nil || string(data) != f.now.Format(time.RFC3339Nano)+"\n" {
		t.Fatalf("busy streak started at %q, want %v (read error %v)", data, f.now, err)
	}
}

func TestRecoverManagedDoltBusyBound(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	for range 2 {
		f.recover(t, context.DeadlineExceeded, "false", "")
		f.now = f.now.Add(providerRecoverCooldown())
	}
	f.recover(t, context.DeadlineExceeded, "false", "")
	f.now = f.now.Add(time.Nanosecond)
	f.recover(t, context.DeadlineExceeded, "false", "stop cleanup start publish")
	if f.probes.Load() != 2 {
		t.Errorf("probes before the stop = %d, want the miss and one more", f.probes.Load())
	}
	f.checkNewStreak(t)
}

// Nothing records the answers a server gives between two recovers, so the
// streak on disk can be older than all of them.
func TestRecoverManagedDoltLastProbe(t *testing.T) {
	timeout := context.DeadlineExceeded
	for _, tc := range []struct {
		name      string
		script    recoveryScript
		wantCalls string
	}{
		{"answers", recoveryScript{queryErrs: []error{timeout, nil}, readOnly: "false"}, "publish"},
		{"answers but health check times out", recoveryScript{queryErrs: []error{timeout, nil}, healthErr: timeout}, ""},
		{"answers read-only", recoveryScript{queryErrs: []error{timeout, nil}, readOnly: "true"}, "stop cleanup start publish"},
		{"refuses", recoveryScript{queryErrs: []error{timeout, errors.New("connection refused")}}, "stop cleanup start publish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.startExpiredStreak(t)
			f.recoverScript(t, tc.script, tc.wantCalls)
			if f.probes.Load() != 2 {
				t.Errorf("probes = %d, want the miss and one more", f.probes.Load())
			}
			f.checkNoStreak(t)
		})
	}
}

func TestRecoverManagedDoltLastProbeStaysInsideTimeout(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.startExpiredStreak(t)
	synctest.Test(t, func(t *testing.T) {
		ops := managedDoltRecoveryOps{
			queryProbe: func(string, string, string) error {
				<-time.After(5 * time.Second)
				return context.DeadlineExceeded
			},
			stop: func(string, string) (managedDoltStopReport, error) {
				t.Error("stopped after decision deadline")
				return managedDoltStopReport{}, nil
			},
			preflightCleanup: func(string) error { return errors.New("unexpected restart") },
			failedCleanup:    func(_ string, _, _ int, cause error) error { return cause },
			serverOwned:      f.owned,
		}
		start := time.Now()
		_, err := recoverManagedDoltProcessWithOps(f.city, "127.0.0.1", strconv.Itoa(f.port), "root", "", 8*time.Second, ops)
		elapsed := time.Since(start)
		<-time.After(time.Minute) // Let the late diagnostic return inside the virtual clock.
		if !errors.Is(err, context.DeadlineExceeded) || elapsed != 8*time.Second {
			t.Fatalf("decision took %s, err=%v, want deadline at 8s", elapsed, err)
		}
	})
}

// setStreak leaves a streak of that age on disk, none for zero, and returns
// what the file holds.
func (f *busyRecoveryFixture) setStreak(t *testing.T, age time.Duration) string {
	t.Helper()
	if age == 0 {
		return ""
	}
	data := f.now.Add(-age).Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(f.stamp, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

// setUnwritten leaves the time since when the server completed no write, and
// returns what the file holds.
func (f *busyRecoveryFixture) setUnwritten(t *testing.T, age time.Duration) string {
	t.Helper()
	data := f.now.Add(-age).Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.stamp), "unwritten-since"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *busyRecoveryFixture) checkStreak(t *testing.T, want string) {
	t.Helper()
	if want == "" {
		f.checkNoStreak(t)
		return
	}
	got, err := os.ReadFile(f.stamp)
	if string(got) != want || err != nil {
		t.Errorf("busy streak = %q (read error %v), want %q", got, err, want)
	}
}

// An answer that the recovery's own end cut off says nothing about the server.
// It neither starts the busy minute nor ends it.
func TestRecoverManagedDoltOutOfTimeLeavesTheBusyMinute(t *testing.T) {
	const tooLate = time.Minute // The recovery itself has 30 s.
	for _, tc := range []struct {
		name       string
		stalePort  bool // ask for a port that is not the server's
		script     recoveryScript
		streakAge  time.Duration
		wantProbes int64
	}{
		{
			name:      "server not asked",
			stalePort: true,
			script:    recoveryScript{queryErrs: []error{nil}, otherPort: probeAnswer{readOnly: "false"}, queryTakes: tooLate},
		},
		{
			name:       "query cut off",
			script:     recoveryScript{queryErrs: []error{nil}, queryTakes: tooLate},
			wantProbes: 1,
		},
		{
			name:       "health check cut off",
			script:     recoveryScript{queryErrs: []error{nil}, healthTakes: tooLate},
			streakAge:  managedDoltBusyLimit / 2,
			wantProbes: 1,
		},
		{
			name: "health check of the last probe cut off",
			script: recoveryScript{
				queryErrs:  []error{context.DeadlineExceeded, nil},
				queryTakes: managedDoltSQLCommandTimeout, healthTakes: tooLate,
			},
			streakAge:  2 * managedDoltBusyLimit,
			wantProbes: 2,
		},
		{
			// The failed query alone does not stop a server that has answered
			// the next one.
			name: "health check of the last probe cut off after a failed query",
			script: recoveryScript{
				queryErrs:  []error{errors.New("invalid connection"), nil},
				queryTakes: 4 * time.Second, healthTakes: tooLate,
			},
			streakAge:  2 * managedDoltBusyLimit,
			wantProbes: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			streak := f.setStreak(t, tc.streakAge)
			if tc.stalePort {
				tc.script.port = reserveRandomTCPPort(t)
				// The server's record stays readable, but the search for a server
				// that moved does not find it and reads no processes of this host.
				moved := filepath.Join(f.city, "state.json")
				if err := os.Rename(providerManagedDoltStatePath(f.city), moved); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GC_DOLT_STATE_FILE", moved)
			}
			synctest.Test(t, func(t *testing.T) {
				calls, report, err := f.attempt(tc.script)
				<-time.After(tooLate) // Let the late answer return inside the virtual clock.
				if calls != "" || report.Busy || report.Healthy || f.probes.Load() != tc.wantProbes {
					t.Errorf("calls=%q probes=%d report=%+v, want nothing done, not busy, %d probes", calls, f.probes.Load(), report, tc.wantProbes)
				}
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "managed dolt recovery decision") {
					t.Errorf("err = %v, want the recovery decision's deadline", err)
				}
				f.checkStreak(t, streak)
			})
		})
	}
}

// A client that failed on its own side before the time was over still says so,
// and leaves the reservation to a client that can judge.
func TestRecoverManagedDoltClientFaultOutOfTimeLeavesTheBusyMinute(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	streak := f.setStreak(t, managedDoltBusyLimit/2)
	if !reserveProviderRecover(f.city) {
		t.Fatal("no reservation in a new city")
	}
	f.owned = func(int, managedDoltRuntimeLayout) (bool, error) {
		<-time.After(time.Minute) // The recovery itself has 30 s.
		return true, nil
	}
	fault := clientDialError(syscall.EADDRNOTAVAIL)
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: fault})
		<-time.After(time.Minute) // Let the late inspection return inside the virtual clock.
		if calls != "" || report.Busy || !errors.Is(err, fault) {
			t.Errorf("calls=%q report=%+v err=%v, want nothing done and the client's own error", calls, report, err)
		}
		f.checkStreak(t, streak)
	})
	if !reserveProviderRecover(f.city) {
		t.Error("a recovery that judged nothing kept the reservation")
	}
}

// A server that lets every question run into its own limit is slow, not cut
// off, as long as the recovery has time.
func TestRecoverManagedDoltSlowAnswersInTimeCount(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	slow := recoveryScript{queryErrs: []error{context.DeadlineExceeded}, queryTakes: managedDoltSQLCommandTimeout}
	synctest.Test(t, func(t *testing.T) {
		f.recoverScript(t, slow, "")
		f.checkStreak(t, f.now.Format(time.RFC3339Nano)+"\n")
		f.now = f.now.Add(managedDoltBusyLimit + time.Nanosecond)
		f.recoverScript(t, slow, "stop cleanup start publish")
	})
	f.checkNoStreak(t)
}

// A long write can hold up the health check's own write. The server answered
// the query, so minutes of such passes do not make it a hung one, and no second
// probe gets the chance to miss.
func TestRecoverManagedDoltSlowHealthCheckIsNotHung(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.startExpiredStreak(t)
	for range 3 {
		f.recoverScript(t, recoveryScript{queryErrs: []error{nil, context.DeadlineExceeded}, healthErr: context.DeadlineExceeded}, "")
		f.checkNoStreak(t)
		f.now = f.now.Add(managedDoltBusyLimit + time.Nanosecond)
	}
}

// The server answered the query, then turned one connection or one statement
// away. A restart is for a server that is gone or broken, not for a full one.
func TestRecoverManagedDoltTurnedAwayIsNotStopped(t *testing.T) {
	for name, healthErr := range map[string]error{
		"connection closed":      mysql.ErrInvalidConn,
		"idle connection closed": driver.ErrBadConn,
		"too many connections":   &mysql.MySQLError{Number: 1040, Message: "Too many connections"},
		"lock wait timeout":      &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"},
		"lost to another writer": &mysql.MySQLError{Number: 1213, Message: "serialization failure"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: healthErr})
			if calls != "" || !report.Busy || !errors.Is(err, healthErr) {
				t.Fatalf("calls=%q, want none, got %+v, err=%v", calls, report, err)
			}
			f.checkNoStreak(t)
		})
	}
}

// The server answers every query and completes no write. Deferring is right for
// as long as a write may take, and must end.
func TestRecoverManagedDoltUnfinishedWritesEnd(t *testing.T) {
	const longestCall, patience = 30 * time.Minute, time.Hour // the first is compaction's own limit
	for name, healthErr := range map[string]error{"times out": context.DeadlineExceeded, "is turned away": mysql.ErrInvalidConn} {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			for start := f.now; ; f.now = f.now.Add(5 * time.Minute) {
				calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: healthErr})
				waited := f.now.Sub(start)
				if calls != "" {
					if calls != "stop cleanup start publish" || err != nil || !report.Healthy || waited <= longestCall {
						t.Fatalf("after %v: calls=%q, got %+v, err=%v", waited, calls, report, err)
					}
					if f.probes.Load() != 2 {
						t.Errorf("probes before the stop = %d, want the last failure and one more", f.probes.Load())
					}
					break
				}
				if waited >= patience {
					t.Fatalf("still deferring after %v without a completed write", waited)
				}
			}
			calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: healthErr})
			if calls != "" || !report.Busy {
				t.Fatalf("the new server got no time of its own: calls=%q, got %+v, err=%v", calls, report, err)
			}
		})
	}
}

// A write may take as long as compaction lets one call run. When it is done, the
// next one gets the same time, whoever saw it end.
func TestRecoverManagedDoltLongWriteIsNotCut(t *testing.T) {
	unfinished := recoveryScript{queryErrs: []error{nil}, healthErr: context.DeadlineExceeded}
	for name, seeEnd := range map[string]func(*testing.T, *busyRecoveryFixture){
		"end seen by recover": func(t *testing.T, f *busyRecoveryFixture) {
			f.recover(t, nil, "false", "publish")
		},
		"end seen by a health pass": func(t *testing.T, f *busyRecoveryFixture) {
			runDoltStateCheck(t, f.city, "false", nil, "health-check", "--check-read-only")
		},
		"end seen by the last check": func(t *testing.T, f *busyRecoveryFixture) {
			f.now = f.now.Add(managedDoltUnwrittenLimit)
			script := unfinished
			script.checksOK = true
			f.recoverScript(t, script, "publish")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			for range 3 {
				for range 7 {
					f.recoverScript(t, unfinished, "")
					f.now = f.now.Add(5 * time.Minute)
				}
				seeEnd(t, f)
			}
		})
	}
}

// Only a check that wrote ends the streak of a server that cannot write. A
// health pass asks with health-check and, when that fails, with read-only-check.
func TestManagedDoltChecksEndUnwrittenStreak(t *testing.T) {
	timeout := context.DeadlineExceeded
	for _, tc := range []struct {
		name     string
		state    string
		stateErr error
		args     []string // empty: a health pass that saw only the query answer
		wantGone bool
	}{
		{"health-check wrote", "false", nil, []string{"health-check", "--check-read-only"}, true},
		{"health-check could not write", "unknown", timeout, []string{"health-check", "--check-read-only"}, false},
		{"health-check was refused the write", "true", nil, []string{"health-check", "--check-read-only"}, false},
		{"health-check did not try to write", "false", nil, []string{"health-check"}, false},
		{"read-only-check wrote", "false", nil, []string{"read-only-check"}, true},
		{"read-only-check could not write", "unknown", timeout, []string{"read-only-check"}, false},
		{"read-only-check was refused the write", "true", nil, []string{"read-only-check"}, false},
		{"health pass saw only the query answer", "", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.recoverScript(t, recoveryScript{queryErrs: []error{nil}, healthErr: timeout}, "")
			if tc.args != nil {
				runDoltStateCheck(t, f.city, tc.state, tc.stateErr, tc.args...)
			} else {
				deps := healthyManagedRuntimePublicationDeps{currentPort: func(string) string { return strconv.Itoa(f.port) }}
				if err := reconcileHealthyManagedRuntimePublication(t.Context(), f.city, false, deps); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(f.stamp), "unwritten-since")); os.IsNotExist(err) != tc.wantGone {
				t.Fatalf("streak gone = %t, want %t", !tc.wantGone, tc.wantGone)
			}
		})
	}
}

// runDoltStateCheck runs one of the commands of the provider's health pass, in
// the environment the pass gives it, against a server in the given state.
func runDoltStateCheck(t *testing.T, city, state string, stateErr error, args ...string) {
	t.Helper()
	oldQuery, oldState, oldCount := managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn
	defer func() {
		managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn = oldQuery, oldState, oldCount
	}()
	managedDoltQueryProbeDirectFn = func(string, string, string) error { return nil }
	managedDoltReadOnlyStateDirectFn = func(string, string, string) (string, error) { return state, stateErr }
	managedDoltConnectionCountDirectFn = func(string, string, string) (string, error) { return "1", nil }
	t.Setenv("GC_CITY_PATH", city)
	cmd := newDoltStateCmd(io.Discard, io.Discard)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(append(args, "--port", "3306"))
	// read-only-check exits 1 for a server that takes writes, so the exit says little.
	if err := cmd.Execute(); err != nil && !errors.Is(err, errExit) {
		t.Fatal(err)
	}
}

// Past the write limit recover asks a server that answers once more. Its own
// deadline can end it before that question is answered. That is no miss: it
// must not start the count of a server that did not answer, and the time since
// when no write completed stays as it was.
func TestRecoverManagedDoltDeadlineIsNoMiss(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.recoverScript(t, recoveryScript{queryErrs: []error{nil}, healthErr: context.DeadlineExceeded}, "")
	f.now = f.now.Add(managedDoltUnwrittenLimit + time.Nanosecond)
	unwritten := filepath.Join(filepath.Dir(f.stamp), "unwritten-since")
	before, err := os.ReadFile(unwritten)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		probes := 0
		began := time.Now()
		_, err := recoverManagedDoltProcessWithOps(f.city, "127.0.0.1", strconv.Itoa(f.port), "root", "", 8*time.Second, managedDoltRecoveryOps{
			queryProbe: func(string, string, string) error {
				if probes++; probes == 2 {
					<-time.After(5 * time.Second)
				}
				return nil
			},
			healthCheck: func(string, string, string) (managedDoltSQLHealthReport, error) {
				<-time.After(5 * time.Second)
				return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "unknown"}, context.DeadlineExceeded
			},
			stop: func(string, string) (managedDoltStopReport, error) {
				t.Error("stopped on one miss, the second probe was cut off")
				return managedDoltStopReport{}, nil
			},
			preflightCleanup: func(string) error { return errors.New("unexpected restart") },
			failedCleanup:    func(_ string, _, _ int, cause error) error { return cause },
			serverOwned:      f.owned,
		})
		elapsed := time.Since(began)
		<-time.After(time.Minute) // Let the late diagnostic return inside the virtual clock.
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want the deadline", err)
		}
		if probes != 2 || elapsed != 8*time.Second {
			t.Errorf("%d probes in %v, want one more probe, cut off by the deadline at 8s", probes, elapsed)
		}
	})
	f.checkNoStreak(t)
	if after, err := os.ReadFile(unwritten); err != nil || string(after) != string(before) {
		t.Errorf("unwritten-since = %q (read error %v), want it untouched: %q", after, err, before)
	}
}

// Two write checks that it did not complete do stop it, also when each answer
// comes just inside its own limit and the second is over in the last second.
func TestRecoverManagedDoltSlowServerWithoutAWriteIsRestarted(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setUnwritten(t, managedDoltUnwrittenLimit+time.Second)
	f.probeWith(t, &sqlAnswers{
		queryErrs: []error{nil}, writeErrs: []error{context.DeadlineExceeded},
		queryTakes: slowSQLAnswer, writeTakes: managedDoltSQLCommandTimeout,
	})
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{})
		<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
		wantAfter := 2 * (2*slowSQLAnswer + managedDoltSQLCommandTimeout)
		if err != nil || calls != "stop cleanup start publish" || !report.Healthy || f.sql.writes.Load() != 2 || f.stoppedAfter != wantAfter {
			t.Fatalf("calls=%q after %d write checks and %v, report=%+v err=%v, want a restart after two, at %v",
				calls, f.sql.writes.Load(), f.stoppedAfter, report, err, wantAfter)
		}
	})
}

// A dolt client that cannot start in time says that the host is slow, not that
// the server is hung. A server that says nothing is stopped as before.
func TestRecoverManagedDoltSlowClientIsNotAHungServer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		answers   bool
		wantCalls []string
	}{
		{"server answers", true, []string{"publish", "publish", "publish"}},
		{"server says nothing", false, []string{"", "stop cleanup start failedCleanup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			t.Setenv("GC_DOLT_PASSWORD", "")
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "dolt"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			oldLimit := managedDoltSQLCommandTimeout
			t.Cleanup(func() { managedDoltSQLCommandTimeout = oldLimit })
			managedDoltSQLCommandTimeout = 100 * time.Millisecond
			if tc.answers {
				oldQuery, oldState, oldCount := managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn
				t.Cleanup(func() {
					managedDoltQueryProbeDirectFn, managedDoltReadOnlyStateDirectFn, managedDoltConnectionCountDirectFn = oldQuery, oldState, oldCount
				})
				managedDoltQueryProbeDirectFn = func(string, string, string) error { return nil }
				managedDoltReadOnlyStateDirectFn = func(string, string, string) (string, error) { return "false", nil }
				managedDoltConnectionCountDirectFn = func(string, string, string) (string, error) { return "1", nil }
			}
			for i, want := range tc.wantCalls {
				if calls, report, err := f.attempt(recoveryScript{ownProbes: true}); calls != want {
					t.Errorf("recover %d: calls=%q, want %q, got %+v, err=%v", i+1, calls, want, report, err)
				}
				f.now = f.now.Add(managedDoltBusyLimit + time.Nanosecond)
			}
		})
	}
}

// A server at its connection limit closes the query's connection. That is one
// miss, with the minute and the one more probe that a timeout gets.
func TestRecoverManagedDoltClosedQueryIsAMiss(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	closed := recoveryScript{queryErrs: []error{mysql.ErrInvalidConn}}
	for _, tc := range []struct {
		script     recoveryScript
		wantCalls  string
		wantProbes int64
	}{
		{closed, "", 1},
		{recoveryScript{queryErrs: []error{mysql.ErrInvalidConn, nil}, readOnly: "false"}, "publish", 2},
		{closed, "", 1},
		{closed, "stop cleanup start publish", 2},
	} {
		calls, report, err := f.attempt(tc.script)
		if calls != tc.wantCalls || f.probes.Load() != tc.wantProbes || report.Busy != errors.Is(err, mysql.ErrInvalidConn) {
			t.Fatalf("calls=%q after %d probes, want %q after %d, got %+v, err=%v", calls, f.probes.Load(), tc.wantCalls, tc.wantProbes, report, err)
		}
		f.now = f.now.Add(managedDoltBusyLimit + time.Nanosecond)
	}
}

// The one more probe before a stop is for every unproven error. A server that
// answers it is left running.
func TestRecoverManagedDoltLastProbeAfterAnyUnprovenError(t *testing.T) {
	for name, first := range map[string]error{
		"unknown error":    errors.New("invalid connection"),
		"connection reset": clientDialError(syscall.ECONNRESET),
		"server limit":     errors.New("Error 1040: Too many connections"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			if calls, report, err := f.attempt(recoveryScript{queryErrs: []error{first}}); calls != "" || !report.Busy {
				t.Fatalf("first: calls=%q report=%+v err=%v, want busy", calls, report, err)
			}
			f.now = f.now.Add(managedDoltBusyLimit + time.Second)
			calls, report, err := f.attempt(recoveryScript{queryErrs: []error{first, nil}, readOnly: "false"})
			if calls != "publish" || f.probes.Load() != 2 || !report.Healthy || report.Restarted {
				t.Fatalf("calls=%q probes=%d report=%+v err=%v, want one more probe and the server left running", calls, f.probes.Load(), report, err)
			}
			f.checkNoStreak(t)
		})
	}
}

// A server whose health check fails, not merely slowly, is restarted after the
// minute, also when it is so slow that two probes do not fit into one recovery.
func TestRecoverManagedDoltSlowFailingHealthCheckIsRestarted(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	failing := recoveryScript{
		queryErrs: []error{nil}, healthErr: errors.New("Error 1105: cannot update manifest"),
		queryTakes: 4 * time.Second, healthTakes: 12 * time.Second,
	}
	synctest.Test(t, func(t *testing.T) {
		var outcome []string
		for range 3 {
			calls, _, _ := f.attempt(failing)
			<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
			if calls != "" {
				if calls != "stop cleanup start publish" || len(outcome) == 0 {
					t.Fatalf("after %d recoveries: calls=%q, want one restart, and not before the minute", len(outcome), calls)
				}
				f.checkStoppedAtCutOff(t)
				return
			}
			outcome = append(outcome, "nothing")
			f.now = f.now.Add(managedDoltBusyLimit + time.Second)
		}
		t.Fatalf("three recoveries, 61 s apart, on a server that never passes its health check: %v", outcome)
	})
}

// A failed health check that comes too late for one more probe, but before the
// recovery's own end, is enough after the minute.
func TestRecoverManagedDoltFailedHealthCheckNearTheEndCounts(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setStreak(t, 2*managedDoltBusyLimit)
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{
			queryErrs: []error{nil}, healthErr: errors.New("Error 1105: cannot update manifest"),
			queryTakes: 4 * time.Second, healthTakes: 25 * time.Second, // The recovery itself has 30 s.
		})
		<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
		if err != nil || calls != "stop cleanup start publish" || f.probes.Load() != 1 || f.stoppedAfter != 29*time.Second || !report.Healthy {
			t.Fatalf("calls=%q probes=%d stopped after %v report=%+v err=%v, want a restart on the one answer, at 29 s", calls, f.probes.Load(), f.stoppedAfter, report, err)
		}
	})
	f.checkNoStreak(t)
}

// After a failed query the last probe has all the time that is left. A server
// that is healthy at the end of it is left running.
func TestRecoverManagedDoltLastProbeAfterAFailedQueryHasTheWholeTime(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setStreak(t, 2*managedDoltBusyLimit)
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{
			queryErrs: []error{errors.New("invalid connection"), nil}, readOnly: "false",
			queryTakes: 4 * time.Second, healthTakes: 21 * time.Second, // Healthy after 29 s of the recovery's 30 s.
		})
		<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
		if err != nil || calls != "publish" || f.probes.Load() != 2 || !report.Healthy || report.Restarted {
			t.Fatalf("calls=%q probes=%d report=%+v err=%v, want the server left running", calls, f.probes.Load(), report, err)
		}
	})
	f.checkNoStreak(t)
}

// slowSQLAnswer is just inside the limit of 5 s that each SQL helper has.
const slowSQLAnswer = 4800 * time.Millisecond

// checkLeftRunning wants the server published as healthy by the one more probe
// before a stop, and its streak over.
func (f *busyRecoveryFixture) checkLeftRunning(t *testing.T, calls string, report managedDoltRecoverReport, err error) {
	t.Helper()
	if err != nil || calls != "publish" || f.probes.Load() != 2 || !report.Healthy || report.Restarted {
		t.Errorf("calls=%q probes=%d stopped after %v report=%+v err=%v, want the server left running after one more probe",
			calls, f.probes.Load(), f.stoppedAfter, report, err)
	}
	f.checkNoStreak(t)
}

// A server that passes the write check is healthy. The recovery does not wait
// for anything after it: an optional answer can come too late.
func TestRecoverManagedDoltSlowWritableServerIsLeftRunning(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setStreak(t, managedDoltBusyLimit+time.Second)
	sql := &sqlAnswers{
		queryErrs: []error{nil, errors.New("invalid connection"), nil}, writeErrs: []error{nil},
		queryTakes: slowSQLAnswer, writeTakes: slowSQLAnswer, countTakes: slowSQLAnswer,
	}
	f.probeWith(t, sql)
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{})
		<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
		f.checkLeftRunning(t, calls, report, err)
	})
	if got := sql.counts.Load(); got != 0 {
		t.Errorf("the recovery asked for the connection count %d times, want never", got)
	}
}

// Only a failed write check cuts the last probe short. After any other answer
// it has all the time that is left, and a server that is healthy at the end of
// it is left running.
func TestRecoverManagedDoltLastProbeHasTheWholeTimeWithoutAFailedWriteCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  *sqlAnswers
	}{
		{
			name: "the query of the health check failed",
			sql: &sqlAnswers{
				queryErrs: []error{nil, errors.New("invalid connection"), nil}, writeErrs: []error{nil},
				// More than a write check may take, for an answer after the cut-off.
				queryTakes: slowSQLAnswer, writeTakes: 2 * slowSQLAnswer,
			},
		},
		{
			name: "no database for a write check",
			sql: &sqlAnswers{
				queryErrs: []error{nil}, writeErrs: []error{errManagedDoltNoUserDatabase, nil},
				queryTakes: slowSQLAnswer, writeTakes: slowSQLAnswer,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.setStreak(t, managedDoltBusyLimit+time.Second)
			f.probeWith(t, tc.sql)
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				calls, report, err := f.attempt(recoveryScript{})
				took := time.Since(began)
				<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
				f.checkLeftRunning(t, calls, report, err)
				if took <= lastProbeCutOff {
					t.Errorf("answered after %v, want an answer later than %v", took, lastProbeCutOff)
				}
			})
		})
	}
}

// A server that answers each query and fails each write check just inside the
// limit is restarted after the minute, although a second whole answer does not
// fit into the recovery.
func TestRecoverManagedDoltSlowFailingWriteCheckIsRestarted(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setStreak(t, managedDoltBusyLimit+time.Second)
	f.probeWith(t, &sqlAnswers{
		queryErrs: []error{nil}, writeErrs: []error{errors.New("Error 1105: cannot update manifest")},
		queryTakes: slowSQLAnswer, writeTakes: slowSQLAnswer,
	})
	synctest.Test(t, func(t *testing.T) {
		calls, report, err := f.attempt(recoveryScript{})
		<-time.After(time.Minute) // Let a late answer return inside the virtual clock.
		if err != nil || calls != "stop cleanup start publish" || !report.Healthy {
			t.Fatalf("calls=%q report=%+v err=%v, want a restart", calls, report, err)
		}
		f.checkStoppedAtCutOff(t)
	})
	f.checkNoStreak(t)
}

// A failed write check gets the one more probe as well. A server that passes
// that one is left running.
func TestRecoverManagedDoltLastProbeAfterAFailedWriteCheck(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.setStreak(t, managedDoltBusyLimit+time.Second)
	f.probeWith(t, &sqlAnswers{
		queryErrs: []error{nil}, writeErrs: []error{errors.New("Error 1105: cannot update manifest"), nil},
	})
	calls, report, err := f.attempt(recoveryScript{})
	f.checkLeftRunning(t, calls, report, err)
}

// slowLookTimeout is a health check's own time-out. The recovery looks at it
// several times while it decides, and one of these looks takes a minute.
type slowLookTimeout struct {
	looks *atomic.Int64
	slow  int64
}

func (slowLookTimeout) Error() string   { return "health check timed out" }
func (slowLookTimeout) Timeout() bool   { return true }
func (slowLookTimeout) Temporary() bool { return true }

// As is asked at each look for a kind of error that this one is not.
func (e slowLookTimeout) As(any) bool {
	if e.looks.Add(1) == e.slow {
		<-time.After(time.Minute)
	}
	return false
}

// The recovery's time can end anywhere in its decision about a server that
// answered the query, in the first probe or in the one more before a stop.
// Either the server counts as alive, and its busy minute is over, or the end
// came first, and nothing is decided. It is never reported as busy with the old
// streak left on disk.
func TestRecoverManagedDoltTimeEndsDuringTheDecision(t *testing.T) {
	outcomes := map[bool]int{}
	for _, tc := range []struct {
		probe     string
		queryErrs []error
		streakAge time.Duration
	}{
		{"first probe", []error{nil}, managedDoltBusyLimit / 2},
		{"last probe", []error{context.DeadlineExceeded, nil}, 2 * managedDoltBusyLimit},
	} {
		for slow, looks := int64(1), new(atomic.Int64); looks.Load() >= slow-1; slow++ {
			looks.Store(0)
			t.Run(fmt.Sprintf("%s, look %d", tc.probe, slow), func(t *testing.T) {
				f := newBusyRecoveryFixture(t)
				streak := f.setStreak(t, tc.streakAge)
				synctest.Test(t, func(t *testing.T) {
					calls, report, err := f.attempt(recoveryScript{queryErrs: tc.queryErrs, healthErr: slowLookTimeout{looks, slow}})
					if calls != "" || err == nil {
						t.Fatalf("calls=%q report=%+v err=%v, want nothing done", calls, report, err)
					}
					outcomes[report.Busy]++
					if report.Busy {
						streak = ""
					}
					f.checkStreak(t, streak)
				})
			})
		}
	}
	if outcomes[true] == 0 || outcomes[false] == 0 {
		t.Errorf("busy %d times, undecided %d times, want both", outcomes[true], outcomes[false])
	}
}

// slowLookClosed is a health check that the server turned away. It is looked at
// like slowLookTimeout, at more places.
type slowLookClosed struct{ slowLook slowLookTimeout }

func (slowLookClosed) Error() string        { return "health check turned away" }
func (slowLookClosed) Unwrap() error        { return mysql.ErrInvalidConn }
func (e slowLookClosed) As(target any) bool { return e.slowLook.As(target) }

// The same decision about a server past the write limit. Two misses in time
// stop it. Wherever the time ends before that, nothing is decided, and the time
// since when no write completed stays as it was.
func TestRecoverManagedDoltTimeEndsDuringTheDecisionPastTheWriteLimit(t *testing.T) {
	for name, healthErr := range map[string]func(slowLookTimeout) error{
		"timed out":   func(e slowLookTimeout) error { return e },
		"turned away": func(e slowLookTimeout) error { return slowLookClosed{e} },
	} {
		undecided := 0
		for slow, looks := int64(1), new(atomic.Int64); looks.Load() >= slow-1; slow++ {
			looks.Store(0)
			t.Run(fmt.Sprintf("%s, look %d", name, slow), func(t *testing.T) {
				f := newBusyRecoveryFixture(t)
				unwritten := f.setUnwritten(t, managedDoltUnwrittenLimit+time.Second)
				synctest.Test(t, func(t *testing.T) {
					calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: healthErr(slowLookTimeout{looks, slow})})
					if looks.Load() < slow { // The time never ended.
						if calls != "stop cleanup start publish" || err != nil || f.probes.Load() != 2 {
							t.Fatalf("calls=%q after %d probes, report=%+v err=%v, want a restart after two", calls, f.probes.Load(), report, err)
						}
						return
					}
					undecided++
					if calls != "" || report.Busy || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("calls=%q report=%+v err=%v, want nothing decided", calls, report, err)
					}
					if got, err := os.ReadFile(filepath.Join(filepath.Dir(f.stamp), "unwritten-since")); err != nil || string(got) != unwritten {
						t.Errorf("unwritten-since = %q (read error %v), want it untouched: %q", got, err, unwritten)
					}
				})
			})
		}
		if undecided == 0 {
			t.Errorf("%s: the time never ended during the decision", name)
		}
	}
}

func TestRecoverManagedDoltFailedRestartKeepsStreak(t *testing.T) {
	failed := errors.New("failed")
	for _, tc := range []struct {
		name      string
		script    recoveryScript
		wantCalls string
	}{
		{"stop and start fail", recoveryScript{stopErr: failed, startErr: failed}, "stop cleanup start"},
		{"start fails", recoveryScript{startErr: failed}, "stop cleanup start"},
		{"new server fails its health check", recoveryScript{restartErr: failed}, "stop cleanup start failedCleanup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.startExpiredStreak(t)
			tc.script.queryErrs = []error{context.DeadlineExceeded}
			if got, report, err := f.attempt(tc.script); got != tc.wantCalls || !errors.Is(err, failed) {
				t.Fatalf("calls=%q, want %q with the failure, got %+v, err=%v", got, tc.wantCalls, report, err)
			}
			f.now = f.now.Add(providerRecoverCooldown())
			f.recover(t, context.DeadlineExceeded, "false", "stop cleanup start publish")
			f.checkNewStreak(t)
		})
	}
}

// fakePS stands in for ps when a process's arguments are read, on Linux too,
// where /proc is asked first. The first n reads fail, each only after the retries
// of one ownership inspection are over. Later ones show args. The returned
// function counts the reads so far. Any other call reaches the real ps.
func fakePS(t *testing.T, n int, args string) func() int {
	t.Helper()
	withManagedDoltProcPaths(t, t.TempDir(), managedDoltUnixSocketTable)
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*args=*) ;;
*) PATH=${PATH#*:}; exec ps "$@" ;;
esac
echo >>"$0.reads"
if [ $(wc -l <"$0.reads") -le %d ]; then
	sleep 0.6
	exit 1
fi
echo '%s'
`, n, args)
	path := filepath.Join(bin, "ps")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		reads, err := os.ReadFile(path + ".reads")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(reads), "\n")
	}
}

// The test process holds the recorded pid. It is the city's Dolt to the real
// ownership check only while it works in the city's data directory. While ps
// fails it may be the city's Dolt, so it must not be taken for another's.
func TestRecoverManagedDoltBusyPIDMustBeTheCitysDolt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		inDataDir  bool
		psFailures int // the real ps when zero
		wantOwned  bool
		wantErr    bool
		wantCalls  string
	}{
		{name: "another process", wantCalls: "stop cleanup start publish"},
		{name: "the city's Dolt", inDataDir: true, wantOwned: true},
		{name: "first inspection fails", psFailures: 1, wantErr: true},
		{name: "every inspection fails", psFailures: 100, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.owned = func(pid int, layout managedDoltRuntimeLayout) (bool, error) {
				owned, err := recordedPIDIsManagedDolt(pid, layout)
				if owned != tc.wantOwned || (err != nil) != tc.wantErr {
					t.Errorf("recordedPIDIsManagedDolt = %t, %v, want %t, error %t", owned, err, tc.wantOwned, tc.wantErr)
				}
				return owned, err
			}
			if tc.inDataDir {
				t.Chdir(filepath.Join(f.city, ".beads", "dolt"))
			}
			if tc.psFailures > 0 {
				layout, err := resolveManagedDoltRuntimeLayout(f.city)
				if err != nil {
					t.Fatal(err)
				}
				reads := fakePS(t, tc.psFailures, "dolt sql-server --config "+layout.ConfigFile)
				defer func() {
					if got := reads(); got != 1 {
						t.Errorf("the arguments were read %d times, want once", got)
					}
				}()
			}
			f.recover(t, context.DeadlineExceeded, "false", tc.wantCalls)
		})
	}
}

// The stop path reads the same failure the other way: it signals only a process
// it has seen to be the city's Dolt.
func TestManagedDoltProcessControllableNeedsAnInspection(t *testing.T) {
	layout, err := resolveManagedDoltRuntimeLayout(setupRecoveryTestCity(t))
	if err != nil {
		t.Fatal(err)
	}
	fakePS(t, 1, "dolt sql-server --config "+layout.ConfigFile)
	if managedDoltProcessControllable(os.Getpid(), layout) {
		t.Error("controllable while ps fails")
	}
	if !managedDoltProcessControllable(os.Getpid(), layout) {
		t.Error("not controllable once ps shows the city's Dolt")
	}
}

// Recover can find the city's server answering before it probes the requested
// port itself. The test process plays that server, sleeps on a virtual clock.
func TestRecoverManagedDoltFoundServerEndsBusyStreak(t *testing.T) {
	for _, road := range []string{"on another port", "while waiting for the lock"} {
		t.Run(road, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.startExpiredStreak(t)
			t.Setenv("GC_BEADS", "")
			t.Chdir(filepath.Join(f.city, ".beads", "dolt"))
			lock, layout, err := openManagedDoltLifecycleLock(f.city)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { releaseManagedDoltLifecycleLock(lock) })
			if err := os.WriteFile(layout.PIDFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldProbe := managedDoltQueryProbeDirectFn
			t.Cleanup(func() { managedDoltQueryProbeDirectFn = oldProbe })
			managedDoltQueryProbeDirectFn = func(string, string, string) error { return nil }

			script := recoveryScript{queryErrs: []error{errors.New("probed the requested port")}}
			if road == "on another port" {
				script.port = reserveRandomTCPPort(t)
			} else {
				if locked, err := tryManagedDoltLifecycleLock(lock); err != nil || !locked {
					t.Fatalf("take lifecycle lock: locked=%t, err=%v", locked, err)
				}
				// The other lifecycle operation ends as its server answers.
				managedDoltQueryProbeDirectFn = func(string, string, string) error {
					releaseManagedDoltLifecycleLock(lock)
					return nil
				}
			}
			synctest.Test(t, func(t *testing.T) { f.recoverScript(t, script, "publish") })
			f.checkNoStreak(t)
		})
	}
}

func TestRecoverManagedDoltBusyReset(t *testing.T) {
	for _, answer := range []string{"healthy", "read-only", "provider health"} {
		t.Run(answer, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			if err := os.WriteFile(f.stamp, []byte(f.now.Format(time.RFC3339Nano)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(providerRecoverCooldown())
			switch answer {
			case "healthy":
				f.recover(t, nil, "false", "publish")
			case "read-only":
				f.recover(t, nil, "true", "stop cleanup start publish")
			case "provider health":
				deps := healthyManagedRuntimePublicationDeps{currentPort: func(string) string { return strconv.Itoa(f.port) }}
				if err := reconcileHealthyManagedRuntimePublication(t.Context(), f.city, false, deps); err != nil {
					t.Fatal(err)
				}
			}
			f.checkNoStreak(t)
			f.now = f.now.Add(time.Minute)
			f.checkNewStreak(t)
		})
	}
}

func TestRecoverManagedDoltBusyInvalidStamp(t *testing.T) {
	for _, state := range []string{"missing", "empty", "corrupt", "future"} {
		t.Run(state, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			if state != "missing" {
				var data string
				switch state {
				case "corrupt":
					data = "bad timestamp"
				case "future":
					data = f.now.Add(time.Hour).Format(time.RFC3339Nano)
				}
				if err := os.WriteFile(f.stamp, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f.checkNewStreak(t)
		})
	}
}

func TestRecoverManagedDolt_SkipsRestartWhenProbeHealthy(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	writeRecoveryRuntimeState(t, cityPath, 4321, 3306)

	oldProbe := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldConnCount := managedDoltConnectionCountDirectFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn = oldProbe
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltConnectionCountDirectFn = oldConnCount
	})

	managedDoltQueryProbeDirectFn = func(_, _, _ string) error { return nil }
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) { return "false", nil }
	managedDoltConnectionCountDirectFn = func(_, _, _ string) (string, error) { return "5", nil }

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", "3306", "root", "warning", 10*time.Second)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !report.Ready {
		t.Error("expected Ready=true when probe succeeds")
	}
	if !report.Healthy {
		t.Error("expected Healthy=true when probe succeeds")
	}
	if report.DiagnosedReadOnly {
		t.Error("expected DiagnosedReadOnly=false for healthy server")
	}
	if !report.HadPID {
		t.Error("expected HadPID=true from runtime state")
	}
	if report.PID != 4321 {
		t.Errorf("expected PID=4321 from runtime state, got %d", report.PID)
	}
	if report.Port != 3306 {
		t.Errorf("expected Port=3306 from runtime state, got %d", report.Port)
	}
	if report.Restarted {
		t.Error("expected Restarted=false when healthy server is reused")
	}
}

func TestRecoverManagedDolt_ProceedsWhenReadOnly(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)

	oldProbe := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldConnCount := managedDoltConnectionCountDirectFn
	oldPreflight := managedDoltPreflightCleanupFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn = oldProbe
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltConnectionCountDirectFn = oldConnCount
		managedDoltPreflightCleanupFn = oldPreflight
	})

	managedDoltQueryProbeDirectFn = func(_, _, _ string) error { return nil }
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) { return "true", nil }
	managedDoltConnectionCountDirectFn = func(_, _, _ string) (string, error) { return "5", nil }
	managedDoltPreflightCleanupFn = func(_ string) error {
		return fmt.Errorf("stop: expected — no real dolt process")
	}

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", "3306", "root", "warning", 10*time.Second)
	if err == nil {
		t.Fatal("expected error when read-only server recovery proceeds to stop/start")
	}
	if !report.DiagnosedReadOnly {
		t.Error("expected DiagnosedReadOnly=true for read-only server")
	}
	if report.Ready {
		t.Error("expected Ready=false when recovery proceeds past probe")
	}
}

func TestRecoverManagedDolt_ProceedsWhenProbeUnreachable(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)
	preflightErr := errors.New("preflight cleanup failed")

	oldProbe := managedDoltQueryProbeDirectFn
	oldPreflight := managedDoltPreflightCleanupFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn = oldProbe
		managedDoltPreflightCleanupFn = oldPreflight
	})

	managedDoltQueryProbeDirectFn = func(_, _, _ string) error {
		return fmt.Errorf("connection refused")
	}
	managedDoltPreflightCleanupFn = func(_ string) error {
		return preflightErr
	}

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", "3306", "root", "warning", 10*time.Second)
	if !errors.Is(err, preflightErr) {
		t.Fatalf("recoverManagedDoltProcess error = %v, want preflight cleanup sentinel", err)
	}
	if report.Ready {
		t.Error("expected Ready=false when probe fails")
	}
}

func TestRecoverManagedDolt_ProceedsWhenReadOnlyUnknown(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)

	oldProbe := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldConnCount := managedDoltConnectionCountDirectFn
	oldPreflight := managedDoltPreflightCleanupFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn = oldProbe
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltConnectionCountDirectFn = oldConnCount
		managedDoltPreflightCleanupFn = oldPreflight
	})

	managedDoltQueryProbeDirectFn = func(_, _, _ string) error { return nil }
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) {
		return "unknown", errManagedDoltNoUserDatabase
	}
	managedDoltConnectionCountDirectFn = func(_, _, _ string) (string, error) { return "5", nil }
	managedDoltPreflightCleanupFn = func(_ string) error {
		return fmt.Errorf("stop: expected - no real dolt process")
	}

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", "3306", "root", "warning", 10*time.Second)
	if err == nil {
		t.Fatal("expected error when read-only state is unknown and recovery proceeds to stop/start")
	}
	if report.DiagnosedReadOnly {
		t.Error("expected DiagnosedReadOnly=false for unknown read-only state")
	}
	if report.Ready {
		t.Error("expected Ready=false when recovery proceeds past unknown read-only health")
	}
}

func TestRecoverManagedDolt_ProceedsWhenHealthCheckErrors(t *testing.T) {
	cityPath := setupRecoveryTestCity(t)

	oldProbe := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldPreflight := managedDoltPreflightCleanupFn
	t.Cleanup(func() {
		managedDoltQueryProbeDirectFn = oldProbe
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltPreflightCleanupFn = oldPreflight
	})

	managedDoltQueryProbeDirectFn = func(_, _, _ string) error { return nil }
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) {
		return "", fmt.Errorf("broken pipe")
	}
	managedDoltPreflightCleanupFn = func(_ string) error {
		return fmt.Errorf("stop: expected — no real dolt process")
	}

	report, err := recoverManagedDoltProcess(cityPath, "127.0.0.1", "3306", "root", "warning", 10*time.Second)
	if err == nil {
		t.Fatal("expected error when health check fails and recovery proceeds to stop/start")
	}
	if report.Ready {
		t.Error("expected Ready=false when health check errors")
	}
}

// clientDialError is what Go's net package returns when connect fails with errno.
func clientDialError(errno syscall.Errno) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)}
}

// A client that fails on its own side has learned nothing about the store. It
// changes nothing, however long it fails. It starts no busy minute, and leaves
// the recovery reservation to a client that can judge.
func TestRecoverManagedDoltClientFaultLeavesTheStore(t *testing.T) {
	faults := map[string]error{
		"no dolt program":   &exec.Error{Name: "dolt", Err: exec.ErrNotFound},
		"no process to ask": &fs.PathError{Op: "fork/exec", Path: "dolt", Err: syscall.ENOEXEC},
	}
	for _, errno := range []syscall.Errno{
		syscall.EADDRNOTAVAIL, syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.EAGAIN,
		syscall.EPERM, syscall.EACCES, syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH,
	} {
		faults[errno.Error()] = clientDialError(errno)
	}
	for name, fault := range faults {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			statePath := providerManagedDoltStatePath(f.city)
			before, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if !reserveProviderRecover(f.city) {
					t.Fatal("no reservation after the cooldown")
				}
				calls, report, err := f.attempt(recoveryScript{queryErrs: []error{fault}})
				if calls != "" || report.Busy || report.Healthy || report.Restarted || !errors.Is(err, fault) {
					t.Fatalf("calls=%q report=%+v err=%v, want nothing done and the client's own error", calls, report, err)
				}
				if !reserveProviderRecover(f.city) {
					t.Fatal("a recovery that judged nothing kept the reservation")
				}
				f.now = f.now.Add(2 * managedDoltBusyLimit)
			}
			f.checkNoStreak(t)
			if after, err := os.ReadFile(statePath); err != nil || string(after) != string(before) {
				t.Errorf("runtime state = %q, %v, want it untouched: %q", after, err, before)
			}
		})
	}
}

// The last probe before a stop can fail on the client's side as well.
func TestRecoverManagedDoltClientFaultOnTheLastProbe(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.startExpiredStreak(t)
	fault := clientDialError(syscall.EADDRNOTAVAIL)
	calls, report, err := f.attempt(recoveryScript{queryErrs: []error{context.DeadlineExceeded, fault}})
	if calls != "" || report.Busy || f.probes.Load() != 2 || !errors.Is(err, fault) {
		t.Fatalf("calls=%q probes=%d report=%+v err=%v, want nothing done and the client's own error", calls, f.probes.Load(), report, err)
	}
	// It judged nothing, so the streak goes on.
	f.recover(t, context.DeadlineExceeded, "false", "stop cleanup start publish")
}

// One probe dials several times. A client can run out of ports after the
// server has answered the query.
func TestRecoverManagedDoltClientFaultInTheHealthCheck(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.startExpiredStreak(t)
	fault := clientDialError(syscall.EADDRNOTAVAIL)
	calls, report, err := f.attempt(recoveryScript{queryErrs: []error{nil}, healthErr: fault})
	if calls != "" || report.Busy || !errors.Is(err, fault) {
		t.Fatalf("calls=%q report=%+v err=%v, want nothing done and the client's own error", calls, report, err)
	}
	f.checkNoStreak(t) // The answer to the query shows that the server is alive.
}

// An error that proves nothing about a living server gets the busy minute. So
// does a server that answers the query and then fails its health check, unless
// that check is only slow or turned away.
func TestRecoverManagedDoltUnprovenFaultWaitsTheBusyMinute(t *testing.T) {
	answers := []error{nil}
	for name, script := range map[string]recoveryScript{
		"unknown error":             {queryErrs: []error{errors.New("invalid connection")}},
		"connection reset":          {queryErrs: []error{clientDialError(syscall.ECONNRESET)}},
		"stale refusal":             {queryErrs: []error{clientDialError(syscall.ECONNREFUSED)}},
		"server-side limit":         {queryErrs: []error{errors.New("Error 1105: open noms/LOCK: too many open files")}},
		"health check fails":        {queryErrs: answers, healthErr: errors.New("Error 1105: cannot update manifest")},
		"health check refused":      {queryErrs: answers, healthErr: clientDialError(syscall.ECONNREFUSED)},
		"health check inconclusive": {queryErrs: answers, readOnly: "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			for range 2 {
				if calls, report, err := f.attempt(script); calls != "" || !report.Busy || err == nil || strings.Contains(err.Error(), "%!") {
					t.Fatalf("within the minute: calls=%q report=%+v err=%v, want busy with a readable reason", calls, report, err)
				}
				f.now = f.now.Add(managedDoltBusyLimit)
			}
			f.now = f.now.Add(time.Nanosecond)
			if calls, report, err := f.attempt(script); err != nil || calls != "stop cleanup start publish" || !report.Healthy {
				t.Fatalf("after the minute: calls=%q report=%+v err=%v, want one restart", calls, report, err)
			}
		})
	}
}

// The check that a slow server still listens dials too, and can fail on the
// client's side. Only a refusal says that nobody listens.
func TestRecoverManagedDoltPresenceDialFailsOnTheClientSide(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	old := managedDoltPresenceDialer.Control
	t.Cleanup(func() { managedDoltPresenceDialer.Control = old })
	managedDoltPresenceDialer.Control = func(string, string, syscall.RawConn) error { return syscall.EADDRNOTAVAIL }
	calls, report, err := f.attempt(recoveryScript{queryErrs: []error{context.DeadlineExceeded}})
	if calls != "" || !report.Busy || report.PID != os.Getpid() {
		t.Fatalf("calls=%q report=%+v err=%v, want the recorded living server left busy", calls, report, err)
	}
}

// A client that could not dial when it chose a port asks for a free one, or
// for a stranger's. What it hears there proves nothing about the server on the
// recorded port.
func TestRecoverManagedDoltJudgesTheRecordedServer(t *testing.T) {
	refused := probeAnswer{err: clientDialError(syscall.ECONNREFUSED)}
	slow := probeAnswer{err: context.DeadlineExceeded}
	for _, tc := range []struct {
		name                string
		requested, recorded probeAnswer
		gone                bool
		wantCalls           string
		wantBusy            bool
	}{
		{name: "healthy", requested: refused, recorded: probeAnswer{readOnly: "false"}, wantCalls: "publish"},
		{name: "slow", requested: refused, recorded: slow, wantBusy: true},
		{name: "client cannot dial", requested: refused, recorded: probeAnswer{err: clientDialError(syscall.EADDRNOTAVAIL)}},
		{name: "slow beside a read-only stranger", requested: probeAnswer{readOnly: "true"}, recorded: slow, wantBusy: true},
		{name: "slow beside an empty stranger", requested: probeAnswer{readOnly: "unknown"}, recorded: slow, wantBusy: true},
		{name: "refuses", requested: refused, recorded: refused, gone: true, wantCalls: "stop cleanup start publish"},
		{name: "read-only", requested: refused, recorded: probeAnswer{readOnly: "true"}, wantCalls: "stop cleanup start publish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			if tc.gone {
				if err := f.listener.Close(); err != nil {
					t.Fatal(err)
				}
			}
			calls, report, err := f.attempt(recoveryScript{
				port: reserveRandomTCPPort(t), otherPort: tc.requested,
				queryErrs: []error{tc.recorded.err}, readOnly: tc.recorded.readOnly,
			})
			if calls != tc.wantCalls || report.Busy != tc.wantBusy || report.Healthy != (tc.wantCalls != "") {
				t.Fatalf("calls=%q report=%+v err=%v, want calls %q, busy %t", calls, report, err, tc.wantCalls, tc.wantBusy)
			}
			if report.Healthy && report.Port != f.port {
				t.Errorf("the store is on port %d, want the recorded %d", report.Port, f.port)
			}
			if !report.Healthy && !errors.Is(err, tc.recorded.err) {
				t.Errorf("err = %v, want the recorded server's %v", err, tc.recorded.err)
			}
		})
	}
}

// Provider state can lag the published state. A server recorded on the port
// that is asked for is the one to judge, but only while the city's Dolt holds
// the recorded pid.
func TestRecoverManagedDoltChoosesTheRecordToJudge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		published  bool // the request names the published record's port, else the lagging one's
		laggingPID int
		owned      func(pid int) bool
	}{
		{"the requested port first", true, os.Getpid(), func(int) bool { return true }},
		{"not a pid in use again", false, os.Getppid(), func(pid int) bool { return pid == os.Getpid() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBusyRecoveryFixture(t)
			f.owned = func(pid int, _ managedDoltRuntimeLayout) (bool, error) { return tc.owned(pid), nil }
			if err := os.Rename(providerManagedDoltStatePath(f.city), managedDoltStatePath(f.city)); err != nil {
				t.Fatal(err)
			}
			lagging := reserveRandomTCPPort(t)
			writeRecoveryRuntimeState(t, f.city, tc.laggingPID, lagging)
			script := recoveryScript{
				port: lagging, otherPort: probeAnswer{err: clientDialError(syscall.ECONNREFUSED)},
				queryErrs: []error{context.DeadlineExceeded},
			}
			if tc.published {
				script.port = f.port
			}
			if calls, report, err := f.attempt(script); calls != "" || !report.Busy || report.PID != os.Getpid() {
				t.Fatalf("calls=%q report=%+v err=%v, want the slow server left busy", calls, report, err)
			}
		})
	}
}

// A client that cannot read the runtime state does not know which server lives.
func TestRecoverManagedDoltUnreadableStateLeavesTheStore(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	statePath := providerManagedDoltStatePath(f.city)
	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	// Reading a directory fails for every user, root included.
	if err := os.Mkdir(statePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if !reserveProviderRecover(f.city) {
		t.Fatal("no reservation in a new city")
	}
	calls, report, err := f.attempt(recoveryScript{queryErrs: []error{context.DeadlineExceeded}})
	if calls != "" || report.Busy || !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("calls=%q report=%+v err=%v, want nothing done and the failed read", calls, report, err)
	}
	if !reserveProviderRecover(f.city) {
		t.Error("a recovery that judged nothing kept the reservation")
	}
}

// A restarted server that this client cannot ask is left for the next one. It
// was ready when its start returned, so the old server's streak is over.
func TestRecoverManagedDoltClientFaultAfterRestartKeepsTheNewServer(t *testing.T) {
	f := newBusyRecoveryFixture(t)
	f.startExpiredStreak(t)
	fault := clientDialError(syscall.EADDRNOTAVAIL)
	calls, report, err := f.attempt(recoveryScript{queryErrs: []error{context.DeadlineExceeded}, restartErr: fault})
	if calls != "stop cleanup start" || !report.Restarted || report.Healthy || !errors.Is(err, fault) {
		t.Fatalf("calls=%q report=%+v err=%v, want the new server kept and the client's error", calls, report, err)
	}
	f.checkNoStreak(t)
}
