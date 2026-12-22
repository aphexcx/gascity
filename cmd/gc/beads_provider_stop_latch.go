package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// beadsProviderStopLatches holds a stop latch for each city whose bead
// provider this process has shut down (shutdownBeadsProvider), keyed by
// normalized city path. A city is latched from that stop until this process
// starts it again (startBeadsLifecycle).
//
// It is the stop latch the provider's recovery paths consult. A reader of the
// city's store that outlives the city's stop finds the managed Dolt server
// gone, and both recovery paths answer that by starting it again: the health
// path's recover op (healthBeadsProviderContext) and the store runner's
// transport retry (bdCommandRunnerWithManagedRetryErrContext). The 30s recover
// cooldown paces recoveries of a running city; it does not stop one of a
// stopped city. Every gc spawner of the provider's recover op runs through one
// of these two paths, and the script's recover op is what runs
// `gc dolt-state recover-managed`. The store runner refuses a latched city's
// bd command before it runs bd at all, since bd serves a proxied scope's read
// by starting its proxy and Dolt child again: there a read that succeeds
// undoes the stop as surely as a recovery does.
//
// Both recovery paths start a recovery only through admitBeadsProviderRecovery,
// which reads the latch as it admits it, and a stop that latches the city
// waits for every recovery admitted before it to end. So a probe or a failed
// read in flight when the city stops starts no recovery after the stop, and a
// recovery already under way ends before the stop stops the server it started.
//
// The latch is process memory, not a file: it says what this process did to
// the city, and a process that never stopped the city has nothing to refuse.
//
// A start of the city lifts it (startBeadsLifecycle). The one reader let
// through before that is the start's own store-ahead probe, which the
// supervisor runs only while it holds the city's controller lock, with a pass
// on its context (withBeadsProviderStopLatchPass); every other reader of the
// city stays refused until the start lifts the latch.
var beadsProviderStopLatches sync.Map // normalized cityPath → *beadsProviderStopLatch

// beadsProviderStopLatch is one city's stop latch.
type beadsProviderStopLatch struct {
	// mu orders the latch's writes with the admission of recoveries.
	mu sync.Mutex
	// stopped is written under mu and read without it.
	stopped atomic.Bool
	// recovering counts the admitted recoveries still running; guarded by
	// mu. ended is signaled each time it drops to zero.
	recovering int
	ended      *sync.Cond
}

func newBeadsProviderStopLatch() *beadsProviderStopLatch {
	latch := &beadsProviderStopLatch{}
	latch.ended = sync.NewCond(&latch.mu)
	return latch
}

// beadsProviderStopLatchPassKey is the context key of a pass through one
// city's stop latch.
type beadsProviderStopLatchPassKey struct{}

// errBeadsProviderStopped is the refusal a stopped city's recovery paths and
// its store runner return in place of starting its managed Dolt server, or
// running bd against its store, again.
var errBeadsProviderStopped = errors.New("the city's bead provider was stopped; its store is not read and its managed Dolt is not recovered until the city starts again")

// beadsProviderStopLatchFor returns the city's latch, creating it unlatched.
func beadsProviderStopLatchFor(cityPath string) *beadsProviderStopLatch {
	key := normalizePathForCompare(cityPath)
	if latch, ok := beadsProviderStopLatches.Load(key); ok {
		return latch.(*beadsProviderStopLatch)
	}
	latch, _ := beadsProviderStopLatches.LoadOrStore(key, newBeadsProviderStopLatch())
	return latch.(*beadsProviderStopLatch)
}

// latchBeadsProviderStopped records that this process is stopping the city's
// bead provider. From the moment it is called no recovery of the city's
// managed Dolt is admitted (admitBeadsProviderRecovery refuses it at once), and
// it returns once every recovery admitted before it has ended.
func latchBeadsProviderStopped(cityPath string) {
	latch := beadsProviderStopLatchFor(cityPath)
	latch.mu.Lock()
	defer latch.mu.Unlock()
	latch.stopped.Store(true)
	for latch.recovering > 0 {
		latch.ended.Wait()
	}
}

// clearBeadsProviderStopped records that this process is starting the city's
// bead provider again.
func clearBeadsProviderStopped(cityPath string) {
	if latch, ok := beadsProviderStopLatches.Load(normalizePathForCompare(cityPath)); ok {
		l := latch.(*beadsProviderStopLatch)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.stopped.Store(false)
	}
}

// beadsProviderStopped reports whether this process stopped the city's bead
// provider and has not started it since.
func beadsProviderStopped(cityPath string) bool {
	latch, ok := beadsProviderStopLatches.Load(normalizePathForCompare(cityPath))
	return ok && latch.(*beadsProviderStopLatch).stopped.Load()
}

// withBeadsProviderStopLatchPass returns ctx carrying a pass through
// cityPath's stop latch, for the reads of a start of the city that holds its
// controller lock and has not yet lifted the latch (supervisorSchemaProbe).
func withBeadsProviderStopLatchPass(ctx context.Context, cityPath string) context.Context {
	return context.WithValue(ctx, beadsProviderStopLatchPassKey{}, normalizePathForCompare(cityPath))
}

// beadsProviderStoppedFor is beadsProviderStopped for a store call made under
// ctx: a city ctx holds a pass for (withBeadsProviderStopLatchPass) is not
// stopped for that call.
func beadsProviderStoppedFor(ctx context.Context, cityPath string) bool {
	if !beadsProviderStopped(cityPath) {
		return false
	}
	pass, _ := ctx.Value(beadsProviderStopLatchPassKey{}).(string)
	return pass != normalizePathForCompare(cityPath)
}

// admitBeadsProviderRecovery runs recovery, a recovery of the city's managed
// Dolt made under ctx, unless the city is stopped for ctx
// (beadsProviderStoppedFor), which it refuses with errBeadsProviderStopped
// without running recovery. A stop of the city that comes while recovery runs
// returns only once it has ended (latchBeadsProviderStopped). Admission never
// waits: a refusal does not hold up a caller that holds the provider's
// semaphore, which an admitted recovery may be waiting for.
func admitBeadsProviderRecovery(ctx context.Context, cityPath string, recovery func() error) error {
	latch := beadsProviderStopLatchFor(cityPath)
	latch.mu.Lock()
	if beadsProviderStoppedFor(ctx, cityPath) {
		latch.mu.Unlock()
		return errBeadsProviderStopped
	}
	latch.recovering++
	latch.mu.Unlock()
	defer func() {
		latch.mu.Lock()
		defer latch.mu.Unlock()
		latch.recovering--
		if latch.recovering == 0 {
			latch.ended.Broadcast()
		}
	}()
	return recovery()
}
