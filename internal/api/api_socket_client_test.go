//go:build (linux && !android) || (darwin && !ios)

package api

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/testutil"
)

func TestSocketClientListsCitiesThroughTheSocket(t *testing.T) {
	state := newFakeState(t)
	path := serveOnSocketOnly(t, NewSupervisorMux(&stateCityResolver{state: state}, nil, false, "test", "", time.Now()))

	cities, err := NewSocketClient(path).ListCities()
	if err != nil {
		t.Fatalf("ListCities over the socket: %v", err)
	}
	if len(cities) != 1 || cities[0].Name != state.CityName() {
		t.Fatalf("cities = %+v, want the one city %q", cities, state.CityName())
	}
}

func TestCityScopedSocketClientReadsACityThroughTheSocket(t *testing.T) {
	state := newFakeState(t)
	path := serveOnSocketOnly(t, NewSupervisorMux(&stateCityResolver{state: state}, nil, false, "test", "", time.Now()))

	if _, err := NewCityScopedSocketClient(path, state.CityName()).ListRigs(); err != nil {
		t.Fatalf("ListRigs over the socket: %v", err)
	}
}

func TestSocketClientStreamsEventsThroughTheSocket(t *testing.T) {
	seen := make(chan string, 1)
	lis, path, err := apisocket.Listen(filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api"), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		http.Error(w, "no stream here", http.StatusNotFound)
	}), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(lis) //nolint:errcheck
	t.Cleanup(func() { _ = srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, _, _ = NewCityScopedSocketClient(path, "alpha").waitForEventOnce(ctx, "req-1", "x.ok", "x", "", nil)
	select {
	case got := <-seen:
		if got != "/v0/city/alpha/events/stream" {
			t.Fatalf("stream path over the socket = %q", got)
		}
	default:
		t.Fatal("the event stream did not travel over the socket")
	}
}

func TestSocketCallerIsAuditedAsLoopback(t *testing.T) {
	ctx := markLocalSocketConn(context.Background(), &net.UnixConn{})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v0/cities", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.RemoteAddr = ""
	if got := requestRemoteAddrClass(req); got != "loopback" {
		t.Fatalf("audit class of a socket caller = %q, want loopback", got)
	}
	tcp, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost/v0/cities", nil)
	tcp.RemoteAddr = "198.51.100.10:9000"
	if got := requestRemoteAddrClass(tcp); got != "public" {
		t.Fatalf("audit class of a public TCP caller = %q, want public", got)
	}
}
