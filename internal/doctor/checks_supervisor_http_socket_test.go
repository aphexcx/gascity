//go:build (linux && !android) || (darwin && !ios)

package doctor

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/supervisor"
	"github.com/gastownhall/gascity/internal/testutil"
)

// supervisorHomeWithTCPOff points GC_HOME at a fresh folder whose
// supervisor.toml turns the TCP listener off; nothing listens on its port.
func supervisorHomeWithTCPOff(t *testing.T) string {
	t.Helper()
	gcHome := testutil.ShortTempDir(t, "gfdoc-")
	t.Setenv("GC_HOME", gcHome)
	if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nport = 1\nlegacy_tcp_listener = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return gcHome
}

func TestSupervisorHTTPCheckReachesTheAPISocketWithTCPOff(t *testing.T) {
	gcHome := supervisorHomeWithTCPOff(t)
	lis, path, err := apisocket.Listen(apisocket.SupervisorFolder(gcHome), nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/cities" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	})}
	go srv.Serve(lis) //nolint:errcheck
	t.Cleanup(func() { _ = srv.Close() })

	r := NewSupervisorHTTPCheck(true).Run(&CheckContext{})
	if r.Status != StatusOK {
		t.Fatalf("status = %d, want OK over the socket; msg = %s", r.Status, r.Message)
	}
	if !strings.Contains(r.Message, path) {
		t.Fatalf("message = %q, want it to name the socket that answered (%s)", r.Message, path)
	}
}

func TestSupervisorHTTPCheckNamesTheSocketAndTheSettingWhenNeitherServes(t *testing.T) {
	supervisorHomeWithTCPOff(t)

	r := NewSupervisorHTTPCheck(true).Run(&CheckContext{})
	if r.Status != StatusError {
		t.Fatalf("status = %d, want Error with no socket and the TCP listener off; msg = %s", r.Status, r.Message)
	}
	if !strings.Contains(r.Message, "legacy_tcp_listener") || strings.Contains(r.Message, "port 1") {
		t.Fatalf("message = %q, want the socket and the setting named, not a port that is off", r.Message)
	}
}
