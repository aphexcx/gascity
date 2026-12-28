package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/doltauth"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/molecule"
	"github.com/gastownhall/gascity/internal/runtime"
)

// setupConvergenceRuntime creates a CityRuntime with a MemStore and
// convergence handler initialized, suitable for integration tests.
// No socket is started — tests interact via handleConvergenceRequest
// or the convergenceReqCh channel.
func setupConvergenceRuntime(t *testing.T) (*CityRuntime, *beads.MemStore) {
	t.Helper()

	store := beads.NewMemStore()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test"},
	}
	sp := runtime.NewFake()
	convergenceReqCh := make(chan convergenceRequest, 16)

	cr := &CityRuntime{
		cityPath: t.TempDir(),
		cityName: "test",
		cfg:      cfg,
		sp:       sp,
		buildFn: func(_ *config.City, _ runtime.Provider, _ beads.Store) DesiredStateResult {
			return DesiredStateResult{}
		},
		rec:                 events.Discard,
		convergenceReqCh:    convergenceReqCh,
		standaloneCityStore: store,
		logPrefix:           "gc test",
		stdout:              &bytes.Buffer{},
		stderr:              &bytes.Buffer{},
	}

	// Initialize the city/HQ convergence scope (mimics initConvergenceHandler).
	cr.convScopes = map[string]*convergenceScope{
		"": cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false),
	}

	return cr, store
}

// hqScope returns the city/HQ convergence scope from a test runtime,
// failing the test if convergence was not initialized.
func hqScope(t *testing.T, cr *CityRuntime) *convergenceScope {
	t.Helper()
	scope := cr.convScopes[""]
	if scope == nil {
		t.Fatal("city/HQ convergence scope not initialized")
	}
	return scope
}

// addConvergenceRigScope attaches a rig-scoped convergence scope backed by
// the given store, mimicking initConvergenceHandler's per-rig wiring.
func addConvergenceRigScope(cr *CityRuntime, rig string, store beads.Store) *convergenceScope {
	return addConvergenceRigScopeAt(cr, rig, store, filepath.Join(cr.cityPath, "rigs", rig))
}

func addConvergenceRigScopeAt(cr *CityRuntime, rig string, store beads.Store, storePath string) *convergenceScope {
	scope := cr.newConvergenceScope(rig, store, storePath, []string{sharedTestFormulaDir}, false)
	cr.convScopes[rig] = scope
	if cr.cfg != nil {
		found := false
		for i := range cr.cfg.Rigs {
			if cr.cfg.Rigs[i].Name == rig {
				found = true
				break
			}
		}
		if !found {
			cr.cfg.Rigs = append(cr.cfg.Rigs, config.Rig{Name: rig, Path: storePath})
		}
	}
	return scope
}

type convergenceListErrorStore struct {
	beads.Store
	err error
}

func (s convergenceListErrorStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, s.err
}

type getPanicStore struct {
	beads.Store
}

func (s getPanicStore) Get(string) (beads.Bead, error) {
	panic("injected convergence store get panic")
}

// sendAndReceive sends a convergence request via handleConvergenceRequest
// and returns the reply.
func sendAndReceive(t *testing.T, cr *CityRuntime, req convergenceRequest) convergenceReply {
	t.Helper()
	return cr.handleConvergenceRequest(context.Background(), req)
}

// forbidAccountLookup fails t when gc asks the system in whose account it runs,
// as it does for a convergence request without a user.
func forbidAccountLookup(t *testing.T) {
	t.Helper()
	prev := currentUsername
	currentUsername = func() string {
		t.Error("gc asked the system for the account: a convergence request of this test has no user")
		return "nobody"
	}
	t.Cleanup(func() { currentUsername = prev })
}

// ownConditionHome gives t a HOME in its own temp folder, for the shell
// conditions it runs: gc looks for bd's credentials file there, to name it to
// the condition.
func ownConditionHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_CREDENTIALS_FILE", "")
}

// checkConditionHome fails t when gc would look for the credentials file of a
// shell condition outside t's own temp folder. It opens no file and prints no
// path.
func checkConditionHome(t *testing.T) {
	t.Helper()
	path := cmp.Or(os.Getenv("BEADS_CREDENTIALS_FILE"), doltauth.DefaultCredentialsPath())
	if inside, err := filepath.Rel(filepath.Dir(t.TempDir()), path); err != nil || !filepath.IsLocal(inside) {
		t.Error("the credentials file that gc would name to a shell condition lies outside the test's temp folder")
	}
}

// --- Channel-level tests ---

func TestConvergence_CreateReply(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	reply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "3",
		},
	})
	if reply.Error != "" {
		t.Fatalf("unexpected error: %s", reply.Error)
	}

	var result convergence.CreateResult
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatalf("unmarshaling result: %v", err)
	}
	if result.BeadID == "" {
		t.Error("expected non-empty bead ID")
	}
	if result.FirstWispID == "" {
		t.Error("expected non-empty first wisp ID")
	}
}

func TestConvergence_StopCommand(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	// Create a loop first.
	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling create result: %v", err)
	}

	// Stop the loop.
	stopReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "stop",
		BeadID:  created.BeadID,
		User:    "test-operator",
	})
	if stopReply.Error != "" {
		t.Fatalf("stop error: %s", stopReply.Error)
	}

	// Verify state is terminated.
	meta, err := hqScope(t, cr).handler.Store.GetMetadata(created.BeadID)
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if meta[convergence.FieldState] != convergence.StateTerminated {
		t.Errorf("state = %q, want %q", meta[convergence.FieldState], convergence.StateTerminated)
	}
}

func TestConvergence_UnknownCommand(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	reply := sendAndReceive(t, cr, convergenceRequest{
		Command: "bogus",
	})
	if reply.Error == "" {
		t.Fatal("expected error for unknown command")
	}
}

func TestConvergence_PanicRecovery(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	// Clear convScopes so handleConvergenceRequest hits the
	// "convergence not available" guard for "approve".
	savedScopes := cr.convScopes
	cr.convScopes = nil

	reply := cr.safeHandleConvergenceRequest(context.Background(), convergenceRequest{
		Command: "approve",
		BeadID:  "nonexistent",
	})
	// safeHandleConvergenceRequest should return error, not panic.
	if reply.Error == "" {
		t.Error("expected error reply when convergence is unavailable")
	}

	cr.convScopes = savedScopes
}

func TestConvergence_TickProcessesClosedWisp(t *testing.T) {
	cr, store := setupConvergenceRuntime(t)

	// Create a convergence loop.
	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}

	// Populate the active index so convergenceTick works.
	adapter := hqScope(t, cr).adapter
	if err := adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}

	// Close the active wisp to simulate it finishing.
	if err := store.Close(created.FirstWispID); err != nil {
		t.Fatalf("closing wisp: %v", err)
	}

	// Run convergenceTick — it should detect the closed wisp and process it.
	cr.convergenceTick(context.Background())

	// After processing, active_wisp should have changed (iterated to next wisp
	// or terminated, depending on gate mode — manual mode transitions to waiting_manual).
	meta, _ := hqScope(t, cr).handler.Store.GetMetadata(created.BeadID)
	state := meta[convergence.FieldState]
	// With manual gate mode, closing a wisp transitions to waiting_manual.
	if state != convergence.StateWaitingManual {
		t.Errorf("state after tick = %q, want %q", state, convergence.StateWaitingManual)
	}
}

func TestConvergence_TickRecoversMissingActiveWisp(t *testing.T) {
	cr, store := setupConvergenceRuntime(t)

	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}

	adapter := hqScope(t, cr).adapter
	if err := adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}

	if err := store.Delete(created.FirstWispID); err != nil {
		t.Fatalf("deleting wisp: %v", err)
	}

	cr.convergenceTick(context.Background())

	meta, err := hqScope(t, cr).handler.Store.GetMetadata(created.BeadID)
	if err != nil {
		t.Fatalf("GetMetadata: %v", err)
	}
	if meta[convergence.FieldActiveWisp] == "" {
		t.Fatal("active_wisp should be repaired after tick recovery")
	}
	if meta[convergence.FieldActiveWisp] == created.FirstWispID {
		t.Fatalf("active_wisp = %q, want replacement wisp", meta[convergence.FieldActiveWisp])
	}
	if _, err := store.Get(meta[convergence.FieldActiveWisp]); err != nil {
		t.Fatalf("repaired active_wisp %q should exist: %v", meta[convergence.FieldActiveWisp], err)
	}
}

func TestConvergence_StartupReconcile(t *testing.T) {
	cr, store := setupConvergenceRuntime(t)

	// Create a convergence bead that looks like it was interrupted mid-creation.
	b, err := store.Create(beads.Bead{
		Title:  "interrupted",
		Type:   "convergence",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("creating bead: %v", err)
	}
	if err := store.SetMetadata(b.ID, convergence.FieldState, convergence.StateCreating); err != nil {
		t.Fatalf("setting state: %v", err)
	}

	// Run startup reconcile.
	cr.convergenceStartupReconcile(context.Background())

	// The bead should now be terminated and closed.
	updated, err := store.Get(b.ID)
	if err != nil {
		t.Fatalf("getting bead: %v", err)
	}
	if updated.Status != "closed" {
		t.Errorf("bead status = %q, want %q", updated.Status, "closed")
	}
	if updated.Metadata[convergence.FieldState] != convergence.StateTerminated {
		t.Errorf("state = %q, want %q", updated.Metadata[convergence.FieldState], convergence.StateTerminated)
	}

	// The active index should be populated after startup reconcile.
	adapter := hqScope(t, cr).adapter
	if adapter.activeIndex == nil {
		t.Error("active index should be populated after startup reconcile")
	}
}

// --- Rig-scoped convergence tests (issue #2357) ---

func TestConvergence_CreateRoutesToRigStore(t *testing.T) {
	cr, cityStore := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	addConvergenceRigScope(cr, "gascity-prod", rigStore)

	reply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "3",
			"rig":            "gascity-prod",
		},
	})
	if reply.Error != "" {
		t.Fatalf("unexpected error: %s", reply.Error)
	}
	var result convergence.CreateResult
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatalf("unmarshaling result: %v", err)
	}

	// The convergence bead must land in the rig store, not city/HQ.
	if _, err := rigStore.Get(result.BeadID); err != nil {
		t.Errorf("convergence bead %q not found in rig store: %v", result.BeadID, err)
	}
	if _, err := cityStore.Get(result.BeadID); err == nil {
		t.Errorf("convergence bead %q leaked into the city/HQ store", result.BeadID)
	}

	// The bead records its owning rig for status/list and audit.
	bead, err := rigStore.Get(result.BeadID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if bead.Metadata[convergence.FieldRig] != "gascity-prod" {
		t.Errorf("rig metadata = %q, want %q", bead.Metadata[convergence.FieldRig], "gascity-prod")
	}
}

func TestConvergence_CreateUnknownRigErrors(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	reply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "3",
			"rig":            "no-such-rig",
		},
	})
	// An unknown --rig must fail loudly, not silently write to HQ.
	if reply.Error == "" {
		t.Fatal("expected error for unknown rig, got success")
	}
	if !strings.Contains(reply.Error, "no-such-rig") {
		t.Errorf("error = %q, want it to name the unknown rig", reply.Error)
	}
}

func TestConvergence_TickDrivesRigScopedLoop(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	rigScope := addConvergenceRigScope(cr, "gascity-prod", rigStore)

	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
			"rig":            "gascity-prod",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}

	// Populate the rig scope's active index so convergenceTick processes it.
	if err := rigScope.adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}

	// Close the active wisp to simulate it finishing.
	if err := rigStore.Close(created.FirstWispID); err != nil {
		t.Fatalf("closing wisp: %v", err)
	}

	// convergenceTick must iterate the rig scope, not just city/HQ — without
	// this the rig-scoped loop would be created but never driven.
	cr.convergenceTick(context.Background())

	bead, err := rigStore.Get(created.BeadID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if state := bead.Metadata[convergence.FieldState]; state != convergence.StateWaitingManual {
		t.Errorf("rig-scoped loop state after tick = %q, want %q", state, convergence.StateWaitingManual)
	}
}

func TestConvergence_StartupReconcileCoversRigScopes(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	rigScope := addConvergenceRigScope(cr, "data-rig", rigStore)

	// A convergence bead interrupted mid-creation in the rig store.
	b, err := rigStore.Create(beads.Bead{Title: "interrupted", Type: "convergence", Status: "in_progress"})
	if err != nil {
		t.Fatalf("creating bead: %v", err)
	}
	if err := rigStore.SetMetadata(b.ID, convergence.FieldState, convergence.StateCreating); err != nil {
		t.Fatalf("setting state: %v", err)
	}

	cr.convergenceStartupReconcile(context.Background())

	// The interrupted rig bead should be terminated and closed.
	updated, err := rigStore.Get(b.ID)
	if err != nil {
		t.Fatalf("getting bead: %v", err)
	}
	if updated.Status != "closed" {
		t.Errorf("rig bead status = %q, want closed", updated.Status)
	}
	// Both scopes' active indexes must be populated.
	if rigScope.adapter.activeIndex == nil {
		t.Error("rig scope active index should be populated after startup reconcile")
	}
	if hqScope(t, cr).adapter.activeIndex == nil {
		t.Error("city scope active index should be populated after startup reconcile")
	}
}

func TestConvergence_GateConditionUsesRigStorePath(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	rigPath := filepath.Join(cr.cityPath, "rigs", "gascity-prod")
	if err := os.MkdirAll(rigPath, 0o755); err != nil {
		t.Fatalf("creating rig path: %v", err)
	}
	rigScope := addConvergenceRigScopeAt(cr, "gascity-prod", rigStore, rigPath)

	outputPath := filepath.Join(t.TempDir(), "beads-dir.txt")
	scriptPath := filepath.Join(t.TempDir(), "gate.sh")
	script := "#!/bin/sh\nprintf '%s' \"$BEADS_DIR\" > " + strconv.Quote(outputPath) + "\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("writing gate script: %v", err)
	}

	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "2",
			"gate_mode":      convergence.GateModeCondition,
			"gate_condition": scriptPath,
			"rig":            "gascity-prod",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}
	if err := rigScope.adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}
	if err := rigStore.Close(created.FirstWispID); err != nil {
		t.Fatalf("closing wisp: %v", err)
	}

	cr.convergenceTick(context.Background())

	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("reading gate output: %v", err)
	}
	if got, want := string(data), filepath.Join(rigPath, ".beads"); got != want {
		t.Fatalf("BEADS_DIR = %q, want %q", got, want)
	}
}

func TestConvergence_TickIsolatesPanickingScope(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	cr.convScopes[""] = cr.newConvergenceScope("", getPanicStore{Store: beads.NewMemStore()}, cr.cityPath, []string{sharedTestFormulaDir}, false)
	hqScope(t, cr).adapter.activeIndex = map[string]string{"panic-root": "test-agent"}

	rigStore := beads.NewMemStore()
	rigScope := addConvergenceRigScope(cr, "healthy-rig", rigStore)
	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
			"rig":            "healthy-rig",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}
	if err := rigScope.adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}
	if err := rigStore.Close(created.FirstWispID); err != nil {
		t.Fatalf("closing wisp: %v", err)
	}

	cr.convergenceTick(context.Background())

	bead, err := rigStore.Get(created.BeadID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if state := bead.Metadata[convergence.FieldState]; state != convergence.StateWaitingManual {
		t.Fatalf("healthy rig state = %q, want %q", state, convergence.StateWaitingManual)
	}
}

func TestConvergence_StartupReconcileMarksFailedScopeComplete(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	cr.convScopes[""] = cr.newConvergenceScope("", convergenceListErrorStore{
		Store: beads.NewMemStore(),
		err:   errors.New("injected list failure"),
	}, cr.cityPath, []string{sharedTestFormulaDir}, false)

	rigStore := beads.NewMemStore()
	rigScope := addConvergenceRigScope(cr, "healthy-rig", rigStore)
	b, err := rigStore.Create(beads.Bead{Title: "interrupted", Type: "convergence", Status: "in_progress"})
	if err != nil {
		t.Fatalf("creating bead: %v", err)
	}
	if err := rigStore.SetMetadata(b.ID, convergence.FieldState, convergence.StateCreating); err != nil {
		t.Fatalf("setting state: %v", err)
	}

	cr.convergenceStartupReconcile(context.Background())

	if !convergenceStartupComplete(cr) {
		t.Fatal("startup should be complete after isolating the failed scope")
	}
	if rigScope.adapter.activeIndex == nil {
		t.Fatal("healthy rig active index should be populated")
	}
	updated, err := rigStore.Get(b.ID)
	if err != nil {
		t.Fatalf("getting bead: %v", err)
	}
	if updated.Status != "closed" {
		t.Fatalf("healthy rig interrupted bead status = %q, want closed", updated.Status)
	}
}

func TestConvergence_StartupReconcileRetriesFailedScopeOnTick(t *testing.T) {
	cr, store := setupConvergenceRuntime(t)
	hqScope(t, cr).store = convergenceListErrorStore{
		Store: store,
		err:   errors.New("injected list failure"),
	}

	b, err := store.Create(beads.Bead{Title: "active", Type: "convergence", Status: "in_progress"})
	if err != nil {
		t.Fatalf("creating bead: %v", err)
	}
	for key, value := range map[string]string{
		convergence.FieldState:  convergence.StateActive,
		convergence.FieldTarget: "test-agent",
	} {
		if err := store.SetMetadata(b.ID, key, value); err != nil {
			t.Fatalf("setting %s: %v", key, err)
		}
	}

	cr.convergenceStartupReconcile(context.Background())

	if !convergenceStartupComplete(cr) {
		t.Fatal("startup should complete after isolating the failed scope")
	}
	scope := hqScope(t, cr)
	if !scope.needsStartupReconcile {
		t.Fatal("failed scope should remain eligible for later startup reconcile retry")
	}
	if _, ok := scope.adapter.activeIndex[b.ID]; ok {
		t.Fatal("failed startup reconcile should not make active bead visible until retry succeeds")
	}

	scope.store = store
	cr.convergenceTick(context.Background())

	if scope.needsStartupReconcile {
		t.Fatal("successful tick retry should clear startup reconcile retry marker")
	}
	if got := scope.adapter.activeIndex[b.ID]; got != "test-agent" {
		t.Fatalf("active index[%s] = %q, want test-agent", b.ID, got)
	}
}

func TestConvergenceScopeForRigUnboundAndUnknown(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T, cr *CityRuntime)
		wantError string
	}{
		{
			name: "unbound rig fails loud (#2357)",
			setup: func(t *testing.T, cr *CityRuntime) {
				t.Helper()
				cr.cfg.Rigs = []config.Rig{{Name: "prod"}}
			},
			wantError: "no bead store",
		},
		{
			name: "unregistered rig",
			setup: func(t *testing.T, cr *CityRuntime) {
				t.Helper()
				cr.cfg.Rigs = nil
			},
			wantError: "is not registered in this city",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr, _ := setupConvergenceRuntime(t)
			tc.setup(t, cr)

			scope, err := cr.convergenceScopeForRig("prod")
			if err == nil {
				t.Fatal("expected error for unbound/unknown rig")
			}
			if scope != nil {
				t.Fatalf("scope = %#v, want nil", scope)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want diagnostic containing %q", err, tc.wantError)
			}
		})
	}
}

// TestConvergenceRebuildAddsRigScope proves the #2403 fix: a rig added by a
// config reload is picked up live by rebuildConvergenceHandler instead of
// requiring a controller restart. The new scope is marked
// needsStartupReconcile so the tick machinery populates its active index.
func TestConvergenceRebuildAddsRigScope(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	if _, err := cr.convergenceScopeForRig("prod"); err == nil {
		t.Fatal("prod scope should not exist before reload")
	}

	rigStore := beads.NewMemStore()
	rigPath := filepath.Join(cr.cityPath, "rigs", "prod")
	cr.cfg.Rigs = []config.Rig{{Name: "prod", Path: rigPath}}
	cr.standaloneRigStores = map[string]beads.Store{"prod": rigStore}

	cr.rebuildConvergenceHandler()

	scope, err := cr.convergenceScopeForRig("prod")
	if err != nil {
		t.Fatalf("prod scope missing after rebuild: %v", err)
	}
	if scope == nil {
		t.Fatal("prod scope nil after rebuild")
	}
	if !scope.needsStartupReconcile {
		t.Fatal("rebuilt scope should be marked needsStartupReconcile")
	}

	// The next tick reconciles and populates the new scope's active index.
	cr.convergenceTickScope(context.Background(), scope)
	if scope.needsStartupReconcile {
		t.Fatal("scope should be reconciled after a tick")
	}
	if scope.adapter.activeIndex == nil {
		t.Fatal("active index should be populated after a tick")
	}
}

// TestConvergenceRebuildDropsRemovedRigScope proves a rig removed by a
// config reload no longer resolves to a scope after rebuild.
func TestConvergenceRebuildDropsRemovedRigScope(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	rigPath := filepath.Join(cr.cityPath, "rigs", "prod")
	cr.cfg.Rigs = []config.Rig{{Name: "prod", Path: rigPath}}
	cr.standaloneRigStores = map[string]beads.Store{"prod": rigStore}
	cr.rebuildConvergenceHandler()
	if _, err := cr.convergenceScopeForRig("prod"); err != nil {
		t.Fatalf("prod scope should exist after first rebuild: %v", err)
	}

	// Remove the rig from config and rebuild.
	cr.cfg.Rigs = nil
	cr.standaloneRigStores = nil
	cr.rebuildConvergenceHandler()

	scope, err := cr.convergenceScopeForRig("prod")
	if err == nil {
		t.Fatal("prod scope should be gone after removal rebuild")
	}
	if scope != nil {
		t.Fatalf("scope = %#v, want nil", scope)
	}
	if !strings.Contains(err.Error(), "is not registered in this city") {
		t.Fatalf("error = %q, want not-registered diagnostic", err)
	}
}

func TestConvergence_LifecycleCommandsRouteToRigScope(t *testing.T) {
	commands := []struct {
		name      string
		wantState string
	}{
		{name: "stop", wantState: convergence.StateTerminated},
		{name: "approve", wantState: convergence.StateTerminated},
		{name: "iterate", wantState: convergence.StateActive},
	}

	for _, tc := range commands {
		t.Run(tc.name, func(t *testing.T) {
			cr, _ := setupConvergenceRuntime(t)
			rigStore := beads.NewMemStore()
			rigScope := addConvergenceRigScope(cr, "gascity-prod", rigStore)

			createReply := sendAndReceive(t, cr, convergenceRequest{
				Command: "create",
				Params: map[string]string{
					"formula":        "test-formula",
					"target":         "test-agent",
					"max_iterations": "5",
					"rig":            "gascity-prod",
				},
			})
			if createReply.Error != "" {
				t.Fatalf("create error: %s", createReply.Error)
			}
			var created convergence.CreateResult
			if err := json.Unmarshal(createReply.Result, &created); err != nil {
				t.Fatalf("unmarshaling: %v", err)
			}
			if tc.name == "approve" || tc.name == "iterate" {
				if err := rigScope.adapter.populateIndex(); err != nil {
					t.Fatalf("populateIndex: %v", err)
				}
				if err := rigStore.Close(created.FirstWispID); err != nil {
					t.Fatalf("closing wisp: %v", err)
				}
				cr.convergenceTick(context.Background())
			}

			noRigReply := sendAndReceive(t, cr, convergenceRequest{
				Command: tc.name,
				BeadID:  created.BeadID,
				User:    "test-operator",
			})
			if noRigReply.Error == "" {
				t.Fatalf("%s without --rig should not find the rig-scoped loop", tc.name)
			}

			reply := sendAndReceive(t, cr, convergenceRequest{
				Command: tc.name,
				BeadID:  created.BeadID,
				User:    "test-operator",
				Params:  map[string]string{"rig": "gascity-prod"},
			})
			if reply.Error != "" {
				t.Fatalf("%s error: %s", tc.name, reply.Error)
			}
			bead, err := rigStore.Get(created.BeadID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if state := bead.Metadata[convergence.FieldState]; state != tc.wantState {
				t.Fatalf("state after %s = %q, want %q", tc.name, state, tc.wantState)
			}
		})
	}
}

func TestConvergence_StopRoutesToRigScope(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	addConvergenceRigScope(cr, "gascity-prod", rigStore)

	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula":        "test-formula",
			"target":         "test-agent",
			"max_iterations": "5",
			"rig":            "gascity-prod",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}

	// Stopping without the rig param looks in city/HQ and cannot find the
	// rig-scoped bead — it must fail rather than affecting the wrong store.
	noRigReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "stop",
		BeadID:  created.BeadID,
		User:    "test-operator",
	})
	if noRigReply.Error == "" {
		t.Error("stop without --rig should not find the rig-scoped loop")
	}

	// With the rig param, stop routes to the rig scope and terminates it.
	stopReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "stop",
		BeadID:  created.BeadID,
		User:    "test-operator",
		Params:  map[string]string{"rig": "gascity-prod"},
	})
	if stopReply.Error != "" {
		t.Fatalf("stop error: %s", stopReply.Error)
	}
	bead, err := rigStore.Get(created.BeadID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if bead.Metadata[convergence.FieldState] != convergence.StateTerminated {
		t.Errorf("state = %q, want %q", bead.Metadata[convergence.FieldState], convergence.StateTerminated)
	}
}

func TestConvergence_RetryRoutesToRigScope(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	rigStore := beads.NewMemStore()
	addConvergenceRigScope(cr, "gascity-prod", rigStore)

	// Create a rig-scoped loop and stop it so it is terminated and retryable.
	createReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "create",
		Params: map[string]string{
			"formula": "test-formula", "target": "test-agent",
			"max_iterations": "5", "rig": "gascity-prod",
		},
	})
	if createReply.Error != "" {
		t.Fatalf("create error: %s", createReply.Error)
	}
	var created convergence.CreateResult
	if err := json.Unmarshal(createReply.Result, &created); err != nil {
		t.Fatalf("unmarshaling: %v", err)
	}
	stopReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "stop", BeadID: created.BeadID, User: "test-operator",
		Params: map[string]string{"rig": "gascity-prod"},
	})
	if stopReply.Error != "" {
		t.Fatalf("stop error: %s", stopReply.Error)
	}

	// Retry without --rig looks in city/HQ and cannot find the rig loop.
	noRigReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "retry", BeadID: created.BeadID,
	})
	if noRigReply.Error == "" {
		t.Error("retry without --rig should not find the rig-scoped loop")
	}

	// Retry with --rig routes to the rig scope; the new loop lands there.
	retryReply := sendAndReceive(t, cr, convergenceRequest{
		Command: "retry", BeadID: created.BeadID,
		Params: map[string]string{"rig": "gascity-prod"},
	})
	if retryReply.Error != "" {
		t.Fatalf("retry error: %s", retryReply.Error)
	}
	var retried convergence.RetryResult
	if err := json.Unmarshal(retryReply.Result, &retried); err != nil {
		t.Fatalf("unmarshaling retry result: %v", err)
	}
	bead, err := rigStore.Get(retried.NewBeadID)
	if err != nil {
		t.Fatalf("retry bead %q not found in rig store: %v", retried.NewBeadID, err)
	}
	if bead.Metadata[convergence.FieldRig] != "gascity-prod" {
		t.Errorf("retry bead rig = %q, want %q", bead.Metadata[convergence.FieldRig], "gascity-prod")
	}
}

// TestConvergence_IterateKeepsToTheLimit takes a loop that a person judges, and
// its operator's iterate commands, to the iteration limit. The closed iterations
// count: the second is numbered 2 and is judged when it closes, and a third is
// refused without a wisp for it.
func TestConvergence_IterateKeepsToTheLimit(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			forbidAccountLookup(t)
			cr, store := setupConvergenceRuntime(t)
			reply := sendAndReceive(t, cr, convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
				"formula": "test-formula", "target": "test-agent", "max_iterations": strconv.Itoa(limit),
			}})
			var created convergence.CreateResult
			if err := json.Unmarshal(reply.Result, &created); err != nil {
				t.Fatalf("create answered (%q, %s): %v", reply.Error, reply.Result, err)
			}
			if err := hqScope(t, cr).adapter.populateIndex(); err != nil {
				t.Fatalf("populateIndex: %v", err)
			}
			iterate := func() convergenceReply {
				return sendAndReceive(t, cr, convergenceRequest{Command: "iterate", BeadID: created.BeadID, User: "someone"})
			}
			wisp := created.FirstWispID
			for iteration := 1; iteration <= limit; iteration++ {
				if iteration > 1 {
					reply := iterate()
					var iterated convergence.HandlerResult
					if err := json.Unmarshal(reply.Result, &iterated); err != nil {
						t.Fatalf("iterate %d answered (%q, %s): %v", iteration, reply.Error, reply.Result, err)
					}
					if iterated.Iteration != iteration {
						t.Errorf("iterate began iteration %d, want %d", iterated.Iteration, iteration)
					}
					wisp = iterated.NextWispID
				}
				if err := store.Close(wisp); err != nil {
					t.Fatalf("closing the wisp of iteration %d: %v", iteration, err)
				}
				cr.convergenceTick(t.Context())
				loop, err := store.Get(created.BeadID)
				if err != nil {
					t.Fatalf("reading the loop: %v", err)
				}
				got := fmt.Sprintf("%s after %s, last judged %s", loop.Metadata[convergence.FieldState],
					loop.Metadata[convergence.FieldIteration], loop.Metadata[convergence.FieldLastProcessedWisp])
				if want := fmt.Sprintf("%s after %d, last judged %s", convergence.StateWaitingManual, iteration, wisp); got != want {
					t.Errorf("the loop is %s, want %s", got, want)
				}
			}

			before := beadLines(t, store)
			if reply, want := iterate(), fmt.Sprintf("at max iterations (%d/%d)", limit, limit); !strings.Contains(reply.Error, want) {
				t.Errorf("iterate at the limit answered (%q, %s), want an error with %q", reply.Error, reply.Result, want)
			}
			if after := beadLines(t, store); !slices.Equal(after, before) {
				t.Errorf("iterate at the limit changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
			}
		})
	}
}

// TestConvergence_RefusedLoopIsNotMade is a create or a retry, in a running
// city, that is wrong in itself. It is refused for that, or for the limit when
// its agent is at the limit too, and no loop is made for it.
func TestConvergence_RefusedLoopIsNotMade(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  convergenceRequest
		want string
	}{
		{"create, formula not there", convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
			"formula": "no-such-formula", "target": "idle",
		}}, "no-such-formula"},
		{"retry, formula not there", convergenceRequest{Command: "retry", BeadID: "gc-failed-no-formula", User: "someone"}, "no-such-formula"},
		{"create, unknown gate mode, agent at its limit", convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
			"formula": "test-formula", "target": "busy", "gate_mode": "guess",
		}}, "per-agent limit reached (2/2 active loops)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbidAccountLookup(t)
			cr, _ := setupConvergenceRuntime(t)
			store := seedQueuedCommandLoops(t)
			useConvergenceStore(t, cr, store)
			before := beadLines(t, store)
			if reply := sendAndReceive(t, cr, tc.req); !strings.Contains(reply.Error, tc.want) {
				t.Errorf("answered (%q, %s), want an error with %q", reply.Error, reply.Result, tc.want)
			}
			if after := beadLines(t, store); !slices.Equal(after, before) {
				t.Errorf("the refused command changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
			}
		})
	}
}

// TestConvergence_RetryOfTheOnlyLoop is a retry of a loop that is still active
// and is the one loop its agent may have. Both are wrong with the command, and
// the limit is its answer.
func TestConvergence_RetryOfTheOnlyLoop(t *testing.T) {
	forbidAccountLookup(t)
	cr, store := setupConvergenceRuntime(t)
	cr.cfg.Convergence.MaxPerAgent = 1
	reply := sendAndReceive(t, cr, convergenceRequest{Command: "create", User: "someone", Params: map[string]string{
		"formula": "test-formula", "target": "test-agent",
	}})
	var created convergence.CreateResult
	if err := json.Unmarshal(reply.Result, &created); err != nil {
		t.Fatalf("create answered (%q, %s): %v", reply.Error, reply.Result, err)
	}
	if err := hqScope(t, cr).adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}
	before := beadLines(t, store)
	reply = sendAndReceive(t, cr, convergenceRequest{Command: "retry", BeadID: created.BeadID, User: "someone"})
	if want := "per-agent limit reached (1/1 active loops)"; !strings.Contains(reply.Error, want) {
		t.Errorf("answered (%q, %s), want an error with %q", reply.Error, reply.Result, want)
	}
	if after := beadLines(t, store); !slices.Equal(after, before) {
		t.Errorf("the refused retry changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
	}
}

// TestConvergence_FullAgentIsTheAnswer is a create or a retry that is wrong in
// itself, for an agent that has all the loops it may have. Where gc can count
// them, the limit is the answer and nothing is made: in a running city, and in
// one that stops with the command in its queue, also before it has indexed its
// loops.
func TestConvergence_FullAgentIsTheAnswer(t *testing.T) {
	create := func(more map[string]string) convergenceRequest {
		params := map[string]string{"formula": "test-formula", "target": "busy"}
		maps.Copy(params, more)
		return convergenceRequest{Command: "create", User: "someone", Params: params}
	}
	retry := func(id string) convergenceRequest {
		return convergenceRequest{Command: "retry", BeadID: id, User: "someone"}
	}
	settle := func(t *testing.T, cr *CityRuntime, req convergenceRequest) convergenceReply {
		withConvergenceSettleBudget(t, stopSweepWait)
		req.replyCh = make(chan convergenceReply, 1)
		cr.settleConvergenceRequests(req)
		return <-req.replyCh
	}
	for _, city := range []struct {
		name    string
		indexed bool
		answer  func(t *testing.T, cr *CityRuntime, req convergenceRequest) convergenceReply
	}{
		{"running", true, sendAndReceive},
		{"stopping", true, settle},
		{"stopping, loops not indexed", false, settle},
	} {
		for _, tc := range []struct {
			name string
			req  convergenceRequest
		}{
			{"create, unknown gate mode", create(map[string]string{"gate_mode": "guess"})},
			{"create, no formula", create(map[string]string{"formula": ""})},
			{"create, formula not there", create(map[string]string{"formula": "no-such-formula"})},
			{"retry, loop has not ended", retry("gc-active")},
			{"retry, approved loop", retry("gc-approved")},
			{"retry, unknown gate mode", retry("gc-failed-bad-gate")},
			{"retry, formula not there", retry("gc-failed-no-formula")},
		} {
			t.Run(city.name+"/"+tc.name, func(t *testing.T) {
				forbidAccountLookup(t)
				cr, _ := setupConvergenceRuntime(t)
				store := seedQueuedCommandLoops(t)
				for _, id := range []string{"gc-approved", "gc-failed-bad-gate", "gc-failed-no-formula"} {
					if err := store.SetMetadata(id, convergence.FieldTarget, "busy"); err != nil {
						t.Fatal(err)
					}
				}
				cr.standaloneCityStore = store
				cr.convScopes[""] = cr.newConvergenceScope("", store, cr.cityPath, []string{sharedTestFormulaDir}, false)
				if city.indexed {
					useConvergenceStore(t, cr, store)
				}
				before := beadLines(t, store)
				if reply, want := city.answer(t, cr, tc.req), "per-agent limit reached (2/2 active loops)"; !strings.Contains(reply.Error, want) {
					t.Errorf("answered (%q, %s), want an error with %q", reply.Error, reply.Result, want)
				}
				if after := beadLines(t, store); !slices.Equal(after, before) {
					t.Errorf("the refused command changed the store:\n got %s\nwant %s", strings.Join(after, "\n     "), strings.Join(before, "\n     "))
				}
			})
		}
	}
}

// TestConvergence_BurntWispKeepsItsClosedSteps is a loop that ends while the
// wisp of its next iteration is ready. That wisp is deleted with its open
// steps. A step of it that somebody has closed stays.
func TestConvergence_BurntWispKeepsItsClosedSteps(t *testing.T) {
	ownConditionHome(t)
	loop, wisp := dueConvergenceLoop(t, "gc-loop", "3", convergence.GateModeCondition)
	loop.Metadata[convergence.FieldPendingNextWisp] = "gc-next"
	under := func(id, status, parent string) beads.Bead {
		b := makeGCBeadWithMetadata(id, time.Now(), status, "task", nil)
		b.ParentID = parent
		return b
	}
	next := under("gc-next", "open", loop.ID)
	next.Metadata = map[string]string{"idempotency_key": convergence.IdempotencyKey(loop.ID, 2)}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		loop, wisp, next, under("gc-next-open", "open", next.ID), under("gc-next-closed", "closed", next.ID),
	}, nil)
	cr, _ := setupConvergenceRuntime(t)
	useConvergenceStore(t, cr, store)
	checkConditionHome(t)

	cr.convergenceTick(t.Context())
	if got, want := judgedAs(t, store, loop.ID), "closed "+convergence.TerminalApproved; got != want {
		t.Fatalf("the tick left the loop %q, want %q", got, want)
	}
	var left []string
	for _, id := range []string{wisp.ID, next.ID, "gc-next-open", "gc-next-closed"} {
		if _, err := store.Get(id); err == nil {
			left = append(left, id)
		}
	}
	if want := []string{wisp.ID, "gc-next-closed"}; !slices.Equal(left, want) {
		t.Errorf("the ended loop left %v, want %v", left, want)
	}
}

// bdStandIn answers, from rows in memory, the bd commands that judging a loop on
// a bd store takes. Its list leaves out what bd list does without --all: closed
// and pinned rows, and rows in a custom status of the category done (here
// "shipped") or frozen (here "parked").
type bdStandIn struct {
	mu       sync.Mutex
	rows     []bdStandInRow
	calls    []string // the arguments of each command, in order
	listings []string // those of each listing, without --readonly
	deleted  []string // the ids deleted, in order

	failUpdates bool // from then on every update fails
	revisions   bool // it knows --if-revision and gives each row added since a revision

	afterShow func(row *bdStandInRow)                           // is called when a row has been shown
	onUpdate  func(row *bdStandInRow, write func() error) error // stands in for write, which is an update of a row
}

type bdStandInRow struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Status    string            `json:"status"`
	Type      string            `json:"issue_type"`
	Parent    string            `json:"parent,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	Metadata  map[string]string `json:"metadata"`
	IsBlocked bool              `json:"is_blocked"`

	Assignee   string     `json:"assignee,omitempty"`
	Pinned     bool       `json:"pinned,omitempty"`
	DeferUntil *time.Time `json:"defer_until,omitempty"`
	Revision   int64      `json:"revision,omitempty"`
	Notes      string     `json:"notes,omitempty"`

	hidden bool // by a directory label: only a command that names the row finds it
}

// bdGuardRefused is how bd ends when --if-status or --if-assignee does not hold.
type bdGuardRefused struct{}

func (bdGuardRefused) Error() string { return "exit status 13" }
func (bdGuardRefused) ExitCode() int { return 13 }

func (bd *bdStandIn) add(b beads.Bead) {
	row := bdStandInRow{
		ID: b.ID, Title: b.Title, Status: b.Status, Type: b.Type, Parent: b.ParentID, CreatedAt: b.CreatedAt,
		Metadata: b.Metadata, Assignee: b.Assignee, DeferUntil: b.DeferUntil,
	}
	if bd.revisions {
		row.Revision = 1
	}
	bd.rows = append(bd.rows, row)
}

// row returns the row of id, or nil if there is none.
func (bd *bdStandIn) row(id string) *bdStandInRow {
	at := slices.IndexFunc(bd.rows, func(r bdStandInRow) bool { return r.ID == id })
	if at < 0 {
		return nil
	}
	return &bd.rows[at]
}

// wakeDeferred is what bd does first when it is asked for ready work: a deferred
// row whose date has come is open from then on, and has no date.
func (bd *bdStandIn) wakeDeferred() {
	bd.mu.Lock()
	defer bd.mu.Unlock()
	for i := range bd.rows {
		if row := &bd.rows[i]; row.Status == "deferred" && row.DeferUntil != nil && !row.DeferUntil.After(time.Now()) {
			row.Status, row.DeferUntil = "open", nil
		}
	}
}

// write applies the flags of bd update to row, all of them or, if a guard among
// them does not hold, none. A status other than "pinned" takes the pin off.
func (bd *bdStandIn) write(row *bdStandInRow, flags []string) error {
	next := *row
	next.Metadata = maps.Clone(row.Metadata)
	for i := 0; i+1 < len(flags); i += 2 {
		switch flag, value := flags[i], flags[i+1]; flag {
		case "--if-revision":
			if value != strconv.FormatInt(row.Revision, 10) {
				return errors.New(`{"code":"precondition_failed"}`)
			}
		case "--if-status":
			if value != row.Status {
				return bdGuardRefused{}
			}
		case "--if-assignee":
			if value != row.Assignee {
				return bdGuardRefused{}
			}
		case "--status":
			next.Status, next.Pinned = value, row.Pinned && value == "pinned"
		case "--assignee":
			next.Assignee = value
		case "--type":
			next.Type = value
		case "--set-metadata":
			key, value, _ := strings.Cut(value, "=")
			next.Metadata[key] = value
		case "--unset-metadata":
			delete(next.Metadata, value)
		case "--append-notes":
			next.Notes += value
		default:
			return fmt.Errorf("the stand-in does not know bd update %s", flag)
		}
	}
	if bd.revisions {
		next.Revision++
	}
	*row = next
	return nil
}

func (bd *bdStandIn) run(_, _ string, args ...string) ([]byte, error) {
	bd.mu.Lock()
	defer bd.mu.Unlock()
	bd.calls = append(bd.calls, strings.Join(args, " "))
	args = slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == "--readonly" })
	verb, id := args[0], args[len(args)-1]
	if id == "--help" {
		if bd.revisions {
			return []byte("--if-revision"), nil
		}
		return nil, nil
	}
	at := slices.IndexFunc(bd.rows, func(r bdStandInRow) bool { return r.ID == id })
	switch verb {
	case "list":
		bd.listings = append(bd.listings, strings.Join(args, " "))
		return json.Marshal(bd.list(args))
	case "query": // for ephemeral rows, of which there are none
		bd.listings = append(bd.listings, strings.Join(args, " "))
		return []byte("[]"), nil
	case "show", "delete", "close":
		if at < 0 {
			return nil, fmt.Errorf("no issue found matching %q", id)
		}
		row := bd.rows[at]
		switch verb {
		case "show":
			if bd.afterShow != nil {
				bd.afterShow(&bd.rows[at])
			}
		case "delete":
			bd.deleted = append(bd.deleted, id)
			bd.rows = slices.Delete(bd.rows, at, at+1)
		case "close":
			bd.rows[at].Status = "closed"
		}
		return json.Marshal([]bdStandInRow{row})
	case "update": // --json ID FLAG VALUE ...
		if bd.failUpdates {
			return nil, errors.New("injected update failure")
		}
		row := bd.row(args[2])
		if row == nil {
			return nil, fmt.Errorf("no issue found matching %q", args[2])
		}
		write := func() error { return bd.write(row, args[3:]) }
		if onUpdate := bd.onUpdate; onUpdate != nil {
			inner := write
			write = func() error { return onUpdate(row, inner) }
		}
		if err := write(); err != nil {
			return nil, err
		}
		return json.Marshal([]bdStandInRow{*row})
	default:
		return nil, fmt.Errorf("the stand-in does not know bd %s", strings.Join(args, " "))
	}
}

func (bd *bdStandIn) list(args []string) []bdStandInRow {
	found := []bdStandInRow{}
	for _, row := range bd.rows {
		matches := !row.hidden && (slices.Contains(args, "--all") || !slices.Contains([]string{"closed", "pinned", "shipped", "parked"}, row.Status))
		for i, arg := range args {
			switch name, value, _ := strings.Cut(arg, "="); name {
			case "--parent":
				matches = matches && row.Parent == args[i+1]
			case "--type":
				matches = matches && row.Type == value
			case "--status":
				matches = matches && row.Status == value
			}
		}
		if matches {
			found = append(found, row)
		}
	}
	return found
}

// TestConvergence_BurntWispKeepsWhatBdLeavesOut is that end of a loop on a bd
// store. The wisp is deleted with the steps that bd list shows by default. A
// pinned step stays, as does one in a custom status that bd leaves out, with all
// that lies below them. gc cannot tell either from an open step once it has read
// it, so the deletion rests on listings without --all. The count of the loop's
// iterations takes in the closed ones: the loop's stored number shows it, where
// the listing does not, because the read of the durations asks for them too.
func TestConvergence_BurntWispKeepsWhatBdLeavesOut(t *testing.T) {
	ownConditionHome(t)
	loop, wisp := dueConvergenceLoop(t, "gc-loop", "3", convergence.GateModeCondition)
	loop.Metadata[convergence.FieldPendingNextWisp] = "gc-next"
	loop.Metadata[convergence.FieldIteration] = "0"
	bd := &bdStandIn{}
	bd.add(loop)
	bd.add(wisp)
	for _, row := range []struct{ id, status, parent string }{
		{"gc-next", "open", loop.ID},
		{"gc-next-open", "open", "gc-next"},
		{"gc-next-open-pinned", "pinned", "gc-next-open"},
		{"gc-next-pinned", "pinned", "gc-next"},
		{"gc-next-pinned-open", "open", "gc-next-pinned"},
		{"gc-next-shipped", "shipped", "gc-next"},
		{"gc-next-parked", "parked", "gc-next"},
		{"gc-next-closed", "closed", "gc-next"},
	} {
		b := makeGCBeadWithMetadata(row.id, loop.CreatedAt, row.status, "task", map[string]string{})
		b.ParentID = row.parent
		if row.id == "gc-next" {
			b.Metadata["idempotency_key"] = convergence.IdempotencyKey(loop.ID, 2)
		}
		bd.add(b)
	}
	cr, _ := setupConvergenceRuntime(t)
	cached := beads.NewCachingStoreForTest(beads.NewBdStore(t.TempDir(), bd.run), nil)
	if err := cached.Prime(t.Context()); err != nil {
		t.Fatalf("priming the cache: %v", err)
	}
	store := wrapStoreWithBeadPolicies(cached, cr.cfg)
	useConvergenceStore(t, cr, store)
	checkConditionHome(t)

	cr.convergenceTick(t.Context())
	if got, want := judgedAs(t, store, loop.ID), "closed "+convergence.TerminalApproved; got != want {
		t.Fatalf("the tick left the loop %q, want %q", got, want)
	}
	bd.mu.Lock()
	defer bd.mu.Unlock()
	if want := []string{"gc-next-open", "gc-next"}; !slices.Equal(bd.deleted, want) {
		t.Errorf("the ended loop deleted %v, want %v", bd.deleted, want)
	}
	var below []string
	for _, listing := range bd.listings {
		if strings.Contains(listing, "gc-next") {
			below = append(below, listing)
		}
	}
	var want []string
	for _, id := range []string{"gc-next", "gc-next-open"} {
		want = append(want, "list --json --include-infra --include-gates --include-templates --limit 0 --parent "+id,
			"query --json ephemeral=true AND parent="+id+" --limit 0")
	}
	if !slices.Equal(below, want) {
		t.Errorf("the deletion rests on the listings\n     %s\nwant %s", strings.Join(below, "\n     "), strings.Join(want, "\n     "))
	}
	if ended := bd.rows[slices.IndexFunc(bd.rows, func(r bdStandInRow) bool { return r.ID == loop.ID })]; ended.Metadata[convergence.FieldIteration] != "1" {
		t.Errorf("the ended loop counts %q iterations, want 1: its closed wisp; all listings:\n%s", ended.Metadata[convergence.FieldIteration], strings.Join(bd.listings, "\n"))
	}
}

// failOnceStore fails the first write of one metadata field.
type failOnceStore struct {
	beads.Store
	field  string
	failed bool
}

func (s *failOnceStore) SetMetadata(id, key, value string) error {
	if key == s.field && !s.failed {
		s.failed = true
		return errors.New("injected write failure")
	}
	return s.Store.SetMetadata(id, key, value)
}

// TestConvergence_RecoveryKeepsThePendingSuccessor is a loop whose active wisp is
// gone, in a graph store of its own. No mark says which iteration was processed
// last, so gc goes by the highest closed wisp it finds. A wisp of the iteration
// after that one is pending: the listings of such a store leave it out, because
// it is ephemeral, and the loop names it. Where the loop ends, or waits for a
// person, that wisp stays as it was, but on hold, so that nobody can claim it.
// Where the loop goes on, it is its next wisp. It is deleted as ever where the
// loop's active wisp is there.
func TestConvergence_RecoveryKeepsThePendingSuccessor(t *testing.T) {
	const (
		gone, next = "gcg-gone", "gcg-next"
		byStop     = "approved, by a stop command" // which repairs no active wisp
	)
	reconcile := func(t *testing.T, cr *CityRuntime) { cr.convergenceStartupReconcile(t.Context()) }
	outcome := func(outcome string, more ...string) map[string]string {
		state := map[string]string{convergence.FieldActiveWisp: gone, convergence.FieldGateOutcome: outcome}
		for i := 0; i < len(more); i += 2 {
			state[more[i]] = more[i+1]
		}
		return state
	}
	for _, tc := range []struct {
		name      string
		state     map[string]string // of the loop, beside what they all have
		failWrite string            // the first write of this field fails
		act       func(t *testing.T, cr *CityRuntime)
		want      string // the loop's status, state and the reason it ended for
		wantNext  string // what became of the pending wisp
	}{
		{"approved", outcome(convergence.GatePass), "", reconcile, "closed terminated approved", "kept"},
		{"approved, in a tick", outcome(convergence.GatePass), "", func(t *testing.T, cr *CityRuntime) {
			if err := hqScope(t, cr).adapter.populateIndex(); err != nil {
				t.Fatalf("populateIndex: %v", err)
			}
			cr.convergenceTick(t.Context())
		}, "closed terminated approved", "kept"},
		{byStop, outcome(convergence.GatePass), "", func(t *testing.T, cr *CityRuntime) {
			if reply := sendAndReceive(t, cr, convergenceRequest{Command: "stop", BeadID: "gcg-loop", User: "someone"}); reply.Error != "" {
				t.Errorf("the stop command answered %q", reply.Error)
			}
		}, "closed terminated approved", "kept"},
		{"approved, in the second try", outcome(convergence.GatePass), convergence.FieldTerminalReason, func(t *testing.T, cr *CityRuntime) {
			reconcile(t, cr)
			reconcile(t, cr)
		}, "closed terminated approved", "kept"},
		{"no iteration left", outcome(convergence.GateFail, convergence.FieldMaxIterations, "1"), "", reconcile, "closed terminated no_convergence", "kept"},
		{
			"waits for a person", outcome(convergence.GateTimeout, convergence.FieldGateTimeoutAction, convergence.TimeoutActionManual),
			"", reconcile, "in_progress waiting_manual", "kept",
		},
		{"goes on", outcome(convergence.GateFail), "", reconcile, "in_progress active", "active"},
		{
			"approved, active wisp there", outcome(convergence.GatePass, convergence.FieldActiveWisp, "gcg-loop-wisp"),
			"", reconcile, "closed terminated approved", "deleted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph := openSessionPurgeSQLiteStore(t)
			loop, wisp := dueConvergenceLoop(t, "gcg-loop", "3", convergence.GateModeCondition)
			loop.Status = "in_progress"
			loop.Metadata[convergence.FieldGateOutcomeWisp] = wisp.ID
			loop.Metadata[convergence.FieldPendingNextWisp] = next
			maps.Copy(loop.Metadata, tc.state)
			pending := makeGCBeadWithMetadata(next, time.Now(), "open", "task", map[string]string{
				"idempotency_key": convergence.IdempotencyKey(loop.ID, 2),
			})
			pending.ParentID, pending.Ephemeral, pending.Description = loop.ID, true, "a note that somebody left"
			for _, b := range []beads.Bead{loop, wisp, pending} {
				if _, err := graph.Create(b); err != nil {
					t.Fatalf("creating %s: %v", b.ID, err)
				}
			}
			before, err := graph.Get(next)
			if err != nil {
				t.Fatalf("reading the pending wisp: %v", err)
			}
			cr, _ := setupConvergenceRuntime(t)
			cr.convScopes[""] = cr.newConvergenceScope("", &failOnceStore{Store: graph, field: tc.failWrite}, cr.cityPath, []string{sharedTestFormulaDir}, true)

			tc.act(t, cr)

			ended, err := graph.Get(loop.ID)
			if err != nil {
				t.Fatalf("reading the loop: %v", err)
			}
			meta := ended.Metadata
			if got := strings.TrimSpace(ended.Status + " " + meta[convergence.FieldState] + " " + meta[convergence.FieldTerminalReason]); got != tc.want {
				t.Errorf("the loop is %q, want %q", got, tc.want)
			}
			if meta[convergence.FieldLastProcessedWisp] != wisp.ID {
				t.Errorf("the loop's last processed wisp is %q, want %q", meta[convergence.FieldLastProcessedWisp], wisp.ID)
			}
			if active := meta[convergence.FieldActiveWisp]; active == gone && tc.name != byStop {
				t.Errorf("the loop's active wisp is still the one that is gone")
			}
			after, err := graph.Get(next)
			switch tc.wantNext {
			case "kept":
				if err != nil || !reflect.DeepEqual(withoutHold(after), withoutHold(before)) {
					t.Errorf("the pending wisp is now %+v (%v), want it left as it was but for its hold: %+v", after, err, before)
				}
				if after.Status != "deferred" || after.Metadata[heldStatusKey] != "open" {
					t.Errorf("the pending wisp is %q with the mark %q, want it deferred with the mark \"open\"", after.Status, after.Metadata[heldStatusKey])
				}
				if claimable := claimableOf(t, graph, next); len(claimable) != 0 {
					t.Errorf("of the pending wisp, a worker finds %v, want nothing", claimable)
				}
			case "active":
				if err != nil || after.Status != "open" || meta[convergence.FieldActiveWisp] != next {
					t.Errorf("the pending wisp is now %+v (%v) and the active one %q, want it open and active", after, err, meta[convergence.FieldActiveWisp])
				}
			case "deleted":
				if !errors.Is(err, beads.ErrNotFound) {
					t.Errorf("the pending wisp is still there: %+v (%v)", after, err)
				}
			}
			if _, err := graph.Get(wisp.ID); err != nil {
				t.Errorf("the closed wisp: %v", err)
			}
		})
	}
}

// heldStatusKey is the mark on a held row: the status to give back to it.
const heldStatusKey = "convergence.held_status"

// beforeActivationKey is where a row that has been given back keeps what each field
// written then had before.
const beforeActivationKey = "convergence.before_activation"

// givenBack is what a row in that status keeps of a hold that has ended, as a JSON
// object. more is what it keeps beside that.
func givenBack(status string, more ...string) string {
	text := `"convergence.held_status":"` + status + `"`
	for _, field := range more {
		text += "," + field
	}
	return "{" + text + `,"status":"deferred"}`
}

// withoutHold returns b without what the hold of a kept wisp writes: its status,
// the mark, and the time and revision of the write.
func withoutHold(b beads.Bead) beads.Bead {
	b.Status, b.UpdatedAt, b.Revision = "", time.Time{}, 0
	b.Metadata = maps.Clone(b.Metadata)
	delete(b.Metadata, heldStatusKey)
	return b
}

// claimableOf returns which of ids the store offers as ready work, in either tier,
// and which a worker gets by asking for them. The latter are claimed from then on.
func claimableOf(t *testing.T, store *beads.SQLiteStore, ids ...string) []string {
	t.Helper()
	ready, err := store.Ready(beads.ReadyQuery{TierMode: beads.TierBoth})
	if err != nil {
		t.Fatalf("reading the ready work: %v", err)
	}
	var claimable []string
	for _, id := range ids {
		if slices.ContainsFunc(ready, func(b beads.Bead) bool { return b.ID == id }) {
			claimable = append(claimable, id+" is ready")
		}
		if _, ok, err := store.Claim(id, "some-worker"); err != nil {
			t.Fatalf("claiming %s: %v", id, err)
		} else if ok {
			claimable = append(claimable, id+" was claimed")
		}
	}
	return claimable
}

// vaporFormulas is a folder with vapor-flow, a formula that makes a single graph
// bead, so that it can be poured in a graph store of its own.
func vaporFormulas(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	text := "formula = \"vapor-flow\"\nversion = 1\nphase = \"vapor\"\n\n[[steps]]\nid = \"work\"\ntitle = \"Work\"\n"
	if err := os.WriteFile(filepath.Join(dir, "vapor-flow.toml"), []byte(text), 0o644); err != nil {
		t.Fatalf("writing the formula: %v", err)
	}
	return dir
}

// keptSuccessorCity is a city whose convergence loop, gcg-loop, has lost its
// active wisp, as in TestConvergence_RecoveryKeepsThePendingSuccessor. The loop
// names next as its pending wisp. state is what it holds beside that.
func keptSuccessorCity(t *testing.T, state map[string]string, next beads.Bead, steps ...beads.Bead) (*CityRuntime, *beads.SQLiteStore) {
	t.Helper()
	ownConditionHome(t)
	graph := openSessionPurgeSQLiteStore(t)
	next.Ephemeral = true
	for _, b := range keptSuccessorRows(t, state, next, steps...) {
		if _, err := graph.Create(b); err != nil {
			t.Fatalf("creating %s: %v", b.ID, err)
		}
	}
	cr, _ := setupConvergenceRuntime(t)
	cr.convScopes[""] = cr.newConvergenceScope("", graph, cr.cityPath, []string{vaporFormulas(t)}, true)
	checkConditionHome(t)
	return cr, graph
}

// keptSuccessorOnBd is such a city on bd, behind gc's cache. A directory label
// hides the pending wisp from the listings of bd, but not what lies below it.
func keptSuccessorOnBd(t *testing.T, bd *bdStandIn, state map[string]string, next beads.Bead, steps ...beads.Bead) *CityRuntime {
	t.Helper()
	ownConditionHome(t)
	for _, b := range keptSuccessorRows(t, state, next, steps...) {
		bd.add(b)
	}
	bd.row(next.ID).hidden = true
	cached := beads.NewCachingStoreForTest(beads.NewBdStore(t.TempDir(), bd.run), nil)
	if err := cached.Prime(t.Context()); err != nil {
		t.Fatalf("priming the cache: %v", err)
	}
	cr, _ := setupConvergenceRuntime(t)
	cr.convScopes[""] = cr.newConvergenceScope("", wrapStoreWithBeadPolicies(cached, cr.cfg), cr.cityPath, []string{vaporFormulas(t)}, false)
	checkConditionHome(t)
	return cr
}

// keptSuccessorRows returns the rows of either city: the loop, its closed wisp, the
// pending one and what lies below that.
func keptSuccessorRows(t *testing.T, state map[string]string, next beads.Bead, steps ...beads.Bead) []beads.Bead {
	t.Helper()
	loop, wisp := dueConvergenceLoop(t, "gcg-loop", "3", convergence.GateModeCondition)
	loop.Status = "in_progress"
	maps.Copy(loop.Metadata, map[string]string{
		convergence.FieldActiveWisp:      "gcg-gone",
		convergence.FieldFormula:         "vapor-flow",
		convergence.FieldGateOutcomeWisp: wisp.ID,
		convergence.FieldPendingNextWisp: next.ID,
	})
	maps.Copy(loop.Metadata, state)
	next.ParentID = loop.ID
	return append([]beads.Bead{loop, wisp, next}, steps...)
}

// keptSuccessor is the wisp of gcg-loop's second iteration, as an open task.
func keptSuccessor() beads.Bead {
	return makeGCBeadWithMetadata("gcg-next", time.Now(), "open", "task", map[string]string{
		beadmeta.KindMetadataKey: beadmeta.KindWisp,
		"idempotency_key":        convergence.IdempotencyKey("gcg-loop", 2),
	})
}

// waitsForAPerson is a first iteration after which the loop waits for a person.
func waitsForAPerson() map[string]string {
	return map[string]string{
		convergence.FieldGateOutcome:       convergence.GateTimeout,
		convergence.FieldGateTimeoutAction: convergence.TimeoutActionManual,
	}
}

// waitsForATrigger is one after which it waits for its trigger, which then fires.
func waitsForATrigger(t *testing.T) map[string]string {
	t.Helper()
	condition := filepath.Join(t.TempDir(), "trigger.sh")
	if err := os.WriteFile(condition, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("writing the trigger condition: %v", err)
	}
	return map[string]string{
		convergence.FieldGateOutcome:      convergence.GateFail,
		convergence.FieldTrigger:          convergence.TriggerEvent,
		convergence.FieldTriggerCondition: condition,
	}
}

// loopCommand returns the giving of one command about gcg-loop.
func loopCommand(command string) func(*testing.T, *CityRuntime) {
	return func(t *testing.T, cr *CityRuntime) {
		t.Helper()
		if reply := sendAndReceive(t, cr, convergenceRequest{Command: command, BeadID: "gcg-loop", User: "someone"}); reply.Error != "" {
			t.Errorf("the %s command answered %q", command, reply.Error)
		}
	}
}

// loopTick is a tick, in which the trigger of a loop that waits for it is asked.
func loopTick(t *testing.T, cr *CityRuntime) { cr.convergenceTick(t.Context()) }

// TestConvergence_WaitingLoopGoesOnWithTheKeptSuccessor is a loop that waits after
// such a recovery and names the pending wisp it kept. When a person has it
// iterate, or its trigger fires, it goes on with that wisp. No listing shows the
// wisp, but it is the only one of the second iteration.
func TestConvergence_WaitingLoopGoesOnWithTheKeptSuccessor(t *testing.T) {
	const next = "gcg-next"
	for _, tc := range []struct {
		name  string
		state map[string]string
		waits string
		goOn  func(*testing.T, *CityRuntime)
	}{
		{"iterate", waitsForAPerson(), convergence.StateWaitingManual, loopCommand("iterate")},
		{"trigger", waitsForATrigger(t), convergence.StateWaitingTrigger, loopTick},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, graph := keptSuccessorCity(t, tc.state, keptSuccessor())
			loop := func() map[string]string {
				b, err := graph.Get("gcg-loop")
				if err != nil {
					t.Fatalf("reading the loop: %v", err)
				}
				return b.Metadata
			}
			cr.convergenceStartupReconcile(t.Context())
			if got := loop(); got[convergence.FieldState] != tc.waits || got[convergence.FieldPendingNextWisp] != next {
				t.Fatalf("the loop is %q and names %q as pending, want %q and %q", got[convergence.FieldState], got[convergence.FieldPendingNextWisp], tc.waits, next)
			}

			tc.goOn(t, cr)

			wisps, err := graph.List(beads.ListQuery{ParentID: "gcg-loop", IncludeClosed: true, TierMode: beads.TierBoth})
			if err != nil {
				t.Fatalf("listing the loop's wisps: %v", err)
			}
			var second []string
			for _, b := range wisps {
				if b.Metadata["idempotency_key"] == convergence.IdempotencyKey("gcg-loop", 2) {
					second = append(second, b.ID+" "+b.Status)
				}
			}
			if want := []string{next + " open"}; !slices.Equal(second, want) {
				t.Errorf("the wisps of the second iteration are %v, want %v", second, want)
			}
			got := loop()
			if got[convergence.FieldState] != convergence.StateActive || got[convergence.FieldActiveWisp] != next || got[convergence.FieldPendingNextWisp] != "" {
				t.Errorf("the loop is %q with the active wisp %q and the pending one %q, want it active with %q and none",
					got[convergence.FieldState], got[convergence.FieldActiveWisp], got[convergence.FieldPendingNextWisp], next)
			}
			if got, want := claimableOf(t, graph, next), []string{next + " is ready", next + " was claimed"}; !slices.Equal(got, want) {
				t.Errorf("of the wisp that the loop goes on with, a worker finds %v, want %v", got, want)
			}
		})
	}
}

// TestConvergence_LoopGoesOnPastTheKeptSuccessor is such a loop once the kept wisp
// is done. The loop waits again and goes on once more, with or without a restart
// of the city between. That is the third iteration, not the second one again, and
// gc judges it when it is done.
func TestConvergence_LoopGoesOnPastTheKeptSuccessor(t *testing.T) {
	failing := filepath.Join(t.TempDir(), "gate.sh")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("writing the gate condition: %v", err)
	}
	byHand := waitsForAPerson()
	byHand[convergence.FieldGateMode] = convergence.GateModeManual
	byTrigger := waitsForATrigger(t)
	byTrigger[convergence.FieldGateCondition] = failing
	for _, tc := range []struct {
		name  string
		state map[string]string
		waits string
		goOn  func(*testing.T, *CityRuntime)
	}{
		{"iterate", byHand, convergence.StateWaitingManual, loopCommand("iterate")},
		{"trigger", byTrigger, convergence.StateWaitingTrigger, loopTick},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", tc.name, restart), func(t *testing.T) {
				cr, graph := keptSuccessorCity(t, tc.state, keptSuccessor())
				loop := func() map[string]string {
					b, err := graph.Get("gcg-loop")
					if err != nil {
						t.Fatalf("reading the loop: %v", err)
					}
					return b.Metadata
				}
				finish := func(id string) {
					if err := graph.Close(id); err != nil {
						t.Fatalf("closing %s: %v", id, err)
					}
					cr.convergenceTick(t.Context())
					if got := loop()[convergence.FieldLastProcessedWisp]; got != id {
						t.Errorf("the loop's last processed wisp is %q, want %q, which is done", got, id)
					}
				}
				cr.convergenceStartupReconcile(t.Context())
				tc.goOn(t, cr)
				finish("gcg-next")
				if got := loop()[convergence.FieldState]; got != tc.waits {
					t.Fatalf("after the second iteration the loop is %q, want %q", got, tc.waits)
				}
				if restart {
					cr.convergenceStartupReconcile(t.Context())
				}

				tc.goOn(t, cr)
				third := loop()[convergence.FieldActiveWisp]
				wisp, err := graph.Get(third)
				if err != nil {
					t.Fatalf("reading the active wisp: %v", err)
				}
				if got, want := wisp.Metadata["idempotency_key"], convergence.IdempotencyKey("gcg-loop", 3); got != want {
					t.Errorf("the loop went on with the wisp %q, want %q", got, want)
				}
				finish(third)
			})
		}
	}
}

// TestConvergence_KeptSuccessorIsOnHold is a pending wisp that a recovery keeps,
// with rows below it. While the loop waits, and once it has ended, a worker finds
// none of the open ones. When the loop goes on with the wisp, each row has the
// status back that it had.
func TestConvergence_KeptSuccessorIsOnHold(t *testing.T) {
	step := func(id, parent, status, assignee string, ephemeral bool) beads.Bead {
		b := makeGCBeadWithMetadata(id, time.Now(), status, "task", map[string]string{"note": "of " + id})
		b.ParentID, b.Assignee, b.Ephemeral = parent, assignee, ephemeral
		b.Description, b.Labels = "what "+id+" is for", []string{"kept"}
		return b
	}
	steps := []beads.Bead{
		step("gcg-open", "gcg-next", "open", "", false),
		step("gcg-open-below", "gcg-open", "open", "", true),
		step("gcg-closed", "gcg-next", "closed", "", false),
		step("gcg-closed-below", "gcg-closed", "open", "", true),
		step("gcg-assigned", "gcg-next", "open", "some-worker", false),
		step("gcg-unowned", "gcg-next", "in_progress", "", false),
		step("gcg-deferred", "gcg-next", "deferred", "", false),
		step("gcg-taken", "gcg-next", "in_progress", "another-worker", false),
	}
	ids := []string{"gcg-next"}
	for _, b := range steps {
		ids = append(ids, b.ID)
	}
	held := []string{"gcg-next", "gcg-open", "gcg-open-below", "gcg-closed-below", "gcg-assigned", "gcg-unowned"}

	// The wisp as gc pours it ahead of a gate's answer, its assignment put off.
	pours := beads.NewMemStore()
	pouredID, err := newConvergenceStoreAdapter(pours, []string{vaporFormulas(t)}, true).
		PourSpeculativeWisp("gcg-loop", "vapor-flow", convergence.IdempotencyKey("gcg-loop", 2), nil, "")
	if err != nil {
		t.Fatalf("pouring the speculative wisp: %v", err)
	}
	speculative, err := pours.Get(pouredID)
	if err != nil {
		t.Fatalf("reading the speculative wisp: %v", err)
	}
	if speculative.Type != "gate" || speculative.Metadata[molecule.DeferredTypeMetadataKey] != "task" {
		t.Fatalf("the speculative wisp is a %q put off as a %q, want a gate put off as a task", speculative.Type, speculative.Metadata[molecule.DeferredTypeMetadataKey])
	}
	speculative.ID = "gcg-next"
	putOff := keptSuccessor()
	putOff.Status = "deferred" // by somebody, before gc held anything

	approved := map[string]string{convergence.FieldGateOutcome: convergence.GatePass}
	for _, tc := range []struct {
		name  string
		next  beads.Bead
		state map[string]string
		ends  func(*testing.T, *CityRuntime) // ends the waiting loop, nil if nothing does
		goOn  func(*testing.T, *CityRuntime) // has it go on with the wisp, nil if nothing does
	}{
		{"task, the loop is approved", keptSuccessor(), approved, nil, nil},
		{"task, the loop waits and is approved", keptSuccessor(), waitsForAPerson(), loopCommand("approve"), nil},
		{"task, the loop waits and is stopped", keptSuccessor(), waitsForAPerson(), loopCommand("stop"), nil},
		{"task, the loop waits and iterates", keptSuccessor(), waitsForAPerson(), nil, loopCommand("iterate")},
		{"task, the loop waits and its trigger fires", keptSuccessor(), waitsForATrigger(t), nil, loopTick},
		{"speculative task, the loop is approved", speculative, approved, nil, nil},
		{"speculative task, the loop waits and iterates", speculative, waitsForAPerson(), nil, loopCommand("iterate")},
		{"deferred task, the loop waits and iterates", putOff, waitsForAPerson(), nil, loopCommand("iterate")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr, graph := keptSuccessorCity(t, tc.state, tc.next, steps...)
			read := func() map[string]beads.Bead {
				rows := make(map[string]beads.Bead)
				for _, id := range ids {
					b, err := graph.Get(id)
					if err != nil {
						t.Fatalf("reading %s: %v", id, err)
					}
					rows[id] = b
				}
				return rows
			}
			before := read()

			cr.convergenceStartupReconcile(t.Context())
			if tc.ends != nil {
				tc.ends(t, cr)
			}
			for id, b := range read() {
				want := before[id]
				status, mark := want.Status, ""
				if slices.Contains(held, id) && status != "deferred" {
					status, mark = "deferred", want.Status
				}
				if b.Status != status || b.Metadata[heldStatusKey] != mark {
					t.Errorf("the kept %s is %q with the mark %q, want %q and %q", id, b.Status, b.Metadata[heldStatusKey], status, mark)
				}
				if !reflect.DeepEqual(withoutHold(b), withoutHold(want)) {
					t.Errorf("the kept %s is now %+v, want it left as it was but for its hold: %+v", id, b, want)
				}
			}
			if claimable := claimableOf(t, graph, ids...); len(claimable) != 0 {
				t.Errorf("of the kept wisp, a worker finds %v, want nothing", claimable)
			}
			if tc.goOn == nil {
				return
			}

			tc.goOn(t, cr)
			for id, b := range read() {
				want, wantKept := before[id], ""
				if b.Status != want.Status || b.Metadata[heldStatusKey] != "" {
					t.Errorf("%s is %q again with the mark %q, want %q and none", id, b.Status, b.Metadata[heldStatusKey], want.Status)
				}
				if slices.Contains(held, id) && want.Status != "deferred" {
					wantKept = givenBack(want.Status)
				}
				if want.Type == "gate" {
					want.Type = "task" // it is no longer put off
					wantKept = givenBack(want.Status, `"issue_type":"gate"`)
				}
				if kept := b.Metadata[beforeActivationKey]; kept != wantKept {
					t.Errorf("%s keeps %q of before, want %q", id, kept, wantKept)
				}
				delete(b.Metadata, beforeActivationKey)
				if !reflect.DeepEqual(withoutHold(b), withoutHold(want)) {
					t.Errorf("%s is now %+v, want it as it was: %+v", id, b, want)
				}
			}
			var want []string
			if tc.next.Status == "open" {
				want = []string{"gcg-next is ready", "gcg-next was claimed"}
			}
			if got := claimableOf(t, graph, "gcg-next"); !slices.Equal(got, want) {
				t.Errorf("of the wisp that the loop goes on with, a worker finds %v, want %v", got, want)
			}
		})
	}
}

// TestConvergence_KeptSuccessorKeepsWhatOnlyBdKnows is a kept wisp on bd with rows
// below it that gc reads as open ones, though bd has more to say of them: another
// status, a pin, or a date until which they are deferred. The hold does not write
// to them. They are what they were while the loop waits, after a person has it go
// on, and after it has ended.
func TestConvergence_KeptSuccessorKeepsWhatOnlyBdKnows(t *testing.T) {
	soon, past := time.Now().Add(time.Hour).UTC(), time.Now().Add(-time.Hour).UTC()
	step := func(id, status string, deferUntil *time.Time) beads.Bead {
		b := makeGCBeadWithMetadata(id, time.Now().UTC(), status, "task", map[string]string{"note": "of " + id})
		b.ParentID, b.DeferUntil = "gcg-next", deferUntil
		return b
	}
	steps := []beads.Bead{
		step("gcg-open", "open", nil),
		step("gcg-unowned", "in_progress", nil),
		step("gcg-blocked", "blocked", nil),
		step("gcg-hooked", "hooked", nil),
		step("gcg-pinned", "pinned", nil),
		step("gcg-open-pinned", "open", nil),
		step("gcg-custom", "in-review", nil),
		step("gcg-deferred", "deferred", nil),
		step("gcg-deferred-to-a-date", "deferred", &soon),
		step("gcg-open-with-a-date", "open", &past),
	}
	held := []string{"gcg-next", "gcg-open", "gcg-unowned"}
	for _, revisions := range []bool{true, false} {
		for _, command := range []string{"iterate", "approve"} {
			t.Run(fmt.Sprintf("%s/revisions=%t", command, revisions), func(t *testing.T) {
				bd := &bdStandIn{revisions: revisions}
				cr := keptSuccessorOnBd(t, bd, waitsForAPerson(), keptSuccessor(), steps...)
				bd.row("gcg-pinned").Pinned = true
				bd.row("gcg-open-pinned").Pinned = true
				read := func() map[string]bdStandInRow {
					rows := make(map[string]bdStandInRow)
					for _, row := range bd.rows {
						if row.ID == "gcg-next" || row.Parent == "gcg-next" {
							row.Metadata = maps.Clone(row.Metadata)
							rows[row.ID] = row
						}
					}
					return rows
				}
				// withoutWrite is a held row without what the hold and its end write.
				withoutWrite := func(row bdStandInRow) bdStandInRow {
					row.Status, row.Revision = "", 0
					delete(row.Metadata, heldStatusKey)
					return row
				}
				before := read()
				check := func(when string, status func(before bdStandInRow) (status, mark, kept string)) {
					t.Helper()
					bd.wakeDeferred()
					after := read()
					for id, want := range before {
						got := after[id]
						if !slices.Contains(held, id) {
							if !reflect.DeepEqual(got, want) {
								t.Errorf("%s, %s is %+v, want it as it was: %+v", when, id, got, want)
							}
							continue
						}
						wantStatus, wantMark, wantKept := status(want)
						if got.Status != wantStatus || got.Metadata[heldStatusKey] != wantMark {
							t.Errorf("%s, %s is %q with the mark %q, want %q and %q", when, id, got.Status, got.Metadata[heldStatusKey], wantStatus, wantMark)
						}
						if kept := got.Metadata[beforeActivationKey]; kept != wantKept {
							t.Errorf("%s, %s keeps %q of before, want %q", when, id, kept, wantKept)
						}
						delete(got.Metadata, beforeActivationKey)
						if got, want := withoutWrite(got), withoutWrite(want); !reflect.DeepEqual(got, want) {
							t.Errorf("%s, %s is %+v, want it as it was but for its hold: %+v", when, id, got, want)
						}
					}
				}
				onHold := func(before bdStandInRow) (string, string, string) { return "deferred", before.Status, "" }

				cr.convergenceStartupReconcile(t.Context())
				if got := bd.row("gcg-loop").Metadata[convergence.FieldState]; got != convergence.StateWaitingManual {
					t.Fatalf("the loop is %q, want it to wait for a person", got)
				}
				check("while the loop waits", onHold)
				loopCommand(command)(t, cr)
				if command == "approve" {
					check("after the loop has ended", onHold)
					return
				}
				check("after the loop has gone on", func(before bdStandInRow) (string, string, string) {
					return before.Status, "", givenBack(before.Status)
				})
			})
		}
	}
}

// TestConvergence_GoingOnKeepsWhatSomebodyDecided is a kept wisp with a step whose
// worker, route and type gc withheld when it poured the wisp. While the loop waits,
// somebody gives that step a worker, a route, a type or a status of their own, from
// another process, so that gc's cache does not have it. When the loop goes on, that
// stays, and gc fills in only what is still withheld. A second activation, as after
// a crash, changes nothing.
func TestConvergence_GoingOnKeepsWhatSomebodyDecided(t *testing.T) {
	const step = "gcg-step"
	withheld := makeGCBeadWithMetadata(step, time.Now().UTC(), "open", "gate", map[string]string{
		molecule.DeferredAssigneeMetadataKey:          "first-worker",
		molecule.DeferredRoutedToMetadataKey:          "pool/first",
		molecule.DeferredExecutionRoutedToMetadataKey: "pool/first",
		molecule.DeferredTypeMetadataKey:              "task",
	})
	withheld.ParentID = "gcg-next"
	set := func(value string) *string { return &value }
	again := func(t *testing.T, cr *CityRuntime) {
		t.Helper()
		if err := hqScope(t, cr).adapter.ActivateWisp("gcg-next"); err != nil {
			t.Errorf("activating the wisp again: %v", err)
		}
	}
	outcome := func(status, issueType, assignee, route, executionRoute string) string {
		return fmt.Sprintf("status=%s type=%s assignee=%s route=%s execution-route=%s", status, issueType, assignee, route, executionRoute)
	}
	for _, tc := range []struct {
		name     string
		decided  beads.UpdateOpts
		want     string
		metadata bool // only a revision shows a change that comes at the last moment
	}{
		{"nothing", beads.UpdateOpts{}, outcome("open", "task", "first-worker", "pool/first", "pool/first"), false},
		{"another worker", beads.UpdateOpts{Assignee: set("second-worker")}, outcome("open", "task", "second-worker", "pool/first", "pool/first"), false},
		{
			"another worker, who has begun",
			beads.UpdateOpts{Assignee: set("second-worker"), Status: set("in_progress")},
			outcome("in_progress", "task", "second-worker", "pool/first", "pool/first"), false,
		},
		{
			"another route",
			beads.UpdateOpts{Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "pool/second"}},
			outcome("open", "task", "", "pool/second", ""), true,
		},
		{
			"another execution route",
			beads.UpdateOpts{Metadata: map[string]string{beadmeta.ExecutionRoutedToMetadataKey: "pool/second"}},
			outcome("open", "task", "first-worker", "pool/first", "pool/second"), true,
		},
		{"another type", beads.UpdateOpts{Type: set("bug")}, outcome("open", "bug", "first-worker", "pool/first", "pool/first"), true},
		{"blocked", beads.UpdateOpts{Status: set("blocked")}, outcome("blocked", "task", "first-worker", "pool/first", "pool/first"), false},
		{"pinned", beads.UpdateOpts{Status: set("pinned")}, outcome("pinned", "task", "first-worker", "pool/first", "pool/first"), false},
	} {
		check := func(t *testing.T, status, issueType, assignee string, metadata map[string]string) {
			t.Helper()
			got := outcome(status, issueType, assignee, metadata[beadmeta.RoutedToMetadataKey], metadata[beadmeta.ExecutionRoutedToMetadataKey])
			if got != tc.want {
				t.Errorf("the step went on as\n     %s\nwant %s", got, tc.want)
			}
			if mark := metadata[heldStatusKey]; mark != "" {
				t.Errorf("the step still has the mark %q of the hold", mark)
			}
		}
		t.Run("graph store/"+tc.name, func(t *testing.T) {
			cr, graph := keptSuccessorCity(t, waitsForAPerson(), keptSuccessor(), withheld)
			cr.convergenceStartupReconcile(t.Context())
			if err := graph.Update(step, tc.decided); err != nil {
				t.Fatalf("deciding on the step: %v", err)
			}
			loopCommand("iterate")(t, cr)
			b, err := graph.Get(step)
			if err != nil {
				t.Fatalf("reading the step: %v", err)
			}
			check(t, b.Status, b.Type, b.Assignee, b.Metadata)
			again(t, cr)
			if after, err := graph.Get(step); err != nil || !reflect.DeepEqual(after, b) {
				t.Errorf("activated again, the step is %+v (%v), want it as it was: %+v", after, err, b)
			}
		})
		for _, revisions := range []bool{true, false} {
			for _, atOnce := range []bool{false, true} {
				if atOnce && tc.metadata && !revisions {
					continue
				}
				t.Run(fmt.Sprintf("bd/revisions=%t/just before gc writes=%t/%s", revisions, atOnce, tc.name), func(t *testing.T) {
					bd := &bdStandIn{revisions: revisions}
					cr := keptSuccessorOnBd(t, bd, waitsForAPerson(), keptSuccessor(), withheld)
					cr.convergenceStartupReconcile(t.Context())
					if got := bd.row(step).Status; got != "deferred" {
						t.Fatalf("while the loop waits the step is %q, want it on hold", got)
					}
					decide := func(row *bdStandInRow) {
						if row.ID == step && tc.name != "nothing" {
							var flags []string
							for flag, value := range map[string]*string{"--assignee": tc.decided.Assignee, "--status": tc.decided.Status, "--type": tc.decided.Type} {
								if value != nil {
									flags = append(flags, flag, *value)
								}
							}
							for key, value := range tc.decided.Metadata {
								flags = append(flags, "--set-metadata", key+"="+value)
							}
							if err := bd.write(row, flags); err != nil {
								t.Errorf("deciding on the step: %v", err)
							}
						}
					}
					if atOnce {
						bd.onUpdate = func(row *bdStandInRow, write func() error) error {
							if row.ID == step {
								decide(row)
								bd.onUpdate = nil
							}
							return write()
						}
					} else {
						decide(bd.row(step))
					}
					loopCommand("iterate")(t, cr)
					row := *bd.row(step)
					check(t, row.Status, row.Type, row.Assignee, row.Metadata)
					again(t, cr)
					if after := *bd.row(step); !reflect.DeepEqual(after, row) {
						t.Errorf("activated again, the step is %+v, want it as it was: %+v", after, row)
					}
				})
			}
		}
	}
}

// TestConvergence_GoingOnKeepsWhatLooksLikeTheHold is a kept wisp with such a step,
// and somebody decides on it just what gc had made of it for the time of the wait:
// puts it off without a date, takes its worker or a route off, or makes it a gate.
// The value alone does not tell that from what gc withholds. When the loop goes on,
// the step still has that value, or its metadata has a copy of it. Neither a second
// activation nor a second hold costs it the copy.
func TestConvergence_GoingOnKeepsWhatLooksLikeTheHold(t *testing.T) {
	const step, route, executionRoute = "gcg-step", beadmeta.RoutedToMetadataKey, beadmeta.ExecutionRoutedToMetadataKey
	set := func(value string) *string { return &value }
	show := func(value *string) string {
		if value == nil {
			return "nothing at all"
		}
		return strconv.Quote(*value)
	}
	for _, tc := range []struct {
		name   string
		wisp   string     // the status of the wisp before the recovery, open if none
		status string     // that of the step below it
		mark   string     // that the step had before the recovery
		edits  [][]string // the flags of each bd update during the wait, in order
		field  string
		want   *string // what somebody has decided field to be, nil for not there
		stands bool    // the step itself says so, so it is still that
		bdOnly bool    // gc bd update knows no such flag for a graph store
	}{
		{name: "put off again", edits: [][]string{{"--status", "deferred"}}, field: "status", want: set("deferred")},
		{
			name: "put off again, with a reason", edits: [][]string{{"--status", "deferred", "--append-notes", "awaiting review"}},
			field: "status", want: set("deferred"), bdOnly: true,
		},
		{
			name: "freed and put off again later", edits: [][]string{{"--status", "open"}, {"--status", "deferred"}},
			field: "status", want: set("deferred"),
		},
		{name: "put off before the recovery, with an old mark", status: "deferred", mark: "open", field: "status", want: set("deferred")},
		{
			name: "another worker, then none", edits: [][]string{{"--assignee", "second-worker"}, {"--assignee", ""}},
			field: "assignee", want: set(""),
		},
		{name: "no worker", edits: [][]string{{"--assignee", ""}}, field: "assignee", want: set("")},
		{
			name: "blocked, another worker, then none", status: "blocked",
			edits: [][]string{{"--assignee", "second-worker"}, {"--assignee", ""}}, field: "assignee", want: set(""),
		},
		{
			name: "blocked, then open with no worker", status: "blocked",
			edits: [][]string{{"--status", "open", "--assignee", ""}}, field: "assignee", want: set(""),
		},
		{
			name: "blocked, then open as a gate", status: "blocked",
			edits: [][]string{{"--status", "open", "--type", "gate"}}, field: "issue_type", want: set("gate"),
		},
		{
			name: "blocked, then open with no worker, in a wisp that was put off", wisp: "deferred", status: "blocked",
			edits: [][]string{{"--status", "open", "--assignee", ""}}, field: "assignee", want: set(""),
		},
		{name: "an empty route", edits: [][]string{{"--set-metadata", route + "="}}, field: route, want: set(""), stands: true},
		{
			name: "another route, then an empty one", edits: [][]string{{"--set-metadata", route + "=pool/second"}, {"--set-metadata", route + "="}},
			field: route, want: set(""), stands: true,
		},
		{
			name: "another route, then none", edits: [][]string{{"--set-metadata", route + "=pool/second"}, {"--unset-metadata", route}},
			field: route, bdOnly: true,
		},
		{name: "no route", edits: [][]string{{"--unset-metadata", route}}, field: route, bdOnly: true},
		{name: "an empty execution route", edits: [][]string{{"--set-metadata", executionRoute + "="}}, field: executionRoute, want: set(""), stands: true},
		{
			name:  "another execution route, then none",
			edits: [][]string{{"--set-metadata", executionRoute + "=pool/second"}, {"--unset-metadata", executionRoute}},
			field: executionRoute, bdOnly: true,
		},
		{name: "a gate", edits: [][]string{{"--type", "gate"}}, field: "issue_type", want: set("gate")},
		{name: "a bug, then a gate", edits: [][]string{{"--type", "bug"}, {"--type", "gate"}}, field: "issue_type", want: set("gate")},
	} {
		rows := func() (wisp, below beads.Bead) {
			wisp = keptSuccessor()
			wisp.Status = cmp.Or(tc.wisp, "open")
			below = withheldFrom(makeGCBeadWithMetadata(step, time.Now().UTC(), cmp.Or(tc.status, "open"), "gate", map[string]string{}))
			below.ParentID = wisp.ID
			if tc.mark != "" {
				below.Metadata[heldStatusKey] = tc.mark
			}
			return wisp, below
		}
		check := func(t *testing.T, when, status, issueType, assignee string, metadata map[string]string) {
			t.Helper()
			now := map[string]*string{"status": &status, "issue_type": &issueType, "assignee": &assignee}
			for key, value := range metadata {
				now[key] = &value
			}
			if reflect.DeepEqual(now[tc.field], tc.want) {
				return
			}
			var kept map[string]*string
			if text := metadata[beforeActivationKey]; text != "" {
				if err := json.Unmarshal([]byte(text), &kept); err != nil {
					t.Errorf("%s, the copy %q: %v", when, text, err)
				}
			}
			if value, ok := kept[tc.field]; tc.stands || !ok || !reflect.DeepEqual(value, tc.want) {
				t.Errorf("%s, the %s of the step is %s, and somebody had decided on %s; what the step keeps of before is %q",
					when, tc.field, show(now[tc.field]), show(tc.want), metadata[beforeActivationKey])
			}
		}
		// goOn has the loop go on, then holds and activates the wisp once more, as
		// after a crash.
		goOn := func(t *testing.T, cr *CityRuntime, check func(when string)) {
			t.Helper()
			loopCommand("iterate")(t, cr)
			check("after the loop has gone on")
			adapter := hqScope(t, cr).adapter
			for _, act := range []func(string) error{adapter.ActivateWisp, adapter.HoldWisp, adapter.ActivateWisp} {
				if err := act("gcg-next"); err != nil {
					t.Errorf("holding or activating the wisp again: %v", err)
				}
			}
			check("after another hold")
		}
		if !tc.bdOnly {
			t.Run("graph store/"+tc.name, func(t *testing.T) {
				wisp, below := rows()
				cr, graph := keptSuccessorCity(t, waitsForAPerson(), wisp, below)
				cr.convergenceStartupReconcile(t.Context())
				for _, flags := range tc.edits {
					op, rejected, ok := parseBdByIDUpdateArgs(append([]string{step}, flags...))
					if !ok {
						t.Fatalf("gc bd update does not take %q", rejected)
					}
					if err := graph.Update(step, op.Update); err != nil {
						t.Fatalf("gc bd update %q: %v", flags, err)
					}
				}
				goOn(t, cr, func(when string) {
					t.Helper()
					b, err := graph.Get(step)
					if err != nil {
						t.Fatalf("reading the step: %v", err)
					}
					check(t, when, b.Status, b.Type, b.Assignee, b.Metadata)
				})
			})
		}
		for _, revisions := range []bool{true, false} {
			t.Run(fmt.Sprintf("bd/revisions=%t/%s", revisions, tc.name), func(t *testing.T) {
				bd := &bdStandIn{revisions: revisions}
				wisp, below := rows()
				cr := keptSuccessorOnBd(t, bd, waitsForAPerson(), wisp, below)
				cr.convergenceStartupReconcile(t.Context())
				for _, flags := range tc.edits {
					if err := bd.write(bd.row(step), flags); err != nil {
						t.Fatalf("bd update %q: %v", flags, err)
					}
				}
				reason := bd.row(step).Notes
				goOn(t, cr, func(when string) {
					t.Helper()
					row := bd.row(step)
					check(t, when, row.Status, row.Type, row.Assignee, row.Metadata)
					if row.Notes != reason {
						t.Errorf("%s, the reason in the notes is %q, want %q", when, row.Notes, reason)
					}
				})
			})
		}
	}
}

// withheldFrom returns b with a worker, two routes and a type that gc withheld.
func withheldFrom(b beads.Bead) beads.Bead {
	maps.Copy(b.Metadata, map[string]string{
		molecule.DeferredAssigneeMetadataKey:          "first-worker",
		molecule.DeferredRoutedToMetadataKey:          "pool/first",
		molecule.DeferredExecutionRoutedToMetadataKey: "pool/first",
		molecule.DeferredTypeMetadataKey:              "task",
	})
	return b
}

// TestConvergence_KeptWispThatTheHoldLeftAlone is a pending wisp that somebody had
// blocked before the recovery, so that the hold leaves no mark on it. It is a kept
// one all the same. When the loop goes on with it, it keeps what it had before.
func TestConvergence_KeptWispThatTheHoldLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state map[string]string
		waits bool // until a person opens the wisp, as a gate, and has the loop go on
	}{
		{"the loop waits, and somebody opens the wisp", waitsForAPerson(), true},
		{"the loop goes on at once", map[string]string{convergence.FieldGateOutcome: convergence.GateFail}, false},
	} {
		check := func(t *testing.T, status, issueType, assignee string, metadata map[string]string) {
			t.Helper()
			want := map[bool]string{true: "open", false: "blocked"}[tc.waits]
			if status != want || issueType != "task" || assignee != "first-worker" {
				t.Errorf("the wisp is %q, a %q of %q, want it %q, a task of the first worker", status, issueType, assignee, want)
			}
			const kept = `{"assignee":"","gc.execution_routed_to":null,"gc.routed_to":null,"issue_type":"gate"}`
			if got := metadata[beforeActivationKey]; got != kept {
				t.Errorf("the wisp keeps %q of before, want %q", got, kept)
			}
		}
		next := func() beads.Bead {
			b := withheldFrom(keptSuccessor())
			b.Status, b.Type = "blocked", "gate"
			return b
		}
		t.Run("graph store/"+tc.name, func(t *testing.T) {
			cr, graph := keptSuccessorCity(t, tc.state, next())
			cr.convergenceStartupReconcile(t.Context())
			if tc.waits {
				status, issueType := "open", "gate"
				if err := graph.Update("gcg-next", beads.UpdateOpts{Status: &status, Type: &issueType}); err != nil {
					t.Fatalf("opening the wisp: %v", err)
				}
				loopCommand("iterate")(t, cr)
			}
			b, err := graph.Get("gcg-next")
			if err != nil {
				t.Fatalf("reading the wisp: %v", err)
			}
			check(t, b.Status, b.Type, b.Assignee, b.Metadata)
		})
		for _, revisions := range []bool{true, false} {
			t.Run(fmt.Sprintf("bd/revisions=%t/%s", revisions, tc.name), func(t *testing.T) {
				bd := &bdStandIn{revisions: revisions}
				cr := keptSuccessorOnBd(t, bd, tc.state, next())
				cr.convergenceStartupReconcile(t.Context())
				if tc.waits {
					if err := bd.write(bd.row("gcg-next"), []string{"--status", "open", "--type", "gate"}); err != nil {
						t.Fatalf("opening the wisp: %v", err)
					}
					loopCommand("iterate")(t, cr)
				}
				row := bd.row("gcg-next")
				check(t, row.Status, row.Type, row.Assignee, row.Metadata)
			})
		}
	}
}

// TestConvergence_CopyKeepsWhatItsKeyHad is a held step with something under the key
// of the copy that gc did not write. It becomes a part of the copy.
func TestConvergence_CopyKeepsWhatItsKeyHad(t *testing.T) {
	for _, had := range []string{"a note", "null", `["a", "list"]`} {
		store := beads.NewMemStoreFrom(0, []beads.Bead{makeGCBeadWithMetadata("gcg-step", time.Now(), "deferred", "task", map[string]string{
			heldStatusKey: "open", beforeActivationKey: had,
		})}, nil)
		if err := newConvergenceStoreAdapter(store, nil, true).ActivateWisp("gcg-step"); err != nil {
			t.Fatalf("activating the step: %v", err)
		}
		b, err := store.Get("gcg-step")
		if err != nil {
			t.Fatalf("reading the step: %v", err)
		}
		quoted, err := json.Marshal(had)
		if err != nil {
			t.Fatalf("quoting %q: %v", had, err)
		}
		want := `{"` + beforeActivationKey + `":` + string(quoted) + `,"` + heldStatusKey + `":"open","status":"deferred"}`
		if kept := b.Metadata[beforeActivationKey]; kept != want || b.Status != "open" {
			t.Errorf("the step is %q and keeps %q of before, want it open and %q", b.Status, kept, want)
		}
	}
}

// TestConvergence_OrdinaryGoingOnKeepsNoCopy is a step that gc poured ahead a moment
// ago and that was never on hold, as in every iteration of a loop: it gets what was
// withheld from it, and no copy of what it had before.
func TestConvergence_OrdinaryGoingOnKeepsNoCopy(t *testing.T) {
	store := beads.NewMemStoreFrom(0, []beads.Bead{makeGCBeadWithMetadata("gcg-step", time.Now(), "open", "gate", map[string]string{
		molecule.DeferredAssigneeMetadataKey: "first-worker",
		molecule.DeferredTypeMetadataKey:     "task",
	})}, nil)
	if err := newConvergenceStoreAdapter(store, nil, true).ActivateWisp("gcg-step"); err != nil {
		t.Fatalf("activating the step: %v", err)
	}
	b, err := store.Get("gcg-step")
	if err != nil {
		t.Fatalf("reading the step: %v", err)
	}
	if kept, ok := b.Metadata[beforeActivationKey]; ok || b.Assignee != "first-worker" || b.Type != "task" {
		t.Errorf("the step is now %+v and keeps %q of before, want its worker and type and nothing kept", b, kept)
	}
}

// lookedAtStore is a graph store in which somebody takes a step on right after gc
// has looked at it.
type lookedAtStore struct {
	*beads.SQLiteStore
	step  string
	taken bool
}

func (s *lookedAtStore) Get(id string) (beads.Bead, error) {
	b, err := s.SQLiteStore.Get(id)
	if id == s.step && !s.taken {
		s.taken = true
		if _, ok, claimErr := s.Claim(id, "some-worker"); !ok || claimErr != nil {
			return b, fmt.Errorf("taking the step on: %t, %w", ok, claimErr)
		}
	}
	return b, err
}

// TestConvergence_HoldLeavesATicketTakenMeanwhile is a step below a kept wisp that
// somebody takes on, blocks or pins after gc has looked at it and before the hold
// is written. The step stays as they made it, and the wisp is on hold.
func TestConvergence_HoldLeavesATicketTakenMeanwhile(t *testing.T) {
	step := makeGCBeadWithMetadata("gcg-step", time.Now().UTC(), "open", "task", map[string]string{})
	step.ParentID = "gcg-next"
	check := func(t *testing.T, status, assignee, mark, wisp string, want []string) {
		t.Helper()
		if got := []string{status, assignee}; !slices.Equal(got, want) || mark != "" {
			t.Errorf("the step has the status and assignee %q and the mark %q, want %q and none", got, mark, want)
		}
		if wisp != "deferred" {
			t.Errorf("the pending wisp is %q, want it on hold", wisp)
		}
	}
	for _, made := range [][]string{{"in_progress", "some-worker"}, {"blocked", ""}, {"pinned", ""}} {
		for _, revisions := range []bool{true, false} {
			for _, moment := range []string{"after gc looks", "before gc writes"} {
				t.Run(fmt.Sprintf("bd/%s/revisions=%t/%s", made[0], revisions, moment), func(t *testing.T) {
					bd := &bdStandIn{revisions: revisions}
					cr := keptSuccessorOnBd(t, bd, waitsForAPerson(), keptSuccessor(), step)
					decide := func(row *bdStandInRow) {
						if row.ID == step.ID {
							bd.afterShow, bd.onUpdate = nil, nil
							if err := bd.write(row, []string{"--status", made[0], "--assignee", made[1]}); err != nil {
								t.Errorf("making the step %q: %v", made[0], err)
							}
						}
					}
					if moment == "after gc looks" {
						bd.afterShow = decide
					}
					bd.onUpdate = func(row *bdStandInRow, write func() error) error { decide(row); return write() }
					cr.convergenceStartupReconcile(t.Context())
					row := bd.row(step.ID)
					check(t, row.Status, row.Assignee, row.Metadata[heldStatusKey], bd.row("gcg-next").Status, made)
				})
			}
		}
	}
	t.Run("graph store", func(t *testing.T) {
		cr, graph := keptSuccessorCity(t, waitsForAPerson(), keptSuccessor(), step)
		cr.convScopes[""] = cr.newConvergenceScope("", &lookedAtStore{SQLiteStore: graph, step: step.ID}, cr.cityPath, []string{vaporFormulas(t)}, true)
		cr.convergenceStartupReconcile(t.Context())
		b, err := graph.Get(step.ID)
		if err != nil {
			t.Fatalf("reading the step: %v", err)
		}
		wisp, err := graph.Get("gcg-next")
		if err != nil {
			t.Fatalf("reading the pending wisp: %v", err)
		}
		check(t, b.Status, b.Assignee, b.Metadata[heldStatusKey], wisp.Status, []string{"in_progress", "some-worker"})
	})
}

// TestConvergence_HoldAndGoingOnOutlastAFailureInPassing is a bd that once fails to
// update a step, as it does when two writes meet or when it does not answer in time.
// In the latter case the write may have been made. The hold is there all the same,
// and the iterate command ends it all the same.
func TestConvergence_HoldAndGoingOnOutlastAFailureInPassing(t *testing.T) {
	step := makeGCBeadWithMetadata("gcg-step", time.Now().UTC(), "open", "task", map[string]string{})
	step.ParentID = "gcg-next"
	for _, tc := range []struct {
		name, failure string
		written       bool
	}{
		{"two writes meet", "this transaction conflicts with a committed transaction", false},
		{"no answer, not written", "i/o timeout", false},
		{"no answer, written", "i/o timeout", true},
	} {
		for _, revisions := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/revisions=%t", tc.name, revisions), func(t *testing.T) {
				bd := &bdStandIn{revisions: revisions}
				cr := keptSuccessorOnBd(t, bd, waitsForAPerson(), keptSuccessor(), step)
				failOnce := func(row *bdStandInRow, write func() error) error {
					if row.ID != step.ID {
						return write()
					}
					bd.onUpdate = nil
					if tc.written {
						if err := write(); err != nil {
							t.Errorf("the write before the failure: %v", err)
						}
					}
					return errors.New(tc.failure)
				}
				bd.onUpdate = failOnce
				cr.convergenceStartupReconcile(t.Context())
				if row := bd.row(step.ID); row.Status != "deferred" || row.Metadata[heldStatusKey] != "open" {
					t.Fatalf("the step is %q with the mark %q, want it on hold", row.Status, row.Metadata[heldStatusKey])
				}
				bd.onUpdate = failOnce
				loopCommand("iterate")(t, cr)
				if row := bd.row(step.ID); row.Status != "open" || row.Metadata[heldStatusKey] != "" {
					t.Errorf("the step is %q with the mark %q, want it open and none", row.Status, row.Metadata[heldStatusKey])
				}
			})
		}
	}
}

// TestConvergence_CutShortRecoveryGoesOn is a loop whose active wisp is gone and
// that names no pending one. Its recovery pours the wisp of the next iteration
// and is then cut short by a failed write. The next recovery takes up the closed
// wisp again, not the poured one, whose assignment waits until the loop is
// through with the closed one.
func TestConvergence_CutShortRecoveryGoesOn(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)
	loop, wisp := dueConvergenceLoop(t, "gc-loop", "3", convergence.GateModeCondition)
	maps.Copy(loop.Metadata, map[string]string{
		convergence.FieldActiveWisp:      "gc-gone",
		convergence.FieldGateOutcome:     convergence.GateFail,
		convergence.FieldGateOutcomeWisp: wisp.ID,
	})
	store := beads.NewMemStoreFrom(0, []beads.Bead{loop, wisp}, nil)
	cr.convScopes[""] = cr.newConvergenceScope("", &failOnceStore{Store: store, field: convergence.FieldAgentVerdict}, cr.cityPath, []string{sharedTestFormulaDir}, false)

	cr.convergenceStartupReconcile(t.Context())
	after, err := store.Get(loop.ID)
	if err != nil {
		t.Fatalf("reading the loop: %v", err)
	}
	poured := after.Metadata[convergence.FieldPendingNextWisp]
	if poured == "" || after.Metadata[convergence.FieldLastProcessedWisp] != "" {
		t.Fatalf("the first recovery was not cut short after the pour: %v", after.Metadata)
	}
	cr.convergenceStartupReconcile(t.Context())
	if after, err = store.Get(loop.ID); err != nil {
		t.Fatalf("reading the loop: %v", err)
	}
	if got := after.Metadata[convergence.FieldLastProcessedWisp]; got != wisp.ID {
		t.Errorf("the loop's last processed wisp is %q, want %q", got, wisp.ID)
	}
	if got := after.Metadata[convergence.FieldActiveWisp]; got != poured {
		t.Errorf("the loop's active wisp is %q, want the poured one, %q", got, poured)
	}
}

func TestConvergence_EnqueueTimeout(t *testing.T) {
	cr, _ := setupConvergenceRuntime(t)

	// Fill the channel to capacity.
	for i := 0; i < cap(cr.convergenceReqCh); i++ {
		cr.convergenceReqCh <- convergenceRequest{
			Command: "create",
			replyCh: make(chan convergenceReply, 1),
		}
	}

	// Try to send one more — should not block (we use a select with timeout).
	done := make(chan bool, 1)
	go func() {
		select {
		case cr.convergenceReqCh <- convergenceRequest{
			Command: "create",
			replyCh: make(chan convergenceReply, 1),
		}:
			done <- false // should not succeed immediately
		case <-time.After(50 * time.Millisecond):
			done <- true // timeout is expected
		}
	}()

	select {
	case timedOut := <-done:
		if !timedOut {
			t.Error("expected channel send to block when full")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("test timed out")
	}

	// Drain the channel.
	for len(cr.convergenceReqCh) > 0 {
		<-cr.convergenceReqCh
	}
}

func TestConvergenceStore_PourSpeculativeWispDefersAssignmentsUntilActivation(t *testing.T) {
	dir := t.TempDir()
	formulaText := `formula = "assigned-flow"
version = 1

[[steps]]
id = "work"
title = "Work"
assignee = "worker"
metadata = { "gc.routed_to" = "pool/worker", "gc.execution_routed_to" = "pool/worker" }
`
	if err := os.WriteFile(filepath.Join(dir, "assigned-flow.toml"), []byte(formulaText), 0o644); err != nil {
		t.Fatalf("writing formula: %v", err)
	}

	store := beads.NewMemStore()
	adapter := newConvergenceStoreAdapter(store, []string{dir}, false)
	parent, err := store.Create(beads.Bead{Title: "root", Type: "convergence"})
	if err != nil {
		t.Fatalf("creating parent: %v", err)
	}

	wispID, err := adapter.PourSpeculativeWisp(parent.ID, "assigned-flow",
		convergence.IdempotencyKey(parent.ID, 1), nil, "")
	if err != nil {
		t.Fatalf("PourSpeculativeWisp: %v", err)
	}

	children, err := store.Children(wispID)
	if err != nil {
		t.Fatalf("Children: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("children = %d, want 1", len(children))
	}
	if children[0].Assignee != "" {
		t.Fatalf("speculative child assignee = %q, want empty", children[0].Assignee)
	}
	if children[0].Type != "gate" {
		t.Fatalf("speculative child type = %q, want gate", children[0].Type)
	}
	if got := children[0].Metadata[molecule.DeferredAssigneeMetadataKey]; got != "worker" {
		t.Fatalf("deferred assignee metadata = %q, want worker", got)
	}
	if got := children[0].Metadata["gc.routed_to"]; got != "" {
		t.Fatalf("speculative child gc.routed_to = %q, want empty", got)
	}
	if got := children[0].Metadata[molecule.DeferredRoutedToMetadataKey]; got != "pool/worker" {
		t.Fatalf("deferred gc.routed_to metadata = %q, want pool/worker", got)
	}
	ready, err := store.Ready()
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	for _, bead := range ready {
		if bead.ID == children[0].ID {
			t.Fatalf("speculative child %s appeared in Ready before activation", bead.ID)
		}
	}

	if err := adapter.ActivateWisp(wispID); err != nil {
		t.Fatalf("ActivateWisp: %v", err)
	}
	activated, err := store.Get(children[0].ID)
	if err != nil {
		t.Fatalf("Get child: %v", err)
	}
	if activated.Assignee != "worker" {
		t.Fatalf("activated child assignee = %q, want worker", activated.Assignee)
	}
	if activated.Type != "task" {
		t.Fatalf("activated child type = %q, want task", activated.Type)
	}
	if activated.Metadata["gc.routed_to"] != "pool/worker" {
		t.Fatalf("activated child gc.routed_to = %q, want pool/worker", activated.Metadata["gc.routed_to"])
	}
	if activated.Metadata["gc.execution_routed_to"] != "pool/worker" {
		t.Fatalf("activated child gc.execution_routed_to = %q, want pool/worker", activated.Metadata["gc.execution_routed_to"])
	}
}

func TestConvergenceStoreRejectsGraphV2Wisp(t *testing.T) {
	dir := t.TempDir()
	formulaText := `formula = "graph-flow"
version = 1
contract = "graph.v2"

[[steps]]
id = "work"
title = "Work {{convoy_id}}"
`
	if err := os.WriteFile(filepath.Join(dir, "graph-flow.toml"), []byte(formulaText), 0o644); err != nil {
		t.Fatalf("writing formula: %v", err)
	}

	store := beads.NewMemStore()
	adapter := newConvergenceStoreAdapter(store, []string{dir}, false)
	parent, err := store.Create(beads.Bead{Title: "root", Type: "convergence"})
	if err != nil {
		t.Fatalf("creating parent: %v", err)
	}

	_, err = adapter.PourSpeculativeWisp(parent.ID, "graph-flow", convergence.IdempotencyKey(parent.ID, 1), nil, "")
	if err == nil {
		t.Fatal("PourSpeculativeWisp succeeded, want v2 formula rejection")
	}
	if !strings.Contains(err.Error(), "do not support v2 formula") {
		t.Fatalf("error = %q, want v2 formula rejection", err)
	}
}

// --- Active index tests ---

func TestConvergenceIndex_PopulateAndQuery(t *testing.T) {
	store := beads.NewMemStore()
	adapter := newConvergenceStoreAdapter(store, nil, false)

	// Create some convergence beads in various states.
	active, _ := store.Create(beads.Bead{Title: "active", Type: "convergence", Status: "in_progress"})
	_ = store.SetMetadata(active.ID, convergence.FieldState, convergence.StateActive)
	_ = store.SetMetadata(active.ID, convergence.FieldTarget, "agent-1")

	waiting, _ := store.Create(beads.Bead{Title: "waiting", Type: "convergence", Status: "in_progress"})
	_ = store.SetMetadata(waiting.ID, convergence.FieldState, convergence.StateWaitingManual)
	_ = store.SetMetadata(waiting.ID, convergence.FieldTarget, "agent-2")

	terminated, _ := store.Create(beads.Bead{Title: "terminated", Type: "convergence", Status: "closed"})
	_ = store.SetMetadata(terminated.ID, convergence.FieldState, convergence.StateTerminated)

	if err := adapter.populateIndex(); err != nil {
		t.Fatalf("populateIndex: %v", err)
	}

	ids := adapter.activeBeadIDs()
	if len(ids) != 2 {
		t.Errorf("activeBeadIDs count = %d, want 2", len(ids))
	}

	// CountActiveConvergenceLoops should use the index.
	count1, _ := adapter.CountActiveConvergenceLoops("agent-1")
	if count1 != 1 {
		t.Errorf("count for agent-1 = %d, want 1", count1)
	}
	count2, _ := adapter.CountActiveConvergenceLoops("agent-2")
	if count2 != 1 {
		t.Errorf("count for agent-2 = %d, want 1", count2)
	}
	count3, _ := adapter.CountActiveConvergenceLoops("no-such-agent")
	if count3 != 0 {
		t.Errorf("count for no-such-agent = %d, want 0", count3)
	}
}

func TestConvergenceIndex_MaintainedOnStateTransitions(t *testing.T) {
	store := beads.NewMemStore()
	adapter := newConvergenceStoreAdapter(store, nil, false)

	// Start with an empty index.
	adapter.activeIndex = make(map[string]string)

	// Create a bead and transition through states.
	b, _ := store.Create(beads.Bead{Title: "test", Type: "convergence", Status: "in_progress"})
	_ = store.SetMetadata(b.ID, convergence.FieldTarget, "agent-x")

	// Setting state=active should add to index.
	_ = adapter.SetMetadata(b.ID, convergence.FieldState, convergence.StateActive)
	if _, ok := adapter.activeIndex[b.ID]; !ok {
		t.Error("bead should be in index after state=active")
	}

	// Setting state=terminated should remove from index.
	_ = adapter.SetMetadata(b.ID, convergence.FieldState, convergence.StateTerminated)
	if _, ok := adapter.activeIndex[b.ID]; ok {
		t.Error("bead should not be in index after state=terminated")
	}

	// Setting state=waiting_manual should add to index.
	_ = adapter.SetMetadata(b.ID, convergence.FieldState, convergence.StateWaitingManual)
	if _, ok := adapter.activeIndex[b.ID]; !ok {
		t.Error("bead should be in index after state=waiting_manual")
	}

	// CloseBead should remove from index AND stamp close_reason on the
	// underlying bead so bd's validation.on-close=error accepts the
	// close.
	if got := len(convergence.CloseReasonHandlerCleanup); got < 20 {
		t.Fatalf("CloseReasonHandlerCleanup = %q (%d chars), want >=20", convergence.CloseReasonHandlerCleanup, got)
	}
	_ = adapter.CloseBead(b.ID, convergence.CloseReasonHandlerCleanup)
	if _, ok := adapter.activeIndex[b.ID]; ok {
		t.Error("bead should not be in index after CloseBead")
	}
	closed, _ := store.Get(b.ID)
	if got := closed.Metadata["close_reason"]; got != convergence.CloseReasonHandlerCleanup {
		t.Errorf("close_reason = %q, want %q", got, convergence.CloseReasonHandlerCleanup)
	}
	if closed.Status != "closed" {
		t.Errorf("status = %q, want closed", closed.Status)
	}
}
