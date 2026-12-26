package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// TestDefaultClientTimeoutAccommodatesFederatedReads guards the ceiling that
// governs the control-plane read paths. ListBeads/GetBead/GetStatus/
// ListMailInbox pass context.Background(), so the HTTP client's overall timeout
// is their only deadline. Those endpoints federate the city store plus every
// rig store, and a dolt-backed rig store can take several seconds; a too-tight
// ceiling false-times-out healthy-but-slow federated reads. 10s was too tight
// once a federated read measured ~10s — keep meaningful headroom over the
// federated read cost.
func TestDefaultClientTimeoutAccommodatesFederatedReads(t *testing.T) {
	const minFederatedReadBudget = 30 * time.Second
	if defaultClientTimeout < minFederatedReadBudget {
		t.Fatalf("defaultClientTimeout = %v, want >= %v to cover federated multi-store control-plane reads",
			defaultClientTimeout, minFederatedReadBudget)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A restart waits for the service's running calls, for up to the longest
// drain_timeout. The command must not report a failure in the meantime.
func TestRestartServiceWaitsForTheLongestDrainTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newClientVia("http://127.0.0.1:1", "demo", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-time.After(config.MaxServiceDrainTimeout):
			case <-r.Context().Done():
				return nil, context.Cause(r.Context())
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"status":"ok","action":"restart","service":"chat"}`)),
				Request:    r,
			}, nil
		}))
		if err := client.RestartService("chat"); err != nil {
			t.Errorf("RestartService: %v", err)
		}
	})
}
