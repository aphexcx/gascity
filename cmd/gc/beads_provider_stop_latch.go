package main

import (
	"context"
	"errors"
	"sync"
)

// stoppedBeadsProviders holds the cities whose bead provider this process has
// shut down (shutdownBeadsProvider) and not started again
// (startBeadsLifecycle), keyed by normalized city path.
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
// The latch is process memory, not a file: it says what this process did to
// the city, and a process that never stopped the city has nothing to refuse.
//
// A start of the city lifts it (startBeadsLifecycle). The one reader let
// through before that is the start's own store-ahead probe, which the
// supervisor runs only while it holds the city's controller lock, with a pass
// on its context (withBeadsProviderStopLatchPass); every other reader of the
// city stays refused until the start lifts the latch.
var stoppedBeadsProviders sync.Map // normalized cityPath → struct{}

// beadsProviderStopLatchPassKey is the context key of a pass through one
// city's stop latch.
type beadsProviderStopLatchPassKey struct{}

// errBeadsProviderStopped is the refusal a stopped city's recovery paths and
// its store runner return in place of starting its managed Dolt server, or
// running bd against its store, again.
var errBeadsProviderStopped = errors.New("the city's bead provider was stopped; its store is not read and its managed Dolt is not recovered until the city starts again")

// latchBeadsProviderStopped records that this process is stopping the city's
// bead provider.
func latchBeadsProviderStopped(cityPath string) {
	stoppedBeadsProviders.Store(normalizePathForCompare(cityPath), struct{}{})
}

// clearBeadsProviderStopped records that this process is starting the city's
// bead provider again.
func clearBeadsProviderStopped(cityPath string) {
	stoppedBeadsProviders.Delete(normalizePathForCompare(cityPath))
}

// beadsProviderStopped reports whether this process stopped the city's bead
// provider and has not started it since.
func beadsProviderStopped(cityPath string) bool {
	_, stopped := stoppedBeadsProviders.Load(normalizePathForCompare(cityPath))
	return stopped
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
	key := normalizePathForCompare(cityPath)
	if _, stopped := stoppedBeadsProviders.Load(key); !stopped {
		return false
	}
	pass, _ := ctx.Value(beadsProviderStopLatchPassKey{}).(string)
	return pass != key
}
