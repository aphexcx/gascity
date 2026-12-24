package beads

import (
	"fmt"
	"testing"
)

func TestIsLookupLimitError(t *testing.T) {
	if !IsLookupLimitError(LookupLimitError{Kind: "wait", Label: "gc:wait", Limit: 1000}) {
		t.Fatal("IsLookupLimitError returned false for value error")
	}
	// A wrapper with Unwrap, not fmt.Errorf's %w: go vet (Go 1.27) refuses %w
	// on a pointer to a value-receiver error type, and this case exists to
	// prove the pointer is still found through a wrap.
	err := wrappedLookupError{err: &LookupLimitError{Kind: "nudge", Label: "nudge:1", Limit: 20}}
	if !IsLookupLimitError(err) {
		t.Fatal("IsLookupLimitError returned false for wrapped pointer error")
	}
	if IsLookupLimitError(fmt.Errorf("other")) {
		t.Fatal("IsLookupLimitError returned true for non-limit error")
	}
}

// wrappedLookupError wraps one error the way fmt.Errorf's %w does.
type wrappedLookupError struct{ err error }

func (w wrappedLookupError) Error() string { return "wrapped: " + w.err.Error() }

func (w wrappedLookupError) Unwrap() error { return w.err }
