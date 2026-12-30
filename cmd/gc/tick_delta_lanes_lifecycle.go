package main

import (
	"context"
	"sync"
)

// tickDeltaLanesRun is the lifecycle of the background backstop loops
// startTickDeltaLanes runs: route recovery, the completions sweep, the
// detached-orphan sweep, the claim lease renewal and the full-window handover.
// Each reads and writes the city's stores off the tick.
//
// A city stop has to outlast them. The supervisor stops a city's bead provider
// once run() has returned (stopManagedCity), and a loop still reading after that
// finds the managed Dolt server gone; the city store's runner answers that read
// by recovering the server, which starts it again for a city that is stopped.
// So run() returns only after these loops have: run() cancels them, and
// shutdown(), which run() defers, waits for them before it closes the storage
// binding, as it does when a forced stop calls it from outside run(). run()
// does not wait for them itself: that wait would come before shutdown()'s
// session stop and hold it behind a lane's store call in flight.
//
// The zero value is ready to use.
type tickDeltaLanesRun struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	loops   sync.WaitGroup
	started bool
	stopped bool
}

// begin returns the context the lanes run under, derived from ctx, or false
// when the lanes were stopped before they started, or already started.
func (l *tickDeltaLanesRun) begin(ctx context.Context) (context.Context, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.started || l.stopped {
		return nil, false
	}
	laneCtx, cancel := context.WithCancel(ctx)
	l.cancel = cancel
	l.started = true
	return laneCtx, true
}

// goLoop runs loop on a goroutine the lanes' stop waits for. A loop handed in
// after the stop is not run.
func (l *tickDeltaLanesRun) goLoop(loop func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	l.loops.Add(1)
	go func() {
		defer l.loops.Done()
		loop()
	}()
}

// cancelLanes cancels the lanes without waiting and returns the channel that
// closes when every loop has returned, or nil when no loop was started. Safe
// to call more than once; lanes canceled before they start never start.
func (l *tickDeltaLanesRun) cancelLanes() <-chan struct{} {
	l.mu.Lock()
	l.stopped = true
	cancel, started := l.cancel, l.started
	l.mu.Unlock()
	if !started {
		return nil
	}
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.loops.Wait()
	}()
	return done
}

// cancelTickDeltaLanes cancels the lanes without waiting for their loops; run()
// defers it, and shutdown() waits for them. That wait is the store call each
// loop has in flight: once canceled the completions sweep stops before its next
// root (runCompletionsSweepChunk), the two backstop passes before their next
// work leg (walkPlaneLegsContext) and the full-window handover before its next
// session.
func (cr *CityRuntime) cancelTickDeltaLanes() {
	cr.tickDeltaLanes.cancelLanes()
}
