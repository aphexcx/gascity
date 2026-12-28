package workspacesvc

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

// serviceDrainTimeout is how long the end of a service's instance waits for the
// calls running in it when the service states no drain_timeout. Three waits
// never last longer, whatever a service states:
//
//   - A city's stop. It closes its services before its sessions, so a call that
//     runs on for this long uses up a daemon.shutdown_timeout that is shorter.
//   - A Reload or a Tick, which run on the city's controller loop. The rest of
//     a longer drain_timeout runs out in the background.
//   - The wait for an upgraded connection, which has no end to wait for.
const serviceDrainTimeout = 10 * time.Second

// errServiceEnded is the cancellation cause of a call that was still running
// when its instance's ending stopped waiting.
var errServiceEnded = errors.New("service was stopped before the call finished")

// callGate counts the calls running in one service instance, so the instance
// can be ended without cutting them off and without a lock held while the
// service answers. A gate belongs to one instance and never reopens.
type callGate struct {
	mu sync.Mutex
	// running counts the calls that have entered and not left. upgraded counts
	// those of them that became an upgraded connection.
	running  int
	upgraded int
	closed   bool
	// idle is closed once the gate is closed and no call is running.
	idle chan struct{}
	// answered is closed once the gate is closed and nothing but upgraded
	// connections is running.
	answered chan struct{}
	// cut is canceled when the ending stops waiting for the running calls.
	cut       context.Context
	cancelCut context.CancelFunc
}

// gatedCall is one call that a gate has admitted.
type gatedCall struct {
	gate *callGate
	// upgraded is guarded by the gate's lock.
	upgraded bool
}

func newCallGate() *callGate {
	cut, cancelCut := context.WithCancel(context.Background())
	return &callGate{idle: make(chan struct{}), answered: make(chan struct{}), cut: cut, cancelCut: cancelCut}
}

// enter admits a call, which must leave when it is over. It returns nil, and
// admits nothing, once the gate is closed.
func (g *callGate) enter() *gatedCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	g.running++
	return &gatedCall{gate: g}
}

func (c *gatedCall) leave() {
	g := c.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
	if c.upgraded {
		g.upgraded--
	}
	g.announceLocked()
}

func (c *gatedCall) markUpgraded() {
	g := c.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if c.upgraded {
		return
	}
	c.upgraded = true
	g.upgraded++
	g.announceLocked()
}

// close refuses every later call. The running ones go on.
func (g *callGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.announceLocked()
}

// announceLocked closes the channels whose condition holds. A closed gate
// admits no call, so a condition that holds once holds for good.
func (g *callGate) announceLocked() {
	if !g.closed {
		return
	}
	if g.running == g.upgraded && !isClosed(g.answered) {
		close(g.answered)
	}
	if g.running == 0 && !isClosed(g.idle) {
		close(g.idle)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// cutOff cancels the running calls and returns how many there were.
func (g *callGate) cutOff() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelCut()
	return g.running
}

type gatedCallKey struct{}

// bind returns r with a context that names the call and that the gate's cutOff
// cancels, and a function that releases that context when the call is over.
func (c *gatedCall) bind(r *http.Request) (*http.Request, func()) {
	ctx, cancel := context.WithCancelCause(context.WithValue(r.Context(), gatedCallKey{}, c))
	stop := context.AfterFunc(c.gate.cut, func() { cancel(errServiceEnded) })
	return r.WithContext(ctx), func() {
		stop()
		cancel(nil)
	}
}

// connectionUpgraded records that the call with this context has become an
// upgraded connection. Without a call in the context it does nothing.
func connectionUpgraded(ctx context.Context) {
	if c, ok := ctx.Value(gatedCallKey{}).(*gatedCall); ok {
		c.markUpgraded()
	}
}

// closeTarget is an instance to end, with the gate and the drain timeout of
// the service it belongs to.
type closeTarget struct {
	name  string
	inst  Instance
	calls *callGate
	drain time.Duration
}

// ending is the end of one instance. It refuses new calls, gives the running
// ones the service's drain timeout, cancels those that are left, and closes
// the instance.
type ending struct {
	target closeTarget
	log    *log.Logger
	// background is closed when the ending goes on after serviceDrainTimeout.
	background chan struct{}
	// done is closed when the instance is closed. err is set before that.
	done chan struct{}
	err  error
}

// startEnding ends an instance that the registry no longer routes to, or that
// it must stop routing to. New calls are refused when it returns; the rest runs
// in a goroutine of its own, because a running call can need the manager to
// finish. The caller holds opMu.
func (m *Manager) startEnding(target closeTarget) *ending {
	target.calls.close()
	end := &ending{target: target, log: m.log, background: make(chan struct{}), done: make(chan struct{})}
	m.endings.Go(func() { end.run(m.stopWait.Done()) })
	return end
}

// run carries the ending out. When stop is closed it waits for no call.
func (end *ending) run(stop <-chan struct{}) {
	defer close(end.done)
	began := time.Now()
	calls := end.target.calls
	end.waitForCalls(stop)
	if n := calls.cutOff(); n > 0 {
		end.log.Printf("workspacesvc: service %s: canceled %d call(s) still running %s after its ending began", end.target.name, n, time.Since(began).Round(time.Millisecond))
	}
	end.err = end.target.inst.Close()
	if end.err != nil && isClosed(end.background) {
		end.log.Printf("workspacesvc: close ended service %s: %v", end.target.name, end.err)
	}
}

func (end *ending) waitForCalls(stop <-chan struct{}) {
	calls, drain := end.target.calls, end.target.drain
	inPlace := time.NewTimer(min(drain, serviceDrainTimeout))
	defer inPlace.Stop()
	select {
	case <-calls.idle:
		return
	case <-stop:
		return
	case <-inPlace.C:
	}
	if drain <= serviceDrainTimeout || isClosed(calls.answered) {
		return
	}
	close(end.background)
	rest := time.NewTimer(drain - serviceDrainTimeout)
	defer rest.Stop()
	select {
	case <-calls.answered:
	case <-stop:
	case <-rest.C:
	}
}

// waitInPlace returns when the instance is closed, with the error of that, or
// when the ending goes on in the background. That takes serviceDrainTimeout at
// most, besides the closing itself.
func (end *ending) waitInPlace() error {
	select {
	case <-end.done:
		return end.err
	case <-end.background:
		return nil
	}
}
