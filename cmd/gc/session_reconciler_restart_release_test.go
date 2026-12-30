package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	sessionauto "github.com/gastownhall/gascity/internal/runtime/auto"
	sessionhybrid "github.com/gastownhall/gascity/internal/runtime/hybrid"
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

// TestConfirmRestartRuntimeReleasedBehindCompositeProvider: a composite provider
// wraps its backends' errors, so the check reads each backend's own answer. A
// server that is absent holds no name; any other failure proves nothing.
func TestConfirmRestartRuntimeReleasedBehindCompositeProvider(t *testing.T) {
	serverAbsent := &runtime.PartialListError{Err: errors.New("no tmux server running"), ServerAbsent: true}
	listingFailed := errors.New("listing unavailable")
	backend := func(names []string, err error) runtime.Provider {
		return listingProvider{Fake: runtime.NewFake(), list: func(string) ([]string, error) { return names, err }}
	}
	for _, composite := range []struct {
		name string
		join func(first, second runtime.Provider) runtime.Provider
	}{
		{"auto", func(first, second runtime.Provider) runtime.Provider { return sessionauto.New(first, second) }},
		{"hybrid", func(first, second runtime.Provider) runtime.Provider {
			return sessionhybrid.New(first, second, func(string) bool { return false })
		}},
	} {
		for _, tc := range []struct {
			name   string
			listed []string // by the backend whose sibling's server is absent
			err    error
			want   error
		}{
			{name: "sibling answers without the name", listed: []string{"worker-10"}},
			{name: "every server absent", err: serverAbsent},
			{name: "sibling fails", err: listingFailed, want: listingFailed},
			{name: "sibling answers in part", listed: []string{"worker-10"}, err: &runtime.PartialListError{Err: listingFailed}, want: listingFailed},
			{name: "sibling holds the name", listed: []string{"worker-1"}, want: errRuntimeNameHeld},
		} {
			t.Run(composite.name+"/"+tc.name, func(t *testing.T) {
				absent, sibling := backend(nil, serverAbsent), backend(tc.listed, tc.err)
				for _, sp := range []runtime.Provider{composite.join(absent, sibling), composite.join(sibling, absent)} {
					if err := confirmRestartRuntimeReleased(context.Background(), sp, "worker-1"); !errors.Is(err, tc.want) {
						t.Errorf("confirmRestartRuntimeReleased = %v, want %v", err, tc.want)
					}
				}
			})
		}
	}
}
