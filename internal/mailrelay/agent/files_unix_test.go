//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A named pipe is not a regular file: the send refuses it before it opens
// it, so a pipe with no writer cannot hang the send.
func TestSendRefusesAPipeAsAFile(t *testing.T) {
	hub, _ := pair(t)
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refusedSend(t, hub, bodySentinel, []string{pipe}); !strings.Contains(err.Error(), "is not a regular file") {
		t.Fatalf("refusal %q", err)
	}
}

// pathMax returns the length in bytes of the shortest path under dir that
// the file system refuses as too long.
func pathMax(t *testing.T, dir string) int {
	t.Helper()
	probe := filepath.Join(dir, "probe")
	defer func() { _ = os.RemoveAll(probe) }()
	deep := probe
	if err := os.Mkdir(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	component := strings.Repeat("p", 200)
	for {
		err := os.Mkdir(filepath.Join(deep, component), 0o700)
		if err == nil {
			deep = filepath.Join(deep, component)
			continue
		}
		if !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatal(err)
		}
		break
	}
	// The longest name that still fits in deep.
	lo, hi := 0, len(component)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		f, err := os.Create(filepath.Join(deep, strings.Repeat("q", mid)))
		switch {
		case err == nil:
			_ = f.Close()
			lo = mid
		case errors.Is(err, syscall.ENAMETOOLONG):
			hi = mid - 1
		default:
			t.Fatal(err)
		}
	}
	return len(deep) + 1 + lo + 1
}

// healthAnswer asks the agent's health path over its Unix socket and
// returns the answer's header, its body and the status it holds.
func healthAnswer(t *testing.T, socket string) (http.Header, string, Status) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
	resp, err := client.Get("http://agent/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var s Status
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatal(err)
	}
	return resp.Header, string(body), s
}

// A save that fails part way through a mail names no local path, in the
// log, in /healthz or in its health header (read 4's sequence: the file
// system refuses the path of the second of two files as too long).
func TestAFailedSaveNamesNoPath(t *testing.T) {
	hub, alpha := pair(t)
	limit := pathMax(t, alpha.dir)
	// A state folder long enough that the second file's path is refused
	// while the first file's, and every path of the agent's own state, fits.
	target := limit - 150
	state := filepath.Join(alpha.dir, "state")
	for target-len(state) >= 2 {
		state = filepath.Join(state, strings.Repeat("s", min(200, target-len(state)-1)))
	}
	alpha.settings.StateDir = state
	socket := shortSocket(t)
	alpha.settings.Socket = socket
	second := strings.Repeat("n", maxFileName)
	files := []attachment{attach("a.txt", []byte("first")), attach(second, []byte("second"))}
	rel := newScriptedRelay()
	rel.add(1, seal(t, hub, alpha, "M1", time.Now(), filesMail("M1", carryFiles(bodySentinel, "M1", files))))
	city := newCityAPI(t, "alpha", "reader")
	deps := alpha.deps(rel.transport(), city.transport())
	deps.Sleep = nil
	run := start(t, alpha.settings, deps)
	failed := awaitAny(t, alpha.log, "files-failed ", "state-failed ")
	// The agent reports a failed save before it waits to try the mail
	// again, so by its next ask the health answer carries the report.
	asks := len(alpha.log.lines("ask "))
	awaitLog(t, alpha.log, "the next ask", func() bool { return len(alpha.log.lines("ask ")) > asks })
	header, body, status := healthAnswer(t, socket)
	run.stop(t)
	if !strings.Contains(failed, "file name too long") || !strings.Contains(status.Degraded, "file name too long") {
		t.Fatalf("the save did not fail on the second file's path: %q, %q", failed, status.Degraded)
	}
	reason := header.Get("X-GC-Health-Reason")
	if header.Get("X-GC-Health") != "degraded" || reason == "" {
		t.Fatalf("health header %v", header)
	}
	for where, text := range map[string]string{"the log": alpha.log.String(), "/healthz": body, "the health header": reason} {
		for _, secret := range []string{alpha.dir, filepath.Base(state), filesDir + string(filepath.Separator), partialPrefix, second} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries %.40q: %.300q", where, secret, text)
			}
		}
	}
}
