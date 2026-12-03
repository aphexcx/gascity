//go:build (linux && !android) || (darwin && !ios)

package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// testSupervisorRun is one runSupervisor started in-process for a test.
type testSupervisorRun struct {
	gcHome string
	port   string
	stdout *lockedBuffer
	stderr *lockedBuffer
	sigCh  chan<- os.Signal
	done   chan int
}

// startTestSupervisor writes supervisor.toml from extra (appended to a
// [supervisor] table that sets a free loopback port), starts runSupervisor,
// and waits for its READY=1 notification, which it sends once its listeners
// are serving.
func startTestSupervisor(t *testing.T, extra string) *testSupervisorRun {
	t.Helper()
	gcHome := shortTempDir(t, "gc-home-")
	t.Setenv("GC_HOME", gcHome)
	port := writeTestSupervisorConfig(t, extra)
	return runTestSupervisor(t, gcHome, port)
}

// writeTestSupervisorConfig writes supervisor.toml under GC_HOME with a free
// loopback port plus extra, and returns the port.
func writeTestSupervisorConfig(t *testing.T, extra string) string {
	t.Helper()
	port := freeLoopbackPort(t)
	cfg := "[supervisor]\nport = " + port + "\npatrol_interval = \"100ms\"\n" + extra
	if err := os.WriteFile(supervisor.ConfigPath(), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return port
}

// runTestSupervisor starts runSupervisor on gcHome (already GC_HOME, with its
// supervisor.toml written) in a fresh runtime folder, and returns once it is
// READY or has exited.
func runTestSupervisor(t *testing.T, gcHome, port string) *testSupervisorRun {
	t.Helper()
	run := &testSupervisorRun{
		gcHome: gcHome,
		port:   port,
		stdout: &lockedBuffer{},
		stderr: &lockedBuffer{},
		done:   make(chan int, 1),
	}
	t.Setenv("XDG_RUNTIME_DIR", shortTempDir(t, "gc-run-"))
	t.Setenv(apisocket.EnvVar, "")

	notifyPath := filepath.Join(shortTempDir(t, "gc-sdn-"), "notify.sock")
	notifyConn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listening on notify socket: %v", err)
	}
	t.Cleanup(func() { _ = notifyConn.Close() })
	t.Setenv("NOTIFY_SOCKET", notifyPath)

	sigChReady := make(chan chan<- os.Signal, 1)
	oldSignalNotify := supervisorSignalNotify
	supervisorSignalNotify = func(c chan<- os.Signal, _ ...os.Signal) { sigChReady <- c }
	t.Cleanup(func() { supervisorSignalNotify = oldSignalNotify })

	go func() { run.done <- runSupervisor(run.stdout, run.stderr) }()

	select {
	case run.sigCh = <-sigChReady:
	case code := <-run.done:
		run.done <- code
		return run
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for the supervisor; stdout=%q stderr=%q", run.stdout.String(), run.stderr.String())
	}
	deadline := time.Now().Add(15 * time.Second)
	buf := make([]byte, 256)
	for {
		if err := notifyConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		n, err := notifyConn.Read(buf)
		if err == nil && string(buf[:n]) == "READY=1" {
			break
		}
		select {
		case code := <-run.done:
			run.done <- code
			return run
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for READY=1: %v; stdout=%q stderr=%q", err, run.stdout.String(), run.stderr.String())
		}
	}
	t.Cleanup(func() { run.stop(t) })
	return run
}

// stop signals the supervisor and returns its exit code.
func (r *testSupervisorRun) stop(t *testing.T) int {
	t.Helper()
	if r.sigCh != nil {
		select {
		case r.sigCh <- syscall.SIGTERM:
		default:
		}
		r.sigCh = nil
	}
	select {
	case code := <-r.done:
		r.done <- code
		return code
	case <-time.After(20 * time.Second):
		t.Fatalf("runSupervisor did not exit; stdout=%q stderr=%q", r.stdout.String(), r.stderr.String())
		return -1
	}
}

func (r *testSupervisorRun) socketPath() string {
	return apisocket.Path(apisocket.SupervisorFolder(r.gcHome))
}

func portAnswers(port string) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func TestRunSupervisorServesItsAPIOnAnOwnerOnlySocket(t *testing.T) {
	run := startTestSupervisor(t, "legacy_tcp_listener = false\n")
	path := run.socketPath()

	folder, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("socket folder: %v; stderr=%q", err, run.stderr.String())
	}
	if got := folder.Mode().Perm(); got != 0o700 {
		t.Fatalf("socket folder mode = %o, want 700", got)
	}
	sock, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	if sock.Mode()&os.ModeSocket == 0 || sock.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %s, want a 0600 socket", sock.Mode())
	}
	if _, err := api.NewSocketClient(path).ListCities(); err != nil {
		t.Fatalf("ListCities over the socket: %v; stderr=%q", err, run.stderr.String())
	}
	if got := os.Getenv(apisocket.EnvVar); got != path {
		t.Fatalf("%s while the supervisor runs = %q, want %q (its services, orders and sessions inherit it)", apisocket.EnvVar, got, path)
	}
	if !strings.Contains(run.stdout.String(), path) {
		t.Fatalf("stdout = %q, want it to name the socket", run.stdout.String())
	}
	if strings.Contains(run.stderr.String(), "legacy_tcp_listener") {
		t.Fatalf("stderr = %q, want no legacy warning with the listener off", run.stderr.String())
	}
	if code := run.stop(t); code != 0 {
		t.Fatalf("runSupervisor exit = %d; stderr=%q", code, run.stderr.String())
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket left behind after a clean stop (lstat err %v)", err)
	}
}

func TestRunSupervisorWithTheTCPListenerOffListensOnNoPort(t *testing.T) {
	run := startTestSupervisor(t, "legacy_tcp_listener = false\n")
	if portAnswers(run.port) {
		t.Fatalf("something answers on the supervisor's port %s with legacy_tcp_listener = false", run.port)
	}
	if strings.Contains(run.stdout.String(), "listening on http://") {
		t.Fatalf("stdout = %q, want no TCP listener announced", run.stdout.String())
	}
}

func TestRunSupervisorKeepsTheTCPListenerByDefault(t *testing.T) {
	run := startTestSupervisor(t, "")
	if !portAnswers(run.port) {
		t.Fatalf("nothing answers on the supervisor's port %s with the setting absent; stderr=%q", run.port, run.stderr.String())
	}
	if _, err := api.NewClient("http://127.0.0.1:" + run.port).ListCities(); err != nil {
		t.Fatalf("ListCities over TCP: %v", err)
	}
	if _, err := api.NewSocketClient(run.socketPath()).ListCities(); err != nil {
		t.Fatalf("ListCities over the socket beside TCP: %v", err)
	}
	if !strings.Contains(run.stderr.String(), "legacy_tcp_listener") {
		t.Fatalf("stderr = %q, want the warning that names legacy_tcp_listener", run.stderr.String())
	}
}

func TestRunSupervisorRefusesAnAPIFolderOtherAccountsCanOpen(t *testing.T) {
	gcHome := shortTempDir(t, "gc-home-")
	folder := apisocket.SupervisorFolder(gcHome)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_HOME", gcHome)
	t.Setenv("XDG_RUNTIME_DIR", shortTempDir(t, "gc-run-"))
	port := freeLoopbackPort(t)
	if err := os.WriteFile(supervisor.ConfigPath(), []byte("[supervisor]\nport = "+port+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldSignalNotify := supervisorSignalNotify
	supervisorSignalNotify = func(chan<- os.Signal, ...os.Signal) {}
	t.Cleanup(func() { supervisorSignalNotify = oldSignalNotify })

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- runSupervisor(&stdout, &stderr) }()
	select {
	case code := <-done:
		if code == 0 {
			t.Fatalf("runSupervisor exit = 0 with a 755 API folder, want a refusal; stdout=%q", stdout.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("runSupervisor kept running with a 755 API folder; stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), folder) || !strings.Contains(stderr.String(), "chmod 700") {
		t.Fatalf("stderr = %q, want it to name the folder and the fix", stderr.String())
	}
	if portAnswers(port) {
		t.Fatalf("a refused start left the TCP port %s listening", port)
	}
}
