package workspacesvc

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

// serviceDrainTimeout is how long an ending of service instances (Close,
// Restart, Reload, or a Tick's swap) waits for the calls running in them. One
// ending has one such wait, however many instances it ends. A city's stop
// closes its services before its sessions, so a call that runs on for this long
// uses up a daemon.shutdown_timeout that is shorter.
const serviceDrainTimeout = 10 * time.Second

// errServiceEnded is the cancellation cause of a call that was still running
// when its instance's ending stopped waiting.
var errServiceEnded = errors.New("service was stopped before the call finished")

// callGate counts the calls running in one service instance, so the instance
// can be ended without cutting them off and without a lock held while the
// service answers. A gate belongs to one instance and never reopens.
type callGate struct {
	mu      sync.Mutex
	running int
	closed  bool
	// idle is closed once the gate is closed and no call is running.
	idle chan struct{}
	// cut is canceled when the ending stops waiting for the running calls.
	cut       context.Context
	cancelCut context.CancelFunc
}

func newCallGate() *callGate {
	cut, cancelCut := context.WithCancel(context.Background())
	return &callGate{idle: make(chan struct{}), cut: cut, cancelCut: cancelCut}
}

// enter admits a call, which must leave when it is over. It reports false,
// and admits nothing, once the gate is closed.
func (g *callGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.running++
	return true
}

func (g *callGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
	if g.closed && g.running == 0 {
		close(g.idle)
	}
}

// close refuses every later call. The running ones go on.
func (g *callGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	if g.running == 0 {
		close(g.idle)
	}
}

// cutOff cancels the running calls and returns how many there were.
func (g *callGate) cutOff() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelCut()
	return g.running
}

// bind returns r with a context that cutOff cancels, and a function that
// releases that context when the call is over.
func (g *callGate) bind(r *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancelCause(r.Context())
	stop := context.AfterFunc(g.cut, func() { cancel(errServiceEnded) })
	return r.WithContext(ctx), func() {
		stop()
		cancel(nil)
	}
}

// endInstances ends instances that the registry no longer routes to, or that
// it must stop routing to. New calls are refused from here on. The running
// ones may finish within serviceDrainTimeout; those that do not are canceled.
// Then every instance is closed. The returned errors match targets by index.
//
// No registry lock may be held here: a running call can need the registry to
// finish.
func endInstances(targets []closeTarget) []error {
	if len(targets) == 0 {
		return nil
	}
	for _, target := range targets {
		target.calls.close()
	}
	wait, cancel := context.WithTimeout(context.Background(), serviceDrainTimeout)
	defer cancel()
	for _, target := range targets {
		select {
		case <-target.calls.idle:
		case <-wait.Done():
			if n := target.calls.cutOff(); n > 0 {
				log.Printf("workspacesvc: service %s: canceled %d call(s) still running %s after its ending began", target.name, n, serviceDrainTimeout)
			}
		}
	}
	errs := make([]error, len(targets))
	for i, target := range targets {
		errs[i] = target.inst.Close()
	}
	return errs
}
