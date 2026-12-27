package workspacesvc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/supervisor"
)

// hangGuard only decides when a hung test gives up. No passing test waits for it.
const hangGuard = 10 * time.Second

// standInService is one instance of a stand-in service. It counts the calls
// that touch it after its Close and the calls still inside it at its Close.
type standInService struct {
	name           string
	generation     int
	handle         func(s *standInService, w http.ResponseWriter, r *http.Request)
	running        atomic.Int32
	closed         atomic.Bool
	closes         atomic.Int32
	runningAtClose atomic.Int32
	callsOnClosed  atomic.Int32
}

func (s *standInService) Status() Status {
	return Status{State: "ready", LocalState: "ready"}
}

func (s *standInService) HandleHTTP(w http.ResponseWriter, r *http.Request, _ string) bool {
	s.running.Add(1)
	defer s.running.Add(-1)
	if s.closed.Load() {
		s.callsOnClosed.Add(1)
	}
	s.handle(s, w, r)
	return true
}

func (s *standInService) Tick(context.Context, time.Time) {}

func (s *standInService) Close() error {
	s.runningAtClose.Store(s.running.Load())
	s.closes.Add(1)
	s.closed.Store(true)
	return nil
}

// standInCity is a manager over stand-in services that all share one handler.
type standInCity struct {
	mgr      *Manager
	rt       *testRuntime
	contract string

	mu    sync.Mutex
	built map[string][]*standInService
}

func newStandInCity(t *testing.T, names []string, handle func(s *standInService, w http.ResponseWriter, r *http.Request)) *standInCity {
	t.Helper()
	c := &standInCity{contract: uniqueContract(t), built: make(map[string][]*standInService)}
	registerWorkflowContractForTest(t, c.contract, func(_ RuntimeContext, svc config.Service) (Instance, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		s := &standInService{name: svc.Name, generation: len(c.built[svc.Name]) + 1, handle: handle}
		c.built[svc.Name] = append(c.built[svc.Name], s)
		return s, nil
	})
	c.rt = &testRuntime{cityPath: t.TempDir(), cityName: "test-city", sp: runtime.NewFake(), store: beads.NewMemStore()}
	c.configure("", names...)
	c.mgr = NewManager(c.rt)
	if err := c.mgr.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return c
}

// configure replaces the city's services. Another hostname makes every
// service's definition differ from the one that is running.
func (c *standInCity) configure(hostname string, names ...string) {
	cfg := &config.City{}
	for _, name := range names {
		cfg.Services = append(cfg.Services, config.Service{
			Name:        name,
			Workflow:    config.ServiceWorkflowConfig{Contract: c.contract},
			Publication: config.ServicePublicationConfig{Hostname: hostname},
		})
	}
	c.rt.cfg = cfg
}

func (c *standInCity) instance(name string, generation int) *standInService {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.built[name][generation-1]
}

func (c *standInCity) instances() []*standInService {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []*standInService
	for _, generations := range c.built {
		all = append(all, generations...)
	}
	return all
}

type callResult struct {
	handled      bool
	code         int
	notForwarded bool
	body         string
}

func callService(mgr *Manager, name, path string) callResult {
	rec := httptest.NewRecorder()
	handled := mgr.AuthorizeAndServeHTTP(name, rec, httptest.NewRequest(http.MethodPost, "/svc/"+name+path, nil), nil)
	return callResult{
		handled:      handled,
		code:         rec.Code,
		notForwarded: rec.Header().Get(proxyNotForwardedHeader) == "true",
		body:         strings.TrimSpace(rec.Body.String()),
	}
}

func inBackground[T any](f func() T) <-chan T {
	out := make(chan T, 1)
	go func() { out <- f() }()
	return out
}

func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(hangGuard):
		t.Fatalf("%s: nothing within %s", what, hangGuard)
		panic("unreachable")
	}
}

// waitForState watches registry state that announces no change of its own: a
// writer waiting for the registry lock, or an instance swapped in by a Tick.
func waitForState(t *testing.T, what string, reached func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !reached() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%s: not reached within %s", what, hangGuard)
		}
	}
}

// startTickDuringCall starts a Tick and returns once it has ended, or stands
// at the registry lock behind a call that holds it.
func startTickDuringCall(t *testing.T, mgr *Manager) <-chan struct{} {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		mgr.Tick(context.Background(), time.Now().UTC())
	}()
	waitForState(t, "Tick ended or waiting to write", func() bool {
		select {
		case <-ended:
			return true
		default:
		}
		if mgr.mu.TryRLock() {
			mgr.mu.RUnlock()
			return false
		}
		return true
	})
	return ended
}

func TestHungServiceCallDoesNotBlockOtherServices(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	c := newStandInCity(t, []string{"hung", "other"}, func(s *standInService, w http.ResponseWriter, _ *http.Request) {
		if s.name == "hung" {
			close(entered)
			<-release
		}
		fmt.Fprint(w, s.name) //nolint:errcheck // recorder
	})
	hung := inBackground(func() callResult { return callService(c.mgr, "hung", "/send") })
	releaseHung := sync.OnceFunc(func() { close(release) })
	defer releaseHung()
	within(t, "the hung call to start", entered)
	tick := startTickDuringCall(t, c.mgr)

	other := within(t, "a call to the second service", inBackground(func() callResult { return callService(c.mgr, "other", "/send") }))
	if !other.handled || other.code != http.StatusOK || other.body != "other" {
		t.Errorf("second service answered %+v", other)
	}
	if got := within(t, "List", inBackground(c.mgr.List)); len(got) != 2 {
		t.Errorf("List returned %d services, want 2", len(got))
	}
	if ok := within(t, "Get", inBackground(func() bool { _, ok := c.mgr.Get("hung"); return ok })); !ok {
		t.Error("Get did not find the hung service")
	}
	within(t, "the Tick", tick)
	select {
	case got := <-hung:
		t.Fatalf("the hung call ended early: %+v", got)
	default:
	}
	releaseHung()
	if got := within(t, "the released call", hung); got.code != http.StatusOK || got.body != "hung" {
		t.Errorf("released call answered %+v", got)
	}
}

func TestServiceCallingItselfDuringATickIsAnswered(t *testing.T) {
	entered, tickStarted, giveUp := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var c *standInCity
	c = newStandInCity(t, []string{"chat"}, func(_ *standInService, w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/publish-inner") {
			fmt.Fprint(w, "delivered") //nolint:errcheck // recorder
			return
		}
		close(entered)
		<-tickStarted
		select {
		case got := <-inBackground(func() callResult { return callService(c.mgr, "chat", "/publish-inner") }):
			fmt.Fprint(w, got.body) //nolint:errcheck // recorder
		case <-giveUp:
			http.Error(w, "the inner call hung", http.StatusGatewayTimeout)
		}
	})
	outer := inBackground(func() callResult { return callService(c.mgr, "chat", "/publish") })
	defer close(giveUp)
	within(t, "the outer call to start", entered)
	tick := startTickDuringCall(t, c.mgr)
	close(tickStarted)

	if got := within(t, "the outer call", outer); got.code != http.StatusOK || got.body != "delivered" {
		t.Errorf("outer call answered %+v", got)
	}
	within(t, "the Tick", tick)
}

// serviceEnding is one road that ends the running instance of service "svc".
type serviceEnding struct {
	name string
	run  func(c *standInCity) error
	// newCall is what a call sees that arrives while the ending waits.
	newCall callResult
}

func serviceEndings() []serviceEnding {
	refusedByRoute := callResult{handled: false, code: http.StatusOK}
	return []serviceEnding{
		{
			name:    "Close",
			run:     func(c *standInCity) error { return c.mgr.Close() },
			newCall: refusedByRoute,
		},
		{
			name: "Restart",
			run:  func(c *standInCity) error { return c.mgr.Restart("svc") },
			newCall: callResult{
				handled: true, code: http.StatusServiceUnavailable, notForwarded: true,
				body: "service unavailable: service_restarting",
			},
		},
		{
			name: "Reload that changes the service",
			run: func(c *standInCity) error {
				c.configure("changed", "svc")
				return c.mgr.Reload()
			},
			newCall: callResult{handled: true, code: http.StatusOK, body: "generation 2"},
		},
		{
			name: "Reload that removes the service",
			run: func(c *standInCity) error {
				c.configure("")
				return c.mgr.Reload()
			},
			newCall: refusedByRoute,
		},
	}
}

func answerGeneration(s *standInService, w http.ResponseWriter) {
	fmt.Fprintf(w, "generation %d", s.generation) //nolint:errcheck // recorder
}

func TestEndingWaitsForTheRunningCall(t *testing.T) {
	for _, ending := range serviceEndings() {
		t.Run(ending.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				c := newStandInCity(t, []string{"svc"}, func(s *standInService, w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/slow") {
						close(entered)
						<-release
					}
					answerGeneration(s, w)
				})
				slow := inBackground(func() callResult { return callService(c.mgr, "svc", "/slow") })
				<-entered
				began := time.Now()
				ended := inBackground(func() error { return ending.run(c) })
				synctest.Wait()

				first := c.instance("svc", 1)
				if first.closed.Load() {
					t.Error("the instance was closed under a running call")
				}
				select {
				case err := <-ended:
					t.Errorf("the ending returned (%v) while a call was running", err)
				default:
				}
				if got := callService(c.mgr, "svc", "/quick"); got != ending.newCall {
					t.Errorf("new call during the ending = %+v, want %+v", got, ending.newCall)
				}
				close(release)
				if got := <-slow; got.code != http.StatusOK || got.body != "generation 1" {
					t.Errorf("running call = %+v, want its own answer", got)
				}
				if err := <-ended; err != nil {
					t.Errorf("ending: %v", err)
				}
				if took := time.Since(began); took != 0 {
					t.Errorf("the ending waited %s on a timer", took)
				}
				if !first.closed.Load() || first.runningAtClose.Load() != 0 || first.callsOnClosed.Load() != 0 {
					t.Errorf("closed %v, calls inside at close %d, calls on the closed instance %d",
						first.closed.Load(), first.runningAtClose.Load(), first.callsOnClosed.Load())
				}
			})
		})
	}
}

func TestEndingCutsACallOffAtTheBound(t *testing.T) {
	for _, ending := range serviceEndings() {
		for _, honorsCancel := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/honors cancel %v", ending.name, honorsCancel), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					entered, release := make(chan struct{}), make(chan struct{})
					c := newStandInCity(t, []string{"svc"}, func(_ *standInService, w http.ResponseWriter, r *http.Request) {
						close(entered)
						if !honorsCancel {
							<-release
							return
						}
						<-r.Context().Done()
						http.Error(w, context.Cause(r.Context()).Error(), http.StatusBadGateway)
					})
					hung := inBackground(func() callResult { return callService(c.mgr, "svc", "/hung") })
					<-entered
					began := time.Now()
					if err := ending.run(c); err != nil {
						t.Errorf("ending: %v", err)
					}
					if took := time.Since(began); took != serviceDrainTimeout {
						t.Errorf("the ending took %s, want the bound %s", took, serviceDrainTimeout)
					}
					if !c.instance("svc", 1).closed.Load() {
						t.Error("the instance was not closed at the bound")
					}
					close(release)
					if got := <-hung; honorsCancel && (got.code != http.StatusBadGateway || got.body != errServiceEnded.Error()) {
						t.Errorf("cut call = %+v, want the reason %q", got, errServiceEnded)
					}
				})
			})
		}
	}
}

func TestEndingWhileTheCallCallsItsServiceAgain(t *testing.T) {
	for _, ending := range serviceEndings() {
		t.Run(ending.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, endingWaits := make(chan struct{}), make(chan struct{})
				var inner callResult
				var c *standInCity
				c = newStandInCity(t, []string{"svc"}, func(s *standInService, w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/outer") {
						close(entered)
						<-endingWaits
						inner = callService(c.mgr, "svc", "/inner")
					}
					answerGeneration(s, w)
				})
				outer := inBackground(func() callResult { return callService(c.mgr, "svc", "/outer") })
				<-entered
				began := time.Now()
				ended := inBackground(func() error { return ending.run(c) })
				synctest.Wait()
				close(endingWaits)

				if got := <-outer; got.code != http.StatusOK || got.body != "generation 1" {
					t.Errorf("outer call = %+v", got)
				}
				if inner != ending.newCall {
					t.Errorf("inner call = %+v, want %+v", inner, ending.newCall)
				}
				if err := <-ended; err != nil {
					t.Errorf("ending: %v", err)
				}
				if took := time.Since(began); took != 0 {
					t.Errorf("the ending waited %s on a timer", took)
				}
			})
		})
	}
}

func TestServiceRestartingItselfFromACallEndsAtTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c *standInCity
		c = newStandInCity(t, []string{"svc"}, func(s *standInService, w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/restart-me") {
				if err := c.mgr.Restart("svc"); err != nil {
					t.Errorf("Restart: %v", err)
				}
			}
			answerGeneration(s, w)
		})
		began := time.Now()
		callService(c.mgr, "svc", "/restart-me")
		if took := time.Since(began); took != serviceDrainTimeout {
			t.Errorf("took %s, want the bound %s", took, serviceDrainTimeout)
		}
		if got := callService(c.mgr, "svc", "/after"); got.body != "generation 2" {
			t.Errorf("call after the restart = %+v", got)
		}
	})
}

func TestEndingSharesOneBoundAcrossServices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		names := []string{"one", "two", "three"}
		entered := make(chan struct{})
		c := newStandInCity(t, names, func(_ *standInService, _ http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-r.Context().Done()
		})
		for _, name := range names {
			go callService(c.mgr, name, "/hung")
			<-entered
		}
		began := time.Now()
		if err := c.mgr.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if took := time.Since(began); took != serviceDrainTimeout {
			t.Errorf("Close took %s for three hung services, want one bound of %s", took, serviceDrainTimeout)
		}
	})
}

func TestACallThatNeverRanOrPanickedDoesNotHoldAnEnding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newStandInCity(t, []string{"svc"}, func(*standInService, http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})
		refused := httptest.NewRecorder()
		if !c.mgr.AuthorizeAndServeHTTP("svc", refused, httptest.NewRequest(http.MethodPost, "/svc/svc/x", nil), func(Status) bool { return false }) {
			t.Error("a call refused by its authorization was not reported as handled")
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the handler's panic did not reach the server")
				}
			}()
			callService(c.mgr, "svc", "/abort")
		}()
		began := time.Now()
		if err := c.mgr.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if took := time.Since(began); took != 0 {
			t.Errorf("Close waited %s for calls that were over", took)
		}
	})
}

// hijackRecorder is a recorder whose connection a protocol upgrade can take over.
type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

// A call that was forwarded and then cut off may have been carried out, so the
// proxy must not mark it as never forwarded.
func TestProxiedCallCutOffAtTheBoundIsNotMarkedUnforwarded(t *testing.T) {
	for _, tc := range []struct {
		name string
		// reply is what the service has sent when the ending begins.
		reply    string
		upgrade  bool
		wantCode int
		wantBody string
	}{
		{
			name:     "no answer yet",
			wantCode: http.StatusBadGateway,
			wantBody: "service unavailable: " + errServiceEnded.Error(),
		},
		{
			name:     "answer under way",
			reply:    "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n",
			wantCode: http.StatusOK,
			wantBody: "hello",
		},
		{
			name:     "upgraded connection",
			reply:    "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n",
			upgrade:  true,
			wantCode: http.StatusOK, // the recorder's default: the answer went to the hijacked connection
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				forwarded := make(chan struct{})
				svc := config.Service{Name: "bridge", Kind: "proxy_process"}
				mgr := NewManager(&testRuntime{cityPath: t.TempDir(), cityName: "test-city", cfg: &config.City{}})
				mgr.entries["bridge"] = newEntry(svc, Status{}, &proxyProcessInstance{
					svc:        svc,
					socketPath: filepath.Join(t.TempDir(), "bridge.sock"),
					cmd:        &exec.Cmd{},
					status:     Status{LocalState: "ready"},
					transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
						client, server := net.Pipe()
						go func() {
							defer server.Close() //nolint:errcheck // in-memory pipe
							if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
								t.Errorf("read forwarded request: %v", err)
							}
							if _, err := io.WriteString(server, tc.reply); err != nil {
								t.Errorf("write reply: %v", err)
							}
							close(forwarded)
							_, _ = io.Copy(io.Discard, server)
						}()
						return client, nil
					}},
				})

				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/svc/bridge/publish", nil)
				var w http.ResponseWriter = rec
				if tc.upgrade {
					req.Header.Set("Connection", "Upgrade")
					req.Header.Set("Upgrade", "websocket")
					caller, conn := net.Pipe()
					defer caller.Close() //nolint:errcheck // in-memory pipe
					go func() { _, _ = io.Copy(io.Discard, caller) }()
					w = hijackRecorder{ResponseRecorder: rec, conn: conn}
				}
				call := inBackground(func() bool { return mgr.AuthorizeAndServeHTTP("bridge", w, req, nil) })
				<-forwarded
				synctest.Wait()
				began := time.Now()
				if err := mgr.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
				if took := time.Since(began); took != serviceDrainTimeout {
					t.Errorf("Close took %s, want the bound %s", took, serviceDrainTimeout)
				}
				if handled := <-call; !handled {
					t.Error("the cut call was reported as not routed")
				}
				if body := strings.TrimSpace(rec.Body.String()); rec.Code != tc.wantCode || body != tc.wantBody {
					t.Errorf("cut call: HTTP %d %q, want %d %q", rec.Code, body, tc.wantCode, tc.wantBody)
				}
				if got := rec.Header().Get(proxyNotForwardedHeader); got != "" {
					t.Errorf("cut call carries %s: %q", proxyNotForwardedHeader, got)
				}
			})
		})
	}
}

// An instance that a Restart has ended must not stay in the registry when no
// new one can be built: a later Reload would keep it as a running one.
func TestFailedRestartLeavesNoEndedInstanceBehind(t *testing.T) {
	c := newStandInCity(t, []string{"svc"}, answerGenerationTo)
	workflowFactoriesMu.Lock()
	factory := workflowFactories[c.contract]
	delete(workflowFactories, c.contract)
	workflowFactoriesMu.Unlock()

	if err := c.mgr.Restart("svc"); err == nil || !strings.Contains(err.Error(), "unsupported workflow contract") {
		t.Fatalf("Restart = %v, want the unsupported contract", err)
	}
	if got := callService(c.mgr, "svc", "/x"); got.handled {
		t.Errorf("a call after the failed restart = %+v, want it not routed", got)
	}
	if status, _ := c.mgr.Get("svc"); status.State != "degraded" || status.LocalState != "restart_failed" {
		t.Errorf("status after the failed restart = %s/%s, want degraded/restart_failed", status.State, status.LocalState)
	}

	RegisterWorkflowContract(c.contract, factory)
	if err := c.mgr.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := callService(c.mgr, "svc", "/x"); got.code != http.StatusOK || got.body != "generation 2" {
		t.Errorf("a call after the reload = %+v, want a new instance's answer", got)
	}
}

func TestTickSwapWaitsForTheRunningCallAndServesItsInnerCall(t *testing.T) {
	t.Setenv("GC_SERVICE_HELPER", "1")
	setHelperPassthrough(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable: %v", err)
	}
	svc := config.Service{
		Name:        "bridge",
		Kind:        "proxy_process",
		Publication: config.ServicePublicationConfig{Visibility: "public"},
		Process: config.ServiceProcessConfig{
			Command:    []string{exe, "-test.run=^TestProxyProcessHelper$", "--"},
			HealthPath: "/healthz",
		},
	}
	rt := &testRuntime{
		cityPath: t.TempDir(),
		cityName: "test-city",
		cfg:      &config.City{Workspace: config.Workspace{Name: "demo-app"}, Services: []config.Service{svc}},
		pubCfg:   supervisor.PublicationConfig{Provider: "hosted", TenantSlug: "acme", PublicBaseDomain: "apps.example.com"},
		sp:       runtime.NewFake(),
		store:    beads.NewMemStore(),
	}
	if _, err := ensureStateRoot(rt.cityPath, svc); err != nil {
		t.Fatalf("ensureStateRoot: %v", err)
	}
	mgr := NewManager(rt)
	entered, swapped := make(chan struct{}), make(chan struct{})
	old := &standInService{name: "bridge", generation: 1, handle: func(_ *standInService, w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-swapped
		fmt.Fprint(w, callService(mgr, "bridge", "/inner").body) //nolint:errcheck // recorder
	}}
	// The recorded status has no public URL, so the Tick replaces the instance.
	mgr.entries["bridge"] = newEntry(svc, Status{ServiceName: "bridge", Kind: "proxy_process"}, old)
	defer mgr.Close() //nolint:errcheck // best-effort cleanup

	outer := inBackground(func() callResult { return callService(mgr, "bridge", "/outer") })
	letOuterGo := sync.OnceFunc(func() { close(swapped) })
	defer letOuterGo()
	within(t, "the outer call to start", entered)
	tick := make(chan struct{})
	go func() {
		defer close(tick)
		mgr.Tick(context.Background(), time.Now().UTC())
	}()
	waitForState(t, "the Tick's new instance in the registry", func() bool {
		mgr.mu.RLock()
		defer mgr.mu.RUnlock()
		return mgr.entries["bridge"].inst != Instance(old)
	})
	if old.closed.Load() {
		t.Error("the swap closed the old instance under a running call")
	}
	letOuterGo()
	if got := within(t, "the outer call", outer); got.code != http.StatusOK || got.body != "POST /inner" {
		t.Errorf("outer call = %+v, want the new process's answer to the inner call", got)
	}
	within(t, "the Tick", tick)
	if !old.closed.Load() || old.runningAtClose.Load() != 0 || old.callsOnClosed.Load() != 0 {
		t.Errorf("old instance: closed %v, calls inside at close %d, calls after close %d",
			old.closed.Load(), old.runningAtClose.Load(), old.callsOnClosed.Load())
	}
}

// The authorization runs after the call was admitted. When it outlasts an
// ending's wait, the instance is closed before the call would reach it.
func TestACallWhoseInstanceWasClosedDuringItsAuthorizationIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newStandInCity(t, []string{"svc"}, answerGenerationTo)
		rec := httptest.NewRecorder()
		handled := c.mgr.AuthorizeAndServeHTTP("svc", rec, httptest.NewRequest(http.MethodPost, "/svc/svc/x", nil), func(Status) bool {
			if err := c.mgr.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			return true
		})
		if !handled || rec.Code != http.StatusServiceUnavailable || rec.Header().Get(proxyNotForwardedHeader) != "true" {
			t.Errorf("call = handled %v, HTTP %d %q, headers %v; want a marked 503", handled, rec.Code, rec.Body, rec.Header())
		}
		if n := c.instance("svc", 1).callsOnClosed.Load(); n != 0 {
			t.Errorf("%d call(s) reached the closed instance", n)
		}
	})
}

func TestCallsDuringEndingsNeverReachAClosedInstance(t *testing.T) {
	c := newStandInCity(t, []string{"svc"}, answerGenerationTo)
	stop := make(chan struct{})
	var callers sync.WaitGroup
	for range 2 {
		callers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					callService(c.mgr, "svc", "/quick")
					c.mgr.List()
				}
			}
		})
	}
	for n := range 20 {
		if err := c.mgr.Restart("svc"); err != nil {
			t.Errorf("Restart: %v", err)
		}
		c.mgr.Tick(context.Background(), time.Now().UTC())
		c.configure(fmt.Sprintf("host-%d", n/2), "svc")
		if err := c.mgr.Reload(); err != nil {
			t.Errorf("Reload: %v", err)
		}
	}
	if err := c.mgr.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	close(stop)
	callers.Wait()
	for _, s := range c.instances() {
		if s.callsOnClosed.Load() != 0 || s.runningAtClose.Load() != 0 || !s.closed.Load() {
			t.Errorf("generation %d: closed %v, calls inside at close %d, calls after close %d",
				s.generation, s.closed.Load(), s.runningAtClose.Load(), s.callsOnClosed.Load())
		}
	}
}

func answerGenerationTo(s *standInService, w http.ResponseWriter, _ *http.Request) {
	answerGeneration(s, w)
}
