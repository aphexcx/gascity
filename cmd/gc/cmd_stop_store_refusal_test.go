package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// errStopStoreSchemaRefusal is the shape bd 1.4 answers with when a store is
// still at the bd 1.3 schema: every read fails, and every failed read through
// gc's bd transport also costs a provider health/recover cycle.
var errStopStoreSchemaRefusal = errors.New("bd list: exit status 1: Error: failed to open database: schema version mismatch: database is at v66, binary expects v74")

// refusingStopStore refuses every read and counts how often it was asked.
type refusingStopStore struct {
	beads.Store
	reads atomic.Int32
}

func (s *refusingStopStore) List(beads.ListQuery) ([]beads.Bead, error) {
	s.reads.Add(1)
	return nil, errStopStoreSchemaRefusal
}

func (s *refusingStopStore) ListOpen(...string) ([]beads.Bead, error) {
	s.reads.Add(1)
	return nil, errStopStoreSchemaRefusal
}

func (s *refusingStopStore) ListByLabel(string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	s.reads.Add(1)
	return nil, errStopStoreSchemaRefusal
}

func (s *refusingStopStore) ListByMetadata(map[string]string, int, ...beads.QueryOpt) ([]beads.Bead, error) {
	s.reads.Add(1)
	return nil, errStopStoreSchemaRefusal
}

func (s *refusingStopStore) ListByAssignee(string, string, int) ([]beads.Bead, error) {
	s.reads.Add(1)
	return nil, errStopStoreSchemaRefusal
}

func (s *refusingStopStore) Get(string) (beads.Bead, error) {
	s.reads.Add(1)
	return beads.Bead{}, errStopStoreSchemaRefusal
}

// TestCmdStopBodyStopsAskingARefusingStore is final-review-A M4(a): with
// bd 1.4 installed and the stores still at the 1.3 schema, gc stop asked the
// refusing store again for every configured agent and every pool (34 printed
// refusals on a default city, each costing a provider health/recover cycle),
// so the stop ran past five minutes. The store is shutdown bookkeeping only:
// after its first refusal gc stop must say so once and stop asking.
//
// What the stop then does differs from upstream on purpose. Upstream stops
// every session the runtime reports and exits 0. This fork stops only a
// session whose record it can read, and it does not call a city stopped that
// it could not read: with the store refusing, no session's record can be
// read, so the sessions the runtime marks as this city's are left running and
// named, the sweep for sessions outside the configuration is skipped, and the
// stop exits 1 without "City stopped.".
func TestCmdStopBodyStopsAskingARefusingStore(t *testing.T) {
	// The check for surviving sessions waits out the per-session stop bound.
	synctest.Test(t, func(t *testing.T) {
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		maxWorkers := 3
		cfg := &config.City{
			Workspace: config.Workspace{Name: "refusing-store-city"},
			Beads:     config.BeadsConfig{Provider: "file"},
			Daemon:    config.DaemonConfig{ShutdownTimeout: "0s"},
			Agents: []config.Agent{
				{Name: "mayor", StartCommand: "sleep 1"},
				{Name: "deacon", StartCommand: "sleep 1"},
				{Name: "worker", StartCommand: "sleep 1", MaxActiveSessions: &maxWorkers},
				{Name: "polecat", Dir: "rig1", StartCommand: "sleep 1", MaxActiveSessions: &maxWorkers},
			},
		}
		writeStopLifecycleCityConfig(t, cityDir, cfg)

		store := &refusingStopStore{Store: beads.NewMemStore()}
		oldOpen := openCityStoreForStop
		t.Cleanup(func() { openCityStoreForStop = oldOpen })
		openCityStoreForStop = func(string) (beads.Store, error) { return store, nil }

		sp := runtime.NewFake()
		mayor := agent.SessionNameFor(cfg.Workspace.Name, "mayor", cfg.Workspace.SessionTemplate)
		orphan := "refusing-store-city-orphan"
		for _, name := range []string{mayor, orphan} {
			// Each session carries the runtime's record of its city and its
			// session id, as a session this gc started does.
			startStopTestSession(t, sp, name, map[string]string{"GC_CITY_PATH": cityDir, "GC_SESSION_ID": name + "-id"})
		}
		oldFactory := sessionProviderForStopCity
		t.Cleanup(func() { sessionProviderForStopCity = oldFactory })
		sessionProviderForStopCity = func(*config.City, string) (runtime.Provider, error) { return sp, nil }
		overrideShutdownBeadsProviderForStop(t, func(string) error { return nil })

		var stdout, stderr lockedBuffer
		code := cmdStopBody(cityDir, cfg, false, &stdout, &stderr)

		if code != 1 {
			t.Fatalf("cmdStopBody() = %d, want 1: no session's record could be read, so the stop is not confirmed; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if got := store.reads.Load(); got != 1 {
			t.Fatalf("refusing store was read %d times during gc stop, want exactly 1 (the first refusal ends bead bookkeeping); stderr=%q", got, stderr.String())
		}
		errText := stderr.String()
		if n := strings.Count(errText, "schema version mismatch"); n != 1 {
			t.Fatalf("stderr carries the store refusal %d times, want once; stderr=%q", n, errText)
		}
		if n := strings.Count(errText, "gc stop: bead store unavailable; sessions are left running"); n != 1 {
			t.Fatalf("stderr carries the 'gc stop: bead store unavailable; sessions are left running' notice %d times, want once; stderr=%q", n, errText)
		}
		if strings.Contains(errText, "stopping sessions") {
			t.Fatalf("stderr = %q: it says sessions are being stopped, and none is", errText)
		}
		if strings.Contains(errText, "pool bead lookup") {
			t.Fatalf("stderr = %q, want no per-pool lookup against a store that already refused", errText)
		}
		if !strings.Contains(errText, "gc stop: orphan sweep skipped: partial desired session set") {
			t.Fatalf("stderr = %q, want the skipped orphan sweep named", errText)
		}
		for _, name := range []string{mayor, orphan} {
			if !sp.IsRunning(name) {
				t.Fatalf("session %q was stopped although its record could not be read; stderr=%q", name, errText)
			}
			if want := fmt.Sprintf("city-owned session %q remains after shutdown", name); !strings.Contains(errText, want) {
				t.Fatalf("stderr = %q, want %q", errText, want)
			}
		}
		if strings.Contains(stdout.String(), "City stopped.") {
			t.Fatalf("stdout = %q: City stopped. for a city whose store could not be read", stdout.String())
		}
	})
}

// TestMarkCityStopSessionSleepReasonLeavesTheBookkeepingNoticeToItsCaller:
// the helper reports a failed session listing with the neutral marking error
// only. What the stop does without the store is its caller's decision: the
// standalone stop drops the store and says so, while CityRuntime.shutdown
// keeps handing the same store to its graceful stop, so a notice printed here
// would overstate what that path skips.
func TestMarkCityStopSessionSleepReasonLeavesTheBookkeepingNoticeToItsCaller(t *testing.T) {
	store := &refusingStopStore{Store: beads.NewMemStore()}
	var stderr strings.Builder

	if markCityStopSessionSleepReason(sessionFrontDoor(store), &stderr) {
		t.Fatal("markCityStopSessionSleepReason() = true against a refusing store, want false")
	}
	if got := store.reads.Load(); got != 1 {
		t.Fatalf("refusing store was read %d times, want exactly 1", got)
	}
	got := stderr.String()
	if !strings.HasPrefix(got, "gc stop: marking sessions: ") || strings.Count(got, "\n") != 1 || !strings.Contains(got, "schema version mismatch") {
		t.Fatalf("stderr = %q, want exactly one 'gc stop: marking sessions: <refusal>' line", got)
	}
	if strings.Contains(got, "bead store unavailable") {
		t.Fatalf("stderr = %q: the helper announced what the stop does without the store, but only its caller decides that", got)
	}
}
