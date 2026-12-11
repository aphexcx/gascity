package session

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/rollout/gate"
)

type unsupportedConditionalWriteStore struct {
	*beads.MemStore
}

func (s *unsupportedConditionalWriteStore) UpdateIfMatch(string, int64, beads.UpdateOpts) error {
	return beads.ErrConditionalWriteUnsupported
}

func TestRequestWakeOnlyConditionalWritePolicyFallbackAndRequire(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("unstamped_unsupported_store_falls_back_and_records_wake", func(t *testing.T) {
		asleep := wakeTestSessionBead("sess-asleep", "open", map[string]string{
			"state": "asleep",
		})
		mem := beads.NewMemStoreFrom(0, []beads.Bead{asleep}, nil)
		unsupported := &unsupportedConditionalWriteStore{MemStore: mem}
		store := NewStore(beads.SessionStore{Store: unsupported})

		res, err := store.RequestWakeOnly("sess-asleep", now)
		if err != nil {
			t.Fatalf("RequestWakeOnly on unsupported conditional-write store returned error: %v", err)
		}
		if !res.Recorded {
			t.Fatalf("RequestWakeOnly Recorded = false, want true (res=%+v)", res)
		}
		got, err := mem.Get("sess-asleep")
		if err != nil {
			t.Fatalf("Get(sess-asleep): %v", err)
		}
		if got.Metadata["wake_request"] != string(WakeCauseExplicit) {
			t.Fatalf("wake_request = %q, want %q", got.Metadata["wake_request"], WakeCauseExplicit)
		}
	})

	t.Run("auto_mode_incapable_bdstore_records_wake", func(t *testing.T) {
		wroteWake := false
		bd := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[1] == "--help" {
				return []byte("usage: bd " + args[0] + " [--json]\n"), nil
			}
			if len(args) > 0 && args[0] == "show" {
				return []byte(`[{"id":"sess-auto","title":"worker","type":"session","status":"open","labels":["gc:session"],"metadata":{"state":"asleep","template":"worker"}}]`), nil
			}
			if slices.Contains(args, "wake_request=explicit") {
				wroteWake = true
			}
			return []byte(`{}`), nil
		})
		resOpen, err := beads.OpenStoreAtForCity(context.Background(), beads.StoreOpenOptions{
			ScopeRoot:         t.TempDir(),
			CityPath:          t.TempDir(),
			Provider:          "bd",
			ConditionalWrites: gate.Auto,
			OpenBdStore:       func() (beads.Store, error) { return bd, nil },
		})
		if err != nil {
			t.Fatalf("OpenStore(auto): %v", err)
		}
		store := NewStore(beads.SessionStore{Store: resOpen.Store})
		res, err := store.RequestWakeOnly("sess-auto", now)
		if err != nil {
			t.Fatalf("RequestWakeOnly(auto incapable bd) error = %v", err)
		}
		if !res.Recorded || !wroteWake {
			t.Fatalf("RequestWakeOnly(auto incapable bd) Recorded=%v wroteWake=%v, want true/true", res.Recorded, wroteWake)
		}
	})

	t.Run("require_mode_incapable_bdstore_fails_closed", func(t *testing.T) {
		bd := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[1] == "--help" {
				return []byte("usage: bd " + args[0] + " [--json]\n"), nil
			}
			return []byte(`[{"id":"sess-req","title":"worker","type":"session","status":"open","labels":["gc:session"],"metadata":{"state":"asleep","template":"worker"}}]`), nil
		})
		resOpen, err := beads.OpenStoreAtForCity(context.Background(), beads.StoreOpenOptions{
			ScopeRoot:         t.TempDir(),
			CityPath:          t.TempDir(),
			Provider:          "bd",
			ConditionalWrites: gate.Require,
			OpenBdStore:       func() (beads.Store, error) { return bd, nil },
		})
		if err != nil {
			t.Fatalf("OpenStore(require): %v", err)
		}
		store := NewStore(beads.SessionStore{Store: resOpen.Store})
		_, err = store.RequestWakeOnly("sess-req", now)
		if !beads.IsConditionalWritesRequired(err) {
			t.Fatalf("RequestWakeOnly(require incapable bd) err = %v, want ConditionalWritesRequiredError", err)
		}
	})
}
