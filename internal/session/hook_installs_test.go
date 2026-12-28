package session

import (
	"encoding/json"
	"errors"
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

func marshalBreakdown(t *testing.T, breakdown runtime.BreakdownV1) string {
	t.Helper()
	data, err := json.Marshal(breakdown)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
