package workspacesvc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/testutil"
)

// bridgeService is a proxy_process service, "bridge", whose child is this test
// binary's stand-in service.
func bridgeService(t *testing.T) config.Service {
	t.Helper()
	t.Setenv("GC_SERVICE_HELPER", "1")
	setHelperPassthrough(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return config.Service{
		Name: "bridge",
		Kind: "proxy_process",
		Process: config.ServiceProcessConfig{
			Command:    []string{exe, "-test.run=^TestProxyProcessHelper$", "--"},
			HealthPath: "/healthz",
		},
	}
}

// newSocketDirCity loads the services into a city whose temp root is the
// test's own.
func newSocketDirCity(t *testing.T, services ...config.Service) *Manager {
	t.Helper()
	t.Setenv("TMPDIR", testutil.ShortTempDir(t, "gcsd-"))
	mgr := NewManager(&testRuntime{
		cityPath: t.TempDir(),
		cityName: "test-city",
		cfg:      &config.City{Services: services},
		sp:       runtime.NewFake(),
		store:    beads.NewMemStore(),
	})
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return mgr
}

func bridgeInstance(t *testing.T, mgr *Manager) *proxyProcessInstance {
	t.Helper()
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()
	inst, ok := mgr.entries["bridge"].inst.(*proxyProcessInstance)
	if !ok {
		t.Fatal("bridge has no proxy_process instance")
	}
	return inst
}

func requireServiceReady(t *testing.T, mgr *Manager) {
	t.Helper()
	status, _ := mgr.Get("bridge")
	if status.LocalState == "ready" {
		return
	}
	log, _ := os.ReadFile(filepath.Join(mgr.rt.CityPath(), ".gc", "services", "bridge", "logs", "service.log"))
	t.Fatalf("service state = %q, want ready (reason %q)\nservice log:\n%s", status.LocalState, status.Reason, log)
}

// endChild ends the service's child process, which this test's manager
// started, and returns when the instance has seen it end.
func endChild(t *testing.T, inst *proxyProcessInstance) {
	t.Helper()
	inst.mu.Lock()
	cmd, done := inst.cmd, inst.doneCh
	inst.mu.Unlock()
	if cmd == nil {
		t.Fatal("the service has no running child")
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("end the service's child: %v", err)
	}
	<-done
}

// tickAtRestart runs the pass in which the instance's next restart is due.
func tickAtRestart(t *testing.T, mgr *Manager, inst *proxyProcessInstance) {
	t.Helper()
	inst.mu.Lock()
	due := inst.nextRestart
	inst.mu.Unlock()
	mgr.Tick(t.Context(), due)
}

func TestServiceComesBackAfterItsSocketDirIsRemoved(t *testing.T) {
	mgr := newSocketDirCity(t, bridgeService(t))
	inst := bridgeInstance(t, mgr)
	dir := filepath.Dir(inst.socketPath)
	if err := os.RemoveAll(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	endChild(t, inst)

	tickAtRestart(t, mgr, inst)

	requireServiceReady(t, mgr)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("socket directory mode = %o, want 700", got)
	}
	if _, err := os.Stat(inst.socketPath + socketHoldSuffix); err != nil {
		t.Errorf("the restarted service does not hold its socket directory: %v", err)
	}
}

func TestServiceSaysThatItsSocketDirCannotBeMade(t *testing.T) {
	mgr := newSocketDirCity(t, bridgeService(t))
	inst := bridgeInstance(t, mgr)
	dir := filepath.Dir(inst.socketPath)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	endChild(t, inst)

	tickAtRestart(t, mgr, inst)

	status, _ := mgr.Get("bridge")
	if status.LocalState != "degraded" {
		t.Fatalf("service state = %q, want degraded", status.LocalState)
	}
	for _, want := range []string{"socket directory", dir, syscall.ENOTDIR.Error()} {
		if !strings.Contains(status.Reason, want) {
			t.Errorf("reason = %q, want it to say %q", status.Reason, want)
		}
	}

	// The restart after that tries again.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	tickAtRestart(t, mgr, inst)
	requireServiceReady(t, mgr)
}

// A service that can never be set up is tried again on every pass, and each
// try cleans up after itself. That must not take the directory from a service
// whose child has ended and has removed its own socket.
func TestAServiceThatNeverStartsLeavesTheSocketDirToOthers(t *testing.T) {
	mgr := newSocketDirCity(t, bridgeService(t), config.Service{
		Name:    "doomed",
		Kind:    "proxy_process",
		Process: config.ServiceProcessConfig{Command: []string{"/this/binary/does/not/exist"}},
	})
	inst := bridgeInstance(t, mgr)
	endChild(t, inst)
	if err := os.Remove(inst.socketPath); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	inst.mu.Lock()
	inst.nextRestart = now.Add(3 * time.Second)
	inst.mu.Unlock()

	mgr.Tick(t.Context(), now.Add(2*time.Second)) // only the other service's try is due
	if _, err := os.Stat(filepath.Dir(inst.socketPath)); err != nil {
		t.Errorf("the other service's try took the directory: %v", err)
	}
	mgr.Tick(t.Context(), now.Add(4*time.Second))
	requireServiceReady(t, mgr)
}

// Another gc process that served the city removes the directory when it finds
// it empty. A child that is about to bind its socket has no file there yet.
func TestAnotherProcessCannotTakeTheSocketDirBeforeTheBind(t *testing.T) {
	svc := bridgeService(t)
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	svc.Process.Command = append([]string{"sh", "-c", `read -r _ < "$0"; exec "$@"`, gate}, svc.Process.Command...)
	removed := make(chan error, 1)
	go func() {
		// Opening the gate waits until the child runs, and it holds the child
		// before its bind.
		held, err := os.OpenFile(gate, os.O_WRONLY, 0)
		if err != nil {
			removed <- err
			return
		}
		dirs, err := filepath.Glob(filepath.Join(os.TempDir(), "gcsvc-*", "*"))
		if err == nil && len(dirs) != 1 {
			err = errors.New("found no single socket directory")
		}
		if err == nil {
			err = os.Remove(dirs[0])
		}
		removed <- err
		_ = held.Close()
	}()

	mgr := newSocketDirCity(t, svc)

	requireServiceReady(t, mgr)
	if err := <-removed; !errors.Is(err, syscall.ENOTEMPTY) {
		t.Errorf("removing the directory: %v, want %v", err, syscall.ENOTEMPTY)
	}
}

func TestServiceNamesASocketDirThatWentDuringItsStart(t *testing.T) {
	svc := bridgeService(t)
	svc.Process.Command = []string{"sh", "-c", `dir=$(dirname "$GC_SERVICE_SOCKET"); mv "$dir" "$dir.moved"; exit 1`}
	mgr := newSocketDirCity(t, svc)
	status, _ := mgr.Get("bridge")
	for _, want := range []string{"socket directory", "is missing", errProxyProcessExitedEarly.Error()} {
		if !strings.Contains(status.Reason, want) {
			t.Errorf("reason = %q, want it to say %q", status.Reason, want)
		}
	}
}

// Another process may remove the directory after it is made and before the
// hold is in it.
func TestSocketDirIsMadeAgainWhenItGoesBeforeItsHold(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removed int
		wantErr error
	}{
		{"once", 1, nil},
		{"every time", socketDirTries, os.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "root", "city")
			tries := 0
			err := inSocketDir(dir, func() error {
				tries++
				if tries <= tc.removed {
					if err := os.Remove(dir); err != nil {
						t.Fatal(err)
					}
				}
				return os.WriteFile(filepath.Join(dir, "hold"), nil, 0o600)
			})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), dir) {
				t.Errorf("err = %v, want it to name %s", err, dir)
			}
		})
	}
}
