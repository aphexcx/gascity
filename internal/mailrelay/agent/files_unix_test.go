//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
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
// log, in /healthz or in its health header (read 4's sequence: the path of the
// second of two files is too long, under its own name and under the plain one).
func TestAFailedSaveNamesNoPath(t *testing.T) {
	hub, alpha := pair(t)
	alpha.settings.StateDir = filepath.Join(alpha.dir, "state-folder-sentinel")
	second := strings.Repeat("n", maxFileName)
	refuseCreates(t, syscall.ENAMETOOLONG, func(name string) bool { return name == second || name == unnamedFile })
	socket := shortSocket(t)
	alpha.settings.Socket = socket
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
		for _, secret := range []string{alpha.dir, filepath.Base(alpha.settings.StateDir), filesDir + string(filepath.Separator), partialPrefix, second} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carries %.40q: %.300q", where, secret, text)
			}
		}
	}
}
