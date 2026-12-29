package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A start without the controller records its hook installs with a fingerprint
// that lacks them, and leaves every other row as it is.
func TestStartRecordsMissingHookInstalls(t *testing.T) {
	breakdown := func(version, installs string) string {
		if installs != "" {
			installs = `,"install_agent_hooks":` + installs
		}
		return `{"version":"` + version + `","fields":{"Command":"c0"},"overlay_sources":{"dir":"d0"}` + installs + `}`
	}
	missing := breakdown(runtime.FingerprintVersion, "")
	for _, tc := range []struct {
		name     string
		hash     string
		stored   string
		installs []string
		want     string // the stored breakdown after the start, "" for an unchanged one
	}{
		{name: "none selected", hash: "h0", stored: missing, installs: []string{}, want: breakdown(runtime.FingerprintVersion, `[]`)},
		{name: "two selected", hash: "h0", stored: missing, installs: []string{"pi", "codex", "pi"}, want: breakdown(runtime.FingerprintVersion, `["codex","pi"]`)},
		{name: "setting not resolved", hash: "h0", stored: missing},
		{name: "recorded before", hash: "h0", stored: breakdown(runtime.FingerprintVersion, `["pi"]`), installs: []string{}},
		{name: "no fingerprint", stored: missing, installs: []string{}},
		{name: "breakdown of another version", hash: "h0", stored: breakdown("v0", ""), installs: []string{}},
		{name: "no breakdown", hash: "h0", installs: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, sp := beads.NewMemStore(), runtime.NewFake()
			mgr := NewManagerWithOptions(store, sp, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter))
			info, err := mgr.CreateSession(t.Context(), CreateOptions{BeadOnly: true, Template: "runner", Provider: "codex", Command: "launch", WorkDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetMetadataBatch(info.ID, map[string]string{"state": "asleep", "started_config_hash": tc.hash, "core_hash_breakdown": tc.stored}); err != nil {
				t.Fatal(err)
			}

			if err := mgr.Start(t.Context(), info.ID, "launch", runtime.Config{Command: "launch", InstallAgentHooks: tc.installs}); err != nil {
				t.Fatal(err)
			}

			row, err := store.Get(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			got := row.Metadata["core_hash_breakdown"]
			if tc.want == "" {
				if got != tc.stored {
					t.Errorf("the start changed the breakdown to %s", got)
				}
				return
			}
			var gotFields, wantFields runtime.BreakdownV1
			if err := errors.Join(json.Unmarshal([]byte(got), &gotFields), json.Unmarshal([]byte(tc.want), &wantFields)); err != nil {
				t.Fatal(err)
			}
			if gotJSON, wantJSON := marshalBreakdown(t, gotFields), marshalBreakdown(t, wantFields); gotJSON != wantJSON {
				t.Errorf("breakdown = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

// overtakenStore lets another writer in right after a read, once armed.
type overtakenStore struct {
	*beads.MemStore
	write func()
}

func (s *overtakenStore) Get(id string) (beads.Bead, error) {
	row, err := s.MemStore.Get(id)
	if write := s.write; write != nil {
		s.write = nil
		write()
	}
	return row, err
}

// The controller can store another fingerprint while a session starts without it.
// The start then fills in nothing of the old one.
func TestStartLeavesAFingerprintStoredMeanwhile(t *testing.T) {
	store := &overtakenStore{MemStore: beads.NewMemStore()}
	sp := &startCallbackProvider{Fake: runtime.NewFake()}
	mgr := NewManagerWithOptions(store, sp, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter))
	info, err := mgr.CreateSession(t.Context(), CreateOptions{BeadOnly: true, Template: "runner", Provider: "codex", Command: "launch", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(info.ID, map[string]string{"state": "asleep", "started_config_hash": "h0", "core_hash_breakdown": `{"version":"` + runtime.FingerprintVersion + `","fields":{"Command":"c0"}}`}); err != nil {
		t.Fatal(err)
	}
	newer := map[string]string{"started_config_hash": "h1", "core_hash_breakdown": `{"version":"` + runtime.FingerprintVersion + `","fields":{"Command":"c1"},"install_agent_hooks":["pi"]}`}
	sp.started = func() {
		store.write = func() {
			if err := store.SetMetadataBatch(info.ID, newer); err != nil {
				t.Error(err)
			}
		}
	}

	if err := mgr.Start(t.Context(), info.ID, "launch", runtime.Config{Command: "launch", InstallAgentHooks: []string{}}); err != nil {
		t.Fatal(err)
	}

	row, err := store.Get(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range newer {
		if got := row.Metadata[key]; got != want {
			t.Errorf("%s = %q, want the controller's %q", key, got, want)
		}
	}
}

// refusingStore refuses to change a fingerprint's breakdown.
type refusingStore struct{ *beads.MemStore }

func (s *refusingStore) CompareAndSetMetadataKey(id, key, expected, next string) (bool, error) {
	if key == "core_hash_breakdown" {
		return false, errors.New("the store is down")
	}
	return s.MemStore.CompareAndSetMetadataKey(id, key, expected, next)
}

// The record is made before a caller can cut the start's wait short, it needs no
// compare-and-set, and a store that refuses it does not fail the start.
func TestStartRecordsHookInstallsWhateverFollows(t *testing.T) {
	plain := beads.NewMemStore()
	plain.DisableConditionalWrites = true
	canceled := func(context.Context, string) error { return context.Canceled }
	for _, tc := range []struct {
		name     string
		store    beads.Store
		waiter   StaleKeyDetectionWaiter
		err      error
		recorded bool
	}{
		{name: "wait cut short", store: beads.NewMemStore(), waiter: canceled, err: context.Canceled, recorded: true},
		{name: "store without a compare-and-set", store: plain, waiter: immediateStaleKeyDetectionWaiter, recorded: true},
		{name: "store refuses", store: &refusingStore{MemStore: beads.NewMemStore()}, waiter: immediateStaleKeyDetectionWaiter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := runtime.NewFake()
			mgr := NewManagerWithOptions(tc.store, sp, WithStaleKeyDetectionWaiter(tc.waiter))
			info, err := mgr.CreateSession(t.Context(), CreateOptions{BeadOnly: true, Template: "runner", Provider: "codex", Command: "launch", WorkDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.store.SetMetadataBatch(info.ID, map[string]string{"state": "asleep", "session_key": "conversation-1", "started_config_hash": "h0", "core_hash_breakdown": `{"version":"` + runtime.FingerprintVersion + `"}`}); err != nil {
				t.Fatal(err)
			}

			if err := mgr.Start(t.Context(), info.ID, "launch", runtime.Config{Command: "launch", InstallAgentHooks: []string{}}); !errors.Is(err, tc.err) {
				t.Fatalf("Start = %v, want %v", err, tc.err)
			}

			if !sp.IsRunning(info.SessionName) {
				t.Error("the session does not run")
			}
			row, err := tc.store.Get(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(row.Metadata["core_hash_breakdown"], `"install_agent_hooks":[]`); got != tc.recorded {
				t.Errorf("recorded = %t, want %t: %s", got, tc.recorded, row.Metadata["core_hash_breakdown"])
			}
			if tc.err == nil && row.Metadata["state"] != string(StateActive) {
				t.Errorf("state = %q, want active", row.Metadata["state"])
			}
		})
	}
}

type startCallbackProvider struct {
	*runtime.Fake
	started func()
}

func (p *startCallbackProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	err := p.Fake.Start(ctx, name, cfg)
	p.started()
	return err
}

func marshalBreakdown(t *testing.T, breakdown runtime.BreakdownV1) string {
	t.Helper()
	data, err := json.Marshal(breakdown)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
