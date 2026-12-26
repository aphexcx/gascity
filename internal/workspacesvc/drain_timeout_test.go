package workspacesvc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// statedDrain is the drain_timeout of the service in a statedCity.
const statedDrain = 5 * time.Minute

// statedService is a proxy_process service "chat" that states drain. Another
// hostname makes its definition differ from the one that is running.
func statedService(drain time.Duration, hostname string) config.Service {
	return config.Service{
		Name:         "chat",
		Kind:         "proxy_process",
		DrainTimeout: drain.String(),
		Publication:  config.ServicePublicationConfig{Visibility: "public", Hostname: hostname},
	}
}

// newStatedCity is a stand-in city whose one service states drain.
func newStatedCity(t *testing.T, drain time.Duration, handle func(s *standInService, w http.ResponseWriter, r *http.Request)) *standInCity {
	t.Helper()
	c := newStandInCity(t, nil, handle)
	c.mgr.startProxyProcess = func(_ context.Context, _ RuntimeContext, svc config.Service, _ Status) (Instance, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		s := &standInService{name: svc.Name, generation: len(c.built[svc.Name]) + 1, handle: handle}
		c.built[svc.Name] = append(c.built[svc.Name], s)
		return s, nil
	}
	c.rt.cfg = &config.City{Services: []config.Service{statedService(drain, "")}}
	if err := c.mgr.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return c
}

// callOfLength answers after length, or says why it was canceled before that.
func callOfLength(length time.Duration) func(s *standInService, w http.ResponseWriter, r *http.Request) {
	return func(s *standInService, w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(length):
			answerGeneration(s, w)
		case <-r.Context().Done():
			http.Error(w, context.Cause(r.Context()).Error(), http.StatusBadGateway)
		}
	}
}

// replacement is one road that ends a service's instance while the city runs.
type replacement struct {
	name string
	run  func(c *standInCity) error
	// callerWaits is how long the road holds its caller while a call runs on.
	callerWaits func(callRuns time.Duration) time.Duration
}

func replacements() []replacement {
	// The city's controller loop makes these, so they must give it back.
	loopWaits := func(callRuns time.Duration) time.Duration { return min(callRuns, serviceDrainTimeout) }
	return []replacement{
		{
			name:        "Restart",
			run:         func(c *standInCity) error { return c.mgr.Restart("chat") },
			callerWaits: func(callRuns time.Duration) time.Duration { return callRuns },
		},
		{
			name: "Reload that changes the service",
			run: func(c *standInCity) error {
				changed := c.rt.cfg.Services[0]
				changed.Publication.Hostname = "changed"
				c.rt.cfg = &config.City{Services: []config.Service{changed}}
				return c.mgr.Reload()
			},
			callerWaits: loopWaits,
		},
		{
			name: "Reload that removes the service",
			run: func(c *standInCity) error {
				c.rt.cfg = &config.City{}
				return c.mgr.Reload()
			},
			callerWaits: loopWaits,
		},
		{
			name: "Tick that swaps the instance",
			run: func(c *standInCity) error {
				// The process was started with a public URL that is out of date.
				c.mgr.mu.Lock()
				c.mgr.entries["chat"].status.URL = "https://old.example.com"
				c.mgr.mu.Unlock()
				c.mgr.Tick(context.Background(), time.Now().UTC())
				if n := len(c.instances()); n != 2 {
					return fmt.Errorf("the Tick left %d generations built, want a swap", n)
				}
				return nil
			},
			callerWaits: loopWaits,
		},
	}
}

func TestACallInsideItsServicesDrainTimeoutFinishes(t *testing.T) {
	const callRuns = 4 * time.Minute
	for _, road := range replacements() {
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStatedCity(t, statedDrain, callOfLength(callRuns))
				slow := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
				synctest.Wait()
				began := time.Now()
				if err := road.run(c); err != nil {
					t.Errorf("%s: %v", road.name, err)
				}
				if took, want := time.Since(began), road.callerWaits(callRuns); took != want {
					t.Errorf("the caller was held for %s, want %s", took, want)
				}
				if got := <-slow; got.code != http.StatusOK || got.body != "generation 1" {
					t.Errorf("running call = %+v after %s, want its own answer", got, time.Since(began))
				}
				synctest.Wait()
				if took := time.Since(began); took != callRuns {
					t.Errorf("the call and its instance ended after %s, want %s", took, callRuns)
				}
				if first := c.instance("chat", 1); !first.closed.Load() || first.runningAtClose.Load() != 0 {
					t.Errorf("old instance: closed %v, calls inside at close %d", first.closed.Load(), first.runningAtClose.Load())
				}
			})
		})
	}
}

func TestACallBeyondItsServicesDrainTimeoutIsCanceled(t *testing.T) {
	for _, road := range replacements() {
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStatedCity(t, statedDrain, callOfLength(time.Hour))
				hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
				synctest.Wait()
				began := time.Now()
				if err := road.run(c); err != nil {
					t.Errorf("%s: %v", road.name, err)
				}
				if got := <-hung; got.code != http.StatusBadGateway || got.body != errServiceEnded.Error() {
					t.Errorf("hung call = %+v, want it canceled because %q", got, errServiceEnded)
				}
				synctest.Wait()
				if took := time.Since(began); took != statedDrain {
					t.Errorf("the hung call was canceled after %s, want %s", took, statedDrain)
				}
				if !c.instance("chat", 1).closed.Load() {
					t.Error("the old instance was not closed")
				}
			})
		})
	}
}

func TestAServiceMayStateAShorterDrainTimeout(t *testing.T) {
	const short = 2 * time.Second
	roads := append(replacements(), replacement{name: "Close", run: func(c *standInCity) error { return c.mgr.Close() }})
	for _, road := range roads {
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStatedCity(t, short, callOfLength(time.Hour))
				hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
				synctest.Wait()
				began := time.Now()
				if err := road.run(c); err != nil {
					t.Errorf("%s: %v", road.name, err)
				}
				if took := time.Since(began); took != short {
					t.Errorf("%s took %s, want %s", road.name, took, short)
				}
				<-hung
				if !c.instance("chat", 1).closed.Load() {
					t.Error("the old instance was not closed when its ending returned")
				}
			})
		})
	}
}

// A city's stop has the supervisor's time, which no service may lengthen.
func TestACitysStopIsBoundedWhateverAServiceStates(t *testing.T) {
	stop := func(t *testing.T, c *standInCity) {
		t.Helper()
		began := time.Now()
		if err := c.mgr.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if took := time.Since(began); took != serviceDrainTimeout {
			t.Errorf("Close took %s, want %s", took, serviceDrainTimeout)
		}
		for _, s := range c.instances() {
			if n := s.closes.Load(); n != 1 {
				t.Errorf("generation %d was closed %d times by the end of the city's stop, want once", s.generation, n)
			}
		}
	}
	wantCut := func(t *testing.T, got callResult) {
		t.Helper()
		if got.code != http.StatusBadGateway || got.body != errServiceEnded.Error() {
			t.Errorf("running call = %+v, want it canceled because %q", got, errServiceEnded)
		}
	}
	t.Run("a call in a serving instance", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newStatedCity(t, statedDrain, callOfLength(time.Hour))
			hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
			synctest.Wait()
			stop(t, c)
			wantCut(t, <-hung)
		})
	})
	t.Run("a call left over from a reload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newStatedCity(t, statedDrain, callOfLength(time.Hour))
			hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
			synctest.Wait()
			c.rt.cfg = &config.City{Services: []config.Service{statedService(statedDrain, "changed")}}
			if err := c.mgr.Reload(); err != nil {
				t.Errorf("Reload: %v", err)
			}
			stop(t, c)
			wantCut(t, <-hung)
		})
	})
	t.Run("a restart that waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newStatedCity(t, statedDrain, callOfLength(time.Hour))
			hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
			synctest.Wait()
			restarted := inBackground(func() error { return c.mgr.Restart("chat") })
			mustNotHoldTheManager(t, c.mgr)
			stop(t, c)
			wantCut(t, <-hung)
			if err := <-restarted; err == nil {
				t.Error("the restart reported success although the city was stopped")
			}
			if n := len(c.instances()); n != 1 {
				t.Errorf("%d generations built, want no new one after the stop", n)
			}
		})
	})
}

// mustNotHoldTheManager fails the test when the operation under way keeps every
// other one waiting. It asks the lock itself: under a fake clock, a Tick that
// waits for the lock would hang the test instead of failing it.
func mustNotHoldTheManager(t *testing.T, mgr *Manager) {
	t.Helper()
	synctest.Wait()
	if !mgr.opMu.TryLock() {
		t.Error("waiting for running calls holds up every other Tick, Reload, Restart and Close")
		// The bubble's other goroutines must end before the test may.
		<-time.After(2 * time.Hour)
		t.FailNow()
	}
	mgr.opMu.Unlock()
}

// The controller loop waits in place for a while. A stop that comes in that time,
// or another service's restart, must not wait for it.
func TestAReloadOrTickThatWaitsDoesNotHoldUpAStop(t *testing.T) {
	for _, road := range replacements() {
		if road.name == "Restart" {
			continue // TestACitysStopIsBoundedWhateverAServiceStates has it
		}
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStatedCity(t, statedDrain, callOfLength(time.Hour))
				hung := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
				synctest.Wait()
				waiting := inBackground(func() error { return road.run(c) })
				<-time.After(serviceDrainTimeout / 2)
				mustNotHoldTheManager(t, c.mgr)
				began := time.Now()
				if err := c.mgr.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
				if took := time.Since(began); took != serviceDrainTimeout {
					t.Errorf("Close took %s, want %s", took, serviceDrainTimeout)
				}
				if got := <-hung; got.body != errServiceEnded.Error() {
					t.Errorf("hung call = %+v, want it canceled because %q", got, errServiceEnded)
				}
				if err := <-waiting; err != nil {
					t.Errorf("%s: %v", road.name, err)
				}
			})
		})
	}
}

// The pack version that brings a longer drain timeout is itself loaded by a
// reload that ends the version before it.
func TestAReloadThatRaisesTheDrainTimeoutUsesTheNewOne(t *testing.T) {
	const callRuns = 4 * time.Minute
	synctest.Test(t, func(t *testing.T) {
		c := newStatedCity(t, 2*time.Second, callOfLength(callRuns))
		slow := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
		synctest.Wait()
		c.rt.cfg = &config.City{Services: []config.Service{statedService(statedDrain, "")}}
		if err := c.mgr.Reload(); err != nil {
			t.Errorf("Reload: %v", err)
		}
		if got := <-slow; got.code != http.StatusOK || got.body != "generation 1" {
			t.Errorf("running call = %+v, want its own answer", got)
		}
	})
}

// Sockets of one city share a directory. The end of one service must not take
// it from another one that is about to bind its socket there.
func TestSocketDirStaysUntilItsLastSocketIsGone(t *testing.T) {
	city := t.TempDir()
	first, err := allocateProxyProcessSocketPath(city, "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := allocateProxyProcessSocketPath(city, "second")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(first)
	for range 2 { // a Close that failed is tried again
		if err := cleanupProxyProcessSocketPath(first); err != nil {
			t.Errorf("clean up the first socket: %v", err)
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("the second service's socket has no directory any more: %v", err)
	}
	if err := cleanupProxyProcessSocketPath(second); err != nil {
		t.Errorf("clean up the second socket: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory outlived its last socket: %v", err)
	}
}

func TestOthersGoOnWhileARestartWaits(t *testing.T) {
	const callRuns = 4 * time.Minute
	synctest.Test(t, func(t *testing.T) {
		c := newStatedCity(t, statedDrain, callOfLength(callRuns))
		slow := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
		synctest.Wait()
		began := time.Now()
		first := inBackground(func() error { return c.mgr.Restart("chat") })
		mustNotHoldTheManager(t, c.mgr)

		second := inBackground(func() error { return c.mgr.Restart("chat") })
		c.mgr.Tick(context.Background(), time.Now().UTC())
		if err := c.mgr.Reload(); err != nil {
			t.Errorf("Reload: %v", err)
		}
		if took := time.Since(began); took != 0 {
			t.Errorf("a Tick and a Reload took %s beside the restart", took)
		}
		if status, _ := c.mgr.Get("chat"); status.State != "stopping" || status.Reason != "service_restarting" {
			t.Errorf("status during the restart = %s (%s), want stopping (service_restarting)", status.State, status.Reason)
		}
		want := callResult{handled: true, code: http.StatusServiceUnavailable, notForwarded: true, body: "service unavailable: service_restarting"}
		if got := callService(c.mgr, "chat", "/new"); got != want {
			t.Errorf("new call during the restart = %+v, want %+v", got, want)
		}

		if got := <-slow; got.code != http.StatusOK || got.body != "generation 1" {
			t.Errorf("running call = %+v, want its own answer", got)
		}
		if err := errors.Join(<-first, <-second); err != nil {
			t.Errorf("Restart: %v", err)
		}
		if n := len(c.instances()); n != 2 {
			t.Errorf("%d generations built, want one new instance for both restarts", n)
		}
		if status, _ := c.mgr.Get("chat"); status.State != "ready" {
			t.Errorf("status after the restart = %s (%s), want ready", status.State, status.Reason)
		}
	})
}

func TestARestartOvertakenByAReloadThatFailedSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newStatedCity(t, statedDrain, callOfLength(time.Minute))
		slow := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
		synctest.Wait()
		restarted := inBackground(func() error { return c.mgr.Restart("chat") })
		mustNotHoldTheManager(t, c.mgr)
		c.mgr.startProxyProcess = func(context.Context, RuntimeContext, config.Service, Status) (Instance, error) {
			return nil, errors.New("no such command")
		}
		c.rt.cfg = &config.City{Services: []config.Service{statedService(statedDrain, "changed")}}
		if err := c.mgr.Reload(); err != nil {
			t.Errorf("Reload: %v", err)
		}
		<-slow
		if err := <-restarted; err == nil || !strings.Contains(err.Error(), "no such command") {
			t.Errorf("Restart = %v, want the reason why the service has no instance", err)
		}
	})
}

func TestReloadOfAServiceWhoseRestartWaits(t *testing.T) {
	for _, tc := range []struct {
		name            string
		services        []config.Service
		wantGenerations int
		wantErr         error
	}{
		{name: "changed", services: []config.Service{statedService(statedDrain, "changed")}, wantGenerations: 2},
		{name: "removed", wantGenerations: 1, wantErr: ErrServiceNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newStatedCity(t, statedDrain, callOfLength(4*time.Minute))
				slow := inBackground(func() callResult { return callService(c.mgr, "chat", "/send") })
				synctest.Wait()
				began := time.Now()
				restarted := inBackground(func() error { return c.mgr.Restart("chat") })
				mustNotHoldTheManager(t, c.mgr)

				c.rt.cfg = &config.City{Services: tc.services}
				if err := c.mgr.Reload(); err != nil {
					t.Errorf("Reload: %v", err)
				}
				if took := time.Since(began); took != 0 {
					t.Errorf("the Reload waited %s for calls that the restart waits for", took)
				}
				if got := <-slow; got.code != http.StatusOK || got.body != "generation 1" {
					t.Errorf("running call = %+v, want its own answer", got)
				}
				if err := <-restarted; !errors.Is(err, tc.wantErr) {
					t.Errorf("Restart = %v, want %v", err, tc.wantErr)
				}
				if n := len(c.instances()); n != tc.wantGenerations {
					t.Errorf("%d generations built, want %d", n, tc.wantGenerations)
				}
				if n := c.instance("chat", 1).closes.Load(); n != 1 {
					t.Errorf("the restarted instance was closed %d times, want once", n)
				}
				if tc.wantGenerations == 2 && c.instance("chat", 2).closed.Load() {
					t.Error("the restart closed the instance that the reload had put in place")
				}
			})
		})
	}
}

// pipedProxy is a proxy process whose service answers over in-memory pipes:
// /ws upgrades the connection and never ends it, any other call is answered
// after callRuns.
func pipedProxy(t *testing.T, svc config.Service, callRuns time.Duration) *proxyProcessInstance {
	t.Helper()
	serve := func(server net.Conn) {
		defer server.Close() //nolint:errcheck // in-memory pipe
		req, err := http.ReadRequest(bufio.NewReader(server))
		if err != nil {
			t.Errorf("read forwarded request: %v", err)
			return
		}
		reply := "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
		if req.URL.Path != "/ws" {
			<-time.After(callRuns)
			reply = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nsent"
		}
		if _, err := io.WriteString(server, reply); err != nil {
			t.Errorf("write reply: %v", err)
		}
		_, _ = io.Copy(io.Discard, server)
	}
	return &proxyProcessInstance{
		svc:        svc,
		socketPath: filepath.Join(t.TempDir(), "chat.sock"),
		cmd:        &exec.Cmd{},
		status:     Status{LocalState: "ready"},
		transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serve(server)
			return client, nil
		}},
	}
}

// An upgraded connection has no end to wait for, so it never holds an ending
// for longer than a service that states nothing would.
func TestAnUpgradedConnectionDoesNotUseTheServicesDrainTimeout(t *testing.T) {
	const callRuns = time.Minute
	for _, tc := range []struct {
		name string
		// send runs a plain call beside the upgraded connection.
		send    bool
		wantEnd time.Duration
	}{
		{name: "alone", wantEnd: serviceDrainTimeout},
		{name: "beside a call that finishes", send: true, wantEnd: callRuns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := statedService(statedDrain, "")
				mgr := NewManager(&testRuntime{cityPath: t.TempDir(), cityName: "test-city", cfg: &config.City{}})
				inst := pipedProxy(t, svc, callRuns)
				defer inst.transport.CloseIdleConnections()
				mgr.entries["chat"] = newEntry(svc, Status{}, inst)

				caller, conn := net.Pipe()
				defer caller.Close() //nolint:errcheck // in-memory pipe
				go func() { _, _ = io.Copy(io.Discard, caller) }()
				req := httptest.NewRequest(http.MethodGet, "/svc/chat/ws", nil)
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
				upgraded := inBackground(func() bool {
					return mgr.AuthorizeAndServeHTTP("chat", hijackRecorder{ResponseRecorder: httptest.NewRecorder(), conn: conn}, req, nil)
				})
				var sent <-chan callResult
				if tc.send {
					sent = inBackground(func() callResult { return callService(mgr, "chat", "/send") })
				}
				synctest.Wait()
				// The stand-in service must be done before the bubble ends.
				defer func() { <-time.After(callRuns) }()

				began := time.Now()
				if err := mgr.Reload(); err != nil {
					t.Errorf("Reload: %v", err)
				}
				if took := time.Since(began); took != serviceDrainTimeout {
					t.Errorf("the Reload took %s, want %s", took, serviceDrainTimeout)
				}
				if tc.send {
					if got := <-sent; got.code != http.StatusOK || got.body != "sent" {
						t.Errorf("the call beside the connection = %+v, want its own answer", got)
					}
				}
				<-upgraded
				synctest.Wait()
				if took := time.Since(began); took != tc.wantEnd {
					t.Errorf("the upgraded connection ended after %s, want %s", took, tc.wantEnd)
				}
				if inst.Status().State != "stopped" {
					t.Error("the old instance was not closed")
				}
			})
		})
	}
}
