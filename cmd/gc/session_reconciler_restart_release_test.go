package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// listingProvider answers ListRunning from list.
type listingProvider struct {
	*runtime.Fake
	list func(prefix string) ([]string, error)
}

func (p listingProvider) ListRunning(prefix string) ([]string, error) { return p.list(prefix) }

func TestConfirmRestartRuntimeReleased(t *testing.T) {
	listingFailed := errors.New("listing unavailable")
	for _, tc := range []struct {
		name    string
		listed  []string
		listErr error
		want    error
	}{
		{name: "name absent"},
		{name: "only a longer name listed", listed: []string{"worker-10"}},
		{name: "name held", listed: []string{"worker-10", "worker-1"}, want: errRuntimeNameHeld},
		{name: "listing failed", listErr: listingFailed, want: listingFailed},
		{name: "partial listing", listed: []string{"worker-10"}, listErr: &runtime.PartialListError{Err: listingFailed}, want: listingFailed},
		{name: "name held in a partial listing", listed: []string{"worker-1"}, listErr: &runtime.PartialListError{Err: listingFailed}, want: errRuntimeNameHeld},
		{name: "stop took the server down", listErr: &runtime.PartialListError{Err: listingFailed, ServerAbsent: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := listingProvider{Fake: runtime.NewFake(), list: func(prefix string) ([]string, error) {
				if prefix != "worker-1" {
					t.Errorf("listed prefix %q, want the runtime name", prefix)
				}
				return tc.listed, tc.listErr
			}}
			if err := confirmRestartRuntimeReleased(context.Background(), sp, "worker-1"); !errors.Is(err, tc.want) {
				t.Fatalf("confirmRestartRuntimeReleased = %v, want %v", err, tc.want)
			}
		})
	}

	t.Run("nothing to list", func(t *testing.T) {
		if err := confirmRestartRuntimeReleased(context.Background(), nil, "worker-1"); err == nil {
			t.Error("a nil provider confirmed a release")
		}
		if err := confirmRestartRuntimeReleased(context.Background(), runtime.NewFake(), " "); err == nil {
			t.Error("a blank name confirmed a release")
		}
	})
}

// TestConfirmRestartRuntimeReleasedIsBounded: a backend that never answers
// costs the pass restartReleaseReadTimeout and no more.
func TestConfirmRestartRuntimeReleasedIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := make(chan struct{})
		defer close(hung)
		sp := listingProvider{Fake: runtime.NewFake(), list: func(string) ([]string, error) {
			<-hung
			return nil, nil
		}}

		began := time.Now()
		err := confirmRestartRuntimeReleased(context.Background(), sp, "worker-1")

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("confirmRestartRuntimeReleased = %v, want a deadline error", err)
		}
		if waited := time.Since(began); waited != restartReleaseReadTimeout {
			t.Fatalf("waited %s, want %s", waited, restartReleaseReadTimeout)
		}
	})
}
