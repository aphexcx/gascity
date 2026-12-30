package session

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

const (
	swapHeldKey  = "00000000-0000-4000-8000-0000000000c1"
	swapNextKey  = "00000000-0000-4000-8000-0000000000c2"
	swapNewerKey = "00000000-0000-4000-8000-0000000000c3"
)

func swapTestStore(t *testing.T, sessionKey string, disableCAS bool) (*Store, *beads.MemStore) {
	t.Helper()
	mem := beads.NewMemStoreFrom(1, []beads.Bead{sessionBeadFixture("s-1", "open", map[string]string{"session_key": sessionKey})}, nil)
	mem.DisableConditionalWrites = disableCAS
	return NewStore(beads.SessionStore{Store: mem}), mem
}

func storedKey(t *testing.T, mem *beads.MemStore) string {
	t.Helper()
	b, err := mem.Get("s-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return b.Metadata["session_key"]
}

// TestCompareAndSwapSessionKey covers both store shapes: one that compares and
// sets in a single operation, and one without that capability, which falls
// back to a read, a compare and a plain write.
func TestCompareAndSwapSessionKey(t *testing.T) {
	for _, shape := range []struct {
		name       string
		disableCAS bool
	}{
		{name: "store with compare-and-set"},
		{name: "store without compare-and-set", disableCAS: true},
	} {
		t.Run(shape.name, func(t *testing.T) {
			t.Run("swaps when the bead holds the expected key", func(t *testing.T) {
				s, mem := swapTestStore(t, swapHeldKey, shape.disableCAS)
				got, err := s.CompareAndSwapSessionKey("s-1", swapHeldKey, swapNextKey)
				if err != nil {
					t.Fatalf("CompareAndSwapSessionKey: %v", err)
				}
				if got != swapNextKey || storedKey(t, mem) != swapNextKey {
					t.Fatalf("returned %q, stored %q; want both %q", got, storedKey(t, mem), swapNextKey)
				}
			})
			t.Run("an empty expected key matches an absent one", func(t *testing.T) {
				mem := beads.NewMemStoreFrom(1, []beads.Bead{sessionBeadFixture("s-1", "open", nil)}, nil)
				mem.DisableConditionalWrites = shape.disableCAS
				s := NewStore(beads.SessionStore{Store: mem})
				got, err := s.CompareAndSwapSessionKey("s-1", "", swapNextKey)
				if err != nil {
					t.Fatalf("CompareAndSwapSessionKey: %v", err)
				}
				if got != swapNextKey || storedKey(t, mem) != swapNextKey {
					t.Fatalf("returned %q, stored %q; want both %q", got, storedKey(t, mem), swapNextKey)
				}
			})
			t.Run("a lost race keeps the newer key", func(t *testing.T) {
				s, mem := swapTestStore(t, swapNewerKey, shape.disableCAS)
				got, err := s.CompareAndSwapSessionKey("s-1", swapHeldKey, swapNextKey)
				if err != nil {
					t.Fatalf("CompareAndSwapSessionKey: a lost race is not an error: %v", err)
				}
				if got != swapNewerKey || storedKey(t, mem) != swapNewerKey {
					t.Fatalf("returned %q, stored %q; want both the newer key %q", got, storedKey(t, mem), swapNewerKey)
				}
			})
			t.Run("a key that another process stored past the cache is the held one", func(t *testing.T) {
				_, mem := swapTestStore(t, "", shape.disableCAS)
				cache := beads.NewCachingStore(mem, nil)
				if err := cache.Prime(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := mem.SetMetadata("s-1", "session_key", swapHeldKey); err != nil {
					t.Fatal(err)
				}
				s := NewStore(beads.SessionStore{Store: cache})
				got, err := s.CompareAndSwapSessionKey("s-1", swapHeldKey, swapNextKey)
				if err != nil {
					t.Fatal(err)
				}
				if got != swapNextKey || storedKey(t, mem) != swapNextKey {
					t.Fatalf("returned %q, stored %q; want both %q", got, storedKey(t, mem), swapNextKey)
				}
			})
		})
	}
}

// TestCompareAndSwapSessionKeyReportsStoreFailures: a failure other than a
// missing capability is returned, never retried as a plain write.
func TestCompareAndSwapSessionKeyReportsStoreFailures(t *testing.T) {
	s, _ := swapTestStore(t, swapHeldKey, false)
	if _, err := s.CompareAndSwapSessionKey("s-missing", swapHeldKey, swapNextKey); !errors.Is(err, beads.ErrNotFound) {
		t.Fatalf("CompareAndSwapSessionKey on a missing bead: err = %v, want beads.ErrNotFound", err)
	}
}
